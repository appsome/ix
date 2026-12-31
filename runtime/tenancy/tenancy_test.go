package tenancy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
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
		{deep(MaxPathLabels), child, deepParent(MaxPathLabels), ""},
		{deep(MaxPathLabels + 1), child, deepParent(MaxPathLabels + 1), "path"}, // too deep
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

// deep is a path of n labels that ends with child, and deepParent the org before it.
func deep(n int) string {
	labels := make([]string, n)
	for i := range labels {
		labels[i] = fmt.Sprintf("%032x", i+1)
	}
	labels[n-1] = childL
	return strings.Join(labels, ".")
}

func deepParent(n int) string {
	return fmt.Sprintf("00000000-0000-0000-0000-%012x", n-1)
}

// The deepest path that a put takes is a tree that authz.Tree takes: Store.Parents of
// the block goes to Tree.Replace, which keeps the old tree when the new one is too deep.
func TestAPathIsAsDeepAsTheTreeOfAuthz(t *testing.T) {
	if MaxPathLabels != authz.MaxTreeDepth {
		t.Errorf("a path may have %d labels, and a tree %d levels", MaxPathLabels, authz.MaxTreeDepth)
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
		{"acme", "", []string{NormalizeHost("https://a.example")}, "hostnames"},
	} {
		err := ValidateIdentity(c.slug, c.key, c.hosts)
		var invalid *InvalidError
		if (c.field == "") != (err == nil) || (err != nil && (!errors.As(err, &invalid) || invalid.Field != c.field)) {
			t.Errorf("%q %q %d hosts: %v, want the field %q", c.slug, c.key, len(c.hosts), err, c.field)
		}
	}
	for in, want := range map[string]string{
		"Example.COM.:443": "example.com", "example.com.": "example.com", "example.com": "example.com",
		"[::1]:8080": "::1", "": "", "a.example:": "a.example",
		// No port: these stay whole, and are refused as hostnames.
		"https://a.example": "https://a.example", "a.example:http": "a.example:http", "a:b:c": "a:b:c",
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
	}, nil)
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
	}, nil)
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

	// A WebSocket has one context for all its operations, for as long as it is open:
	// each of them asks.
	socket := httptest.NewRequest("GET", "/", nil)
	socket.Header.Set("Upgrade", "websocket")
	calls = 0
	Memo(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx := auth.WithPrincipal(r.Context(), &auth.Principal{Subject: "user:ada", OrgID: root, OrgScope: auth.OrgScopeSubtree})
		for range 3 {
			if _, err := s.OrgIDs(ctx); err != nil {
				t.Error(err)
			}
		}
	})).ServeHTTP(httptest.NewRecorder(), socket)
	if calls != 3 {
		t.Errorf("%d lookups for 3 operations of a WebSocket", calls)
	}
}
