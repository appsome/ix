package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/appsome/ix/runtime/auth/authtest"
	"github.com/appsome/ix/runtime/tenancy"
)

const (
	audience = "billing"
	org      = "0b8f3c1e-5d2a-4f6b-9c7d-1e2f3a4b5c6d"
	label    = "0b8f3c1e5d2a4f6b9c7d1e2f3a4b5c6d"
)

// fakeTenants answers with what a test put in it and notes what it was asked.
type fakeTenants struct {
	tenant tenancy.Tenant
	err    error
	put    tenancy.PutInput
	status tenancy.Status
	calls  int
}

func (f *fakeTenants) Put(_ context.Context, orgID string, in tenancy.PutInput) (tenancy.PutResult, error) {
	f.calls++
	f.put = in
	f.tenant.OrgID = orgID
	return tenancy.PutResult{Tenant: f.tenant}, f.err
}

func (f *fakeTenants) Get(context.Context, string) (tenancy.Tenant, error) { return f.tenant, f.err }

func (f *fakeTenants) SetStatus(_ context.Context, orgID string, status tenancy.Status) (tenancy.Tenant, error) {
	f.calls++
	f.status = status
	f.tenant.OrgID, f.tenant.Status = orgID, status
	return f.tenant, f.err
}

type plane struct {
	t       *testing.T
	handler http.Handler
	tenants *fakeTenants
	token   string
	spec    *specDoc
}

func newPlane(t *testing.T, checks map[string]func(context.Context) error) *plane {
	t.Helper()
	platform := authtest.NewPlatform(t, "https://platform.test")
	tenants := &fakeTenants{tenant: tenancy.Tenant{Status: tenancy.StatusActive, UpdatedAt: time.Now()}}
	h, err := New(Options{
		Verifier: platform.Verifier(t, audience),
		Manifest: Manifest{Product: "billing", Service: "billing-api", Version: "1.2.3"},
		Tenants:  tenants,
		Checks:   checks,
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &plane{t, h, tenants, platform.ServiceToken(t, audience, "console", "billing.tenant.manage"), loadSpec(t)}
}

// call sends the request with the token of the platform and checks the answer against
// the spec: the status must be one of the operation, and the body must fit its schema.
func (p *plane) call(method, path, body string, header ...string) (*http.Response, map[string]any) {
	p.t.Helper()
	res, raw := p.send(p.token, method, path, body, header...)
	p.spec.check(p.t, method, path, res.StatusCode, raw)
	var doc map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			p.t.Fatalf("%s %s: body %q: %v", method, path, raw, err)
		}
	}
	return res, doc
}

