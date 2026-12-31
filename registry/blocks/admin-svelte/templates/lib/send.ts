// send is fetch for the API with the token of the browser and the tenant the admin
// has chosen. After a 401 it goes to the login page.
import { goto } from '$app/navigation';
import { getTenant, getToken, logout } from '$lib/ix/auth';

export async function send(path: string, init: RequestInit = {}, fetchFn: typeof fetch = fetch): Promise<Response> {
  const headers = new Headers(init.headers);
  const token = getToken();
  if (token) headers.set('Authorization', `Bearer ${token}`);
  const tenant = getTenant();
  if (tenant) headers.set('X-Tenant', tenant);
  const res = await fetchFn(path, { ...init, headers });
  if (res.status === 401) {
    logout();
    goto('/login');
  }
  return res;
}
