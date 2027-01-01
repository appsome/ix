# ix — Design

> A full-stack, schema-first scaffolding framework. You own the code; `ix` keeps
> it upgradeable.

This document is the shape the implementation follows: the contracts (manifest
format, block layout, CLI commands, upgrade algorithm) and the reasoning behind
them.

---

## 1. Vision

`ix` scaffolds new projects with a consistent spine:

```
desired SQL schema  ──▶  Atlas (versioned up/down migrations)
        │
        └──▶ sqlc (Go db bindings)  ─┐
                                     ├──▶ gqlgen (GraphQL server)  ──▶ chi HTTP
        schema-derived types  ───────┘                                  │
                                                                        ▼
                              Houdini codegen ──▶ SvelteKit + shadcn-svelte admin
```

The developer edits one source of truth (`schema.sql` plus `queries/*.sql` and
`*.graphqls`) and the toolchain regenerates everything downstream. `ix` owns the
*wiring* of that pipeline (configs, scripts, Makefile targets, CI, Docker, Helm)
and a library of *building blocks* (auth, authz, pubsub, metrics, admin CRUD)
you can drop in.

### Non-goals

- `ix` is **not** a runtime web framework you hand control to. Generated apps
  are plain Go (chi + gqlgen) and plain SvelteKit. `ix` assembles and upgrades
  them; it does not sit in the request path.
- `ix` does **not** carry any business domain. Your domain code is yours; `ix`
  owns only the reusable spine underneath it.

---

## 2. The hybrid distribution model

The single most important decision: **what is imported vs. what is vendored.**

| Layer | Distribution | Upgrade path | Why |
|-------|-------------|--------------|-----|
| **Runtime libraries** (`ix/runtime/...`: auth, authz, middleware, pubsub, jobs, events, tenancy, audit, oidc, session, natsx, metric, util) | Versioned Go **module** you `import` | `go get -u github.com/appsome/ix/runtime@latest` | Stable, well-tested logic with a clean API. Idiomatic Go upgrade. No merge pain. |
| **Codegen wiring** (`schema.sql`, `sqlc.yaml`, `atlas.hcl`, `gqlgen.yml`, `scripts/`) | **Vendored** into your repo | `ix upgrade` (3-way merge) | You constantly edit these; they must live in your tree. |
| **Generated/owned glue** (chi server bootstrap, resolver helpers, entity CRUD) | **Vendored** | `ix upgrade` | You customize per project; ownership matters (shadcn philosophy). |
| **Infra** (Makefile, Dockerfiles, docker-compose, Helm charts, GitHub/GitLab CI) | **Vendored** | `ix upgrade` | Project-specific values; you tune them. |
| **Frontend** (SvelteKit app, shadcn-svelte components, Houdini config, generated pages) | **Vendored** | `ix upgrade` | shadcn-svelte's own model — components live in your repo. |

This mirrors why shadcn vendors UI (you restyle it) but you'd never vendor
`react` itself. Our `runtime` is "react"; everything else is "your components."

```
          imported, versioned                vendored, owned
        ┌─────────────────────┐         ┌──────────────────────────┐
your    │  github.com/appsome/ │  go get │  internal/authz/*.conf   │ ix upgrade
project │  ix/runtime/authz    │◀────────│  sqlc.yaml, atlas.hcl    │◀───────────
        │  ix/runtime/pubsub   │         │  charts/, .github/, ...  │
        └─────────────────────┘         │  web/ (SvelteKit)        │
                                         └──────────────────────────┘
```

---

## 3. Repository layout (this repo)

