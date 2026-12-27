package authz

import (
	"context"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

type recordingAuditor struct{ entries []AuditLogEntry }

func (r *recordingAuditor) CreateAuditLog(_ context.Context, e AuditLogEntry) error {
	r.entries = append(r.entries, e)
	return nil
}

func TestAuditActor(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	principal := func(subject, actor string) context.Context {
		return auth.WithPrincipal(bg, &auth.Principal{Subject: subject, Actor: actor})
	}
	for name, tc := range map[string]struct {
		ctx     context.Context
		subject string
		userID  int64 // 0 for nil
	}{
		"nobody":             {bg, "", 0},
		"WithActor":          {WithActor(bg, "user:42"), "user:42", 42},
		"plain number":       {WithActor(bg, "42"), "42", 42},
		"email":              {WithActor(bg, "alice@example.com"), "alice@example.com", 0},
		"service":            {WithActor(bg, "svc:42"), "svc:42", 0},
		"principal":          {principal("user:5", ""), "user:5", 5},
		"principal, actor":   {principal("svc:console", "user:7"), "user:7", 7},
		"WithActor wins":     {WithActor(principal("user:5", ""), "job:nightly"), "job:nightly", 0},
		"empty actor is not": {WithActor(principal("user:5", ""), ""), "user:5", 5},
	} {
		rec := &recordingAuditor{}
		s, err := NewInMemoryServiceForTesting(WithAuditor(rec))
		if err != nil {
			t.Fatal(err)
		}
		p := PolicyRow{Subject: "editor", Domain: "org-1", Resource: "/x", Action: "GET"}
		g := GroupingRow{User: "bob", Role: "editor", Domain: "org-1"}
		for _, change := range []func() (bool, error){
			func() (bool, error) { return s.AddPolicy(tc.ctx, p) },
			func() (bool, error) { return s.AddGroupingPolicy(tc.ctx, g) },
			func() (bool, error) { return s.RemoveGroupingPolicy(tc.ctx, g) },
			func() (bool, error) { return s.RemovePolicy(tc.ctx, p) },
		} {
			if ok, err := change(); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		if len(rec.entries) != 4 {
			t.Fatalf("%s: %d entries", name, len(rec.entries))
		}
		for _, e := range rec.entries {
			if e.Subject != tc.subject || e.Domain != "org-1" || (e.UserID == nil) != (tc.userID == 0) || (e.UserID != nil && *e.UserID != tc.userID) {
				t.Errorf("%s: %s: subject %q, domain %q, user %v", name, e.Action, e.Subject, e.Domain, e.UserID)
			}
		}
	}
}
