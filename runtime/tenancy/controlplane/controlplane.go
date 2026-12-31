// Package controlplane is the API that a platform uses to provision and manage the
// tenants of a service: controlplane-spec.yaml, served below BasePath on a listener
// of its own. Only a service of the platform with the permission to manage the
// tenants of the product gets an answer.
package controlplane

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/appsome/ix/runtime/auth"
	"github.com/appsome/ix/runtime/events"
	"github.com/appsome/ix/runtime/middleware"
	"github.com/appsome/ix/runtime/tenancy"
)

// BasePath is where the control plane is served.
const BasePath = "/_control/v1"

//go:embed controlplane-spec.yaml
var spec []byte

// Spec returns the OpenAPI document of the control plane.
func Spec() []byte { return spec }

// The values of "error" in an answer: what went wrong, for the program that called.
const (
	codeInvalidField     = "invalid_field"
	codeInvalidConfig    = "invalid_config"
	codeTooLarge         = "too_large"
	codeNotFound         = "not_found"
	codeMethodNotAllowed = "method_not_allowed"
	codeTenantNotFound   = "tenant_not_found"
	codeTenantPurged     = "tenant_purged"
	codeImmutableField   = "immutable_field"
	codeConflict         = "conflict"
	codeNotImplemented   = "not_implemented"
	codeNotCancelled     = "tenant_not_cancelled"
	codeTargetNotActive  = "target_not_active"
	codeResourceNotFound = "resource_not_found"
	codeUnsupportedType  = "unsupported_resource_type"
	codeInternal         = "internal_error"
)

const (
	maxBodyBytes       = 1 << 20
	healthCheckTimeout = 2 * time.Second
	// requestTimeout is how long a request may take. It has to end before the
	// listener gives up on writing the answer.
	requestTimeout = 30 * time.Second
)

// Tenants keeps the tenants. The Store of the tenancy block fits.
type Tenants interface {
	// Put stores the document. Its errors are an *tenancy.InvalidError,
	// tenancy.ErrImmutable, tenancy.ErrConflict and tenancy.ErrGone.
	Put(ctx context.Context, orgID string, in tenancy.PutInput) (tenancy.PutResult, error)
	// Get returns tenancy.ErrNotFound when there is no such tenant.
	Get(ctx context.Context, orgID string) (tenancy.Tenant, error)
	// SetStatus sets the status and returns the tenant as it is then. A cancelled
	// tenant that is asked to be suspended stays cancelled. A tenant that is not
	// there, is being purged or is purged is tenancy.ErrNotFound.
	SetStatus(ctx context.Context, orgID string, status tenancy.Status) (tenancy.Tenant, error)
	// SubtreeIDs lists the org, when it is a tenant, and the tenants below it.
	SubtreeIDs(ctx context.Context, orgID string) ([]string, error)
	// Purge runs start for a tenant that is cancelled, and for one that is being
	// purged or is purged already; with another status it returns
	// tenancy.ErrNotCancelled, and without a tenant tenancy.ErrNotFound. When start
	// returns nil, the tenant is being purged from then on, and is purged when start
	// also returns true. An error of start is returned as it is, and changes
	// nothing. The status of the tenant does not change while start runs. start gets
	// the transaction that holds the status: what it writes in it is stored when the
	// new status is, and not otherwise.
	Purge(ctx context.Context, orgID string, start func(ctx context.Context, tx *sql.Tx) (done bool, err error)) error
}

// Manifest is what the service offers to the platform.
type Manifest struct {
	// Product is the first part of the permissions and of the names of events, such
	// as "billing". The callers need the permission "<product>.tenant.manage".
	Product string `json:"product"`
	Service string `json:"service"`
	Version string `json:"version"`
	// Resources are the types of resources, as in a URN.
	Resources []string `json:"resources"`
	// Permissions are those a token can give to a caller of the API of the service.
	Permissions []string `json:"permissions"`
	// Events are the full names of the types of events, such as "billing.invoice.paid".
	Events []string `json:"events"`
	Meters []Meter  `json:"meters"`
	// ConfigSchema is the JSON Schema of the tenant config; nil when the service has
	// no settings. It must say "additionalProperties": false, and it does not name
	// the version of the document. A put with a config that does not fit is refused.
	ConfigSchema json.RawMessage `json:"config_schema"`
}

// Meter is something the service counts for billing.
type Meter struct {
	Key         string `json:"key"`  // such as "billing.active_seats"
	Unit        string `json:"unit"` // of the quantity of a fact
	Aggregation string `json:"aggregation"`
}

// Options configures the control plane.
type Options struct {
	// Verifier checks the token of a request. Required: there is no control plane
	// without authentication.
	Verifier auth.Verifier
	// Manifest is answered as it is; its Product is required.
	Manifest Manifest
	Tenants  Tenants
	// Providers answer what only the service can. Without one, its calls are 501.
	Providers
	// Checks are run for GET /health, each for two seconds at most. The key is the
	// name of the check in the answer, such as "database".
	Checks map[string]func(context.Context) error
	// Logger gets what a caller is not told: why a token was refused, and why a store
	// or a check failed. It also gets who changed a tenant. slog.Default() when nil.
	Logger *slog.Logger
}

type server struct {
	Options
	config *jsonschema.Schema
	// scope says which orgs the token of a request reaches: its org and, with the org
	// scope subtree, the tenants below it.
	scope *tenancy.Scoper
}

