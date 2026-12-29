package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

const (
	testIssuer = "platform"
	testAud    = "orders"
	testOrg    = "6f1c2d3e-4a5b-4c6d-8e7f-0123456789ab"
)

func edKey(t testing.TB) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func ecKey(t testing.TB, c elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(c, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func rsaKey(t testing.TB, bits int) *rsa.PrivateKey {
	t.Helper()
	// for the test that a short key is refused
	t.Setenv("GODEBUG", "rsa1024min=0")
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func jwk(kid string, key crypto.PublicKey) jose.JSONWebKey {
	return jose.JSONWebKey{KeyID: kid, Key: key, Use: "sig"}
}

// keyServer serves a key set that tests can change and break.
type keyServer struct {
	*httptest.Server
	mu       sync.Mutex
	keys     []jose.JSONWebKey
	etag     string
	down     bool
	delay    time.Duration
	requests atomic.Int32
	notMod   atomic.Int32
}

func newKeyServer(t testing.TB, keys ...jose.JSONWebKey) *keyServer {
	t.Helper()
	s := &keyServer{keys: keys}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		time.Sleep(s.delay)
		if s.down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if s.etag != "" {
			w.Header().Set("ETag", s.etag)
			if r.Header.Get("If-None-Match") == s.etag {
				s.notMod.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: s.keys})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *keyServer) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)} }
func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func validClaims(now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": testIssuer, "aud": testAud, "sub": "user:1", "jti": "j1",
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"org": testOrg, "org_scope": "subtree", "perms": []string{"a", "b"},
		"act": map[string]any{"sub": "user:9"}, "custom": "x",
	}
}

