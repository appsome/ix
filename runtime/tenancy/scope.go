package tenancy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/appsome/ix/runtime/auth"
)

// ErrOutOfScope says that the request may not see the org. Answer it as "not found":
// an org out of scope does not exist for the caller.
var ErrOutOfScope = errors.New("tenancy: out of scope")

// ErrTenantSuspended says that the tenant of the org may not change data: it is
// suspended or cancelled, or its data is being deleted. It may still read. The text
// starts with the code that the callers of an API see.
var ErrTenantSuspended = errors.New(CodeTenantSuspended + ": the tenant may not change data")

// Subtree lists the org and the orgs below it. Store.SubtreeIDs of the tenancy block
// fits.
type Subtree func(ctx context.Context, orgID string) ([]string, error)

// StatusOf returns the status of the tenant of an org, and ErrNotFound when the org
// is no tenant. Store.Status of the tenancy block fits.
type StatusOf func(ctx context.Context, orgID string) (Status, error)

// Scoper answers which orgs a request may see, from the principal in its context, and
// which of them may change data. It says nothing about permissions: check those apart.
type Scoper struct {
	subtree Subtree
	status  StatusOf
}

// NewScoper returns a Scoper that asks sub for the orgs below one, and status whether
// the tenant of an org may change data. With a nil status every org may.
func NewScoper(sub Subtree, status StatusOf) *Scoper {
	return &Scoper{subtree: sub, status: status}
}

// OrgIDs returns every org the request may read: the org of the principal, and the
// orgs below it when its org_scope is subtree. A request without a principal, or a
// principal without an org, gets none. Do not change the slice.
func (s *Scoper) OrgIDs(ctx context.Context) ([]string, error) {
	p, ok := auth.PrincipalFrom(ctx)
	if !ok || p.OrgID == "" {
		return nil, nil
	}
	if p.OrgScope != auth.OrgScopeSubtree {
		return []string{p.OrgID}, nil
	}
	m, _ := ctx.Value(memoKey{}).(*memo)
	if m != nil {
		// Held during the query: the resolvers of one request ask once.
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.org == p.OrgID {
			return m.ids, nil
		}
	}
	ids, err := s.subtree(ctx, p.OrgID)
	if err != nil {
		return nil, err
	}
	// The org of the principal is in scope also when it is not a tenant here.
	if !slices.Contains(ids, p.OrgID) {
		ids = append(ids, p.OrgID)
	}
	ids = slices.Clip(ids)
	if m != nil {
		m.org, m.ids = p.OrgID, ids
	}
	return ids, nil
}

// InScope reports whether the request may see the org.
func (s *Scoper) InScope(ctx context.Context, orgID string) (bool, error) {
	ids, err := s.OrgIDs(ctx)
	return slices.Contains(ids, orgID), err
}

// TargetOrg picks the org a write goes to: requested when the request may see it, and
// the org of the principal when requested is "". Otherwise it returns ErrOutOfScope.
// An org that may not change data is ErrTenantSuspended (see CheckWritable).
func (s *Scoper) TargetOrg(ctx context.Context, requested string) (string, error) {
	org, err := s.visibleOrg(ctx, requested)
	if err != nil {
		return "", err
	}
	if err := s.CheckWritable(ctx, org); err != nil {
		return "", err
	}
	return org, nil
}

func (s *Scoper) visibleOrg(ctx context.Context, requested string) (string, error) {
	if requested == "" {
		if p, ok := auth.PrincipalFrom(ctx); ok && p.OrgID != "" {
			return p.OrgID, nil
		}
		return "", ErrOutOfScope
	}
	org, err := CanonicalOrgID(requested)
	if err != nil {
		return "", ErrOutOfScope
	}
	switch ok, err := s.InScope(ctx, org); {
	case err != nil:
		return "", err
	case !ok:
		return "", ErrOutOfScope
	}
	return org, nil
}

// CheckWritable returns ErrTenantSuspended when the tenant of the org is not active.
// An org that is no tenant may change data. Call it with the org of a row before that
// row is changed or deleted: only TargetOrg calls it by itself. It does not look at
// the scope of the request, and it asks for the status at every call, so that a
// tenant that was suspended is stopped at once in every process.
func (s *Scoper) CheckWritable(ctx context.Context, orgID string) error {
	if s.status == nil {
		return nil
	}
	switch status, err := s.status(ctx, orgID); {
	case errors.Is(err, ErrNotFound):
		return nil
	case err != nil:
		return err
	case status != StatusActive:
		return ErrTenantSuspended
	}
	return nil
}

type memoKey struct{}

type memo struct {
	mu  sync.Mutex
	org string
	ids []string
}

// Memo lets a Scoper remember the answer for the rest of the request, so that several
// queries of one request ask for the subtree once. It can sit before or after the
// middleware that authenticates.
func Memo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A WebSocket outlives a request, and all its operations have the context of
		// the upgrade: without a memo each of them asks again.
		if r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), memoKey{}, &memo{})))
	})
}
