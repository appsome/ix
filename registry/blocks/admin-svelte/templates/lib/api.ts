// Calls to the REST routes of the API, such as /admin/jobs, in either mode of
// frontend.auth: $lib/ix/send adds what the mode needs.
import { send } from '$lib/ix/send';

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code?: string,
    readonly body?: unknown
  ) {
    super(code ? `${status} ${code}` : `the API answered ${status}`);
  }
}

type Init = Omit<RequestInit, 'body'> & { body?: BodyInit | object | null };

// ixFetch throws an ApiError when the answer is not 2xx. A plain object or an array
// as body is sent as JSON. It takes paths of this origin only, so that the cookie and the
// token never go elsewhere. The URL parser decides, because browsers read /\host and
// /<tab>/host as //host.
export async function ixFetch(path: string, init: Init = {}): Promise<Response> {
  if (!path.startsWith('/') || new URL(path, 'http://a.invalid').host !== 'a.invalid') {
    throw new Error(`ixFetch takes a path of this origin, not ${path}`);
  }
  let { body, ...rest } = init;
  const headers = new Headers(init.headers);
  if (isPlainObject(body)) {
    body = JSON.stringify(body);
    headers.set('Content-Type', 'application/json');
  }
  const res = await send(path, { ...rest, headers, body: body as BodyInit | null | undefined });
  if (!res.ok) {
    const json = await res.json().catch(() => undefined);
    throw new ApiError(res.status, typeof json?.error === 'string' ? json.error : undefined, json);
  }
  return res;
}

export async function ixJson<T>(path: string, init: Init = {}): Promise<T> {
  const res = await ixFetch(path, init);
  return (res.status === 204 ? undefined : await res.json()) as T;
}

function isPlainObject(v: unknown): v is object {
  if (v === null || typeof v !== 'object') return false;
  return Array.isArray(v) || Object.getPrototypeOf(v) === Object.prototype;
}
