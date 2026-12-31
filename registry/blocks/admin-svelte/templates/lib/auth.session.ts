// Sign-in through the oidc-bff block. The server keeps the session behind a cookie
// that scripts cannot read, so the browser holds no token. The CSRF token of the
// session lives in memory for as long as the page does.
import { writable, type Readable } from 'svelte/store';

export type SessionInfo = {
  subject: string;
  data: Record<string, string>;
  csrfToken: string;
  expiresAt: string;
};

const current = writable<SessionInfo | null>(null);
let known: SessionInfo | null = null;
current.subscribe((s) => (known = s));
let loading: Promise<SessionInfo | null> | null = null;

// The person who is signed in, or null.
export const session: Readable<SessionInfo | null> = { subscribe: current.subscribe };

// loadSession asks the API who is signed in, once for the life of the page:
// calls at the same time share one request.
export function loadSession(fetchFn: typeof fetch = fetch): Promise<SessionInfo | null> {
  loading ??= ask(fetchFn).catch((e) => {
    loading = null;
    throw e;
  });
  return loading;
}

async function ask(fetchFn: typeof fetch): Promise<SessionInfo | null> {
  const res = await fetchFn('/auth/session');
  if (res.status === 401) {
    current.set(null);
    return null;
  }
  if (!res.ok) throw new Error(`/auth/session answered ${res.status}`);
  const body = await res.json();
  const s = { subject: body.subject, data: body.data ?? {}, csrfToken: body.csrf_token, expiresAt: body.expires_at };
  current.set(s);
  return s;
}

// forgetSession makes the next loadSession ask again.
export function forgetSession(): void {
  loading = null;
  current.set(null);
}

export function csrfToken(): string | null {
  return known?.csrfToken ?? null;
}

// login leaves for the provider's sign-in, which comes back to returnTo.
export function login(returnTo = location.pathname + location.search): void {
  location.assign('/auth/login?return_to=' + encodeURIComponent(returnTo));
}

// logout ends the session, then opens the page that signs out of the provider too.
export async function logout(): Promise<void> {
  const res = await send('/auth/logout', { method: 'POST' });
  const body = res.ok ? await res.json().catch(() => null) : null;
  forgetSession();
  location.assign(body?.redirect ?? '/login');
}

// send is fetch for the API with the session: it adds the CSRF token to every
// request that can change something. After a 401 it signs in again.
export async function send(path: string, init: RequestInit = {}, fetchFn: typeof fetch = fetch): Promise<Response> {
  let res = await fetchFn(path, withToken(init));
  if (res.status === 403 && (await refusedToken(res))) {
    // A sign-in in another tab gave the session a new token.
    forgetSession();
    await loadSession(fetchFn);
    res = await fetchFn(path, withToken(init));
  }
  if (res.status === 401) {
    forgetSession();
    login();
  }
  return res;
}

function withToken(init: RequestInit): RequestInit {
  const method = (init.method ?? 'GET').toUpperCase();
  const token = csrfToken();
  if (method === 'GET' || method === 'HEAD' || !token) return init;
  const headers = new Headers(init.headers);
  headers.set('X-CSRF-Token', token);
  return { ...init, headers };
}

async function refusedToken(res: Response): Promise<boolean> {
  const body = await res.clone().json().catch(() => null);
  return body?.error === 'csrf';
}
