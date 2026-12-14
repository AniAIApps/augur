const backendResponses: any[] = [];
jest.mock('@grafana/runtime', () => ({
  config: { appSubUrl: '/grafana', bootData: { user: { orgId: 3 } } },
  getBackendSrv: () => ({
    fetch: () => {
      const { of } = jest.requireActual('rxjs');
      return of({ data: backendResponses.shift() });
    },
  }),
  getDataSourceSrv: () => ({ getList: () => [] }),
}));

import { datasourceModelCaller, streamMessages } from './api';

const message = (text: string) => ({ id: 'm', type: 'message', role: 'assistant', model: 'x', content: [{ type: 'text', text }], stop_reason: 'end_turn' });

/** A fetch Response whose body arrives in the given chunks (split anywhere, even inside a line). */
function streamed(chunks: string[], init: { status?: number; contentType?: string } = {}): Response {
  const enc = new TextEncoder();
  let i = 0;
  return {
    ok: (init.status ?? 200) < 300,
    status: init.status ?? 200,
    headers: { get: (h: string) => (h.toLowerCase() === 'content-type' ? (init.contentType ?? 'application/x-ndjson') : null) },
    body: {
      getReader: () => ({
        read: async () => (i < chunks.length ? { done: false, value: enc.encode(chunks[i++]) } : { done: true, value: undefined }),
        releaseLock: () => undefined,
      }),
    },
    text: async () => chunks.join(''),
  } as unknown as Response;
}

const lines = (...events: unknown[]) => events.map((e) => JSON.stringify(e) + '\n').join('');

test('streams text as it arrives and resolves with the complete message', async () => {
  const seen: string[] = [];
  const requests: Array<{ url: string; init: RequestInit }> = [];
  const body = lines({ type: 'text', index: 0, text: 'Error rate ' }, { type: 'ping' }, { type: 'text', index: 0, text: 'is 2%.' }, { type: 'message', message: message('Error rate is 2%.') });
  // Split mid-line to check events are reassembled across chunks.
  const fetchImpl = async (url: string, init: RequestInit) => (requests.push({ url, init }), streamed([body.slice(0, 20), body.slice(20, 61), body.slice(61)]));
  const resp = await streamMessages('/api/datasources/uid/c/resources/messages', { messages: [] }, new AbortController().signal, (t) => seen.push(t), fetchImpl);
  expect(resp.content).toEqual([{ type: 'text', text: 'Error rate is 2%.' }]);
  expect(seen).toEqual(['Error rate ', 'Error rate is 2%.']);
  expect(requests[0].url).toBe('/grafana/api/datasources/uid/c/resources/messages');
  expect(JSON.parse(String(requests[0].init.body))).toEqual({ messages: [], stream: true });
  expect((requests[0].init.headers as Record<string, string>)['X-Grafana-Org-Id']).toBe('3');
});

test('joins text blocks with blank lines', async () => {
  const seen: string[] = [];
  const body = lines({ type: 'text', index: 0, text: 'First.' }, { type: 'text', index: 2, text: 'Second.' }, { type: 'message', message: message('x') });
  await streamMessages('/m', { messages: [] }, new AbortController().signal, (t) => seen.push(t), async () => streamed([body]));
  expect(seen[seen.length - 1]).toBe('First.\n\nSecond.');
});

test('a plain JSON answer (streaming ignored along the way) is accepted', async () => {
  const resp = await streamMessages('/m', { messages: [] }, new AbortController().signal, () => undefined, async () =>
    streamed([JSON.stringify(message('whole'))], { contentType: 'application/json' })
  );
  expect(resp.content[0]).toEqual({ type: 'text', text: 'whole' });
});

test('an error mid-stream is retried, and the partial answer is cleared first', async () => {
  const attempts = [
    streamed([lines({ type: 'text', index: 0, text: 'Half an ans' }, { type: 'error', error: { type: 'overloaded_error', message: 'Overloaded' } })]),
    streamed([lines({ type: 'text', index: 0, text: 'Done.' }, { type: 'message', message: message('Done.') })]),
  ];
  const seen: string[] = [];
  const retries: string[] = [];
  const call = datasourceModelCaller('c', (n, why) => retries.push(`${n}:${why}`), [1], { stream: true, fetchImpl: async () => attempts.shift()! });
  const resp = await call({ messages: [] }, new AbortController().signal, { onText: (t) => seen.push(t) });
  expect(resp.content[0]).toEqual({ type: 'text', text: 'Done.' });
  expect(seen).toEqual(['Half an ans', '', 'Done.']);
  expect(retries).toEqual(['1:HTTP 529']);
});

test('a stream that ends without the message is retried like a dropped connection', async () => {
  const attempts = [streamed([lines({ type: 'text', index: 0, text: 'cut' })]), streamed([lines({ type: 'message', message: message('ok') })])];
  const retries: string[] = [];
  const call = datasourceModelCaller('c', (n, why) => retries.push(`${n}:${why}`), [1], { stream: true, fetchImpl: async () => attempts.shift()! });
  await expect(call({ messages: [] }, new AbortController().signal, { onText: () => undefined })).resolves.toMatchObject({ id: 'm' });
  expect(retries).toEqual(['1:network error']);
});

test('HTTP errors before streaming keep their status and retry rules', async () => {
  const budget = streamed([JSON.stringify({ type: 'error', error: { type: 'budget_exceeded', message: 'daily budget used up' } })], { status: 429, contentType: 'application/json' });
  const call = datasourceModelCaller('c', undefined, [1, 1], { stream: true, fetchImpl: async () => budget });
  await expect(call({ messages: [] }, new AbortController().signal, { onText: () => undefined })).rejects.toThrow('HTTP 429: daily budget used up');
});

test('without stream handlers, or with streaming off, the plain request is used', async () => {
  const fetchImpl = jest.fn();
  backendResponses.push(message('plain'), message('plain again'));
  await expect(datasourceModelCaller('c', undefined, [], { stream: true, fetchImpl })({ messages: [] }, new AbortController().signal)).resolves.toMatchObject({ id: 'm' });
  await expect(datasourceModelCaller('c', undefined, [], { stream: false, fetchImpl })({ messages: [] }, new AbortController().signal, { onText: () => undefined })).resolves.toMatchObject({
    id: 'm',
  });
  expect(fetchImpl).not.toHaveBeenCalled();
});
