// Command api is the ix reference application: the smallest end-to-end app that
// exercises the schema-first pipeline (schema.sql → sqlc, see ../../sqlc.yaml)
// and consumes the packages of the imported ix runtime module.
//
// It is intentionally gqlgen-free so it builds offline: a plain chi server with
// a JWT-authenticated, Casbin-authorized /widgets route backed by the sqlc
// Queries, and the routes under /v2 for callers with a principal. A full ix
// project adds the gqlgen layer via the graphql-server block.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	_ "github.com/lib/pq"

	"github.com/appsome/ix/examples/reference/internal/datastore/pkg/db"
	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/authz"
	"github.com/appsome/ix/runtime/metric"
	"github.com/appsome/ix/runtime/middleware"
	"github.com/appsome/ix/runtime/natsx"
	"github.com/appsome/ix/runtime/pubsub"
	"github.com/appsome/ix/runtime/util"
)

// The orgs of the demo: north and south are below acme.
const (
	orgAcme  = "0a000000-0000-4000-8000-000000000001"
	orgNorth = "0a000000-0000-4000-8000-000000000002"
	orgSouth = "0a000000-0000-4000-8000-000000000003"
)

// widgetTopic is where a changed widget of a tenant is announced: a listener
// hears the changes of its own tenant only.
func widgetTopic(tenant string) string { return "widgets:" + tenant }

// app is what the routes need. main fills it from the environment, a test by hand.
type app struct {
	tokens   *auth.TokenService
	verifier auth.Verifier // of the routes under /v2
	enforcer *authz.Service
	tree     *authz.Tree
	queries  *db.Queries // nil without a database
	broker   pubsub.Broker
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// --- runtime/auth: issue + validate JWTs -------------------------------
	tokens := auth.NewTokenService(util.GetEnv("JWT_SECRET", "dev-secret"))
	verifier, err := newVerifier(tokens)
	if err != nil {
		log.Fatalf("auth: %v", err)
	}

	// --- runtime/authz: an in-memory Casbin enforcer for the demo ----------
	// (A real app uses authz.NewServiceWithWatcher against Postgres.)
	enforcer, tree, err := newEnforcer(ctx)
	if err != nil {
		log.Fatalf("authz: %v", err)
	}
	defer func() { _ = enforcer.Close() }()

	// --- runtime/pubsub: NATS when NATS_URL is set, else this process only -
	broker, err := newBroker(ctx)
	if err != nil {
		log.Fatalf("pubsub: %v", err)
	}
	defer func() { _ = broker.Close() }()

	// --- runtime/metric: Prometheus /metrics on its own port --------------
	metrics := metric.New()
	wg := &sync.WaitGroup{}
	metrics.Start(ctx, wg)

	// --- the schema-first datastore: open Postgres, build sqlc Queries -----
	var queries *db.Queries
	if database := openDB(); database != nil {
		defer func() { _ = database.Close() }()
		queries = db.New(database)
	}

	port := util.GetEnv("REST_PORT", "8080")
	log.Printf("reference api listening on :%s", port)
	_ = http.ListenAndServe(":"+port, newRouter(app{
		tokens: tokens, verifier: verifier, enforcer: enforcer, tree: tree, queries: queries, broker: broker,
	}))
}

// newVerifier accepts the project's own HS256 tokens, and before them the
// short-lived tokens of an issuer that publishes its keys, when AUTH_JWKS_URL
// names one. A service changes from one kind of token to the other this way:
// both are accepted for as long as both are in use.
func newVerifier(tokens *auth.TokenService) (auth.Verifier, error) {
	legacy := auth.LegacyVerifier(tokens)
	jwksURL := util.GetEnv("AUTH_JWKS_URL", "")
	if jwksURL == "" {
		return legacy, nil
	}
	jwks, err := auth.NewJWKSVerifier(auth.JWKSVerifierOptions{
		Issuer:   util.GetEnv("AUTH_ISSUER", "http://127.0.0.1:8089"),
		Audience: util.GetEnv("AUTH_AUDIENCE", "reference"),
		JWKSURL:  jwksURL,
	})
	if err != nil {
		return nil, err
	}
	return auth.Chain(jwks, legacy), nil
}

// newEnforcer returns the Casbin service of the demo and its tree of orgs. With
// authz.WithAncestors a role granted in an org is valid in the orgs below it.
func newEnforcer(ctx context.Context) (*authz.Service, *authz.Tree, error) {
	tree := &authz.Tree{}
	// A real app loads the parents from its table, at the start and after every change.
	if err := tree.Replace(map[string]string{orgNorth: orgAcme, orgSouth: orgAcme}); err != nil {
		return nil, nil, err
	}
	enforcer, err := authz.NewInMemoryServiceForTesting(authz.WithAncestors(tree.Ancestors))
	if err != nil {
		return nil, nil, err
	}
	// The admin role reads and changes widgets. The demo user of /token has it in
	// every tenant, and user:1 in acme, so with the tree in north and south as well.
	_, _ = enforcer.AddPolicy(ctx, authz.PolicyRow{Subject: "admin", Domain: "*", Resource: "/widgets", Action: "GET"})
	_, _ = enforcer.AddPolicy(ctx, authz.PolicyRow{Subject: "admin", Domain: "*", Resource: "/widgets", Action: "POST"})
	_, _ = enforcer.AddGroupingPolicy(ctx, authz.GroupingRow{User: "demo@example.com", Role: "admin", Domain: "*"})
	_, _ = enforcer.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:1", Role: "admin", Domain: orgAcme})
	return enforcer, tree, nil
}

