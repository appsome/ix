package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// The algorithms a JWKSVerifier can accept.
const (
	AlgEdDSA = "EdDSA"
	AlgES256 = "ES256"
	AlgRS256 = "RS256"
)

const (
	defaultMaxLifetime = 120 * time.Second
	defaultLeeway      = 5 * time.Second
	defaultKeyRefresh  = 5 * time.Minute

	keysFetchTimeout  = 5 * time.Second
	keysRetryInterval = 10 * time.Second // shortest time between two requests for the key set
	keysMaxStale      = time.Hour        // how long an old key set serves while the endpoint fails
	maxKeySetBytes    = 1 << 20
	maxTokenLength    = 16 << 10
	minRSABits        = 2048
	uuidLength        = 36 // the hyphenated form
)

// ErrUnknownKey is what a KeyProvider returns for a key id it does not have.
var ErrUnknownKey = errors.New("auth: unknown key id")

// KeyProvider finds the public key for a key id.
type KeyProvider interface {
	// Key returns the key and its algorithm (AlgEdDSA, AlgES256 or AlgRS256).
	// ErrUnknownKey makes the token invalid; any other error means that the
	// keys are unavailable.
	Key(ctx context.Context, kid string) (crypto.PublicKey, string, error)
}

// JWKSVerifierOptions configures a JWKSVerifier.
type JWKSVerifierOptions struct {
	Issuer   string // required: the only accepted "iss"
	Audience string // required: must be one of the token's "aud"

	// JWKSURL is where the issuer publishes its public keys. Required unless
	// Keys is set.
	JWKSURL string
	// Keys replaces JWKSURL, for tests and for a signer in the same process.
	Keys KeyProvider

	// Algorithms lists what is accepted. Default: AlgEdDSA only.
	Algorithms []string
	// MaxLifetime is the longest accepted time between "iat" and "exp".
	// Zero is 120 seconds; a negative value switches the check off.
	MaxLifetime time.Duration
	// Leeway is the accepted clock skew. Zero is 5 seconds.
	Leeway time.Duration

	// RequireOrg refuses a token without "org" or without "org_scope".
	RequireOrg bool
	// RequirePerms refuses a token without "perms". An empty list is accepted.
	RequirePerms bool

	// HTTPClient fetches the key set. Nil is a client that does not follow
	// redirects. A request is bounded to 5 seconds with any client.
	HTTPClient *http.Client
	// Refresh is how old the key set may get before the next use of it loads a
	// new one in the background. Zero is 5 minutes.
	Refresh time.Duration
	// Now is the clock. Nil is time.Now.
	Now func() time.Time
	// SeenJTI is an optional replay check: true refuses the token. It is only
	// asked about tokens that passed every other check.
	SeenJTI func(jti string, exp time.Time) bool
}

// JWKSVerifier verifies tokens another party signed with an asymmetric key.
// The algorithms, the issuer and the audience are fixed by its options; the
// only thing taken from the header of a token is the key id.
type JWKSVerifier struct {
	opts   JWKSVerifierOptions
	keys   KeyProvider
	parser *jwt.Parser
}

// NewJWKSVerifier checks the options. It sends no request: the issuer may start
// later, and until its keys are loaded every token fails with
// ErrKeysUnavailable (see Ready).
func NewJWKSVerifier(opts JWKSVerifierOptions) (*JWKSVerifier, error) {
	if opts.Issuer == "" || opts.Audience == "" {
		return nil, errors.New("auth: a verifier needs an issuer and an audience")
	}
	if len(opts.Algorithms) == 0 {
		opts.Algorithms = []string{AlgEdDSA}
	}
	for _, alg := range opts.Algorithms {
		if alg != AlgEdDSA && alg != AlgES256 && alg != AlgRS256 {
			return nil, fmt.Errorf("auth: algorithm %q is not supported by the verifier", alg)
		}
	}
	if opts.Leeway < 0 || opts.Refresh < 0 {
		return nil, errors.New("auth: leeway and refresh must not be negative")
	}
	if opts.MaxLifetime == 0 {
		opts.MaxLifetime = defaultMaxLifetime
	}
	if opts.Leeway == 0 {
		opts.Leeway = defaultLeeway
	}
	if opts.Refresh == 0 {
		opts.Refresh = defaultKeyRefresh
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	keys := opts.Keys
	if keys == nil {
		u, err := url.Parse(opts.JWKSURL)
		// no credentials: the URL ends up in error messages
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return nil, errors.New("auth: the key set URL must be an absolute http or https URL without credentials")
		}
		client := opts.HTTPClient
		if client == nil {
			client = &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
		}
		keys = &jwksCache{url: opts.JWKSURL, client: client, refresh: opts.Refresh, now: opts.Now}
	}

	return &JWKSVerifier{
		opts: opts,
		keys: keys,
		parser: jwt.NewParser(
			jwt.WithValidMethods(opts.Algorithms),
			jwt.WithIssuer(opts.Issuer),
			jwt.WithAudience(opts.Audience),
			jwt.WithLeeway(opts.Leeway),
			jwt.WithExpirationRequired(),
			jwt.WithIssuedAt(),
			jwt.WithTimeFunc(opts.Now),
			jwt.WithStrictDecoding(),
		),
	}, nil
}

