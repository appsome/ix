package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
	"github.com/appsome/ix/runtime/tenancy"

	"example.com/acme/widgets/internal/datastore/pkg/db"
	"example.com/acme/widgets/internal/datastore/pkg/gadget"
)

var ctx = context.Background()

// Orgs: b and c are below a, d is below c, x is another root, and nobody put z.
const (
	a = "0193b2c4-1f2e-7c3d-8a4b-00000000000a"
	b = "0193b2c4-1f2e-7c3d-8a4b-00000000000b"
	c = "0193b2c4-1f2e-7c3d-8a4b-00000000000c"
	d = "0193b2c4-1f2e-7c3d-8a4b-00000000000d"
	x = "0193b2c4-1f2e-7c3d-8a4b-0000000000ff"
	z = "0193b2c4-1f2e-7c3d-8a4b-0000000000ee"
)

// open makes the tables of the block, and of the entity gadget, as schema.sql has them.
// It needs a database: IX_TEST_DSN.
func open(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("IX_TEST_DSN")
	if dsn == "" {
		t.Skip("IX_TEST_DSN is not set")
	}
	database, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	schema, err := os.ReadFile("../datastore/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, line := range strings.Split(string(schema), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			code = append(code, line)
		}
	}
	ddl := "DROP TABLE IF EXISTS gadgets, tenant_hostnames, tenants;"
	for _, statement := range strings.Split(strings.Join(code, "\n"), ";") {
		if strings.Contains(statement, "tenant") || strings.Contains(statement, "gadgets") {
			ddl += statement + ";"
		}
	}
	if _, err := database.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return New(database)
}

// doc is the document of the last of orgs, which are its ancestors from the root.
func doc(slug string, orgs ...string) (string, tenancy.PutInput) {
	labels := make([]string, len(orgs))
	for i, org := range orgs {
		labels[i], _ = tenancy.OrgLabel(org)
	}
	in := tenancy.PutInput{Path: strings.Join(labels, "."), Slug: slug}
	if len(orgs) > 1 {
		in.ParentID = orgs[len(orgs)-2]
	}
	return orgs[len(orgs)-1], in
}

