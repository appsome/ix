package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors")

type vectorFile struct {
	Issuer   string   `json:"issuer"`
	Audience string   `json:"audience"`
	Now      int64    `json:"now"`
	Vectors  []vector `json:"vectors"`
}

type vector struct {
	Name      string           `json:"name"`
	Token     string           `json:"token"`
	Want      string           `json:"want"` // ok, invalid or missing
	Principal *vectorPrincipal `json:"principal,omitempty"`
}

type vectorPrincipal struct {
	Subject  string   `json:"subject"`
	Actor    string   `json:"actor"`
	OrgID    string   `json:"org_id"`
	OrgScope string   `json:"org_scope"`
	Perms    []string `json:"perms"`
	JTI      string   `json:"jti"`
}

func vectorKey(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("ix token vectors, not a secret: " + name))
	return ed25519.NewKeyFromSeed(seed[:])
}

// makeVectors is deterministic: Ed25519 signatures and the claims' order are.
func makeVectors(t *testing.T) (jwks, vectors []byte) {
	t.Helper()
	key := vectorKey("active")
	ks, err := NewKeySet(SigningKey{ID: "vector-key", Private: key})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	f := vectorFile{Issuer: testIssuer, Audience: testAud, Now: now.Unix()}

	add := func(name, want string, header map[string]any, signWith ed25519.PrivateKey, change func(jwt.MapClaims)) {
		claims := jwt.MapClaims{
			"iss": testIssuer, "aud": testAud, "sub": "user:1", "jti": "vector", "org": testOrg, "org_scope": "self",
			"perms": []string{"order.read"}, "iat": now.Unix(), "exp": now.Unix() + 60,
		}
		if change != nil {
			change(claims)
		}
		v := vector{Name: name, Want: want, Token: signRaw(t, jwt.SigningMethodEdDSA, header, signWith, claims)}
		if want == "ok" {
			p := &vectorPrincipal{Subject: claims["sub"].(string), OrgID: testOrg, OrgScope: claims["org_scope"].(string), JTI: "vector", Perms: []string{}}
			if act, ok := claims["act"].(map[string]any); ok {
				p.Actor = act["sub"].(string)
			}
			if perms, ok := claims["perms"].([]string); ok {
				p.Perms = perms
			}
			v.Principal = p
		}
		f.Vectors = append(f.Vectors, v)
	}
	good := kid("vector-key")
	claim := func(name string, value any) func(jwt.MapClaims) { return func(m jwt.MapClaims) { m[name] = value } }
	without := func(name string) func(jwt.MapClaims) { return func(m jwt.MapClaims) { delete(m, name) } }

	add("user", "ok", good, key, nil)
	add("user in a subtree with an actor", "ok", good, key, func(m jwt.MapClaims) {
		m["org_scope"], m["act"], m["perms"] = "subtree", map[string]any{"sub": "user:9"}, []string{"order.read", "order.write"}
	})
	add("service", "ok", good, key, claim("sub", "svc:billing"))
	add("no permissions", "ok", good, key, claim("perms", []string{}))
	add("several audiences", "ok", good, key, claim("aud", []string{"other", testAud}))
	add("org in upper case", "ok", good, key, claim("org", strings.ToUpper(testOrg)))
	add("longest lifetime", "ok", good, key, claim("exp", now.Unix()+120))
	add("lifetime too long", "invalid", good, key, claim("exp", now.Unix()+121))
	add("wrong issuer", "invalid", good, key, claim("iss", "other"))
	add("wrong audience", "invalid", good, key, claim("aud", "other"))
	add("expired", "invalid", good, key, func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()-90, now.Unix()-30 })
	add("issued in the future", "invalid", good, key, func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()+30, now.Unix()+60 })
	for _, name := range []string{"sub", "jti", "iat", "exp", "org", "org_scope"} {
		add("no "+name, "invalid", good, key, without(name))
	}
	add("org not a UUID", "invalid", good, key, claim("org", "acme"))
	add("org without hyphens", "invalid", good, key, claim("org", strings.ReplaceAll(testOrg, "-", "")))
	add("unknown org scope", "invalid", good, key, claim("org_scope", "all"))
	add("perms not a list", "invalid", good, key, claim("perms", "order.read"))
	add("act not an object", "invalid", good, key, claim("act", "user:9"))
	add("no key id", "invalid", nil, key, nil)
	add("unknown key id", "invalid", kid("other"), key, nil)
	add("signed by another key", "invalid", good, vectorKey("other"), nil)
	add("critical header", "invalid", map[string]any{"kid": "vector-key", "crit": []string{"x"}, "x": 1}, key, nil)
	f.Vectors = append(f.Vectors,
		vector{Name: "HS256 with the public key", Want: "invalid", Token: signRaw(t, jwt.SigningMethodHS256, good,
			[]byte(key.Public().(ed25519.PublicKey)), validClaims(now))},
		vector{Name: "alg none", Want: "invalid", Token: signRaw(t, jwt.SigningMethodNone, good, jwt.UnsafeAllowNoneSignatureType, validClaims(now))},
		vector{Name: "no token", Want: "missing"})

	vectors, err = json.MarshalIndent(f, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(slices.Clone(ks.body), '\n'), append(vectors, '\n')
}

func TestVectors(t *testing.T) {
	jwks, vectors := makeVectors(t)
	for name, want := range map[string][]byte{"jwks.json": jwks, "vectors.json": vectors} {
		path := filepath.Join("testdata", "vectors", name)
		if *update {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s is out of date, run with -update (%v)", path, err)
		}
	}

	var f vectorFile
	if err := json.Unmarshal(vectors, &f); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(jwks) }))
	defer srv.Close()
	v, err := NewJWKSVerifier(JWKSVerifierOptions{
		Issuer: f.Issuer, Audience: f.Audience, JWKSURL: srv.URL, RequireOrg: true,
		Now: func() time.Time { return time.Unix(f.Now, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, vec := range f.Vectors {
		p, err := v.Verify(context.Background(), vec.Token)
		switch vec.Want {
		case "ok":
			if err != nil {
				t.Errorf("%s: %v", vec.Name, err)
				continue
			}
			w := vec.Principal
			if p.Subject != w.Subject || p.Actor != w.Actor || p.OrgID != w.OrgID || string(p.OrgScope) != w.OrgScope ||
				p.JTI != w.JTI || !slices.Equal(p.Perms, w.Perms) {
				t.Errorf("%s: principal = %+v", vec.Name, p)
			}
		case "invalid":
			if !errors.Is(err, ErrInvalidToken) {
				t.Errorf("%s: err = %v", vec.Name, err)
			}
		case "missing":
			if !errors.Is(err, ErrMissingToken) {
				t.Errorf("%s: err = %v", vec.Name, err)
			}
		}
	}
}
