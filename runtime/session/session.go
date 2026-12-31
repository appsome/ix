// Package session keeps people signed in with a cookie that says nothing by itself.
//
// The cookie holds a random id. Who it belongs to is in a Store on the server, under
// the SHA-256 of the id, so neither the browser nor a copy of the database can be used
// to sign in. Package oidc starts sessions; any other login can too, with Start.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/appsome/ix/runtime/auth"
)

var (
	// ErrNotFound is what a Store returns for a session it does not have.
	ErrNotFound = errors.New("session: not found")
	// ErrEnded is what Options.Check returns for a session that must end.
	ErrEnded = errors.New("session: ended")
)

// CSRFHeader carries the token of the session on every request that can change
// something. The page gets it from Info.
const CSRFHeader = "X-CSRF-Token"

// Session is one browser of one person.
type Session struct {
	Subject   string            // who it is, as the login says it
	Data      map[string]string // what the application remembers; the browser can read it
	CSRFToken string
	AuthTime  time.Time // when the person last proved who they are; zero when the login does not say
	ExpiresAt time.Time // when it ends without another request
	EndsAt    time.Time // when it ends in any case

	// Secret is what Options.Check needs. It stays on the server.
	Secret       []byte
	CheckAt      time.Time // when the next check is due
	FailingSince time.Time // zero unless the last check gave no answer

	key []byte
}

// Options says how a Manager works. Store and AllowedOrigins are required.
type Options struct {
	Store Store
	// AllowedOrigins are the origins of the pages that may use a session to change
	// something, such as "https://app.example.com".
	AllowedOrigins []string
	// CookieName is "session" by default. Over HTTPS it gets the prefix "__Host-",
	// which stops other hosts of the domain from setting the cookie.
	CookieName string
	// Insecure lets the cookie travel over plain HTTP. For development only.
	Insecure bool
	Idle     time.Duration // 8 hours by default
	Absolute time.Duration // 30 days by default

	// Principal says who the caller is to the application. The default has only a
	// subject, "user:" and that of the session. Without a principal and without an
	// error the request goes on as if nobody had signed in.
	Principal func(context.Context, *Session) (*auth.Principal, error)

	// Check is asked every CheckEvery (15 minutes by default) whether a session with a
	// Secret is still good. It returns the secret to keep, or ErrEnded. After any other
	// error the session goes on, and ends when CheckGrace (1 hour) passes without an
	// answer. One request of one replica asks at a time.
	Check      func(context.Context, *Session) ([]byte, error)
	CheckEvery time.Duration
	CheckGrace time.Duration

	// OnError is told what went wrong on the server, for the log.
	OnError func(*http.Request, error)
	Now     func() time.Time // for tests
}

const (
	// retryCheck is the wait after a check that gave no answer. It is longer than
	// checkTimeout, so a slow check is not started twice.
	retryCheck = time.Minute
)

// Manager starts, finds and ends sessions.
type Manager struct {
	opts         Options
	origins      []string
	watchEvery   time.Duration
	checkTimeout time.Duration
}

