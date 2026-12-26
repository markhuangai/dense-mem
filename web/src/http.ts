export class ApiError extends Error {
  status: number;
  readonly correlation_id?: string;

  constructor(status: number, message: string, correlationID?: string,
    readonly reason_code?: string, readonly next_action?: string, readonly remediation?: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.correlation_id = correlationID;
  }
}

export type JsonRequestOptions = {
  method?: string;
  body?: unknown;
  headers?: Record<string, string>;
  signal?: AbortSignal;
  token?: string;
  credentials?: RequestCredentials;
  cache?: RequestCache;
  validateHeaders?: (headers: Headers) => void;
  csrf?: {
    cookieName: string;
    headerName: string;
  };
};

export async function requestJson<T>(url: string, options: JsonRequestOptions = {}): Promise<T> {
  const method = options.method ?? "GET";
  const headers: Record<string, string> = {
    ...options.headers,
    "Content-Type": "application/json",
  };

  if (options.token) {
    headers.Authorization = `Bearer ${options.token}`;
  } else if (options.csrf && method !== "GET" && method !== "HEAD") {
    const csrf = readCookie(options.csrf.cookieName);
    if (csrf) {
      headers[options.csrf.headerName] = csrf;
    }
  }

  const response = await fetch(url, {
    method,
    headers,
    credentials: options.credentials,
    cache: options.cache,
    signal: options.signal,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });

  const text = await response.text();
  let payload: unknown = null;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      if (response.ok) {
        throw new ApiError(response.status, "Invalid JSON response");
      }
      payload = null;
    }
  }

  if (!response.ok) {
    const id = payload && typeof payload === "object" && "correlation_id" in payload ? payload.correlation_id : undefined;
    const correlationID = typeof id === "string" && id.length <= 128 ? id : undefined;
    const guidance = (key: string) => {
      const value = payload && typeof payload === "object" ? (payload as Record<string, unknown>)[key] : null;
      return typeof value === "string" ? value : undefined;
    };
    throw new ApiError(response.status, errorMessage(payload, response.statusText), correlationID,
      guidance("reason_code"), guidance("next_action"), guidance("remediation"));
  }

  options.validateHeaders?.(response.headers);
  return payload as T;
}

export type PagedList<T> = {
  data: T[];
  pagination: { limit: number; offset: number; total: number };
};

const COLLECT_PAGE_SIZE = 100;

// collectAllPages walks a paged list endpoint to its end, so a caller never
// presents the first page as the whole list.
export async function collectAllPages<T extends { id: string }>(
  loadPage: (limit: number, offset: number) => Promise<PagedList<T>>,
  signal?: AbortSignal,
): Promise<PagedList<T>> {
  const byID = new Map<string, T>();
  let offset = 0;
  let total = 0;
  for (;;) {
    signal?.throwIfAborted();
    const page = await loadPage(COLLECT_PAGE_SIZE, offset);
    total = page.pagination.total;
    for (const item of page.data) byID.set(item.id, item);
    offset = page.pagination.offset + page.data.length;
    if (page.data.length === 0 || offset >= total) break;
  }
  return { data: [...byID.values()], pagination: { limit: COLLECT_PAGE_SIZE, offset: 0, total } };
}

export function isAbortError(error: unknown): boolean {
  return error instanceof DOMException && error.name === "AbortError";
}

export function readCookie(name: string): string {
  const prefix = `${name}=`;
  return document.cookie
    .split(";")
    .map((part) => part.trim())
    .find((part) => part.startsWith(prefix))
    ?.slice(prefix.length) ?? "";
}

function errorMessage(payload: unknown, fallback: string): string {
  if (payload && typeof payload === "object") {
    const record = payload as Record<string, unknown>;
    if (typeof record.message === "string") {
      return record.message;
    }
    if (typeof record.error === "string") {
      return record.error;
    }
  }
  return fallback || "Request failed";
}
