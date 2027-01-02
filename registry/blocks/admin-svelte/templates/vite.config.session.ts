import { sveltekit } from '@sveltejs/kit/vite';
import houdini from 'houdini/vite';
import { defineConfig } from 'vite';

export default defineConfig({
  plugins: [houdini(), sveltekit()],
  server: {
    proxy: {
      // Proxy GraphQL, the admin JSON APIs (e.g. jobs-admin's /admin/jobs) and the
      // sign-in to the Go API during dev so the browser hits same-origin. The Host
      // header stays that of this server, so the callback and the cookie belong to it.
      // ws: a GraphQL subscription is a WebSocket on /query.
      '/query': { target: 'http://localhost:8080', ws: true },
      '/admin': 'http://localhost:8080',
      '/auth/': 'http://localhost:8080'
    }
  }
});
