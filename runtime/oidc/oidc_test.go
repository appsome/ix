package oidc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/oidc/oidctest"
	"github.com/appsome/ix/runtime/session"
)

// app is an application with a login, and a browser in front of it.
type app struct {
	*Handler
	t        *testing.T
	url      string
	provider *oidctest.Provider
	browser  *http.Client

	mu   sync.Mutex
	late time.Duration // how far the clock of the application is ahead
	errs []string
	seen bytes.Buffer // everything the browser got from the application
}

func newApp(t *testing.T, change func(*Config)) *app {
	t.Helper()
	a := &app{t: t, provider: oidctest.New(t)}
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	c := Config{
		Issuer: a.provider.URL, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret,
		RedirectURL: srv.URL + "/auth/callback", Keys: [][]byte{bytes.Repeat([]byte{1}, 32)},
		Sessions: session.Options{
			Store: session.NewMemoryStore(), Insecure: true,
			Now: func() time.Time {
				a.mu.Lock()
				defer a.mu.Unlock()
				return time.Now().Add(a.late)
			},
			OnError: func(_ *http.Request, err error) {
				a.mu.Lock()
				defer a.mu.Unlock()
				a.errs = append(a.errs, err.Error())
			},
		},
	}
	if change != nil {
		change(&c)
	}
	var err error
	if a.Handler, err = New(c); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/", func(w http.ResponseWriter, r *http.Request) { a.Handler.ServeHTTP(w, r) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "page "+r.URL.RequestURI()) })
	h = mux
	a.browser = a.newBrowser()
	return a
}

func (a *app) newBrowser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Transport: recorder{a}}
}

// recorder writes down what the application sends to the browser.
type recorder struct{ *app }

