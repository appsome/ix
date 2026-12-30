# Block: `pubsub`

In-proc, Postgres LISTEN/NOTIFY, Redis or NATS broker backing GraphQL
subscriptions.
The broker logic is imported from `runtime/pubsub`; this block vendors the project
glue.

Status: **available**. `ix add pubsub` vendors:

- `internal/pubsub/wire.go` — `New(ctx, Options{RedisURL, RedisPrefix, DSN,
  Channels})`; `NewBroker(ctx, dsn, channels...)`, the 0.1 signature; and a
  re-export of the runtime `Broker` interface.

## Choosing a broker

`New` takes the first that applies:

| Broker | Used when | Reaches other processes | Needs | Delivery |
|---|---|---|---|---|
| Redis | `RedisURL` is set | yes, every topic under the prefix | a Redis | at most once |
| Postgres | `DSN` and `Channels` are set | yes, on the listed channels | the database; payloads up to 8000 bytes | at most once |
| NATS | the environment has `NATS_URL` | yes, every topic under the prefix | a NATS; topics up to about 2000 bytes | at most once |
| Postgres | `DSN` is set | no | the database | none until `Channels` are set |
| in-process | otherwise | no | nothing | in-process only |

A Redis or NATS broker that cannot connect fails `New`; a Postgres one with
`Channels` waits for the database. Every broker
counts `pubsub_published_total`, `pubsub_received_total` and
`pubsub_dropped_total` by the part of the topic before its first colon; the Redis
and NATS brokers also set `pubsub_connected`. Put ids after a colon
(`session:42`): with `session_42` every id gets counters of its own, which stay until
the restart.
Publish ids rather than whole objects and read the state on receipt: a payload
published while a listener is away is lost to it.

It patches `cmd/api/main.go` at the `ix:wire-services` anchor to construct the
broker and close it on shutdown.

## Wiring it in (manual next steps)

`resolver.New` takes only the database handle, so thread the broker in yourself:

1. Add a `Broker` field to the resolver root and pass `broker` through
   `resolver.New`.
2. Back each Subscription resolver with `broker.Subscribe(ctx, topic)` and
   publish with `broker.Publish(ctx, topic, payload)`.
3. For cross-process delivery, set `NATS_URL` in the environment (see below), set
   `Options.RedisURL` (and `RedisPrefix` when deployments share a Redis), or set
   `Options.Channels` to the topics you publish on so a Postgres broker LISTENs on
   them.

## NATS

| Variable | Meaning |
|---|---|
| `NATS_URL` | `nats://host:4222`, or `tls://`; several are separated by commas |
| `NATS_PREFIX` | first part of every subject; `<app>` by default |
| `NATS_CREDS` | file with the user's credentials |
| `NATS_NKEY_SEED_FILE` | file with the seed of an NKey user, instead of `NATS_CREDS` |
| `NATS_TLS_CA` | PEM file with the server's CA, when the system does not know it |
| `NATS_TLS_CERT`, `NATS_TLS_KEY` | client certificate |
| `NATS_NAME` | name of the connection in the server's monitoring; the binary's name by default |

A topic travels on `<NATS_PREFIX>.pubsub.<topic>`. Deployments of one app that share
a NATS, such as staging and production, hear each other until each has its own
`NATS_PREFIX`. Allow its user to publish and subscribe to `<NATS_PREFIX>.pubsub.>`;
`New` fails when it may not subscribe. Tests can run a server with
`github.com/appsome/ix/runtime/natsx/natstest`.

With the `compose` block: `COMPOSE_PROFILES=nats` and
`NATS_URL=nats://nats:4222` in `.env`. With the `helm` block: `env.NATS_URL` and
`natsCredsSecret`.
