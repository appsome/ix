# Block: `outbox`

Domain events that cannot be lost and cannot be invented: an event is a row written
in the transaction of the change it describes, and a relay publishes the rows to
NATS JetStream in order. The envelope, the relay and the consumer are imported from
`runtime/events`; this block vendors the tables and the project glue.

Status: **available**. `ix add outbox` vendors:

- the tables `outbox_events`, `outbox_relay` and `inbox_events` in `schema.sql`, and
  their queries. Run `ix migrate new outbox` and `ix generate` afterwards.
- `internal/outbox`: `Store` (`Append`, `ListPublished`, `Purge`, the inbox), and
  `Start`, which reads the environment and runs the relay.
- the start of the relay in `cmd/api/main.go`; thread `domainEvents` into
  `resolver.New`. To relay from a worker instead, move the lines there.

## Record an event

```go
tx, err := database.BeginTx(ctx, nil)
// ... the change ...
_, err = domainEvents.Store.AppendNew(ctx, tx, "invoice.paid", orgID, InvoicePaid{ID: id})
err = tx.Commit()
```

`Append` takes the transaction of the change, and there is no other way: the event
is published if and only if the change commits. The actor comes from the principal of
the request, or from `events.WithActor`. The data is a JSON object of at most 512 KiB.

The event is published as a [CloudEvent](https://cloudevents.io) on the subject
`<product>.<type>.<org>`, such as `billing.invoice.paid.org_1`, so a consumer can
filter by type and by org. The org is a subject token: letters, digits, `_` and `-`.
The data is published byte for byte as it was appended.

## Configuration

| Variable | Meaning |
|---|---|
| `NATS_URL`, `NATS_CREDS`, … | the NATS, with JetStream; all variables are in the README of the `pubsub` block. Without `NATS_URL` events are recorded, and published when a process has it |
| `EVENTS_PRODUCT` | first token of the subjects and name of the source, such as `billing`: 2 to 16 lower-case letters and digits. Required with `NATS_URL`. Do not change it later |
| `EVENTS_STREAM` | name of the stream; the product in capitals and `_EVENTS` by default |
| `EVENTS_MAX_AGE` | how long the stream keeps an event; `168h` by default. `0` is refused |
| `EVENTS_REPLICAS` | copies of the stream; `1` by default, `3` on a cluster |
| `EVENTS_MANAGE_STREAM` | `false` when the stream is made elsewhere and this account may not change it: then the stream is only checked |
| `OUTBOX_RETENTION` | how long a published event stays in the table, for `ListPublished`; `720h` by default, `0` keeps it |
| `INBOX_RETENTION` | how long the note of a handled event stays; `720h` by default, `0` keeps it. Longer than the streams you consume keep their events |

## What is guaranteed

- **Every committed event is published, at least once.** A relay that stops after
  publishing and before marking publishes again; JetStream drops the copy when it
  comes within two minutes, and a consumer with the inbox drops it always.
- **In order.** One relay publishes at a time, in the order of `seq`, whichever
  replica it runs in; every replica may call `Start`. Two transactions that commit
  in the other order than they wrote are published in the order they wrote, unless
  the relay ran between the two commits. Events about one thing keep their order
  when the transactions lock that thing, as an `UPDATE` of its row does.
- **`published_seq` has no gaps** and grows in the order of publishing.
  `ListPublished(ctx, events.Replay{After: n, Limit: 100})` pages by it and never
  skips an event, of some orgs or types when the replay names them. It also returns
  the number to ask `After` next. After a page that is not full that is the number
  of the event published last, whatever its org and type, so that a caller who
  waits for rare events does not read the same rows at every call. It is the replay
  for a service that must catch up after the stream forgot: with the `tenancy` block,
  set it as `Events` in `internal/tenants/providers.go`, and the control plane
  serves it as `GET /events`.
- The gauges `events_unpublished` and `events_oldest_unpublished_seconds`, and
  `Store.Unpublished`, show a relay that is behind.

## Handle the events of another service

```go
err := domainEvents.Subscribe("BILLING_EVENTS", "console-invoices", []string{"billing.invoice.>"},
	func(ctx context.Context, e events.CloudEvent, _ events.Delivery) error {
		tx := outbox.TxFrom(ctx)
		// ... write with tx; Store.Append(ctx, tx, ...) for an event of your own ...
		return nil
	})
```

The handler runs in a transaction that also notes the event as handled, so what it
writes through `TxFrom` happens once, however often the event is delivered. What it
does elsewhere (a call to another service) can happen twice. An error is logged and
delivers the event again after 1s, 5s, 30s and then every 2m; after 100 deliveries,
about three hours, it is logged and dropped. `events.ErrSkip` drops it at once. A new
durable name starts with the events that arrive from then on.

One process handles its events in the order of the stream, except for one that is
delivered again. Replicas that use the same durable name share the events and handle
theirs at the same time, so with more than one replica a handler must not count on
the order: `invoice.paid` can be handled before `invoice.created`. For other options, such as more than one
event at a time, use `events.NewConsumer` with `Inbox: domainEvents.Store`.