// NewManager checks o and fills in the defaults.
func NewManager(o Options) (*Manager, error) {
	if o.Store == nil {
		return nil, errors.New("session: no store")
	}
	if len(o.AllowedOrigins) == 0 {
		return nil, errors.New("session: no allowed origins")
	}
	m := &Manager{watchEvery: time.Minute, checkTimeout: 20 * time.Second}
	for _, origin := range o.AllowedOrigins {
		u, err := url.Parse(strings.TrimSuffix(origin, "/"))
		if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.Scheme+"://"+u.Host != u.String() {
			return nil, fmt.Errorf("session: %q is not an origin like https://app.example.com", origin)
		}
		// A browser leaves the default port out of the Origin header.
		host := strings.TrimSuffix(u.Host, map[string]string{"https": ":443", "http": ":80"}[u.Scheme])
		m.origins = append(m.origins, strings.ToLower(u.Scheme+"://"+host))
	}
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{{&o.Idle, 8 * time.Hour}, {&o.Absolute, 30 * 24 * time.Hour}, {&o.CheckEvery, 15 * time.Minute}, {&o.CheckGrace, time.Hour}} {
		if *d.value < 0 {
			return nil, errors.New("session: a duration is negative")
		}
		if *d.value == 0 {
			*d.value = d.fallback
		}
	}
	if o.CookieName == "" {
		o.CookieName = "session"
	}
	if o.Principal == nil {
		o.Principal = func(_ context.Context, s *Session) (*auth.Principal, error) {
			return &auth.Principal{Subject: "user:" + s.Subject}, nil
		}
	}
	if o.OnError == nil {
		o.OnError = func(*http.Request, error) {}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	m.opts = o
	return m, nil
}

// Start signs in the person that s describes with a Subject, and if there are any with
// Data, AuthTime and Secret. It always makes a new session, and ends the one the request
// came with, so an id that somebody planted in the browser is worth nothing.
func (m *Manager) Start(w http.ResponseWriter, r *http.Request, s Session) error {
	if s.Subject == "" {
		return errors.New("session: no subject")
	}
	ctx, now := r.Context(), m.now()
	id := random()
	s.CSRFToken = random()
	s.EndsAt = now.Add(m.opts.Absolute)
	s.ExpiresAt = m.expiry(now, &s)
	s.CheckAt = now.Add(m.opts.CheckEvery)
	s.FailingSince = time.Time{}

	// A login is rare enough to sweep up after the others.
	if err := m.opts.Store.DeleteExpired(ctx, now); err != nil {
		m.opts.OnError(r, err)
	}
	if err := m.delete(r); err != nil {
		return err
	}
	if err := m.opts.Store.Create(ctx, hash(id), &s); err != nil {
		return err
	}
	m.SetCookie(w, "", id, m.opts.Absolute)
	return nil
}

// End signs out the browser that sent r.
func (m *Manager) End(w http.ResponseWriter, r *http.Request) error {
	// Another site can make the browser send a request, but without the cookie. Its
	// answer must not take the cookie away.
	if m.Cookie(r, "") == "" {
		return nil
	}
	if err := m.delete(r); err != nil {
		return err
	}
	m.SetCookie(w, "", "", 0)
	return nil
}

// EndSubject signs a person out in every browser.
func (m *Manager) EndSubject(ctx context.Context, subject string) error {
	return m.opts.Store.DeleteSubject(ctx, subject)
}

// SetData remembers a value in the session of ctx, such as the chosen org. From and
// the Principal of the options see it from the next request on.
func (m *Manager) SetData(ctx context.Context, name, value string) error {
	s, ok := From(ctx)
	if !ok {
		return ErrNotFound
	}
	return m.opts.Store.Update(ctx, s.key, func(s *Session) bool {
		if s.Data == nil {
			s.Data = map[string]string{}
		}
		s.Data[name] = value
		return true
	})
}

type contextKey struct{}

// From returns the session of a request behind Protect.
func From(ctx context.Context) (*Session, bool) {
	s, ok := ctx.Value(contextKey{}).(*Session)
	return s, ok
}

// Protect puts the session of a request in its context, and the principal it stands
// for (auth.PrincipalFrom). A request without a session passes without either: use
// Require where that is not enough.
//
// The browser sends the cookie on its own, also when another site makes it. So a
// request with a session is refused with 403 unless it only reads (GET, HEAD, OPTIONS),
// or comes from an allowed origin with the token of the session in CSRFHeader. A
// WebSocket cannot send the header; there the origin decides.
//
// A request with a bearer token is not about the cookie: Protect ignores the session,
// and middleware.OptionalAuthenticate after it can check the token.
//
// The context of a request that takes longer, such as a WebSocket, is cancelled within
// a minute after the session has ended. A WebSocket does not count as use: a page
// opens it again by itself, also when nobody is there.
func (m *Manager) Protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := m.find(r)
		if err == nil && s != nil {
			if !m.mayUse(r, s) {
				writeError(w, http.StatusForbidden, "csrf")
				return
			}
			s, err = m.renew(r, s)
		}
		var p *auth.Principal
		if err == nil && s != nil {
			p, err = m.opts.Principal(r.Context(), s)
		}
		if err != nil {
			if r.Context().Err() == nil {
				m.opts.OnError(r, err)
			}
			w.Header().Set("Retry-After", "5")
			writeError(w, http.StatusServiceUnavailable, "sessions unavailable")
			return
		}
		if p == nil {
			next.ServeHTTP(w, r)
			return
		}

		ctx, cancel := context.WithCancel(context.WithValue(auth.WithPrincipal(r.Context(), p), contextKey{}, s))
		defer cancel()
		defer time.AfterFunc(m.watchEvery, func() { m.watch(ctx, cancel, r, s.key) }).Stop()
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Require answers 401 unless the request has a principal, from Protect or from a
// bearer token.
func Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.PrincipalFrom(r.Context()); !ok {
			writeError(w, http.StatusUnauthorized, "no_session")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Info tells the page behind Protect who is signed in, and the token for CSRFHeader:
//
//	{"subject":"…","data":{…},"csrf_token":"…","expires_at":"…"}
//
// It answers 401 when nobody is.
func Info(w http.ResponseWriter, r *http.Request) {
	s, ok := From(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no_session")
		return
	}
	data := s.Data
	if data == nil {
		data = map[string]string{}
	}
	writeJSON(w, http.StatusOK, struct {
		Subject   string            `json:"subject"`
		Data      map[string]string `json:"data"`
		CSRFToken string            `json:"csrf_token"`
		ExpiresAt time.Time         `json:"expires_at"`
	}{s.Subject, data, s.CSRFToken, s.ExpiresAt})
}

// find returns the session of the cookie, or nil.
func (m *Manager) find(r *http.Request) (*Session, error) {
	if hasBearer(r) {
		return nil, nil
	}
	id := m.Cookie(r, "")
	if id == "" {
		return nil, nil
	}
	key := hash(id)
	s, err := m.opts.Store.Get(r.Context(), key)
	if errors.Is(err, ErrNotFound) || err == nil && !m.now().Before(s.ExpiresAt) {
		// The cookie stays: this may be an old tab, and the answer would take away the
		// cookie of a login that has just happened in another one.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.key = key
	return s, nil
}

func hasBearer(r *http.Request) bool {
	return slices.ContainsFunc(r.Header.Values("Authorization"), func(v string) bool {
		scheme, _, _ := strings.Cut(v, " ")
		return strings.EqualFold(scheme, "Bearer")
	})
}

func (m *Manager) mayUse(r *http.Request, s *Session) bool {
	upgrade := r.Header.Get("Upgrade") != ""
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if !upgrade {
			return true
		}
	default:
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(CSRFHeader)), []byte(s.CSRFToken)) != 1 {
			return false
		}
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		u, err := url.Parse(r.Header.Get("Referer"))
		if err != nil {
			return false
		}
		origin = u.Scheme + "://" + u.Host
	}
	return slices.Contains(m.origins, strings.ToLower(origin))
}