func put(t *testing.T, s *Store, slug string, orgs ...string) tenancy.PutResult {
	t.Helper()
	org, in := doc(slug, orgs...)
	res, err := s.Put(ctx, org, in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func tree(t *testing.T, s *Store) {
	t.Helper()
	put(t, s, "org-a", a)
	put(t, s, "org-b", a, b)
	put(t, s, "org-c", a, c)
	put(t, s, "org-d", a, c, d)
	put(t, s, "org-x", x)
}

func get(t *testing.T, s *Store, org string) tenancy.Tenant {
	t.Helper()
	got, err := s.Get(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// below is SubtreeIDs, in the order of the ids.
func below(t *testing.T, s *Store, org string) []string {
	t.Helper()
	got, err := s.SubtreeIDs(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	return got
}

func TestTheTree(t *testing.T) {
	s := open(t)
	tree(t, s)
	for org, want := range map[string][]string{a: {a, b, c, d}, c: {c, d}, d: {d}, x: {x}, z: nil, "no id": nil} {
		if got := below(t, s, org); !slices.Equal(got, want) {
			t.Errorf("below %s: %v, want %v", org, got, want)
		}
	}
	for _, q := range []struct {
		org, target string
		want        bool
	}{{a, a, true}, {a, d, true}, {c, d, true}, {c, a, false}, {c, b, false}, {a, x, false}, {d, c, false}, {a, z, false}, {z, z, false}, {a, "no id", false},
		// Only an id in the stored form is a tenant: a caller goes on with it as written.
		{a, strings.ToUpper(d), false}, {a, strings.ReplaceAll(d, "-", ""), false}, {strings.ToUpper(a), d, true}} {
		if got, err := s.InSubtree(ctx, q.org, q.target); got != q.want || err != nil {
			t.Errorf("%s below %s: %v (%v)", q.target, q.org, got, err)
		}
	}
	parents, err := s.Parents(ctx)
	if err != nil || len(parents) != 3 || parents[b] != a || parents[c] != a || parents[d] != c {
		t.Errorf("parents: %v (%v)", parents, err)
	}

	// A child can arrive without its parent, and is still below it.
	const orphan = "0193b2c4-1f2e-7c3d-8a4b-0000000000aa"
	put(t, s, "orphan", z, orphan)
	if got := below(t, s, z); !slices.Equal(got, []string{orphan}) {
		t.Errorf("below an org that is no tenant here: %v", got)
	}
	if in, err := s.InSubtree(ctx, z, orphan); !in || err != nil {
		t.Errorf("the orphan below its parent: %v (%v)", in, err)
	}

	// A tenant that moves takes those below it along at once: the tree is the parent of
	// each tenant. d keeps its path until the platform puts it too, and that changes
	// nothing for who sees d.
	put(t, s, "org-c", x, c)
	if got := get(t, s, c); got.ParentID != x || !strings.HasPrefix(got.Path, get(t, s, x).Path+".") {
		t.Errorf("after the move: %+v", got)
	}
	if got := get(t, s, d); !strings.HasPrefix(got.Path, get(t, s, a).Path+".") {
		t.Errorf("the path of d was rewritten: %s", got.Path)
	}
	if got := below(t, s, x); !slices.Equal(got, []string{c, d, x}) {
		t.Errorf("below x: %v", got)
	}
	if got := below(t, s, a); !slices.Equal(got, []string{a, b}) {
		t.Errorf("below a: %v", got)
	}
	// The tree of authz, filled from the same tenants, says the same for every pair.
	var roles authz.Tree
	if parents, err = s.Parents(ctx); err != nil || roles.Replace(parents) != nil {
		t.Fatalf("parents: %v (%v)", parents, err)
	}
	for _, org := range []string{a, b, c, d, x} {
		for _, target := range []string{a, b, c, d, x} {
			if got, err := s.InSubtree(ctx, org, target); got != roles.IsAncestorOrSelf(org, target) || err != nil {
				t.Errorf("%s below %s: %v (%v), and the tree of authz says %v", target, org, got, err, !got)
			}
		}
	}

	// A tenant whose parent has not arrived is not below the orgs further up, until
	// the parent says where it is.
	const middle, late = "0193b2c4-1f2e-7c3d-8a4b-0000000000a1", "0193b2c4-1f2e-7c3d-8a4b-0000000000a2"
	put(t, s, "late", a, middle, late)
	if got := below(t, s, a); !slices.Equal(got, []string{a, b}) {
		t.Errorf("below a, before the parent of the late one: %v", got)
	}
	if in, _ := s.InSubtree(ctx, a, late); in {
		t.Error("the late one is below a before its parent arrived")
	}
	put(t, s, "middle", a, middle)
	if got := below(t, s, a); !slices.Equal(got, []string{a, b, middle, late}) {
		t.Errorf("below a, after it: %v", got)
	}

	// A tenant that is being purged, or is purged, is not one a caller can reach. Those
	// below it are.
	for _, status := range []tenancy.Status{tenancy.StatusPurging, tenancy.StatusPurged} {
		if _, err := s.db.Exec("UPDATE tenants SET status = $1 WHERE org_id = $2", string(status), middle); err != nil {
			t.Fatal(err)
		}
		if got := below(t, s, a); !slices.Equal(got, []string{a, b, late}) {
			t.Errorf("below a, with a %s tenant: %v", status, got)
		}
		if got := below(t, s, middle); !slices.Equal(got, []string{late}) {
			t.Errorf("below the %s tenant: %v", status, got)
		}
		for target, want := range map[string]bool{middle: false, late: true} {
			if in, err := s.InSubtree(ctx, a, target); in != want || err != nil {
				t.Errorf("%s below a, with a %s tenant: %v (%v)", target, status, in, err)
			}
		}
	}
}

// Two tenants that each have the other as their parent, as between two puts that turn
// a tree over: the walks end.
func TestACircleOfParentsEnds(t *testing.T) {
	s := open(t)
	put(t, s, "org-a", b, a)
	put(t, s, "org-b", a, b)
	put(t, s, "org-x", x)
	soon, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	got, err := s.SubtreeIDs(soon, a)
	if slices.Sort(got); err != nil || !slices.Equal(got, []string{a, b}) {
		t.Errorf("below a: %v (%v)", got, err)
	}
	for target, want := range map[string]bool{b: true, x: false} {
		if in, err := s.InSubtree(soon, a, target); in != want || err != nil {
			t.Errorf("%s below a: %v (%v)", target, in, err)
		}
	}
	if in, err := s.InSubtree(soon, x, a); in || err != nil {
		t.Errorf("a below x: %v (%v)", in, err)
	}
}

func TestThePutRules(t *testing.T) {
	s := open(t)
	org, in := doc("org-a", a)
	in.OrgKey, in.Hostnames = "acme1", []string{"B.Example.", "a.example:443", "a.example"}
	in.Parties = []byte(`[{"id":"p1"}]`)
	in.Entitlements, in.EntitlementsVersion = []byte(`{"version":2,"features":{"x":true}}`), 2
	first, err := s.Put(ctx, org, in)
	if err != nil || !first.Created || !first.EntitlementsApplied || first.ConfigApplied {
		t.Fatalf("the first put: %+v (%v)", first, err)
	}
	if got := first.Tenant; got.Status != tenancy.StatusActive || got.OrgKey != "acme1" || got.OrgID != a ||
		!slices.Equal(got.Hostnames, []string{"a.example", "b.example"}) || string(got.Config) != "{}" || got.ConfigVersion != 0 {
		t.Errorf("stored as %+v", got)
	}
	if got := get(t, s, strings.ToUpper(a)); !slices.Equal(got.Hostnames, first.Tenant.Hostnames) || got.EntitlementsVersion != 2 {
		t.Errorf("read as %+v", got)
	}

	second, err := s.Put(ctx, strings.ToUpper(a), in)
	if err != nil || second.Created || !second.Tenant.UpdatedAt.After(first.Tenant.UpdatedAt) || !second.Tenant.CreatedAt.Equal(first.Tenant.CreatedAt) {
		t.Errorf("the same put again: %+v (%v)", second, err)
	}

	// Each of the two documents is replaced unless what is stored is newer.
	for _, step := range []struct {
		entitlements, config   string
		entVersion, cfgVersion int64
		entApplied, cfgApplied bool
		wantEnt, wantCfg       int64
	}{
		{`{"version":1}`, `{"version":5}`, 1, 5, false, true, 2, 5}, // older entitlements are ignored
		{`{"version":2,"n":1}`, `{"version":4}`, 2, 4, true, false, 2, 5},
		{`{"version":3}`, "", 3, 0, true, false, 3, 5}, // no config in the document
		{"", "", 0, 0, false, false, 3, 5},
	} {
		in.Entitlements, in.EntitlementsVersion = nil, step.entVersion
		in.Config, in.ConfigVersion = nil, step.cfgVersion
		if step.entitlements != "" {
			in.Entitlements = []byte(step.entitlements)
		}
		if step.config != "" {
			in.Config = []byte(step.config)
		}
		res, err := s.Put(ctx, org, in)
		if err != nil || res.EntitlementsApplied != step.entApplied || res.ConfigApplied != step.cfgApplied ||
			res.Tenant.EntitlementsVersion != step.wantEnt || res.Tenant.ConfigVersion != step.wantCfg {
			t.Errorf("%+v: applied %v %v, stored %d %d (%v)", step, res.EntitlementsApplied, res.ConfigApplied,
				res.Tenant.EntitlementsVersion, res.Tenant.ConfigVersion, err)
		}
	}
	if got := get(t, s, a); !strings.Contains(string(got.Entitlements), "3") || !strings.Contains(string(got.Config), "5") {
		t.Errorf("the documents: %s %s", got.Entitlements, got.Config)
	}

	// A version without its document is the version of nothing: it does not keep a
	// later document out.
	early, in2 := doc("early", z)
	in2.EntitlementsVersion, in2.ConfigVersion = 7, 7
	if res, err := s.Put(ctx, early, in2); err != nil || res.Tenant.EntitlementsVersion != 0 || res.Tenant.ConfigVersion != 0 {
		t.Errorf("versions without documents: %+v (%v)", res.Tenant, err)
	}
	in2.Entitlements, in2.EntitlementsVersion = []byte(`{"version":5}`), 5
	if res, err := s.Put(ctx, early, in2); err != nil || !res.EntitlementsApplied || res.Tenant.EntitlementsVersion != 5 {
		t.Errorf("the first entitlements: %+v (%v)", res, err)
	}
	if _, err := s.db.Exec("DELETE FROM tenants WHERE org_id = $1", early); err != nil {
		t.Fatal(err)
	}

	// What a refused put would change stays.
	before := get(t, s, a)
	put(t, s, "org-x", x)
	refused := func(what string, want error, org string, change func(*tenancy.PutInput)) {
		t.Helper()
		_, bad := doc("org-a", a)
		bad.OrgKey, bad.Hostnames = "acme1", []string{"new.example"}
		if org != a {
			_, bad = doc("other", org)
		}
		change(&bad)
		if _, err := s.Put(ctx, org, bad); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
		if after := get(t, s, a); fmt.Sprintf("%+v", after) != fmt.Sprintf("%+v", before) {
			t.Errorf("%s changed the tenant: %+v", what, after)
		}
	}
	refused("another slug", tenancy.ErrImmutable, a, func(in *tenancy.PutInput) { in.Slug = "renamed" })
	refused("another org key", tenancy.ErrImmutable, a, func(in *tenancy.PutInput) { in.OrgKey = "other1" })
	refused("no org key", tenancy.ErrImmutable, a, func(in *tenancy.PutInput) { in.OrgKey = "" })
	refused("the slug of another tenant", tenancy.ErrConflict, z, func(in *tenancy.PutInput) { in.Slug = "org-a" })
	refused("the org key of another tenant", tenancy.ErrConflict, z, func(in *tenancy.PutInput) { in.OrgKey = "acme1" })
	refused("the hostname of another tenant", tenancy.ErrConflict, z, func(in *tenancy.PutInput) { in.Hostnames = []string{"A.example"} })
	refused("a bad slug", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Slug = "No" })
	refused("a path of another org", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Path = before.Path })
	refused("too many hostnames", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) {
		for i := range tenancy.MaxHostnames + 1 {
			in.Hostnames = append(in.Hostnames, fmt.Sprintf("h%d.example", i))
		}
	})
	refused("parties that are no array", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Parties = []byte(`{}`) })
	refused("a config that is no object", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Config = []byte(`[]`) })
	refused("a URL as a hostname", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Hostnames = []string{"https://z.example"} })
	// jsonb cannot store the character U+0000: that is a bad document, and no failure.
	refused("a NUL in the parties", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Parties = []byte(`[{"name":"a\u0000b"}]`) })
	refused("a NUL in a name of the config", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Config = []byte(`{"a\u0000":1}`) })
	refused("a NUL in the entitlements", tenancy.ErrInvalid, z, func(in *tenancy.PutInput) { in.Entitlements = []byte(`{"features":{"x":["\u0000"]}}`) })
	if _, err := s.Put(ctx, "no id", in); !errors.Is(err, tenancy.ErrInvalid) {
		t.Errorf("an org id that is no UUID: %v", err)
	}
	for _, org := range []string{z, "no id"} {
		if _, err := s.Get(ctx, org); !errors.Is(err, tenancy.ErrNotFound) {
			t.Errorf("%s exists after refused puts (%v)", org, err)
		}
	}
	// The hostname that a refused put of x asked for is still free, and x has none.
	if got := get(t, s, x); len(got.Hostnames) != 0 {
		t.Errorf("x has %v", got.Hostnames)
	}

	// A tenant whose data is being deleted does not come back.
	for _, status := range []tenancy.Status{tenancy.StatusPurging, tenancy.StatusPurged} {
		if _, err := s.db.Exec("UPDATE tenants SET status = $1 WHERE org_id = $2", string(status), x); err != nil {
			t.Fatal(err)
		}
		_, again := doc("org-x", x)
		if _, err := s.Put(ctx, x, again); !errors.Is(err, tenancy.ErrGone) {
			t.Errorf("a put of a %s tenant: %v", status, err)
		}
	}
	// A suspended one is put as before, and stays suspended.
	if _, err := s.db.Exec("UPDATE tenants SET status = 'suspended' WHERE org_id = $1", a); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Put(ctx, org, in); err != nil || res.Tenant.Status != tenancy.StatusSuspended {
		t.Errorf("a put of a suspended tenant: %+v (%v)", res.Tenant, err)
	}
}

