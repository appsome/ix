package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/auth/authtest"
)

const testOrg = "6f1c2d3e-4a5b-4c6d-8e7f-0123456789ab"

type stubVerifier struct {
	p   *auth.Principal
	err error
}

func (s stubVerifier) Verify(context.Context, string) (*auth.Principal, error) { return s.p, s.err }

// echo answers with the subject of the principal.
var echo = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if p, ok := auth.PrincipalFrom(r.Context()); ok {
		_, _ = w.Write([]byte(p.Subject))
		return
	}
	_, _ = w.Write([]byte("anonymous"))
})

func serve(h http.Handler, url string, authorization ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, url, nil)
	for _, a := range authorization {
		r.Header.Add("Authorization", a)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAuthenticate(t *testing.T) {
	t.Parallel()
	const (
		missing     = `{"status":"Unauthorized","error":"missing bearer token"}`
		invalid     = `{"status":"Unauthorized","error":"invalid token"}`
		unavailable = `{"status":"Service Unavailable","error":"auth keys unavailable"}`
	)
	platform := authtest.NewPlatform(t, "platform")
	v := platform.Verifier(t, "orders")
	token := platform.UserToken(t, "orders", "user:1", testOrg)

	for name, tc := range map[string]struct {
		v       auth.Verifier
		url     string
		headers []string
		status  int
		body    string
		wwwAuth string
	}{
		"valid":            {v, "/", []string{"Bearer " + token}, 200, "user:1", ""},
		"lower case":       {v, "/", []string{"bearer " + token}, 200, "user:1", ""},
		"no header":        {v, "/", nil, 401, missing, "Bearer"},
		"token in the URL": {v, "/?token=" + token, nil, 401, missing, "Bearer"},
		"basic":            {v, "/", []string{"Basic eDp5"}, 401, missing, "Bearer"},
		"empty bearer":     {v, "/", []string{"Bearer "}, 401, missing, "Bearer"},
		"two headers":      {v, "/", []string{"Bearer " + token, "Bearer " + token}, 401, missing, "Bearer"},
		"wrong token":      {v, "/", []string{"Bearer x.y.z"}, 401, invalid, `Bearer error="invalid_token"`},
		"nil principal":    {stubVerifier{}, "/", []string{"Bearer x"}, 401, invalid, `Bearer error="invalid_token"`},
		"unknown error":    {stubVerifier{err: errors.New("secret detail")}, "/", []string{"Bearer x"}, 401, invalid, `Bearer error="invalid_token"`},
		"no keys":          {stubVerifier{err: auth.ErrKeysUnavailable}, "/", []string{"Bearer x"}, 503, unavailable, ""},
	} {
		var refused error
		h := Authenticate(tc.v, AuthOptions{OnRefuse: func(_ *http.Request, err error) { refused = err }})(echo)
		w := serve(h, tc.url, tc.headers...)
		if w.Code != tc.status || strings.TrimSpace(w.Body.String()) != tc.body || w.Header().Get("WWW-Authenticate") != tc.wwwAuth {
			t.Errorf("%s: %d %s %q", name, w.Code, w.Body, w.Header().Get("WWW-Authenticate"))
		}
		if (refused != nil) != (tc.status != 200) {
			t.Errorf("%s: OnRefuse got %v", name, refused)
		}
		if (w.Header().Get("Retry-After") != "") != (tc.status == 503) {
			t.Errorf("%s: Retry-After = %q", name, w.Header().Get("Retry-After"))
		}
	}
}

func TestOptionalAuthenticate(t *testing.T) {
	t.Parallel()
	ok := stubVerifier{p: &auth.Principal{Subject: "user:1"}}
	bad := stubVerifier{err: auth.ErrInvalidToken}
	if w := serve(OptionalAuthenticate(bad)(echo), "/"); w.Code != 200 || w.Body.String() != "anonymous" {
		t.Errorf("no header: %d %s", w.Code, w.Body)
	}
	if w := serve(OptionalAuthenticate(ok)(echo), "/", "Bearer x"); w.Body.String() != "user:1" {
		t.Errorf("good token: %d %s", w.Code, w.Body)
	}
	if w := serve(OptionalAuthenticate(bad)(echo), "/", "Bearer x"); w.Code != 401 {
		t.Errorf("bad token: %d", w.Code)
	}
}

func TestAuthenticateLegacyToken(t *testing.T) {
	t.Parallel()
	ts := auth.NewTokenService("secret")
	token, _, err := ts.IssueAccessToken(auth.Claims{UserID: 42})
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(Authenticate(auth.LegacyVerifier(ts))(echo), "/", "Bearer "+token); w.Body.String() != "user:42" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestAuthenticateNeedsVerifier(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	Authenticate(nil)
}
