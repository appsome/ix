# Changelog of the runtime

What each version of `github.com/appsome/ix/runtime` adds, and what behaves
differently after an upgrade. Nothing here stops a project from compiling: a
breaking change bumps the major version. Blocks and the `ix` command have their own
versions.

## v0.11.0

Who changed what, for an audit log.

### Added

- `audit`: an `Entry` says who did what to which entity, and what changed. `Fill`
  takes what the entry leaves out from the principal of the request (the actor, whom
  it acts for, the org) and from the request, and checks it: an entry without an actor
  is `ErrNoActor`, anything else that is wrong wraps `ErrInvalid`. It cuts the actor,
  whom it acts for and the entity to 256 bytes, and replaces a NUL and bytes that are
  no UTF-8, there and in the changes: the database would refuse them. `Diff` says what
  differs between two states, and `Redact` hides the values that nobody may read, also
  inside structs and typed maps. The table and the store are those of the `audit` block.
- `audit`: `CaptureRequest` is the middleware that keeps where a request came from
  (`RequestInfo`: address, user agent, request id, trace id). The address is that of
  the peer; `X-Forwarded-For` counts only from `RequestOptions.TrustedProxies`
  (`ParsePrefixes` reads them from a setting), and an address there may have its port. Mount it before a middleware that
  rewrites the address, such as `RealIP` of chi.

## v0.10.0

A service that serves many tenants, and shows a request the rows of its orgs.

### Added

- `tenancy`: the tenant as a platform describes it (`Tenant`, `Status`), the rules of
  its fields (`ValidatePath`, `ValidateIdentity`, `NormalizeHost`, `CanonicalOrgID`,
  `OrgLabel`) and the errors of a store (`ErrNotFound`, `ErrImmutable`, `ErrGone`,
  `ErrConflict`, `ErrInvalid`). A path has at most `MaxPathLabels` labels, as many as
  `authz.MaxTreeDepth`. The tables and the store are those of the `tenancy` block.
- `tenancy`: `Scoper` answers which orgs a request may see, from its principal:
  `OrgIDs` for a read, `TargetOrg` for a write, `ErrOutOfScope` otherwise. `Memo`
  makes a request ask once; a WebSocket gets no memo.
- `auth`: `CanonicalOrgID` is the one rule for the form in which the id of an org is
  stored and compared, the same that a verifier and a signer apply to a token.
- `tenancy/controlplane`: the API that a platform provisions and manages the tenants
  of a service with. `New` returns its handler for a store of tenants (`Tenants`,
  which the `tenancy` block implements): the manifest, the health, the put of a
  tenant, suspend, resume and cancel, and the stored entitlements. Every request
  needs the token of a service with the permission `<product>.tenant.manage`, and
  gets 30 seconds. A put is refused with `invalid_config`, and every setting that is
  wrong, when the config does not fit `Manifest.ConfigSchema`; `New` refuses a schema
  that allows settings it does not name.
- `tenancy`: `PutInput` and `PutResult`, the document of a tenant and what a put did
  with it.
- `tenancy`: only an active tenant changes data. `NewScoper` takes a `StatusOf`, and
  `TargetOrg` and `CheckWritable` return `ErrTenantSuspended` for the org of a tenant
  that is suspended, cancelled, or being deleted.
- `tenancy`: `ParseEntitlements` reads the entitlements of a tenant, and an
  `Enforcer` checks against them: `RequireFeature` (`ErrFeatureOff`) and `CheckLimit`
  (`*LimitExceededError`, for a hard limit of one org or of a pool of orgs).
  `ErrorCode` gives the code of these errors for an answer.
- `tenancy/controlplane`: a put is refused with `invalid_field` when the entitlements
  are not what `ParseEntitlements` reads.
- `tenancy/controlplane`: the calls that only the service can answer, each through a
  provider of `Options.Providers` and 501 without it: `Inventory`, `Usage`,
  `DataJobs` (export, archive, purge and the job), `EventLog` (the replay of
  `GET /events`) and `Transfers`. A provider refuses a request with a `*Refusal`. The
  store of the tenants (`Tenants`) gets `SubtreeIDs` and `Purge`;
  `tenancy.ErrNotCancelled` is its answer for a tenant that was not cancelled first.
  `DataJobs.Purge` gets the transaction that marks the tenant, to queue its job in.
  `EventLog.ListPublished` also returns the number to go on from, so that a log can
  skip what a request did not ask for.
- `events`: `Replay` and `Published`, what a replay of published events asks for and
  gets, and `ValidType`.

## v0.9.0

Domain events that other services can rely on: recorded in the transaction of the
change, published in order, and handled once.

### Added

- `events`: the CloudEvents envelope of an event (`Event`, `NewEvent`, `Envelope`), its
  NATS subject (`NATSSubject`) and the URNs of resources (`URN`, `ParseURN`). The
  actor and the traceparent come from the context (`WithActor`, `WithTraceparent`) or
  from the principal of the request.
- `events`: `EnsureStream` and `CheckStream` for the stream of a product.
- `events`: `NewRelay` publishes the rows of an outbox table in order. The table and
  the lock are those of the `outbox` block, which implements `Source`.