func signRaw(t testing.TB, m jwt.SigningMethod, header map[string]any, key any, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(m, claims)
	for k, v := range header {
		tok.Header[k] = v
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func kid(id string) map[string]any { return map[string]any{"kid": id} }

func newVerifier(t testing.TB, c *clock, url string, change func(*JWKSVerifierOptions)) *JWKSVerifier {
	t.Helper()
	o := JWKSVerifierOptions{Issuer: testIssuer, Audience: testAud, JWKSURL: url, Now: c.now}
	if change != nil {
		change(&o)
	}
	v, err := NewJWKSVerifier(o)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestJWKSVerifierAccepts(t *testing.T) {
	c := newClock()
	ed, ec, rs := edKey(t), ecKey(t, elliptic.P256()), rsaKey(t, 2048)
	srv := newKeyServer(t, jwk("ed", ed.Public()), jwk("ec", ec.Public()), jwk("rs", rs.Public()))
	v := newVerifier(t, c, srv.URL, func(o *JWKSVerifierOptions) {
		o.Algorithms = []string{AlgEdDSA, AlgES256, AlgRS256}
		o.RequireOrg, o.RequirePerms = true, true
	})
	for name, token := range map[string]string{
		"EdDSA": signRaw(t, jwt.SigningMethodEdDSA, kid("ed"), ed, validClaims(c.now())),
		"ES256": signRaw(t, jwt.SigningMethodES256, kid("ec"), ec, validClaims(c.now())),
		"RS256": signRaw(t, jwt.SigningMethodRS256, kid("rs"), rs, validClaims(c.now())),
	} {
		p, err := v.Verify(context.Background(), token)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if p.Subject != "user:1" || p.Actor != "user:9" || p.OrgID != testOrg || p.OrgScope != OrgScopeSubtree ||
			strings.Join(p.Perms, ",") != "a,b" || p.JTI != "j1" || p.Issuer != testIssuer ||
			len(p.Audience) != 1 || p.Audience[0] != testAud || !p.IssuedAt.Equal(c.now()) ||
			p.ExpiresAt.Sub(p.IssuedAt) != time.Minute || len(p.Extra) != 1 || p.Extra["custom"] != "x" {
			t.Errorf("%s: principal = %+v", name, p)
		}
	}
	if n := srv.requests.Load(); n != 1 {
		t.Errorf("%d requests for the key set, want 1", n)
	}
}

func TestJWKSVerifierClaims(t *testing.T) {
	t.Parallel()
	c := newClock()
	key := edKey(t)
	srv := newKeyServer(t, jwk("k", key.Public()))
	now := c.now()
	set := func(name string, value any) func(jwt.MapClaims) {
		return func(m jwt.MapClaims) { m[name] = value }
	}
	del := func(name string) func(jwt.MapClaims) { return func(m jwt.MapClaims) { delete(m, name) } }

	cases := []struct {
		name   string
		change func(jwt.MapClaims)
		opts   func(*JWKSVerifierOptions)
		ok     bool
	}{
		{"several audiences", set("aud", []string{"x", testAud}), nil, true},
		{"wrong issuer", set("iss", "other"), nil, false},
		{"no issuer", del("iss"), nil, false},
		{"wrong audience", set("aud", "other"), nil, false},
		{"no audience", del("aud"), nil, false},
		{"no subject", del("sub"), nil, false},
		{"empty subject", set("sub", ""), nil, false},
		{"numeric subject", set("sub", 1), nil, false},
		{"no jti", del("jti"), nil, false},
		{"no iat", del("iat"), nil, false},
		{"no exp", del("exp"), nil, false},
		{"exp is a string", set("exp", "tomorrow"), nil, false},
		{"expired", func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()-70, now.Unix()-10 }, nil, false},
		{"expired within the leeway", func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()-60, now.Unix()-2 }, nil, true},
		{"issued in the future", func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()+30, now.Unix()+60 }, nil, false},
		{"issued within the leeway", set("iat", now.Unix()+3), nil, true},
		{"not valid yet", set("nbf", now.Unix()+30), nil, false},
		{"exp before iat", func(m jwt.MapClaims) { m["iat"], m["exp"] = now.Unix()+4, now.Unix()+2 }, nil, false},
		{"lifetime 120s", set("exp", now.Unix()+120), nil, true},
		{"lifetime 121s", set("exp", now.Unix()+121), nil, false},
		{"long lifetime allowed", set("exp", now.Unix()+3600), func(o *JWKSVerifierOptions) { o.MaxLifetime = -1 }, true},
		{"org upper case", set("org", strings.ToUpper(testOrg)), nil, true},
		{"org not a UUID", set("org", "acme"), nil, false},
		{"org without hyphens", set("org", strings.ReplaceAll(testOrg, "-", "")), nil, false},
		{"org a number", set("org", 5), nil, false},
		{"unknown org scope", set("org_scope", "all"), nil, false},
		{"empty org scope", set("org_scope", ""), nil, false},
		{"perms a string", set("perms", "a b"), nil, false},
		{"perms with a number", set("perms", []any{"a", 1}), nil, false},
		{"act a string", set("act", "user:9"), nil, false},
		{"act without sub", set("act", map[string]any{"iss": "x"}), nil, false},
		{"no org", func(m jwt.MapClaims) { delete(m, "org"); delete(m, "org_scope") }, nil, true},
		{"no org, required", del("org"), func(o *JWKSVerifierOptions) { o.RequireOrg = true }, false},
		{"no org scope, required", del("org_scope"), func(o *JWKSVerifierOptions) { o.RequireOrg = true }, false},
		{"no perms", del("perms"), nil, true},
		{"no perms, required", del("perms"), func(o *JWKSVerifierOptions) { o.RequirePerms = true }, false},
		{"empty perms, required", set("perms", []string{}), func(o *JWKSVerifierOptions) { o.RequirePerms = true }, true},
		{"seen before", nil, func(o *JWKSVerifierOptions) { o.SeenJTI = func(string, time.Time) bool { return true } }, false},
	}
	for _, tc := range cases {
		claims := validClaims(now)
		if tc.change != nil {
			tc.change(claims)
		}
		v := newVerifier(t, c, srv.URL, tc.opts)
		p, err := v.Verify(context.Background(), signRaw(t, jwt.SigningMethodEdDSA, kid("k"), key, claims))
		if tc.ok != (err == nil) || (!tc.ok && !errors.Is(err, ErrInvalidToken)) {
			t.Errorf("%s: err = %v", tc.name, err)
		}
		if errors.Is(err, ErrTokenExpired) != (tc.name == "expired") {
			t.Errorf("%s: ErrTokenExpired: %v", tc.name, err)
		}
		if tc.name == "org upper case" && p != nil && p.OrgID != testOrg {
			t.Errorf("org = %q, want lower case", p.OrgID)
		}
	}
}