// An older document that comes late, as a retry or from a slower sender, does not undo
// the one that came after it.
func TestAnOlderDocumentChangesNothing(t *testing.T) {
	s := open(t)
	put(t, s, "org-a", a)
	put(t, s, "org-x", x)
	version := func(n int64, host string, orgs ...string) tenancy.PutResult {
		t.Helper()
		org, in := doc("org-c", orgs...)
		in.Version, in.Hostnames = n, []string{host}
		in.Entitlements, in.EntitlementsVersion = []byte(fmt.Sprintf(`{"version":%d}`, n)), n
		res, err := s.Put(ctx, org, in)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := version(1, "old.example", a, c); !res.Created || res.Stale || res.Tenant.Version != 1 {
		t.Errorf("the first document: %+v", res)
	}
	if res := version(2, "new.example", x, c); res.Stale || res.Tenant.Version != 2 || res.Tenant.ParentID != x {
		t.Errorf("the second document: %+v", res)
	}
	moved := get(t, s, c)
	late := version(1, "old.example", a, c)
	if !late.Stale || late.Created || late.EntitlementsApplied || fmt.Sprintf("%+v", late.Tenant) != fmt.Sprintf("%+v", moved) {
		t.Errorf("the first document again: %+v, stored was %+v", late, moved)
	}
	if got := get(t, s, c); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", moved) {
		t.Errorf("the first document again changed the tenant: %+v", got)
	}
	if got := below(t, s, a); !slices.Equal(got, []string{a}) {
		t.Errorf("below a: %v", got)
	}
	// The same version again replaces, as a retry of the newest document does.
	if res := version(2, "newer.example", x, c); res.Stale || !slices.Equal(res.Tenant.Hostnames, []string{"newer.example"}) {
		t.Errorf("the second document again: %+v", res)
	}
	// A document without a version is older than one with.
	if res := version(0, "none.example", a, c); !res.Stale {
		t.Errorf("a document without a version: %+v", res)
	}
}

