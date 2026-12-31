import { HoudiniClient, type ClientPlugin } from '$houdini';
import { send } from '$lib/ix/send';

// Every request of the Houdini client goes through send of $lib/ix/send, which adds
// what the mode of frontend.auth needs and goes to the sign-in after a 401.
const auth: ClientPlugin = () => ({
  beforeNetwork(ctx, { next }) {
    const fetchFn = ctx.fetch ?? globalThis.fetch;
    next({ ...ctx, fetch: (url, init) => send(String(url), init, fetchFn) });
  }
});

// The Houdini client for the gqlgen API.
export default new HoudiniClient({
  url: '/query',
  plugins: [auth]
});
