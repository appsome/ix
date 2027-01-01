# Frontend (`admin-svelte`)

The admin frontend is **SvelteKit + shadcn-svelte + Houdini**. See
[DESIGN.md](DESIGN.md) §9.

## Stack choices

- **SvelteKit** — routing, SSR, file-based pages.
- **shadcn-svelte** — vendored UI components you own and restyle (same
  philosophy as ix itself).
- **Houdini** — GraphQL client with native SvelteKit `load` integration,
  reactive document stores, normalized cache, and subscriptions that map onto
  the gqlgen `Subscription` topics backed by `runtime/pubsub`.

## Shape

```
web/
├── src/lib/ix/                  # thin shared lib (vendored, owned)
│   ├── gql/                     #   Houdini client + the auth of the mode (see Auth)
│   ├── data-table.svelte        #   sortable/filterable/paginated table
│   ├── crud/                    #   list/show/form primitives over Houdini stores
│   ├── auth/                    #   login, token store, route guard, tenant switcher
│   └── components/ui/           #   shadcn-svelte components
├── src/routes/(admin)/<entity>/ # generated per-entity: list / [id] / new
└── houdini.config.js            # points at the gqlgen schema (SDL or introspection)
```

## Generation

`ix add entity --name product --frontend` reads the GraphQL schema and emits
list/show/edit/create routes + Houdini `.gql` documents for `product`. The
pages are plain Svelte you own; `lib/ix` removes the boilerplate without a
runtime abstraction in the request path.

## Auth

`frontend.auth` in `ix.yaml` says how the admin signs in:

- `bearer`, the default: a JWT in `localStorage`, sent as `Authorization: Bearer`,
  with an optional `X-Tenant` header for admins scoping a request to a Casbin
  domain (tenant). The login page posts to the `login` mutation of `auth-jwt`.
- `session`: the cookie of the `oidc-bff` block. The browser keeps no token. The
  login page sends the person to the provider, and every request that can change
  something carries the CSRF token of the session, which stays in memory.

Either way, the token store and route guard live in `lib/ix/auth`, and
`lib/ix/api` (`ixFetch`, `ixJson`) calls REST routes of the API, such as
`/admin/jobs`, with what the mode needs. A file that differs between the modes
exists twice in the block and goes to the same place.

The session mode goes to the sign-in when the API answers 401. As generated, `/query`
lets a request without a session through to the resolvers: the README of the admin
shows how to wrap it in `session.Require`.

To change the mode of a project, set `frontend.auth` and run
`ix upgrade admin-svelte`. The files that differ between the modes are merged
like any upgrade: a file you never edited becomes that of the new mode, and one
you edited gets conflict markers where the modes differ. `ix doctor` warns while
the session mode still has files of the other one, or lacks the `oidc-bff` block.

### A request in the session mode

1. A page loads the session with `GET /auth/session`. A 401 sends the person to
   `/auth/login?return_to=<page>`, which goes to the provider and comes back
   through `/auth/callback` with the cookie set.
2. The answer of `/auth/session` has a `csrf_token`, which stays in memory. Every
   request that can change something (each `POST`, so every GraphQL operation over
   HTTP) carries it as `X-CSRF-Token`, next to the cookie that the browser sends.
3. On the API, `login.Protect` puts the session and its `auth.Principal` in the
   context, and refuses a `POST` without the token or from another origin with 403
   `csrf`. After a 403 `csrf` the admin loads the session again and repeats the
   request once: a login in another tab has made a new token.
4. A WebSocket cannot send the header; there the origin of the page decides.

### Development in the session mode

The dev server of Vite passes `/query`, `/admin` and `/auth/` to the API on
`:8080` and keeps its own `Host`, so the callback and the cookie belong to
`http://localhost:5173`. Start the API with
`OIDC_REDIRECT_URL=http://localhost:5173/auth/callback` and
`SESSION_INSECURE=true` (the cookie over plain HTTP). Any OpenID Connect
provider works; the README of the `oidc-bff` block says what Dex needs. In
production, serve the admin and the API from one origin, or list the origin of
the admin in `SESSION_ALLOWED_ORIGINS`.
