package middleware

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/appsome/ix/runtime/auth"
)

// AuthOptions tunes Authenticate and OptionalAuthenticate.
type AuthOptions struct {
	// OnRefuse is told about every refused request and why, for the log: the
	// answer to the caller does not say which check a token failed.
	OnRefuse func(r *http.Request, err error)
}

// Authenticate verifies the bearer token of a request with v and puts the
// principal in the context (auth.PrincipalFrom). A request that v does not
// accept never reaches the next handler: it is answered with 401, or with 503
// while the keys to verify tokens with cannot be loaded.
//
// Unlike AuthMiddleware it does not read a token from the URL, where it would
// end up in logs.
func Authenticate(v auth.Verifier, opts ...AuthOptions) func(http.Handler) http.Handler {
	return authenticate(v, false, opts)
}

// OptionalAuthenticate lets a request without an Authorization header pass
// without a principal. A request that has one is treated as by Authenticate: a
// bad token is refused and does not make the caller anonymous.
func OptionalAuthenticate(v auth.Verifier, opts ...AuthOptions) func(http.Handler) http.Handler {
	return authenticate(v, true, opts)
}

func authenticate(v auth.Verifier, optional bool, opts []AuthOptions) func(http.Handler) http.Handler {
	if v == nil {
		panic("middleware: Authenticate needs a verifier")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if optional && len(r.Header.Values("Authorization")) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			p, err := v.Verify(r.Context(), BearerFromHeader(r))
			if err == nil && p == nil {
				err = auth.ErrInvalidToken
			}
			if err != nil {
				for _, o := range opts {
					if o.OnRefuse != nil {
						o.OnRefuse(r, err)
					}
				}
				WriteAuthError(w, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		})
	}
}

// BearerFromHeader returns the token of "Authorization: Bearer <token>". It is
// empty when the request does not have exactly one such header.
func BearerFromHeader(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	scheme, token, _ := strings.Cut(values[0], " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// WriteAuthError answers a request whose token a Verifier refused with err.
func WriteAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrKeysUnavailable):
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "auth keys unavailable")
	case errors.Is(err, auth.ErrMissingToken):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "missing bearer token")
	default:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeError(w, http.StatusUnauthorized, "invalid token")
	}
}

// writeError writes {"status":"<status text>","error":"<message>"}.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}{http.StatusText(status), message})
}
