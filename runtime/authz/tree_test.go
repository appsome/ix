package authz

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/casbin/casbin/v2/model"
	stringadapter "github.com/casbin/casbin/v2/persist/string-adapter"
)

var testParents = map[string]string{"a": "root", "a1": "a", "b": "root"}

func newTree(t testing.TB, parents map[string]string) *Tree {
	t.Helper()
	tree := new(Tree)
	if err := tree.Replace(parents); err != nil {
		t.Fatal(err)
	}
	return tree
}

// newTreeService has a role editor that may GET /x.
func newTreeService(t testing.TB, opts ...Option) *Service {
	t.Helper()
	s, err := NewInMemoryServiceForTesting(opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPolicy(context.Background(), PolicyRow{Subject: "editor", Domain: "*", Resource: "/x", Action: "GET"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func grant(t testing.TB, s *Service, user, role Subject, d Domain) {
	t.Helper()
	if _, err := s.AddGroupingPolicy(context.Background(), GroupingRow{User: user, Role: role, Domain: d}); err != nil {
		t.Fatal(err)
	}
}

func revoke(t testing.TB, s *Service, user, role Subject, d Domain) {
	t.Helper()
	if ok, err := s.RemoveGroupingPolicy(context.Background(), GroupingRow{User: user, Role: role, Domain: d}); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

// wantDomains checks that alice may GET /x in exactly these domains.
func wantDomains(t *testing.T, s *Service, name string, want ...Domain) {
	t.Helper()
	for _, d := range []Domain{"root", "a", "a1", "b", "unknown", ""} {
		got, err := s.Enforce(context.Background(), "alice", d, "/x", "GET")
		if err != nil || got != slices.Contains(want, d) {
			t.Errorf("%s: in %q: %v, %v", name, d, got, err)
		}
	}
}

func TestEnforceTree(t *testing.T) {
	t.Parallel()
	tree := newTree(t, testParents)
	for name, tc := range map[string]struct {
		grants []Domain
		want   []Domain
	}{
		"in the middle":     {[]Domain{"a"}, []Domain{"a", "a1"}},
		"at the root":       {[]Domain{"root"}, []Domain{"root", "a", "a1", "b"}},
		"at a leaf":         {[]Domain{"a1"}, []Domain{"a1"}},
		"exact":             {[]Domain{ExactDomain("a")}, []Domain{"a"}},
		"exact and sibling": {[]Domain{ExactDomain("root"), "b"}, []Domain{"root", "b"}},
		"everywhere":        {[]Domain{CrossTenantDomain}, []Domain{"root", "a", "a1", "b", "unknown"}},
	} {
		s := newTreeService(t, WithAncestors(tree.Ancestors))
		// Grants of somebody else in the same domains must not matter.
		grant(t, s, "bob", "editor", "a")
		grant(t, s, "bob", "editor", "a1")
		for _, d := range tc.grants {
			grant(t, s, "alice", "editor", d)
		}
		wantDomains(t, s, name, tc.want...)
	}
}

func TestEnforceWithoutTree(t *testing.T) {
	t.Parallel()
	s := newTreeService(t)
	grant(t, s, "alice", "editor", "a")
	grant(t, s, "alice", "editor", ExactDomain("b"))
	grant(t, s, "alice", "editor", CrossTenantDomain)
	wantDomains(t, s, "no option", "a")
}

func TestEnforceTreeRevoke(t *testing.T) {
	t.Parallel()
	s := newTreeService(t, WithAncestors(newTree(t, testParents).Ancestors))
	grant(t, s, "alice", "editor", "a")
	grant(t, s, "alice", "editor", "a1")
	revoke(t, s, "alice", "editor", "a1")
	wantDomains(t, s, "revoked below", "a", "a1")
	grant(t, s, "alice", "editor", "a1")
	revoke(t, s, "alice", "editor", "a")
	wantDomains(t, s, "revoked above", "a1")
	revoke(t, s, "alice", "editor", "a1")
	wantDomains(t, s, "revoked")
}

func TestEnforceTreeRoleOfRole(t *testing.T) {
	t.Parallel()
	s := newTreeService(t, WithAncestors(newTree(t, testParents).Ancestors))
	grant(t, s, "alice", "owner", "a")
	grant(t, s, "owner", "editor", CrossTenantDomain)
	grant(t, s, "editor", "owner", CrossTenantDomain) // a cycle must end
	wantDomains(t, s, "role of a role", "a", "a1")
}

func TestEnforceTreeMoves(t *testing.T) {
	t.Parallel()
	tree := newTree(t, testParents)
	s := newTreeService(t, WithAncestors(tree.Ancestors))
	grant(t, s, "alice", "editor", "a")
	wantDomains(t, s, "before", "a", "a1")
	if err := tree.Replace(map[string]string{"a": "root", "a1": "b", "b": "root"}); err != nil {
		t.Fatal(err)
	}
	wantDomains(t, s, "after", "a")
}

// A policy that comes from storage, at the start or when another replica
// changed it, keeps the tree.
func TestEnforceTreeAfterLoad(t *testing.T) {
	t.Parallel()
	adapter := stringadapter.NewAdapter("p, editor, *, /x, GET, true, allow\ng, alice, editor, a")
	s, err := newServiceFromAdapter(adapter, WithAncestors(newTree(t, testParents).Ancestors))
	if err != nil {
		t.Fatal(err)
	}
	wantDomains(t, s, "loaded", "a", "a1")
	if err := s.enforcer.LoadPolicy(); err != nil {
		t.Fatal(err)
	}
	wantDomains(t, s, "loaded again", "a", "a1")
	adapter.Line = "p, editor, *, /x, GET, true, allow"
	if err := s.enforcer.LoadPolicy(); err != nil {
		t.Fatal(err)
	}
	wantDomains(t, s, "revoked by another replica")
}

// A user who is blocked in a and has nothing in b may do nothing in x, also when
// x moves from a to b in the middle of a check.
func TestEnforceTreeMovesDuringCheck(t *testing.T) {
	t.Parallel()
	for moves := range 8 {
		calls := 0
		s := newTreeService(t, WithAncestors(func(string) []string {
			if calls++; calls > moves {
				return []string{"b"}
			}
			return []string{"a"}
		}))
		if _, err := s.AddPolicy(context.Background(), PolicyRow{Subject: "blocked", Domain: "*", Resource: "/x", Action: "GET", Effect: EffectDeny}); err != nil {
			t.Fatal(err)
		}
		grant(t, s, "alice", "editor", "a")
		grant(t, s, "alice", "blocked", "a")
		if ok, err := s.Enforce(context.Background(), "alice", "x", "/x", "GET"); err != nil || ok {
			t.Errorf("moved after %d calls: %v, %v", moves, ok, err)
		}
	}
}

func TestEnforceUnstableAncestors(t *testing.T) {
	t.Parallel()
	calls := 0
	s := newTreeService(t, WithAncestors(func(string) []string { calls++; return []string{fmt.Sprint(calls)} }))
	grant(t, s, "alice", "editor", CrossTenantDomain)
	if ok, err := s.Enforce(context.Background(), "alice", "x", "/x", "GET"); err == nil || ok {
		t.Error(ok, err)
	}
}

func TestWithAncestorsNeedsRoles(t *testing.T) {
	t.Parallel()
	const text = "[request_definition]\nr = sub\n[policy_definition]\np = sub\n[policy_effect]\ne = some(where (p.eft == allow))\n[matchers]\nm = r.sub == p.sub"
	if _, err := model.NewModelFromString(text); err != nil {
		t.Fatal(err)
	}
	if _, err := NewInMemoryServiceForTesting(WithModel(text), WithAncestors(new(Tree).Ancestors)); err == nil {
		t.Error("no error")
	}
}

func chain(levels int) map[string]string {
	parents := map[string]string{}
	for i := 1; i < levels; i++ {
		parents[fmt.Sprint(i)] = fmt.Sprint(i - 1)
	}
	return parents
}

func TestTree(t *testing.T) {
	t.Parallel()
	var empty Tree
	if empty.Ancestors("a") != nil || empty.IsAncestorOrSelf("a", "b") || !empty.IsAncestorOrSelf("a", "a") {
		t.Error("empty tree")
	}

	input := map[string]string{"root": "", "a": "root", "a1": "a", "b": "root"}
	tree := newTree(t, input)
	input["b"] = "a" // the tree has its own copy
	if got := tree.Ancestors("a1"); !slices.Equal(got, []string{"a", "root"}) {
		t.Errorf("Ancestors = %v", got)
	}
	if !tree.IsAncestorOrSelf("root", "a1") || tree.IsAncestorOrSelf("a1", "root") || tree.IsAncestorOrSelf("a", "b") {
		t.Error("IsAncestorOrSelf")
	}

	for name, parents := range map[string]map[string]string{
		"cycle":    {"a": "b", "b": "a"},
		"itself":   {"a": "a"},
		"too deep": chain(MaxTreeDepth + 1),
	} {
		if err := tree.Replace(parents); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if !tree.IsAncestorOrSelf("root", "a1") {
		t.Error("the old tree is gone")
	}
	if err := tree.Replace(chain(MaxTreeDepth)); err != nil {
		t.Error(err)
	}
}

func TestTreeConcurrency(t *testing.T) {
	t.Parallel()
	tree := newTree(t, testParents)
	s, err := newServiceFromAdapter(stringadapter.NewAdapter("p, editor, *, /x, GET, true, allow\ng, alice, editor, root"), WithAncestors(tree.Ancestors))
	if err != nil {
		t.Fatal(err)
	}
	s.enforcer.EnableAutoSave(false) // the adapter cannot save
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if ok, err := s.Enforce(context.Background(), "alice", "a1", "/x", "GET"); err != nil || !ok {
					t.Error(ok, err)
				}
			}
		}()
	}
	for range 200 {
		if err := tree.Replace(testParents); err != nil {
			t.Error(err)
		}
		grant(t, s, "bob", "editor", "root")
		revoke(t, s, "bob", "editor", "root")
		if err := s.enforcer.LoadPolicy(); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}

// The enforcer asks for every role in the policy, so the cost of a check grows
// with their number and with the roles of the user.
func BenchmarkEnforce(b *testing.B) {
	for _, n := range []struct{ policy, user int }{{1, 1}, {10, 1}, {100, 10}} {
		for name, opts := range map[string][]Option{
			"no tree": nil,
			"depth 8": {WithAncestors(newTree(b, chain(8)).Ancestors)},
		} {
			b.Run(fmt.Sprintf("%d roles, user has %d, %s", n.policy, n.user, name), func(b *testing.B) {
				s := newTreeService(b, opts...)
				for i := 1; i < n.policy; i++ {
					if _, err := s.AddPolicy(context.Background(), PolicyRow{Subject: Subject(fmt.Sprint("role", i)), Domain: "*", Resource: "/y", Action: "GET"}); err != nil {
						b.Fatal(err)
					}
				}
				grant(b, s, "alice", "editor", "7")
				for i := 1; i < n.user; i++ {
					grant(b, s, "alice", Subject(fmt.Sprint("other", i)), "7")
				}
				for b.Loop() {
					if ok, err := s.Enforce(context.Background(), "alice", "7", "/x", "GET"); err != nil || !ok {
						b.Fatal(ok, err)
					}
				}
			})
		}
	}
}
