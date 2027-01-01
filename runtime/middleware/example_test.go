package middleware_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/middleware"
)

// The examples of this file are the Go of docs/migrating.md: a test of the
// repository checks that the guide has them as they are here.

// A route changes from Claims to a Principal, and the tokens stay the same.
func ExampleAuthenticate() {
	tokens := auth.NewTokenService("secret")

	// Before: middleware.AuthMiddleware(tokens), and middleware.GetClaims in the handler.
	// After: the same tokens through a Verifier, and a principal in the context.
	whoami := func(w http.ResponseWriter, r *http.Request) {
		p := auth.MustPrincipal(r.Context())
		fmt.Fprintln(w, p.Subject, p.Extra["role"])
	}
	handler := middleware.Authenticate(auth.LegacyVerifier(tokens))(http.HandlerFunc(whoami))

	token, _, _ := tokens.IssueAccessToken(auth.Claims{UserID: 42, Role: auth.RoleAdmin})
	req := httptest.NewRequest("GET", "/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	fmt.Print(rec.Body.String())
	// Output: user:42 ADMIN
}

// A permission of the token gates a route. The project's own tokens have none.
func ExampleRequirePerm() {
	gate := middleware.RequirePerm("invoice.read")
	handler := gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "the invoices") }))

	call := func(p *auth.Principal) int {
		req := httptest.NewRequest("GET", "/invoices", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req.WithContext(auth.WithPrincipal(req.Context(), p)))
		return rec.Code
	}
	fmt.Println(call(&auth.Principal{Subject: "user:1", Perms: []string{"invoice.read"}}))
	fmt.Println(call(&auth.Principal{Subject: "user:2"}))
	// Output:
	// 200
	// 403
}
