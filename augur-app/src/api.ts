import { config, getBackendSrv, getDataSourceSrv, FetchError } from '@grafana/runtime';
import { Observable } from 'rxjs';
import { DataSourceInfo, GrafanaHttp, MessagesRequest, MessagesResponse, ModelCaller, StreamHandlers } from './agent/types';
import { CLAUDE_DS_TYPE } from './constants';

/**
 * Runs fn with an abort handler that is removed again as soon as the operation settles, so a
 * long-lived AbortSignal (one per multi-minute investigation) doesn't accumulate listeners.
 */
export function withAbort<T>(signal: AbortSignal | undefined, start: (settle: { resolve: (v: T) => void; reject: (e: unknown) => void }) => () => void): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    if (signal?.aborted) {
      reject(new DOMException('Aborted', 'AbortError'));
      return;
    }
    let cancel: (() => void) | undefined;
    let settled = false;
    const onAbort = () => {
      if (!settled) {
        settled = true;
        cancel?.();
        reject(new DOMException('Aborted', 'AbortError'));
      }
    };
    const done = <A extends unknown[]>(fn: (...a: A) => void) => (...a: A) => {
      if (!settled) {
        settled = true;
        signal?.removeEventListener('abort', onAbort);
        fn(...a);
      }
    };
    signal?.addEventListener('abort', onAbort, { once: true });
    cancel = start({ resolve: done(resolve), reject: done(reject) });
    if (settled) {
      cancel();
    }
  });
}

function toPromise<T>(obs: Observable<{ data: T }>, signal?: AbortSignal): Promise<T> {
  return withAbort<T>(signal, ({ resolve, reject }) => {
    const sub = obs.subscribe({ next: (r) => resolve(r.data), error: reject });
    return () => sub.unsubscribe();
  });
}

/** Grafana HTTP API as the signed-in user (session cookie); errors are returned to the agent, not toasted. */
export const grafanaHttp: GrafanaHttp = {
  get: (url, params, signal) =>
    toPromise(getBackendSrv().fetch({ url, method: 'GET', params: clean(params), showErrorAlert: false, showSuccessAlert: false }), signal),
  post: (url, body, signal, headers) =>
    toPromise(getBackendSrv().fetch({ url, method: 'POST', data: body, headers, showErrorAlert: false, showSuccessAlert: false }), signal),
};

/** Drops empty query parameters (undefined, null, ''), keeping the value types. */
export function clean<P extends Record<string, unknown>>(params?: P): Partial<P> | undefined {
  if (!params) {
    return undefined;
  }
  const out: Partial<P> = {};
  for (const [k, v] of Object.entries(params) as Array<[keyof P, P[keyof P]]>) {
    if (v !== undefined && v !== null && v !== '') {
      out[k] = v;
    }
  }
  return out;
}

export function listDataSources(): DataSourceInfo[] {
  return getDataSourceSrv()
    .getList({ all: true })
    .map((d) => ({ uid: d.uid, name: d.name, type: d.type, isDefault: d.isDefault }));
}

export function listClaudeDataSources(): DataSourceInfo[] {
  return getDataSourceSrv()
    .getList({ all: true, type: CLAUDE_DS_TYPE })
    .map((d) => ({ uid: d.uid, name: d.name, type: d.type, isDefault: d.isDefault }));
}

export interface ClaudeDsConfig {
  defaultModel: string;
  /** Models this user may pick: discovered from the endpoint for their credentials, or configured. */
  models: string[];
  modelNames?: Record<string, string>;
  modelSource?: 'endpoint' | 'config';
  modelWarning?: string;
  maxTokens: number;
  authMethod: string;
  mcpServers?: string[];
  /** The datasource streams answers when asked (false or missing: an older datasource, or turned off). */
  streaming?: boolean;
}

export function getClaudeConfig(uid: string): Promise<ClaudeDsConfig> {
  return grafanaHttp.get<ClaudeDsConfig>(`/api/datasources/uid/${encodeURIComponent(uid)}/resources/config`);
}

const RETRYABLE_STATUS = new Set([0, -1, 408, 425, 429, 500, 502, 503, 504, 529]);
const BACKOFF_MS = [2_000, 5_000, 10_000, 20_000];

function sleep(ms: number, signal: AbortSignal) {
  return withAbort<void>(signal, ({ resolve }) => {
    const t = setTimeout(() => resolve(), ms);
    return () => clearTimeout(t);
  });
}

/**
 * Backoff with jitter (±50%): the lead agent and up to four sub-agents may hit the same overloaded
 * gateway at once, and identical delays would make them retry in lockstep.
 */
export function jittered(ms: number, random: () => number = Math.random): number {
  return Math.round(ms * (0.5 + random()));
}

/** HTTP status a failure reported inside an answer stream is treated as, for the retry rules below. */
const STREAM_ERROR_STATUS: Record<string, number> = {
  overloaded_error: 529,
  api_error: 500,
  rate_limit_error: 429,
  timeout: 504,
  stream_interrupted: 502,
  invalid_upstream_response: 502,
  upstream_error: 502,
  response_too_large: 413,
};

type Fetch = (url: string, init: RequestInit) => Promise<Response>;

/** Rejects like backendSrv does ({ status, data }), so streamed and plain calls share the retry rules. */
function httpError(status: number, data: unknown) {
  const message = (data as any)?.error?.message ?? (data as any)?.message ?? `HTTP ${status}`;
  return Object.assign(new Error(message), { status, data });
}