func (rec recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || "http://"+r.URL.Host != rec.url {
		return res, err
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	rec.mu.Lock()
	defer rec.mu.Unlock()
	_ = res.Header.Write(&rec.seen)
	rec.seen.Write(body)
	return res, err
}

func (a *app) get(path string) (status int, body string) {
	a.t.Helper()
	res, err := a.browser.Get(a.url + path)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

type info struct {
	Subject string
	Data    map[string]string
	CSRF    string `json:"csrf_token"`
}

// who returns the session of the browser, or nil.
func (a *app) who() *info {
	a.t.Helper()
	status, body := a.get("/auth/session")
	if status == http.StatusUnauthorized {
		return nil
	}
	var i info
	if err := json.Unmarshal([]byte(body), &i); err != nil || status != http.StatusOK {
		a.t.Fatalf("session: %d %s", status, body)
	}
	return &i
}

// login signs in and expects to end at page.
func (a *app) login(query, page string) {
	a.t.Helper()
	if _, body := a.get("/auth/login" + query); body != "page "+page {
		a.t.Errorf("login%s ended at %q, want %q; errors: %q", query, body, page, a.errs)
	}
}

func (a *app) post(path, csrf string) (status int, redirect string) {
	a.t.Helper()
	req, _ := http.NewRequest("POST", a.url+path, nil)
	req.Header.Set("Origin", a.url)
	req.Header.Set(session.CSRFHeader, csrf)
	res, err := a.browser.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var answer struct{ Redirect string }
	_ = json.NewDecoder(res.Body).Decode(&answer)
	return res.StatusCode, answer.Redirect
}

func (a *app) wait(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.late += d
}

func TestLogin(t *testing.T) {
	var got Identity
	a := newApp(t, func(c *Config) {
		c.OnLogin = func(_ context.Context, id Identity) (map[string]string, error) {
			got = id
			return map[string]string{"name": id.Name}, nil
		}
	})
	if a.who() != nil {
		t.Fatal("signed in before the login")
	}
	a.login("?return_to=/orders%3Fpage=2", "/orders?page=2")
	who := a.who()
	if who == nil || who.Subject != "ada" || who.Data["name"] != "Ada Lovelace" || who.CSRF == "" {
		t.Errorf("session: %+v", who)
	}
	if got.Subject != "ada" || got.Email != "ada@example.com" || !got.EmailVerified || got.Name != "Ada Lovelace" ||
		got.Locale != "en" || time.Since(got.AuthTime) > time.Minute || got.Claims["iss"] != a.provider.URL {
		t.Errorf("identity: %+v", got)
	}
	u, _ := url.Parse(a.url)
	if cookies := a.browser.Jar.Cookies(u); len(cookies) != 1 || cookies[0].Name != "session" {
		t.Errorf("cookies after the login: %v", cookies)
	}
	if len(a.errs) != 0 {
		t.Errorf("errors: %q", a.errs)
	}
}

func TestLogin_WhereItGoes(t *testing.T) {
	a := newApp(t, func(c *Config) { c.PostLoginRedirect = "/home" })
	for returnTo, page := range map[string]string{
		"":                              "/home",
		"/a/b?c=d&e=/f":                 "/a/b?c=d&e=/f",
		"https://evil.example/":         "/home",
		"//evil.example/":               "/home",
		"/\\evil.example/":              "/home",
		"/\t/evil.example/":             "/home",
		"javascript:alert(1)":           "/home",
		"evil.example":                  "/home",
		"/" + strings.Repeat("x", 4000): "/home",
		longest:                         longest,
		longest + "x":                   "/home",
	} {
		a.login("?return_to="+url.QueryEscape(returnTo), page)
	}

	// Browsers drop a cookie of more than 4096 bytes.
	res := httptest.NewRecorder()
	a.ServeHTTP(res, httptest.NewRequest("GET", "/auth/login?return_to="+url.QueryEscape(longest), nil))
	if cookie := res.Header().Get("Set-Cookie"); len(cookie) > 3000 {
		t.Errorf("the login cookie has %d bytes", len(cookie))
	}
}

// longest is the longest return_to that is kept, with characters that JSON makes long.
var longest = "/a?x" + strings.Repeat("<&>", 332) // 1000 bytes

func TestLogin_PassesPromptAndHint(t *testing.T) {
	a := newApp(t, nil)
	a.login("?prompt=create&login_hint=bob%2Bx@example.com", "/")
	a.login("?prompt=none&scope=admin", "/")
	sent := a.provider.Requests("/authorize")
	if got := sent[0]; got.Get("prompt") != "create" || got.Get("login_hint") != "bob+x@example.com" ||
		got.Get("scope") != "openid profile email offline_access" {
		t.Errorf("sent %v", got)
	}
	if got := sent[1]; got.Has("prompt") || got.Has("login_hint") || strings.Contains(got.Get("scope"), "admin") {
		t.Errorf("sent %v", got)
	}
	if sent[0].Get("state") == sent[1].Get("state") || sent[0].Get("nonce") == sent[1].Get("nonce") ||
		sent[0].Get("code_challenge") == sent[1].Get("code_challenge") {
		t.Error("two logins share a secret")
	}
}

func TestLogin_Refused(t *testing.T) {
	for name, tt := range map[string]struct {
		behavior func(*oidctest.Behavior)
		page     string
		log      string
	}{
		"person cancels":   {func(b *oidctest.Behavior) { b.LoginError = "access_denied" }, "provider", "access_denied"},
		"provider is down": {func(b *oidctest.Behavior) { b.Down = true }, "provider", "EOF"},
		"wrong nonce":      {func(b *oidctest.Behavior) { b.IDToken = map[string]any{"nonce": "x"} }, "provider", "nonce"},
		"wrong audience":   {func(b *oidctest.Behavior) { b.IDToken = map[string]any{"aud": "other"} }, "provider", "audience"},
		"wrong issuer":     {func(b *oidctest.Behavior) { b.IDToken = map[string]any{"iss": "https://evil.example"} }, "provider", "issue"},
		"expired":          {func(b *oidctest.Behavior) { b.IDToken = map[string]any{"exp": 1} }, "provider", "expired"},
		"somebody else":    {func(b *oidctest.Behavior) { b.IDToken = map[string]any{"sub": "eve"} }, "provider", "somebody else"},
		"application's no": {func(b *oidctest.Behavior) { b.User = map[string]any{"sub": "bob"} }, "denied", "no bobs"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, func(c *Config) {
				c.LoginPage = "/welcome?lang=en"
				c.OnLogin = func(_ context.Context, id Identity) (map[string]string, error) {
					if id.Subject == "bob" {
						return nil, errors.New("no bobs")
					}
					return nil, nil
				}
			})
			a.provider.Set(tt.behavior)
			a.login("", "/welcome?error="+tt.page+"&lang=en")
			if a.who() != nil {
				t.Error("signed in")
			}
			if len(a.errs) != 1 || !strings.Contains(a.errs[0], tt.log) {
				t.Errorf("logged %q, want something about %q", a.errs, tt.log)
			}
		})
	}
}

