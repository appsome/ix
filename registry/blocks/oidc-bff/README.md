# Block: `oidc-bff`

Sign-in with an OpenID Connect provider. The server keeps the tokens of the provider
("backend for frontend"), and the browser gets a session cookie that page scripts
cannot read. The logic is imported from `runtime/oidc` and `runtime/session`.

Status: **available**. `ix add oidc-bff` vendors:

- `internal/authn/wire.go`: builds the login from the environment.
- `internal/authn/hooks.go`: who may sign in, and what their session remembers. Yours
  to edit.

It adds the table `auth_sessions` to `schema.sql`, mounts `/auth/*`, and puts the
session of the caller in front of `/query`. The last two need `graphql-server` 0.3.0.

## Set it up

1. `ix migrate new auth_sessions`, then `ix generate`.
2. Register the application at the provider: authorization code flow with PKCE, and
   refresh tokens. The redirect URI is `https://app.example.com/auth/callback`. The URI
   for after the logout is `https://app.example.com/`.
3. Set the environment:

| Variable | Default | Meaning |
|---|---|---|
| `OIDC_ISSUER` | | The provider. Without it nobody can sign in |
| `OIDC_CLIENT_ID` | | |
| `OIDC_CLIENT_SECRET` | | Leave it out for a public client |
| `OIDC_REDIRECT_URL` | | The callback, as the browser sees it |
| `SESSION_ENC_KEY` | | Encrypts the refresh tokens: `openssl rand -base64 32` |
| `OIDC_SCOPES` | `openid profile email offline_access` | |
| `OIDC_POST_LOGIN_REDIRECT` | `/` | Where to go after the login |
| `OIDC_POST_LOGOUT_REDIRECT` | `/` | Where to go after the logout |
| `SESSION_IDLE` | `8h` | A session ends after this time without a request. An open WebSocket does not count |
| `SESSION_ABSOLUTE` | `720h` | A session ends after this time in any case |
| `SESSION_ALLOWED_ORIGINS` | that of `OIDC_REDIRECT_URL` | The pages that may change something, separated by commas |
| `SESSION_INSECURE` | `false` | `true` for development over plain HTTP |

With the `compose` block, let the `api` service read them from `.env`:

```yaml
    env_file:
      - .env
```

The browser and the container have to reach the provider at the same address.

With the `helm` block, put `OIDC_CLIENT_SECRET` and `SESSION_ENC_KEY` in the Secret of
`dbSecret`, and the others under `env`.

The first key of `SESSION_ENC_KEY` encrypts, all of them decrypt. To replace the key,
deploy twice: first `<old>,<new>`, so that every replica can read the new key, then
`<new>,<old>`. Take the old key away after `SESSION_IDLE` and another 15 minutes: by
then every session has used the new key or has ended.

For development, Dex works as a provider. Give it PostgreSQL as its storage: with the
memory or SQLite storage, version 2.46 hangs when a refresh token is used.

## What the page does

| Request | |
|---|---|
| `GET /auth/login?return_to=/orders` | Open it as a page. It ends at `return_to`, or at `/login?error=…` with `state` (it took too long, or ended in another browser), `provider` or `denied`. `login_hint=<email>` and `prompt=create`, `login` or `select_account` go on to the provider |
| `GET /auth/session` | `{"subject":…, "data":{…}, "csrf_token":…, "expires_at":…}`, or 401 |
| `POST /auth/logout` | `{"redirect":…}`: open that page to sign out of the provider too |
| `POST /auth/logout-all` | The same, and all other browsers of the person are signed out |

Every `POST`, also to `/query`, needs the header `X-CSRF-Token` with the `csrf_token` of
the session. Without it, or from another origin, the answer is 403 `csrf`. A login in
another tab gives a new session and a new token: after a 403 `csrf`, get `/auth/session`
again and repeat the request once. A WebSocket
cannot send the header, so there the origin decides. Mutations do not work with `GET`.
The GraphQL playground works for queries of a signed-in person when you set the header
in its "Headers" tab.

## Who is calling

In a resolver:

```go
p, ok := auth.PrincipalFrom(ctx) // runtime/auth; p.Subject is "user:" and the subject
s, ok := session.From(ctx)       // runtime/session; s.Data is what OnLogin returned
```

A request without a session gets to the resolvers too, without a principal. To refuse
it before that, write in `internal/api/server/server.go`:

```go
query = login.Protect(session.Require(query))
```

To give the principal an org and permissions, set `c.Sessions.Principal` in `hooks.go`.
`login.Sessions.SetData(ctx, "org", id)` remembers a choice of the person for the next
requests. In a test of a resolver, `auth.WithPrincipal` takes the place of all this.

To take bearer tokens as well, for example those of the `auth-jwt` block:

```go
query = login.Protect(middleware.OptionalAuthenticate(auth.Verifier(tokens))(query))
```

A request with a bearer token does not need the header. Its cookie is ignored.

## When the provider ends a session

The server uses the refresh token every 15 minutes while the person is active. When the
provider refuses it, the session ends. While the provider cannot be reached sessions go
on, for an hour at most. Without the scope `offline_access` there is no refresh token,
and a session ends only by `SESSION_IDLE`, `SESSION_ABSOLUTE` or a logout.

Whoever loses access at the provider can therefore still work for up to 15 minutes. To
sign them out at once, call `login.Sessions.EndSubject(ctx, subject)`.
