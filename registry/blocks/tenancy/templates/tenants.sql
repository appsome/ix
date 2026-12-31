-- Queries of the tenancy block: see internal/tenants/store.go.

-- The puts of one tenant wait for each other, until the end of the transaction. Two
-- first puts would otherwise both insert, and one would fail on the slug, which looks
-- like the slug of another tenant.
-- name: LockTenantPut :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg('org_id')::text, 0));

-- name: InsertTenant :one
INSERT INTO tenants (org_id, parent_id, path, slug, org_key, parties,
                     entitlements, entitlements_version, config, config_version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetTenant :one
SELECT * FROM tenants WHERE org_id = $1;

-- name: GetTenantForUpdate :one
SELECT * FROM tenants WHERE org_id = $1 FOR UPDATE;

-- name: UpdateTenant :one
UPDATE tenants
SET parent_id = $2, path = $3, parties = $4,
    entitlements = $5, entitlements_version = $6, config = $7, config_version = $8,
    updated_at = now()
WHERE org_id = $1
RETURNING *;

-- name: ListTenantHostnames :many
SELECT hostname FROM tenant_hostnames WHERE org_id = $1 ORDER BY hostname;

-- name: DeleteTenantHostnames :exec
DELETE FROM tenant_hostnames WHERE org_id = $1;

-- name: InsertTenantHostname :exec
INSERT INTO tenant_hostnames (hostname, org_id) VALUES ($1, $2);

-- The tenants whose path has the label: the org itself when it is a tenant here, and
-- every tenant below it. A label is 32 hex digits and a path has only labels and
-- dots, so the label cannot match across two of them.
-- shortcut: reads every tenant, fine for some thousands; with more, find the path of
-- the org and use an index with text_pattern_ops for path LIKE prefix || '.%'.
-- name: ListSubtreeOrgIDs :many
SELECT org_id FROM tenants WHERE strpos(path, sqlc.arg('label')::text) > 0 ORDER BY path;

-- name: TenantInSubtree :one
SELECT EXISTS (
    SELECT 1 FROM tenants WHERE org_id = sqlc.arg('target') AND strpos(path, sqlc.arg('label')::text) > 0
);

-- name: ListTenantParents :many
SELECT org_id, parent_id FROM tenants WHERE parent_id IS NOT NULL;
