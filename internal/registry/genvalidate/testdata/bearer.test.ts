import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const goto = vi.fn();
const logout = vi.fn();
vi.mock('$app/navigation', () => ({ goto }));
vi.mock('$lib/ix/auth', () => ({ getToken: () => 'tok', getTenant: () => 'acme', logout }));

type Call = { url: string; init: RequestInit };
let calls: Call[];
let answers: Response[];

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
}

beforeEach(() => {
  calls = [];
  answers = [];
  goto.mockClear();
  logout.mockClear();
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    calls.push({ url, init });
    return answers.shift() ?? json(500, {});
  }));
});
afterEach(() => vi.unstubAllGlobals());

describe('bearer', () => {
  it('sends the token and the tenant', async () => {
    const { ixJson } = await import('$lib/ix/api');
    answers.push(json(200, []));
    await ixJson('/admin/jobs/queues');
    const h = new Headers(calls[0].init.headers);
    expect([h.get('Authorization'), h.get('X-Tenant')]).toEqual(['Bearer tok', 'acme']);
  });

  it('goes to the login page after a 401', async () => {
    const { ixFetch, ApiError } = await import('$lib/ix/api');
    answers.push(json(401, { error: 'unauthorized' }));
    await expect(ixFetch('/admin/jobs/queues')).rejects.toBeInstanceOf(ApiError);
    expect(logout).toHaveBeenCalled();
    expect(goto).toHaveBeenCalledWith('/login');
  });
});
