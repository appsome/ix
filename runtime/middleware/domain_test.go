package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
)

func tenantRequest(tenant string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if tenant != "" {
		r.Header.Set(authz.TenantHeader, tenant)
	}
	return r
}

func answer(ok bool, err error) ScopeChecker {
	return func(context.Context, string, string) (bool, error) { return ok, err }
}

func TestResolveDomainHeaderIsForAdmins(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		claims *auth.Claims
		want   string
	}{
		"admin":                 {&auth.Claims{Role: auth.RoleAdmin, PartyID: "ACME"}, "B"},
		"viewer":                {&auth.Claims{Role: auth.RoleViewer, PartyID: "ACME"}, "ACME"},
		"viewer without a home": {&auth.Claims{Role: auth.RoleViewer}, ""},
		"no claims":             {nil, ""},
	} {
		if got := ResolveDomain(tenantRequest("B"), tc.claims); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestResolvePrincipalDomain(t *testing.T) {
	t.Parallel()
	self := &auth.Principal{Subject: "user:1", OrgID: "A", OrgScope: auth.OrgScopeSelf}
	subtree := &auth.Principal{Subject: "user:1", OrgID: "A", OrgScope: auth.OrgScopeSubtree}
	broken := errors.New("no database")
	for name, tc := range map[string]struct {
		p       *auth.Principal
		header  string
		inScope ScopeChecker
		want    string
		err     error
	}{
		"no principal":          {nil, "B", answer(true, nil), "", nil},
		"no org":                {&auth.Principal{Subject: "svc:x", OrgScope: auth.OrgScopeSubtree}, "B", answer(true, nil), "", nil},
		"no header":             {self, "", nil, "A", nil},
		"own org":               {self, " A ", nil, "A", nil},
		"scope self":            {self, "B", answer(true, nil), "", ErrOutOfScope},
		"no scope":              {&auth.Principal{Subject: "user:1", OrgID: "A"}, "B", answer(true, nil), "", ErrOutOfScope},
		"subtree, no checker":   {subtree, "B", nil, "", ErrOutOfScope},
		"subtree, below":        {subtree, "B", answer(true, nil), "B", nil},
		"subtree, not below":    {subtree, "B", answer(false, nil), "", ErrOutOfScope},
		"subtree, check failed": {subtree, "B", answer(false, broken), "", broken},
		"wildcard":              {subtree, "*", answer(true, nil), "", ErrOutOfScope},
		"space":                 {subtree, "B C", answer(true, nil), "", ErrOutOfScope},
		"slash":                 {subtree, "B/C", answer(true, nil), "", ErrOutOfScope},
		"64 characters":         {subtree, strings.Repeat("b", 64), answer(true, nil), strings.Repeat("b", 64), nil},
		"65 characters":         {subtree, strings.Repeat("b", 65), answer(true, nil), "", ErrOutOfScope},
	} {
		got, err := ResolvePrincipalDomain(tenantRequest(tc.header), tc.p, tc.inScope)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v; want %q, %v", name, got, err, tc.want, tc.err)
		}
	}
}

