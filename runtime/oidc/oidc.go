// Package oidc signs people in at an OpenID Connect provider and gives the browser a
// session of package session. The tokens of the provider stay on the server.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/appsome/ix/runtime/session"
)

// callbackPath is where the provider sends the browser back to.
const callbackPath = "/auth/callback"

// Config says how to reach the provider and what to do after a login. ConfigFromEnv
// reads most of it from the environment.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string // empty for a public client
	// RedirectURL is the callback as the browser sees it, such as
	// "https://app.example.com/auth/callback". The provider has to know it.
	RedirectURL string
	Scopes      []string // openid, profile, email and offline_access by default

	// Keys encrypt what the browser and the store keep for this package, 32 bytes each.
	// The first one encrypts, all of them decrypt.
	Keys [][]byte

	// LoginPage gets the browser when a login fails, with ?error=state (it took too
	// long, or another one was started), provider or denied. "/login" by default.
	LoginPage          string
	PostLoginRedirect  string // "/" by default
	PostLogoutRedirect string // "/" by default; the provider has to know it too

	// OnLogin decides whether an identity may sign in, and returns the data of its
	// session, which the browser can read. An error refuses the login. By default
	// everybody the provider knows may sign in.
	OnLogin func(context.Context, Identity) (map[string]string, error)
	// OnLogout runs after a person has signed out.
	OnLogout func(context.Context, *session.Session)

	// Sessions needs a Store. New sets Check, and takes AllowedOrigins from RedirectURL
	// when there are none.
	Sessions session.Options
}

// Identity is a person as the provider describes them.
type Identity struct {
	Subject       string // the only field that never changes and is always there
	Email         string
	EmailVerified bool
	Name          string
	Locale        string
	AuthTime      time.Time      // zero when the provider does not say
	Claims        map[string]any // of the ID token and the user info
}

// Handler serves
//
//	GET  /auth/login       starts a login; ?return_to=/path says where to go afterwards
//	GET  /auth/callback    ends it
//	GET  /auth/session     session.Info
//	POST /auth/logout      ends the session
//	POST /auth/logout-all  ends all sessions of the person
//
// /auth/login also hands login_hint, and prompt with the value create, login or
// select_account, to the provider. The two logouts need session.CSRFHeader, and answer
// {"redirect":"…"}: the address the page has to open to sign out of the provider too.
type Handler struct {
	// Sessions protects the rest of the application.
	Sessions *session.Manager

	cfg      Config
	mux      *http.ServeMux
	keys     sealer
	client   *http.Client
	provider atomic.Pointer[provider]
}

// provider is what discovery says. It is read at the first use, so the application
// starts while the provider is down.
type provider struct {
	*gooidc.Provider
	oauth      *oauth2.Config // it remembers how the provider wants the secret; do not copy
	Revocation string         `json:"revocation_endpoint"`
	EndSession string         `json:"end_session_endpoint"`
}