func (p *plane) send(token, method, path, body string, header ...string) (*http.Response, []byte) {
	p.t.Helper()
	req := httptest.NewRequest(method, BasePath+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Add(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	p.handler.ServeHTTP(rec, req)
	raw, _ := io.ReadAll(rec.Result().Body)
	return rec.Result(), raw
}

// expect calls and compares the status and the error code.
func (p *plane) expect(method, path, body string, status int, code, field string) map[string]any {
	p.t.Helper()
	res, doc := p.call(method, path, body)
	if res.StatusCode != status || str(doc["error"]) != code && status >= 400 || str(doc["field"]) != field {
		p.t.Fatalf("%s %s %s: got %d %v, want %d %s (field %q)", method, path, body, res.StatusCode, doc, status, code, field)
	}
	return doc
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func TestOnlyAServiceWithThePermission(t *testing.T) {
	p := newPlane(t, nil)
	platform := authtest.NewPlatform(t, "https://platform.test")
	other := authtest.NewPlatform(t, "https://other.test")
	for name, tc := range map[string]struct {
		token string
		want  int
	}{
		"no token":                        {"", 401},
		"a token of another issuer":       {other.ServiceToken(t, audience, "console", "billing.tenant.manage"), 401},
		"a key the service does not know": {platform.ServiceToken(t, audience, "console", "billing.tenant.manage"), 401},
	} {
		// Also a path that is not served: nothing is told to a caller without a token.
		for _, path := range []string{"/manifest", "/health", "/tenants/" + org + ":suspend", "/nothing"} {
			if res, _ := p.send(tc.token, "GET", path, ""); res.StatusCode != tc.want {
				t.Errorf("%s, %s: got %d, want %d", name, path, res.StatusCode, tc.want)
			}
		}
	}
}

func TestAUserAndAServiceWithoutThePermissionAreForbidden(t *testing.T) {
	platform := authtest.NewPlatform(t, "https://platform.test")
	tenants := &fakeTenants{}
	h, err := New(Options{Verifier: platform.Verifier(t, audience), Manifest: Manifest{Product: "billing"}, Tenants: tenants})
	if err != nil {
		t.Fatal(err)
	}
	p := &plane{t: t, handler: h, tenants: tenants, spec: loadSpec(t)}
	for name, token := range map[string]string{
		"a user with the permission":         platform.UserToken(t, audience, "user:1", org, "billing.tenant.manage"),
		"a service without the permission":   platform.ServiceToken(t, audience, "console"),
		"a service of another product":       platform.ServiceToken(t, audience, "console", "other.tenant.manage"),
		"a service with a longer permission": platform.ServiceToken(t, audience, "console", "billing.tenant.manage.x"),
	} {
		for _, req := range [][2]string{{"GET", "/manifest"}, {"PUT", "/tenants/" + org}, {"POST", "/tenants/" + org + ":cancel"}, {"GET", "/nothing"}} {
			res, raw := p.send(token, req[0], req[1], `{}`)
			if res.StatusCode != 403 {
				t.Errorf("%s, %s %s: got %d %s, want 403", name, req[0], req[1], res.StatusCode, raw)
			}
		}
	}
	if tenants.calls != 0 {
		t.Fatalf("the store was reached %d times", tenants.calls)
	}
	p.token = platform.ServiceToken(t, audience, "console", "billing.tenant.manage")
	p.expect("GET", "/manifest", "", 200, "", "")
}

func TestNewRefusesWhatCannotWork(t *testing.T) {
	platform := authtest.NewPlatform(t, "https://platform.test")
	v := platform.Verifier(t, audience)
	for name, o := range map[string]Options{
		"no verifier": {Manifest: Manifest{Product: "billing"}, Tenants: &fakeTenants{}},
		"no tenants":  {Verifier: v, Manifest: Manifest{Product: "billing"}},
		"no product":  {Verifier: v, Tenants: &fakeTenants{}},
		"a product that is no token of a permission": {Verifier: v, Manifest: Manifest{Product: "Billing.x"}, Tenants: &fakeTenants{}},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestManifest(t *testing.T) {
	p := newPlane(t, nil)
	_, doc := p.call("GET", "/manifest", "")
	if doc["product"] != "billing" || doc["version"] != "1.2.3" {
		t.Fatalf("manifest %v", doc)
	}
	// Lists that the service left out are empty lists, and no nulls.
	for _, list := range []string{"resources", "permissions", "events", "meters"} {
		if got, ok := doc[list].([]any); !ok || len(got) != 0 {
			t.Errorf("%s is %v", list, doc[list])
		}
	}
}

func TestHealth(t *testing.T) {
	p := newPlane(t, map[string]func(context.Context) error{"database": func(context.Context) error { return nil }})
	res, doc := p.call("GET", "/health", "")
	if res.StatusCode != 200 || doc["status"] != "ok" || doc["mode"] != "multi" {
		t.Fatalf("%d %v", res.StatusCode, doc)
	}

	p = newPlane(t, map[string]func(context.Context) error{
		"database": func(context.Context) error { return errors.New("dial tcp 10.0.0.5: the password is hunter2") },
		"nats":     func(context.Context) error { return fmt.Errorf("ping: %w", context.DeadlineExceeded) },
		"cache":    func(context.Context) error { return nil },
	})
	res, raw := p.send(p.token, "GET", "/health", "")
	p.spec.check(t, "GET", "/health", res.StatusCode, raw)
	var h health
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 503 || h.Status != "down" || h.Checks["database"].Error != "unavailable" ||
		h.Checks["nats"].Error != "timeout" || h.Checks["cache"].Status != "ok" {
		t.Fatalf("%d %s", res.StatusCode, raw)
	}
	if bytes.Contains(raw, []byte("hunter2")) {
		t.Fatalf("the answer tells why a check failed: %s", raw)
	}
}

func TestAHealthCheckGetsTwoSeconds(t *testing.T) {
	p := newPlane(t, map[string]func(context.Context) error{"slow": func(ctx context.Context) error {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > healthCheckTimeout {
			return errors.New("no deadline of two seconds")
		}
		return nil
	}})
	if res, _ := p.call("GET", "/health", ""); res.StatusCode != 200 {
		t.Fatalf("the check did not get its deadline: %d", res.StatusCode)
	}
}

func TestPutTenant(t *testing.T) {
	p := newPlane(t, nil)
	p.tenants.tenant.EntitlementsVersion, p.tenants.tenant.ConfigVersion = 7, 3
	parent := "11111111-2222-4333-8444-555555555555"
	p.tenants.tenant.Version = 12
	doc := p.expect("PUT", "/tenants/"+strings.ToUpper(org), `{
		"version": 12,
		"path": "111111112222433384445555555555555.`+label+`", "parent_id": "`+parent+`",
		"slug": "acme", "org_key": "acme1", "hostnames": ["Acme.example.com"],
		"parties": [{"id": "p1", "anything": {"goes": true}}],
		"entitlements": {"version": 7, "org_id": "`+org+`", "features": {"x": true}},
		"config": {"version": 3, "retention_days": 30},
		"a field of a later version": 1
	}`, 200, "", "")
	if doc["org_id"] != org || doc["status"] != "active" || doc["version"] != float64(12) || doc["entitlements_version"] != float64(7) || doc["config_version"] != float64(3) {
		t.Fatalf("state %v", doc)
	}
	in := p.tenants.put
	if in.Version != 12 || in.ParentID != parent || in.Slug != "acme" || in.OrgKey != "acme1" || !slices.Equal(in.Hostnames, []string{"Acme.example.com"}) ||
		in.EntitlementsVersion != 7 || in.ConfigVersion != 3 ||
		!json.Valid(in.Parties) || !bytes.Contains(in.Entitlements, []byte(`"features"`)) || !bytes.Contains(in.Config, []byte(`"retention_days"`)) {
		t.Fatalf("the store got %+v", in)
	}

	// What was not sent is nil, so that the store keeps what it has.
	p.expect("PUT", "/tenants/"+org, `{"path": "`+label+`", "slug": "acme", "parties": null, "entitlements": null}`, 200, "", "")
	if in := p.tenants.put; in.Version != 0 || in.ParentID != "" || in.Parties != nil || in.Entitlements != nil || in.Config != nil || in.Hostnames != nil {
		t.Fatalf("the store got %+v", in)
	}
}

func TestPutTenantRefusesADocumentThatIsNotValid(t *testing.T) {
	p := newPlane(t, nil)
	ok := `"path": "` + label + `", "slug": "acme"`
	for _, tc := range []struct{ path, body, field string }{
		{"/tenants/not-a-uuid", `{` + ok + `}`, "org_id"},
		{"/tenants/" + label, `{` + ok + `}`, "org_id"}, // 32 digits are no org id
		{"/tenants/" + org, `{`, "body"},
		{"/tenants/" + org, `[]`, "body"},
		{"/tenants/" + org, `{"slug": 5}`, "slug"},
		{"/tenants/" + org, `{` + ok + `, "version": -1}`, "version"},
		{"/tenants/" + org, `{` + ok + `, "version": "1"}`, "version"},
		{"/tenants/" + org, `{"hostnames": "a.example.com"}`, "hostnames"},
		{"/tenants/" + org, `{` + ok + `, "parent_id": ""}`, "parent_id"},
		{"/tenants/" + org, `{` + ok + `, "parties": {}}`, "parties"},
		{"/tenants/" + org, `{` + ok + `, "parties": ["x"]}`, "parties"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": []}`, "entitlements"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": {}}`, "entitlements.version"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": {"version": -1}}`, "entitlements.version"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": {"version": "1"}}`, "entitlements.version"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": {"version": 1, "org_id": "11111111-2222-4333-8444-555555555555"}}`, "entitlements.org_id"},
		{"/tenants/" + org, `{` + ok + `, "entitlements": {"version": 1, "org_id": 5}}`, "entitlements.org_id"},
		{"/tenants/" + org, `{` + ok + `, "config": 5}`, "config"},
		{"/tenants/" + org, `{` + ok + `, "config": {"retention_days": 30}}`, "config.version"},
	} {
		p.expect("PUT", tc.path, tc.body, 400, "invalid_field", tc.field)
	}
	if p.tenants.calls != 0 {
		t.Fatalf("the store was reached %d times", p.tenants.calls)
	}

	big := `{` + ok + `, "config": {"version": 1, "x": "` + strings.Repeat("a", maxBodyBytes) + `"}}`
	p.expect("PUT", "/tenants/"+org, big, 413, "too_large", "")
}

func TestPutTenantAnswersWhatTheStoreRefused(t *testing.T) {
	p := newPlane(t, nil)
	body := `{"path": "` + label + `", "slug": "acme"}`
	for _, tc := range []struct {
		err         error
		status      int
		code, field string
	}{
		{&tenancy.InvalidError{Field: "slug", Reason: "must match ^[a-z0-9-]{3,32}$"}, 400, "invalid_field", "slug"},
		{fmt.Errorf("put: %w", tenancy.ErrImmutable), 409, "immutable_field", ""},
		{fmt.Errorf("put: %w", tenancy.ErrConflict), 409, "conflict", ""},
		{tenancy.ErrGone, 409, "tenant_purged", ""},
		{errors.New("pq: the password is hunter2"), 500, "internal_error", ""},
	} {
		p.tenants.err = tc.err
		doc := p.expect("PUT", "/tenants/"+org, body, tc.status, tc.code, tc.field)
		if strings.Contains(fmt.Sprint(doc), "hunter2") {
			t.Fatalf("the answer tells what the store said: %v", doc)
		}
	}
}

func TestSuspendResumeAndCancel(t *testing.T) {
	p := newPlane(t, nil)
	for action, status := range map[string]tenancy.Status{
		"suspend": tenancy.StatusSuspended, "resume": tenancy.StatusActive, "cancel": tenancy.StatusCancelled,
	} {
		p.tenants.err = nil
		doc := p.expect("POST", "/tenants/"+org+":"+action, "", 200, "", "")
		if p.tenants.status != status || doc["status"] != string(status) || doc["org_id"] != org {
			t.Fatalf("%s: the store got %q, the answer is %v", action, p.tenants.status, doc)
		}
		p.expect("POST", "/tenants/nothing:"+action, "", 400, "invalid_field", "org_id")

		p.tenants.err = tenancy.ErrNotFound
		p.expect("POST", "/tenants/"+org+":"+action, "", 404, "tenant_not_found", "")
		p.tenants.err = errors.New("pq: down")
		p.expect("POST", "/tenants/"+org+":"+action, "", 500, "internal_error", "")
	}
}

func TestEntitlements(t *testing.T) {
	p := newPlane(t, nil)
	p.tenants.tenant.EntitlementsVersion = 4
	p.tenants.tenant.Entitlements = json.RawMessage(`{"version": 4, "limits": {"seats": {"value": 10, "enforcement": "hard"}}}`)
	path := "/tenants/" + org + "/entitlements"

	res, doc := p.call("GET", path, "")
	if res.StatusCode != 200 || res.Header.Get("ETag") != `"4"` || doc["version"] != float64(4) {
		t.Fatalf("%d %q %v", res.StatusCode, res.Header.Get("ETag"), doc)
	}
	for _, have := range []string{`"4"`, `W/"4"`, `"3", "4"`, `*`} {
		if res, _ := p.call("GET", path, "", "If-None-Match", have); res.StatusCode != 304 || res.Header.Get("ETag") != `"4"` {
			t.Errorf("If-None-Match %s: %d", have, res.StatusCode)
		}
	}
	for _, have := range []string{`"3"`, `"44"`, `4`} {
		if res, _ := p.call("GET", path, "", "If-None-Match", have); res.StatusCode != 200 {
			t.Errorf("If-None-Match %s: %d", have, res.StatusCode)
		}
	}

	// A tenant that never got entitlements has a document all the same.
	p.tenants.tenant.EntitlementsVersion, p.tenants.tenant.Entitlements = 0, json.RawMessage(`{}`)
	if res, doc := p.call("GET", path, ""); res.Header.Get("ETag") != `"0"` || doc["version"] != float64(0) {
		t.Fatalf("%q %v", res.Header.Get("ETag"), doc)
	}

	// A tenant that is being purged is answered like one that is not there.
	p.tenants.tenant.Status = tenancy.StatusPurging
	p.expect("GET", path, "", 404, "tenant_not_found", "")
	p.tenants.err = tenancy.ErrNotFound
	p.expect("GET", path, "", 404, "tenant_not_found", "")
	p.expect("GET", "/tenants/x/entitlements", "", 400, "invalid_field", "org_id")
}

// Every operation of the spec has a route, and what is not built yet says so.
func TestEveryOperationOfTheSpecIsServed(t *testing.T) {
	p := newPlane(t, nil)
	served := 0
	for path, item := range p.spec.Paths {
		for method := range item {
			if method == "parameters" {
				continue
			}
			served++
			url := strings.NewReplacer("{orgId}", org, "{jobId}", org, "{urn}", "urn:billing:"+org+":invoice%2F1").Replace(path)
			_, doc := p.call(strings.ToUpper(method), url+"?mode=purge", `{}`)
			if code := str(doc["error"]); code == codeNotFound || code == codeMethodNotAllowed {
				t.Errorf("%s %s is not served: %s", method, path, code)
			}
		}
	}
	if served != 15 {
		t.Fatalf("the spec has %d operations, want 15", served)
	}
	for _, req := range [][2]string{
		{"DELETE", "/tenants/" + org}, {"GET", "/tenants/" + org + "/inventory?type=x"}, {"GET", "/tenants/" + org + "/usage?meter=x&date=2026-01-01"},
		{"POST", "/tenants/" + org + ":export"}, {"POST", "/tenants/" + org + ":archive"}, {"GET", "/tenants/" + org + "/jobs/" + org},
		{"GET", "/events"}, {"POST", "/resources/urn:billing:" + org + ":invoice%2F1:transfer"},
	} {
		p.expect(req[0], req[1], "", 501, "not_implemented", "")
	}

	// What the spec does not have is answered in its words too.
	for _, req := range [][3]string{
		{"GET", "/tenants", "not_found"}, {"GET", "/tenants/" + org + "/nothing", "not_found"},
		{"POST", "/tenants/" + org + ":delete", "method_not_allowed"}, {"DELETE", "/manifest", "method_not_allowed"},
	} {
		res, raw := p.send(p.token, req[0], req[1], "")
		var doc problem
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Error != req[2] || doc.Status != http.StatusText(res.StatusCode) {
			t.Errorf("%s %s: %d %s", req[0], req[1], res.StatusCode, raw)
		}
	}
	// Outside the base path there is nothing.
	req := httptest.NewRequest("GET", "/manifest", nil)
	req.Header.Set("Authorization", "Bearer "+p.token)
	rec := httptest.NewRecorder()
	p.handler.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("GET /manifest without the base path: %d", rec.Code)
	}
}

// specDoc is what the tests read of the OpenAPI document.
type specDoc struct {
	Paths map[string]map[string]any `yaml:"paths"`
	doc   map[string]any
	c     *jsonschema.Compiler
}

func loadSpec(t *testing.T) *specDoc {
	t.Helper()
	var s specDoc
	if err := yaml.Unmarshal(Spec(), &s); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(Spec(), &s.doc); err != nil {
		t.Fatal(err)
	}
	// Through JSON, so that the document has the types the validator expects.
	raw, err := json.Marshal(s.doc)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s.c = jsonschema.NewCompiler()
	if err := s.c.AddResource("spec.json", doc); err != nil {
		t.Fatal(err)
	}
	return &s
}

// check fails the test when the spec does not have the status for the operation, or
// when the body does not fit the schema of that answer.
func (s *specDoc) check(t *testing.T, method, url string, status int, body []byte) {
	t.Helper()
	url, _, _ = strings.Cut(url, "?")
	var responses map[string]any
	for path, item := range s.Paths {
		if op, ok := item[strings.ToLower(method)].(map[string]any); ok && matches(path, url) {
			responses, _ = op["responses"].(map[string]any)
		}
	}
	if responses == nil {
		return // not an operation of the spec: the test looks at the answer itself
	}
	response, ok := responses[fmt.Sprint(status)].(map[string]any)
	if !ok && status == http.StatusInternalServerError {
		// Every operation can fail; the spec says so once, for all of them.
		response, ok = map[string]any{"$ref": "#/components/responses/NotImplemented"}, true
	}
	if !ok {
		t.Fatalf("%s %s answered %d, which the spec does not have for it: %s", method, url, status, body)
	}
	pointer := fmt.Sprintf("#/paths/%s/%s/responses/%d", strings.NewReplacer("~", "~0", "/", "~1").Replace(pathOf(s, method, url)), strings.ToLower(method), status)
	if ref, ok := response["$ref"].(string); ok {
		pointer = ref
		response = s.doc["components"].(map[string]any)["responses"].(map[string]any)[ref[strings.LastIndex(ref, "/")+1:]].(map[string]any)
	}
	if _, ok := response["content"]; !ok {
		if len(body) != 0 {
			t.Fatalf("%s %s answered %d with a body, and the spec has none: %s", method, url, status, body)
		}
		return
	}
	schema, err := s.c.Compile("spec.json" + pointer + "/content/application~1json/schema")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s answered %d with %q: %v", method, url, status, body, err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("%s %s answered %d with a body that does not fit the spec: %s\n%v", method, url, status, body, err)
	}
}

func pathOf(s *specDoc, method, url string) string {
	for path, item := range s.Paths {
		if _, ok := item[strings.ToLower(method)]; ok && matches(path, url) {
			return path
		}
	}
	return ""
}

// matches reports whether the URL fits the path of the spec, whose parameters stand
// for anything but a slash; the URN of a resource may have one.
func matches(pattern, url string) bool {
	if strings.HasPrefix(pattern, "/resources/") {
		return strings.HasPrefix(url, "/resources/") && strings.HasSuffix(url, ":transfer")
	}
	ps, us := strings.Split(pattern, "/"), strings.Split(url, "/")
	if len(ps) != len(us) {
		return false
	}
	for i, part := range ps {
		open, close := strings.Index(part, "{"), strings.Index(part, "}")
		switch {
		case open < 0 && part != us[i]:
			return false
		case open >= 0 && (!strings.HasPrefix(us[i], part[:open]) || !strings.HasSuffix(us[i], part[close+1:]) ||
			len(us[i]) <= len(part)-(close-open+1) || part[close+1:] == "" && strings.Contains(us[i], ":")):
			return false
		}
	}
	return true
}
