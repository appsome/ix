-- Queries of the audit block: see internal/auditlog/store.go. No query changes or
-- deletes an entry.

-- name: InsertAuditEvent :exec
INSERT INTO audit_events (id, at, org_id, actor, on_behalf_of, action, entity_type, entity_id,
                          changes, outcome, ip, user_agent, request_id, trace_id)
VALUES (sqlc.arg('id'), sqlc.arg('at'), sqlc.narg('org_id'), sqlc.arg('actor'), sqlc.arg('on_behalf_of'),
        sqlc.arg('action'), sqlc.arg('entity_type'), sqlc.arg('entity_id'), sqlc.arg('changes'),
        sqlc.arg('outcome'), sqlc.arg('ip'), sqlc.arg('user_agent'), sqlc.arg('request_id'),
        sqlc.arg('trace_id'));

-- The entries of every org and of none, the newest first. A filter that is empty asks
-- for nothing; before_at and before_id are the last entry of the page before.
-- name: ListAuditEvents :many
SELECT * FROM audit_events
WHERE (sqlc.arg('actor')::text = '' OR actor = sqlc.arg('actor')::text)
  AND (sqlc.arg('action')::text = '' OR action = sqlc.arg('action')::text)
  AND (sqlc.arg('entity_type')::text = '' OR entity_type = sqlc.arg('entity_type')::text)
  AND (sqlc.arg('entity_id')::text = '' OR entity_id = sqlc.arg('entity_id')::text)
  AND (sqlc.narg('from_at')::timestamptz IS NULL OR at >= sqlc.narg('from_at')::timestamptz)
  AND (sqlc.narg('to_at')::timestamptz IS NULL OR at < sqlc.narg('to_at')::timestamptz)
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (at, id) < (sqlc.narg('before_at')::timestamptz, sqlc.arg('before_id')::uuid))
ORDER BY at DESC, id DESC
LIMIT sqlc.arg('max_rows');

-- The same for some orgs. Each org is asked on its own, so that the index on
-- (org_id, at, id) gives the order: with org_id = ANY(...) Postgres reads the table
-- from the newest entry back and skips those of the other orgs, which for a small org
-- is most of the table. Keep the filters as those above.
-- name: ListAuditEventsOfOrgs :many
SELECT e.* FROM unnest(sqlc.arg('org_ids')::uuid[]) AS o(org)
CROSS JOIN LATERAL (
    SELECT * FROM audit_events a
    WHERE a.org_id = o.org
      AND (sqlc.arg('actor')::text = '' OR a.actor = sqlc.arg('actor')::text)
      AND (sqlc.arg('action')::text = '' OR a.action = sqlc.arg('action')::text)
      AND (sqlc.arg('entity_type')::text = '' OR a.entity_type = sqlc.arg('entity_type')::text)
      AND (sqlc.arg('entity_id')::text = '' OR a.entity_id = sqlc.arg('entity_id')::text)
      AND (sqlc.narg('from_at')::timestamptz IS NULL OR a.at >= sqlc.narg('from_at')::timestamptz)
      AND (sqlc.narg('to_at')::timestamptz IS NULL OR a.at < sqlc.narg('to_at')::timestamptz)
      AND (sqlc.narg('before_at')::timestamptz IS NULL
           OR (a.at, a.id) < (sqlc.narg('before_at')::timestamptz, sqlc.arg('before_id')::uuid))
    ORDER BY a.at DESC, a.id DESC
    LIMIT sqlc.arg('max_rows')
) e
ORDER BY e.at DESC, e.id DESC
LIMIT sqlc.arg('max_rows');
