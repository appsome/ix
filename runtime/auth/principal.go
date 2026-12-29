package auth

import (
	"context"
	"slices"
	"strings"
	"time"
)

// OrgScope says how far below its org a principal may reach.
type OrgScope string

const (
	// OrgScopeSelf limits the principal to its own org.
	OrgScopeSelf OrgScope = "self"
	// OrgScopeSubtree lets the principal reach its org and the orgs below it.
	OrgScopeSubtree OrgScope = "subtree"
)

const (
	servicePrefix = "svc:"
	userPrefix    = "user:"
)

// Principal is the caller a verified token stands for. Subjects are opaque
// strings, so a person, a machine and another service all fit; Claims, with
// its numeric user id, is the shape of the project's own HS256 tokens.
type Principal struct {
	Subject   string   // "sub"; never empty
	Actor     string   // "act.sub"; empty when nobody acts for the subject
	OrgID     string   // "org"; empty when the token has none
	OrgScope  OrgScope // "org_scope"; OrgScopeSelf when the token has none
	Perms     []string // "perms"
	JTI       string   // "jti"
	Issuer    string
	Audience  []string
	IssuedAt  time.Time
	ExpiresAt time.Time
	Extra     map[string]any // claims this package does not know
}

// HasPerm reports whether the principal was given perm. It is false for nil.
func (p *Principal) HasPerm(perm string) bool {
	return p != nil && slices.Contains(p.Perms, perm)
}

// HasAnyPerm reports whether the principal was given at least one of perms.
func (p *Principal) HasAnyPerm(perms ...string) bool {
	return slices.ContainsFunc(perms, p.HasPerm)
}

// IsService reports whether the subject is a service ("svc:<name>") and not a
// person or a machine.
func (p *Principal) IsService() bool {
	return p != nil && strings.HasPrefix(p.Subject, servicePrefix)
}

// EffectiveActor is who is behind the request: the actor when somebody acts
// for the subject, the subject otherwise.
func (p *Principal) EffectiveActor() string {
	if p == nil {
		return ""
	}
	if p.Actor != "" {
		return p.Actor
	}
	return p.Subject
}

type principalKey struct{}

// WithPrincipal returns a context that carries p.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal of the request. It reports false when the
// request was not authenticated.
func PrincipalFrom(ctx context.Context) (*Principal, bool) {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p, p != nil
}

// MustPrincipal is PrincipalFrom for code that only runs behind authentication.
// It panics when the context has no principal.
func MustPrincipal(ctx context.Context) *Principal {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		panic("auth: no principal in the context")
	}
	return p
}
