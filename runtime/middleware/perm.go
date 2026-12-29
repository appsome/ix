package middleware

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/appsome/ix/runtime/auth"
)

var (
	// ErrUnauthenticated means that the context has no principal.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrForbidden means that the principal may not do this.
	ErrForbidden = errors.New("forbidden")
)

// CheckPerm returns nil when the principal in ctx has every permission named,
// ErrUnauthenticated or ErrForbidden otherwise. It is RequirePerm for resolvers.
//
// Permissions are the ones in the token, compared as whole strings: whoever
// issued the token has already turned roles into permissions.
func CheckPerm(ctx context.Context, perm string, more ...string) error {
	return check(ctx, func(p *auth.Principal) bool {
		return p.HasPerm(perm) && !slices.ContainsFunc(more, func(m string) bool { return !p.HasPerm(m) })
	})
}

// CheckAnyPerm is CheckPerm for at least one of the permissions.
func CheckAnyPerm(ctx context.Context, perm string, more ...string) error {
	return check(ctx, func(p *auth.Principal) bool { return p.HasPerm(perm) || p.HasAnyPerm(more...) })
}

// CheckService returns nil when the principal in ctx is a service, and one of
// the named ones if any are named ("billing" is the subject "svc:billing").
func CheckService(ctx context.Context, names ...string) error {
	return check(ctx, func(p *auth.Principal) bool {
		return p.IsService() && (len(names) == 0 ||
			slices.ContainsFunc(names, func(n string) bool { return p.Subject == "svc:"+n }))
	})
}

func check(ctx context.Context, allowed func(*auth.Principal) bool) error {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return ErrUnauthenticated
	}
	if !allowed(p) {
		return ErrForbidden
	}
	return nil
}

// RequirePerm gates a route behind Authenticate: 403 unless the principal has
// every permission named, 401 when there is no principal.
func RequirePerm(perm string, more ...string) func(http.Handler) http.Handler {
	return require(func(ctx context.Context) error { return CheckPerm(ctx, perm, more...) })
}

// RequireAnyPerm is RequirePerm for at least one of the permissions.
func RequireAnyPerm(perm string, more ...string) func(http.Handler) http.Handler {
	return require(func(ctx context.Context) error { return CheckAnyPerm(ctx, perm, more...) })
}

// RequireService gates a route that only services may call; see CheckService.
func RequireService(names ...string) func(http.Handler) http.Handler {
	return require(func(ctx context.Context) error { return CheckService(ctx, names...) })
}

func require(check func(context.Context) error) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch err := check(r.Context()); {
			case err == nil:
				next.ServeHTTP(w, r)
			case errors.Is(err, ErrUnauthenticated):
				WriteAuthError(w, auth.ErrMissingToken)
			default:
				writeError(w, http.StatusForbidden, "forbidden")
			}
		})
	}
}
