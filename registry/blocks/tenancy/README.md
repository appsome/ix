# Block: `tenancy`

A service that serves many tenants, and gets them from a platform: the platform puts
each tenant with its place in a tree of orgs, and the service shows a request the rows
of the orgs it may see. The types, the rules of a path and the scoper are imported
from `runtime/tenancy`; this block vendors the tables and the store.

Status: **available**. `ix add tenancy` vendors:

- the tables `tenants` and `tenant_hostnames` in `schema.sql`, and their queries. Run
  `ix migrate new tenants` and `ix generate` afterwards.
- `internal/tenants`: `Store` (`Put`, `Get`, `GetByHostname`, `Status`, `SetStatus`,
  `Purge`, `Purged`, `SubtreeIDs`, `InSubtree`, `Parents`) and `Scope`, which answers
  which orgs a request may see, and which of them may change data.
- the control plane: the API that the platform provisions and manages the tenants
  with, on a listener of its own (`internal/tenants/controlplane.go`, started from
  `cmd/api/main.go`), and `internal/tenants/manifest.go` and
  `internal/tenants/providers.go`, which are yours.
- the scalar `UUID` in the GraphQL schema, for the id of an org.
- `tenancy.Memo` on the GraphQL endpoint, so that a request asks for its orgs once.


## A tenant

A tenant is an org, known by the UUID the platform gave it. It has:

- a parent, or none: that is its place in the tree.
- `path`: the labels of the orgs from the root to the tenant, joined by dots. A label
  is the id of an org as 32 hex digits. The last label is the tenant, and the one
  before it is its parent. At most 32 labels, which is as deep as `authz.Tree` goes.
  The path is kept as the platform sent it with this tenant; the tree is read from
  the parents.
- `slug`: 3 to 32 lower-case letters, digits and `-`. Unique, and it never changes.
- `org_key`: optional; 4 to 8 lower-case letters and digits. Unique, and it never
  changes: a tenant made without one does not get one later.
- `status`: `active`, `suspended`, `cancelled`, `purging` or `purged`.
- `parties`, `entitlements` and `config`: JSON of the platform. Entitlements and
  config each have a version.
- hostnames: at most 20, each of one tenant. A hostname has no scheme and no path; a
  port is cut off.
- `version`: optional, the version of the whole document.

## The rules of a put

`Store.Put(ctx, orgID, in)` stores the tenant as the platform describes it, and can be
repeated:

- a new tenant is active. A put never changes the status.
- slug and org_key never change: `tenancy.ErrImmutable`.
- a tenant that is being purged, or is purged, does not come back: `tenancy.ErrGone`.
- a document with a lower `version` than the stored one changes nothing, and
  `PutResult.Stale` says so; that is no error. This is what keeps a retry, or a
  slower sender, from undoing a newer document. A platform that sends no version
  has to send the puts of one tenant in order. Once a tenant has a version, a
  document without one is older.
- path, parent, parties and hostnames are replaced. The tenants below move with their
  parent at once. Their paths are not rewritten: the platform puts each with its own.
- entitlements and config are each replaced unless the stored version is higher. An
  older one is ignored, and `PutResult` says so; that is no error. A version without
  its document is not stored.
- a slug, org_key or hostname of another tenant: `tenancy.ErrConflict`. To move a
  hostname from one tenant to another, put the tenant that gives it up first: two
  puts that swap hostnames are both a conflict.
- a document that breaks a rule of its fields: a `*tenancy.InvalidError`, which names
  the field. The character U+0000 in a string of the parties, the entitlements or the
  config is such a break: the database cannot store it. Neither can it store half of
  a surrogate pair, as is left of an emoji that was cut in two: the field is `body`
  then.

Puts of one tenant at the same time run one after the other.

## The tree

A tenant is below the parent it was put with, and so below everything that parent is
below. `Store.SubtreeIDs` and `Store.InSubtree` walk these parents, and
`Store.Parents` gives the same tree to `authz.Tree.Replace`.

- A child can arrive before its parent. Until the parent arrives, the child is below
  its parent only, and not below the orgs further up.