// Two tenants that each ask for a hostname of the other: both are told of a conflict,
// whether the puts run one after the other or wait for each other in the database.
func TestTwoTenantsSwapHostnames(t *testing.T) {
	s := open(t)
	host := map[string]string{a: "one.example", x: "two.example"}
	for org, h := range host {
		_, in := doc("org-"+org[len(org)-2:], org)
		in.Hostnames = []string{h}
		if _, err := s.Put(ctx, org, in); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		var both sync.WaitGroup
		for org, other := range map[string]string{a: x, x: a} {
			both.Go(func() {
				_, in := doc("org-"+org[len(org)-2:], org)
				in.Hostnames = []string{host[other]}
				if _, err := s.Put(ctx, org, in); !errors.Is(err, tenancy.ErrConflict) {
					t.Errorf("a put that asks for the hostname of %s: %v", other, err)
				}
			})
		}
		both.Wait()
	}
	for org, h := range host {
		if got := get(t, s, org); !slices.Equal(got.Hostnames, []string{h}) {
			t.Errorf("%s has %v", org, got.Hostnames)
		}
	}
}

func TestPutsAtTheSameTime(t *testing.T) {
	s := open(t)
	const puts = 20
	// More than one tenant: the first round also opens the connections, and is slow.
	for _, org := range []string{a, x, z} {
		var created atomic.Int32
		var all sync.WaitGroup
		for version := int64(1); version <= puts; version++ {
			all.Go(func() {
				_, in := doc("org-"+org[len(org)-2:], org)
				in.Entitlements, in.EntitlementsVersion = []byte(fmt.Sprintf(`{"version":%d}`, version)), version
				in.Config, in.ConfigVersion = []byte(fmt.Sprintf(`{"version":%d}`, puts+1-version)), puts+1-version
				in.Hostnames = []string{fmt.Sprintf("h%d.%s.example", version, org)}
				res, err := s.Put(ctx, org, in)
				if err != nil {
					t.Error(err)
				}
				if res.Created {
					created.Add(1)
				}
			})
		}
		all.Wait()
		got := get(t, s, org)
		if got.EntitlementsVersion != puts || got.ConfigVersion != puts || created.Load() != 1 || len(got.Hostnames) != 1 {
			t.Errorf("after %d puts: versions %d and %d, created %d times, hostnames %v", puts,
				got.EntitlementsVersion, got.ConfigVersion, created.Load(), got.Hostnames)
		}
		if !strings.Contains(string(got.Entitlements), fmt.Sprint(puts)) {
			t.Errorf("the entitlements are %s", got.Entitlements)
		}
	}
}

