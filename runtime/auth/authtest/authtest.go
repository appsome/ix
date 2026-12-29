// Package authtest signs tokens for tests of code behind an auth.Verifier. Do
// not import it outside tests.
package authtest

import (
	"net/http/httptest"
	"testing"

	"github.com/appsome/ix/runtime/auth"
)

// Platform is an issuer with one key and a server for its key set.
type Platform struct {
	Issuer  string
	Keys    *auth.KeySet
	Signer  *auth.Signer
	JWKSURL string
}

// NewPlatform starts a platform that is closed when the test ends.
func NewPlatform(t testing.TB, issuer string) *Platform {
	t.Helper()
	key, err := auth.GenerateEd25519Key()
	if err != nil {
		t.Fatalf("authtest: %v", err)
	}
	keys, err := auth.NewKeySet(key)
	if err != nil {
		t.Fatalf("authtest: %v", err)
	}
	signer, err := auth.NewSigner(auth.SignerOptions{Issuer: issuer, Keys: keys})
	if err != nil {
		t.Fatalf("authtest: %v", err)
	}
	srv := httptest.NewServer(keys.Handler())
	t.Cleanup(srv.Close)
	return &Platform{Issuer: issuer, Keys: keys, Signer: signer, JWKSURL: srv.URL}
}

// Verifier returns the verifier of the service named audience. It loads the
// keys over HTTP, as the service would.
func (p *Platform) Verifier(t testing.TB, audience string) *auth.JWKSVerifier {
	t.Helper()
	v, err := auth.NewJWKSVerifier(auth.JWKSVerifierOptions{Issuer: p.Issuer, Audience: audience, JWKSURL: p.JWKSURL})
	if err != nil {
		t.Fatalf("authtest: %v", err)
	}
	return v
}

// Token signs req.
func (p *Platform) Token(t testing.TB, req auth.SignRequest) string {
	t.Helper()
	token, _, err := p.Signer.Sign(req)
	if err != nil {
		t.Fatalf("authtest: %v", err)
	}
	return token
}

// UserToken signs a token for a person in one org; subject is used as it is.
func (p *Platform) UserToken(t testing.TB, audience, subject, orgID string, perms ...string) string {
	t.Helper()
	return p.Token(t, auth.SignRequest{Subject: subject, Audience: audience, OrgID: orgID, Perms: perms})
}

// ServiceToken signs a token for the service "svc:<service>".
func (p *Platform) ServiceToken(t testing.TB, audience, service string, perms ...string) string {
	t.Helper()
	return p.Token(t, auth.SignRequest{Subject: "svc:" + service, Audience: audience, Perms: perms})
}
