import { App as AntApp } from 'antd';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AuthProvider, beginBFFLogin, BFF_LOGIN_PATH, useAuth } from '../features/auth/auth';
import { LogoutButton } from '../features/auth/LogoutButton';

const me = { id: 'user-1', display_name: 'User', scopes: ['drive.read'], quota: { used_bytes: 0, reserved_bytes: 0, limit_bytes: 1 } };

function json(value: unknown, status = 200): Response {
  return new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });
}

function Probe() {
  const auth = useAuth();
  return <div>
    <span data-testid="state">{auth.loading ? 'loading' : auth.user ? 'user' : 'anon'}</span>
    <span data-testid="subject">{auth.user?.profile.sub ?? ''}</span>
    <span data-testid="me">{auth.me?.id ?? ''}</span>
    <span data-testid="error">{auth.error}</span>
    <button onClick={() => void auth.login([])}>login</button>
    <LogoutButton />
  </div>;
}

describe('Logto BFF auth provider', () => {
  afterEach(() => { document.cookie = 'drive_bff_csrf=; Max-Age=0; path=/'; });

  it('boots from the BFF session, calls /v1/me through the proxy, and stores no tokens', async () => {
    sessionStorage.clear();
    localStorage.clear();
    const calls: { url: string; init?: RequestInit }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push({ url, init });
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1', expires_at: '2030-01-01T00:00:00Z' });
      if (url === '/drive/bff/v1/me') return json(me);
      throw new Error('unexpected ' + url);
    }));
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('subject')).toHaveTextContent('user-1'));
    expect(screen.getByTestId('me')).toHaveTextContent('user-1');
    const session = calls.find(call => call.url === '/drive/bff/session');
    expect(session?.init?.credentials).toBe('same-origin');
    const meCall = calls.find(call => call.url === '/drive/bff/v1/me');
    expect(new Headers(meCall?.init?.headers).get('Authorization')).toBeNull();
    expect(sessionStorage.length).toBe(0);
    expect(localStorage.length).toBe(0);
  });

  it('logs out with the CSRF cookie and clears local auth state', async () => {
    const calls: { url: string; init?: RequestInit }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push({ url, init });
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return new Response(null, { status: 204 });
      throw new Error('unexpected ' + url);
    }));
    document.cookie = 'drive_bff_csrf=csrf-proof; path=/';
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    const logoutButton = screen.getByRole('button', { name: '退出登录' });
    expect(logoutButton).toBeVisible();
    expect(logoutButton).toHaveTextContent('退出登录');
    fireEvent.click(logoutButton);
    await waitFor(() => expect(calls.some(call => call.url === '/drive/auth/logout')).toBe(true));
    const logout = calls.find(call => call.url === '/drive/auth/logout')!;
    const headers = new Headers(logout.init?.headers);
    expect(logout.init?.method).toBe('POST');
    expect(logout.init?.credentials).toBe('same-origin');
    expect(headers.get('X-CSRF-Token')).toBe('csrf-proof');
    expect(headers.get('Authorization')).toBeNull();
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
  });

  it('surfaces a failed logout instead of returning silently', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return new Response(null, { status: 500 });
      throw new Error('unexpected ' + url);
    }));
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
    expect(screen.getByTestId('error')).toHaveTextContent('退出请求未完成，请重新加载页面。');
  });

  it('redirects login through the BFF path without touching token storage', () => {
    const assign = vi.fn();
    beginBFFLogin(assign);
    expect(assign).toHaveBeenCalledWith(BFF_LOGIN_PATH);
    expect(BFF_LOGIN_PATH).toBe('/drive/auth/login');
  });
});