func as(org string, scope auth.OrgScope) context.Context {
	return auth.WithPrincipal(ctx, &auth.Principal{Subject: "user:ada", OrgID: org, OrgScope: scope})
}

// An entity made with --tenant: a request sees the rows of its orgs, and no others.
func TestAnEntityOfATenant(t *testing.T) {
	s := open(t)
	tree(t, s)
	gadgets := gadget.NewRepository(db.New(s.db), s.Scope())
	make := func(who context.Context, org, name string) db.Gadget {
		t.Helper()
		g, err := gadgets.CreateGadget(who, org, name)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	ofA := make(as(a, auth.OrgScopeSelf), "", "of a")
	ofB := make(as(b, auth.OrgScopeSelf), "", "of b")
	ofD := make(as(a, auth.OrgScopeSubtree), d, "of d")
	make(as(x, auth.OrgScopeSubtree), strings.ToUpper(x), "of x")
	if ofA.OrgID.String() != a || ofB.OrgID.String() != b || ofD.OrgID.String() != d {
		t.Errorf("made in %s, %s and %s", ofA.OrgID, ofB.OrgID, ofD.OrgID)
	}

	for _, who := range []struct {
		ctx  context.Context
		sees []string
	}{
		{as(a, auth.OrgScopeSelf), []string{"of a"}},
		{as(a, auth.OrgScopeSubtree), []string{"of a", "of b", "of d"}},
		{as(c, auth.OrgScopeSubtree), []string{"of d"}},
		{as(b, auth.OrgScopeSubtree), []string{"of b"}},
		{as(z, auth.OrgScopeSubtree), nil},
		{ctx, nil},
	} {
		list, err := gadgets.ListGadget(who.ctx, db.ListGadgetParams{OrderBy: "name", PageLimit: 10})
		var names []string
		for _, g := range list {
			names = append(names, g.Name)
		}
		n, err2 := gadgets.CountGadget(who.ctx)
		if err != nil || err2 != nil || !slices.Equal(names, who.sees) || int(n) != len(who.sees) {
			t.Errorf("sees %v, counts %d (%v, %v), want %v", names, n, err, err2, who.sees)
		}
	}

	// The row of another org does not exist: not for a read, a change or a delete.
	stranger := as(b, auth.OrgScopeSubtree)
	if _, err := gadgets.GetGadget(stranger, ofA.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a read: %v", err)
	}
	if _, err := gadgets.UpdateGadget(stranger, ofA.ID, "taken"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a change: %v", err)
	}
	if err := gadgets.DeleteGadget(stranger, ofA.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a delete: %v", err)
	}
	if got, err := gadgets.GetGadget(as(a, auth.OrgScopeSelf), ofA.ID); err != nil || got.Name != "of a" {
		t.Errorf("the row afterwards: %+v (%v)", got, err)
	}
	for _, who := range []context.Context{as(b, auth.OrgScopeSubtree), as(a, auth.OrgScopeSelf), ctx} {
		if _, err := gadgets.CreateGadget(who, d, "planted"); !errors.Is(err, tenancy.ErrOutOfScope) {
			t.Errorf("a row made in an org out of scope: %v", err)
		}
	}
	if _, err := gadgets.CreateGadget(ctx, "", "of nobody"); !errors.Is(err, tenancy.ErrOutOfScope) {
		t.Errorf("a row made without a principal: %v", err)
	}

	// The owner, and whoever is above it, can.
	if got, err := gadgets.UpdateGadget(as(a, auth.OrgScopeSubtree), ofD.ID, "renamed"); err != nil || got.Name != "renamed" {
		t.Errorf("a change from above: %+v (%v)", got, err)
	}
	if err := gadgets.DeleteGadget(as(d, auth.OrgScopeSelf), ofD.ID); err != nil {
		t.Errorf("a delete by the owner: %v", err)
	}
}

func TestATenantIsFoundByItsHostNameAndHasAStatus(t *testing.T) {
	s := open(t)
	org, in := doc("org-a", a)
	in.Hostnames = []string{"a.example.com", "shop.a.example.com"}
	if _, err := s.Put(ctx, org, in); err != nil {
		t.Fatal(err)
	}
	put(t, s, "org-x", x)
	for host, want := range map[string]string{
		"a.example.com": a, "A.Example.com:8443": a, "shop.a.example.com.": a,
		"x.example.com": "", "example.com": "", "": "", "a.example.com\x00": "", "a.example.com%": "",
	} {
		got, err := s.GetByHostname(ctx, host)
		if want == "" && !errors.Is(err, tenancy.ErrNotFound) || want != "" && (err != nil || got.OrgID != want || len(got.Hostnames) != 2 || got.Slug != "org-a") {
			t.Errorf("host %q: %+v (%v)", host, got, err)
		}
	}

	for org, want := range map[string]tenancy.Status{a: tenancy.StatusActive, strings.ToUpper(a): tenancy.StatusActive, z: "", "no id": ""} {
		got, err := s.Status(ctx, org)
		if got != want || (want == "") != errors.Is(err, tenancy.ErrNotFound) {
			t.Errorf("status of %s: %q (%v)", org, got, err)
		}
	}
	if _, err := s.SetStatus(ctx, a, tenancy.StatusSuspended); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Status(ctx, a); got != tenancy.StatusSuspended || err != nil {
		t.Errorf("status after a suspension: %q (%v)", got, err)
	}
	// A tenant that is not active keeps its host names: the caller looks at the status.
	if got, err := s.GetByHostname(ctx, "a.example.com"); err != nil || got.Status != tenancy.StatusSuspended {
		t.Errorf("a suspended tenant by its host: %+v (%v)", got, err)
	}
}

// Every query of the entity that reads or changes a row is limited to the orgs.
func TestEveryQueryOfTheEntityHasTheOrgs(t *testing.T) {
	queries, err := os.ReadFile("../datastore/queries/gadget.sql")
	if err != nil {
		t.Fatal(err)
	}
	statements := strings.Split(string(queries), "-- name: ")[1:]
	if len(statements) != 6 {
		t.Fatalf("%d queries", len(statements))
	}
	for _, statement := range statements {
		name, _, _ := strings.Cut(statement, " ")
		if name != "CreateGadget" && !strings.Contains(statement, "org_id = ANY(") {
			t.Errorf("%s is not limited to the orgs of the request", name)
		}
	}
}
