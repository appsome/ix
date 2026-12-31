import { HoudiniClient, type ClientPlugin } from '$houdini';
import { send } from '$lib/ix/send';

// Every request of the Houdini client goes through send, which adds the CSRF token
// of the session and signs in again after a 401. The browser sends the cookie.
const session: ClientPlugin = () => ({
  beforeNetwork(ctx, { next }) {
    const fetchFn = ctx.fetch ?? globalThis.fetch;
    next({ ...ctx, fetch: (url, init) => send(String(url), init, fetchFn) });
  }
});

// The Houdini client for the gqlgen API.
export default new HoudiniClient({
  url: '/query',
  plugins: [session]
});
