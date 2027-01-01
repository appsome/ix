# Block: `admin-cli`

CLI for user/role/policy management. Builds on the authz block: it constructs
the project's vendored `internal/authz` service and drives its policy/role
methods.

Status: **available**. `ix add admin-cli` vendors:

- `cmd/admin-cli/main.go` — a standard-library (no cobra) CLI with `policy
  add|remove|list` and `role assign|remove|list` subcommands. Written once;
  yours to extend.

Requires `core-schema` (DB + `casbin_rule` table) and `authz` (the service +
model).

## Use

```
go build -o bin/admin-cli ./cmd/admin-cli

admin-cli policy list
admin-cli policy add    --sub alice --dom '*' --obj /widgets --act GET
admin-cli role assign   --user alice --role ADMIN --dom '*'
```

With `AUTHZ_TREE=true` (see the `authz` block) a role is also valid in the
tenants below `--dom`. `role assign --exact` gives it in that one tenant only:

```
admin-cli role assign   --user alice --role editor --dom org-1 --exact
admin-cli role remove   --user alice --role editor --dom org-1
```

A user has a role in a tenant in one of the two forms: `assign` replaces the
other one, and `remove` takes the role away in either form. `role list` prints
the second form as `org-1!`.

`ix upgrade` does not change `cmd/admin-cli/main.go`, so a project from before
version 0.1.1 does not get `--exact`. If you never changed the file, delete it and
run `ix add admin-cli` again. Otherwise copy the `role` command from a new
project. The old command treats the two forms as separate roles: to take a role
away, remove it with `--dom org-1` and with `--dom 'org-1!'`.

It connects with the same `DB_USER`/`DB_PASS`/`DB_HOST`/`DB_NAME`/`SSL_MODE`
environment variables as the API server.
