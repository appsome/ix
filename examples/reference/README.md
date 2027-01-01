# ix reference example

The smallest end-to-end app that exercises both halves of ix's hybrid model:

- **the schema-first pipeline** — [`internal/datastore/schema.sql`](internal/datastore/schema.sql)
  + [`queries/widget.sql`](internal/datastore/queries/widget.sql) → `sqlc generate`
  → the committed [`internal/datastore/pkg/db`](internal/datastore/pkg/db) bindings;
- **the imported runtime** — [`cmd/api/main.go`](cmd/api/main.go) wires the
  packages of `github.com/appsome/ix/runtime` that a service starts with: `auth`
  (tokens and principals), `authz` (Casbin, with a tree of orgs), `middleware`
  (chi auth + authz gates), `pubsub` (in-process or NATS), `metric` (Prometheus),
  `util`.

It is intentionally gqlgen-free so it builds offline; a full ix project adds the
GraphQL layer via the `graphql-server` block. The module uses a `replace` to the
in-repo runtime (see `go.mod`), so it always runs against the runtime next to it.
The blocks (`tenancy`, `outbox`, `audit`, `oidc-bff`, ...) are not shown here: a
generated project is their example.

## Run

```sh
go run ./cmd/api          # :8080, plus Prometheus metrics on $METRIC_PORT

curl localhost:8080/health                                  # ok
TOKEN=$(curl -s localhost:8080/token | jq -r .access_token) # demo admin JWT
curl localhost:8080/widgets                                 # 401 (no token)
curl -H "Authorization: Bearer $TOKEN" localhost:8080/widgets
# 503 until DB_* are set; with Postgres reachable it lists widgets via sqlc.
```

Set `DB_HOST/DB_NAME/DB_USER/DB_PASS` (and apply the schema) to make `/widgets`
return rows. The `/token` route mints a token for a seeded admin who the
in-memory Casbin policy authorizes for `GET /widgets`; any other subject is
denied (403) and an invalid token is rejected (401).

## Callers with a principal (`/v2`)

The routes under `/v2` take a caller as a principal: a subject such as `user:1` or
`svc:billing`, an org, and permissions. `middleware.Authenticate` verifies the
token with `auth.Chain(jwks, legacy)`: the short-lived tokens of an issuer that
publishes its keys, and after them the project's own tokens of `/token`. That is
how a service changes from one kind of token to the other without a day on which
only one works.

[`cmd/token`](cmd/token/main.go) is an issuer to try this with. It signs a token
for anybody who asks, so it is for development only: it listens on 127.0.0.1 and
does not start when `ENV` is `production`.

```sh
go run ./cmd/token &                                   # the issuer, on 127.0.0.1:8089
AUTH_JWKS_URL=http://127.0.0.1:8089/jwks.json go run ./cmd/api &

ACME=0a000000-0000-4000-8000-000000000001              # north and south are below acme
NORTH=0a000000-0000-4000-8000-000000000002
TOKEN=$(curl -s "127.0.0.1:8089/token?sub=user:1&org=$ACME&scope=subtree&perms=example.item.read")

curl -H "Authorization: Bearer $TOKEN" localhost:8080/v2/principal
# {"org":"0a000000-...-000000000001","org_scope":"subtree","perms":["example.item.read"],"subject":"user:1"}
curl -H "Authorization: Bearer $TOKEN" localhost:8080/v2/widgets
# {"tenant":"0a000000-...-000000000001"}
curl -H "Authorization: Bearer $TOKEN" -H "X-Tenant: $NORTH" localhost:8080/v2/widgets
# {"tenant":"0a000000-...-000000000002"}
```

A token lives for a minute: ask for a new one when the answer is 401.

- `/v2/principal` is behind `middleware.RequirePerm("example.item.read")`: a
  permission of the token decides, without Casbin or a database. A token without
  it gets 403, and so does the token of `/token`, which has a role and no
  permissions.
- `/v2/widgets` is behind `middleware.RequireAuthzPrincipal`: Casbin decides, for
  the subject of the token in its org. The enforcer is built with
  `authz.WithAncestors(tree.Ancestors)`, so the role that `user:1` has in acme
  counts in north and south. `X-Tenant` names an org below: the token needs the
  scope `subtree` for that, and gets 404 for an org it does not reach. A user of
  north without a role gets 403: try `sub=user:2&org=$NORTH`.

## Events between instances

`POST /v2/widgets/{id}/touch` announces a change on the broker, and
`GET /v2/events` streams the announcements as server-sent events. The broker is
chosen as the `pubsub` block chooses it: NATS when `NATS_URL` is set, and this
process alone otherwise.

Both routes pass the Casbin check of `/v2/widgets` (the action `POST` to
announce, `GET` to listen), and the topic carries the tenant that was checked:
a listener hears the changes of its own tenant, never those of another one. A
stream ends when its token expires; the listener comes back with a new token.

```sh
curl -N -H "Authorization: Bearer $TOKEN" localhost:8080/v2/events &
curl -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v2/widgets/42/touch
# data: {"widget":"42"}
```

With `NATS_URL=nats://localhost:4222` on two instances (give the second
`REST_PORT=8081 METRIC_PORT=9091`), a listener of one hears what the other
announces. Delivery is at most once: a listener that was away has missed it.

## Configuration

| Variable | Meaning |
|---|---|
| `REST_PORT` | port of the API; 8080 by default |
| `METRIC_PORT` | port of the Prometheus metrics |
| `JWT_SECRET` | secret of the project's own tokens; `dev-secret` by default |
| `AUTH_JWKS_URL` | where an issuer publishes its keys. Without it `/v2` takes the project's own tokens only |
| `AUTH_ISSUER`, `AUTH_AUDIENCE` | the issuer that is trusted, and the name of this service in its tokens; `http://127.0.0.1:8089` and `reference` by default |
| `NATS_URL`, `NATS_PREFIX` | the NATS of the broker, and the first part of its subjects; `reference` by default. The other `NATS_` variables are in the README of the `pubsub` block |
| `DB_HOST`, `DB_NAME`, `DB_USER`, `DB_PASS`, `SSL_MODE` | the Postgres of `/widgets` |

## Tests

```sh
go test ./...
```

They need no network and no database: the tokens come from
`runtime/auth/authtest`, and the NATS server from `runtime/natsx/natstest`. The
example is a module of its own, so the tests of the repository root do not run
them.