func TestJWKSVerifierHeaderAndKey(t *testing.T) {
	c := newClock()
	ed, rs, short, p384 := edKey(t), rsaKey(t, 2048), rsaKey(t, 1024), ecKey(t, elliptic.P384())
	enc := jwk("enc", ed.Public())
	enc.Use = "enc"
	pss := jwk("pss", rs.Public())
	pss.Algorithm = "PS256"
	srv := newKeyServer(t, jwk("ed", ed.Public()), jwk("rs", rs.Public()), jwk("short", short.Public()),
		jwk("p384", p384.Public()), jwk("private", ed), enc, pss)
	all := func(o *JWKSVerifierOptions) { o.Algorithms = []string{AlgEdDSA, AlgES256, AlgRS256} }
	claims := validClaims(c.now())
	good := signRaw(t, jwt.SigningMethodEdDSA, kid("ed"), ed, claims)

	v, anyAlg := newVerifier(t, c, srv.URL, nil), newVerifier(t, c, srv.URL, all)
	cases := map[string]struct {
		v     *JWKSVerifier
		token string
	}{
		"alg none":              {anyAlg, signRaw(t, jwt.SigningMethodNone, kid("ed"), jwt.UnsafeAllowNoneSignatureType, claims)},
		"HS256 with public key": {anyAlg, signRaw(t, jwt.SigningMethodHS256, kid("ed"), []byte(ed.Public().(ed25519.PublicKey)), claims)},
		"algorithm not listed":  {v, signRaw(t, jwt.SigningMethodRS256, kid("rs"), rs, claims)},
		"no kid":                {v, signRaw(t, jwt.SigningMethodEdDSA, nil, ed, claims)},
		"kid not a string":      {v, signRaw(t, jwt.SigningMethodEdDSA, map[string]any{"kid": 1}, ed, claims)},
		"unknown kid":           {v, signRaw(t, jwt.SigningMethodEdDSA, kid("nope"), ed, claims)},
		"EdDSA with an RSA key": {anyAlg, signRaw(t, jwt.SigningMethodEdDSA, kid("rs"), ed, claims)},
		"RSA 1024":              {anyAlg, signRaw(t, jwt.SigningMethodRS256, kid("short"), short, claims)},
		"private key in set":    {v, signRaw(t, jwt.SigningMethodEdDSA, kid("private"), ed, claims)},
		"encryption key":        {v, signRaw(t, jwt.SigningMethodEdDSA, kid("enc"), ed, claims)},
		"key for PS256":         {anyAlg, signRaw(t, jwt.SigningMethodRS256, kid("pss"), rs, claims)},
		"signed by another key": {v, signRaw(t, jwt.SigningMethodEdDSA, kid("ed"), edKey(t), claims)},
		"crit header":           {v, signRaw(t, jwt.SigningMethodEdDSA, map[string]any{"kid": "ed", "crit": []string{"x"}}, ed, claims)},
		"no signature":          {v, good[:strings.LastIndex(good, ".")+1]},
		"garbage":               {v, "garbage"},
		"too long":              {v, good + strings.Repeat("A", maxTokenLength)},
	}
	for name, tc := range cases {
		if _, err := tc.v.Verify(context.Background(), tc.token); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := v.Verify(context.Background(), good); err != nil {
		t.Errorf("good token: %v", err)
	}
	if _, err := v.Verify(context.Background(), ""); !errors.Is(err, ErrMissingToken) {
		t.Errorf("empty token: %v", err)
	}
}

func TestJWKSVerifierRotation(t *testing.T) {
	t.Parallel()
	c := newClock()
	old, next := edKey(t), edKey(t)
	srv := newKeyServer(t, jwk("old", old.Public()))
	v := newVerifier(t, c, srv.URL, nil)
	verify := func(id string, key ed25519.PrivateKey) error {
		_, err := v.Verify(context.Background(), signRaw(t, jwt.SigningMethodEdDSA, kid(id), key, validClaims(c.now())))
		return err
	}
	if err := verify("old", old); err != nil {
		t.Fatal(err)
	}

	srv.set(func() { srv.keys = append(srv.keys, jwk("next", next.Public())) })
	c.add(11 * time.Second)
	if err := verify("next", next); err != nil {
		t.Errorf("new key: %v", err)
	}
	if n := srv.requests.Load(); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
	for range 5 {
		if err := verify("nope", next); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("unknown key: %v", err)
		}
	}
	if n := srv.requests.Load(); n != 2 {
		t.Errorf("%d requests inside the retry interval, want 2", n)
	}

	// a key that is gone from the set stops working once the refresh is done,
	// which the first use after the interval starts
	srv.set(func() { srv.keys = srv.keys[1:] })
	c.add(defaultKeyRefresh)
	if err := v.Ready(context.Background()); err != nil {
		t.Error(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		err := verify("old", old)
		if errors.Is(err, ErrInvalidToken) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("removed key: %v", err)
		}
	}
}

// An issuer that accepts connections and does not answer must not hold up
// requests, or fail the readiness, of a service that has the key.
func TestJWKSVerifierHangingIssuer(t *testing.T) {
	t.Parallel()
	c := newClock()
	key := edKey(t)
	var hang atomic.Bool
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hang.Load() {
			<-release
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk("k", key.Public())}})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // before Close, which waits for the handler
	v := newVerifier(t, c, srv.URL, nil)
	verify := func(ctx context.Context) error {
		_, err := v.Verify(ctx, signRaw(t, jwt.SigningMethodEdDSA, kid("k"), key, validClaims(c.now())))
		return err
	}
	if err := verify(context.Background()); err != nil {
		t.Fatal(err)
	}

	hang.Store(true)
	for _, age := range []time.Duration{30 * time.Second, 5 * time.Minute, 54 * time.Minute} {
		c.add(age)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := errors.Join(v.Ready(ctx), verify(ctx), ctx.Err()); err != nil {
			t.Errorf("%s later: %v", age, err)
		}
		cancel()
	}
	c.add(time.Minute) // over an hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := v.Ready(ctx); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("Ready with keys that are too old: %v", err)
	}
	if err := verify(ctx); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("Verify with keys that are too old: %v", err)
	}
}