/**
 * Calls the datasource's /messages with stream: true and reads its newline-delimited JSON events:
 * text as it is written, then the complete message (see stream.go in the datasource). A datasource
 * or gateway that answers with plain JSON instead is handled too.
 */
export async function streamMessages(
  path: string,
  req: MessagesRequest,
  signal: AbortSignal,
  onText: StreamHandlers['onText'],
  fetchImpl: Fetch = (u, i) => fetch(u, i)
): Promise<MessagesResponse> {
  const headers: Record<string, string> = { 'Content-Type': 'application/json', Accept: 'application/x-ndjson, application/json' };
  const orgId = config?.bootData?.user?.orgId;
  if (orgId) {
    headers['X-Grafana-Org-Id'] = String(orgId);
  }
  const resp = await fetchImpl(`${config?.appSubUrl ?? ''}${path}`, {
    method: 'POST',
    body: JSON.stringify({ ...req, stream: true }),
    headers,
    credentials: 'same-origin',
    signal,
  });
  const contentType = resp.headers.get('Content-Type') ?? '';
  if (!resp.ok || !contentType.includes('ndjson') || !resp.body) {
    const text = await resp.text();
    let data: unknown = text;
    try {
      data = JSON.parse(text);
    } catch {
      // not JSON: the caller reports what came back
    }
    if (!resp.ok) {
      throw httpError(resp.status, data);
    }
    return data as MessagesResponse;
  }

  const texts: string[] = [];
  let message: MessagesResponse | undefined;
  const handle = (line: string) => {
    if (!line.trim()) {
      return;
    }
    let ev: any;
    try {
      ev = JSON.parse(line);
    } catch {
      throw httpError(502, { error: { type: 'invalid_stream', message: `Unreadable event in the answer stream: ${line.slice(0, 120)}` } });
    }
    switch (ev?.type) {
      case 'text':
        texts[ev.index ?? 0] = (texts[ev.index ?? 0] ?? '') + (ev.text ?? '');
        onText(texts.filter((t) => t && t.trim()).join('\n\n'));
        break;
      case 'message':
        message = ev.message;
        break;
      case 'error':
        throw httpError(STREAM_ERROR_STATUS[ev.error?.type] ?? 502, { error: ev.error });
    }
  };

  const reader = resp.body.getReader();
  const decoder = new TextDecoder();
  let buffered = '';
  try {
    while (true) {
      const { done, value } = await reader.read();
      buffered += decoder.decode(value, { stream: !done });
      let nl: number;
      while ((nl = buffered.indexOf('\n')) >= 0) {
        handle(buffered.slice(0, nl));
        buffered = buffered.slice(nl + 1);
      }
      if (done) {
        break;
      }
    }
    handle(buffered);
  } finally {
    reader.releaseLock?.();
  }
  if (!message) {
    // Status 0 is a network error: retried like a dropped connection.
    throw httpError(0, { error: { type: 'stream_interrupted', message: 'The answer stream ended before the answer was complete' } });
  }
  return message;
}

export interface ModelCallerOptions {
  /** Stream answers (the datasource reports whether it can). */
  stream?: boolean;
  fetchImpl?: Fetch;
}

/**
 * Model caller that goes through the Claude datasource proxy (credentials are added server-side).
 * Transient failures (network drop after laptop sleep, 429, 5xx, overloaded) are retried with backoff.
 */
export function datasourceModelCaller(
  uid: string,
  onRetry?: (attempt: number, reason: string) => void,
  backoff = BACKOFF_MS,
  options: ModelCallerOptions = {}
): ModelCaller {
  const path = `/api/datasources/uid/${encodeURIComponent(uid)}/resources/messages`;
  return async (req: MessagesRequest, signal: AbortSignal, stream?: StreamHandlers): Promise<MessagesResponse> => {
    for (let attempt = 0; ; attempt++) {
      try {
        const resp =
          stream && options.stream
            ? await streamMessages(path, req, signal, stream.onText, options.fetchImpl)
            : await grafanaHttp.post<MessagesResponse>(path, req, signal);
        // Never treat something that isn't a model response as an (empty) answer.
        if (!resp || typeof resp !== 'object' || !Array.isArray((resp as { content?: unknown }).content)) {
          const preview = typeof resp === 'string' ? (resp as string).replace(/\s+/g, ' ').slice(0, 160) : JSON.stringify(resp)?.slice(0, 160);
          throw Object.assign(new Error(`Unexpected response from the model datasource${preview ? `: ${preview}` : ''}`), { unexpected: true });
        }
        return resp;
      } catch (e) {
        if (signal.aborted || (e as { unexpected?: boolean })?.unexpected) {
          throw e;
        }
        const fe = e as FetchError<any>;
        const status = typeof fe?.status === 'number' ? fe.status : 0;
        const msg = fe?.data?.error?.message ?? fe?.data?.message ?? (e as Error)?.message ?? 'request failed';
        // A spent daily budget won't come back by retrying (rate and concurrency limits will).
        const final = fe?.data?.error?.type === 'budget_exceeded';
        // A partial answer from a failed attempt must not stay on screen.
        stream?.onText('');
        if (RETRYABLE_STATUS.has(status) && !final && attempt < backoff.length && !/prompt is too long|context/i.test(msg)) {
          onRetry?.(attempt + 1, status ? `HTTP ${status}` : 'network error');
          await sleep(jittered(backoff[attempt]), signal);
          continue;
        }
        throw new Error(`${status > 0 ? `HTTP ${status}: ` : ''}${msg}`);
      }
    }
  };
}
