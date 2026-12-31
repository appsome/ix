package tenancy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

const (
	root   = "0193b2c4-1f2e-7c3d-8a4b-5c6d7e8f9a0b"
	child  = "0193b2c4-1f2e-7c3d-8a4b-5c6d7e8f9a0c"
	other  = "0193b2c4-1f2e-7c3d-8a4b-5c6d7e8f9a0d"
	rootL  = "0193b2c41f2e7c3d8a4b5c6d7e8f9a0b"
	childL = "0193b2c41f2e7c3d8a4b5c6d7e8f9a0c"
)

func TestOrgIDsAndLabels(t *testing.T) {
	if id, err := CanonicalOrgID(strings.ToUpper(root)); id != root || err != nil {
		t.Errorf("upper case: %q (%v)", id, err)
	}
	for _, bad := range []string{"", "org1", rootL, "{" + root + "}", "urn:uuid:" + root} {
		if _, err := CanonicalOrgID(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q is accepted (%v)", bad, err)
		}
	}
	if label, err := OrgLabel(strings.ToUpper(root)); label != rootL || err != nil {
		t.Errorf("label %q (%v)", label, err)
	}
	if _, err := OrgLabel("x"); err == nil {
		t.Error("a label of no UUID")
	}
}

func TestValidatePath(t *testing.T) {
	for _, c := range []struct{ path, org, parent, field string }{
		{rootL, root, "", ""},
		{rootL + "." + childL, child, root, ""},
		{"0193b2c41f2e7c3d8a4b5c6d7e8f9a0d." + rootL + "." + childL, child, root, ""},
		{childL, root, "", "path"},                                 // the last label is another org
		{rootL + "." + childL, child, other, "parent_id"},          // the label before is not the parent
		{rootL + "." + childL, child, "", "parent_id"},             // two labels and no parent
		{rootL, root, child, "parent_id"},                          // a parent and one label
		{rootL + "." + childL, child, "nobody", "parent_id"},       // a parent that is no UUID
		{strings.ToUpper(rootL), root, "", "path"},                 // upper case
		{root, root, "", "path"},                                   // hyphens
		{rootL + "..", root, "", "path"},                           // an empty label
		{childL + "." + rootL + "." + childL, child, root, "path"}, // an org twice
		{"", root, "", "path"},
		{strings.Repeat(rootL+".", MaxPathLabels) + childL, child, root, "path"}, // too deep (and twice)
	} {
		err := ValidatePath(c.path, c.org, c.parent)
		var invalid *InvalidError
		switch {
		case c.field == "" && err != nil:
			t.Errorf("%s: %v", c.path, err)
		case c.field != "" && (!errors.As(err, &invalid) || invalid.Field != c.field || !errors.Is(err, ErrInvalid)):
			t.Errorf("%s of %s under %q: %v, want the field %s", c.path, c.org, c.parent, err, c.field)
		}
	}
}

func TestValidateIdentityAndHost(t *testing.T) {
	hosts := make([]string, MaxHostnames+1)
	for i := range hosts {
		hosts[i] = "a.example"
	}
	for _, c := range []struct {
		slug, key string
		hosts     []string
		field     string
	}{
		{"acme", "", nil, ""},
		{"acme-2", "ab12", []string{"acme.example", "xn--bcher-kva.example"}, ""},
		{"acme", "", hosts[:MaxHostnames], ""},
		{"ab", "", nil, "slug"},
		{"Acme", "", nil, "slug"},
		{strings.Repeat("a", 33), "", nil, "slug"},
		{"acme", "abc", nil, "org_key"},
		{"acme", "abc-1", nil, "org_key"},
		{"acme", "", hosts, "hostnames"},
		{"acme", "", []string{""}, "hostnames"},
		{"acme", "", []string{"Acme.example"}, "hostnames"},
		{"acme", "", []string{"acme.example:443"}, "hostnames"},
		{"acme", "", []string{"a b.example"}, "hostnames"},
	} {
		err := ValidateIdentity(c.slug, c.key, c.hosts)
		var invalid *InvalidError
		if (c.field == "") != (err == nil) || (err != nil && (!errors.As(err, &invalid) || invalid.Field != c.field)) {
			t.Errorf("%q %q %d hosts: %v, want the field %q", c.slug, c.key, len(c.hosts), err, c.field)
		}
	}
	for in, want := range map[string]string{
		"Example.COM.:443": "example.com", "example.com.": "example.com", "example.com": "example.com",
		"[::1]:8080": "::1", "": "",
	} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
	for _, s := range []Status{StatusActive, StatusSuspended, StatusCancelled} {
		if s.Gone() {
			t.Errorf("%s is gone", s)
		}
	}
	if !StatusPurging.Gone() || !StatusPurged.Gone() {
		t.Error("a purged tenant is not gone")
	}
}

