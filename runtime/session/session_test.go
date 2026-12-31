package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/auth"
)

const origin = "https://app.example.com"

// world is a manager with a clock that only moves when told to.
type world struct {
	*Manager
	t     *testing.T
	store Store
	now   time.Time
	errs  []error
}

func newWorld(t *testing.T, change func(*Options)) *world {
	t.Helper()
	w := &world{t: t, store: NewMemoryStore(), now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	o := Options{
		Store: w.store, AllowedOrigins: []string{origin + "/"},
		Now:     func() time.Time { return w.now },
		OnError: func(_ *http.Request, err error) { w.errs = append(w.errs, err) },
	}
	if change != nil {
		change(&o)
	}
	m, err := NewManager(o)
	if err != nil {
		t.Fatal(err)
	}
	w.Manager, w.store = m, m.opts.Store
	return w
}

// login starts a session and returns its cookie.
func (w *world) login(s Session, cookies ...*http.Cookie) *http.Cookie {
	w.t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	if err := w.Start(rec, r, s); err != nil {
		w.t.Fatal(err)
	}
	return rec.Result().Cookies()[0]
}

// send runs a request through Protect. It returns what the handler behind it saw, or
// nil when the request did not get there.
func (w *world) send(method string, c *http.Cookie, header ...string) (*httptest.ResponseRecorder, *http.Request) {
	r := httptest.NewRequest(method, "/", nil)
	if c != nil {
		r.AddCookie(c)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	var seen *http.Request
	rec := httptest.NewRecorder()
	w.Protect(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r })).ServeHTTP(rec, r)
	return rec, seen
}

// session returns the session a GET with c has, or nil.
func (w *world) session(c *http.Cookie) *Session {
	w.t.Helper()
	rec, seen := w.send("GET", c)
	if seen == nil {
		w.t.Fatalf("GET was answered with %d %s", rec.Code, rec.Body)
	}
	s, ok := From(seen.Context())
	if _, hasPrincipal := auth.PrincipalFrom(seen.Context()); hasPrincipal != ok {
		w.t.Fatalf("session: %v, principal: %v", ok, hasPrincipal)
	}
	return s
}

func TestStart(t *testing.T) {
	w := newWorld(t, nil)
	c := w.login(Session{Subject: "ada", Data: map[string]string{"name": "Ada"}, CSRFToken: "chosen", EndsAt: w.now})
	if c.Name != "__Host-session" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode ||
		c.Path != "/" || c.Domain != "" || c.MaxAge != 30*24*3600 || len(c.Value) != 43 {
		t.Errorf("cookie: %+v", c)
	}
	s := w.session(c)
	if s == nil || s.Subject != "ada" || s.Data["name"] != "Ada" || !s.AuthTime.IsZero() ||
		s.CSRFToken == "chosen" || len(s.CSRFToken) != 43 || s.CSRFToken == c.Value {
		t.Errorf("session: %+v", s)
	}
	_, seen := w.send("GET", c)
	if p, _ := auth.PrincipalFrom(seen.Context()); p.Subject != "user:ada" {
		t.Errorf("principal: %+v", p)
	}
	at := w.now.Add(-time.Hour)
	if s := w.session(w.login(Session{Subject: "ada", AuthTime: at})); !s.AuthTime.Equal(at) {
		t.Errorf("auth time: %v", s.AuthTime)
	}
	if err := w.Start(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), Session{}); err == nil {
		t.Error("a session without a subject was started")
	}
}

func TestStart_KeepsOnlyTheHashOfTheID(t *testing.T) {
	w := newWorld(t, nil)
	c := w.login(Session{Subject: "ada"})
	for key, s := range w.store.(*memoryStore).sessions {
		if raw, _ := json.Marshal(s); strings.Contains(key, c.Value) || strings.Contains(string(raw), c.Value) || len(key) != 32 {
			t.Errorf("the store knows the id: %q %s", key, raw)
		}
	}
}

func TestStart_EndsTheSessionTheBrowserHad(t *testing.T) {
	w := newWorld(t, nil)
	first := w.login(Session{Subject: "eve"})
	second := w.login(Session{Subject: "ada"}, first)
	if first.Value == second.Value || w.session(first) != nil || w.session(second) == nil {
		t.Error("the old session still works, or the new one does not")
	}
}

func TestStart_SweepsExpiredSessions(t *testing.T) {
	w := newWorld(t, nil)
	w.login(Session{Subject: "ada"})
	w.now = w.now.Add(9 * time.Hour)
	w.login(Session{Subject: "bob"})
	if n := len(w.store.(*memoryStore).sessions); n != 1 {
		t.Errorf("%d sessions are stored, want 1", n)
	}
}