- A tenant that is being purged, or is purged, is in no subtree. The tenants below it
  still are.
- Two tenants that each have the other as their parent, as can happen between two
  puts that turn a tree over, are below each other until the second put arrives.
  `authz.Tree.Replace` refuses such a tree and keeps the one before.
- `InSubtree` takes the target only in the stored form of an id, lower case with
  hyphens: any other form is no tenant.

## The control plane

The platform talks to the service over the control plane: `/_control/v1` on a port
of its own, `CONTROL_ADDR`, and never on the port of the API for users. Its
OpenAPI document is in the runtime: `controlplane.Spec()` of
`runtime/tenancy/controlplane`, where the handlers are too, so a fix of the protocol
comes with an upgrade of the runtime.

| Call | What it does |
|---|---|
| `GET /manifest` | what the service offers: product, resources, permissions, events, meters, the schema of the tenant config. From `internal/tenants/manifest.go` |
| `GET /health` | `ok`, or 503 with the checks that failed; the block checks the database |
| `PUT /tenants/{orgId}` | `Store.Put`: the rules above, after the config was checked against its schema |
| `POST /tenants/{orgId}:suspend`, `:resume`, `:cancel` | `Store.SetStatus` |
| `GET /tenants/{orgId}/entitlements` | the stored entitlements, with their version as the `ETag` |

The other calls of the document (inventory, usage, export, archive, data jobs, purge,
events, transfer) are about what only your service knows. Each answers 501
`not_implemented` until you give it a provider: see "What only the service can
answer" below.

Only a service of the platform gets an answer: a token whose subject starts with
`svc:` and that has the permission `<product>.tenant.manage`. A user, or a service
without it, is 403; no token, or a bad one, is 401; while the keys of the platform
cannot be loaded, every call is 503 with `Retry-After`. Configuration:

| Variable | Default | Meaning |
|---|---|---|
| `CONTROL_ADDR` | | where it listens, such as `:9412`. Without it the control plane is not served |
| `AUTH_JWKS_URL` | | where the platform publishes the keys of its tokens. Without it the control plane is not served, and the service starts as before |
| `AUTH_ISSUER`, `AUTH_AUDIENCE` | | the issuer of the tokens, and the name of this service in them. Required with `AUTH_JWKS_URL` |
| `TENANCY_PRODUCT` | `EVENTS_PRODUCT` | the product: 2 to 16 lower-case letters and digits |

The status of a tenant: a new one is `active`. `:suspend` and `:cancel` set
`suspended` and `cancelled`, `:resume` sets `active` again. A cancelled tenant that
is suspended stays cancelled: only a resume takes a cancellation back. Asking for
the status a tenant has changes nothing. A tenant that is being purged, or is purged,
is 404 for these calls, and 409 `tenant_purged` for a put. What the status does to
the requests of the tenant is below: "A tenant that is not active".

A put is refused with 400 when its `entitlements` are not what `ParseEntitlements`
reads (`invalid_field`), or its `config` does not fit the schema of the manifest
(`invalid_config`): see "The config of a tenant".

The status calls have no version, as a tenant document has: the platform sends those
of one tenant in order, and does not send an older one again after a newer one. A
`:resume` that arrives late makes a tenant active that was cancelled after it.

A call gets 30 seconds. One that waits longer for the database, behind a lock, ends
with 500 and has written nothing. The log says why a token was refused, which the
answer does not, and which service put a tenant or asked for a status.

A burst of calls waits for connections to the database, and does not use them up:
`cmd/api/main.go` opens 25 at most, or `DB_MAX_OPEN_CONNS` (from `graphql-server`
0.3.1 on). All replicas together must stay below the `max_connections` of the
database.

With the `helm` block (0.4.0), `controlPlane.enabled` sets `CONTROL_ADDR`, and gives
the port a Service of its own, `<name>-control`, and a NetworkPolicy that lets in
only the pods of `controlPlane.allowFrom`; with an empty list nobody reaches it.
Every other port of the pods stays as open as it was, which needs Kubernetes 1.25
and a network plugin that knows `endPort`. Keep the port out of every Ingress.

## What only the service can answer