// renew moves the expiry of a session that is in use, and asks Options.Check when it
// is time. It returns nil when the session has ended.
func (m *Manager) renew(r *http.Request, s *Session) (*Session, error) {
	if m.due(s) {
		ended, err := m.check(r, s)
		if ended || err != nil {
			return nil, err
		}
	}
	if r.Header.Get("Upgrade") != "" {
		return s, nil
	}
	// Once a minute is enough, and saves a write per request.
	step, until := min(time.Minute, m.opts.Idle/10), m.expiry(m.now(), s)
	if until.Sub(s.ExpiresAt) < step {
		return s, nil
	}
	err := m.opts.Store.Update(r.Context(), s.key, func(stored *Session) bool {
		if until.Sub(stored.ExpiresAt) < step {
			return false // another request was first
		}
		stored.ExpiresAt = until
		return true
	})
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.ExpiresAt = until
	return s, nil
}

func (m *Manager) due(s *Session) bool {
	return m.opts.Check != nil && s.Secret != nil && !m.now().Before(s.CheckAt)
}

func (m *Manager) check(r *http.Request, s *Session) (ended bool, err error) {
	// The request may be gone before the answer is here. A new secret would be lost with
	// it, and the old one may be worth nothing any more.
	ctx := context.WithoutCancel(r.Context())

	// Whoever moves CheckAt is the one that asks. The others go on.
	mine := false
	err = m.opts.Store.Update(ctx, s.key, func(stored *Session) bool {
		if mine = stored.CheckAt.Equal(s.CheckAt); mine {
			stored.CheckAt = m.now().Add(retryCheck)
		}
		return mine
	})
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil || !mine {
		return false, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout)
	secret, err := m.opts.Check(checkCtx, s)
	cancel()
	if errors.Is(err, ErrEnded) {
		return true, m.opts.Store.Delete(ctx, s.key)
	}
	now, failingSince := m.now(), s.FailingSince
	if err != nil {
		m.opts.OnError(r, err)
		// Failures are one outage when they are less than CheckGrace apart. Nobody knows
		// how the provider was in a longer time without requests. After a failure,
		// CheckAt is the last try and retryCheck.
		if failingSince.IsZero() || now.Sub(s.CheckAt.Add(-retryCheck)) >= m.opts.CheckGrace {
			failingSince = now
		} else if now.Sub(failingSince) >= m.opts.CheckGrace {
			return true, m.opts.Store.Delete(ctx, s.key)
		}
	}
	updateErr := m.opts.Store.Update(ctx, s.key, func(stored *Session) bool {
		if err == nil {
			stored.Secret, stored.CheckAt, stored.FailingSince = secret, now.Add(m.opts.CheckEvery), time.Time{}
			return true
		}
		changed := !stored.FailingSince.Equal(failingSince)
		stored.FailingSince = failingSince
		return changed
	})
	if errors.Is(updateErr, ErrNotFound) {
		return true, nil
	}
	if err == nil {
		s.Secret = secret
	}
	return false, updateErr
}

