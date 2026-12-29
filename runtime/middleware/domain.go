package middleware

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
)

// ErrOutOfScope means that the X-Tenant header names a tenant that the token
// does not reach.
var ErrOutOfScope = errors.New("tenant out of scope")

// ScopeChecker reports whether target is org or below it.
type ScopeChecker func(ctx context.Context, org, target string) (bool, error)

// tenantName leaves out the characters that have a meaning in a Casbin domain,
// such as the "*" of authz.CrossTenantDomain.
var tenantName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ResolvePrincipalDomain returns the org a request acts on: the org of the
// token, or the one in the X-Tenant header when the token reaches it. That
// takes a token with the scope "subtree" and an inScope that says yes; with a
// nil inScope only the org of the token is reachable.
//
// It is "" for a principal without an org, which must be denied.
func ResolvePrincipalDomain(r *http.Request, p *auth.Principal, inScope ScopeChecker) (string, error) {
	if p == nil || p.OrgID == "" {
		return "", nil
	}
	target := strings.TrimSpace(r.Header.Get(authz.TenantHeader))
	if target == "" || target == p.OrgID {
		return p.OrgID, nil
	}
	if p.OrgScope != auth.OrgScopeSubtree || inScope == nil || !tenantName.MatchString(target) {
		return "", ErrOutOfScope
	}
	ok, err := inScope(r.Context(), p.OrgID, target)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrOutOfScope
	}
	return target, nil
}

type domainKey struct{}

// DomainFrom returns the domain that RequireAuthz or RequireAuthzPrincipal
// checked the request in, and false behind neither. Handlers read and write the
// data of this domain: with X-Tenant it is not the org of the token. Behind
// AuthMiddleware it is what ResolveDomain says, so "*" for an admin of no tenant.
func DomainFrom(ctx context.Context) (string, bool) {
	domain, ok := ctx.Value(domainKey{}).(string)
	return domain, ok
}

func withDomain(r *http.Request, domain string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), domainKey{}, domain))
}

// RequireAuthzPrincipal is RequireAuthz for a principal; the Casbin subject is
// the subject of the token. The handler gets the org with DomainFrom. It answers
//   - 401 when there is no principal (Authenticate did not run),
//   - 404 when X-Tenant names a tenant out of scope, which for this caller does
//     not exist,
//   - 403 when the principal has no org, when the enforcer or inScope denies or
//     errors, or when the enforcer is nil.
func RequireAuthzPrincipal(enforcer authzEnforcer, resource, action string, inScope ScopeChecker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := auth.PrincipalFrom(r.Context())
			if !ok {
				WriteAuthError(w, auth.ErrMissingToken)
				return
			}
			domain, err := ResolvePrincipalDomain(r, p, inScope)
			if errors.Is(err, ErrOutOfScope) {
				writeError(w, http.StatusNotFound, "not found")
				return
			}
			allowed := false
			if err == nil && domain != "" && enforcer != nil {
				allowed, err = enforcer.Enforce(r.Context(), authz.Subject(p.Subject), authz.Domain(domain),
					authz.Resource(resource), authz.Action(action))
			}
			if err != nil || !allowed {
				writeError(w, http.StatusForbidden, "forbidden")
				return
			}
			next.ServeHTTP(w, withDomain(r, domain))
		})
	}
}