func TestJWKSVerifierOutage(t *testing.T) {
	t.Parallel()
	c := newClock()
	key := edKey(t)
	srv := newKeyServer(t, jwk("k", key.Public()))
	srv.set(func() { srv.down = true })
	v := newVerifier(t, c, srv.URL, nil)
	verify := func(id string) error {
		_, err := v.Verify(context.Background(), signRaw(t, jwt.SigningMethodEdDSA, kid(id), key, validClaims(c.now())))
		if errors.Is(err, ErrKeysUnavailable) && errors.Is(err, ErrInvalidToken) {
			t.Errorf("error is both invalid and unavailable: %v", err)
		}
		return err
	}

	if err := verify("k"); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("down from the start: %v", err)
	}
	if err := v.Ready(context.Background()); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("Ready while down: %v", err)
	}
	srv.set(func() { srv.down = false })
	c.add(11 * time.Second)
	if err := v.Ready(context.Background()); err != nil {
		t.Errorf("Ready: %v", err)
	}

	srv.set(func() { srv.down = true })
	c.add(30 * time.Minute)
	if err := verify("k"); err != nil {
		t.Errorf("down with a cached key: %v", err)
	}
	if err := verify("new"); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("unknown key while down: %v", err)
	}
	c.add(31 * time.Minute)
	if err := verify("k"); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("cache older than an hour: %v", err)
	}
}

func TestJWKSVerifierNotModified(t *testing.T) {
	t.Parallel()
	c := newClock()
	key := edKey(t)
	srv := newKeyServer(t, jwk("k", key.Public()))
	srv.etag = `"v1"`
	v := newVerifier(t, c, srv.URL, nil)
	for range 3 {
		if _, err := v.Verify(context.Background(), signRaw(t, jwt.SigningMethodEdDSA, kid("k"), key, validClaims(c.now()))); err != nil {
			t.Fatal(err)
		}
		c.add(keysMaxStale) // so that Verify waits for the refresh
	}
	if srv.requests.Load() != 3 || srv.notMod.Load() != 2 {
		t.Errorf("requests = %d, not modified = %d", srv.requests.Load(), srv.notMod.Load())
	}
}

func TestJWKSVerifierConcurrentRefresh(t *testing.T) {
	t.Parallel()
	c := newClock()
	key := edKey(t)
	srv := newKeyServer(t, jwk("k", key.Public()))
	srv.delay = 50 * time.Millisecond
	v := newVerifier(t, c, srv.URL, nil)
	token := signRaw(t, jwt.SigningMethodEdDSA, kid("k"), key, validClaims(c.now()))

	// the caller that starts the request goes away; the others still get its answer
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.Verify(gone, token); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("cancelled caller: %v", err)
	}
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if _, err := v.Verify(context.Background(), token); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := srv.requests.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

type failingKeys struct{}

func (failingKeys) Key(context.Context, string) (crypto.PublicKey, string, error) {
	return nil, "", errors.New("database is down")
}

func TestJWKSVerifierKeyProviderFailure(t *testing.T) {
	t.Parallel()
	c := newClock()
	v := newVerifier(t, c, "", func(o *JWKSVerifierOptions) { o.Keys = failingKeys{} })
	_, err := v.Verify(context.Background(), signRaw(t, jwt.SigningMethodEdDSA, kid("k"), edKey(t), validClaims(c.now())))
	if !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestNewJWKSVerifierOptions(t *testing.T) {
	t.Parallel()
	ok := JWKSVerifierOptions{Issuer: "i", Audience: "a", JWKSURL: "https://example.com/keys"}
	if _, err := NewJWKSVerifier(ok); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*JWKSVerifierOptions){
		"no issuer":       func(o *JWKSVerifierOptions) { o.Issuer = "" },
		"no audience":     func(o *JWKSVerifierOptions) { o.Audience = "" },
		"no URL":          func(o *JWKSVerifierOptions) { o.JWKSURL = "" },
		"relative URL":    func(o *JWKSVerifierOptions) { o.JWKSURL = "/keys" },
		"credentials":     func(o *JWKSVerifierOptions) { o.JWKSURL = "https://u:p@example.com/keys" },
		"HS256":           func(o *JWKSVerifierOptions) { o.Algorithms = []string{"HS256"} },
		"none":            func(o *JWKSVerifierOptions) { o.Algorithms = []string{"none"} },
		"negative leeway": func(o *JWKSVerifierOptions) { o.Leeway = -1 },
	} {
		o := ok
		change(&o)
		if _, err := NewJWKSVerifier(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