// New checks c and returns the handler.
func New(c Config) (*Handler, error) {
	if c.ClientID == "" {
		return nil, errors.New("oidc: no client id")
	}
	scheme := "https"
	if c.Sessions.Insecure {
		scheme = "http"
	}
	redirect, err := url.Parse(c.RedirectURL)
	if err != nil || redirect.Scheme != scheme || redirect.Host == "" || !strings.HasSuffix(redirect.Path, callbackPath) {
		return nil, fmt.Errorf("oidc: the redirect URL %q has to look like %s://app.example.com%s", c.RedirectURL, scheme, callbackPath)
	}
	issuer, err := url.Parse(c.Issuer)
	if err != nil || issuer.Host == "" || issuer.Scheme != "https" && !c.Sessions.Insecure {
		return nil, fmt.Errorf("oidc: the issuer %q is not an https URL", c.Issuer)
	}
	keys, err := newSealer(c.Keys)
	if err != nil {
		return nil, err
	}
	if len(c.Scopes) == 0 {
		c.Scopes = []string{gooidc.ScopeOpenID, "profile", "email", gooidc.ScopeOfflineAccess}
	}
	if !slices.Contains(c.Scopes, gooidc.ScopeOpenID) {
		return nil, errors.New("oidc: the scopes have no openid")
	}
	for value, fallback := range map[*string]string{&c.LoginPage: "/login", &c.PostLoginRedirect: "/", &c.PostLogoutRedirect: "/"} {
		if *value == "" {
			*value = fallback
		}
		if _, err := url.Parse(*value); err != nil {
			return nil, fmt.Errorf("oidc: %w", err)
		}
	}
	if c.OnLogin == nil {
		c.OnLogin = func(context.Context, Identity) (map[string]string, error) { return nil, nil }
	}
	if c.Sessions.OnError == nil {
		c.Sessions.OnError = func(*http.Request, error) {}
	}
	if c.Sessions.Now == nil {
		c.Sessions.Now = time.Now
	}
	if len(c.Sessions.AllowedOrigins) == 0 {
		c.Sessions.AllowedOrigins = []string{redirect.Scheme + "://" + redirect.Host}
	}

	h := &Handler{keys: keys, client: &http.Client{Timeout: 10 * time.Second}, mux: http.NewServeMux()}
	c.Sessions.Check = h.check
	h.cfg = c
	if h.Sessions, err = session.NewManager(c.Sessions); err != nil {
		return nil, err
	}
	h.mux.HandleFunc("GET /auth/login", h.login)
	h.mux.HandleFunc("GET "+callbackPath, h.callback)
	h.mux.Handle("GET /auth/session", h.Sessions.Protect(http.HandlerFunc(session.Info)))
	h.mux.Handle("POST /auth/logout", h.Sessions.Protect(http.HandlerFunc(h.logout)))
	h.mux.Handle("POST /auth/logout-all", h.Sessions.Protect(session.Require(http.HandlerFunc(h.logoutAll))))
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func (h *Handler) discover(ctx context.Context) (*provider, error) {
	if p := h.provider.Load(); p != nil {
		return p, nil
	}
	found, err := gooidc.NewProvider(ctx, h.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	p := &provider{Provider: found, oauth: &oauth2.Config{
		ClientID: h.cfg.ClientID, ClientSecret: h.cfg.ClientSecret, Endpoint: found.Endpoint(),
		RedirectURL: h.cfg.RedirectURL, Scopes: h.cfg.Scopes,
	}}
	if h.cfg.ClientSecret == "" {
		p.oauth.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	if err := found.Claims(p); err != nil {
		return nil, err
	}
	h.provider.Store(p)
	return p, nil
}

// flow is a login that is on its way. The browser keeps it, encrypted.
type flow struct {
	State, Nonce, Verifier, ReturnTo string
	Until                            time.Time
}

const (
	flowCookie = "login"
	flowAge    = 10 * time.Minute
)

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	p, err := h.discover(gooidc.ClientContext(r.Context(), h.client))
	if err != nil {
		h.fail(w, r, "provider", err)
		return
	}
	query := r.URL.Query()
	f := flow{
		State: rand.Text(), Nonce: rand.Text(), Verifier: oauth2.GenerateVerifier(),
		ReturnTo: localPath(query.Get("return_to")), Until: h.cfg.Sessions.Now().Add(flowAge),
	}
	plain, err := json.Marshal(f)
	if err != nil {
		h.fail(w, r, "provider", err)
		return
	}
	options := []oauth2.AuthCodeOption{gooidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)}
	if prompt := query.Get("prompt"); slices.Contains([]string{"create", "login", "select_account"}, prompt) {
		options = append(options, oauth2.SetAuthURLParam("prompt", prompt))
	}
	if hint := query.Get("login_hint"); hint != "" {
		options = append(options, oauth2.SetAuthURLParam("login_hint", hint))
	}
	h.Sessions.SetCookie(w, flowCookie, base64.RawURLEncoding.EncodeToString(h.keys.seal(plain, flowCookie)), flowAge)
	h.redirect(w, r, p.oauth.AuthCodeURL(f.State, options...))
}

func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	f, err := h.flow(r)
	if err == nil && subtle.ConstantTimeCompare([]byte(f.State), []byte(query.Get("state"))) != 1 {
		err = errors.New("oidc: the state is that of another login")
	}
	if err != nil {
		// The cookie stays, it can belong to a login in another tab.
		h.fail(w, r, "state", err)
		return
	}
	h.Sessions.SetCookie(w, flowCookie, "", 0)
	if code := query.Get("error"); code != "" {
		h.fail(w, r, "provider", fmt.Errorf("oidc: the provider answered %q: %q", code, query.Get("error_description")))
		return
	}

	id, refresh, err := h.exchange(gooidc.ClientContext(r.Context(), h.client), f, query.Get("code"))
	if err != nil {
		h.fail(w, r, "provider", err)
		return
	}
	data, err := h.cfg.OnLogin(r.Context(), id)
	if err != nil {
		h.fail(w, r, "denied", fmt.Errorf("oidc: login of %q refused: %w", id.Subject, err))
		return
	}
	s := session.Session{Subject: id.Subject, Data: data, AuthTime: id.AuthTime}
	if refresh != "" {
		s.Secret = h.keys.seal([]byte(refresh), refreshUse+id.Subject)
	}
	if err := h.Sessions.Start(w, r, s); err != nil {
		h.fail(w, r, "provider", err)
		return
	}
	if f.ReturnTo == "" {
		f.ReturnTo = h.cfg.PostLoginRedirect
	}
	h.redirect(w, r, f.ReturnTo)
}