```
ix/
├── cmd/ix/                     # the `ix` CLI entrypoint
├── internal/
│   ├── cli/                    # command implementations (init/add/upgrade/generate/...)
│   └── registry/               # block discovery, manifest/lock parsing, merge engine
├── runtime/                    # SEPARATE Go module: github.com/appsome/ix/runtime
│   ├── go.mod                  #   imported by generated projects
│   ├── authz/                  #   Casbin RBAC-with-domains + psql watcher
│   ├── auth/                   #   principals, verifiers, signer and key sets; the project's own JWT
│   ├── middleware/             #   chi middleware: authenticate, permissions, Casbin, the tenant of a request
│   ├── oidc/                   #   sign-in with an OpenID provider, for the admin with a session
│   ├── session/                #   server-side sessions in memory or Postgres
│   ├── natsx/                  #   NATS connection + natstest, a server for tests
│   ├── events/                 #   domain events: envelope, outbox relay, durable consumers
│   ├── tenancy/                #   tenants of a platform: rules of a tenant, orgs a request may see, control plane
│   ├── audit/                  #   audit entries: who changed what, filled from the request
│   ├── pubsub/                 #   in-proc broker + Postgres NOTIFY, Redis and NATS drivers
│   ├── jobs/                   #   background jobs on asynq (Redis) or NATS JetStream
│   ├── metric/                 #   Prometheus helpers + error registry
│   └── util/                   #   env, sql null helpers, parse, rand, password
├── registry/                   # vendorable blocks (shadcn-style registry)
│   ├── registry.json           #   index of all blocks + versions
│   └── blocks/<name>/
│       ├── block.yaml          #     block metadata (files, deps, vars, hooks)
│       └── templates/          #     Go-template'd files materialized into projects
├── templates/project/          # base scaffold materialized by `ix init`
├── examples/                   # end-to-end reference app (examples/reference)
└── docs/                       # this design + per-area docs
```

The `runtime/` submodule has its own `go.mod` so it versions and releases
independently of the CLI. The CLI embeds the `registry/` tree at build time
(`go:embed`) so a given `ix` binary is a self-contained snapshot of all blocks.

---

## 4. The `ix` CLI

```
ix init [dir]            Scaffold a new project (interactive or --config ix.yaml)
ix add <block>...        Vendor one or more blocks into the project
ix list [--installed]    List available / installed blocks
ix generate [pipeline]   Run the codegen pipeline (atlas|sqlc|gqlgen|houdini|all)
ix migrate new <name>    atlas migrate diff <name> --env local
ix upgrade [block...]    Re-render blocks at the new version, 3-way merge into tree
ix diff [block...]       Show what an upgrade would change, without writing
ix doctor                Verify toolchain (atlas, sqlc, gqlgen, node, ...) + drift
ix version               CLI + embedded registry version
```

`generate`, `migrate`, and `doctor` are thin, opinionated wrappers around the
tools the project already vendors — they read `ix.yaml` for paths so they work
regardless of where the user put things.

---

## 5. Project manifest & lockfile

Two committed files at the project root define the `ix`-managed surface.

### `ix.yaml` — project configuration (human-edited)

```yaml
version: 1
module: gitlab.com/acme/widgets        # Go module path of the generated project
database:
  engine: postgresql
  postgis: true                        # toggles the PostGIS extension + geom override
paths:
  schema: internal/datastore/schema.sql
  queries: internal/datastore/queries
  migrations: migrations
  graphql_schema: internal/api/schema
  web: web                             # SvelteKit app root
frontend:
  framework: sveltekit
  ui: shadcn-svelte
  graphql: houdini
  auth: session                        # admin sign-in: bearer (default) or session (oidc-bff)
blocks:                                # installed blocks (managed by `ix add`)
  - name: core-schema
  - name: graphql-server
  - name: authz
  - name: docker
  - name: helm
  - name: ci-github
  - name: admin-svelte
runtime: github.com/appsome/ix/runtime  # import path of the runtime module
```

### `ix.lock` — resolved state (tool-managed, committed)

```yaml
version: 1
cli_version: 0.3.1
registry_version: 0.3.1
blocks:
  authz:
    version: 0.2.0
    runtime: { module: github.com/appsome/ix/runtime, version: v0.2.0 }
    files:
      internal/authz/model.conf:    { hash: sha256:ab12…, managed: true }
      internal/authz/seed_policy.csv:{ hash: sha256:cd34…, managed: false } # user-owned after first render
```

