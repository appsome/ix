package tenants

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/auth/authtest"
	"github.com/appsome/ix/runtime/tenancy"
	"github.com/appsome/ix/runtime/tenancy/controlplane"

	"example.com/acme/widgets/internal/datastore/pkg/db"
	"example.com/acme/widgets/internal/datastore/pkg/gadget"
)

// platform calls the control plane over the store, as the platform does.
type platform struct {
	t       *testing.T
	handler http.Handler
	token   string
}

func newPlatform(t *testing.T, s *Store) *platform {
	t.Helper()
	return newPlatformOf(t, s, Manifest("widgets"))
}

func newPlatformOf(t *testing.T, s *Store, manifest controlplane.Manifest) *platform {
	t.Helper()
	issuer := authtest.NewPlatform(t, "https://platform.test")
	h, err := controlplane.New(controlplane.Options{Verifier: issuer.Verifier(t, "widgets"), Manifest: manifest, Tenants: s})
	if err != nil {
		t.Fatal(err)
	}
	return &platform{t, h, issuer.ServiceToken(t, "widgets", "console", "widgets.tenant.manage")}
}

// call returns the status, the body as a document, and the ETag.
func (p *platform) call(method, path, body string) (int, map[string]any, string) {
	p.t.Helper()
	req := httptest.NewRequest(method, controlplane.BasePath+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+p.token)
	rec := httptest.NewRecorder()
	p.handler.ServeHTTP(rec, req)
	var doc map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			p.t.Fatalf("%s %s: %q: %v", method, path, rec.Body, err)
		}
	}
	return rec.Code, doc, rec.Header().Get("ETag")
}

func (p *platform) want(method, path, body string, status int, key, value string) map[string]any {
	p.t.Helper()
	got, doc, _ := p.call(method, path, body)
	if got != status || key != "" && doc[key] != value {
		p.t.Fatalf("%s %s: got %d %v, want %d with %s=%s", method, path, got, doc, status, key, value)
	}
	return doc
}

func body(slug, more string, orgs ...string) string {
	_, in := doc(slug, orgs...)
	b := `{"path": "` + in.Path + `", "slug": "` + slug + `"`
	if in.ParentID != "" {
		b += `, "parent_id": "` + in.ParentID + `"`
	}
	return b + more + `}`
}

func TestThePlatformProvisionsATenant(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)

	state := p.want("PUT", "/tenants/"+a, body("org-a", `, "hostnames": ["A.example.com:443"], "entitlements": {"version": 2, "features": {"x": true}}`, a), 200, "status", "active")
	if state["org_id"] != a || state["entitlements_version"] != float64(2) || state["config_version"] != float64(0) {
		t.Fatalf("state %v", state)
	}
	if got := get(t, s, a); len(got.Hostnames) != 1 || got.Hostnames[0] != "a.example.com" {
		t.Fatalf("hostnames %v", got.Hostnames)
	}
	// The same document again is no error, and a child may come with its parent there.
	p.want("PUT", "/tenants/"+a, body("org-a", "", a), 200, "status", "active")
	p.want("PUT", "/tenants/"+b, body("org-b", "", a, b), 200, "status", "active")

	// What the store refuses, in the words of the spec.
	p.want("PUT", "/tenants/"+a, body("other", "", a), 409, "error", "immutable_field")
	p.want("PUT", "/tenants/"+x, body("org-a", "", x), 409, "error", "conflict")
	p.want("PUT", "/tenants/"+x, body("org-x", `, "hostnames": ["a.example.com"]`, x), 200, "status", "active") // a has none now
	p.want("PUT", "/tenants/"+c, body("org-c", `, "hostnames": ["a.example.com"]`, a, c), 409, "error", "conflict")
	p.want("PUT", "/tenants/"+c, body("org-c", "", a, b), 400, "field", "path")
	p.want("PUT", "/tenants/"+c, body("C", "", a, c), 400, "field", "slug")
	p.want("PUT", "/tenants/"+c, body("org-c", `, "parties": [{"name": "a\u0000b"}]`, a, c), 400, "field", "parties")
	// Half of a surrogate pair is JSON, and the database does not take it.
	p.want("PUT", "/tenants/"+c, body("org-c", `, "parties": [{"name": "a\ud83db"}]`, a, c), 400, "field", "body")
	if _, err := s.Get(ctx, c); !errors.Is(err, tenancy.ErrNotFound) {
		t.Fatalf("a refused document made a tenant: %v", err)
	}
}

