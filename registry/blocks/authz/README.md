# Block: `authz`

Casbin RBAC-with-domains authorization. The enforcement logic is imported from
`runtime/authz`; this block vendors the project glue.

Status: **available**. `ix add authz` vendors:

- `internal/authz/wire.go` — `NewService`, `Options`, `Tree` and re-exports of
  the runtime types.
- `internal/authz/model.conf` — the Casbin model.
- `internal/authz/seed_policy.csv` — the seed policy. Yours to edit.
- `migrations/<timestamp>_casbin_rule.up.sql` — the policy table.

It patches `cmd/api/main.go` at the `ix:wire-services` anchor to construct the
service. Gate routes with `middleware.RequireAuthz(authzService, resource,
action)` from the runtime; it works behind `AuthMiddleware` and behind
`Authenticate`.

## Tree domains

By default a role is valid only in the tenant it was granted in. With
`AUTHZ_TREE=true` it is also valid in the tenants below that one:

1. Load the parent of every tenant from your table and call
   `authz.Tree.Replace(parents)` before serving requests.
2. Call it again after every change of the tree, in every replica. The new tree
   is in force at the next check.

| Role granted in | Valid in, without the tree | Valid in, with the tree |
|---|---|---|
| `org-1` | `org-1` | `org-1` and every tenant below it |
| `org-1!` | nowhere | `org-1` only |
| `*` | requests in the domain `*` | every tenant |

Look at the roles granted in `*` before you turn the tree on: they reach
further then.