func TestRequireAuthzPrincipal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc, err := authz.NewInMemoryServiceForTesting()
	if err != nil {
		t.Fatal(err)
	}
	// user:1 may read in A and in B, user:2 nowhere.
	if _, err := svc.AddPolicy(ctx, authz.PolicyRow{Subject: "reader", Domain: "*", Resource: "/x", Action: "GET"}); err != nil {
		t.Fatal(err)
	}
	for _, org := range []authz.Domain{"A", "B"} {
		if _, err := svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:1", Role: "reader", Domain: org}); err != nil {
			t.Fatal(err)
		}
	}
	principal := func(subject, org string, scope auth.OrgScope) *auth.Principal {
		return &auth.Principal{Subject: subject, OrgID: org, OrgScope: scope}
	}
	const self, subtree = auth.OrgScopeSelf, auth.OrgScopeSubtree
	for name, tc := range map[string]struct {
		mw     func(http.Handler) http.Handler
		p      *auth.Principal
		header string
		status int
	}{
		"own org":                {RequireAuthzPrincipal(svc, "/x", "GET", nil), principal("user:1", "A", self), "", 200},
		"no role":                {RequireAuthzPrincipal(svc, "/x", "GET", nil), principal("user:2", "A", self), "", 403},
		"no role in this org":    {RequireAuthzPrincipal(svc, "/x", "GET", nil), principal("user:1", "C", self), "", 403},
		"no org":                 {RequireAuthzPrincipal(svc, "/x", "GET", nil), principal("user:1", "", self), "A", 403},
		"no principal":           {RequireAuthzPrincipal(svc, "/x", "GET", nil), nil, "", 401},
		"another org":            {RequireAuthzPrincipal(svc, "/x", "GET", answer(true, nil)), principal("user:1", "A", self), "B", 404},
		"org below":              {RequireAuthzPrincipal(svc, "/x", "GET", answer(true, nil)), principal("user:1", "A", subtree), "B", 200},
		"org below, no role":     {RequireAuthzPrincipal(svc, "/x", "GET", answer(true, nil)), principal("user:1", "A", subtree), "C", 403},
		"scope check failed":     {RequireAuthzPrincipal(svc, "/x", "GET", answer(true, errors.New("x"))), principal("user:1", "A", subtree), "B", 403},
		"enforcer failed":        {RequireAuthzPrincipal(stubEnforcer{allow: true, err: errors.New("x")}, "/x", "GET", nil), principal("user:1", "A", self), "", 403},
		"no enforcer":            {RequireAuthzPrincipal(nil, "/x", "GET", nil), principal("user:1", "A", self), "", 403},
		"RequireAuthz":           {RequireAuthz(svc, "/x", "GET"), principal("user:1", "A", self), "", 200},
		"RequireAuthz, no role":  {RequireAuthz(svc, "/x", "GET"), principal("user:2", "A", self), "", 403},
		"RequireAuthz, no scope": {RequireAuthz(svc, "/x", "GET"), principal("user:1", "A", subtree), "B", 404},
	} {
		r := tenantRequest(tc.header)
		if tc.p != nil {
			r = r.WithContext(auth.WithPrincipal(ctx, tc.p))
		}
		w := httptest.NewRecorder()
		tc.mw(echo).ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, tc.status)
		}
	}
}

// The handler must learn which tenant was checked: with X-Tenant it is not the
// org of the token.
func TestDomainFrom(t *testing.T) {
	t.Parallel()
	allow := stubEnforcer{allow: true}
	byPrincipal := func(p auth.Principal) func(*http.Request) *http.Request {
		return func(r *http.Request) *http.Request { return r.WithContext(auth.WithPrincipal(r.Context(), &p)) }
	}
	byClaims := func(c auth.Claims) func(*http.Request) *http.Request {
		return func(r *http.Request) *http.Request { return withClaims(r, &c) }
	}
	for name, tc := range map[string]struct {
		mw     func(http.Handler) http.Handler
		caller func(*http.Request) *http.Request
		header string
		want   string // "" when the handler must not run
	}{
		"own org":        {RequireAuthzPrincipal(allow, "/x", "GET", nil), byPrincipal(auth.Principal{Subject: "user:1", OrgID: "A"}), "", "A"},
		"org below":      {RequireAuthzPrincipal(allow, "/x", "GET", answer(true, nil)), byPrincipal(auth.Principal{Subject: "user:1", OrgID: "A", OrgScope: auth.OrgScopeSubtree}), "B", "B"},
		"no org":         {RequireAuthzPrincipal(allow, "/x", "GET", answer(true, nil)), byPrincipal(auth.Principal{Subject: "user:1"}), "B", ""},
		"RequireAuthz":   {RequireAuthz(allow, "/x", "GET"), byPrincipal(auth.Principal{Subject: "user:1", OrgID: "A"}), "", "A"},
		"claims":         {RequireAuthz(allow, "/x", "GET"), byClaims(auth.Claims{UserID: 1, PartyID: "A"}), "B", "A"},
		"claims, admin":  {RequireAuthz(allow, "/x", "GET"), byClaims(auth.Claims{UserID: 1, PartyID: "A", Role: auth.RoleAdmin}), "B", "B"},
		"claims, no org": {RequireAuthz(allow, "/x", "GET"), byClaims(auth.Claims{UserID: 1, Role: auth.RoleAdmin}), "", "*"},
	} {
		got := ""
		w := httptest.NewRecorder()
		tc.mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got, _ = DomainFrom(r.Context())
		})).ServeHTTP(w, tc.caller(tenantRequest(tc.header)))
		if got != tc.want || (w.Code == 200) != (tc.want != "") {
			t.Errorf("%s: %q, status %d, want %q", name, got, w.Code, tc.want)
		}
	}
	if _, ok := DomainFrom(context.Background()); ok {
		t.Error("a domain without a check")
	}
}