- `events`: `Consume` hands the events of a durable consumer to a handler, with
  retries, a limit of deliveries, and an optional `Inbox` so that a handler sees an
  event once. `NewConsumer` and `Run` are its two halves, for a caller that wants
  the error of the setup before it starts. Every failed delivery is logged, and a
  consumer that the server lost is made again.

## v0.8.0

Sign-in with an OpenID Connect provider. The browser gets a cookie, and no token.

### Added

- `session`: sessions on the server behind a cookie, with `NewManager`. `Protect` puts
  the session and its `auth.Principal` in the context of a request, and refuses requests
  that another site made the browser send. `NewPostgresStore` keeps them in the table of
  `Schema`; `NewMemoryStore` is for tests.
- `oidc`: `New` makes a handler for `/auth/login`, `/auth/callback`, `/auth/session`,
  `/auth/logout` and `/auth/logout-all`. The refresh token is stored encrypted, and asks
  the provider every 15 minutes whether the person may stay. `ConfigFromEnv` reads the
  settings.
- `oidc/oidctest`: `New` starts a provider inside a test.

New dependencies: `github.com/coreos/go-oidc/v3` and `golang.org/x/oauth2`.

## v0.7.0

NATS as a second way to carry messages between processes, and to keep background
tasks. Projects that stay on Redis need to do nothing.

### Added

- `jobs`: tasks on NATS JetStream with `NewJetStreamClient`, `NewJetStreamServer`,
  `NewJetStreamScheduler`, `NewJetStreamInspector` and `JetStreamConfig`. They return
  the same types as `NewClient` and the others, so only the constructors change. This
  needs NATS 2.12 or later. The comment of each constructor says what differs from
  Redis. Waiting tasks do not move from one to the other.
- `jobs`: `ErrDuplicateTask` and `SkipRetry`. Code that used those of Asynq can stop
  importing it.
- `pubsub`: `NewNATSBroker`, with `NATSOptions`. It behaves like the Redis broker, and
  delivers at most once.
- `natsx`: `Connect`, `Config`, `ConfigFromEnv`, `Ping` and `Close` for a NATS
  connection that comes back by itself, and `Token`, `ParseToken` and `MaxSubject` to
  write any text as a part of a subject.
- `natsx/natstest`: `RunServer` starts a NATS server inside a test.

### Changed

- `pubsub`: the counters of every broker have the part of the topic before the first
  colon as their `topic`. Topics hold ids, and a counter for each of them grew until
  the restart. A dashboard on `pubsub_published_total{topic="session:42"}` has to use
  `topic="session"`.
- `jobs`: when `TaskID` refuses a task, the error is `ErrDuplicateTask` too, as with
  `Unique`. It still is `asynq.ErrTaskIDConflict`.

## v0.6.0

Callers with a string subject, short-lived tokens between services, and grants over a
tree of organizations.

### Added

- `auth`: `Principal` says who is calling, with a subject such as `user:1` or
  `svc:billing`, an org, an `OrgScope` and permissions. `WithPrincipal`,
  `PrincipalFrom` and `MustPrincipal` carry it in a context.
- `auth`: `Verifier` turns a token into a principal. `NewJWKSVerifier` checks tokens
  against a key set (EdDSA, ES256, RS256), `LegacyVerifier` wraps a `TokenService`, and
  `Chain` tries several.
- `auth`: `NewSigner` and `NewKeySet` issue EdDSA tokens and serve the public keys, with
  `SignRequest`, `GenerateEd25519Key` and `ParsePrivateKeyPEM`.
- `auth/authtest`: a signer and a verifier for tests.
- `middleware`: `Authenticate` and `OptionalAuthenticate` for principals. `RequirePerm`,
  `RequireAnyPerm` and `RequireService` gate a route, and `CheckPerm`, `CheckAnyPerm` and
  `CheckService` a resolver.
- `middleware`: `RequireAuthzPrincipal` and `ResolvePrincipalDomain` take the tenant from
  the token. `DomainFrom` gives a handler the tenant that was checked. `WithClaims`
  attaches claims for code that validates the token itself.
- `authz`: with `WithAncestors` a role granted in a domain is valid in those below it.
  `Tree` holds the parents, and `ExactDomain` is a grant for one domain only.
- `authz`: audit entries have the caller as `Subject`, and the `Domain`. `WithActor` names
  the caller in jobs and command line tools.

### Changed

- `middleware`: `ResolveDomain`, and so `RequireAuthz`, uses the `X-Tenant` header of
  ADMIN callers only, as its comment said. Before, it used that of every caller.
  Now everyone else gets the `PartyID` of the token. A project that relied on the header
  for other roles has to issue a token for that tenant, or use principals with the org
  scope `subtree`.
- `auth`: the error of `ValidateToken` for an expired token is `ErrTokenExpired` as well
  as `ErrInvalidToken`.

### Deprecated

- `authz`: `AuditLogEntry.UserID`. Use `Subject`.

## v0.5.0

- `auth`: claims may have a `Scope`, for a token that stands for one object.
- `pubsub`: publishing on the in-process broker no longer panics when a subscriber
  leaves at the same moment.

## v0.4.0

- `auth`: an access token may name its actor, who acts for the user.

## v0.3.0

- `pubsub`: a Redis broker.

## v0.2.0

- `jobs`: background tasks on Redis, through Asynq.

## v0.1.0

- `auth`, `authz`, `metric`, `middleware`, `pubsub` and `util`.