// Ready reports whether tokens can be verified, for a readiness probe. It loads
// the key set if it is not loaded yet; keys that are, serve on while the issuer
// is down. It always succeeds for a verifier with its own Keys.
func (v *JWKSVerifier) Ready(ctx context.Context) error {
	if c, ok := v.keys.(*jwksCache); ok {
		return c.ready(ctx)
	}
	return nil
}

// Verify checks a token and returns the principal it stands for. Every token
// that is not proven to be valid is refused.
func (v *JWKSVerifier) Verify(ctx context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, ErrMissingToken
	}
	if len(token) > maxTokenLength {
		return nil, invalidToken("token is too long")
	}

	claims := jwt.MapClaims{}
	_, err := v.parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		return v.key(ctx, t)
	})
	if errors.Is(err, ErrKeysUnavailable) {
		return nil, err
	}
	if errors.Is(err, jwt.ErrTokenExpired) {
		err = fmt.Errorf("%w: %w", ErrTokenExpired, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}

	p, err := v.principal(claims)
	if err != nil {
		return nil, err
	}
	if v.opts.SeenJTI != nil && v.opts.SeenJTI(p.JTI, p.ExpiresAt) {
		return nil, invalidToken("token was used before")
	}
	return p, nil
}

// key returns the key that must have signed t. The parser has checked that the
// algorithm of t is an accepted one.
func (v *JWKSVerifier) key(ctx context.Context, t *jwt.Token) (any, error) {
	// an extension this verifier does not understand must not be ignored
	for _, name := range []string{"crit", "b64"} {
		if _, ok := t.Header[name]; ok {
			return nil, fmt.Errorf("unsupported header parameter %q", name)
		}
	}
	kid, _ := t.Header["kid"].(string)
	if kid == "" {
		return nil, errors.New("no key id")
	}

	key, alg, err := v.keys.Key(ctx, kid)
	switch {
	case errors.Is(err, ErrUnknownKey):
		return nil, err
	case errors.Is(err, ErrKeysUnavailable):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}
	// what the key is decides, not what the token or the provider says it is
	keyAlg, err := algorithmOf(key)
	if err != nil {
		return nil, err
	}
	if alg != keyAlg || t.Method.Alg() != keyAlg {
		return nil, errors.New("key is not for the algorithm of the token")
	}
	return key, nil
}

// knownClaims are the claims a Principal has a field for, and "nbf".
var knownClaims = []string{"iss", "aud", "sub", "act", "org", "org_scope", "perms", "jti", "iat", "exp", "nbf"}

