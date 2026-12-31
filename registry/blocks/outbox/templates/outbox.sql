-- Queries of the outbox block: see internal/outbox/store.go and inbox.go.

-- name: InsertOutboxEvent :exec
INSERT INTO outbox_events (id, org_id, type, subject, actor, traceparent, event_time, data)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: EnsureOutboxRelay :exec
INSERT INTO outbox_relay (id, published_seq) VALUES (1, 0) ON CONFLICT (id) DO NOTHING;

-- The row is the lock of the relay: another relay that holds it makes this return
-- no row at once.
-- name: LockOutboxRelay :one
SELECT published_seq FROM outbox_relay WHERE id = 1 FOR UPDATE SKIP LOCKED;

-- name: SetOutboxRelay :exec
UPDATE outbox_relay SET published_seq = $1 WHERE id = 1;

-- name: ListUnpublishedOutboxEvents :many
SELECT * FROM outbox_events WHERE published_at IS NULL ORDER BY seq LIMIT $1;

-- The events get the numbers after sqlc.arg('after'), in the order of seqs.
-- name: MarkOutboxEventsPublished :execrows
UPDATE outbox_events
SET published_at = now(),
    published_seq = sqlc.arg('after')::bigint + array_position(sqlc.arg('seqs')::bigint[], seq)
WHERE seq = ANY(sqlc.arg('seqs')::bigint[]);

-- The number of the event that was published last, or 0. The relay writes it in the
-- transaction that gives the events their numbers: who reads it sees every event with
-- a number up to it.
-- name: LastPublishedOutboxSeq :one
SELECT coalesce((SELECT published_seq FROM outbox_relay WHERE id = 1), 0)::bigint;

-- name: ListPublishedOutboxEvents :many
SELECT * FROM outbox_events
WHERE published_seq > sqlc.arg('after')::bigint
  AND (cardinality(sqlc.arg('org_ids')::text[]) = 0 OR org_id = ANY(sqlc.arg('org_ids')::text[]))
  AND (cardinality(sqlc.arg('types')::text[]) = 0 OR type = ANY(sqlc.arg('types')::text[]))
ORDER BY published_seq
LIMIT sqlc.arg('row_limit');

-- name: OutboxBacklog :one
SELECT count(*)::bigint AS events,
       coalesce(extract(epoch FROM now() - min(created_at)), 0)::float8 AS oldest_seconds
FROM outbox_events WHERE published_at IS NULL;

-- The subquery has an alias only for sqlc, which finds published_at ambiguous
-- without it. SKIP LOCKED: every replica purges, and none waits for another.
-- name: DeletePublishedOutboxEvents :execrows
DELETE FROM outbox_events WHERE seq IN (
    SELECT o.seq FROM outbox_events o WHERE o.published_at < sqlc.arg('before')::timestamptz ORDER BY o.seq LIMIT sqlc.arg('row_limit')
    FOR UPDATE SKIP LOCKED);

-- name: InsertInboxEvent :execrows
INSERT INTO inbox_events (consumer, event_id) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: DeleteInboxEvents :execrows
DELETE FROM inbox_events WHERE (consumer, event_id) IN (
    SELECT i.consumer, i.event_id FROM inbox_events i WHERE i.handled_at < sqlc.arg('before')::timestamptz LIMIT sqlc.arg('row_limit')
    FOR UPDATE SKIP LOCKED);