// A document that arrives late, as a retry does, does not undo the one after it.
func TestThePlatformSendsAnOlderDocumentLate(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)
	p.want("PUT", "/tenants/"+a, body("org-a", "", a), 200, "", "")
	p.want("PUT", "/tenants/"+x, body("org-x", "", x), 200, "", "")
	first := body("org-c", `, "version": 1, "hostnames": ["old.example"]`, a, c)
	if state := p.want("PUT", "/tenants/"+c, first, 200, "", ""); state["version"] != float64(1) {
		t.Fatalf("state %v", state)
	}
	p.want("PUT", "/tenants/"+c, body("org-c", `, "version": 2, "hostnames": ["new.example"]`, x, c), 200, "", "")
	// The answer is the stored state, so the platform sees that it was older.
	if state := p.want("PUT", "/tenants/"+c, first, 200, "", ""); state["version"] != float64(2) {
		t.Fatalf("state after the late document: %v", state)
	}
	if got := get(t, s, c); got.ParentID != x || len(got.Hostnames) != 1 || got.Hostnames[0] != "new.example" {
		t.Fatalf("the late document changed the tenant: %+v", got)
	}
	p.want("PUT", "/tenants/"+c, body("org-c", `, "version": -1`, x, c), 400, "field", "version")
}

func TestThePlatformSuspendsResumesAndCancels(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)
	put(t, s, "org-a", a)
	created := get(t, s, a).UpdatedAt

	p.want("POST", "/tenants/"+a+":suspend", "", 200, "status", "suspended")
	suspended := get(t, s, a).UpdatedAt
	if !suspended.After(created) {
		t.Fatalf("updated_at did not move with the status: %v, %v", created, suspended)
	}
	// Again changes nothing, not even updated_at.
	p.want("POST", "/tenants/"+a+":suspend", "", 200, "status", "suspended")
	if again := get(t, s, a).UpdatedAt; !again.Equal(suspended) {
		t.Fatalf("updated_at moved without a change: %v, %v", suspended, again)
	}
	p.want("POST", "/tenants/"+a+":cancel", "", 200, "status", "cancelled")
	// A cancelled tenant is not suspended: only a resume takes the cancellation back.
	p.want("POST", "/tenants/"+a+":suspend", "", 200, "status", "cancelled")
	p.want("POST", "/tenants/"+a+":resume", "", 200, "status", "active")
	p.want("POST", "/tenants/"+a+":cancel", "", 200, "status", "cancelled")
	// A put does not change the status.
	p.want("PUT", "/tenants/"+a, body("org-a", "", a), 200, "status", "cancelled")

	p.want("POST", "/tenants/"+z+":suspend", "", 404, "error", "tenant_not_found")

	// A tenant that is being purged, or is purged, is not there any more.
	for _, gone := range []string{"purging", "purged"} {
		if _, err := s.db.Exec(`UPDATE tenants SET status = $1 WHERE org_id = $2`, gone, a); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"suspend", "resume", "cancel"} {
			p.want("POST", "/tenants/"+a+":"+action, "", 404, "error", "tenant_not_found")
		}
		p.want("GET", "/tenants/"+a+"/entitlements", "", 404, "error", "tenant_not_found")
		p.want("PUT", "/tenants/"+a, body("org-a", "", a), 409, "error", "tenant_purged")
		if got := get(t, s, a).Status; string(got) != gone {
			t.Fatalf("a %s tenant is %s now", gone, got)
		}
	}
	if _, err := s.SetStatus(ctx, a, tenancy.StatusPurged); err == nil || errors.Is(err, tenancy.ErrNotFound) {
		t.Fatalf("SetStatus sets a status that only a purge sets: %v", err)
	}
}