// callbackOf starts a login and returns the callback the provider answers with.
func (a *app) callbackOf(query string) string {
	a.t.Helper()
	browser := *a.browser
	browser.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		if r.URL.Path == callbackPath {
			return http.ErrUseLastResponse
		}
		return nil
	}
	res, err := browser.Get(a.url + "/auth/login" + query)
	if err != nil {
		a.t.Fatal(err)
	}
	res.Body.Close()
	return strings.TrimPrefix(res.Header.Get("Location"), a.url)
}

func TestCallback_OnlyForTheLoginItBelongsTo(t *testing.T) {
	a := newApp(t, nil)
	refused := func(name, callback string) {
		t.Helper()
		if _, body := a.get(callback); body != "page /login?error=state" {
			t.Errorf("%s: ended at %q", name, body)
		}
	}
	// Tabs that find out at once that the session is over.
	first, second, third := a.callbackOf("?return_to=/1"), a.callbackOf("?return_to=/2"), a.callbackOf("?return_to=/3")
	for callback, page := range map[string]string{second: "/2", first: "/1", third: "/3"} {
		if _, body := a.get(callback); body != "page "+page {
			t.Errorf("tab %s ended at %q", page, body)
		}
	}
	refused("replay", second)
	refused("no state", "/auth/callback?code=x")
	refused("error with a wrong state", "/auth/callback?error=access_denied&state=x")

	// The callback of somebody else does not work in this browser.
	other := a.callbackOf("")
	a.browser = a.newBrowser()
	refused("another browser", other)
	if a.who() != nil {
		t.Error("signed in with the login of somebody else")
	}

	late := a.callbackOf("")
	a.wait(flowAge)
	refused("too late", late)
}

func TestLogin_LimitsTheLoginsOnTheirWay(t *testing.T) {
	a := newApp(t, nil)
	var old []string
	for range maxFlows {
		old = append(old, a.callbackOf(""))
	}
	last := a.callbackOf("?return_to=/last")
	u, _ := url.Parse(a.url)
	if cookies := a.browser.Jar.Cookies(u); len(cookies) != 1 {
		t.Errorf("%d cookies", len(cookies))
	}
	for _, callback := range old {
		if _, body := a.get(callback); body != "page /login?error=state" {
			t.Errorf("an old login ended at %q", body)
		}
	}
	if _, body := a.get(last); body != "page /last" {
		t.Errorf("the last login ended at %q", body)
	}
}

func TestLogin_ReplacesTheSession(t *testing.T) {
	a := newApp(t, nil)
	a.login("", "/")
	first := a.who().CSRF
	a.provider.Set(func(b *oidctest.Behavior) { b.User = map[string]any{"sub": "bob"} })
	a.login("", "/")
	if who := a.who(); who.Subject != "bob" || who.CSRF == first {
		t.Errorf("session: %+v", who)
	}
}