Eight calls of the control plane need code of yours. Set a provider for them in
`internal/tenants/providers.go`; the control plane checks the request, asks the
provider, and answers in the shapes of the OpenAPI document. The interfaces are in
`runtime/tenancy/controlplane`.

| Provider | Calls | What it does |
|---|---|---|
| `Inventory` | `GET /tenants/{orgId}/inventory` | a page of the resources of one type that the org itself owns, and their count |
| `Usage` | `GET /tenants/{orgId}/usage` | what the org used of a meter on one UTC day, a row for each subject |
| `DataJobs` | `POST /tenants/{orgId}:export`, `:archive`, `GET /tenants/{orgId}/jobs/{jobId}`, `DELETE /tenants/{orgId}?mode=purge` | queues an export, an archive or the purge, and reads a job. A worker of yours does the work |
| `Events` | `GET /events` | the events that the service published, after a cursor |
| `Transfers` | `POST /resources/{urn}:transfer` | moves a resource to another tenant, in one transaction |

```go
func Providers(database *sql.DB, store *Store) controlplane.Providers {
    return controlplane.Providers{
        Events:    outbox.New(database), // the outbox block is the replay
        Inventory: invoices{db.New(database)},
    }
}
```

`providers.go` is written once and is yours, so `ix upgrade tenancy` does not write
it. A project that had the block before this file does not compile after the upgrade
(`undefined: Providers`): run `ix add tenancy` once. It adds the file and changes no
other.

- **What the control plane checks first.** The tenant is there, and is not being
  purged. A type of the inventory, or of a transferred resource, is one of the
  `Resources` of the manifest, and a meter one of its `Meters`: name them in
  `manifest.go`. Limits, cursors and dates have the form of the document. An archive
  is for a cancelled tenant; a transfer goes from a tenant to an active one.
- **To refuse a request**, return a `*controlplane.Refusal` with the status, a code
  and a message: `&controlplane.Refusal{Status: 409, Code: "archive_required",
  Message: "archive the tenant first"}`. The status must be one that the document
  has for the call. `ErrInvalidCursor`, `ErrExpiredDate`, `ErrJobNotFound`,
  `ErrResourceNotFound`, `ErrUnsupportedType` and `ErrNotOffered` (501, for a
  provider that does a part of its calls) are ready. Every other error is a 500, and
  its text goes to the log alone.
- **Events** are the JSON that the relay published, byte for byte. `EVENTS_PRODUCT`
  and `TENANCY_PRODUCT` must be the same product, or the replay names another one
  than the stream. A `type` of the request is the name of a type with the product or
  without it; a name that starts with the product asks for both readings. An
  `EventLog` of your own also says where to go on from (see the interface): a page
  that is not full should move the cursor past what it has skipped.
- **Events and the inventory look at the org of the token**: they answer for that org
  and, with the org scope `subtree`, for the tenants below it. A token without an org
  gets no events, and 404 for an inventory. The other calls need the permission
  alone.
- **A purge** deletes data, and the block has no code that does: `DataJobs.Purge`
  queues a job of yours and answers with it. The control plane calls it only for a
  cancelled tenant, inside `Store.Purge`: the row of the tenant is locked meanwhile,
  so that nothing resumes it, and the tenant is `purging` when the job was taken.
  `Purge` gets the transaction that holds the lock. Queue the job in it and do not
  commit it: the job is then stored when the tenant is marked and not otherwise, and
  the purge needs one connection to the database. What you do on another connection
  is not undone when the purge fails, and must not write to the row of the tenant.
  A tenant that is being purged cannot be put, suspended or resumed, and its users cannot change data; they can
  still read what is left. **Before it deletes anything, the worker reads
  `tenantStore.Status` and stops when the tenant is not `purging`.** A queue outside
  the database is not part of the transaction: its job can be there although the
  purge failed, and the tenant may be active again by then. When your worker has
  deleted everything, it calls `tenantStore.Purged(ctx, orgID)`: the tenant is
  `purged`. Its row stays, so that a put of the org is answered with `tenant_purged`.
  Its hostnames, its org key and its parties are deleted, and its slug becomes
  `purged-<org id>`: another tenant can have the old ones. `Purge` is asked again when
  the platform repeats the call: answer with the job that is queued or running, or
  with the one that succeeded.
