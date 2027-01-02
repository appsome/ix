//go:build genvalidate

package genvalidate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Each test below assembles the project independently (t.TempDir is per-test)
// and feeds one class of generated file to its real consuming tool. They share
// no mutable state, so `go test -tags genvalidate -run TestValidate_Sqlc` runs
// any single validator in isolation.

// TestValidate_Go feeds every generated .go file to gofmt, which parses and
// canonically formats Go. Any file gofmt would rewrite is not clean — that
// catches both syntax garbage and template-induced misindentation (e.g. a
// patch that inserts space-indented code into a tab-indented file).
func TestValidate_Go(t *testing.T) {
	requireTool(t, "gofmt")
	p := assembleProject(t)
	// gofmt -l lists files that differ from gofmt output; empty == all clean.
	out, err := runTool(p.root, "gofmt", "-l", ".")
	if err != nil {
		t.Fatalf("gofmt: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != "" {
		// Show the actual diffs to make the failure actionable.
		diff, _ := runTool(p.root, "gofmt", "-d", ".")
		t.Errorf("generated Go is not gofmt-clean:\n%s\n--- diffs ---\n%s", out, diff)
	}
}

// TestValidate_Sqlc runs `sqlc compile`, which parses sqlc.yaml, the schema,
// and every query, resolving each query against the schema (including the
// PostGIS geometry type override). It is the tool that actually consumes these
// files in `ix generate`.
func TestValidate_Sqlc(t *testing.T) {
	requireTool(t, "sqlc")
	p := assembleProject(t)
	out, err := runTool(p.root, "sqlc", "compile")
	if err != nil {
		t.Errorf("sqlc compile failed:\n%s", out)
	}
}

// TestValidate_Atlas validates the generated atlas.hcl by loading the `local`
// env and validating the migration directory through it — exercising the HCL
// parse, the env block, and the format.migrate.diff directive whose escaping
// was previously broken.
func TestValidate_Atlas(t *testing.T) {
	requireTool(t, "atlas")
	p := assembleProject(t)
	// A fresh migration dir needs its checksum (atlas.sum) before validate.
	if out, err := runTool(p.root, "atlas", "migrate", "hash"); err != nil {
		t.Fatalf("atlas migrate hash:\n%s", out)
	}
	out, err := runTool(p.root, "atlas", "migrate", "validate", "--env", "local")
	if err != nil {
		t.Errorf("atlas migrate validate failed (atlas.hcl may be malformed):\n%s", out)
	}
}

// TestValidate_Helm lints the generated umbrella chart and renders it. `helm
// lint` checks Chart.yaml + values + template structure; `helm template`
// proves every template actually renders to valid YAML manifests.
func TestValidate_Helm(t *testing.T) {
	requireTool(t, "helm")
	p := assembleProject(t)
	chart := chartDir(t, p.root)
	if out, err := runTool(p.root, "helm", "lint", chart); err != nil {
		t.Errorf("helm lint failed:\n%s", out)
	}
	out, err := runTool(p.root, "helm", "template", chart)
	if err != nil {
		t.Errorf("helm template failed to render:\n%s", out)
	}
	if strings.Contains(out, "nats") {
		t.Errorf("the chart mentions NATS without natsCredsSecret:\n%s", out)
	}
	if strings.Contains(out, "control") || strings.Contains(out, "NetworkPolicy") {
		t.Errorf("the chart has the control plane without controlPlane.enabled:\n%s", out)
	}
	// The control plane: its port on the api, a Service of its own, and a policy that
	// lets everybody reach every port but that of the control plane, which nobody
	// reaches until someone is named. A policy that names only the port of the api
	// would close the others, such as that of the metrics.
	out, err = runTool(p.root, "helm", "template", chart, "--set", "controlPlane.enabled=true")
	if err != nil {
		t.Errorf("helm template failed to render with controlPlane.enabled:\n%s", out)
	}
	for _, want := range []string{"name: control\n", "containerPort: 9412", `value: ":9412"`, "kind: NetworkPolicy",
		"{ protocol: TCP, port: 1, endPort: 9411 }", "{ protocol: TCP, port: 9413, endPort: 65535 }", "{ protocol: UDP, port: 1, endPort: 65535 }"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing with controlPlane.enabled:\n%s", want, out)
		}
	}
	if strings.Contains(out, "- port: control") {
		t.Errorf("the control plane is open without controlPlane.allowFrom:\n%s", out)
	}
	// The first and the last port have nothing before and nothing after them.
	for port, never := range map[string]string{"1": "endPort: 0 ", "65535": "port: 65536"} {
		out, err = runTool(p.root, "helm", "template", chart, "--set", "controlPlane.enabled=true,controlPlane.port="+port)
		if err != nil || strings.Contains(out, never) || strings.Count(out, "protocol: TCP, port:") != 1 {
			t.Errorf("the policy for the control port %s: %v\n%s", port, err, out)
		}
	}
	out, err = runTool(p.root, "helm", "template", chart, "--set", "controlPlane.enabled=true",
		"--set", "controlPlane.allowFrom[0].podSelector.matchLabels.app=console")
	if err != nil || !strings.Contains(out, "- port: control") || !strings.Contains(out, "app: console") {
		t.Errorf("controlPlane.allowFrom does not open the control plane: %v\n%s", err, out)
	}
	out, err = runTool(p.root, "helm", "template", chart, "--set", "natsCredsSecret=my-user,worker.enabled=true")
	if err != nil {
		t.Errorf("helm template failed to render with natsCredsSecret:\n%s", out)
	}
	for _, want := range []string{"value: /etc/nats/user.creds", "mountPath: /etc/nats", "secretName: my-user"} {
		if n := strings.Count(out, want); n != 2 {
			t.Errorf("%q is there %d times, want it in the api and in the worker:\n%s", want, n, out)
		}
	}
}