func TestCheck(t *testing.T) {
	a := newApp(t, nil)
	a.login("", "/")
	refreshes := func(want int) {
		t.Helper()
		if n := len(a.provider.Requests("/token")) - 1; n != want {
			t.Errorf("%d refreshes, want %d", n, want)
		}
	}
	a.who()
	refreshes(0)
	a.wait(16 * time.Minute)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if a.who() == nil {
				t.Error("signed out")
			}
		})
	}
	wg.Wait()
	refreshes(1)

	// The provider has replaced the refresh token, so this works only with the new one.
	a.wait(16 * time.Minute)
	if a.who() == nil {
		t.Error("signed out: the new refresh token was not kept")
	}
	refreshes(2)
	a.provider.Set(func(b *oidctest.Behavior) { b.KeepRefreshToken = true })
	for range 2 {
		a.wait(16 * time.Minute)
		if a.who() == nil {
			t.Error("signed out: the old refresh token was not kept")
		}
	}
	refreshes(4)

	a.provider.Set(func(b *oidctest.Behavior) { b.Down = true })
	a.wait(16 * time.Minute)
	if a.who() == nil {
		t.Error("signed out because the provider is down")
	}
	a.provider.Set(func(b *oidctest.Behavior) { b.Down, b.RefreshError = false, "temporarily_unavailable" })
	a.wait(2 * time.Minute)
	if a.who() == nil {
		t.Error("signed out because the provider has a problem")
	}
	a.provider.Set(func(b *oidctest.Behavior) { b.RefreshError = "invalid_grant" })
	a.wait(2 * time.Minute)
	if a.who() != nil {
		t.Error("still signed in after the provider ended it")
	}
}

// A provider that takes the secret only in the header ends a session also when a new
// replica asks first.
func TestCheck_NewReplica(t *testing.T) {
	a := newApp(t, nil)
	a.login("", "/")
	var err error
	if a.Handler, err = New(a.cfg); err != nil {
		t.Fatal(err)
	}
	a.provider.Set(func(b *oidctest.Behavior) { b.RefreshError = "invalid_grant" })
	before := len(a.provider.Requests("/token"))
	a.wait(16 * time.Minute)
	if a.who() != nil {
		t.Error("still signed in after the provider ended it")
	}
	if n := len(a.provider.Requests("/token")) - before; n != 1 {
		t.Errorf("the refresh token was sent %d times", n)
	}
}

func TestCheck_WhileKeysAreReplaced(t *testing.T) {
	old, fresh := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	a := newApp(t, nil)
	a.login("", "/")
	restart := func(keys ...[]byte) {
		t.Helper()
		c := a.cfg
		c.Keys = keys
		var err error
		if a.Handler, err = New(c); err != nil {
			t.Fatal(err)
		}
	}
	restart(fresh, old)
	a.wait(16 * time.Minute)
	if a.who() == nil {
		t.Fatal("signed out")
	}
	restart(fresh)
	a.wait(16 * time.Minute)
	if a.who() == nil || len(a.errs) != 0 {
		t.Errorf("the token was not encrypted again: %q", a.errs)
	}
}

func TestLogout(t *testing.T) {
	var out []string
	a := newApp(t, func(c *Config) {
		c.PostLogoutRedirect = "/bye"
		c.OnLogout = func(_ context.Context, s *session.Session) { out = append(out, s.Subject) }
	})
	end := a.provider.URL + "/end?client_id=test-client&post_logout_redirect_uri=" + url.QueryEscape(a.url+"/bye")
	a.login("", "/")
	if status, _ := a.post("/auth/logout", "wrong"); status != http.StatusForbidden || a.who() == nil {
		t.Errorf("logout with a wrong token: %d", status)
	}
	if status, _ := a.get("/auth/logout"); status != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", status)
	}
	status, redirect := a.post("/auth/logout", a.who().CSRF)
	if status != http.StatusOK || redirect != end || a.who() != nil || a.provider.ValidRefreshTokens() != 0 {
		t.Errorf("logout: %d to %q, signed in: %v, %d refresh tokens", status, redirect, a.who() != nil, a.provider.ValidRefreshTokens())
	}
	if !slices.Equal(out, []string{"ada"}) {
		t.Errorf("OnLogout ran for %q", out)
	}
	// The session may be gone already, the person still wants to leave the provider.
	if status, redirect := a.post("/auth/logout", ""); status != http.StatusOK || redirect != end || len(out) != 1 {
		t.Errorf("without a session: %d to %q", status, redirect)
	}

	// The refresh token is replaced by the request that signs out.
	a.login("", "/")
	csrf := a.who().CSRF
	a.wait(16 * time.Minute)
	if a.post("/auth/logout", csrf); a.provider.ValidRefreshTokens() != 0 {
		t.Error("the new refresh token still works")
	}

	a.login("", "/")
	csrf = a.who().CSRF
	a.provider.Set(func(b *oidctest.Behavior) { b.Down = true })
	if status, _ := a.post("/auth/logout", csrf); status != http.StatusOK || a.who() != nil {
		t.Errorf("logout while the provider is down: %d", status)
	}
}

