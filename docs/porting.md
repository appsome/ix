# Adopting ix in an existing app

ix slots into any existing Go + schema-first project. You don't need a big-bang
rewrite. Work through the steps below in order. Each one ships on its own, so you
can stop after any step and still have a working app.

## 1. Adopt the runtime module (lowest risk, most payoff)

Replace your hand-rolled infrastructure with the imported, versioned runtime:

```sh
go get github.com/appsome/ix/runtime@latest
```

Map your existing packages to their runtime equivalents, then delete the
originals:

| Your hand-rolled package (typical location) | runtime package |
|---------------------------------------------|-----------------|
| `internal/<x>/util` (env, null helpers) | `runtime/util` |
| `internal/.../metric` | `runtime/metric` |
| `internal/.../pubsub` | `runtime/pubsub` |
| JWT / claims handling | `runtime/auth` |
| Casbin service | `runtime/authz` |
| auth/authz middleware | `runtime/middleware` |

The runtime's API differs from a typical hand-rolled version in a few deliberate
ways (see DESIGN §11). The Casbin model is passed via `authz.WithModel`,
`authz.Auditor` returns `error`, and domain resolution lives in
`runtime/middleware`. Keep your own `model.conf` / `seed_policy.csv` and pass
them in.

## 2. Bring the codegen pipeline under ix

Adopt the manifest so `ix generate` / `ix migrate` drive your existing
`schema.sql → atlas → sqlc → gqlgen` flow. Your configs then become upgradeable:

```sh
ix init --module github.com/acme/widgets .   # writes ix.yaml + ix.lock in place
```

Then reconcile: point `ix.yaml` `paths:` at your existing locations, and let
`ix add core-schema graphql-server` reconcile the configs. Existing files are
left untouched, so review the diffs and adopt selectively. From here `ix diff` /
`ix upgrade` keep your sqlc/gqlgen/atlas wiring current.

## 3. Move per-entity code to the generator's shape

New entities go through `ix add entity --name <thing>`. Existing ones can stay
as they are. The generator's layout (queries + repository + graphqls, resolver
stubs from gqlgen) matches the conventional schema-first layout, so generated and
hand-written entities coexist.

## 4. Vendor infra + frontend

Run `ix add docker compose helm ci-github ci-gitlab` and, for a fresh admin,
`ix add admin-svelte`. Your bespoke charts and CI can be retired once the
vendored equivalents are tuned to your setup.

## 5. Make the service tenant-aware

For a service that many customers share. After this step a request sees the rows
of its own orgs and no others, and a platform can put, suspend and remove the
tenants. The rules are in the README of the
[`tenancy` block](../registry/blocks/tenancy/README.md).

1. **Callers with an org.** The orgs a request may see come from its principal.
   Put the routes behind `middleware.Authenticate` (see
   [From `Claims` to `Principal`](migrating.md#from-claims-to-principal)) and see
   that the tokens name an org: the UUID of the tenant. For one of your own tokens
   that is its `PartyID`.
2. **The tenants.** `ix add tenancy`, `ix migrate new tenants`, `ix generate`. A
   platform puts the tenants through the control plane. A service without a
   platform calls `tenantStore.Put` itself, from a command or a seed.
3. **New entities** come from `ix add entity --name invoice --tenant`.
4. **Existing entities**, table by table and by hand:
   1. Add `org_id uuid REFERENCES tenants (org_id)` without `NOT NULL`, and
      migrate.
   2. Backfill: give every row the org it belongs to. Only you know which one that
      is. A service that had one customer puts that tenant and gives it all rows.
   3. Make the column `NOT NULL`, add an index on `(org_id, id)`, and migrate.
   4. Add `org_id = ANY(sqlc.arg('org_ids')::text[]::uuid[])` to every query that
      reads or changes a row (the `::text[]` makes the parameter a `[]string`, as
      `OrgIDs` is), and let the repository fill it in from `tenantStore.Scope()`:
      `OrgIDs` for a read, `TargetOrg` for a write. A generated `--tenant` entity
      shows the shape.

   Nothing checks that you found every query, and a query without the filter
   shows the rows of every tenant. Test each one with two tenants.
5. **Roles over the tree**, if tenants have tenants below them: `AUTHZ_TREE=true`,
   with `tenantStore.Parents` as the tree. See
   [Roles over a tree of tenants](migrating.md#roles-over-a-tree-of-tenants).

What such a service usually adds next: the `outbox` block, for events that other
services can rely on, and the `audit` block, for who changed what.

## Domain code stays put

Your domain code, whatever it is, is not part of ix. ix owns only the reusable
spine: runtime, codegen wiring, infra, and frontend scaffolding. Adopting ix
means swapping that spine for the shared one. It does not mean moving your domain
logic anywhere.