// TestValidate_Compose validates docker-compose.yml with `docker compose
// config`, which parses and resolves the whole compose file (services,
// volumes, interpolation). It does not need the Docker daemon.
func TestValidate_Compose(t *testing.T) {
	requireTool(t, "docker")
	p := assembleProject(t)
	out, err := runTool(p.root, "docker", "compose", "-f", "docker-compose.yml", "config", "-q")
	if err != nil {
		t.Errorf("docker compose config failed:\n%s", out)
	}
	// NATS starts only for a project that asks for it.
	for profile, want := range map[string]bool{"none": false, "nats": true} {
		out, err := runTool(p.root, "docker", "compose", "--profile", profile, "config", "--services")
		if err != nil {
			t.Errorf("docker compose config failed with profile %q:\n%s", profile, out)
		}
		if got := slices.Contains(strings.Fields(out), "nats"); got != want {
			t.Errorf("profile %q: nats is there = %v, want %v:\n%s", profile, got, want, out)
		}
	}
}

// TestValidate_PreCommit validates the generated .pre-commit-config.yaml with
// pre-commit's own config validator.
func TestValidate_PreCommit(t *testing.T) {
	requireTool(t, "pre-commit")
	p := assembleProject(t)
	cfg := filepath.Join(p.root, ".pre-commit-config.yaml")
	if _, err := os.Stat(cfg); err != nil {
		t.Skipf("no .pre-commit-config.yaml generated: %v", err)
	}
	out, err := runTool(p.root, "pre-commit", "validate-config", cfg)
	if err != nil {
		t.Errorf("pre-commit validate-config failed:\n%s", out)
	}
}

// TestValidate_JSON feeds every generated .json file to jq, which fully parses
// JSON.
func TestValidate_JSON(t *testing.T) {
	requireTool(t, "jq")
	p := assembleProject(t)
	files := globGenerated(t, p.root, ".json")
	if len(files) == 0 {
		t.Skip("no .json files generated")
	}
	for _, f := range files {
		if out, err := runTool(p.root, "jq", "-e", ".", f); err != nil {
			t.Errorf("%s: not valid JSON:\n%s", rel(p.root, f), out)
		}
	}
}

// TestValidate_YAML feeds every generated YAML file to yq, which fully parses
// YAML. Helm chart *templates* are skipped — they contain Helm directives and
// are validated by TestValidate_Helm instead.
func TestValidate_YAML(t *testing.T) {
	requireTool(t, "yq")
	p := assembleProject(t)
	var files []string
	files = append(files, globGenerated(t, p.root, ".yml")...)
	files = append(files, globGenerated(t, p.root, ".yaml")...)
	if len(files) == 0 {
		t.Skip("no YAML files generated")
	}
	for _, f := range files {
		// Skip Helm template bodies (charts/*/templates/*.yaml): they are Go/Helm
		// templates, not plain YAML. helm template validates those.
		if strings.Contains(filepath.ToSlash(f), "/templates/") && strings.Contains(filepath.ToSlash(f), "/charts/") {
			continue
		}
		if out, err := runTool(p.root, "yq", "-e", ".", f); err != nil {
			t.Errorf("%s: not valid YAML:\n%s", rel(p.root, f), out)
		}
	}
}

