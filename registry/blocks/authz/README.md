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
action)` from the runtime. In the handler, `middleware.DomainFrom(ctx)` is the
tenant that was checked.

`RequireAuthz` works behind both middlewares for authentication, but they name
the caller differently:

| Behind | Grant roles to | Tenant |
|---|---|---|
| `AuthMiddleware` | the email (`admin@example.com`), or the user id without one | `X-Tenant` for ADMIN, else the party of the token, else `*` for ADMIN |
| `Authenticate` | the subject of the token (`user:42`, `svc:billing`) | the org of the token; without one the answer is 403 |

Before you change from the first to the second, grant the roles again to the
subjects, with `admin-cli role assign --user user:42 ...`, and see that the
tokens have an org. The admin in `seed_policy.csv` is an email, so it has no
access behind `Authenticate`.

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

`AUTHZ_TREE` has to reach the server. The `compose` block passes it on from
`.env` since version 0.1.2; with the `helm` block set it under `env`.

### Acting on a tenant below

The tree lets a role from `org-1` count in a request for a tenant below. Which
tenant a request is for is another question. Behind `Authenticate`,
`RequireAuthz` takes only the org of the token and answers 404 to an `X-Tenant`
with another one. To let the people of `org-1` act on the tenants below it:

```go
inScope := func(_ context.Context, org, target string) (bool, error) {
	return authz.Tree.IsAncestorOrSelf(org, target), nil
}
r.With(middleware.RequireAuthzPrincipal(authzService, "/widgets", "GET", inScope))
```

The token needs the scope `subtree` as well (`auth.OrgScopeSubtree`). Tokens of
the `auth-jwt` block never have it.