- An export, an archive and a purge get the subject of the caller as `RequestedBy`.
  The control plane logs who asked for them, and who transferred what.

## The config of a tenant

The settings that the platform keeps for a tenant of this service. Give their JSON
Schema in `internal/tenants/manifest.go`:

```go
ConfigSchema: json.RawMessage(`{
    "type": "object",
    "additionalProperties": false,
    "properties": {
        "retention_days": {"type": "integer", "minimum": 1, "default": 90, "title": "Days an invoice is kept"}
    }
}`),
```

The platform reads the schema from the manifest, and a put with a config that does
not fit is 400 `invalid_config`: `details` lists every setting that is wrong, `field`
and `message` repeat the first, and nothing of the document is stored. The schema
must say `"additionalProperties": false`, because a config has no settings but those
of its schema, and it does not name `version`, which every config has. Without a
schema the service has no settings, and a config is its version alone. With a schema
that breaks these rules the control plane does not start, and `main` stops with the
error.

The stored config is `Tenant.Config`, as the platform sent it: decode it into a type
of yours. A config that was stored before the schema changed is not checked again.

A tenant is found by a host name of its own with `Store.GetByHostname(ctx, r.Host)`.
It is also found when it is not active: look at its status.

## The orgs a request may see

```go
scope := tenantStore.Scope()
orgs, err := scope.OrgIDs(ctx)            // for a read
org, err := scope.TargetOrg(ctx, orgID)   // for a write; "" is the org of the caller
```

The scope comes from the principal of the request (`auth.PrincipalFrom`): its org,
and the tenants below it when its `org_scope` is `subtree`. A request without a
principal sees no org. An org out of scope is `tenancy.ErrOutOfScope`: answer it as
"not found", because for the caller that org does not exist. The scope says nothing
about permissions; check those with the `authz` block.

`Store.InSubtree` fits `middleware.ScopeChecker`, and `Store.Parents` fits
`authz.Tree.Replace`.

`tenancy.Memo` keeps the orgs of a caller for one request. A WebSocket gets none:
each of its operations asks again, so a subscription sees a tenant that was put, or
moved away, after it connected.

## A tenant that is not active

Only an active tenant changes data. One that is suspended or cancelled, or whose data
is being deleted, still reads:

- `scope.TargetOrg` returns `tenancy.ErrTenantSuspended` for such an org, after the
  check of the scope: who may not see an org does not learn its status.
- `scope.CheckWritable(ctx, orgID)` is the same check for a write that does not go
  through `TargetOrg`, such as a change of a row that exists. Call it with the org
  of the row. The repository of an entity made with `--tenant` does both.
- An org that is no tenant here may write.
- The status is that of the org the write goes to, and of no other: a tenant below a
  suspended one goes on, and a caller above a suspended tenant cannot write to it. The
  platform suspends each tenant that has to stop.
- The check reads the status from the database at every write, one lookup by the
  primary key, so a suspension holds at once in every process. A write that is on
  its way when the status changes can still land.

The text of the error starts with its code, `tenant_suspended`, and
`tenancy.ErrorCode(err)` returns the code alone: answer such a request with 403.
What you write next to a repository, such as a job or another endpoint, has to ask
`CheckWritable` itself.

## Entitlements

The entitlements of a tenant say what the platform lets it use: features that are on
or off, and limits. `tenancy.ParseEntitlements` reads the stored document, and an
`Enforcer` checks against it:

```go
enforcer := &tenancy.Enforcer{
    Tenant:  tenantStore.Get,
    Subtree: tenantStore.SubtreeIDs,
    // How much of a limit the orgs use together. Yours: one case for each limit.
    Count: func(ctx context.Context, limit string, orgs []string) (int64, error) {
        return queries.CountInvoice(ctx, orgs)
    },
}
if err := enforcer.RequireFeature(ctx, org, "exports"); err != nil { … }
if err := enforcer.CheckLimit(ctx, org, "invoices", 1); err != nil { … } // before a create
```

