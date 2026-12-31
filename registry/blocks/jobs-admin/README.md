# Block: `jobs-admin`

A dashboard for the tasks of the `jobs` block, on Redis and on NATS: counts per
queue, tasks by state, and buttons to run, archive and delete them.

Status: **available**. `ix add jobs-admin` vendors:

- `internal/jobsadmin/handler.go`: the JSON API, mounted at `/admin/jobs` in
  `internal/api/server/server.go`.
- `web/src/routes/(admin)/jobs/+page.svelte`: the page. It calls the API through
  `$lib/ix/api` of `admin-svelte` 0.2.0, in either mode of `frontend.auth`: run
  `ix upgrade admin-svelte` before `ix add jobs-admin` or `ix upgrade jobs-admin`.

## Open it to your admins

Whoever reaches the API can read, run and delete every task, so it starts behind
`jobsadmin.Closed`, which answers 403. Put your own middleware there. With the
`auth-jwt` block, give `server.New` a second parameter, `tokens *auth.TokenService`,
pass it `tokenService` in `cmd/api/main.go`, and in `server.go`:

```go
r.With(auth.AuthMiddleware(tokens), adminOnly).Mount("/admin/jobs", jobsadmin.MustHandler())
```

```go
func adminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.RequireRole(r.Context(), auth.RoleAdmin); !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
```

With `oidc-bff` and `frontend.auth: session`, the page sends the cookie of the
session. Put the mount below `login := authn.MustNew(database)` and write, with
`runtimemw "github.com/appsome/ix/runtime/middleware"` among the imports:

```go
r.With(login.Protect, runtimemw.RequirePerm("jobs.admin")).Mount("/admin/jobs", jobsadmin.MustHandler())
```

`RequirePerm` answers 401 without a session, which sends the
page to the sign-in, and 403 unless the principal has the permission. Give it in
`c.Sessions.Principal` in `internal/authn/hooks.go`.

A project that added this block before version 0.2.0 has the API mounted without
`Closed`. `ix upgrade` does not change that line, and warns when it still has no
middleware.
