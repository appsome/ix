package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/auth/authtest"
)

func TestRequire(t *testing.T) {
	t.Parallel()
	user := func(perms ...string) *auth.Principal { return &auth.Principal{Subject: "user:1", Perms: perms} }
	service := &auth.Principal{Subject: "svc:console"}
	for name, tc := range map[string]struct {
		mw     func(http.Handler) http.Handler
		check  func(context.Context) error
		p      *auth.Principal
		status int
	}{
		"all, has all":          {RequirePerm("a", "b"), func(c context.Context) error { return CheckPerm(c, "a", "b") }, user("b", "a"), 200},
		"all, has the first":    {RequirePerm("a", "b"), func(c context.Context) error { return CheckPerm(c, "a", "b") }, user("a"), 403},
		"all, has the second":   {RequirePerm("a", "b"), func(c context.Context) error { return CheckPerm(c, "a", "b") }, user("b"), 403},
		"no wildcards":          {RequirePerm("a.b"), func(c context.Context) error { return CheckPerm(c, "a.b") }, user("a.*", "*", "a"), 403},
		"all, no principal":     {RequirePerm("a"), func(c context.Context) error { return CheckPerm(c, "a") }, nil, 401},
		"any, has the first":    {RequireAnyPerm("a", "b"), func(c context.Context) error { return CheckAnyPerm(c, "a", "b") }, user("a"), 200},
		"any, has the second":   {RequireAnyPerm("a", "b"), func(c context.Context) error { return CheckAnyPerm(c, "a", "b") }, user("b"), 200},
		"any, has none":         {RequireAnyPerm("a", "b"), func(c context.Context) error { return CheckAnyPerm(c, "a", "b") }, user("c"), 403},
		"service":               {RequireService(), func(c context.Context) error { return CheckService(c) }, service, 200},
		"service, by name":      {RequireService("x", "console"), func(c context.Context) error { return CheckService(c, "x", "console") }, service, 200},
		"service, another name": {RequireService("x"), func(c context.Context) error { return CheckService(c, "x") }, service, 403},
		"service, a user":       {RequireService(), func(c context.Context) error { return CheckService(c) }, user("a"), 403},
		"service, no principal": {RequireService(), func(c context.Context) error { return CheckService(c) }, nil, 401},
	} {
		ctx := context.Background()
		if tc.p != nil {
			ctx = auth.WithPrincipal(ctx, tc.p)
		}
		inject := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tc.mw(echo).ServeHTTP(w, r.WithContext(ctx))
		})
		w := serve(inject, "/")
		if w.Code != tc.status {
			t.Errorf("%s: %d", name, w.Code)
		}
		if tc.status == 403 && strings.TrimSpace(w.Body.String()) != `{"status":"Forbidden","error":"forbidden"}` {
			t.Errorf("%s: body %s", name, w.Body)
		}
		want := map[int]error{200: nil, 401: ErrUnauthenticated, 403: ErrForbidden}[tc.status]
		if err := tc.check(ctx); !errors.Is(err, want) {
			t.Errorf("%s: check = %v, want %v", name, err, want)
		}
	}
}

func TestRequirePermInRouters(t *testing.T) {
	t.Parallel()
	platform := authtest.NewPlatform(t, "platform")
	authn := Authenticate(platform.Verifier(t, "orders"))
	r := chi.NewRouter()
	r.With(authn, RequirePerm("order.read")).Get("/orders", echo)
	mux := http.NewServeMux()
	mux.Handle("GET /orders", authn(RequirePerm("order.read")(echo)))

	good := "Bearer " + platform.UserToken(t, "orders", "user:1", testOrg, "order.read")
	bad := "Bearer " + platform.UserToken(t, "orders", "user:1", testOrg, "order.write")
	for name, h := range map[string]http.Handler{"chi": r, "net/http": mux} {
		if a, b, c := serve(h, "/orders", good).Code, serve(h, "/orders", bad).Code, serve(h, "/orders").Code; a != 200 || b != 403 || c != 401 {
			t.Errorf("%s: %d, %d, %d", name, a, b, c)
		}
	}
}