// principal checks what the parser does not and describes the caller.
func (v *JWKSVerifier) principal(claims jwt.MapClaims) (*Principal, error) {
	p := &Principal{Issuer: v.opts.Issuer, OrgScope: OrgScopeSelf}

	p.Subject, _ = claims["sub"].(string)
	if p.Subject == "" {
		return nil, invalidToken("no subject")
	}
	p.JTI, _ = claims["jti"].(string)
	if p.JTI == "" {
		return nil, invalidToken("no token id")
	}
	// the parser refused malformed values already
	p.Audience, _ = claims.GetAudience()
	iat, err := claims.GetIssuedAt()
	if err != nil || iat == nil {
		return nil, invalidToken("no issue time")
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil, invalidToken("no expiry")
	}
	p.IssuedAt, p.ExpiresAt = iat.Time, exp.Time
	lifetime := p.ExpiresAt.Sub(p.IssuedAt)
	if lifetime <= 0 {
		return nil, invalidToken("expires before it is issued")
	}
	if v.opts.MaxLifetime > 0 && lifetime > v.opts.MaxLifetime {
		return nil, invalidToken("lifetime is too long")
	}

	if err := v.readOrg(claims, p); err != nil {
		return nil, err
	}

	perms, hasPerms := claims["perms"]
	if hasPerms {
		list, ok := perms.([]any)
		if !ok {
			return nil, invalidToken("perms is not a list")
		}
		p.Perms = make([]string, 0, len(list))
		for _, item := range list {
			perm, ok := item.(string)
			if !ok {
				return nil, invalidToken("perms is not a list of strings")
			}
			p.Perms = append(p.Perms, perm)
		}
	} else if v.opts.RequirePerms {
		return nil, invalidToken("no perms")
	}

	if act, ok := claims["act"]; ok {
		actor, ok := act.(map[string]any)
		if !ok {
			return nil, invalidToken("act is not an object")
		}
		p.Actor, _ = actor["sub"].(string)
		// an actor that cannot be named must not disappear silently
		if p.Actor == "" {
			return nil, invalidToken("act has no subject")
		}
	}

	extra := maps.Clone(claims)
	maps.DeleteFunc(extra, func(name string, _ any) bool { return slices.Contains(knownClaims, name) })
	if len(extra) > 0 {
		p.Extra = extra
	}
	return p, nil
}

func (v *JWKSVerifier) readOrg(claims jwt.MapClaims, p *Principal) error {
	if org, ok := claims["org"]; ok {
		s, _ := org.(string)
		id, err := CanonicalOrgID(s)
		if err != nil {
			return invalidToken("org is not a UUID")
		}
		p.OrgID = id
	} else if v.opts.RequireOrg {
		return invalidToken("no org")
	}

	if scope, ok := claims["org_scope"]; ok {
		s, _ := scope.(string)
		p.OrgScope = OrgScope(s)
		if p.OrgScope != OrgScopeSelf && p.OrgScope != OrgScopeSubtree {
			return invalidToken("unknown org scope")
		}
	} else if v.opts.RequireOrg {
		return invalidToken("no org scope")
	}
	return nil
}

// CanonicalOrgID returns the id of an org in the form in which ids are stored and
// compared as strings: a UUID with hyphens, in lower case. It accepts that form in
// any case, and no other.
func CanonicalOrgID(s string) (string, error) {
	id, err := uuid.Parse(s)
	if err != nil || len(s) != uuidLength {
		return "", errors.New("not a UUID")
	}
	return id.String(), nil
}

// algorithmOf returns the one algorithm a public key is used with here.
func algorithmOf(key crypto.PublicKey) (string, error) {
	switch k := key.(type) {
	case ed25519.PublicKey:
		if len(k) == ed25519.PublicKeySize {
			return AlgEdDSA, nil
		}
	case *ecdsa.PublicKey:
		if k != nil && k.Curve == elliptic.P256() {
			return AlgES256, nil
		}
	case *rsa.PublicKey:
		if k != nil && k.N != nil && k.N.BitLen() >= minRSABits {
			return AlgRS256, nil
		}
	}
	return "", errors.New("auth: key must be Ed25519, ECDSA P-256 or RSA with at least 2048 bits")
}

type publicKey struct {
	key crypto.PublicKey
	alg string
}

// jwksCache is a KeyProvider over a key set URL. The number of requests does
// not depend on the number of tokens: one at a time, and at most one per
// keysRetryInterval whatever key ids the tokens name.
type jwksCache struct {
	url     string
	client  *http.Client
	refresh time.Duration
	now     func() time.Time

	mu        sync.Mutex
	keys      map[string]publicKey // nil until a key set was loaded
	etag      string
	fetchedAt time.Time     // when keys was last confirmed by the endpoint
	triedAt   time.Time     // when the last request was sent
	lastErr   error         // of the last request; nil when it succeeded
	inflight  chan struct{} // closed when the request under way ends
}

