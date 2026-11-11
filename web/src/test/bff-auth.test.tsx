import { App as AntApp } from 'antd';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AuthProvider, beginBFFLogin, BFF_LOGIN_PATH, logoutNavigation, useAuth } from '../features/auth/auth';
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
  afterEach(() => {
    document.cookie = 'drive_bff_csrf=; Max-Age=0; path=/';
    sessionStorage.clear();
    localStorage.clear();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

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

  it('waits for the server logout, then navigates to the SSO logout URL', async () => {
    const calls: { url: string; init?: RequestInit }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push({ url, init });
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return json({ logged_out: true, sso_logout: true, logout_url: 'https://idp.test/oidc/session/end?client_id=web-app&state=s-1', state: 's-1' });
      throw new Error('unexpected ' + url);
    }));
    const assign = vi.spyOn(logoutNavigation, 'assign').mockImplementation(() => {});
    sessionStorage.clear();
    document.cookie = 'drive_bff_csrf=csrf-proof; path=/';
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('https://idp.test/oidc/session/end?client_id=web-app&state=s-1'));
    const logout = calls.find(call => call.url === '/drive/auth/logout')!;
    const headers = new Headers(logout.init?.headers);
    expect(logout.init?.method).toBe('POST');
    expect(logout.init?.credentials).toBe('same-origin');
    expect(headers.get('X-CSRF-Token')).toBe('csrf-proof');
    expect(headers.get('Authorization')).toBeNull();
    expect(screen.getByTestId('state')).toHaveTextContent('anon');
    expect(sessionStorage.getItem('drive_bff_logout_state')).toBe('s-1');
    expect(Array.from({ length: localStorage.length }, (_, i) => localStorage.key(i) ?? '').join()).not.toMatch(/access|refresh|id_token/i);
  });

  it('treats a logout 401 as already logged out without navigating', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return json({ error: { code: 'UNAUTHENTICATED' } }, 401);
      throw new Error('unexpected ' + url);
    }));
    const assign = vi.spyOn(logoutNavigation, 'assign').mockImplementation(() => {});
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
    expect(screen.getByTestId('error')).toBeEmptyDOMElement();
    expect(assign).not.toHaveBeenCalled();
  });

  it('keeps the login state and surfaces a retryable error when logout fails', async () => {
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
    await waitFor(() => expect(screen.getByTestId('error')).toHaveTextContent('退出失败，请重试。'));
    expect(screen.getByTestId('state')).toHaveTextContent('user');
    expect(screen.getByTestId('me')).toHaveTextContent('user-1');
  });

  it('keeps the login state when the logout request cannot be sent', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') throw new Error('network down');
      throw new Error('unexpected ' + url);
    }));
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(screen.getByTestId('error')).toHaveTextContent('退出失败，请重试。'));
    expect(screen.getByTestId('state')).toHaveTextContent('user');
  });

  it('reports a local-only logout instead of navigating without a server URL', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return json({ logged_out: true, sso_logout: false, logout_url: '', state: '' });
      throw new Error('unexpected ' + url);
    }));
    const assign = vi.spyOn(logoutNavigation, 'assign').mockImplementation(() => {});
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
    expect(screen.getByTestId('error')).toHaveTextContent('已退出本站，但身份服务未确认退出。');
    expect(assign).not.toHaveBeenCalled();
  });

  it('refuses a logout URL that is not on the identity issuer origin', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      if (url === '/drive/auth/logout') return json({ logged_out: true, sso_logout: true, logout_url: 'https://evil.test/oidc/session/end?state=s-1', state: 's-1' });
      throw new Error('unexpected ' + url);
    }));
    const assign = vi.spyOn(logoutNavigation, 'assign').mockImplementation(() => {});
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    fireEvent.click(screen.getByRole('button', { name: '退出登录' }));
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
    expect(assign).not.toHaveBeenCalled();
    expect(screen.getByTestId('error')).toHaveTextContent('已退出本站，但身份服务未确认退出。');
  });

  it('switches to the login page when another tab broadcasts a logout', async () => {
    class FakeBroadcastChannel {
      static instances: FakeBroadcastChannel[] = [];
      onmessage: ((event: { data: unknown }) => void) | null = null;
      readonly sent: unknown[] = [];
      constructor(readonly name: string) { FakeBroadcastChannel.instances.push(this); }
      postMessage(value: unknown) { this.sent.push(value); }
      close() {}
    }
    vi.stubGlobal('BroadcastChannel', FakeBroadcastChannel);
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json(me);
      throw new Error('unexpected ' + url);
    }));
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('user'));
    const channel = FakeBroadcastChannel.instances[0];
    expect(channel.name).toBe('drive-auth');
    await act(async () => { channel.onmessage?.({ data: { type: 'logged-out' } }); });
    expect(screen.getByTestId('state')).toHaveTextContent('anon');
    expect(screen.getByTestId('error')).toHaveTextContent('已在另一个标签页退出登录。');
  });

  it('shows the login page without starting an SSO login when an API call returns 401', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/drive/bff/session') return json({ issuer: 'https://idp.test/oidc', subject: 'user-1' });
      if (url === '/drive/bff/v1/me') return json({ error: { code: 'UNAUTHENTICATED' } }, 401);
      throw new Error('unexpected ' + url);
    }));
    const assign = vi.spyOn(logoutNavigation, 'assign').mockImplementation(() => {});
    render(<AntApp><AuthProvider mode="logto"><Probe /></AuthProvider></AntApp>);
    await waitFor(() => expect(screen.getByTestId('state')).toHaveTextContent('anon'));
    expect(assign).not.toHaveBeenCalled();
  });

  it('redirects login through the BFF path without touching token storage', () => {
    const assign = vi.fn();
    beginBFFLogin(assign);
    expect(assign).toHaveBeenCalledWith(BFF_LOGIN_PATH);
    expect(BFF_LOGIN_PATH).toBe('/drive/auth/login');
  });
});
