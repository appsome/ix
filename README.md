# ix

A schema-first, full-stack scaffolding framework. New projects start with the
same pipeline wired up end to end:

```
schema.sql ─▶ Atlas migrations ─▶ sqlc (Go) ─▶ gqlgen (GraphQL) ─▶ chi
                                                      └─▶ Houdini ─▶ SvelteKit + shadcn-svelte
```

You **own** the generated code (shadcn-style vendoring), but `ix` keeps it
upgradeable.

## How it's distributed (hybrid model)

- **Runtime libraries** (`runtime/`: auth, authz, middleware, pubsub, jobs,
  events, tenancy, audit, session, oidc, natsx, metric, util) ship as a versioned
  Go module you `import` and upgrade with
  `go get -u github.com/appsome/ix/runtime@latest`. What each version added is in
  the [runtime changelog](runtime/CHANGELOG.md).
- **Everything else** (codegen configs, server glue, infra, Helm, CI, the
  SvelteKit admin) is **vendored** into your repo by the `ix` CLI and upgraded
  in place via 3-way merge (`ix upgrade`).

See [docs/DESIGN.md](docs/DESIGN.md) for the full design.

## Blocks

`ix list` shows them all, and [DESIGN §8](docs/DESIGN.md#8-block-catalogue) says
what each one gives you. The ones with logic in the runtime have a README with
their settings:

| Block | What it is for |
|---|---|
| [`authz`](registry/blocks/authz/README.md), [`auth-jwt`](registry/blocks/auth-jwt/README.md), [`admin-cli`](registry/blocks/admin-cli/README.md) | Casbin roles per tenant, also over a tree of tenants; the project's own tokens and login; a CLI for roles and policies |
| [`oidc-bff`](registry/blocks/oidc-bff/README.md) | sign-in with an OpenID Connect provider, a session cookie, and no token in the browser |
| [`pubsub`](registry/blocks/pubsub/README.md) | GraphQL subscriptions across processes: Postgres, Redis or NATS |
| [`jobs`](registry/blocks/jobs/README.md), [`jobs-admin`](registry/blocks/jobs-admin/README.md) | background tasks on Redis or on NATS JetStream, a worker, and a dashboard |
| [`outbox`](registry/blocks/outbox/README.md) | domain events written in the transaction of the change and published in order to NATS JetStream |
| [`tenancy`](registry/blocks/tenancy/README.md) | tenants that a platform manages, the orgs a request may see, entitlements, and the control plane |
| [`audit`](registry/blocks/audit/README.md) | who changed what, written in the transaction of the change |
| [`metrics`](registry/blocks/metrics/README.md) | a Prometheus endpoint |

NATS is optional. `jobs` on NATS needs server 2.12 or later with JetStream,
`outbox` needs JetStream, and `pubsub` works without it.

A project that already runs on ix adopts the newer parts with
[docs/migrating.md](docs/migrating.md); one that does not use ix yet starts with
[docs/porting.md](docs/porting.md).

## Layout

```
cmd/ix/        the CLI
internal/      CLI implementation + registry/manifest types
runtime/       imported Go module (own go.mod)
registry/      vendorable blocks (registry.json + blocks/<name>/)
templates/     base project scaffold for `ix init`
docs/          design + per-area docs
```

## CLI

```
ix init [dir]        scaffold a new project
ix add <block>...    vendor blocks (e.g. ix add authz, ix add entity --name product)
ix list              list available / installed blocks
ix generate          run the codegen pipeline
ix migrate new <n>   create an Atlas migration
ix upgrade [block]   re-render + 3-way merge a block at its new version
ix diff [block]      preview an upgrade
ix doctor            verify toolchain + detect drift
```

## Status

The framework works end-to-end:

- The runtime module builds, vets clean, and passes hermetic tests: no test needs
  a network, and those of NATS and of the sign-in start their own server.
- `ix init` scaffolds a runnable chi + gqlgen server, and `ix add` vendors blocks
  (rendering templates, applying anchor patches, recording `.ix/baseline/` copies
  for future merges).
- `ix add entity --name product` generates the sqlc queries, repository, GraphQL
  schema, and SvelteKit pages for an entity; `ix generate` produces the db
  bindings and resolver stubs.
- `ix diff` / `ix upgrade` apply a line-based 3-way merge of upstream block
  changes against your edits, with the usual `<<<<<<<` conflict markers.
- Infra blocks (`docker`, `compose`, `helm`, `ci-github`, `ci-gitlab`) and the
  `admin-svelte` frontend drop in with names derived from your module.

A runnable, offline-building [reference example](examples/reference) ties it
together, and [docs/porting.md](docs/porting.md) covers adopting ix in an
existing app.
