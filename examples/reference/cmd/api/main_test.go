package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/auth/authtest"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

const audience = "reference"

// orgElsewhere is an org that is not in the tree of the demo.
const orgElsewhere = "0a000000-0000-4000-8000-000000000009"

// newApp is the app as main makes it from its environment, without a database:
// the platform is the issuer that it trusts, and natsURL, when set, its NATS.
func newApp(t *testing.T, platform *authtest.Platform, natsURL string) (app, *httptest.Server) {
	t.Helper()
	t.Setenv("AUTH_JWKS_URL", platform.JWKSURL)
	t.Setenv("AUTH_ISSUER", platform.Issuer)
	t.Setenv("AUTH_AUDIENCE", audience)
	t.Setenv("NATS_URL", natsURL)
	tokens := auth.NewTokenService("test-secret")
	verifier, err := newVerifier(tokens)
	if err != nil {
		t.Fatal(err)
	}
	enforcer, tree, err := newEnforcer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	broker, err := newBroker(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = enforcer.Close(); _ = broker.Close() })
	a := app{tokens: tokens, verifier: verifier, enforcer: enforcer, tree: tree, broker: broker}
	srv := httptest.NewServer(newRouter(a))
	t.Cleanup(srv.Close)
	return a, srv
}

// call sends a request and returns the status and the JSON object of the answer.
func call(t *testing.T, srv *httptest.Server, method, path, token, tenant string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if tenant != "" {
		req.Header.Set("X-Tenant", tenant)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return res.StatusCode, doc
}

func TestRoutes(t *testing.T) {
	platform := authtest.NewPlatform(t, "https://platform.test")
	a, srv := newApp(t, platform, "")

	legacy, _, err := a.tokens.IssueAccessToken(auth.Claims{UserID: 1, Email: "demo@example.com", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	// user:1 has the admin role in acme. The others have no role anywhere.
	user := platform.UserToken(t, audience, "user:1", orgAcme, "example.item.read")
	reaching := platform.Token(t, auth.SignRequest{Subject: "user:1", Audience: audience, OrgID: orgAcme, OrgScope: auth.OrgScopeSubtree})
	sibling := platform.Token(t, auth.SignRequest{Subject: "user:2", Audience: audience, OrgID: orgSouth, OrgScope: auth.OrgScopeSubtree})
	service := platform.ServiceToken(t, audience, "billing", "example.item.read")
	elsewhere := platform.UserToken(t, "another-service", "user:1", orgAcme, "example.item.read")
	stranger := platform.UserToken(t, audience, "user:1", orgElsewhere)

	for _, tc := range []struct {
		name, path, token, tenant string
		status                    int
		key, want                 string // a field of the answer, when the status is 200
	}{
		// The route of the project's own tokens: the Casbin check passes, and there
		// is no database behind it here.
		{"legacy token, legacy route", "/widgets", legacy, "", 503, "", ""},
		{"platform token, legacy route", "/widgets", user, "", 401, "", ""},
		{"no token, legacy route", "/widgets", "", "", 401, "", ""},

		// A permission of the token.
		{"user with the permission", "/v2/principal", user, "", 200, "subject", "user:1"},
		{"the org of the user", "/v2/principal", user, "", 200, "org", orgAcme},
		{"service with the permission", "/v2/principal", service, "", 200, "subject", "svc:billing"},
		{"user without the permission", "/v2/principal", reaching, "", 403, "", ""},
		{"legacy token has no permissions", "/v2/principal", legacy, "", 403, "", ""},
		{"a token for another service", "/v2/principal", elsewhere, "", 401, "", ""},
		{"no token", "/v2/principal", "", "", 401, "", ""},

		// The Casbin check of a principal, with the tree of orgs.
		{"the org of the token", "/v2/widgets", user, "", 200, "tenant", orgAcme},
		{"an org below, with the scope subtree", "/v2/widgets", reaching, orgNorth, 200, "tenant", orgNorth},
		{"the other org below", "/v2/widgets", reaching, orgSouth, 200, "tenant", orgSouth},
		{"an org below, without the scope", "/v2/widgets", user, orgNorth, 404, "", ""},
		{"a sibling org is out of scope", "/v2/widgets", sibling, orgNorth, 404, "", ""},
		{"no role in the own org", "/v2/widgets", sibling, "", 403, "", ""},
		{"the role is of an org: the same user in another one", "/v2/widgets", stranger, "", 403, "", ""},
		{"a service without an org", "/v2/widgets", service, "", 403, "", ""},
		{"a legacy token without a party", "/v2/widgets", legacy, "", 403, "", ""},
	} {
		status, doc := call(t, srv, "GET", tc.path, tc.token, tc.tenant)
		if status != tc.status || (tc.key != "" && doc[tc.key] != tc.want) {
			t.Errorf("%s: GET %s is %d %v, want %d and %s %q", tc.name, tc.path, status, doc, tc.status, tc.key, tc.want)
		}
	}

	// Announcing and listening pass the same check as /v2/widgets.
	for _, tc := range []struct {
		name, method, path, token string
		status                    int
	}{
		{"a user with the role announces", "POST", "/v2/widgets/42/touch", user, 204},
		{"no role in the own org: no announcing", "POST", "/v2/widgets/42/touch", sibling, 403},
		{"a service without an org: no announcing", "POST", "/v2/widgets/42/touch", service, 403},
		{"no role in the own org: no listening", "GET", "/v2/events", sibling, 403},
		{"a service without an org: no listening", "GET", "/v2/events", service, 403},
	} {
		if status, _ := call(t, srv, tc.method, tc.path, tc.token, ""); status != tc.status {
			t.Errorf("%s: %s %s is %d, want %d", tc.name, tc.method, tc.path, status, tc.status)
		}
	}
}

// listen opens the stream of /v2/events of srv, in the tenant of the token or in
// the one named.
func listen(ctx context.Context, t *testing.T, srv *httptest.Server, token, tenant string) *bufio.Reader {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v2/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if tenant != "" {
		req.Header.Set("X-Tenant", tenant)
	}
	res, err := srv.Client().Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("listening in %q: %v, %v", tenant, res, err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return bufio.NewReader(res.Body)
}

// What one instance announces in a tenant, a listener of that tenant on another
// instance hears, when both are on the same NATS. A listener of another tenant
// does not.
func TestEventsReachAnotherInstance(t *testing.T) {
	nats := natstest.RunServer(t)
	platform := authtest.NewPlatform(t, "https://platform.test")
	// user:1 has the admin role in acme, and with the scope subtree in north too.
	token := platform.Token(t, auth.SignRequest{Subject: "user:1", Audience: audience, OrgID: orgAcme, OrgScope: auth.OrgScopeSubtree})
	instance := func() *httptest.Server {
		_, srv := newApp(t, platform, nats.ClientURL())
		return srv
	}
	one, other := instance(), instance()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	acme, north := listen(ctx, t, other, token, ""), listen(ctx, t, other, token, orgNorth)
	for _, touch := range []struct{ id, tenant string }{{"42", ""}, {"7", orgNorth}} {
		if status, _ := call(t, one, "POST", "/v2/widgets/"+touch.id+"/touch", token, touch.tenant); status != 204 {
			t.Fatalf("the announcement of %s: %d", touch.id, status)
		}
	}
	// Both went in this order over one connection: north hears 7 first, so it
	// never heard 42.
	for stream, want := range map[*bufio.Reader]string{acme: `data: {"widget":"42"}`, north: `data: {"widget":"7"}`} {
		line, err := stream.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != want {
			t.Errorf("heard %q (%v), want %s", line, err, want)
		}
	}
}

// A stream ends when its token does: the caller comes back with a new one.
func TestAStreamEndsWithItsToken(t *testing.T) {
	platform := authtest.NewPlatform(t, "https://platform.test")
	_, srv := newApp(t, platform, "")
	token := platform.Token(t, auth.SignRequest{Subject: "user:1", Audience: audience, OrgID: orgAcme, Lifetime: 2 * time.Second})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := io.ReadAll(listen(ctx, t, srv, token, "")); err != nil {
		t.Fatalf("the stream outlived its token: %v", err)
	}
}
