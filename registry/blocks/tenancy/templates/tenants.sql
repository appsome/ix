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

-- name: GetTenantForUpdate :one
SELECT * FROM tenants WHERE org_id = $1 FOR UPDATE;

-- name: UpdateTenant :one
UPDATE tenants
SET parent_id = $2, path = $3, parties = $4,
    entitlements = $5, entitlements_version = $6, config = $7, config_version = $8,
    version = $9, updated_at = now()
WHERE org_id = $1
RETURNING *;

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