func (h *Handler) flow(r *http.Request) (f flow, err error) {
	sealed, err := base64.RawURLEncoding.DecodeString(h.Sessions.Cookie(r, flowCookie))
	if err != nil {
		return f, fmt.Errorf("oidc: login cookie: %w", err)
	}
	plain, err := h.keys.open(sealed, flowCookie)
	if err != nil {
		return f, fmt.Errorf("oidc: login cookie: %w", err)
	}
	if err := json.Unmarshal(plain, &f); err != nil {
		return f, fmt.Errorf("oidc: login cookie: %w", err)
	}
	if !h.cfg.Sessions.Now().Before(f.Until) {
		return f, errors.New("oidc: the login took too long")
	}
	return f, nil
}

// exchange trades the code for the identity and the refresh token.
func (h *Handler) exchange(ctx context.Context, f flow, code string) (id Identity, refresh string, err error) {
	p, err := h.discover(ctx)
	if err != nil {
		return id, "", err
	}
	token, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return id, "", err
	}
	raw, _ := token.Extra("id_token").(string)
	verified, err := p.Verifier(&gooidc.Config{ClientID: h.cfg.ClientID, Now: h.cfg.Sessions.Now}).Verify(ctx, raw)
	if err != nil {
		return id, "", err
	}
	if subtle.ConstantTimeCompare([]byte(verified.Nonce), []byte(f.Nonce)) != 1 {
		return id, "", errors.New("oidc: the ID token has the nonce of another login")
	}

	// Many providers leave the name and the email out of the ID token.
	claims := map[string]any{}
	if p.UserInfoEndpoint() != "" {
		info, err := p.UserInfo(ctx, oauth2.StaticTokenSource(token))
		if err != nil {
			return id, "", err
		}
		if info.Subject != verified.Subject {
			return id, "", errors.New("oidc: the user info is about somebody else")
		}
		if err := info.Claims(&claims); err != nil {
			return id, "", err
		}
	}
	signed := map[string]any{}
	if err := verified.Claims(&signed); err != nil {
		return id, "", err
	}
	maps.Copy(claims, signed)

	id = Identity{Subject: verified.Subject, Claims: claims}
	id.Email, _ = claims["email"].(string)
	id.EmailVerified = claims["email_verified"] == true || claims["email_verified"] == "true"
	id.Name, _ = claims["name"].(string)
	id.Locale, _ = claims["locale"].(string)
	if at, ok := claims["auth_time"].(float64); ok {
		id.AuthTime = time.Unix(int64(at), 0)
	}
	return id, token.RefreshToken, nil
}

// refreshUse is followed by the subject, so a stored token is worth nothing in the
// session of somebody else.
const refreshUse = "refresh:"

