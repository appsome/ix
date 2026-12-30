# Block: `jobs`

Background task queue on Redis (through [Asynq](https://github.com/hibiken/asynq)) or
on NATS JetStream, with a worker binary. The logic is imported from `runtime/jobs`;
this block vendors the project glue.

Status: **available**. `ix add jobs` vendors:

- `internal/jobs/wire.go`: `NewClient`, `NewServer`, `NewScheduler` and
  `NewInspector`, which read the environment, `EnqueueAfterCommit`, and re-exports.
- `cmd/worker`: the worker process. Register handlers and schedules in
  `handlers.go`. Both files are written once, then yours.
- a client in `cmd/api/main.go`; thread `jobClient` into `resolver.New`.

Every task runs at least once, so a handler must cope with running twice.

## Configuration

| Variable | Meaning |
|---|---|
| `JOBS_BACKEND` | `redis` (default) or `nats`. The same for the API and the workers |
| `JOBS_CONCURRENCY` | tasks a worker runs at the same time; 10 by default |
| `JOBS_SCHEDULER` | `1` runs the schedules in this worker. On Redis set it on exactly one, on NATS on all of them |
| `REDIS_URL`, or `REDIS_ADDR`, `REDIS_PASSWORD`, `REDIS_DB` | the Redis; `127.0.0.1:6379` by default |
| `NATS_URL`, `NATS_CREDS`, … | the NATS, version 2.12 or later with JetStream; all variables are in the README of the `pubsub` block |
| `NATS_PREFIX` | first part of every subject; `<app>` by default. Deployments that share a NATS need different ones |
| `JOBS_REPLICAS` | how many servers of a NATS cluster keep every task; 1 by default, 3 to survive the loss of one. The same for the API and the workers: each one that starts applies its number to all tasks |

On NATS the tasks are in one stream, `<NATS_PREFIX>%2Ejobs`, on the subjects
`<NATS_PREFIX>.jobs.>`. (`%2E` is a dot, which the name of a stream cannot have.) The
application creates it, so its user needs the JetStream API (`$JS.API.>`) and those
subjects.

## What is different on NATS

| | Redis | NATS |
|---|---|---|
| `Unique(ttl)` | refuses a second task for `ttl`, or until the first has succeeded | until the first has succeeded or is archived, whatever the `ttl` |
| Schedules | one scheduler, or tasks run twice | every worker runs one, and a tick counts once |
| `@every 15m` | from the start of the scheduler | at :00, :15, :30 and :45 |
| Delayed tasks | up to 5 seconds late | up to 1 second late |
| Queues with weights | share all workers | each has its own part of the workers |
| Size of a task | 512 MB | `max_payload` of the server less 16 KB; 1 MB by default |
| Dashboard | counts processed and failed tasks | does not |

## Moving from Redis to NATS

Tasks are not copied. Both queues work side by side until the old one is empty.

1. Replace `asynq.ErrDuplicateTask` and `asynq.SkipRetry` in your code with those of
   `internal/jobs`, if you use them.
2. Set `NATS_URL`, and start a second worker deployment with `JOBS_BACKEND=nats` and
   without `JOBS_SCHEDULER`.
3. Set `JOBS_BACKEND=nats` for the API: new tasks go to NATS.
4. Move the schedules: remove `JOBS_SCHEDULER` from the old workers, then set it to
   `1` on the new ones.
5. Stop the old workers when Redis has no pending, scheduled or retried tasks left.
   With the `jobs-admin` block that is visible on an API that still has
   `JOBS_BACKEND=redis`.