- `RequireFeature` is `tenancy.ErrFeatureOff` (`feature_not_enabled`) unless the
  document says `"features": {"exports": true}`. A feature is off where nothing says
  that it is on: also for an org that is no tenant.
- `CheckLimit` is a `*tenancy.LimitExceededError` (`entitlement_limit_exceeded`) when
  what exists and what is to be added are together more than a limit with
  `"enforcement": "hard"`. A soft limit refuses nothing: the platform bills what goes
  beyond it. Check before something is made, never for what exists.
- A limit with `"scope": "org"` counts the org alone. With `"scope": "subtree"` the
  org shares it with the tenants below it, or, with `pool_org_id`, with that org and
  the tenants below that one. The check reads the document of the org that the write
  goes to: for a limit that a whole tree shares, the platform puts it in the
  document of each tenant, with the `pool_org_id` of the top.
- A mistake of the platform does not stop a tenant. No entitlements and no such limit
  mean that nothing is limited. A hard limit without a value (or with `null`), a
  negative value, a `pool_org_id` that is no UUID and a document that cannot be read
  are logged and not enforced: a limit without a value is not a limit of 0. An error
  of the database is returned: make nothing then.
- The text of a `LimitExceededError` has the limit and what is used, of the whole
  pool when the limit is shared.
- The check and the write after it are two steps: requests that arrive together can
  each pass, and end above the limit. When a limit must hold exactly, let the writers
  of one pool wait for each other.

Both read the entitlements at every check, so new ones apply at once.

## An entity of a tenant

```bash
ix add entity --name invoice --tenant
```

makes the slice of an entity whose rows belong to a tenant. Add the table yourself:

```sql
CREATE TABLE invoices (
    id     bigserial PRIMARY KEY,
    org_id uuid NOT NULL REFERENCES tenants (org_id),
    name   text NOT NULL
);
CREATE INDEX invoices_org_id ON invoices (org_id, id);
```

Every query that reads or changes a row has `org_id = ANY(org_ids)`, and the
repository fills the orgs in from the scope:

```go
invoices := invoice.NewRepository(db.New(database), tenantStore.Scope())
row, err := invoices.GetInvoice(ctx, id) // sql.ErrNoRows for a row of another org
```

A row of a tenant that is not active is not made, changed or deleted:
`tenancy.ErrTenantSuspended`. A change or a delete is three queries: the row, to
learn its org, the status of its tenant, and the change.

In a transaction, give the repository the scope of the store in that transaction:

```go
tx, err := database.BeginTx(ctx, nil)
invoices := invoice.NewRepository(db.New(tx), tenantStore.WithTx(tx).Scope())
```

`tenantStore.Scope()` would ask for the status on a second connection while the
transaction holds the first. With as many such transactions as the pool has
connections, each waits for one that never comes. The same holds for an `Enforcer`
that checks in a transaction: give it `tenantStore.WithTx(tx).Get` and
`tenantStore.WithTx(tx).SubtreeIDs`, and a `Count` that reads in the transaction.

`--tenant` is for a new entity: `ix add` never writes over a file, so for an entity
that exists it stops with an error and names the files. Delete them and run it again,
or add `org_id = ANY(org_ids)` to the queries yourself.

The `orgId` of the GraphQL type is the scalar `UUID`, which `graphql-server` binds to
`uuid.UUID` from 0.3.1 on. A project made with an older one runs `ix upgrade
graphql-server` first; without it gqlgen makes a resolver for `orgId` that you would
have to write.

A query you add to the file must take `org_ids` too, and a method that changes a row
must ask `CheckWritable`: nothing checks that for you.
The pages made with `--frontend` do not show or ask for the org; a row is made in the
org of the caller.

## Limits

- `SubtreeIDs` is one query that walks the parents down, with the index on
  `parent_id`: a few milliseconds for a caller above some thousands of tenants. Without
  `tenancy.Memo` every query of a request pays that.
- The orgs of a request go to the database as an array. A caller above some tens of
  thousands of tenants needs a join on the path instead.
