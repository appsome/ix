package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

// A service that trusts the issuer accepts the token it signs, with what was asked for.
func TestATokenOfTheIssuerIsAccepted(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	issuer := "http://" + srv.Listener.Addr().String()
	handler, err := newIssuer(issuer, "reference")
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = handler
	srv.Start()
	defer srv.Close()
	get := func(path string) (int, string) {
		t.Helper()
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, strings.TrimSpace(string(body))
	}

	const org = "0a000000-0000-4000-8000-000000000001"
	status, token := get("/token?sub=user:1&org=" + org + "&scope=subtree&perms=example.item.read,example.item.write")
	if status != 200 {
		t.Fatalf("a token: %d %s", status, token)
	}
	verifier, err := auth.NewJWKSVerifier(auth.JWKSVerifierOptions{Issuer: issuer, Audience: "reference", JWKSURL: srv.URL + "/jwks.json"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := verifier.Verify(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user:1" || p.OrgID != org || p.OrgScope != auth.OrgScopeSubtree || !slices.Equal(p.Perms, []string{"example.item.read", "example.item.write"}) {
		t.Errorf("the principal of the token: %+v", p)
	}
	// What a signer refuses is the mistake of who asked.
	if status, _ := get("/token?org=" + org); status != 400 {
		t.Errorf("a token for nobody: %d", status)
	}
}
