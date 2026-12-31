import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

type Call = { url: string; init: RequestInit };
let calls: Call[];
let answers: Response[];

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
}
const info = (token: string) => json(200, { subject: 's1', data: { name: 'Ada' }, csrf_token: token, expires_at: 'x' });

beforeEach(() => {
  vi.resetModules();
  calls = [];
  answers = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    calls.push({ url, init });
    return answers.shift() ?? json(500, {});
  }));
  vi.stubGlobal('location', { assign: vi.fn(), pathname: '/products', search: '?page=2' });
});
afterEach(() => vi.unstubAllGlobals());

const auth = () => import('$lib/ix/auth');
const api = () => import('$lib/ix/api');
const token = (c: Call) => new Headers(c.init.headers).get('X-CSRF-Token');

describe('session', () => {
  it('loads the session once for calls at the same time', async () => {
    const { loadSession, csrfToken } = await auth();
    answers.push(info('t1'));
    const [a, b] = await Promise.all([loadSession(), loadSession()]);
    expect(calls).toHaveLength(1);
    expect(a).toEqual({ subject: 's1', data: { name: 'Ada' }, csrfToken: 't1', expiresAt: 'x' });
    expect(b).toBe(a);
    expect(csrfToken()).toBe('t1');
  });

  it('is null without a session', async () => {
    const { loadSession } = await auth();
    answers.push(json(401, { error: 'no_session' }));
    expect(await loadSession()).toBeNull();
  });

  it('sends the token with what can change something, and not with GET', async () => {
    const { loadSession, send } = await auth();
    answers.push(info('t1'), json(200, {}), json(200, {}));
    await loadSession();
    await send('/query', { method: 'POST' });
    await send('/admin/jobs/queues');
    expect(token(calls[1])).toBe('t1');
    expect(token(calls[2])).toBeNull();
  });

  it('tries once more with the new token after a 403 csrf', async () => {
    const { loadSession, send } = await auth();
    answers.push(info('t1'), json(403, { error: 'csrf' }), info('t2'), json(403, { error: 'csrf' }));
    await loadSession();
    const res = await send('/query', { method: 'POST', body: '{}' });
    expect(res.status).toBe(403);
    expect(calls.map((c) => c.url)).toEqual(['/auth/session', '/query', '/auth/session', '/query']);
    expect(token(calls[3])).toBe('t2');
  });

  it('does not try again after another 403', async () => {
    const { send } = await auth();
    answers.push(json(403, { error: 'forbidden' }));
    expect((await send('/admin/jobs/queues', { method: 'POST' })).status).toBe(403);
    expect(calls).toHaveLength(1);
  });

  it('signs in again after a 401 and comes back', async () => {
    const { send } = await auth();
    answers.push(json(401, {}));
    await send('/query', { method: 'POST' });
    expect(location.assign).toHaveBeenCalledWith('/auth/login?return_to=%2Fproducts%3Fpage%3D2');
  });

  it('signs out with the token and opens the page of the provider', async () => {
    const { loadSession, logout } = await auth();
    answers.push(info('t1'), json(200, { redirect: 'https://id.example/logout' }));
    await loadSession();
    await logout();
    expect(calls[1].url).toBe('/auth/logout');
    expect(calls[1].init.method).toBe('POST');
    expect(token(calls[1])).toBe('t1');
    expect(location.assign).toHaveBeenCalledWith('https://id.example/logout');
  });

  it('ixFetch sends JSON, refuses other origins and reports errors', async () => {
    const { ixFetch, ixJson, ApiError } = await api();
    await expect(ixFetch('https://other.example/x')).rejects.toThrow('path of this origin');
    await expect(ixFetch('//other.example/x')).rejects.toThrow('path of this origin');
    await expect(ixFetch('/\\other.example/x')).rejects.toThrow('path of this origin');
    await expect(ixFetch('/\t/other.example/x')).rejects.toThrow('path of this origin');
    expect(calls).toHaveLength(0);

    answers.push(json(200, { ok: true }));
    expect(await ixJson('/admin/x', { method: 'POST', body: { a: 1 } })).toEqual({ ok: true });
    expect(calls[0].init.body).toBe('{"a":1}');
    expect(new Headers(calls[0].init.headers).get('Content-Type')).toBe('application/json');

    answers.push(json(409, { error: 'taken' }));
    const err = await ixFetch('/admin/x').catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect([err.status, err.code, err.body]).toEqual([409, 'taken', { error: 'taken' }]);
  });
});
