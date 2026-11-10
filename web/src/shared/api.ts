import { controlledURL } from './security';
import { normalizeResponse } from '../features/files/normalize';
export interface APIErrorBody { code?: string; message?: string; operation_id?: string; current_version_id?: string; current_metadata_revision?: number; required_scope?: string; details?: { reason?: string; upload_id?: string; expected_size?: number; expires_at?: string } }
export class APIError extends Error {
  constructor(public status: number, public detail: APIErrorBody, public retryAfter?: string | null) { super(detail.message || `请求失败 (${status})`); }
  get code() { return this.detail.code ?? 'UNKNOWN_ERROR'; }
}
const messages: Record<string, string> = {
  UNAUTHENTICATED: '登录已过期，请重新授权。',
  INSUFFICIENT_SCOPE: '当前授权不包含这个操作。请重新登录并选择所需权限。',
  ACCESS_DENIED: '没有访问权限，或账号已停用。',
  NOT_FOUND: '资源不存在或不可访问。',
  VERSION_CONFLICT: '文件已被其他操作更新。请刷新后重新修改，不会覆盖新内容。',
  PATH_CONFLICT: '目标位置已有同名项目。请选择其他名称或目录，不会覆盖已有文件。',
  OPERATION_PENDING: '上一次操作结果仍在确认中，请查看操作状态，不要重复上传。',
  IDEMPOTENCY_CONFLICT: '这个重试标识已用于不同的请求，请刷新后重试。',
  UPLOAD_TOO_LARGE: '文件超过原件上传上限，尚未上传。',
  QUOTA_EXCEEDED: '个人逻辑配额不足。回收站仍计入配额，删除不会释放额度。',
  INVALID_PATH: '路径不合法。请使用有效目录和不含斜线的文件名。',
  RATE_LIMITED: '请求过于频繁，请稍后重试。',
  DEPENDENCY_UNAVAILABLE: '依赖服务暂时不可用。已提交的原件不会因此丢失，请稍后刷新。',
  INTERACTIVE_SESSION_REQUIRED: '分享批准需要当前网页的交互式登录，请重新登录。',
  CONFIRMATION_REQUIRED: '分享批准需要当前网页的安全会话与明确确认。请重新登录。',
  CONFIRMATION_EXPIRED: '此分享确认请求已过期，请重新创建。',
  INVALID_ARGUMENT: '请求参数无效，请检查名称、权限和目标位置。',
  CSRF_INVALID: '安全会话已失效，请重新登录后确认。',
};
export function errorText(error: unknown): string {
  if (error instanceof APIError) {
    const message = messages[error.code] ?? `操作失败（${error.code}）`;
    return `${message}${error.detail.required_scope ? ` 所需权限：${error.detail.required_scope}` : ''}${error.status === 429 && error.retryAfter ? ` 建议等待 ${error.retryAfter} 秒。` : ''}`;
  }
  if (error instanceof Error && error.name === 'AbortError') return '请求已取消。';
  return '网络请求失败，请检查连接后重试。';
}
export type BrowserAuthMode = 'keycloak' | 'logto';
export interface BFFAuthOptions { mode: 'logto'; onUnauthorized?: () => void }
type AuthSource = (() => Promise<string>) | BFFAuthOptions;
function cookie(name: string): string {
  for (const part of document.cookie.split(';')) {
    const [key, ...rest] = part.trim().split('=');
    if (key === name) {
      try { return decodeURIComponent(rest.join('=')); } catch { return ''; }
    }
  }
  return '';
}
export class API {
  csrfToken = '';
  readonly mode: BrowserAuthMode;
  private token?: () => Promise<string>;
  private onUnauthorized?: () => void;
  constructor(auth: AuthSource) {
    if (typeof auth === 'function') {
      this.mode = 'keycloak';
      this.token = auth;
    } else {
      this.mode = 'logto';
      this.onUnauthorized = auth.onUnauthorized;
    }
  }
  get credentials(): RequestCredentials { return this.mode === 'logto' ? 'same-origin' : 'include'; }
  /** Map a business /v1 path onto the BFF prefix; never map external URLs. */
  proxyURL(raw: string): string {
    if (this.mode !== 'logto') return raw;
    const url = new URL(raw, window.location.origin);
    if (url.origin !== window.location.origin) return raw;
    if (url.pathname === '/drive/bff/v1' || url.pathname.startsWith('/drive/bff/v1/')) return raw;
    if (!url.pathname.startsWith('/v1/')) return raw;
    url.pathname = '/drive/bff' + url.pathname;
    return /^[a-zA-Z][a-zA-Z\d+.-]*:/.test(raw) ? url.href : url.pathname + url.search;
  }
  private csrf(): string { return this.mode === 'logto' ? cookie('drive_bff_csrf') : this.csrfToken; }
  private jsonHeaders(options: RequestInit, csrf: string): Headers {
    const headers = new Headers(options.headers);
    if (options.body) headers.set('Content-Type', 'application/json');
    if (csrf && options.method && !['GET', 'HEAD', 'OPTIONS'].includes(options.method.toUpperCase())) headers.set('X-CSRF-Token', csrf);
    if (this.mode === 'logto') {
      headers.delete('Authorization');
      headers.delete('Cookie');
    }
    return headers;
  }
  async request<T>(path: string, options: RequestInit = {}): Promise<T> {
    if (!path.startsWith('/v1/') || path.startsWith('//')) throw new Error('无效 API 路径');
    const csrf = this.csrf();
    const headers = this.jsonHeaders(options, csrf);
    if (this.mode === 'keycloak') headers.set('Authorization', `Bearer ${await this.token!()}`);
    const response = await fetch(this.mode === 'logto' ? '/drive/bff' + path : path, {
      ...options, headers, credentials: this.credentials, cache: 'no-store', referrerPolicy: 'no-referrer',
    });
    if (!response.ok) {
      if (this.mode === 'logto' && response.status === 401) this.onUnauthorized?.();
      const body = await response.json().catch(() => ({}));
      throw new APIError(response.status, body.error ?? body, response.headers.get('Retry-After'));
    }
    if (response.status === 204) return undefined as T;
    return normalizeResponse(path, await response.json()) as T;
  }
  get<T>(path: string, signal?: AbortSignal) { return this.request<T>(path, { signal }); }
  post<T>(path: string, value: unknown = {}, signal?: AbortSignal) { return this.request<T>(path, { method: 'POST', body: JSON.stringify(value), signal }); }
  patch<T>(path: string, value: unknown) { return this.request<T>(path, { method: 'PATCH', body: JSON.stringify(value) }); }
  delete<T>(path: string, value: unknown) { return this.request<T>(path, { method: 'DELETE', body: JSON.stringify(value) }); }
  async binary(path: string, signal?: AbortSignal): Promise<Response> {
    const url = controlledURL(this.proxyURL(path));
    const headers: Record<string, string> = this.mode === 'keycloak' ? { Authorization: `Bearer ${await this.token!()}` } : {};
    const result = await fetch(url, { headers, credentials: this.credentials, referrerPolicy: 'no-referrer', cache: 'no-store', signal });
    if (!result.ok) {
      if (this.mode === 'logto' && result.status === 401) this.onUnauthorized?.();
      const body = await result.json().catch(() => ({}));
      throw new APIError(result.status, body.error ?? body);
    }
    return result;
  }
  async authHeader(): Promise<Record<string, string>> {
    if (this.mode === 'logto') return {};
    return { Authorization: `Bearer ${await this.token!()}` };
  }
  async unsafeHeaders(): Promise<Record<string, string>> {
    const headers = await this.authHeader();
    if (this.mode === 'logto') {
      const csrf = this.csrf();
      if (csrf) headers['X-CSRF-Token'] = csrf;
    }
    return headers;
  }
}
export function query(params: Record<string, string | number | null | undefined>): string {
  const p = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => { if (value !== undefined && value !== null && value !== '') p.set(key, String(value)); });
  return p.size ? `?${p}` : '';
}