func as(org string, scope auth.OrgScope) context.Context {
	return auth.WithPrincipal(context.Background(), &auth.Principal{Subject: "user:ada", OrgID: org, OrgScope: scope})
}

func TestScoper(t *testing.T) {
	calls, fail := 0, error(nil)
	s := NewScoper(func(_ context.Context, org string) ([]string, error) {
		calls++
		if org != root {
			return nil, fail // an org that is no tenant here has nothing below it
		}
		return []string{root, child}, fail
	})
	ids := func(ctx context.Context) []string {
		t.Helper()
		got, err := s.OrgIDs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	if got := ids(as(root, auth.OrgScopeSelf)); !slices.Equal(got, []string{root}) || calls != 0 {
		t.Errorf("self: %v after %d calls", got, calls)
	}
	if got := ids(as(root, auth.OrgScopeSubtree)); !slices.Equal(got, []string{root, child}) {
		t.Errorf("subtree: %v", got)
	}
	if got := ids(as(other, auth.OrgScopeSubtree)); !slices.Equal(got, []string{other}) {
		t.Errorf("an org that is no tenant here: %v", got)
	}
	if got := ids(context.Background()); len(got) != 0 {
		t.Errorf("no principal: %v", got)
	}
	if got := ids(as("", auth.OrgScopeSubtree)); len(got) != 0 {
		t.Errorf("a principal without an org: %v", got)
	}

	for _, c := range []struct {
		ctx       context.Context
		requested string
		want      string // "" is ErrOutOfScope
	}{
		{as(root, auth.OrgScopeSelf), "", root},
		{as(root, auth.OrgScopeSelf), root, root},
		{as(root, auth.OrgScopeSelf), child, ""},
		{as(root, auth.OrgScopeSubtree), child, child},
		{as(root, auth.OrgScopeSubtree), strings.ToUpper(child), child},
		{as(root, auth.OrgScopeSubtree), other, ""},
		{as(root, auth.OrgScopeSubtree), "no id", ""},
		{as(child, auth.OrgScopeSubtree), root, ""},
		{context.Background(), "", ""},
		{context.Background(), root, ""},
		{as("", auth.OrgScopeSelf), "", ""},
	} {
		got, err := s.TargetOrg(c.ctx, c.requested)
		if got != c.want || (c.want == "") != errors.Is(err, ErrOutOfScope) {
			t.Errorf("TargetOrg(%q) = %q (%v), want %q", c.requested, got, err, c.want)
		}
		if in, _ := s.InScope(c.ctx, c.want); c.want != "" && !in {
			t.Errorf("%s is not in scope", c.want)
		}
	}

	// A failing lookup is an error, and not "out of scope".
	fail = errors.New("no database")
	if _, err := s.OrgIDs(as(root, auth.OrgScopeSubtree)); !errors.Is(err, fail) {
		t.Errorf("OrgIDs: %v", err)
	}
	if _, err := s.TargetOrg(as(root, auth.OrgScopeSubtree), child); !errors.Is(err, fail) || errors.Is(err, ErrOutOfScope) {
		t.Errorf("TargetOrg: %v", err)
	}
}

func TestMemoAsksOnceForARequest(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	s := NewScoper(func(context.Context, string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return []string{root, child}, nil
	})
	handler := Memo(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// The principal comes after Memo, as with a middleware that authenticates.
		ctx := auth.WithPrincipal(r.Context(), &auth.Principal{Subject: "user:ada", OrgID: root, OrgScope: auth.OrgScopeSubtree})
		var resolvers sync.WaitGroup
		for range 20 {
			resolvers.Go(func() {
				if got, err := s.OrgIDs(ctx); err != nil || len(got) != 2 {
					t.Errorf("%v (%v)", got, err)
				}
			})
		}
		resolvers.Wait()
		got, _ := s.OrgIDs(ctx)
		_ = append(got, "x") // must not reach the next caller
		if again, _ := s.OrgIDs(ctx); !slices.Equal(again, []string{root, child}) {
			t.Errorf("after an append: %v", again)
		}
	}))
	for range 2 {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}
	if calls != 2 {
		t.Errorf("%d lookups for 2 requests", calls)
	}
}
