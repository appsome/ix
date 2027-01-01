# Block: `audit`

Who changed what. An entry is a row written in the transaction of the change it
describes, so the two are stored together or not at all. The table only grows, and a
month that is old enough goes away as a whole. The entry, and what fills it from the
request, are imported from `runtime/audit`; this block vendors the table and the
project glue.

Status: **available**. `ix add audit` vendors:

- the table `audit_events` in `schema.sql`, and its queries. Run `ix migrate new audit`
  and `ix generate` afterwards. The migration has the table and not its default
  partition, because Atlas leaves partitions out: `Start` makes it. When the user of
  the database may not make tables, add
  `CREATE TABLE audit_events_default PARTITION OF audit_events DEFAULT;` to the
  migration yourself.
- `internal/auditlog`: `Store` (`Record`, `RecordStandalone`, `List`), the partitions
  (`EnsurePartitions`, `DropOldPartitions`), `Start`, `MustCapture` and `AuthzAuditor`.
- the start in `cmd/api/main.go`; thread `auditLog` into `resolver.New`.
- the middleware that keeps where a request came from, in
  `internal/api/server/server.go`. The anchor it needs is there since `graphql-server`
  0.3.2: in an older project run `ix upgrade graphql-server` first.

The block does not decide what is recorded. You call `Record`; the one thing that can
record by itself is a change of the policies (see below).

## Record a change

```go
tx, err := database.BeginTx(ctx, nil)
// ... the change ...
err = auditLog.Record(ctx, tx, audit.Entry{
    Action:     "invoice.void",
    EntityType: "invoice",
    EntityID:   id,
    Changes:    audit.Diff(before, after),
})
err = tx.Commit()
```

`Record` is one statement in the transaction of the change. The entry fills itself
from the context:

| Field | When you leave it empty |
|---|---|
| `Actor` | who acts: the effective actor of the principal of the request. An entry with no actor is refused (`audit.ErrNoActor`); a job names itself, such as `svc:billing` |
| `OnBehalfOf` | the subject of the principal, when somebody else acts for it |
| `OrgID` | the org of the principal. Set it to the org that the change belongs to when that is another one. An entry of no org is for what belongs to the platform |
| `At` | now |
| `Request` | the address, user agent, request id and trace id of the request |
| `Outcome` | `ok`; the others are `denied` and `error` |

`Action` is `<area>.<verb>` in lower case, and is required. `Actor`, `OnBehalfOf`,
`EntityType` and `EntityID` are cut to 256 bytes, and a NUL or bytes that are no UTF-8
become U+FFFD, in them and in the strings of `Changes`: the database would refuse
them, and with them the change. `Changes` is a JSON object
of at most 64 KiB. `audit.Diff(before, after)` makes `{"field": {"from": x, "to": y}}`
for what differs.

`RecordStandalone` writes an entry on its own, for what has no transaction: an attempt
that was refused, a read that is worth a line. For a change use `Record`, or the log
can say what did not happen. What it records has happened, so it writes also when the
context is cancelled, as when the client goes away, and gives up after ten seconds.

### What does not belong in an entry

An entry cannot be taken back, and many people read an audit log. Never put a
password, a token or a key in `Changes`, and no whole record of a person: say which
fields changed. `audit.Redact(changes, "password", "token")` puts `[redacted]` in the
place of the values of those keys, at any depth, also inside structs and typed maps.
What it returns is what JSON makes of the changes (numbers are `json.Number`).

## Read the entries

```go
orgs, err := tenantStore.Scope().OrgIDs(ctx) // the orgs that the request may see
entries, next, err := auditLog.List(ctx, auditlog.Filter{
    OrgIDs:     orgs,
    EntityType: "invoice",
    EntityID:   id,
    Before:     cursor, // what List returned as next with the page before
})
```

The newest comes first. A page has 50 entries, or `Limit`, at most 200; `next` is
zero when there is no next page. The other fields of the filter are `Actor`, `Action`,
`From` and `To`. Each org is read through the index on its org and time, so a page
costs about the same for a small org and a large one, whatever the size of the table;
it grows with the number of orgs and of months.