// check asks the provider whether the session is still good.
func (h *Handler) check(ctx context.Context, s *session.Session) ([]byte, error) {
	ctx = gooidc.ClientContext(ctx, h.client)
	refresh, err := h.keys.open(s.Secret, refreshUse+s.Subject)
	if err != nil {
		return nil, fmt.Errorf("oidc: refresh token: %w", err)
	}
	p, err := h.discover(ctx)
	if err != nil {
		return nil, err
	}
	token, err := p.oauth.TokenSource(ctx, &oauth2.Token{RefreshToken: string(refresh)}).Token()
	if refused := (*oauth2.RetrieveError)(nil); errors.As(err, &refused) && refused.ErrorCode == "invalid_grant" {
		return nil, session.ErrEnded
	}
	if err != nil {
		return nil, err
	}
	return h.keys.seal([]byte(token.RefreshToken), refreshUse+s.Subject), nil
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	h.signOut(w, r, h.Sessions.End(w, r))
}

func (h *Handler) logoutAll(w http.ResponseWriter, r *http.Request) {
	s, _ := session.From(r.Context())
	h.signOut(w, r, errors.Join(h.Sessions.EndSubject(r.Context(), s.Subject), h.Sessions.End(w, r)))
}

// signOut does the rest of a logout after the session has ended here, or not with err.
func (h *Handler) signOut(w http.ResponseWriter, r *http.Request, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		h.cfg.Sessions.OnError(r, err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"Service Unavailable","error":"sessions unavailable"}`)
		return
	}
	s, ok := session.From(r.Context())
	if ok && h.cfg.OnLogout != nil {
		h.cfg.OnLogout(r.Context(), s)
	}

	ctx, cancel := context.WithTimeout(gooidc.ClientContext(r.Context(), h.client), 5*time.Second)
	defer cancel()
	redirect := h.cfg.PostLogoutRedirect
	p, err := h.discover(ctx)
	if err == nil && ok && s.Secret != nil && p.Revocation != "" {
		err = h.revoke(ctx, p, s)
	}
	if err != nil {
		h.cfg.Sessions.OnError(r, err) // here the person is signed out all the same
	}
	if p != nil && p.EndSession != "" {
		if end, err := url.Parse(p.EndSession); err == nil {
			back, _ := url.Parse(h.cfg.RedirectURL)
			back, _ = back.Parse(redirect)
			query := end.Query()
			query.Set("client_id", h.cfg.ClientID)
			query.Set("post_logout_redirect_uri", back.String())
			end.RawQuery = query.Encode()
			redirect = end.String()
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"redirect": redirect})
}

// revoke tells the provider to forget the refresh token (RFC 7009).
func (h *Handler) revoke(ctx context.Context, p *provider, s *session.Session) error {
	refresh, err := h.keys.open(s.Secret, refreshUse+s.Subject)
	if err != nil {
		return fmt.Errorf("oidc: refresh token: %w", err)
	}
	// Like the token endpoint, some providers want the secret in the header and some
	// in the body.
	for _, inBody := range []bool{false, true} {
		form := url.Values{"token": {string(refresh)}, "token_type_hint": {"refresh_token"}, "client_id": {h.cfg.ClientID}}
		if inBody {
			form.Set("client_secret", h.cfg.ClientSecret)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Revocation, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if h.cfg.ClientSecret != "" && !inBody {
			req.SetBasicAuth(url.QueryEscape(h.cfg.ClientID), url.QueryEscape(h.cfg.ClientSecret))
		}
		res, err := h.client.Do(req)
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return nil
		}
		if h.cfg.ClientSecret == "" || inBody {
			return fmt.Errorf("oidc: the provider answered %s when it had to revoke a token", res.Status)
		}
	}
	return nil
}

// fail sends the browser to the login page. The reason goes to the log only.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, code string, err error) {
	h.cfg.Sessions.OnError(r, err)
	page, _ := url.Parse(h.cfg.LoginPage) // New has parsed it
	query := page.Query()
	query.Set("error", code)
	page.RawQuery = query.Encode()
	h.redirect(w, r, page.String())
}

func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// localPath returns path when it stays on this site, and "" otherwise.
func localPath(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || len(path) > 1500 ||
		strings.ContainsFunc(path, func(r rune) bool { return r == '\\' || r < ' ' || r == 0x7f }) {
		return ""
	}
	return path
}