func TestLogout_PageLeaves(t *testing.T) {
	a := newApp(t, nil)
	a.login("", "/")
	ctx, leave := context.WithCancel(context.Background())
	a.cfg.OnLogout = func(context.Context, *session.Session) { leave() }
	u, _ := url.Parse(a.url)
	r := httptest.NewRequest("POST", "/auth/logout", nil).WithContext(ctx)
	r.AddCookie(a.browser.Jar.Cookies(u)[0])
	r.Header.Set("Origin", a.url)
	r.Header.Set(session.CSRFHeader, a.who().CSRF)
	a.ServeHTTP(httptest.NewRecorder(), r)
	if a.provider.ValidRefreshTokens() != 0 || len(a.errs) != 0 {
		t.Errorf("%d refresh tokens, errors %q", a.provider.ValidRefreshTokens(), a.errs)
	}
}

func TestLogoutAll(t *testing.T) {
	a := newApp(t, nil)
	first := a.browser
	a.login("", "/")
	a.browser = a.newBrowser()
	if status, _ := a.post("/auth/logout-all", ""); status != http.StatusUnauthorized {
		t.Errorf("without a session: %d", status)
	}
	a.login("", "/")
	if status, redirect := a.post("/auth/logout-all", a.who().CSRF); status != http.StatusOK || !strings.HasPrefix(redirect, a.provider.URL) {
		t.Errorf("%d %q", status, redirect)
	}
	if a.who() != nil {
		t.Error("this browser is still signed in")
	}
	if a.browser = first; a.who() != nil {
		t.Error("the other browser is still signed in")
	}

	// A principal from elsewhere, such as a bearer token, has no browsers.
	r := httptest.NewRequest("POST", "/auth/logout-all", nil)
	r = r.WithContext(auth.WithPrincipal(r.Context(), &auth.Principal{Subject: "svc:x"}))
	res := httptest.NewRecorder()
	a.ServeHTTP(res, r)
	if res.Code != http.StatusUnauthorized {
		t.Errorf("with a principal from elsewhere: %d", res.Code)
	}
}

func TestSecretInBody(t *testing.T) {
	a := newApp(t, nil)
	a.provider.Set(func(b *oidctest.Behavior) { b.SecretInBody = true })
	a.login("", "/")
	a.wait(16 * time.Minute)
	if a.who() == nil {
		t.Fatal("signed out")
	}
	// The header once, then only the body.
	if n := len(a.provider.Requests("/token")); n != 3 {
		t.Errorf("%d calls to the token endpoint, want 3", n)
	}
	a.post("/auth/logout", a.who().CSRF)
	if len(a.errs) != 0 || a.provider.ValidRefreshTokens() != 0 {
		t.Errorf("%d refresh tokens, errors: %q", a.provider.ValidRefreshTokens(), a.errs)
	}
}

func TestNoTokenReachesTheBrowser(t *testing.T) {
	a := newApp(t, nil)
	a.login("?return_to=/x", "/x")
	a.wait(16 * time.Minute)
	a.post("/auth/logout", a.who().CSRF)
	tokens := a.provider.Tokens()
	if len(tokens) != 5 { // an ID token, and an access and a refresh token two times
		t.Fatalf("%d tokens", len(tokens))
	}
	for _, token := range tokens {
		if strings.Contains(a.seen.String(), token) {
			t.Errorf("the browser has seen %q", token)
		}
	}
	if !strings.Contains(a.seen.String(), "Set-Cookie: session=") {
		t.Error("the recording is empty")
	}
}

func TestStartsWhileTheProviderIsDown(t *testing.T) {
	a := newApp(t, nil)
	a.provider.Set(func(b *oidctest.Behavior) { b.Down = true })
	a.login("", "/login?error=provider")
	a.provider.Set(func(b *oidctest.Behavior) { b.Down = false })
	a.login("", "/")
}