// New returns the handler of the control plane. It serves BasePath and answers every
// other path with 404; every request, also one to a path that it does not serve,
// needs the token of a service with the permission "<product>.tenant.manage". A
// request gets 30 seconds: serve it with a longer time to write the answer.
func New(o Options) (http.Handler, error) {
	switch {
	case o.Verifier == nil:
		return nil, errors.New("controlplane: a verifier is required")
	case o.Tenants == nil:
		return nil, errors.New("controlplane: a tenant store is required")
	case !events.ValidProduct(o.Manifest.Product):
		return nil, errors.New("controlplane: the product of the manifest must be 2 to 16 lower-case letters and digits")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	config, err := compileConfigSchema(o.Manifest.ConfigSchema)
	if err != nil {
		return nil, err
	}
	s := &server{o, config, tenancy.NewScoper(o.Tenants.SubtreeIDs, nil)}

	r := chi.NewRouter()
	r.Use(
		deadline,
		middleware.Authenticate(o.Verifier, middleware.AuthOptions{OnRefuse: func(r *http.Request, err error) {
			o.Logger.Warn("control plane: refused", "method", r.Method, "path", r.URL.Path, "error", err)
		}}),
		middleware.RequireService(),
		middleware.RequirePerm(o.Manifest.Product+".tenant.manage"),
	)
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, codeNotFound) })
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed)
	})
	r.Route(BasePath, func(r chi.Router) {
		r.Get("/manifest", s.getManifest)
		r.Get("/health", s.getHealth)
		r.Put("/tenants/{orgId}", s.putTenant)
		r.Post("/tenants/{orgId}:suspend", s.setStatus(tenancy.StatusSuspended))
		r.Post("/tenants/{orgId}:resume", s.setStatus(tenancy.StatusActive))
		r.Post("/tenants/{orgId}:cancel", s.setStatus(tenancy.StatusCancelled))
		r.Get("/tenants/{orgId}/entitlements", s.getEntitlements)

		r.Get("/tenants/{orgId}/inventory", provided(o.Inventory != nil, s.getInventory))
		r.Get("/tenants/{orgId}/usage", provided(o.Usage != nil, s.getTenantUsage))
		r.Post("/tenants/{orgId}:export", provided(o.DataJobs != nil, s.exportTenant))
		r.Post("/tenants/{orgId}:archive", provided(o.DataJobs != nil, s.archiveTenant))
		r.Get("/tenants/{orgId}/jobs/{jobId}", provided(o.DataJobs != nil, s.getTenantDataJob))
		r.Delete("/tenants/{orgId}", provided(o.DataJobs != nil, s.purgeTenant))
		r.Get("/events", provided(o.Events != nil, s.listEvents))
		// The URN has colons, and a client may send its slash as it is: no pattern
		// of the router fits "/resources/{urn}:transfer".
		r.Post("/resources/*", provided(o.Transfers != nil, s.transferResource))
	})
	return r, nil
}

// deadline ends a request that the store keeps waiting: nothing is written then, and
// the caller gets an answer.
func deadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// provided is the handler of a call that needs a provider, and 501 without it.
func provided(has bool, h http.HandlerFunc) http.HandlerFunc {
	if has {
		return h
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotImplemented, codeNotImplemented)
	}
}

func (s *server) getManifest(w http.ResponseWriter, _ *http.Request) {
	m := s.Manifest
	// A list that is nil would be null, and the platform reads arrays.
	m.Resources, m.Permissions, m.Events = orEmpty(m.Resources), orEmpty(m.Permissions), orEmpty(m.Events)
	m.Meters = orEmpty(m.Meters)
	if isNull(m.ConfigSchema) {
		m.ConfigSchema = json.RawMessage(`{}`)
	}
	s.writeJSON(w, http.StatusOK, m)
}

func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

type health struct {
	Status string                 `json:"status"`
	Mode   string                 `json:"mode"`
	Checks map[string]healthCheck `json:"checks"`
}

type healthCheck struct {
	Status    string `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

func (s *server) getHealth(w http.ResponseWriter, r *http.Request) {
	answer := health{Status: "ok", Mode: "multi", Checks: map[string]healthCheck{}}
	status := http.StatusOK
	for name, check := range s.Checks {
		ctx, cancel := context.WithTimeout(r.Context(), healthCheckTimeout)
		start := time.Now()
		err := check(ctx)
		cancel()
		result := healthCheck{Status: "ok", LatencyMS: time.Since(start).Milliseconds()}
		if err != nil {
			// Why it failed goes to the log: the caller only learns whether the
			// check ran out of time.
			s.Logger.Error("control plane: health check failed", "check", name, "error", err)
			result.Status, result.Error = "down", "unavailable"
			if errors.Is(err, context.DeadlineExceeded) {
				result.Error = "timeout"
			}
			answer.Status, status = "down", http.StatusServiceUnavailable
		}
		answer.Checks[name] = result
	}
	s.writeJSON(w, status, answer)
}

// problem is the body of every answer that is no success.
type problem struct {
	Status  string          `json:"status"`
	Error   string          `json:"error,omitempty"`
	Field   string          `json:"field,omitempty"`
	Message string          `json:"message,omitempty"`
	Details []problemDetail `json:"details,omitempty"`
}

func (s *server) writeJSON(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		s.Logger.Error("control plane: encoding an answer", "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal)
		return
	}
	write(w, status, payload)
}

func write(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// writeError answers with the text of the status and a fixed code, never with the
// text of an error of the service.
func writeError(w http.ResponseWriter, status int, code string) {
	writeProblem(w, status, code, "", "")
}

// writeProblem also names the field of the request that it is about and says why, in
// words that only repeat what the caller sent and the rule that it broke.
func writeProblem(w http.ResponseWriter, status int, code, field, message string) {
	payload, _ := json.Marshal(problem{Status: http.StatusText(status), Error: code, Field: field, Message: message})
	write(w, status, payload)
}

func writeInvalid(w http.ResponseWriter, field, message string) {
	writeProblem(w, http.StatusBadRequest, codeInvalidField, field, message)
}
