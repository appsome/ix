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
`ix upgrade admin-svelte`. A file you edited gets conflict markers where it
differs from the other mode; `ix doctor` warns while the session mode still has
the old files, or lacks `oidc-bff`.