func TestSealer(t *testing.T) {
	key := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	one, _ := newSealer([][]byte{key(1)})
	both, _ := newSealer([][]byte{key(2), key(1)})
	two, _ := newSealer([][]byte{key(2)})
	sealed := one.seal([]byte("text"), "a")
	if plain, err := both.open(sealed, "a"); err != nil || string(plain) != "text" {
		t.Errorf("%q %v", plain, err)
	}
	if _, err := two.open(both.seal([]byte("text"), "a"), "a"); err != nil {
		t.Error("the first key does not encrypt")
	}
	if bytes.Contains(sealed, []byte("text")) || bytes.Equal(sealed, one.seal([]byte("text"), "a")) {
		t.Error("the text or a repetition is visible")
	}
	changed := slices.Clone(sealed)
	changed[len(changed)-1] ^= 1
	for name, err := range map[string]error{
		"another use": second(one.open(sealed, "b")),
		"another key": second(two.open(sealed, "a")),
		"changed":     second(one.open(changed, "a")),
		"empty":       second(one.open(nil, "a")),
	} {
		if err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func second(_ []byte, err error) error { return err }

func TestNew_RefusesBadConfig(t *testing.T) {
	good := func() Config {
		return Config{
			Issuer: "https://id.example.com", ClientID: "c", RedirectURL: "https://app.example.com/auth/callback",
			Keys: [][]byte{make([]byte, 32)}, Sessions: session.Options{Store: session.NewMemoryStore()},
		}
	}
	if _, err := New(good()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"no issuer":             func(c *Config) { c.Issuer = "" },
		"issuer over http":      func(c *Config) { c.Issuer = "http://id.example.com" },
		"no client":             func(c *Config) { c.ClientID = "" },
		"no redirect":           func(c *Config) { c.RedirectURL = "" },
		"redirect to a path":    func(c *Config) { c.RedirectURL = "/auth/callback" },
		"redirect to elsewhere": func(c *Config) { c.RedirectURL = "https://app.example.com/callback" },
		"redirect over http":    func(c *Config) { c.RedirectURL = "http://app.example.com/auth/callback" },
		"insecure over https":   func(c *Config) { c.Sessions.Insecure = true },
		"no key":                func(c *Config) { c.Keys = nil },
		"short key":             func(c *Config) { c.Keys[0] = make([]byte, 31) },
		"no openid":             func(c *Config) { c.Scopes = []string{"email"} },
		"bad login page":        func(c *Config) { c.LoginPage = "http://a b/" },
		"no store":              func(c *Config) { c.Sessions.Store = nil },
	} {
		c := good()
		change(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	keys := [][]byte{bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)}
	encoded := base64.StdEncoding.EncodeToString(keys[0]) + ", " + base64.StdEncoding.EncodeToString(keys[1])
	for name, value := range map[string]string{
		"OIDC_ISSUER": "i", "OIDC_CLIENT_ID": "c", "OIDC_CLIENT_SECRET": "s", "OIDC_REDIRECT_URL": "r",
		"OIDC_SCOPES": "openid email", "OIDC_POST_LOGIN_REDIRECT": "/in", "OIDC_POST_LOGOUT_REDIRECT": "/out",
		"SESSION_ENC_KEY": encoded, "SESSION_IDLE": "1h", "SESSION_ABSOLUTE": "24h",
		"SESSION_ALLOWED_ORIGINS": "https://a, https://b", "SESSION_INSECURE": "true",
	} {
		t.Setenv(name, value)
	}
	want := Config{
		Issuer: "i", ClientID: "c", ClientSecret: "s", RedirectURL: "r", Scopes: []string{"openid", "email"},
		PostLoginRedirect: "/in", PostLogoutRedirect: "/out", Keys: keys,
		Sessions: session.Options{
			Idle: time.Hour, Absolute: 24 * time.Hour, AllowedOrigins: []string{"https://a", "https://b"}, Insecure: true,
		},
	}
	if got, err := ConfigFromEnv(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v (%v)\nwant %+v", got, err, want)
	}
	for name, value := range map[string]string{
		"SESSION_ENC_KEY": "c2hvcnQ=", "SESSION_IDLE": "8", "SESSION_ABSOLUTE": "-1h", "SESSION_INSECURE": "maybe",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("error: %v", err)
			}
		})
	}
}