`hash` is the SHA-256 of the **last pristine render** of that file. It is the
baseline for 3-way merge (see §7). `managed: false` files are rendered once on
`add` and never touched again by `upgrade` (e.g. seed data).

---

## 6. What a block is

A block is a unit you `ix add`. Its `block.yaml`:

```yaml
name: authz
version: 0.2.0
category: runtime-glue            # runtime-glue | codegen | infra | frontend | generator
summary: Casbin RBAC-with-domains authorization, wired into chi + gqlgen.
requires:                         # other blocks that must be present
  - core-schema
runtime:                          # versioned module dependency added to go.mod
  module: github.com/appsome/ix/runtime
  version: v0.2.0
  packages: [authz, middleware]
vars:                             # resolved from ix.yaml or prompted; usable in templates
  - { name: Module, from: module }
files:                            # rendered with text/template; dest is project-relative
  - { src: model.conf.tmpl,        dest: internal/authz/model.conf }
  - { src: seed_policy.csv.tmpl,   dest: internal/authz/seed_policy.csv, managed: false }
  - { src: wire.go.tmpl,           dest: internal/api/authz_wire.go }
  - { src: migration.sql.tmpl,     dest: "migrations/{{.Timestamp}}_casbin_rule.sql", once: true }
patches:                          # structured edits to files owned by other blocks
  - file: cmd/api/main.go
    anchor: "// ix:wire-services"
    insert: "authzService, _ := authz.NewServiceWithWatcher(ctx, db, connStr, channel)"
hooks:
  post_add:   ["go mod tidy"]
  post_upgrade: ["ix generate sqlc"]
```

Key ideas:

- **`files`** are Go-templated and copied to `dest`. `managed: false` ⇒ render
  once, then leave alone. `once: true` ⇒ skip if `dest` already exists.
- **`patches`** let a block inject into files another block owns, via named
  **anchors** (`// ix:wire-services` comments the base scaffold ships). Anchors
  are stable insertion points — no fragile line numbers. An upgrade re-applies
  patches idempotently: it skips a file that has the inserted text, the imports of
  the patch, or the text the patch names as `present`.
- **`runtime`** declares the versioned module dep, keeping the hybrid split
  explicit and machine-checkable.

---

## 7. The upgrade algorithm (3-way merge)

The hard problem in any vendoring tool: the user edited the vendored file, and
upstream changed it too. `ix` solves it with a stored baseline + diff3.

For each `managed: true` file in a block being upgraded:

```
BASE    = last pristine render (recoverable: re-render the OLD block version)
THEIRS  = current file on disk (user's edits)
OURS    = new pristine render (NEW block version)

merged, conflicts = diff3(OURS, BASE, THEIRS)
write merged → dest
record sha256(OURS) → ix.lock
```

How `ix` gets `BASE` without storing it: each `ix` binary embeds the registry
at its build version, and `ix.lock` records the block version that produced the
current file. On `ix upgrade`, the CLI:

1. Reads the old block version from `ix.lock`.
2. Fetches that old version's templates from the embedded **history** (the
   registry ships prior template versions under `registry/blocks/<name>/.history/<ver>/`)
   *or*, if absent, falls back to a `.ix/baseline/` directory committed in the
   project (pristine copies written on every `add`/`upgrade`).
3. Re-renders BASE with the project's current vars, computes the 3-way merge.

**Decision: ship `.ix/baseline/` as the source of truth.** It is simplest and
fully self-contained — no need to embed template history in every binary. The
directory is committed, gitignored from editors, and never hand-edited. Trade-
off: a little repo weight; in exchange, `ix upgrade` works offline and is
deterministic regardless of which CLI version you upgrade from.

Conflicts are written with standard `<<<<<<< / ======= / >>>>>>>` markers and
listed in the `ix upgrade` summary so they're resolved like any merge.