// A tenant that is not active reads, and changes nothing, from the moment the platform
// says so until it resumes the tenant.
func TestATenantThatIsNotActiveChangesNothing(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)
	tree(t, s)
	gadgets := gadget.NewRepository(db.New(s.db), s.Scope())
	owner, above, stranger := as(d, auth.OrgScopeSelf), as(a, auth.OrgScopeSubtree), as(b, auth.OrgScopeSubtree)
	row, err := gadgets.CreateGadget(owner, "", "of d")
	if err != nil {
		t.Fatal(err)
	}
	writes := func(who context.Context) []error {
		_, made := gadgets.CreateGadget(who, d, "more")
		_, changed := gadgets.UpdateGadget(who, row.ID, "changed")
		return []error{made, changed, gadgets.DeleteGadget(who, row.ID)}
	}
	refused := func(when string, who context.Context) {
		t.Helper()
		for i, err := range writes(who) {
			if tenancy.ErrorCode(err) != "tenant_suspended" {
				t.Errorf("%s, write %d: %v", when, i, err)
			}
		}
		if got, err := gadgets.GetGadget(who, row.ID); err != nil || got.Name != "of d" {
			t.Errorf("%s: reads %+v (%v)", when, got, err)
		}
	}

	for _, action := range []string{"suspend", "cancel"} {
		p.want("POST", "/tenants/"+d+":"+action, "", 200, "", "")
		refused(action+", the owner", owner)
		refused(action+", from above", above)
		// Who may not see the tenant does not learn its status.
		if _, err := gadgets.UpdateGadget(stranger, row.ID, "taken"); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s, a stranger: %v", action, err)
		}
		if _, err := gadgets.CreateGadget(stranger, d, "planted"); !errors.Is(err, tenancy.ErrOutOfScope) {
			t.Errorf("%s, a stranger makes a row: %v", action, err)
		}
		// Only this tenant stops: not the one above it.
		if _, err := gadgets.CreateGadget(above, c, "of c"); err != nil {
			t.Errorf("%s: the tenant above cannot write: %v", action, err)
		}
	}
	for _, gone := range []string{"purging", "purged"} {
		if _, err := s.db.Exec(`UPDATE tenants SET status = $1 WHERE org_id = $2`, gone, d); err != nil {
			t.Fatal(err)
		}
		refused(gone+", the owner", owner)
	}

	if _, err := s.db.Exec(`UPDATE tenants SET status = 'suspended' WHERE org_id = $1`, d); err != nil {
		t.Fatal(err)
	}
	// A tenant below a suspended one goes on: the platform suspends each.
	p.want("POST", "/tenants/"+c+":suspend", "", 200, "status", "suspended")
	p.want("POST", "/tenants/"+d+":resume", "", 200, "status", "active")
	for i, err := range writes(owner) {
		if err != nil {
			t.Errorf("after the resume, write %d: %v", i, err)
		}
	}
	if _, err := gadgets.CreateGadget(above, c, "of c"); !errors.Is(err, tenancy.ErrTenantSuspended) {
		t.Errorf("a write to the suspended tenant above: %v", err)
	}
}

