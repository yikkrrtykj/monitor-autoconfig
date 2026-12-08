// Thin client of the V2 API. Error handling uses only the stable,
// language-neutral error.code / error.reason (never the English message).
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly reason: string | undefined,
    readonly detail: unknown,
    readonly params?: Record<string, unknown>,
  ) {
    super(code);
  }
}

const CSRF_KEY = "monitor.csrf";

// The CSRF token is returned only at sign-in (stored hashed server-side);
// it lives in this tab's session storage, never in a cookie or URL.
export function setCsrf(token: string | null) {
  try {
    if (token) sessionStorage.setItem(CSRF_KEY, token);
    else sessionStorage.removeItem(CSRF_KEY);
  } catch {
    /* storage unavailable: writes will require signing in again */
  }
}

function csrf(): string | null {
  try {
    return sessionStorage.getItem(CSRF_KEY);
  } catch {
    return null;
  }
}

// signal: a Workspace, user or permission change aborts the requests of
// the previous scope (C-R05) so an old response never lands in a new one.
export async function api<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") {
    const c = csrf();
    if (c) headers["X-CSRF-Token"] = c;
  }
  let res: Response;
  try {
    res = await fetch(path, { method, headers, credentials: "same-origin", signal, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch (e) {
    if (signal?.aborted) throw e;
    throw new ApiError(0, "network", undefined, null);
  }
  if (res.status === 204) return undefined as T;
  const json = (await res.json().catch(() => null)) as {
    data?: T;
    error?: { code?: string; reason?: string; detail?: unknown; params?: Record<string, unknown> };
  } | null;
  if (!res.ok) {
    const e = json?.error;
    throw new ApiError(res.status, e?.code ?? "internal", e?.reason, e?.detail ?? null, e?.params);
  }
  return json?.data as T;
}

export interface Binding {
  role: string;
  workspace_id?: string;
}
export interface Principal {
  id: string;
  kind: string;
  username?: string;
  bindings: Binding[];
}
export interface Workspace {
  id: string;
  name: string;
  lifecycle?: string;
  lifecycle_generation?: number;
}
export interface Preferences {
  language?: string;
  current_workspace?: string;
}

// Per-tab session storage of small UI recovery state (pending Apply with
// its request key, tracked operation id). Failures fall back to memory.
export function loadJSON<T>(key: string): T | null {
  try {
    const v = sessionStorage.getItem(key);
    return v ? (JSON.parse(v) as T) : null;
  } catch {
    return null;
  }
}

export function storeJSON(key: string, v: unknown) {
  try {
    if (v === null || v === undefined) sessionStorage.removeItem(key);
    else sessionStorage.setItem(key, JSON.stringify(v));
  } catch {
    /* storage unavailable */
  }
}

export function requestKey(prefix: string): string {
  const b = new Uint8Array(12);
  crypto.getRandomValues(b);
  return prefix + "-" + Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}
