# Admin (SvelteKit + shadcn-svelte + Houdini)

Vendored by `ix add admin-svelte`. You own every file here.

```sh
npm install
npm run dev          # http://localhost:5173, proxying /query, /admin and /auth → API on :8080
```

- **GraphQL** via [Houdini](https://houdinigraphql.com) — `houdini.config.js`
  points at the gqlgen endpoint; run `npm run dev` to (re)generate the typed
  document stores under `$houdini`.
- **UI** via [shadcn-svelte](https://shadcn-svelte.com) — `components.json` is
  configured; add components with `npx shadcn-svelte@latest add button table`.
- **Sign-in** through the `oidc-bff` block (`frontend.auth: session` in `ix.yaml`).
  The server keeps the session behind a cookie, and the browser keeps no token.
  `src/lib/ix/auth.ts` loads the session from `/auth/session`, and `send` adds its
  CSRF token to every request that can change something. The Houdini client
  (`src/client.ts`) and `src/lib/ix/api.ts` use it.
- **Your own REST routes**: `ixJson('/admin/things')` and
  `ixFetch('/admin/things', { method: 'POST', body: { name } })` from
  `$lib/ix/api`. They throw an `ApiError` with `status` and `code`.
- **Per-entity pages** come from `ix add entity --name <x> --frontend`, landing
  under `src/routes/(admin)/<plural>/`.

## Development

The dev server passes `/auth` to the API with its own `Host`, so the callback and
the cookie belong to `http://localhost:5173`. Start the API with:

```sh
OIDC_REDIRECT_URL=http://localhost:5173/auth/callback
SESSION_INSECURE=true   # the cookie also over plain HTTP
```

In production, serve the admin and the API from one origin, or list the origin of
the admin in `SESSION_ALLOWED_ORIGINS`.
