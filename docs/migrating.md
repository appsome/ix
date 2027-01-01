# Migrating

How a project that already runs on ix adopts what newer versions added. Nothing
here is forced on you: a runtime upgrade alone compiles and behaves as before,
with the exceptions that the [runtime changelog](../runtime/CHANGELOG.md) lists
under **Changed**. Each section says who needs it, what to do, and what stays the
same.

The Go in this guide is compiled: it is copied from the `Example` functions of the
runtime, and a test fails when the two differ.

- [From `Claims` to `Principal`](#from-claims-to-principal)
- [`ResolveDomain` and the `X-Tenant` header](#resolvedomain-and-the-x-tenant-header)
- [Roles over a tree of tenants](#roles-over-a-tree-of-tenants)
- [Tokens between services](#tokens-between-services)
- [Pubsub on NATS](#pubsub-on-nats)
- [Jobs on NATS JetStream](#jobs-on-nats-jetstream)
- [A task after the commit, or an event in it](#a-task-after-the-commit-or-an-event-in-it)
- [The admin with a session](#the-admin-with-a-session)
- [A service with tenants](#a-service-with-tenants)

## From `Claims` to `Principal`

**Who needs this.** A service whose callers are no longer only its own users: other
services call it, or a platform signs the tokens. `auth.Claims` has a numeric user
id and a role; `auth.Principal` has a subject that is a string (`user:42`,
`svc:billing`), an org, and permissions. A service with its own users table and
passwords that nobody else calls needs nothing.

**What to do.**

1. Replace `middleware.AuthMiddleware(tokens)` with
   `middleware.Authenticate(verifier)`. With `auth.LegacyVerifier(tokens)` as the
   verifier, the tokens stay the ones you issue today:

   ```go
   whoami := func(w http.ResponseWriter, r *http.Request) {
   	p := auth.MustPrincipal(r.Context())
   	fmt.Fprintln(w, p.Subject, p.Extra["role"])
   }
   handler := middleware.Authenticate(auth.LegacyVerifier(tokens))(http.HandlerFunc(whoami))
   ```

2. In handlers, read `auth.PrincipalFrom(ctx)` where you read
   `middleware.GetClaims(r)`. The subject of one of your own tokens is
   `user:<UserID>`, the org is the `PartyID`, and the role and the email are in
   `Extra`.
3. Grant the Casbin roles again, to the subjects: behind `AuthMiddleware` the
   Casbin subject is the email, behind `Authenticate` it is `user:42`. The README
   of the [`authz` block](../registry/blocks/authz/README.md) has the table, and
   `admin-cli role assign --user user:42` does it. Do this before you change the
   middleware, or the people lose their access.

   The tenant changes too: behind `Authenticate` it is the org of the token (its
   `PartyID`) and nothing else. `RequireAuthzPrincipal` answers 403 to a token
   without a `PartyID`, also to the token of an ADMIN who acted in `*`, and 404
   to an ADMIN's `X-Tenant` for another tenant. Give those users a `PartyID`, or keep their routes on
   `AuthMiddleware`.
4. To accept the tokens of another issuer as well, chain the verifiers:
   `auth.Chain(jwks, auth.LegacyVerifier(tokens))`. See
   [Tokens between services](#tokens-between-services). Both give subjects like
   `user:42`, and Casbin does not see who signed the token: chain only an issuer
   whose `user:42` is your user 42, or that user gets the roles of yours.
5. Where a permission of the token should decide, and not a role in Casbin, gate
   the route with `middleware.RequirePerm`, or a resolver with
   `middleware.CheckPerm`:

   ```go
   gate := middleware.RequirePerm("invoice.read")
   handler := gate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "the invoices") }))
   ```

   Your own tokens have a role and no permissions, so `RequirePerm` refuses them.

**What stays the same.** `Claims`, `TokenService` and `AuthMiddleware` are not
deprecated, and a project can keep both middlewares on different routes. A token
with a `Scope`, which stands for one object, is refused by `LegacyVerifier`: code
that serves such tokens keeps `ValidateToken`. `Authenticate` reads the token from
the `Authorization` header only, not from the URL.

The [reference example](../examples/reference) has both kinds of routes side by
side.

## `ResolveDomain` and the `X-Tenant` header

**Who needs this.** A project on a runtime before `v0.6.0` that uses
`middleware.RequireAuthz` and lets callers who are not `ADMIN` send `X-Tenant`.

**What changed.** `ResolveDomain` takes the header from `ADMIN` callers only, as
its comment always said. Everyone else acts in the `PartyID` of the token. Before
`v0.6.0` the header of every caller was used, so a user could name any tenant and
Casbin was asked about that one.

**What to do.** If people of one tenant must act on another one, do not bring the
header back. Either issue them a token for that tenant, or change to principals:
`middleware.RequireAuthzPrincipal` takes `X-Tenant` from a token with the org scope
`subtree`, and only for a tenant that your `ScopeChecker` says is below the org of
the token. Every other tenant is answered with 404.

**What stays the same.** `ADMIN` callers, and callers who never sent the header.
In a handler, `middleware.DomainFrom(ctx)` is the tenant that was checked: read
and write the data of that one.

## Roles over a tree of tenants

**Who needs this.** A project whose tenants have tenants below them (a reseller
and its customers, a company and its sites), where a role granted at the top
should count below.

**What to do.**

1. Build the Casbin service with `authz.WithAncestors`, and tell it the parent of
   every tenant, at the start and after every change of the tree, in every
   replica:

   ```go
   tree := &authz.Tree{}
   // The parent of every domain: load it at the start and after every change.
   _ = tree.Replace(map[string]string{"north": "acme", "south": "acme"})

   svc, _ := authz.NewInMemoryServiceForTesting(authz.WithAncestors(tree.Ancestors))
   _, _ = svc.AddPolicy(ctx, authz.PolicyRow{Subject: "viewer", Domain: "*", Resource: "/widgets", Action: "GET"})
   _, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:1", Role: "viewer", Domain: "acme"})
   _, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:2", Role: "viewer", Domain: authz.ExactDomain("acme")})
   _, _ = svc.AddGroupingPolicy(ctx, authz.GroupingRow{User: "user:3", Role: "viewer", Domain: "north"})
   ```

   Here `user:1` may read in `acme`, `north` and `south`, `user:2` in `acme` only,
   and `user:3` in `north` only. With the `authz` block the option is the
   environment variable `AUTHZ_TREE=true`, and the tree is `authz.Tree`.
2. Before you turn it on, look at the roles granted in `*`. Without the tree they
   count for requests in the domain `*`; with it they count in every tenant.
3. A role that must not reach below is granted in `authz.ExactDomain(d)`.

**What stays the same.** Without the option nothing changes: a role counts in the
very domain it was granted in. The policy table and the watcher are the same; the
watcher does not carry the tree, which is why every replica loads it. The details
are in the README of the [`authz` block](../registry/blocks/authz/README.md).

## Tokens between services

**Who needs this.** Two services of which one calls the other, or a platform that
calls the services it manages. They should not share a secret, and a token that
leaks should be worth little.

**What to do.** The caller signs a token for each call, for the one service it
calls. The service that is called trusts the issuer and loads its public keys:

```go
// The caller: a key, a signer, and the public half of the key for others.
key, _ := auth.GenerateEd25519Key()
keys, _ := auth.NewKeySet(key) // serve keys.Handler() on a URL
signer, _ := auth.NewSigner(auth.SignerOptions{Issuer: "https://platform.example", Keys: keys})
token, _, _ := signer.Sign(auth.SignRequest{
	Subject:  "svc:platform",
	Audience: "billing", // the one service that accepts the token
	Perms:    []string{"billing.tenant.manage"},
})

// The service that is called trusts one issuer, and names itself as the
// audience. In a deployment JWKSURL is the URL of the keys; here they are
// handed over, as a test does.
verifier, _ := auth.NewJWKSVerifier(auth.JWKSVerifierOptions{
	Issuer:   "https://platform.example",
	Audience: "billing",
	Keys:     keys,
})
p, err := verifier.Verify(context.Background(), token)
```

- A token is signed with EdDSA and lives for 60 seconds unless the request asks
  for another time; a verifier refuses one that lives longer than 120 seconds. Sign
  a new one for every call.
- The claims are `iss`, `aud`, `sub`, `iat`, `exp` and `jti`, and when the request
  has them `org` (a UUID), `org_scope` (`self` or `subtree`), `perms`, and `act`
  for who acts as the subject. They arrive as the fields of the `Principal`.
- Keep the key in a secret and load it with `auth.ParsePrivateKeyPEM`. The comment
  of `auth.KeySet` says how to change the key without a refused token.
- Gate what a service may call with `middleware.RequireService("platform")` or
  with a permission.
- In tests, `authtest.NewPlatform` is an issuer with a key and a server for its
  keys: `platform.ServiceToken`, `platform.UserToken`, `platform.Verifier`.

The control plane of the [`tenancy` block](../registry/blocks/tenancy/README.md)
is wired this way, with `AUTH_ISSUER`, `AUTH_AUDIENCE` and `AUTH_JWKS_URL`.

**What stays the same.** The tokens of your own users. A service can accept both
with `auth.Chain`.

## Pubsub on NATS

**Who needs this.** A project that runs more than one replica, or a worker next to
the API, and whose GraphQL subscriptions must hear what another process publishes.
Redis and Postgres `LISTEN/NOTIFY` do that too; NATS is for a project that has a
NATS anyway, as one with the `outbox` block does.

**What to do.** Upgrade the `pubsub` block (`ix upgrade pubsub`) and set
`NATS_URL`. `pubsub.New` then takes NATS, unless `Options.RedisURL` or the
channels of a Postgres broker are set: those come first. A topic travels on the subject
`<NATS_PREFIX>.pubsub.<topic>`; give deployments that share a NATS different
prefixes. The variables, the permissions of the NATS user and the settings for
`compose` and `helm` are in the README of the
[`pubsub` block](../registry/blocks/pubsub/README.md).

**What changed for everyone** with runtime `v0.7.0`: the counters
`pubsub_published_total`, `pubsub_received_total` and `pubsub_dropped_total` have
the part of the topic before its first colon as their `topic` label. A dashboard
on `topic="session:42"` has to use `topic="session"`.

**What stays the same.** The `Broker` interface and your resolvers. Delivery is at
most once with every broker: publish ids and read the state on receipt.

## Jobs on NATS JetStream

**Who needs this.** A project that wants to run without Redis, or already has a
NATS. A project that is content with Redis needs nothing.

**What to do.** It needs NATS 2.12 or later with JetStream. The steps, in an
order in which no task is lost and none runs twice, are in "Moving from Redis to
NATS" in the README of the [`jobs` block](../registry/blocks/jobs/README.md): the
two queues work side by side until the old one is empty. The same README has the
table of what differs (uniqueness, schedules, delays, the size of a task).

In code there is one change, and it is good on Redis too: compare errors with
`jobs.ErrDuplicateTask` and return `jobs.SkipRetry`, in the place of
`asynq.ErrDuplicateTask` and `asynq.SkipRetry`. Then no file of yours imports
Asynq.

**What stays the same.** Handlers, task types, options, and the worker binary. A
task still runs at least once, so a handler copes with running twice.

## A task after the commit, or an event in it

**Who needs this.** Code that changes the database and then needs something else
to happen: a mail, a call to another service, a search index.

`jobs.EnqueueAfterCommit` commits, then enqueues. When the process stops between
the two, the change is there and the task is not. That is right for work that can
be lost or is found again by a schedule.

The [`outbox` block](../registry/blocks/outbox/README.md) writes an event in the
transaction of the change, and a relay publishes it to NATS JetStream: the event
exists if and only if the change does, and is delivered at least once, in order.

**What to do.** Keep `EnqueueAfterCommit` where a lost task is acceptable. Where
it is not, or where another service must hear about the change, append an event
in the transaction and let a consumer do the work (`events.Consume`, with the
inbox of the block so that a handler sees an event once). The consumer may enqueue
a task.

**What stays the same.** The queue and its handlers. The two can live side by
side for as long as you like.

## The admin with a session

**Who needs this.** A project whose people should sign in with an OpenID Connect
provider, and whose browser should hold no token.

**What to do.** Add the `oidc-bff` block, set `frontend.auth: session` in
`ix.yaml`, and run `ix upgrade admin-svelte`. [frontend.md](frontend.md#auth) says
how the files of the two modes are merged, how a request goes and how to develop
with it; the README of the [`oidc-bff` block](../registry/blocks/oidc-bff/README.md)
has the settings of the provider.

**What stays the same.** `bearer` is the default and is not deprecated. The
generated pages, the Houdini documents and the API routes are the same in both
modes.

## A service with tenants

**Who needs this.** A service that many customers share, where a request must see
the rows of its own orgs and no others.

**What to do.** This is more than an upgrade, so it has its own section:
[Making a service tenant-aware](porting.md#5-make-the-service-tenant-aware) in the
porting guide.
