-- Queries of the tenancy block: see internal/tenants/store.go.

-- The puts of one tenant wait for each other, until the end of the transaction. Two
-- first puts would otherwise both insert, and one would fail on the slug, which looks
-- like the slug of another tenant.
-- name: LockTenantPut :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg('org_id')::text, 0));

-- name: InsertTenant :one
INSERT INTO tenants (org_id, parent_id, path, slug, org_key, parties,
                     entitlements, entitlements_version, config, config_version, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: GetTenant :one
SELECT * FROM tenants WHERE org_id = $1;

-- name: GetTenantStatus :one
SELECT status FROM tenants WHERE org_id = $1;

-- name: GetTenantByHostname :one
SELECT t.* FROM tenants t JOIN tenant_hostnames h ON h.org_id = t.org_id WHERE h.hostname = $1;

-- name: GetTenantForUpdate :one
SELECT * FROM tenants WHERE org_id = $1 FOR UPDATE;

-- name: UpdateTenant :one
UPDATE tenants
SET parent_id = $2, path = $3, parties = $4,
    entitlements = $5, entitlements_version = $6, config = $7, config_version = $8,
    version = $9, updated_at = now()
WHERE org_id = $1
RETURNING *;

-- One statement decides and writes. A cancelled tenant that is asked to be suspended
-- stays cancelled; every other status is set as asked. A tenant that is being purged
-- or is purged is not matched. updated_at moves only when the status does. The right
-- sides see the row as it was.
-- name: SetTenantStatus :one
UPDATE tenants SET
    status = CASE WHEN status = 'cancelled' AND sqlc.arg('status')::text = 'suspended'
                  THEN status ELSE sqlc.arg('status')::text END,
    updated_at = CASE WHEN status = sqlc.arg('status')::text
                        OR (status = 'cancelled' AND sqlc.arg('status')::text = 'suspended')
                      THEN updated_at ELSE now() END
WHERE org_id = sqlc.arg('org_id') AND status NOT IN ('purging', 'purged')
RETURNING *;

-- The status as it stays until the end of the transaction: who changes it waits. NO
-- KEY, so that a row which refers to the tenant, such as a job, can be inserted.
-- name: LockTenantStatus :one
SELECT status FROM tenants WHERE org_id = $1 FOR NO KEY UPDATE;

-- The steps of a purge, which SetTenantStatus does not take. The first: to purging.
-- name: SetTenantPurging :execrows
UPDATE tenants SET status = 'purging', updated_at = now()
WHERE org_id = sqlc.arg('org_id') AND status = 'cancelled';

-- The last step: to purged. What names the tenant goes with its data, so that
-- another tenant can have it: the hostnames, the org key, the parties, and the slug,
-- which becomes one that no put can ask for (a slug has 32 characters at most). The
-- row stays, and with it the answer to a put of an org that was purged. It returns
-- how many tenants it marked: 0 or 1. The aliases are for sqlc, which finds org_id
-- ambiguous without them.
-- name: SetTenantPurged :one
WITH gone AS (
    UPDATE tenants t
    SET status = 'purged', slug = 'purged-' || replace(t.org_id::text, '-', ''),
        org_key = NULL, parties = '[]', updated_at = now()
    WHERE t.org_id = sqlc.arg('org_id') AND t.status = ANY(sqlc.arg('was')::text[])
    RETURNING t.org_id
), freed AS (
    DELETE FROM tenant_hostnames h WHERE h.org_id IN (SELECT g.org_id FROM gone g)
)
SELECT count(*) FROM gone;

-- name: ListTenantHostnames :many
SELECT hostname FROM tenant_hostnames WHERE org_id = $1 ORDER BY hostname;

-- name: DeleteTenantHostnames :exec
DELETE FROM tenant_hostnames WHERE org_id = $1;

-- name: InsertTenantHostname :exec
INSERT INTO tenant_hostnames (hostname, org_id) VALUES ($1, $2);

-- The tree is the parent of each tenant, and not its path: when a tenant moves, those
-- below it move with it at once. UNION, and not UNION ALL, ends a walk in a circle.
-- A tenant that is being purged, or is purged, is not one that a caller can reach;
-- those below it are.

-- The org itself when it is a tenant here, and every tenant below it.
-- name: ListSubtreeOrgIDs :many
WITH RECURSIVE sub AS (
    SELECT t.org_id, t.status FROM tenants t
    WHERE t.org_id = sqlc.arg('org')::uuid OR t.parent_id = sqlc.arg('org')::uuid
  UNION
    SELECT t.org_id, t.status FROM tenants t JOIN sub ON t.parent_id = sub.org_id
)
SELECT org_id FROM sub WHERE status NOT IN ('purging', 'purged');

-- Whether the walk from the target to its root meets the org.
-- name: TenantInSubtree :one
WITH RECURSIVE up AS (
    SELECT t.org_id, t.parent_id FROM tenants t
    WHERE t.org_id = sqlc.arg('target')::uuid AND t.status NOT IN ('purging', 'purged')
  UNION
    SELECT t.org_id, t.parent_id FROM tenants t JOIN up ON t.org_id = up.parent_id
)
SELECT EXISTS (
    SELECT 1 FROM up WHERE org_id = sqlc.arg('org')::uuid OR parent_id = sqlc.arg('org')::uuid
);

-- name: ListTenantParents :many
SELECT org_id, parent_id FROM tenants WHERE parent_id IS NOT NULL;
