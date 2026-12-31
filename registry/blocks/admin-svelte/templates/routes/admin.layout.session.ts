import { loadSession, login } from '$lib/ix/auth';
import type { LayoutLoad } from './$types';

// Guard the (admin) group: nobody signed in ⇒ the sign-in, which comes back here.
export const load: LayoutLoad = async ({ fetch, url }) => {
  const session = await loadSession(fetch);
  if (!session) {
    login(url.pathname + url.search);
    return new Promise<never>(() => {}); // the browser is leaving
  }
  return { session };
};
