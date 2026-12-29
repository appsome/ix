package auth

import (
	"context"
	"crypto"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

func newSigner(t testing.TB, c *clock, key crypto.Signer) (*Signer, *KeySet) {
	t.Helper()
	ks, err := NewKeySet(SigningKey{Private: key})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSigner(SignerOptions{Issuer: testIssuer, Keys: ks, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	return s, ks
}

func TestSignRoundTrip(t *testing.T) {
	c := newClock()
	for name, key := range map[string]crypto.Signer{
		"EdDSA": edKey(t), "ES256": ecKey(t, elliptic.P256()), "RS256": rsaKey(t, 2048),
	} {
		s, ks := newSigner(t, c, key)
		srv := httptest.NewServer(ks.Handler())
		defer srv.Close()
		// once over HTTP and once in the process
		for _, keys := range []KeyProvider{nil, ks} {
			v := newVerifier(t, c, srv.URL, func(o *JWKSVerifierOptions) {
				o.Algorithms = []string{name}
				o.Keys = keys
				o.RequireOrg, o.RequirePerms = true, true
			})
			token, want, err := s.Sign(SignRequest{
				Subject: "user:1", Audience: testAud, Actor: "user:2", OrgID: strings.ToUpper(testOrg),
				OrgScope: OrgScopeSubtree, Perms: []string{"a"}, Lifetime: 90 * time.Second,
				Extra: map[string]any{"x": "y"},
			})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got, err := v.Verify(context.Background(), token)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if !got.IssuedAt.Equal(want.IssuedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) || got.ExpiresAt.Sub(got.IssuedAt) != 90*time.Second {
				t.Errorf("%s: times %v, %v", name, got.IssuedAt, got.ExpiresAt)
			}
			got.IssuedAt, got.ExpiresAt = want.IssuedAt, want.ExpiresAt
			if !reflect.DeepEqual(got, want) || got.OrgID != testOrg {
				t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
			}
		}
	}
}

func TestSignDefaults(t *testing.T) {
	t.Parallel()
	c := newClock()
	s, ks := newSigner(t, c, edKey(t))
	v := newVerifier(t, c, "", func(o *JWKSVerifierOptions) { o.Keys = ks; o.RequirePerms = true })
	token, first, err := s.Sign(SignRequest{Subject: "svc:a", Audience: testAud})
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.Verify(context.Background(), token)
	if err != nil {
		t.Fatalf("a token without permissions must still say so: %v", err)
	}
	if p.OrgID != "" || p.OrgScope != OrgScopeSelf || len(p.Perms) != 0 || p.ExpiresAt.Sub(p.IssuedAt) != time.Minute {
		t.Errorf("principal = %+v", p)
	}
	// an org without a scope says "self" in the token: a verifier may require it
	strict := newVerifier(t, c, "", func(o *JWKSVerifierOptions) { o.Keys = ks; o.RequireOrg = true })
	token, second, err := s.Sign(SignRequest{Subject: "svc:a", Audience: testAud, OrgID: testOrg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.Verify(context.Background(), token); err != nil {
		t.Error(err)
	}
	if first.JTI == second.JTI || len(first.JTI) != 22 {
		t.Errorf("jti %q, %q", first.JTI, second.JTI)
	}
}

func TestSignRefuses(t *testing.T) {
	t.Parallel()
	s, ks := newSigner(t, newClock(), edKey(t))
	for name, change := range map[string]func(*SignRequest){
		"no subject":        func(r *SignRequest) { r.Subject = "" },
		"no audience":       func(r *SignRequest) { r.Audience = "" },
		"long lifetime":     func(r *SignRequest) { r.Lifetime = 121 * time.Second },
		"negative lifetime": func(r *SignRequest) { r.Lifetime = -time.Second },
		"org not a UUID":    func(r *SignRequest) { r.OrgID = "acme" },
		"unknown scope":     func(r *SignRequest) { r.OrgID, r.OrgScope = testOrg, "all" },
		"scope without org": func(r *SignRequest) { r.OrgScope = OrgScopeSubtree },
		"extra sub":         func(r *SignRequest) { r.Extra = map[string]any{"sub": "x"} },
		"extra org":         func(r *SignRequest) { r.Extra = map[string]any{"org": "x"} },
		"extra nbf":         func(r *SignRequest) { r.Extra = map[string]any{"nbf": 1} },
	} {
		req := SignRequest{Subject: "user:1", Audience: testAud}
		change(&req)
		if token, _, err := s.Sign(req); err == nil || token != "" {
			t.Errorf("%s: signed", name)
		}
	}
	for name, o := range map[string]SignerOptions{
		"no issuer":       {Keys: ks},
		"no keys":         {Issuer: "i"},
		"default too big": {Issuer: "i", Keys: ks, DefaultLifetime: time.Hour},
	} {
		if _, err := NewSigner(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestKeySetRotation(t *testing.T) {
	t.Parallel()
	c := newClock()
	s, ks := newSigner(t, c, edKey(t))
	v := newVerifier(t, c, "", func(o *JWKSVerifierOptions) { o.Keys = ks })
	sign := func() string {
		t.Helper()
		token, _, err := s.Sign(SignRequest{Subject: "user:1", Audience: testAud})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	verify := func(token string) error { _, err := v.Verify(context.Background(), token); return err }

	oldID := ks.signingKey().ID
	before := sign()
	next, err := GenerateEd25519Key()
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Publish(next.Private.Public()); err != nil {
		t.Fatal(err)
	}
	if ks.signingKey().ID != oldID {
		t.Error("Publish changed the signing key")
	}
	if err := ks.Rotate(next); err != nil {
		t.Fatal(err)
	}
	if ks.signingKey().ID != next.ID || len(ks.published) != 2 {
		t.Errorf("after Rotate: active %q, %d published", ks.signingKey().ID, len(ks.published))
	}
	after := sign()
	if err := errors.Join(verify(before), verify(after)); err != nil {
		t.Error(err)
	}
	if err := ks.Retire(next.ID); err == nil {
		t.Error("retired the active key")
	}
	if err := ks.Retire("typo"); err == nil || len(ks.published) != 2 {
		t.Errorf("retired a key that is not there: %v, %d published", err, len(ks.published))
	}
	if err := ks.Retire(oldID); err != nil {
		t.Fatal(err)
	}
	if err := verify(before); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("token of a retired key: %v", err)
	}
	if err := verify(after); err != nil {
		t.Error(err)
	}
	if err := ks.Rotate(SigningKey{ID: next.ID, Private: edKey(t)}); err == nil {
		t.Error("two keys under one id")
	}
}

func TestKeySetHandler(t *testing.T) {
	ed, ec, rs := edKey(t), ecKey(t, elliptic.P256()), rsaKey(t, 2048)
	ks, err := NewKeySet(SigningKey{Private: ed}, ec.Public(), rs.Public())
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, etag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/keys", nil)
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		w := httptest.NewRecorder()
		ks.Handler().ServeHTTP(w, r)
		return w
	}

	res := do(http.MethodGet, "")
	var raw struct{ Keys []map[string]any }
	if err := json.Unmarshal(res.Body.Bytes(), &raw); err != nil || len(raw.Keys) != 3 {
		t.Fatalf("%v: %s", err, res.Body)
	}
	for _, k := range raw.Keys {
		for _, private := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
			if _, ok := k[private]; ok {
				t.Errorf("%v key publishes %q", k["kty"], private)
			}
		}
		if k["use"] != "sig" || k["kid"] == "" || k["alg"] == "" {
			t.Errorf("key = %v", k)
		}
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(res.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	for _, k := range set.Keys {
		if !k.Valid() || !k.IsPublic() {
			t.Errorf("key %s does not read back", k.KeyID)
		}
	}

	etag := res.Header().Get("ETag")
	if w := do(http.MethodGet, etag); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("If-None-Match: %d", w.Code)
	}
	if w := do(http.MethodHead, ""); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD: %d", w.Code)
	}
	if w := do(http.MethodPost, ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
	if err := ks.Rotate(SigningKey{Private: edKey(t)}); err != nil {
		t.Fatal(err)
	}
	if w := do(http.MethodGet, etag); w.Code != http.StatusOK || w.Header().Get("ETag") == etag {
		t.Errorf("after Rotate: %d, ETag %s", w.Code, w.Header().Get("ETag"))
	}
}

func TestParsePrivateKeyPEM(t *testing.T) {
	encode := func(key any) []byte {
		t.Helper()
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	for name, key := range map[string]any{"Ed25519": edKey(t), "P-256": ecKey(t, elliptic.P256()), "RSA": rsaKey(t, 2048)} {
		a, err := ParsePrivateKeyPEM(encode(key))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if b, _ := ParsePrivateKeyPEM(encode(key)); len(a.ID) != 16 || a.ID != b.ID {
			t.Errorf("%s: ids %q, %q", name, a.ID, b.ID)
		}
	}
	for name, data := range map[string][]byte{
		"RSA 1024": encode(rsaKey(t, 1024)), "P-384": encode(ecKey(t, elliptic.P384())),
		"garbage": []byte("garbage"), "empty": nil,
	} {
		if _, err := ParsePrivateKeyPEM(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewKeySet(SigningKey{}); err == nil {
		t.Error("a key set without a key")
	}
}

func TestSignWhileRotating(t *testing.T) {
	t.Parallel()
	c := newClock()
	s, ks := newSigner(t, c, edKey(t))
	v := newVerifier(t, c, "", func(o *JWKSVerifierOptions) { o.Keys = ks })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				token, _, err := s.Sign(SignRequest{Subject: "user:1", Audience: testAud})
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := v.Verify(context.Background(), token); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			if err := ks.Rotate(SigningKey{Private: edKey(t)}); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
}