Runtime-module upgrades are orthogonal and trivial:
`go get -u github.com/appsome/ix/runtime@<ver>` — `ix upgrade` runs it when a
block's `runtime.version` advances.

---

## 8. Block catalogue

| Block | Category | What it gives you |
|-------|----------|-------------------|
| `core-schema` | codegen | The pipeline spine: `schema.sql`, `sqlc.yaml`, `atlas.hcl`, generate/migrate scripts. PostGIS optional. |
| `graphql-server` | codegen | chi server + gqlgen scaffold + connection/filter/pagination helpers. |
| `entity` (generator) | generator | `ix add entity --name foo` scaffolds a full vertical slice (queries + repository + graphqls + resolver, optionally frontend). With `--tenant` the rows belong to a tenant, and every query stays within the orgs of the request. |
| `authz` | runtime-glue | Casbin model + seed + watcher wiring; logic in `runtime/authz`. |
| `auth-jwt` | runtime-glue | JWT issue/validate + claims; logic in `runtime/auth`. |
| `oidc-bff` | runtime-glue | Sign-in with an OpenID Connect provider, server-side sessions, CSRF protection; logic in `runtime/oidc` and `runtime/session`. |
| `pubsub` | runtime-glue | in-proc, Postgres NOTIFY, Redis or NATS broker; logic in `runtime/pubsub`. |
| `metrics` | runtime-glue | Prometheus endpoint + error registry; logic in `runtime/metric`. |
| `jobs` | runtime-glue | Background task queue on Redis (Asynq) or NATS JetStream + worker binary; logic in `runtime/jobs`. |
| `outbox` | runtime-glue | Domain events written in the caller's transaction, relayed to NATS JetStream in order, consumed once; logic in `runtime/events`. |
| `tenancy` | runtime-glue | Tenants pushed by a platform, the tree of orgs, the orgs a request may see and may change, checks of entitlements, and the control plane that the platform manages them with, on a port of its own; logic in `runtime/tenancy`. |
| `audit` | runtime-glue | Who changed what, recorded in the caller's transaction and listed by org, actor and entity; a partition for each month, dropped by age; changes of the policies recorded through `authz.Auditor`; logic in `runtime/audit`. |
| `jobs-admin` | frontend | Optional dashboard to monitor/manage background jobs. |
| `admin-cli` | infra | user/role/policy management CLI. |
| `docker` | infra | multi-service Dockerfiles + air hot-reload. |
| `compose` | infra | docker-compose: postgres(+postgis), redis, optional nats, services, migrations. |
| `helm` | infra | Helm chart: api Deployment/Service/Ingress/HPA + migrations hook + optional jobs-worker Deployment + optional control-plane Service and NetworkPolicy. |
| `ci-github` | infra | GitHub Actions: lint/test/build. |
| `ci-gitlab` | infra | GitLab CI: lint/test/build + pre-commit. |
| `admin-svelte` | frontend | SvelteKit + shadcn-svelte + Houdini admin shell with generated CRUD. |

Runtime-glue blocks split in two: the reusable logic is a package under
`runtime/` (imported); the *wiring* (embeds, config, registration in `main.go`)
is vendored by the block.

### Multi-tenant services

Several blocks together make a service that many customers share, and that a
platform manages. Each one works without the others; this is how they meet in
one request:

```
 token: sub, org, org_scope, perms
        │
        ▼
 middleware.Authenticate ──▶ auth.Principal in the context
        │
        ├─ may the caller do this?    RequirePerm (the token), RequireAuthzPrincipal (Casbin)
        │
        ├─ on which orgs?             tenancy.Scoper: OrgIDs for a read,
        │                             TargetOrg for a write; out of scope is "not found"
        │
        ├─ may the tenant change?     only an active tenant changes data
        │                             (suspended, cancelled, purging: ErrTenantSuspended)
        │
        ├─ does its plan allow it?    tenancy.Enforcer: RequireFeature, CheckLimit
        │
        ▼
 one transaction:  the rows (org_id = ANY(org_ids))
                   + an event in the outbox ──▶ relay ──▶ NATS JetStream ──▶ consumers
                   + an entry in the audit log

 platform ──▶ control plane (/_control/v1, a port of its own, tokens of services only):
              put, suspend, resume, cancel and purge tenants; entitlements; inventory;
              usage; replay of events; transfer of a resource
```

