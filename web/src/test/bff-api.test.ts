import { afterEach, describe, expect, it, vi } from 'vitest';
import { API, APIError } from '../shared/api';
import { controlledURL } from '../shared/security';

function json(value: unknown, status = 200): Response {
  return new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });
}

describe('BFF browser API mode', () => {
  afterEach(() => { document.cookie = 'drive_bff_csrf=; Max-Age=0; path=/'; });

  it('uses /drive/bff/v1, same-origin credentials, cookie CSRF and no bearer token', async () => {
    document.cookie = 'drive_bff_csrf=csrf-proof; path=/';
    const fetch = vi.fn().mockResolvedValue(json({}));
    const setItem = vi.spyOn(Storage.prototype, 'setItem');
    vi.stubGlobal('fetch', fetch);
    const api = new API({ mode: 'logto' });
    await api.post('/v1/share-requests/r/approve', {});
    const [path, init] = fetch.mock.calls[0];
    const headers = new Headers(init.headers);
    expect(path).toBe('/drive/bff/v1/share-requests/r/approve');
    expect(headers.get('Authorization')).toBeNull();
    expect(headers.get('X-CSRF-Token')).toBe('csrf-proof');
    expect(init.credentials).toBe('same-origin');
    expect(await api.authHeader()).toEqual({});
    expect((await api.unsafeHeaders())['X-CSRF-Token']).toBe('csrf-proof');
    expect(setItem).not.toHaveBeenCalled();
    setItem.mockRestore();
  });

  it('does not add CSRF to safe methods and maps upload resource paths', () => {
    const api = new API({ mode: 'logto' });
    expect(api.proxyURL('/v1/files/f/content')).toBe('/drive/bff/v1/files/f/content');
    expect(api.proxyURL('/drive/bff/v1/files/f/content')).toBe('/drive/bff/v1/files/f/content');
    expect(api.proxyURL('https://evil.example/v1/files')).toBe('https://evil.example/v1/files');
    expect(controlledURL(api.proxyURL('/v1/tus/s'))).toContain('/drive/bff/v1/tus/s');
    expect(() => controlledURL(api.proxyURL('https://evil.example/v1/files'))).toThrow();
  });

  it('invokes the unauthorized redirect hook on 401', async () => {
    const onUnauthorized = vi.fn();
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json({ error: { code: 'UNAUTHENTICATED' } }, 401)));
    const api = new API({ mode: 'logto', onUnauthorized });
    await expect(api.get('/v1/me')).rejects.toBeInstanceOf(APIError);
    expect(onUnauthorized).toHaveBeenCalledOnce();
  });

  it('keeps the v1 bearer path unchanged', async () => {
    const fetch = vi.fn().mockResolvedValue(json({}));
    vi.stubGlobal('fetch', fetch);
    const api = new API(async () => 'token');
    api.csrfToken = 'csrf';
    await api.post('/v1/files', {});
    const [path, init] = fetch.mock.calls[0];
    const headers = new Headers(init.headers);
    expect(path).toBe('/v1/files');
    expect(headers.get('Authorization')).toBe('Bearer token');
    expect(headers.get('X-CSRF-Token')).toBe('csrf');
    expect(init.credentials).toBe('include');
  });
});
