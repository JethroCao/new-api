import assert from 'node:assert/strict';
import { once } from 'node:events';
import { test } from 'node:test';
import { createProbeServer, probeSource } from './media-probe.mjs';

const first = 'https://media.example/a.mp4?signature=private';
const second = 'https://media.example/b.webm';
const metadata = { durationMs: 10201, width: 1280, height: 720, fps: 24 };

async function localProbe(t, probe, timeoutMs) {
  const server = createProbeServer(probe, timeoutMs).listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => new Promise(resolve => server.close(resolve)));
  return (body, headers = { 'Content-Type': 'application/json' }) => fetch('http://127.0.0.1:' + server.address().port + '/probe', {
    method: 'POST', headers,
    body: typeof body === 'string' ? body : JSON.stringify(body),
  });
}

test('Upscale keeps the single-source response, including dimensions and fps', async t => {
  const post = await localProbe(t, async url => {
    if (url !== first) throw new Error('cannot open ' + url);
    return metadata;
  });
  for (const headers of [undefined, {}]) {
    const response = await post({ url: first }, headers);
    assert.equal(response.status, 200);
    assert.deepEqual(await response.json(), metadata);
  }
  const failed = await post({ url: second });
  assert.equal(failed.status, 422);
  assert.deepEqual(await failed.json(), { error: 'Source video could not be verified' });
  const batch = await post({ urls: [first] });
  assert.deepEqual(await batch.json(), { durationsMs: [metadata.durationMs] });
});

test('durations keep reference order and duplicates, with at most two probes per batch', async t => {
  const calls = [];
  let active = 0, peak = 0;
  const post = await localProbe(t, async url => {
    calls.push(url);
    peak = Math.max(++active, peak);
    await Promise.resolve();
    active--;
    return { durationMs: url === first ? 1 : url === second ? 300000 : 1234 };
  });
  const urls = [second, first, second, ...Array(7).fill('https://media.example/c.mp4')];
  const response = await post({ urls });
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { durationsMs: [300000, 1, 300000, ...Array(7).fill(1234)] });
  assert.deepEqual(calls, [...new Set(urls)]);
  assert.ok(peak <= 2);
});

test('invalid inputs fail before any fetch', async t => {
  let calls = 0;
  const post = await localProbe(t, () => { calls++; });
  for (const urls of [null, [], first, Array(11).fill(first), [first, 3], ['http://media.example/v'],
    ['https://user:secret@media.example/v'], ['https://media.example:80/v'], ['https://media.example/v#frag'],
    ['https://media.example/' + 'a'.repeat(16384)]]) {
    assert.equal((await post({ urls })).status, 400);
  }
  assert.equal((await post('{')).status, 400);
  assert.equal((await post('x'.repeat(200000))).status, 413);
  assert.equal((await post({ url: first, urls: [second] })).status, 400);
  assert.equal((await post({ urls: [first] }, {})).status, 415);
  assert.equal((await post({ url: 'http://media.example/x' })).status, 400);
  assert.equal((await post({ url: first, padding: 'x'.repeat(32768) })).status, 413);
  assert.equal(calls, 0);
});

test('one unverified video rejects the batch without leaking diagnostics or signed URLs', async t => {
  let durationMs;
  const post = await localProbe(t, async url => {
    if (url === first) return { durationMs: 1000 };
    if (durationMs === undefined) throw new Error('private probe error for ' + first);
    return { durationMs };
  });
  for (durationMs of [undefined, '1', -1, 0, 1.2, 300001, Infinity, NaN]) {
    const response = await post({ urls: [first, second] });
    assert.equal(response.status, 422);
    assert.deepEqual(await response.json(), { error: 'Video duration unavailable' });
  }
});

test('shared source reader rejects loopback before any connection', async t => {
  const post = await localProbe(t, (url, signal) => probeSource(url, 'unused', signal));
  const response = await post({ urls: ['https://127.0.0.1/test.mp4'] });
  assert.equal(response.status, 422);
});

test('saturated AIHubKit batches leave both Upscale slots available and both pools recover', async t => {
  const pending = Promise.withResolvers();
  const batchesReady = Promise.withResolvers();
  const singlesReady = Promise.withResolvers();
  let started = 0;
  const post = await localProbe(t, () => {
    if (++started === 2) batchesReady.resolve();
    if (started === 4) singlesReady.resolve();
    return pending.promise;
  });
  const batches = [post({ urls: [first] }), post({ urls: [second] })];
  await batchesReady.promise;
  const singles = [post({ url: first }), post({ url: second })];
  try {
    // An early 503 from either single request must fail instead of hanging.
    const early = await Promise.race([singlesReady.promise, ...singles]);
    assert.equal(early, undefined);
    assert.equal((await post({ urls: [first] })).status, 503);
    assert.equal((await post({ url: first })).status, 503);
  } finally {
    pending.resolve(metadata);
  }
  for (const response of await Promise.all([...singles, ...batches])) assert.equal(response.status, 200);
  assert.equal((await post({ urls: [first] })).status, 200);
  assert.equal((await post({ url: first })).status, 200);
});

test('deadline preserves Upscale errors and stops pending batches', async t => {
  const calls = [];
  const post = await localProbe(t, (url, signal) => new Promise((_, reject) => {
    calls.push(signal);
    signal.addEventListener('abort', () => reject(signal.reason), { once: true });
  }), 100);
  const [single, response] = await Promise.all([
    post({ url: first }),
    post({ urls: [first, second, 'https://media.example/c.mp4'] }),
  ]);
  assert.equal(single.status, 422);
  assert.deepEqual(await single.json(), { error: 'Source video could not be verified' });
  assert.equal(response.status, 504);
  assert.equal(calls.length, 3);
  assert.ok(calls.every(signal => signal.aborted));
});