// A write in a transaction asks the tenants in that transaction. Asked through the
// pool, it would hold one connection and wait for a second: here there is no second.
func TestAWriteInATransactionNeedsOneConnection(t *testing.T) {
	s := open(t)
	tree(t, s)
	s.db.SetMaxOpenConns(1)
	inTx := func(who context.Context, write func(*sql.Tx, *gadget.Repository) error) error {
		t.Helper()
		who, cancel := context.WithTimeout(who, 5*time.Second)
		defer cancel()
		tx, err := s.db.BeginTx(who, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := write(tx, gadget.NewRepository(db.New(tx), s.WithTx(tx).Scope())); err != nil {
			return err
		}
		return tx.Commit()
	}
	for name, who := range map[string]context.Context{"the owner": as(d, auth.OrgScopeSelf), "from above": as(a, auth.OrgScopeSubtree)} {
		var id int64
		err := inTx(who, func(_ *sql.Tx, gadgets *gadget.Repository) error {
			row, err := gadgets.CreateGadget(who, d, "in a transaction")
			if err != nil {
				return err
			}
			id = row.ID
			if _, err := gadgets.UpdateGadget(who, id, "changed"); err != nil {
				return err
			}
			return gadgets.DeleteGadget(who, id)
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// The transaction has the status that it would write next to.
		err = inTx(who, func(tx *sql.Tx, gadgets *gadget.Repository) error {
			if _, err := s.WithTx(tx).SetStatus(who, d, tenancy.StatusSuspended); err != nil {
				return err
			}
			_, err := gadgets.CreateGadget(who, d, "of a suspended tenant")
			return err
		})
		if !errors.Is(err, tenancy.ErrTenantSuspended) {
			t.Errorf("%s, suspended in the transaction: %v", name, err)
		}
		if got, err := s.Status(ctx, d); err != nil || got != tenancy.StatusActive {
			t.Errorf("%s: after the rollback the tenant is %s (%v)", name, got, err)
		}
	}
}

func TestThePlatformSendsAConfigThatDoesNotFit(t *testing.T) {
	s := open(t)
	// A service that has no settings takes no settings.
	p := newPlatform(t, s)
	p.want("PUT", "/tenants/"+a, body("org-a", `, "config": {"version": 1}`, a), 200, "", "")
	p.want("PUT", "/tenants/"+a, body("org-a", `, "config": {"version": 2, "retention_days": 30}`, a), 400, "error", "invalid_config")

	manifest := Manifest("widgets")
	manifest.ConfigSchema = json.RawMessage(`{
		"type": "object", "additionalProperties": false,
		"properties": {"retention_days": {"type": "integer", "minimum": 1}, "region": {"enum": ["eu", "us"]}}
	}`)
	p = newPlatformOf(t, s, manifest)
	p.want("PUT", "/tenants/"+a, body("org-a", `, "config": {"version": 2, "retention_days": 30}`, a), 200, "", "")
	refused := p.want("PUT", "/tenants/"+a, body("org-a",
		`, "hostnames": ["a.example.com"], "config": {"version": 3, "retention_days": 0, "region": "moon", "colour": "red"}`, a), 400, "error", "invalid_config")
	details, _ := refused["details"].([]any)
	var fields []string
	for _, detail := range details {
		fields = append(fields, detail.(map[string]any)["field"].(string))
	}
	if !slices.Equal(fields, []string{"config.colour", "config.region", "config.retention_days"}) || refused["field"] != "config.colour" {
		t.Fatalf("the answer names %v: %v", fields, refused)
	}
	// Nothing of the refused document is stored.
	if got := get(t, s, a); got.ConfigVersion != 2 || !strings.Contains(string(got.Config), "30") || len(got.Hostnames) != 0 {
		t.Fatalf("after a refused config: version %d, %s, hostnames %v", got.ConfigVersion, got.Config, got.Hostnames)
	}
	// Entitlements that the service could not read later are refused, too.
	p.want("PUT", "/tenants/"+a, body("org-a", `, "entitlements": {"version": 1, "limits": {"gadgets": 2}}`, a), 400, "field", "entitlements.limits")
}

// The entitlements of a tenant, as an application uses them: a hard limit that two
// tenants share, and a feature.
func TestAHardLimitStopsWhatGoesBeyondIt(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)
	limit := func(value int, pool string) string {
		return fmt.Sprintf(`, "entitlements": {"version": %d, "features": {"exports": %t},
			"limits": {"gadgets": {"value": %d, "enforcement": "hard", "scope": "subtree"%s}}}`, value, pool == "", value, pool)
	}
	shared := `, "pool_org_id": "` + a + `"`
	p.want("PUT", "/tenants/"+a, body("org-a", limit(2, ""), a), 200, "", "")
	p.want("PUT", "/tenants/"+b, body("org-b", limit(2, shared), a, b), 200, "", "")

	queries := db.New(s.db)
	gadgets := gadget.NewRepository(queries, s.Scope())
	enforcer := &tenancy.Enforcer{Tenant: s.Get, Subtree: s.SubtreeIDs,
		Count: func(ctx context.Context, _ string, orgs []string) (int64, error) {
			return queries.CountGadget(ctx, orgs)
		}}
	create := func(org string) error {
		if err := enforcer.CheckLimit(ctx, org, "gadgets", 1); err != nil {
			return err
		}
		_, err := gadgets.CreateGadget(as(org, auth.OrgScopeSelf), "", "gadget")
		return err
	}
	if err := errors.Join(create(a), create(b)); err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{a, b} {
		var exceeded *tenancy.LimitExceededError
		if err := create(org); !errors.As(err, &exceeded) || tenancy.ErrorCode(err) != "entitlement_limit_exceeded" ||
			*exceeded != (tenancy.LimitExceededError{Key: "gadgets", Limit: 2, Current: 2, Requested: 1}) {
			t.Errorf("the third gadget, of %s: %v", org, err)
		}
	}
	// New entitlements apply at once.
	p.want("PUT", "/tenants/"+b, body("org-b", limit(3, shared), a, b), 200, "", "")
	if err := create(b); err != nil {
		t.Errorf("after the limit was raised: %v", err)
	}
	if err := create(a); err == nil {
		t.Error("the limit of the other tenant was raised, too")
	}

	if err := enforcer.RequireFeature(ctx, a, "exports"); err != nil {
		t.Errorf("a feature that is on: %v", err)
	}
	if err := enforcer.RequireFeature(ctx, b, "exports"); tenancy.ErrorCode(err) != "feature_not_enabled" {
		t.Errorf("a feature that is off: %v", err)
	}
}

func TestThePlatformReadsTheEntitlements(t *testing.T) {
	s := open(t)
	p := newPlatform(t, s)
	p.want("PUT", "/tenants/"+a, body("org-a", "", a), 200, "", "")
	path := "/tenants/" + a + "/entitlements"
	if _, doc, etag := p.call("GET", path, ""); etag != `"0"` || doc["version"] != float64(0) {
		t.Fatalf("a tenant without entitlements: %s %v", etag, doc)
	}
	p.want("PUT", "/tenants/"+a, body("org-a", `, "entitlements": {"version": 5, "limits": {"seats": {"value": 3}}}`, a), 200, "", "")
	// An older document is ignored, and that is no error.
	state := p.want("PUT", "/tenants/"+a, body("org-a", `, "entitlements": {"version": 4, "limits": {}}`, a), 200, "", "")
	if state["entitlements_version"] != float64(5) {
		t.Fatalf("state %v", state)
	}
	_, doc, etag := p.call("GET", path, "")
	if limits, _ := doc["limits"].(map[string]any); etag != `"5"` || limits["seats"] == nil {
		t.Fatalf("%s %v", etag, doc)
	}
}

func TestStartControlPlane(t *testing.T) {
	s := open(t)
	issuer := authtest.NewPlatform(t, "https://platform.test")
	t.Setenv("CONTROL_ADDR", "127.0.0.1:0")
	t.Setenv("TENANCY_PRODUCT", "widgets")

	// Without the keys of the platform there is no control plane, and no error.
	t.Setenv("AUTH_JWKS_URL", "")
	off, err := StartControlPlane(ctx, s.db, s)
	if err != nil || off.Addr != "" {
		t.Fatalf("without AUTH_JWKS_URL: %q, %v", off.Addr, err)
	}
	off.Wait()
	// Nor without an address: no port is opened that nobody asked for.
	t.Setenv("AUTH_JWKS_URL", issuer.JWKSURL)
	t.Setenv("CONTROL_ADDR", "")
	if off, err = StartControlPlane(ctx, s.db, s); err != nil || off.Addr != "" {
		t.Fatalf("without CONTROL_ADDR: %q, %v", off.Addr, err)
	}
	off.Wait()
	t.Setenv("CONTROL_ADDR", "127.0.0.1:0")

	if _, err := StartControlPlane(ctx, s.db, s); err == nil {
		t.Fatal("no issuer and no audience, and no error")
	}
	t.Setenv("AUTH_ISSUER", issuer.Issuer)
	t.Setenv("AUTH_AUDIENCE", "widgets")
	t.Setenv("TENANCY_PRODUCT", "Not A Product")
	if _, err := StartControlPlane(ctx, s.db, s); err == nil {
		t.Fatal("a product that is none, and no error")
	}
	t.Setenv("TENANCY_PRODUCT", "widgets")

	running, cancel := context.WithCancel(ctx)
	cp, err := StartControlPlane(running, s.db, s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cp.Addr, "127.0.0.1:") {
		t.Fatalf("it listens on %s, and CONTROL_ADDR is 127.0.0.1:0", cp.Addr)
	}
	get := func(token string) (int, string) {
		req, _ := http.NewRequest("GET", "http://"+cp.Addr+controlplane.BasePath+"/health", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	if status, _ := get(""); status != 401 {
		t.Fatalf("without a token: %d", status)
	}
	if status, _ := get(issuer.ServiceToken(t, "widgets", "console", "other.tenant.manage")); status != 403 {
		t.Fatalf("with the permission of another product: %d", status)
	}
	if status, raw := get(issuer.ServiceToken(t, "widgets", "console", "widgets.tenant.manage")); status != 200 || !strings.Contains(raw, `"database"`) {
		t.Fatalf("health: %d %s", status, raw)
	}
	// The address is taken: a second one says so and does not run without a listener.
	t.Setenv("CONTROL_ADDR", cp.Addr)
	if _, err := StartControlPlane(ctx, s.db, s); err == nil {
		t.Fatal("two listeners on one address, and no error")
	}

	cancel()
	stopped := make(chan struct{})
	go func() { cp.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("the control plane did not stop with its context")
	}
	if res, err := http.Get("http://" + cp.Addr + controlplane.BasePath + "/health"); err == nil {
		res.Body.Close()
		t.Fatalf("the control plane still answers after it stopped: %d", res.StatusCode)
	}
}