// TestValidate_GenerateAndBuild runs the whole pipeline a generated project
// actually executes — sqlc → gqlgen → `go build ./...` — proving the generated
// Go, sqlc, and GraphQL artifacts not only parse individually but compile
// together into a working binary.
//
// It needs the network (go get / go mod tidy pull gqlgen + the runtime's
// transitive deps) and the local runtime module, which it wires in with a
// `replace` since runtime/v0.1.0 isn't published yet. It skips when go, sqlc,
// or the network are unavailable.
func TestValidate_GenerateAndBuild(t *testing.T) {
	requireTool(t, "go")
	requireTool(t, "sqlc")
	p := assembleProject(t)

	runtimeDir := filepath.Join(p.moduleRoot, "runtime")
	if _, err := os.Stat(filepath.Join(runtimeDir, "go.mod")); err != nil {
		t.Skipf("local runtime module not found at %s: %v", runtimeDir, err)
	}

	// Point the unpublished runtime at the local module. Blocks pin different
	// runtime tags (v0.1.0 for the original packages, v0.2.0 for jobs); a
	// version-less replace applies to every required version, so the local
	// tree satisfies all pins regardless of which tags are published yet.
	const runtimeMod = "github.com/appsome/ix/runtime"
	if out, err := runTool(p.root, "go", "mod", "edit",
		"-require="+runtimeMod+"@v0.2.0",
		"-replace="+runtimeMod+"="+runtimeDir); err != nil {
		t.Fatalf("go mod edit: %v\n%s", err, out)
	}

	// 1. sqlc: schema.sql + queries → internal/datastore/pkg/db.
	if out, err := runTool(p.root, "sqlc", "generate"); err != nil {
		t.Fatalf("sqlc generate:\n%s", out)
	}

	// 2. add the gqlgen tool dep, then generate the server scaffold. This is the
	// first command that hits the network; treat a network failure as a skip,
	// not a test failure, so offline machines stay green.
	if out, err := runTool(p.root, "go", "get", "github.com/99designs/gqlgen"); err != nil {
		if isNetworkErr(out) {
			t.Skipf("network unavailable (go get gqlgen); skipping build stage:\n%s", out)
		}
		t.Fatalf("go get gqlgen:\n%s", out)
	}
	if out, err := runTool(p.root, "go", "run", "github.com/99designs/gqlgen", "generate"); err != nil {
		if isNetworkErr(out) {
			t.Skipf("network unavailable (gqlgen generate); skipping build stage:\n%s", out)
		}
		t.Fatalf("gqlgen generate:\n%s", out)
	}

	// 3. resolve all deps now that generated packages exist.
	if out, err := runTool(p.root, "go", "mod", "tidy"); err != nil {
		if isNetworkErr(out) {
			t.Skipf("network unavailable (go mod tidy); skipping build stage:\n%s", out)
		}
		t.Fatalf("go mod tidy:\n%s", out)
	}

	// 4. the payoff: the whole generated project compiles.
	if out, err := runTool(p.root, "go", "build", "./..."); err != nil {
		t.Errorf("go build ./... failed on the generated project:\n%s", out)
	}

	// 5. the vendored code does what the READMEs of its blocks say.
	for path, src := range map[string]string{
		"internal/authz/tree_test.go":           authzTreeTest,
		"internal/auth/optional_test.go":        optionalAuthTest,
		"internal/api/server/login_test.go":     loginTest,
		"cmd/admin-cli/role_test.go":            adminRoleTest,
		"internal/pubsub/broker_test.go":        pubsubTest,
		"internal/jobs/backend_test.go":         jobsTest,
		"internal/jobsadmin/api_test.go":        jobsAdminTest,
		"internal/api/server/jobs_test.go":      jobsClosedTest,
		"internal/api/server/timeout_test.go":   timeoutTest,
		"internal/outbox/outbox_test.go":        testdataFile(t, "outbox_test.go"),
		"internal/tenants/tenants_test.go":      testdataFile(t, "tenants_test.go"),
		"internal/tenants/controlplane_test.go": testdataFile(t, "controlplane_test.go"),
		"internal/auditlog/auditlog_test.go":    testdataFile(t, "auditlog_test.go"),
	} {
		if err := os.WriteFile(filepath.Join(p.root, path), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// -mod=mod: natstest needs a server that the project itself does not.
	if out, err := runTool(p.root, "go", "test", "-mod=mod", "./internal/authz/", "./internal/auth/", "./cmd/admin-cli/", "./internal/pubsub/", "./internal/jobs/", "./internal/jobsadmin/", "./internal/outbox/", "./internal/tenants/", "./internal/auditlog/", "./internal/api/server/"); err != nil {
		t.Errorf("tests failed on the generated project:\n%s", out)
	}
}

// The tests of the outbox and of the tenants are files, because they have raw strings.
// Most of them need a database: IX_TEST_DSN.
//
// outbox_test.go: the outbox follows the transaction, two relays publish each event
// once and in order, and a handler runs once.
//
// tenants_test.go: the rules of a put, the tree, and an entity made with --tenant that
// shows a request the rows of its orgs and no others.
//
// controlplane_test.go: the control plane over the store, as the platform calls it,
// and its listener.
//
// auditlog_test.go: an audit entry follows the transaction, the list in pages, the
// partitions of the months, and a change of the policies that is recorded.
func testdataFile(t *testing.T, name string) string {
	src, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(src)
}

// New takes NATS from the environment, unless the code asks for something else.
const pubsubTest = `package pubsub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/appsome/ix/runtime/natsx/natstest"
)

func TestNewUsesNATS(t *testing.T) {
	s := natstest.RunServer(t)
	t.Setenv("NATS_URL", s.ClientURL())
	ctx := context.Background()
	open := func(opts Options) Broker {
		b, err := New(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	a := open(Options{DSN: "postgres://127.0.0.1:1/x"})
	t.Setenv("NATS_PREFIX", "widgets") // the default
	b := open(Options{Channels: []string{"topic"}})
	t.Setenv("NATS_PREFIX", "staging")
	staging := open(Options{})
	defer a.Close()
	ch, err := b.Subscribe(ctx, "topic")
	if err != nil {
		t.Fatal(err)
	}

	if err := staging.Publish(ctx, "topic", []byte("staging")); err != nil {
		t.Fatal(err)
	}
	if err := staging.Close(); err != nil { // sends it
		t.Fatal(err)
	}
	if err := a.Publish(ctx, "topic", []byte("hello")); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-ch:
		if string(got) != "hello" {
			t.Errorf("got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("no payload from the other broker")
	}
	if err := b.Close(); err != nil {
		t.Error(err)
	}
	t.Setenv("NATS_PREFIX", "*")
	if _, err := New(ctx, Options{}); err == nil {
		t.Error("a wildcard as prefix: no error")
	}
	for deadline := time.Now().Add(5 * time.Second); s.NumClients() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections, want only that of the broker still open", s.NumClients())
		}
	}
}

func TestNewWithoutItsServer(t *testing.T) {
	t.Setenv("NATS_URL", "nats://127.0.0.1:1")
	ctx := context.Background()
	const dsn = "postgres://127.0.0.1:1/x"
	if _, err := New(ctx, Options{DSN: dsn}); err == nil || !strings.Contains(err.Error(), "natsx:") {
		t.Errorf("NATS: err = %v", err)
	}
	if _, err := New(ctx, Options{DSN: dsn, RedisURL: "redis://127.0.0.1:1"}); err == nil || !strings.Contains(err.Error(), "redis ping") {
		t.Errorf("Redis: err = %v", err)
	}
	// Postgres waits for its database, where NATS would have failed at once.
	returned := make(chan error, 1)
	go func() {
		_, err := New(ctx, Options{DSN: dsn, Channels: []string{"topic"}})
		returned <- err
	}()
	select {
	case err := <-returned:
		t.Errorf("Postgres: did not wait, err = %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}
`

// JOBS_BACKEND decides where the client puts a task and where the worker looks.
const jobsTest = `package jobs

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

func TestBackends(t *testing.T) {
	t.Setenv("REDIS_ADDR", miniredis.RunT(t).Addr())
	t.Setenv("NATS_URL", natstest.RunServer(t).ClientURL())
	open := func(backend, prefix string) (*Client, *Inspector) {
		t.Setenv("JOBS_BACKEND", backend)
		t.Setenv("NATS_PREFIX", prefix)
		c, err := NewClient()
		if err != nil {
			t.Fatal(err)
		}
		i, err := NewInspector()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(); i.Close() })
		return c, i
	}
	waiting := func(i *Inspector) int {
		tasks, _ := i.ListTasks("default", StateScheduled, 1, 50)
		return len(tasks)
	}
	redis, inRedis := open("", "")
	nats, inNATS := open("nats", "")
	_, inWidgets := open("nats", "widgets")
	_, inStaging := open("nats", "staging")
	ctx := context.Background()
	if _, err := redis.Enqueue(ctx, NewTask("x", nil), Delay(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := nats.Enqueue(ctx, NewTask("x", nil), Delay(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if r, n, w, s := waiting(inRedis), waiting(inNATS), waiting(inWidgets), waiting(inStaging); r != 1 || n != 2 || w != 2 || s != 0 {
		t.Errorf("tasks: %d in Redis, %d in NATS, %d with the default prefix, %d in staging; want 1, 2, 2, 0", r, n, w, s)
	}

	for name, client := range map[string]*Client{"redis": redis, "nats": nats} {
		t.Setenv("JOBS_BACKEND", name)
		t.Setenv("NATS_PREFIX", "")
		t.Setenv("JOBS_CONCURRENCY", "2")
		srv, err := NewServer()
		if err != nil {
			t.Fatal(err)
		}
		var together sync.WaitGroup
		together.Add(2)
		done := make(chan bool, 2)
		srv.Handle("pair", func(context.Context, *Task) error {
			together.Done()
			together.Wait() // for the other one
			done <- true
			return nil
		})
		sched, err := NewScheduler()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sched.Register("@daily", NewTask("pair", nil)); err != nil {
			t.Error(err)
		}
		running, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		if err := srv.Start(running, &wg); err != nil {
			t.Fatal(err)
		}
		if err := sched.Start(running, &wg); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := client.Enqueue(ctx, NewTask("pair", nil)); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: the two tasks do not run together", name)
			}
		}
		stop()
		wg.Wait()
	}

	t.Setenv("JOBS_BACKEND", "jetstream")
	if _, err := NewClient(); err == nil {
		t.Error("an unknown backend: no error")
	}
	t.Setenv("JOBS_BACKEND", "nats")
	t.Setenv("JOBS_REPLICAS", "3 ")
	if _, err := NewClient(); err == nil || !strings.Contains(err.Error(), "JOBS_REPLICAS") {
		t.Errorf("JOBS_REPLICAS that is no number: err = %v", err)
	}
}
`

// The API of the dashboard finds a task by the id that the page sends.
const jobsAdminTest = `package jobsadmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/acme/widgets/internal/jobs"
	"github.com/alicebob/miniredis/v2"
	"github.com/appsome/ix/runtime/natsx/natstest"
)

func TestAPI(t *testing.T) {
	t.Setenv("REDIS_ADDR", miniredis.RunT(t).Addr())
	t.Setenv("NATS_URL", natstest.RunServer(t).ClientURL())
	for _, backend := range []string{"redis", "nats"} {
		t.Setenv("JOBS_BACKEND", backend)
		c, err := jobs.NewClient()
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"import:42/ü", "50%25", "50%"} {
			if _, err := c.Enqueue(context.Background(), jobs.NewTask("x", nil), jobs.TaskID(id), jobs.Delay(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		c.Close()
		h := MustHandler()
		const task = "/queues/default/tasks/import%3A42%2F%C3%BC" // encodeURIComponent
		for _, call := range []struct {
			method, path string
			status       int
			body         string
		}{
			{"GET", "/queues", 200, "\"scheduled\":3"},
			{"DELETE", "/queues/default/tasks/50%2525", 204, ""}, // of the task 50%25, not 50%
			{"GET", "/queues/default/tasks?state=scheduled", 200, "\"id\":\"50%\""},
			{"GET", "/queues/default/tasks?state=scheduled", 200, "\"id\":\"import:42/ü\""},
			{"GET", task + "/run", 405, ""},
			{"POST", task + "/run", 204, ""},
			{"GET", "/queues/default/tasks", 200, "import:42"},
			{"POST", task + "/archive", 204, ""},
			{"DELETE", task, 204, ""},
			{"DELETE", task, 502, "not found"},
		} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(call.method, call.path, nil))
			if w.Code != call.status || !strings.Contains(w.Body.String(), call.body) {
				t.Errorf("%s: %s %s: %d %s", backend, call.method, call.path, w.Code, w.Body)
			}
		}
	}
	w := httptest.NewRecorder()
	Closed(MustHandler()).ServeHTTP(w, httptest.NewRequest("GET", "/queues", nil))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "jobsadmin.Closed") {
		t.Errorf("Closed: %d %s", w.Code, w.Body)
	}
}
`

// A request ends after the timeout of the server, a WebSocket does not: a GraphQL
// subscription lives as long as its client keeps it. A query or a mutation over the
// socket gets a deadline of its own.
const timeoutTest = `package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"
)

func TestTimeoutSparesWebSockets(t *testing.T) {
	handler := timeoutExceptWebSockets(20 * time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
			w.WriteHeader(http.StatusTeapot) // still there after the timeout
		}
	}))
	for _, tc := range []struct {
		name, method, upgrade string
		status                int
	}{
		{"a query", "POST", "", http.StatusGatewayTimeout},
		{"a WebSocket", "GET", "websocket", http.StatusTeapot},
		{"the header of a WebSocket on a POST", "POST", "websocket", http.StatusGatewayTimeout},
	} {
		req := httptest.NewRequest(tc.method, "/query", nil)
		if tc.upgrade != "" {
			req.Header.Set("Upgrade", tc.upgrade)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s: %d, want %d", tc.name, rec.Code, tc.status)
		}
	}
}

func TestDeadlineExceptSubscriptions(t *testing.T) {
	deadline := deadlineExceptSubscriptions(time.Minute)
	for _, tc := range []struct {
		kind ast.Operation
		want bool
	}{{ast.Query, true}, {ast.Mutation, true}, {ast.Subscription, false}} {
		ctx := graphql.WithOperationContext(context.Background(), &graphql.OperationContext{Operation: &ast.OperationDefinition{Operation: tc.kind}})
		deadline(ctx, func(ctx context.Context) *graphql.Response {
			if _, has := ctx.Deadline(); has != tc.want {
				t.Errorf("%s: a deadline is %v, want %v", tc.kind, has, tc.want)
			}
			return nil
		})
	}
}
`

// A new project does not hand its tasks to anybody who asks.
const jobsClosedTest = `package server

import (
	"net/http/httptest"
	"testing"
)

func TestJobsAreClosed(t *testing.T) {
	s := New(nil)
	for path, want := range map[string]int{"/admin/jobs/queues": 403, "/health": 200} {
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}
`

// The login is mounted, and the session decides what /query does. The whole way of a
// person needs a database: IX_TEST_DSN.
const loginTest = `package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"

	"github.com/appsome/ix/runtime/oidc/oidctest"
	"github.com/appsome/ix/runtime/session"
)

func openDB(t *testing.T, dsn string) *sql.DB {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func setLogin(t *testing.T, app string) *oidctest.Provider {
	p := oidctest.New(t)
	t.Setenv("OIDC_ISSUER", p.URL)
	t.Setenv("OIDC_CLIENT_ID", oidctest.ClientID)
	t.Setenv("OIDC_CLIENT_SECRET", oidctest.ClientSecret)
	t.Setenv("OIDC_REDIRECT_URL", app+"/auth/callback")
	t.Setenv("SESSION_INSECURE", "true")
	t.Setenv("SESSION_ENC_KEY", strings.Repeat("A", 43)+"=")
	return p
}

func TestLoginIsWired(t *testing.T) {
	status := func(db *sql.DB, method, path string) (int, string) {
		r, w := httptest.NewRequest(method, path, nil), httptest.NewRecorder()
		r.AddCookie(&http.Cookie{Name: "session", Value: "x"})
		New(db).handler.ServeHTTP(w, r)
		return w.Code, w.Header().Get("Location")
	}
	if code, _ := status(nil, "GET", "/auth/login"); code != 404 {
		t.Errorf("login without a provider: %d", code)
	}
	if code, _ := status(nil, "GET", "/query?query={__typename}"); code != 200 {
		t.Errorf("query without a provider: %d", code)
	}
	p := setLogin(t, "http://app.test")
	down := openDB(t, "postgres://127.0.0.1:1/none?sslmode=disable")
	if code, to := status(down, "GET", "/auth/login"); code != 303 || !strings.HasPrefix(to, p.URL+"/authorize?") {
		t.Errorf("login: %d to %q", code, to)
	}
	if code, _ := status(down, "GET", "/query?query={__typename}"); code != 503 {
		t.Errorf("query while the sessions cannot be read: %d", code)
	}
	t.Setenv("SESSION_ENC_KEY", "short")
	defer func() {
		if err := recover(); !strings.Contains(fmt.Sprint(err), "openssl rand -base64 32") {
			t.Errorf("a bad key: %v", err)
		}
	}()
	New(down)
}

func TestSchemaHasTheSessions(t *testing.T) {
	schema, err := os.ReadFile("../../datastore/schema.sql")
	if err != nil || !strings.Contains(string(schema), session.Schema) {
		t.Errorf("schema.sql differs from session.Schema (%v)", err)
	}
}

func TestLoginToLogout(t *testing.T) {
	dsn := os.Getenv("IX_TEST_DSN")
	if dsn == "" {
		t.Skip("IX_TEST_DSN is not set")
	}
	db := openDB(t, dsn)
	if _, err := db.Exec("DROP TABLE IF EXISTS auth_sessions;" + session.Schema); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	app := "http://" + srv.Listener.Addr().String()
	setLogin(t, app)
	srv.Config.Handler = New(db).handler
	srv.Start()
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	send := func(method, path, body string, header ...string) (int, map[string]any) {
		t.Helper()
		r, _ := http.NewRequest(method, app+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		res, err := browser.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var answer map[string]any
		_ = json.NewDecoder(res.Body).Decode(&answer)
		return res.StatusCode, answer
	}
	check := func(what string, got, want int) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %d, want %d", what, got, want)
		}
	}

	code, _ := send("GET", "/auth/session", "")
	check("session before the login", code, 401)
	code, _ = send("GET", "/auth/login?return_to=/health", "")
	check("login", code, 200)
	code, who := send("GET", "/auth/session", "")
	check("session", code, 200)
	data, _ := who["data"].(map[string]any)
	if who["subject"] != "ada" || data["email"] != "ada@example.com" || data["name"] != "Ada Lovelace" {
		t.Fatalf("session: %v", who)
	}
	csrf, _ := who["csrf_token"].(string)

	const query, mutation = "{\"query\":\"{__typename}\"}", "{\"query\":\"mutation{__typename}\"}"
	code, _ = send("POST", "/query", mutation)
	check("mutation with the cookie only", code, 403)
	code, _ = send("POST", "/query", mutation, session.CSRFHeader, csrf, "Origin", "https://evil.example")
	check("mutation from another site", code, 403)
	code, answer := send("POST", "/query", mutation, session.CSRFHeader, csrf, "Origin", app)
	check("mutation", code, 200)
	if data, _ := answer["data"].(map[string]any); data["__typename"] != "Mutation" {
		t.Errorf("mutation: %v", answer)
	}
	if _, answer = send("GET", "/query?query=mutation{__typename}", ""); answer["data"] != nil {
		t.Errorf("mutation with GET: %v", answer)
	}
	code, _ = send("POST", "/query", query, "Authorization", "Bearer x")
	check("bearer token without the header", code, 200)
	socket := []string{
		"Connection", "Upgrade", "Upgrade", "websocket", "Sec-WebSocket-Version", "13",
		"Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==", "Origin",
	}
	code, _ = send("GET", "/query", "", append(socket, "https://evil.example")...)
	check("socket from another site", code, 403)

	code, answer = send("POST", "/auth/logout", "", session.CSRFHeader, csrf, "Origin", app)
	check("logout", code, 200)
	if to, _ := answer["redirect"].(string); !strings.Contains(to, "/end?client_id="+oidctest.ClientID) {
		t.Errorf("logout: %v", answer)
	}
	code, _ = send("GET", "/auth/session", "")
	check("session after the logout", code, 401)
}
`

// The audit log names the caller of a request behind OptionalAuthMiddleware.
const optionalAuthTest = `package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	runtimeauth "github.com/appsome/ix/runtime/auth"
	runtimeauthz "github.com/appsome/ix/runtime/authz"
)

type subjects []string

func (s *subjects) CreateAuditLog(_ context.Context, e runtimeauthz.AuditLogEntry) error {
	*s = append(*s, e.Subject)
	return nil
}

func TestOptionalAuthMiddlewareNamesCaller(t *testing.T) {
	var log subjects
	svc, err := runtimeauthz.NewInMemoryServiceForTesting(runtimeauthz.WithAuditor(&log))
	if err != nil {
		t.Fatal(err)
	}
	ts := runtimeauth.NewTokenService("test-secret")
	token, _, err := ts.IssueAccessToken(Claims{UserID: 7, Email: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	h := OptionalAuthMiddleware(ts)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := svc.AddGroupingPolicy(r.Context(), runtimeauthz.GroupingRow{User: "bob", Role: "editor", Domain: "org-1"}); err != nil {
			t.Error(err)
		}
	}))
	r := httptest.NewRequest("POST", "/query", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(httptest.NewRecorder(), r)
	if len(log) != 1 || log[0] != "user:7" {
		t.Errorf("audit subjects = %q, want user:7", log)
	}
}
`

// A role in a tenant is in the table in one form only, and remove leaves none.
const adminRoleTest = `package main

import (
	"context"
	"strings"
	"testing"

	runtimeauthz "github.com/appsome/ix/runtime/authz"
)

func TestRole(t *testing.T) {
	for _, tc := range []struct{ tree, cmds, want string }{
		{"true", "assign org-1", "org-1"},
		{"true", "assign org-1 --exact", "org-1!"},
		{"true", "assign org-1!", "org-1!"},
		{"true", "assign org-1, assign org-1 --exact", "org-1!"},
		{"true", "assign org-1 --exact, assign org-1", "org-1"},
		{"true", "assign org-1 --exact, remove org-1", ""},
		{"true", "assign org-1 --exact, remove org-1!", ""},
		{"true", "assign org-1, assign org-2 --exact, remove org-1", "org-2!"},
		{"true", "assign *", "*"},
		{"true", "assign *, remove *", ""},
		{"true", "assign * --exact", "error"},
		{"true", "assign *, remove *!", "* error"},
		{"", "assign org-1, assign org-1 --exact", "org-1 error"},
		{"", "assign org-1, remove org-1", ""},
	} {
		t.Setenv("AUTHZ_TREE", tc.tree)
		svc, err := runtimeauthz.NewInMemoryServiceForTesting()
		if err != nil {
			t.Fatal(err)
		}
		failed := ""
		for _, cmd := range strings.Split(tc.cmds, ", ") {
			f := strings.Fields(cmd)
			if err := roleCmd(context.Background(), svc, append([]string{f[0], "--user", "u", "--role", "r", "--dom"}, f[1:]...)); err != nil {
				failed = "error"
			}
		}
		rows, err := svc.ListGroupingPolicies()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, string(r.Domain))
		}
		if failed != "" {
			got = append(got, failed)
		}
		if got := strings.Join(got, " "); got != tc.want {
			t.Errorf("AUTHZ_TREE=%q %s: %q, want %q", tc.tree, tc.cmds, got, tc.want)
		}
	}
}
`

const authzTreeTest = `package authz

import (
	"context"
	"testing"

	runtimeauthz "github.com/appsome/ix/runtime/authz"
)

func TestTree(t *testing.T) {
	ctx := context.Background()
	if err := Tree.Replace(map[string]string{"child": "parent"}); err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		t.Setenv("AUTHZ_TREE", value)
		opts, err := Options()
		if err != nil {
			t.Fatal(err)
		}
		s, err := runtimeauthz.NewInMemoryServiceForTesting(opts...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddPolicy(ctx, runtimeauthz.PolicyRow{Subject: "editor", Domain: "*", Resource: "/x", Action: "GET"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddGroupingPolicy(ctx, runtimeauthz.GroupingRow{User: "alice", Role: "editor", Domain: "parent"}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Enforce(ctx, "alice", "child", "/x", "GET"); err != nil || got != want {
			t.Errorf("AUTHZ_TREE=%q: %v, %v", value, got, err)
		}
	}
	t.Setenv("AUTHZ_TREE", "maybe")
	if _, err := Options(); err == nil {
		t.Error("a bad AUTHZ_TREE is accepted")
	}
}
`

func isNetworkErr(out string) bool {
	for _, sig := range []string{
		"connection reset", "no such host", "i/o timeout",
		"dial tcp", "TLS handshake", "network is unreachable",
		"could not connect", "proxyconnect",
	} {
		if strings.Contains(out, sig) {
			return true
		}
	}
	return false
}

// chartDir finds the single generated Helm chart under charts/.
func chartDir(t *testing.T, root string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "charts"))
	if err != nil {
		t.Fatalf("read charts/: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(root, "charts", e.Name())
		}
	}
	t.Fatal("no chart directory under charts/")
	return ""
}

// globGenerated walks the project tree and returns files with the given
// extension, excluding the .ix baseline (those are byte-identical copies).
func globGenerated(t *testing.T, root, ext string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".ix" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ext) {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func rel(root, p string) string {
	r, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return r
}