`List` returns the entries of `OrgIDs` and of no other org, and **nothing when there
is no org**. `AllOrgs: true` lists every org and what belongs to none: it is for who
runs the platform, never for the request of a tenant. Whether a caller may read the
log at all is a permission of yours (the `authz` block).

## Where a request came from

`auditlog.MustCapture()` is mounted for every route. It keeps the address of the
client, the user agent (at most 256 bytes), the request id and the trace id of the
`traceparent` header, and `Record` puts them in the entry.

| Variable | Meaning |
|---|---|
| `AUDIT_TRUSTED_PROXIES` | the networks of your proxies, such as `10.0.0.0/8,192.168.1.5`. Default: none |

Without the setting the address is that of the peer, and `X-Forwarded-For` is
ignored: a client cannot choose what is recorded. Behind a load balancer every entry
then has the address of the load balancer, so set the networks of your proxies: the
address is then the last one in `X-Forwarded-For` that is none of them. An address
there may have its port.

## Changes of the policies

A change that is made through `authz.Service` (a policy, a role of a user) is
recorded when the service has the auditor of this block. In `NewService` of
`internal/authz/wire.go`:

```go
opts = append(opts, runtimeauthz.WithAuditor(auditlog.AuthzAuditor{Store: auditlog.New(db)}))
```

The action is that of `authz`, such as `authz.policy.added` or `authz.grouping.removed`.
The actor is `authz.WithActor`, or else the principal of the request, with whom it
acts for; a change that names nobody is recorded for `svc:unknown`, with a log line.
The entry is written also when the request was cancelled meanwhile. The org is the domain of
the row when that is a UUID. The entry is written after the change, not in one
transaction with it, because the policies are stored on their own: when the database
fails between the two, the change has no entry, and that is logged.

## Months and how long they are kept

The table is partitioned by month. `Start` makes the default partition when it is
missing, and fails when it cannot. It then makes the partitions of this month and of
the next two, at once and then every day, in every replica, by the clock of the
database. An entry whose month has no partition goes to the default partition, so a
write never fails for a missing one; when the partition of that month is made later,
its entries move into it.

| Variable | Meaning |
|---|---|
| `AUDIT_RETENTION_MONTHS` | how many months before this one are kept. Default `0`: every month is kept |

With `AUDIT_RETENTION_MONTHS=12` a month is dropped, with all its entries, when it
ended more than twelve months before the first day of this month. That is the only
way an entry goes away: no code of the block changes or deletes one. What is in the
default partition is never dropped.

- The user of the database must be allowed to make and drop tables. When it is not,
  that is logged every day and all entries stay in the default partition; nothing
  else fails. Make the partitions of the months to come yourself then, before they
  begin:
  `CREATE TABLE audit_events_y2026m03 PARTITION OF audit_events FOR VALUES FROM ('2026-03-01 00:00:00+00') TO ('2026-04-01 00:00:00+00');`
- A month begins at midnight UTC.
- Making or dropping a partition locks the table: reads and writes wait while it
  holds the lock. It waits at most five seconds for the lock, a statement runs at
  most ten, and when either is not enough it gives up, logs it and tries again the
  next day.
- A month that already has entries in the default partition gets its partition only
  when they move, in the same lock: the statement above is refused for it. When there
  are many (more than ten seconds of copying, some hundred thousand), the move gives
  up every day, and the entries stay in the default partition, which retention never
  drops. Move them once in a quiet hour, as the owner of the table:

  ```sql
  BEGIN;
  LOCK TABLE audit_events IN ACCESS EXCLUSIVE MODE;
  CREATE TEMP TABLE audit_events_moving ON COMMIT DROP AS
    SELECT * FROM audit_events_default WHERE at >= '2026-03-01 00:00:00+00' AND at < '2026-04-01 00:00:00+00';
  DELETE FROM audit_events_default WHERE at >= '2026-03-01 00:00:00+00' AND at < '2026-04-01 00:00:00+00';
  CREATE TABLE audit_events_y2026m03 PARTITION OF audit_events FOR VALUES FROM ('2026-03-01 00:00:00+00') TO ('2026-04-01 00:00:00+00');
  INSERT INTO audit_events SELECT * FROM audit_events_moving;
  COMMIT;
  ```
- The partitions are not in `schema.sql`, and a migration never sees them.