// watch cancels a request when its session has ended, and asks Options.Check when it is
// time, as a new request would.
func (m *Manager) watch(ctx context.Context, cancel context.CancelFunc, r *http.Request, key []byte) {
	tick := time.NewTicker(m.watchEvery)
	defer tick.Stop()
	for {
		s, err := m.opts.Store.Get(ctx, key)
		if err == nil && m.due(s) {
			s.key = key
			var ended bool
			if ended, err = m.check(r, s); ended {
				cancel()
				return
			}
		}
		if errors.Is(err, ErrNotFound) || err == nil && !m.now().Before(s.ExpiresAt) {
			cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Manager) delete(r *http.Request) error {
	id := m.Cookie(r, "")
	if id == "" {
		return nil
	}
	return m.opts.Store.Delete(r.Context(), hash(id))
}

func (m *Manager) expiry(now time.Time, s *Session) time.Time {
	if until := now.Add(m.opts.Idle); until.Before(s.EndsAt) {
		return until
	}
	return s.EndsAt
}

// SetCookie sets a cookie beside that of the session, which only this server reads, for
// a login that is on its way. An age of 0 removes it.
func (m *Manager) SetCookie(w http.ResponseWriter, name, value string, age time.Duration) {
	c := &http.Cookie{
		Name:     m.CookieName(name),
		Value:    value,
		Path:     "/",
		MaxAge:   int(age / time.Second),
		HttpOnly: true,
		Secure:   !m.opts.Insecure,
		SameSite: http.SameSiteLaxMode,
	}
	if age == 0 {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

// Cookie returns the value of a cookie from SetCookie, or "".
func (m *Manager) Cookie(r *http.Request, name string) string {
	c, err := r.Cookie(m.CookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}

// CookieName is the name of a cookie of SetCookie, as the browser sends it.
func (m *Manager) CookieName(name string) string {
	full := m.opts.CookieName
	if name != "" {
		full += "-" + name
	}
	if !m.opts.Insecure {
		full = "__Host-" + full
	}
	return full
}

// now has the precision of PostgreSQL, so a time read back equals the one written.
func (m *Manager) now() time.Time { return m.opts.Now().UTC().Truncate(time.Microsecond) }

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

func hash(id string) []byte {
	sum := sha256.Sum256([]byte(id))
	return sum[:]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers in the shape of package middleware.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}{http.StatusText(status), message})
}