func TestInsecure(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Insecure, o.CookieName = true, "shop" })
	c := w.login(Session{Subject: "ada"})
	if c.Name != "shop" || c.Secure || !c.HttpOnly {
		t.Errorf("cookie: %+v", c)
	}
	if w.session(c) == nil {
		t.Error("no session")
	}
}

func TestProtect_WithoutASession(t *testing.T) {
	w := newWorld(t, nil)
	for name, c := range map[string]*http.Cookie{"no cookie": nil, "unknown id": {Name: "__Host-session", Value: "x"}} {
		rec, seen := w.send("POST", c)
		if seen == nil {
			t.Fatalf("%s: answered with %d", name, rec.Code)
		}
		if _, ok := auth.PrincipalFrom(seen.Context()); ok || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: there is a principal, or the cookie changed", name)
		}
	}
}

func TestExpiry(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Idle, o.Absolute = time.Hour, 3*time.Hour })
	idle, used := w.login(Session{Subject: "ada"}), w.login(Session{Subject: "ada"})
	step := func(d time.Duration, idleWorks, usedWorks bool) {
		t.Helper()
		w.now = w.now.Add(d)
		if works := w.session(used) != nil; works != usedWorks {
			t.Errorf("the session in use works: %v", works)
		}
		if idleWorks {
			return // asking would be using it
		}
		if w.session(idle) != nil {
			t.Error("the idle session works")
		}
	}
	step(59*time.Minute, true, true)
	step(time.Minute, false, true)
	step(59*time.Minute, false, true)
	step(59*time.Minute, false, true)
	step(time.Minute+59*time.Second, false, true)
	step(time.Second, false, false)
}

// countingStore counts the updates that write.
type countingStore struct {
	Store
	updates atomic.Int32
}

func (c *countingStore) Update(ctx context.Context, key []byte, change func(*Session) bool) error {
	return c.Store.Update(ctx, key, func(s *Session) bool {
		write := change(s)
		if write {
			c.updates.Add(1)
		}
		return write
	})
}

func TestProtect_WritesAtMostOnceAMinute(t *testing.T) {
	store := &countingStore{Store: NewMemoryStore()}
	w := newWorld(t, func(o *Options) { o.Store = store })
	c := w.login(Session{Subject: "ada"})
	for range 180 {
		w.now = w.now.Add(time.Second)
		w.session(c)
	}
	if n := store.updates.Load(); n != 3 {
		t.Errorf("%d writes in three minutes, want 3", n)
	}
}

func TestProtect_ParallelRequestsWriteOnce(t *testing.T) {
	store := &countingStore{Store: &crowdStore{Store: NewMemoryStore(), all: make(chan struct{})}}
	w := newWorld(t, func(o *Options) { o.Store = store })
	c := w.login(Session{Subject: "ada"})
	w.now = w.now.Add(2 * time.Minute)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { w.send("GET", c) })
	}
	wg.Wait()
	if n := store.updates.Load(); n != 1 {
		t.Errorf("%d writes, want 1", n)
	}
}

func TestProtect_WebSocketIsNoUse(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Idle = time.Hour })
	c := w.login(Session{Subject: "ada"})
	lived := time.Duration(0)
	for ; lived < 3*time.Hour; lived += time.Minute {
		w.now = w.now.Add(time.Minute)
		if _, seen := w.send("GET", c, "Upgrade", "websocket", "Origin", origin); seen == nil {
			t.Fatal("refused")
		} else if _, ok := From(seen.Context()); !ok {
			break
		}
	}
	if lived != 59*time.Minute {
		t.Errorf("a page that only opens WebSockets keeps its session for %v, want 59m", lived)
	}
}

func TestAllowedOrigins_DefaultPort(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.AllowedOrigins = []string{origin + ":443", "http://dev.example.com:80"} })
	c := w.login(Session{Subject: "ada"})
	token := w.session(c).CSRFToken
	for _, from := range []string{origin, "http://dev.example.com"} {
		if _, seen := w.send("POST", c, CSRFHeader, token, "Origin", from); seen == nil {
			t.Errorf("%s was refused", from)
		}
	}
}