- **Who is calling** is a `Principal`, whatever signed the token: the project's
  own `TokenService`, an issuer with a key set, or the session of `oidc-bff`.
- **The scope is not a permission.** The scope says which orgs a request reaches;
  a permission or a Casbin role says what it may do there. A service checks both.
- **The platform is the source of truth for tenants.** The service mirrors them
  (`tenancy` block) and never invents one. What the platform must know about the
  service, it reads from the manifest of the control plane.
- **Events and audit entries are written in the transaction of the change**, so
  neither exists without the change, and the change does not exist without them.

[porting.md](porting.md#5-make-the-service-tenant-aware) has the steps for a
service that exists.

---

## 9. Frontend architecture (`admin-svelte`)

The admin frontend is SvelteKit + shadcn-svelte.

```
web/
├── src/client.ts                # Houdini client + the auth of the mode (see below)
├── src/lib/ix/                  # thin shared lib (vendored, owned)
│   ├── DataTable.svelte         #   sortable table primitive
│   ├── auth.ts                  #   login, token store, tenant switcher state
│   └── utils.ts                 #   class helpers (shadcn-svelte style)
├── src/routes/(admin)/<entity>/ # generated per-entity: +page (list) + +page.gql,
│                                #   [id]/ (show/edit + mutations), new/ (create)
└── houdini.config.js            # points at the gqlgen /query endpoint
```

- **Houdini** chosen for GraphQL: native SvelteKit `load` integration, reactive
  stores, normalized cache, subscriptions (maps onto the existing gqlgen
  `Subscription` topics from `runtime/pubsub`).
- **Generation**: `ix add entity --name foo --frontend` emits list/show-edit/
  create routes + Houdini `+page.gql` documents matching the entity's generated
  GraphQL schema; `ix generate houdini` then produces the typed client.
  Generated pages are plain Svelte you own; the shared `lib/ix` keeps the
  boilerplate down without putting a runtime abstraction in the request path.
- Auth has two modes, chosen by `frontend.auth` in `ix.yaml`: `bearer`, a JWT in
  an `Authorization: Bearer` header with an optional `X-Tenant` for admins scoping
  to a Casbin domain, and `session`, the cookie of the `oidc-bff` block, where the
  browser holds no token. [frontend.md](frontend.md#auth) has both flows.

---

## 10. Versioning & release

- `runtime/` is tagged `runtime/vMAJOR.MINOR.PATCH` (Go submodule tag convention).
- The CLI + registry release together as `vMAJOR.MINOR.PATCH`; `ix version`
  reports both and the embedded registry version.
- Blocks carry independent `version:` in `block.yaml`; `registry.json` is the
  index. `ix upgrade` is per-block, so a project upgrades `helm` without touching
  `authz`.
- Compatibility: a block declares the minimum `runtime` version it needs; `ix
  doctor` flags a project whose imported `runtime` is older than an installed
  block requires.

### Release checklist when `runtime/` changes

The runtime is a published Go module that generated projects `import` and pin
by version (block manifests set `runtime: version: vX.Y.Z`, which lands in the
project's `go.mod`). **A runtime change that isn't tagged is invisible to every
downstream project**: they keep resolving the old tag, and a local checkout
silently drifts from what CI fetches. So whenever you touch `runtime/`:

1. **Tag it.** Add a section to `runtime/CHANGELOG.md`, then cut `runtime/vX.Y.Z`
   for the new runtime tree (semver: patch for fixes, minor for additive API, major
   for breaking). This is separate from the CLI/registry version; the runtime
   versions on its own cadence.
2. **Bump the block pins.** Update `runtime: version:` in every `block.yaml`
   that imports the changed package(s) (e.g. `auth-jwt`, `authz`, `metrics`,
   `pubsub`) to the new tag, and bump those blocks' own `version:`.
3. **Bump + tag the registry/CLI** (`registry.json` `version`, then the repo's
   `vX.Y.Z` tag) so a rebuilt `ix` embeds the updated manifests.
4. **Rebuild `ix`** (`go build ./cmd/ix`) so the embedded registry reflects the
   new pins before you `ix add`/`ix upgrade` anywhere.
5. In existing projects, `go get -u github.com/appsome/ix/runtime@latest` (or the
   pinned tag) adopts the new runtime; `ix upgrade <block>` re-renders glue.

Skipping step 1 is the common trap: the registry can advance (new blocks) while
`runtime/` stays on an old tag, which is fine *only* if the runtime tree truly
did not change. If it did, downstream projects can never `go get -u` to the fix.

### A release, worked through

A larger change goes out in steps, and each step is a release of its own. The
runtime versions `v0.6.0` to `v0.11.0` are planned like this; a version is out
once its tag `runtime/vX.Y.Z` exists:

| Step | Runtime | What it carried |
|---|---|---|
| A | `v0.6.0` | principals, tokens between services, roles over a tree |
| B | `v0.7.0` | NATS: a connection, a pubsub broker, jobs on JetStream |
| C | `v0.8.0` to `v0.11.0` | sessions and sign-in, domain events, tenants and the control plane, the audit log |

For every step, in this order:

1. Merge the pull requests of the step. Each has its section of
   `runtime/CHANGELOG.md` already, and its blocks pin the version that is about to
   be tagged.
2. Check the projects that use ix against the candidate before it has a tag: in a
   scratch copy of each, `go mod edit -replace` the runtime by an export of the
   candidate, then build, vet and test, and run `ix upgrade` for the blocks the
   project has. Compare with the same run without the replace, so that a failure
   that was there before is not blamed on the candidate. A project that built
   before and does not build now stops the release.
3. Compare the exported API with the previous tag
   (`apidiff`, golang.org/x/exp/cmd/apidiff). A minor version has no incompatible
   change; one that cannot be avoided is in the changelog under **Changed**, with
   what a project has to do, and in [migrating.md](migrating.md).
4. Tag the runtime, then the CLI, as in the checklist above.

Between the merge and the tag, a block on `main` pins a runtime version that
`go get` cannot find yet. Tag soon after the merge, or keep the pin and the
runtime change in one pull request that is tagged the same day.

---

## 11. Status

The framework is built and verified end-to-end. The runtime module
(`util`, `metric`, `natsx`, `pubsub`, `jobs`, `events`, `auth`, `authz`, `middleware`,
`oidc`, `session`, `tenancy`, `audit`) builds and passes its tests without a service
to start: a NATS server runs inside the tests, and the tests that need Postgres are
skipped without `IX_TEST_DSN`. The CLI does `init`, `add`, `list`, `generate`,
`migrate`, `diff`, `upgrade`, and `doctor`, with the 3-way merge engine driving
in-place block upgrades against the committed `.ix/baseline/`. The block catalogue in §8 is
fully addable, and a runnable [reference example](../examples/reference) ties the
pipeline together (`schema.sql` → sqlc → a chi server consuming the runtime,
behind JWT + Casbin-gated routes).

A few design choices worth keeping in mind:

- The runtime's API takes a few things as parameters rather than hard-coding
  them: the Casbin model (`authz.WithModel`, with an embedded default),
  `authz.Auditor` returns `error` so it carries no datastore type, and domain
  resolution lives in `runtime/middleware` so `authz` has no `auth` dependency.
- `.ix/baseline/` keeps committed pristine copies of rendered files. That costs
  a little repo weight, but it makes `ix upgrade` deterministic and offline.
- `entity` scaffolds a first-draft `.graphqls` from the table for you to edit
  rather than inferring GraphQL types from the SQL schema automatically.
