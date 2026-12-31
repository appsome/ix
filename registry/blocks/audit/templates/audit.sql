-- Queries of the audit block: see internal/auditlog/store.go. No query changes or
-- deletes an entry.

-- name: InsertAuditEvent :exec
INSERT INTO audit_events (id, at, org_id, actor, on_behalf_of, action, entity_type, entity_id,
                          changes, outcome, ip, user_agent, request_id, trace_id)
VALUES (sqlc.arg('id'), sqlc.arg('at'), sqlc.narg('org_id'), sqlc.arg('actor'), sqlc.arg('on_behalf_of'),
        sqlc.arg('action'), sqlc.arg('entity_type'), sqlc.arg('entity_id'), sqlc.arg('changes'),
        sqlc.arg('outcome'), sqlc.arg('ip'), sqlc.arg('user_agent'), sqlc.arg('request_id'),
        sqlc.arg('trace_id'));

-- The newest first. A filter that is empty asks for nothing; before_at and before_id
-- are the last entry of the page before.
-- name: ListAuditEvents :many
SELECT * FROM audit_events
WHERE (sqlc.arg('all_orgs')::bool OR org_id = ANY(sqlc.arg('org_ids')::uuid[]))
  AND (sqlc.arg('actor')::text = '' OR actor = sqlc.arg('actor')::text)
  AND (sqlc.arg('action')::text = '' OR action = sqlc.arg('action')::text)
  AND (sqlc.arg('entity_type')::text = '' OR entity_type = sqlc.arg('entity_type')::text)
  AND (sqlc.arg('entity_id')::text = '' OR entity_id = sqlc.arg('entity_id')::text)
  AND (sqlc.narg('from_at')::timestamptz IS NULL OR at >= sqlc.narg('from_at')::timestamptz)
  AND (sqlc.narg('to_at')::timestamptz IS NULL OR at < sqlc.narg('to_at')::timestamptz)
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (at, id) < (sqlc.narg('before_at')::timestamptz, sqlc.arg('before_id')::uuid))
ORDER BY at DESC, id DESC
LIMIT sqlc.arg('max_rows');