func TestCSRF(t *testing.T) {
	w := newWorld(t, nil)
	c := w.login(Session{Subject: "ada"})
	token := w.session(c).CSRFToken
	for _, tt := range []struct {
		name, method string
		header       []string
		passes       bool
	}{
		{"read", "GET", nil, true},
		{"read from elsewhere", "GET", []string{"Origin", "https://evil.example"}, true},
		{"nothing", "POST", nil, false},
		{"token only", "POST", []string{CSRFHeader, token}, false},
		{"origin only", "POST", []string{"Origin", origin}, false},
		{"wrong token", "POST", []string{CSRFHeader, token + "x", "Origin", origin}, false},
		{"both", "POST", []string{CSRFHeader, token, "Origin", origin}, true},
		{"both, delete", "DELETE", []string{CSRFHeader, token, "Origin", strings.ToUpper(origin)}, true},
		{"nothing, delete", "DELETE", nil, false},
		{"unknown method", "BREW", []string{"Origin", origin}, false},
		{"other origin", "POST", []string{CSRFHeader, token, "Origin", "https://evil.example"}, false},
		{"origin with our name in it", "POST", []string{CSRFHeader, token, "Origin", origin + ".evil.example"}, false},
		{"other port", "POST", []string{CSRFHeader, token, "Origin", origin + ":444"}, false},
		{"origin null", "POST", []string{CSRFHeader, token, "Origin", "null"}, false},
		{"origin wins over referer", "POST", []string{CSRFHeader, token, "Origin", "null", "Referer", origin + "/x"}, false},
		{"referer", "POST", []string{CSRFHeader, token, "Referer", origin + "/a?b"}, true},
		{"other referer", "POST", []string{CSRFHeader, token, "Referer", "https://evil.example/" + origin}, false},
		{"websocket", "GET", []string{"Upgrade", "websocket", "Origin", origin}, true},
		{"websocket from elsewhere", "GET", []string{"Upgrade", "websocket", "Origin", "https://evil.example"}, false},
		{"websocket from nowhere", "GET", []string{"Upgrade", "websocket"}, false},
	} {
		rec, seen := w.send(tt.method, c, tt.header...)
		if (seen != nil) != tt.passes {
			t.Errorf("%s: passed: %v", tt.name, seen != nil)
		}
		if !tt.passes && (rec.Code != 403 || !strings.Contains(rec.Body.String(), `"error":"csrf"`)) {
			t.Errorf("%s: %d %s", tt.name, rec.Code, rec.Body)
		}
	}
}

func TestProtect_LeavesBearerTokensAlone(t *testing.T) {
	w := newWorld(t, nil)
	_, seen := w.send("POST", w.login(Session{Subject: "ada"}), "Authorization", "bearer x")
	if seen == nil {
		t.Fatal("refused")
	}
	if _, ok := auth.PrincipalFrom(seen.Context()); ok {
		t.Error("the session counts although there is a token")
	}
}

func TestPrincipal(t *testing.T) {
	var p *auth.Principal
	var err error
	w := newWorld(t, func(o *Options) {
		o.Principal = func(_ context.Context, s *Session) (*auth.Principal, error) { return p, err }
	})
	c := w.login(Session{Subject: "ada"})
	if w.session(c) != nil {
		t.Error("a session without a principal counts")
	}
	p = &auth.Principal{Subject: "user:1"}
	if w.session(c) == nil {
		t.Error("no session")
	}
	p, err = nil, errors.New("database is down")
	rec, seen := w.send("GET", c)
	if seen != nil || rec.Code != 503 || strings.Contains(rec.Body.String(), "database") || !slices.Contains(w.errs, err) {
		t.Errorf("%d %s, logged %v", rec.Code, rec.Body, w.errs)
	}
}

// brokenStore has lost its database.
type brokenStore struct{ Store }

func (brokenStore) Get(context.Context, []byte) (*Session, error) { return nil, errors.New("down") }

func TestProtect_StoreIsDown(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Store = brokenStore{NewMemoryStore()} })
	rec, seen := w.send("GET", w.login(Session{Subject: "ada"}))
	if seen != nil || rec.Code != 503 || rec.Header().Get("Retry-After") == "" || len(w.errs) != 1 {
		t.Errorf("%d, logged %v", rec.Code, w.errs)
	}
	if _, seen = w.send("GET", nil); seen == nil {
		t.Error("a request without a cookie was refused")
	}
}

func TestEnd(t *testing.T) {
	w := newWorld(t, nil)
	c, other := w.login(Session{Subject: "ada"}), w.login(Session{Subject: "ada"})
	r, rec := httptest.NewRequest("POST", "/", nil), httptest.NewRecorder()
	r.AddCookie(c)
	if err := w.End(rec, r); err != nil {
		t.Fatal(err)
	}
	if gone := rec.Result().Cookies()[0]; gone.Name != c.Name || gone.MaxAge != -1 || gone.Value != "" {
		t.Errorf("cookie: %+v", gone)
	}
	if w.session(c) != nil || w.session(other) == nil {
		t.Error("the session is still there, or the other one is not")
	}

	// The browser leaves the cookie out of a request from another site.
	rec = httptest.NewRecorder()
	if err := w.End(rec, httptest.NewRequest("POST", "/", nil)); err != nil || len(rec.Result().Cookies()) != 0 {
		t.Errorf("without a cookie: %v %v", err, rec.Result().Cookies())
	}
}