// newBroker chooses the broker as the pubsub block does.
func newBroker(ctx context.Context) (pubsub.Broker, error) {
	cfg := natsx.ConfigFromEnv()
	if cfg.URL == "" {
		return pubsub.NewInProcessBroker(), nil
	}
	return pubsub.NewNATSBroker(ctx, pubsub.NATSOptions{Config: cfg, Prefix: util.GetEnv("NATS_PREFIX", "reference") + ".pubsub"})
}

func newRouter(a app) http.Handler {
	r := chi.NewRouter()
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

	// Demo helper: mint a token for the seeded user (a real app has a login flow).
	r.Get("/token", func(w http.ResponseWriter, _ *http.Request) {
		t, _, err := a.tokens.IssueAccessToken(auth.Claims{UserID: 1, Email: "demo@example.com", Role: auth.RoleAdmin})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]string{"access_token": t})
	})

	// /widgets is gated: AuthMiddleware validates the JWT, RequireAuthz runs
	// the Casbin check, then the handler reads through the sqlc Queries.
	r.Group(func(pr chi.Router) {
		pr.Use(middleware.AuthMiddleware(a.tokens))
		pr.Use(middleware.RequireAuthz(a.enforcer, "/widgets", "GET"))
		pr.Get("/widgets", func(w http.ResponseWriter, req *http.Request) {
			if a.queries == nil {
				http.Error(w, "database not configured (set DB_*)", http.StatusServiceUnavailable)
				return
			}
			rows, err := a.queries.ListWidgets(req.Context(), db.ListWidgetsParams{Limit: 50, Offset: 0})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, rows)
		})
	})

	// /v2 is for callers with a principal: Authenticate verifies the token and
	// puts who is calling in the context, whatever kind of token it was.
	r.Route("/v2", func(v2 chi.Router) {
		v2.Use(middleware.Authenticate(a.verifier))

		// A permission of the token gates the route. No Casbin, no database.
		v2.With(middleware.RequirePerm("example.item.read")).Get("/principal", func(w http.ResponseWriter, req *http.Request) {
			p := auth.MustPrincipal(req.Context())
			writeJSON(w, map[string]any{"subject": p.Subject, "org": p.OrgID, "org_scope": p.OrgScope, "perms": p.Perms})
		})

		// The Casbin check for a principal. The tenant is the org of the token, or
		// the one in X-Tenant when the token has the scope "subtree" and the org
		// is above it. The handler works on the tenant that was checked.
		inScope := func(_ context.Context, org, target string) (bool, error) {
			return a.tree.IsAncestorOrSelf(org, target), nil
		}
		canRead := middleware.RequireAuthzPrincipal(a.enforcer, "/widgets", "GET", inScope)
		v2.With(canRead).Get("/widgets", func(w http.ResponseWriter, req *http.Request) {
			tenant, _ := middleware.DomainFrom(req.Context())
			writeJSON(w, map[string]string{"tenant": tenant})
		})

		// A change is announced on the broker under its tenant, and the listeners
		// of /v2/events in that tenant hear of it: of this process, or with NATS of
		// every instance. Both routes pass the same check as /v2/widgets.
		v2.With(middleware.RequireAuthzPrincipal(a.enforcer, "/widgets", "POST", inScope)).Post("/widgets/{id}/touch", func(w http.ResponseWriter, req *http.Request) {
			tenant, _ := middleware.DomainFrom(req.Context())
			payload, _ := json.Marshal(map[string]string{"widget": chi.URLParam(req, "id")})
			if err := a.broker.Publish(req.Context(), widgetTopic(tenant), payload); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		v2.With(canRead).Get("/events", func(w http.ResponseWriter, req *http.Request) {
			tenant, _ := middleware.DomainFrom(req.Context())
			ctx := req.Context()
			// The stream ends with the token: the caller comes back with a new one.
			if exp := auth.MustPrincipal(ctx).ExpiresAt; !exp.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, exp)
				defer cancel()
			}
			events, err := a.broker.Subscribe(ctx, widgetTopic(tenant))
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flush := http.NewResponseController(w).Flush
			_ = flush() // the headers: the caller knows that it is listening
			for payload := range events {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				_ = flush()
			}
		})
	})
	return r
}

func openDB() *sql.DB {
	host := util.GetEnv("DB_HOST", "")
	if host == "" {
		log.Printf("DB_HOST unset — /widgets will report 503 until configured")
		return nil
	}
	dsn := "postgres://" + util.GetEnv("DB_USER", "app") + ":" + util.GetEnv("DB_PASS", "app") +
		"@" + host + "/" + util.GetEnv("DB_NAME", "app") + "?sslmode=" + util.GetEnv("SSL_MODE", "disable")
	d, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Printf("db open: %v", err)
		return nil
	}
	d.SetConnMaxLifetime(time.Minute)
	return d
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