func (c *jwksCache) Key(ctx context.Context, kid string) (crypto.PublicKey, string, error) {
	usable := c.usable(ctx)
	c.mu.Lock()
	k, found := c.keys[kid]
	c.mu.Unlock()
	if found && usable {
		return k.key, k.alg, nil
	}

	// too old, or the issuer may have rotated its keys since
	if err := c.update(ctx); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.age() >= c.maxAge() {
		return nil, "", c.unavailable()
	}
	if k, found = c.keys[kid]; found {
		return k.key, k.alg, nil
	}
	if c.lastErr != nil {
		// the key may be a new one that could not be loaded
		return nil, "", c.unavailable()
	}
	return nil, "", ErrUnknownKey
}

func (c *jwksCache) ready(ctx context.Context) error {
	if c.usable(ctx) {
		return nil
	}
	if err := c.update(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.age() >= c.maxAge() {
		return c.unavailable()
	}
	return nil
}

// usable reports whether the loaded keys may still serve. When they are due for
// a refresh it starts one and does not wait: an issuer that hangs must not hold
// up requests that a key at hand can answer.
func (c *jwksCache) usable(ctx context.Context) bool {
	c.mu.Lock()
	age := c.age()
	c.mu.Unlock()
	if age >= c.maxAge() {
		return false
	}
	if age >= c.refresh {
		c.start(ctx)
	}
	return true
}

// maxAge is how old keys may get while the endpoint fails.
func (c *jwksCache) maxAge() time.Duration { return max(keysMaxStale, c.refresh) }

// age is how long ago the endpoint confirmed the keys. The caller holds mu.
func (c *jwksCache) age() time.Duration {
	if c.keys == nil {
		return time.Duration(1<<63 - 1)
	}
	return c.now().Sub(c.fetchedAt)
}

// unavailable is the error for keys that are missing or too old. The caller
// holds mu.
func (c *jwksCache) unavailable() error {
	if c.lastErr == nil {
		return ErrKeysUnavailable
	}
	return fmt.Errorf("%w: %w", ErrKeysUnavailable, c.lastErr)
}

// start asks the endpoint for the key set, unless it was asked a moment ago. The
// channel is closed when the request under way ends; it is nil when there is none.
func (c *jwksCache) start(ctx context.Context) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight == nil {
		if !c.triedAt.IsZero() && c.now().Sub(c.triedAt) < keysRetryInterval {
			return nil
		}
		c.triedAt = c.now()
		c.inflight = make(chan struct{})
		// not bound to the request that asks: others wait for this answer too
		go c.fetch(context.WithoutCancel(ctx), c.inflight)
	}
	return c.inflight
}

// update is start and waits for the answer. Its error is only that ctx ended;
// the result of the request is in lastErr.
func (c *jwksCache) update(ctx context.Context) error {
	done := c.start(ctx)
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *jwksCache) fetch(ctx context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, keysFetchTimeout)
	defer cancel()

	c.mu.Lock()
	etag := c.etag
	c.mu.Unlock()
	keys, newTag, err := c.get(ctx, etag)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastErr = err
	if err == nil {
		c.fetchedAt = c.now()
		if keys != nil {
			c.keys, c.etag = keys, newTag
		}
	}
	c.inflight = nil
	close(done)
}

// get returns nil keys when the endpoint says that etag is still current.
func (c *jwksCache) get(ctx context.Context, etag string) (map[string]publicKey, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := c.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotModified && etag != "" {
		return nil, etag, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("key set: status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxKeySetBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxKeySetBytes {
		return nil, "", errors.New("key set: too large")
	}
	keys, err := parseKeySet(body)
	return keys, res.Header.Get("ETag"), err
}

// parseKeySet keeps the keys that can verify a token here and skips the others:
// an issuer may publish keys for other purposes in the same set.
func parseKeySet(body []byte) (map[string]publicKey, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("key set: %w", err)
	}
	keys := make(map[string]publicKey, len(set.Keys))
	for _, raw := range set.Keys {
		var jwk jose.JSONWebKey
		if err := json.Unmarshal(raw, &jwk); err != nil || jwk.KeyID == "" || !jwk.IsPublic() {
			continue
		}
		if jwk.Use != "" && !strings.EqualFold(jwk.Use, "sig") {
			continue
		}
		alg, err := algorithmOf(jwk.Key)
		if err != nil || (jwk.Algorithm != "" && jwk.Algorithm != alg) {
			continue
		}
		if _, dup := keys[jwk.KeyID]; !dup {
			keys[jwk.KeyID] = publicKey{key: jwk.Key, alg: alg}
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("key set: no usable key")
	}
	return keys, nil
}