func TestEndSubject(t *testing.T) {
	w := newWorld(t, nil)
	a, b, other := w.login(Session{Subject: "ada"}), w.login(Session{Subject: "ada"}), w.login(Session{Subject: "bob"})
	if err := w.EndSubject(context.Background(), "ada"); err != nil {
		t.Fatal(err)
	}
	if w.session(a) != nil || w.session(b) != nil || w.session(other) == nil {
		t.Error("the wrong sessions ended")
	}
}

func TestSetData(t *testing.T) {
	w := newWorld(t, nil)
	c := w.login(Session{Subject: "ada"})
	_, seen := w.send("GET", c)
	if err := w.SetData(seen.Context(), "org", "o1"); err != nil {
		t.Fatal(err)
	}
	if got := w.session(c).Data["org"]; got != "o1" {
		t.Errorf("org = %q", got)
	}
	if err := w.SetData(context.Background(), "org", "o1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("without a session: %v", err)
	}
}

func TestRequireAndInfo(t *testing.T) {
	w := newWorld(t, nil)
	c := w.login(Session{Subject: "ada", Secret: []byte("hidden")})
	get := func(h http.Handler, c *http.Cookie) *httptest.ResponseRecorder {
		r, rec := httptest.NewRequest("GET", "/", nil), httptest.NewRecorder()
		if c != nil {
			r.AddCookie(c)
		}
		w.Protect(h).ServeHTTP(rec, r)
		return rec
	}
	for _, h := range []http.Handler{Require(http.HandlerFunc(Info)), http.HandlerFunc(Info)} {
		if rec := get(h, nil); rec.Code != 401 || !strings.Contains(rec.Body.String(), `"error":"no_session"`) {
			t.Errorf("without a session: %d %s", rec.Code, rec.Body)
		}
		rec := get(h, c)
		want := `{"subject":"ada","data":{},"csrf_token":"` + w.session(c).CSRFToken + `","expires_at":"2026-01-02T11:04:05Z"}`
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%d %s %v", rec.Code, rec.Body, rec.Header())
		}
	}
}

func TestCheck(t *testing.T) {
	var asked []string
	var answer error
	w := newWorld(t, func(o *Options) {
		o.Check = func(_ context.Context, s *Session) ([]byte, error) {
			asked = append(asked, string(s.Secret))
			return append(s.Secret, '+'), answer
		}
	})
	c, bare := w.login(Session{Subject: "ada", Secret: []byte("s")}), w.login(Session{Subject: "bob"})
	step := func(d time.Duration, works bool, want ...string) {
		t.Helper()
		w.now = w.now.Add(d)
		if got := w.session(c) != nil; got != works {
			t.Errorf("works: %v", got)
		}
		if !slices.Equal(asked, want) {
			t.Errorf("asked with %q, want %q", asked, want)
		}
		asked = nil
	}
	step(14*time.Minute, true)
	step(time.Minute, true, "s")
	step(0, true)
	step(15*time.Minute, true, "s+")

	// Without an answer the session goes on for an hour, and an answer starts it anew.
	answer = errors.New("unreachable")
	step(15*time.Minute, true, "s++")
	step(30*time.Second, true)
	step(30*time.Second, true, "s++")
	step(58*time.Minute, true, "s++")
	answer = nil
	step(time.Minute, true, "s++")
	answer = errors.New("unreachable")
	step(15*time.Minute, true, "s+++")
	step(59*time.Minute, true, "s+++")
	step(time.Minute, false, "s+++")
	step(0, false)

	// Two failures far apart are no long outage: nobody knows how it was in between.
	answer = nil
	c = w.login(Session{Subject: "ada", Secret: []byte("u")})
	answer = errors.New("unreachable")
	step(15*time.Minute, true, "u")
	step(2*time.Hour, true, "u")
	step(59*time.Minute, true, "u")
	step(time.Minute, false, "u")

	answer = nil
	c = w.login(Session{Subject: "ada", Secret: []byte("t")})
	answer = ErrEnded
	step(15*time.Minute, false, "t")
	step(0, false)
	if w.session(bare) == nil || asked != nil {
		t.Error("a session without a secret was checked")
	}
}

// crowdStore lets nobody read a session before ten requests want to.
type crowdStore struct {
	Store
	reads atomic.Int32
	all   chan struct{}
}

