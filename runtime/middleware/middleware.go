// Package middleware provides chi-compatible authentication and authorization
// middleware.
//
// It is the one place that depends on both runtime/auth (JWT claims) and
// runtime/authz (the Casbin enforcer). Domain resolution lives here too — moved
// out of authz so that package carries no dependency on auth.
package middleware

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
)

type contextKey string

// ClaimsContextKey is where AuthMiddleware stores the validated *auth.Claims.
const ClaimsContextKey contextKey = "claims"

var (
	ErrMissingAuthToken    = errors.New("missing authentication token")
	ErrInvalidAuthHeader   = errors.New("invalid authorization header format")
	ErrEmptyBearerToken    = errors.New("empty bearer token")
	ErrUnsupportedAuthType = errors.New("unsupported authorization scheme")
)

// tokenValidator is the narrow contract AuthMiddleware needs; *auth.TokenService
// satisfies it. The interface keeps the middleware testable without a real
// signing key.
type tokenValidator interface {
	ValidateToken(token string) (*auth.Claims, error)
}

// authzEnforcer is the narrow contract RequireAuthz needs; *authz.Service
// satisfies it.
type authzEnforcer interface {
	Enforce(ctx context.Context, sub authz.Subject, dom authz.Domain, obj authz.Resource, act authz.Action) (bool, error)
}

// AuthMiddleware validates the Bearer JWT and attaches the claims to the
// request context. Missing or invalid tokens return 401.
func AuthMiddleware(v tokenValidator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, err := ExtractBearerToken(r)
			if err != nil {
				http.Error(w, "Authorization required", http.StatusUnauthorized)
				return
			}
			claims, err := v.ValidateToken(token)
			if err != nil {
				http.Error(w, "Invalid or expired token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), claims)))
		})
	}
}

// RequireAuthz gates a route through the Casbin enforcer. Error contract:
//   - 401 when no claims are present (AuthMiddleware did not run).
//   - 403 when the enforcer denies, errors, or is nil (fail-closed).
//
// The handler gets the domain of the check with DomainFrom.
//
// Behind Authenticate, where there is a principal and no claims, it is
// RequireAuthzPrincipal without a ScopeChecker.
//
// resource and action are forwarded verbatim to Enforce; routes pass the same
// shape the seed policy uses (e.g. "/sessions/:id", "GET").
func RequireAuthz(enforcer authzEnforcer, resource, action string) func(http.Handler) http.Handler {
	byPrincipal := RequireAuthzPrincipal(enforcer, resource, action, nil)
	return func(next http.Handler) http.Handler {
		principalNext := byPrincipal(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := r.Context().Value(ClaimsContextKey).(*auth.Claims)
			if !ok || claims == nil {
				if _, ok := auth.PrincipalFrom(r.Context()); ok {
					principalNext.ServeHTTP(w, r)
					return
				}
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			// A nil enforcer is a misconfiguration; deny with the same shape
			// as a real deny so clients can't distinguish the two.
			if enforcer == nil {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}

			domain := ResolveDomain(r, claims)
			allowed, err := enforcer.Enforce(
				r.Context(),
				resolveSubject(claims),
				authz.Domain(domain),
				authz.Resource(resource),
				authz.Action(action),
			)
			if err != nil || !allowed {
				// Fail-closed: storage failures and explicit denies look the
				// same to the client.
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, withDomain(r, domain))
		})
	}
}

// WithClaims returns a context that carries claims as AuthMiddleware attaches
// them. The audit log of authz names their user, or the one acting for that user.
func WithClaims(ctx context.Context, claims *auth.Claims) context.Context {
	if id := cmp.Or(claims.ActorID, claims.UserID); id != 0 {
		ctx = authz.WithActor(ctx, "user:"+strconv.FormatInt(id, 10)) // as auth.LegacyVerifier does
	}
	return context.WithValue(ctx, ClaimsContextKey, claims)
}

// GetClaims extracts the claims attached by AuthMiddleware.
func GetClaims(r *http.Request) (*auth.Claims, bool) {
	claims, ok := r.Context().Value(ClaimsContextKey).(*auth.Claims)
	return claims, ok
}

// ResolveDomain returns the Casbin domain scoping a request. Order:
//  1. the X-Tenant header (verbatim), for ADMIN callers only: it lets an admin
//     scope without re-issuing a JWT. From anyone else it is ignored.
//  2. claims.PartyID if non-empty.
//  3. the cross-tenant wildcard "*" for ADMIN callers.
//  4. "" otherwise — a guaranteed deny at the enforcer.
func ResolveDomain(r *http.Request, claims *auth.Claims) string {
	if claims == nil {
		return ""
	}
	admin := claims.Role == auth.RoleAdmin
	if admin && r != nil {
		if header := strings.TrimSpace(r.Header.Get(authz.TenantHeader)); header != "" {
			return header
		}
	}
	if strings.TrimSpace(claims.PartyID) != "" {
		return claims.PartyID
	}
	if admin {
		return string(authz.CrossTenantDomain)
	}
	return ""
}

// resolveSubject prefers the email claim (seed policies key subjects by email),
// falling back to the user id so machine tokens still produce a non-empty
// subject — an empty subject would match wildcard rows by accident.
func resolveSubject(claims *auth.Claims) authz.Subject {
	if claims == nil {
		return ""
	}
	if claims.Email != "" {
		return authz.Subject(claims.Email)
	}
	if claims.UserID != 0 {
		return authz.Subject(strconv.FormatInt(claims.UserID, 10))
	}
	return ""
}

// ExtractBearerToken pulls a bearer token from the ?token= query parameter or
// the Authorization header. A token in a URL ends up in logs: new code uses
// Authenticate or BearerFromHeader, which read the header only.
func ExtractBearerToken(r *http.Request) (string, error) {
	if token := strings.TrimSpace(r.URL.Query().Get("token")); token != "" {
		return token, nil
	}
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if authHeader == "" {
		return "", ErrMissingAuthToken
	}
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 {
		return "", ErrInvalidAuthHeader
	}
	if !strings.EqualFold(parts[0], "Bearer") {
		return "", ErrUnsupportedAuthType
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return "", ErrEmptyBearerToken
	}
	return token, nil
}
