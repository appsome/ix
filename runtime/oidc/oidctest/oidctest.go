// Package oidctest is an OpenID Connect provider for tests of code behind package oidc.
// Do not import it outside tests.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// The one client the provider knows.
const (
	ClientID     = "test-client"
	ClientSecret = "test secret/+"
)

// Behavior is what a test can change about the provider with Set.
type Behavior struct {
	// User are the claims of the person that every login signs in. "sub" is required.
	// The ID token has only this one, the user info has all of them.
	User map[string]any
	// IDToken are claims that replace those of the ID token.
	IDToken map[string]any
	// LoginError makes the login end with this error, such as "access_denied".
	LoginError string
	// RefreshError makes a refresh fail with this error, such as "invalid_grant".
	RefreshError string
	// KeepRefreshToken stops the provider from giving a new refresh token with each
	// refresh. When it does give one, the old one stops working.
	KeepRefreshToken bool
	// SecretInBody makes the provider refuse a client secret in the header.
	SecretInBody bool
	// Down makes the provider drop every connection.
	Down bool
}

// Provider signs people in without asking.
type Provider struct {
	URL string // the issuer

	mu       sync.Mutex
	behavior Behavior
	key      *ecdsa.PrivateKey
	logins   map[string]url.Values // by code
	access   map[string]bool
	refresh  map[string]bool
	tokens   []string
	requests []*http.Request
}

// New starts a provider that is closed when the test ends. It signs in "ada".
func New(t testing.TB) *Provider {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("oidctest: %v", err)
	}
	p := &Provider{
		key: key, logins: map[string]url.Values{}, access: map[string]bool{}, refresh: map[string]bool{},
		behavior: Behavior{User: map[string]any{
			"sub": "ada", "name": "Ada Lovelace", "email": "ada@example.com", "email_verified": true, "locale": "en",
		}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userInfo)
	mux.HandleFunc("POST /revoke", p.revoke)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.behavior.Down {
			panic(http.ErrAbortHandler)
		}
		_ = r.ParseForm()
		p.requests = append(p.requests, r)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.URL = srv.URL
	return p
}

// Set changes how the provider behaves from now on.
func (p *Provider) Set(change func(*Behavior)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(&p.behavior)
}

// Tokens returns every token the provider has given out. None of them may reach a
// browser.
func (p *Provider) Tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.tokens)
}

// Requests returns the parameters of the requests to a path, such as "/authorize",
// "/token" or "/revoke".
func (p *Provider) Requests(path string) (params []url.Values) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.requests {
		if r.URL.Path == path {
			params = append(params, r.Form)
		}
	}
	return params
}

// ValidRefreshTokens says how many refresh tokens would still be accepted.
func (p *Provider) ValidRefreshTokens() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.refresh)
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	answer(w, http.StatusOK, map[string]any{
		"issuer":                                p.URL,
		"authorization_endpoint":                p.URL + "/authorize",
		"token_endpoint":                        p.URL + "/token",
		"jwks_uri":                              p.URL + "/keys",
		"userinfo_endpoint":                     p.URL + "/userinfo",
		"revocation_endpoint":                   p.URL + "/revoke",
		"end_session_endpoint":                  p.URL + "/end",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"ES256"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	answer(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: p.key.Public(), KeyID: "1", Algorithm: "ES256", Use: "sig"}}})
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	back, err := url.Parse(r.Form.Get("redirect_uri"))
	if err != nil || r.Form.Get("client_id") != ClientID || r.Form.Get("response_type") != "code" ||
		r.Form.Get("code_challenge_method") != "S256" || !strings.Contains(r.Form.Get("scope"), "openid") {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	query := url.Values{"state": {r.Form.Get("state")}}
	if p.behavior.LoginError != "" {
		query.Set("error", p.behavior.LoginError)
	} else {
		code := rand.Text()
		p.logins[code] = r.Form
		query.Set("code", code)
	}
	back.RawQuery = query.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// client says whether the request comes from the one client.
func (p *Provider) client(w http.ResponseWriter, r *http.Request) bool {
	id, secret, inHeader := r.BasicAuth()
	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)
	if !inHeader {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	ok := id == ClientID && secret == ClientSecret && inHeader != p.behavior.SecretInBody
	if !ok {
		answer(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
	}
	return ok
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if !p.client(w, r) {
		return
	}
	refuse := func(code string) { answer(w, http.StatusBadRequest, map[string]string{"error": code}) }
	body := map[string]any{"token_type": "Bearer", "expires_in": 300}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		code := r.PostForm.Get("code")
		login := p.logins[code]
		delete(p.logins, code)
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if login == nil || login.Get("redirect_uri") != r.PostForm.Get("redirect_uri") ||
			login.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
			refuse("invalid_grant")
			return
		}
		now := time.Now()
		claims := map[string]any{
			"iss": p.URL, "aud": ClientID, "sub": p.behavior.User["sub"], "nonce": login.Get("nonce"),
			"iat": now.Unix(), "auth_time": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		}
		maps.Copy(claims, p.behavior.IDToken)
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: p.key, KeyID: "1"}}, nil)
		if err == nil {
			body["id_token"], err = jwt.Signed(signer).Claims(claims).Serialize()
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		p.tokens = append(p.tokens, body["id_token"].(string))
		if strings.Contains(login.Get("scope"), "offline_access") {
			body["refresh_token"] = p.issue(p.refresh)
		}
	case "refresh_token":
		old := r.PostForm.Get("refresh_token")
		if p.behavior.RefreshError != "" {
			refuse(p.behavior.RefreshError)
			return
		}
		if !p.refresh[old] {
			refuse("invalid_grant")
			return
		}
		if !p.behavior.KeepRefreshToken {
			delete(p.refresh, old)
			body["refresh_token"] = p.issue(p.refresh)
		}
	default:
		refuse("unsupported_grant_type")
		return
	}
	body["access_token"] = p.issue(p.access)
	answer(w, http.StatusOK, body)
}

func (p *Provider) issue(valid map[string]bool) string {
	token := rand.Text()
	valid[token] = true
	p.tokens = append(p.tokens, token)
	return token
}

func (p *Provider) userInfo(w http.ResponseWriter, r *http.Request) {
	if !p.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
		answer(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	answer(w, http.StatusOK, p.behavior.User)
}

func (p *Provider) revoke(w http.ResponseWriter, r *http.Request) {
	if p.client(w, r) {
		delete(p.refresh, r.PostForm.Get("token"))
	}
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