func (c *crowdStore) Get(ctx context.Context, key []byte) (*Session, error) {
	s, err := c.Store.Get(ctx, key)
	if c.reads.Add(1) == 10 {
		close(c.all)
	}
	<-c.all
	return s, err
}

func TestCheck_OnlyOneRequestAsks(t *testing.T) {
	stores(t, func(t *testing.T, store Store) {
		var asked atomic.Int32
		w := newWorld(t, func(o *Options) {
			o.Store = &crowdStore{Store: store, all: make(chan struct{})}
			o.Check = func(ctx context.Context, s *Session) ([]byte, error) {
				asked.Add(1)
				return []byte("new"), ctx.Err()
			}
		})
		c := w.login(Session{Subject: "ada", Secret: []byte("old")})
		w.now = w.now.Add(time.Hour)
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				if _, seen := w.send("GET", c); seen == nil {
					t.Error("refused")
				}
			})
		}
		wg.Wait()
		if n := asked.Load(); n != 1 {
			t.Errorf("asked %d times", n)
		}
		if s := w.session(c); string(s.Secret) != "new" {
			t.Errorf("secret = %q", s.Secret)
		}
	})
}

func TestCheck_KeepsTheSecretWhenTheBrowserLeaves(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	w := newWorld(t, func(o *Options) {
		o.Check = func(ctx context.Context, _ *Session) ([]byte, error) {
			leave()
			return []byte("new"), ctx.Err()
		}
	})
	c := w.login(Session{Subject: "ada", Secret: []byte("old")})
	w.now = w.now.Add(time.Hour)
	r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	r.AddCookie(c)
	w.Protect(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), r)
	if s := w.session(c); s == nil || string(s.Secret) != "new" {
		t.Errorf("session: %+v", s)
	}
}

// ctxStore refuses to work for a context that has ended, as a database does.
type ctxStore struct{ Store }

func (c ctxStore) Update(ctx context.Context, key []byte, change func(*Session) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.Store.Update(ctx, key, change)
}

func TestCheck_KeepsTheSecretOfASlowAnswer(t *testing.T) {
	w := newWorld(t, func(o *Options) {
		o.Store = ctxStore{NewMemoryStore()}
		o.Check = func(ctx context.Context, _ *Session) ([]byte, error) {
			<-ctx.Done() // the answer comes at the last moment
			return []byte("new"), nil
		}
	})
	w.checkTimeout = 10 * time.Millisecond
	c := w.login(Session{Subject: "ada", Secret: []byte("old")})
	w.now = w.now.Add(time.Hour)
	if s := w.session(c); s == nil || string(s.Secret) != "new" {
		t.Errorf("session: %+v", s)
	}
}

func TestProtect_ChecksLongRequests(t *testing.T) {
	var now atomic.Pointer[time.Time]
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now.Store(&start)
	var asked atomic.Int32
	w := newWorld(t, func(o *Options) {
		o.Now = func() time.Time { return *now.Load() }
		o.Check = func(context.Context, *Session) ([]byte, error) {
			asked.Add(1)
			return nil, ErrEnded
		}
	})
	w.watchEvery = 5 * time.Millisecond
	c := w.login(Session{Subject: "ada", Secret: []byte("s")})
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Origin", origin)
	w.Protect(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		later := start.Add(16 * time.Minute)
		now.Store(&later)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("the provider was not asked while the request was open")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
	if asked.Load() != 1 {
		t.Errorf("asked %d times", asked.Load())
	}
}

func TestProtect_EndsLongRequests(t *testing.T) {
	w := newWorld(t, nil)
	w.watchEvery = 5 * time.Millisecond
	c := w.login(Session{Subject: "ada"})
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	w.Protect(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			t.Error("cancelled while the session was good")
		case <-time.After(50 * time.Millisecond):
		}
		if err := w.EndSubject(context.Background(), "ada"); err != nil {
			t.Error(err)
		}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("the request outlived its session")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
}

func TestNewManager_RefusesBadOptions(t *testing.T) {
	store, good := NewMemoryStore(), []string{origin}
	for name, o := range map[string]Options{
		"no store":          {AllowedOrigins: good},
		"no origins":        {Store: store},
		"host only":         {Store: store, AllowedOrigins: []string{"app.example.com"}},
		"path":              {Store: store, AllowedOrigins: []string{origin + "/app"}},
		"wildcard":          {Store: store, AllowedOrigins: []string{"*"}},
		"negative duration": {Store: store, AllowedOrigins: good, Idle: -1},
	} {
		if _, err := NewManager(o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
