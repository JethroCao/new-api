import { execFile } from 'node:child_process';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { readReference } from '../dreamina/media-input.mjs';

const run = promisify(execFile);
const MAX_SOURCE_BYTES = 128 * 1024 * 1024;
const MAX_SOURCE_URL = 16384;
const MAX_BODY_BYTES = 192 * 1024;

export async function probeSource(url, ffprobe, signal) {
  const source = await readReference({ url, type: 'video' }, MAX_SOURCE_BYTES, signal);
  const directory = await mkdtemp(join(tmpdir(), 'ustori-upscale-'));
  try {
    const file = join(directory, 'source.' + source.extension);
    await writeFile(file, source.bytes, { mode: 0o600, signal });
    // Limit formats to the local containers recognized by readReference. In
    // particular never open an embedded URL, playlist, or MOV data reference.
    const format = source.extension === 'mp4' ? ['-f', 'mov', '-enable_drefs', '0'] : ['-f', 'matroska'];
    const { stdout } = await run(ffprobe, [
      '-v', 'error', '-protocol_whitelist', 'file', ...format, '-select_streams', 'V:0',
      '-show_entries', 'stream=duration,width,height,avg_frame_rate,r_frame_rate:format=duration',
      '-of', 'json', file,
    ], { signal, maxBuffer: 16384 });
    const metadata = JSON.parse(stdout);
    const video = metadata.streams?.[0];
    const seconds = Number(video?.duration === 'N/A' || video?.duration === undefined ? metadata.format?.duration : video.duration);
    const fps = Math.max(...[video?.avg_frame_rate, video?.r_frame_rate].map(rate => {
      const [numerator, denominator] = String(rate).split('/').map(Number);
      const value = numerator / denominator;
      return Number.isFinite(value) && value > 0 ? value : 0;
    }));
    const width = video?.width;
    const height = video?.height;
    if (!Number.isFinite(seconds) || seconds <= 0 || seconds > 300 || fps <= 0 || fps >= 60 ||
        !Number.isSafeInteger(width) || width < 1 || !Number.isSafeInteger(height) || height < 1) {
      throw new Error('Invalid source video metadata');
    }
    return { durationMs: Math.ceil(seconds * 1000), width, height, fps };
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
}

function validBatchSource(value) {
  if (typeof value !== 'string' || value.length > MAX_SOURCE_URL || !/^https:\/\//i.test(value)) return false;
  try {
    const url = new URL(value);
    return !url.username && !url.password && !url.port && !url.hash;
  } catch {
    return false;
  }
}

async function probeDurations(urls, probe, signal) {
  // Probe duplicates once, but return each occurrence in its original position.
  const sources = [...new Set(urls)];
  const durations = new Map();
  for (let i = 0; i < sources.length; i += 2) {
    signal.throwIfAborted();
    const pair = sources.slice(i, i + 2);
    // Don't release the slot while another download is still cleaning up.
    const results = await Promise.allSettled(pair.map(url => probe(url, signal)));
    for (const [index, result] of results.entries()) {
      const ms = result.value?.durationMs;
      if (!Number.isSafeInteger(ms) || ms < 1 || ms > 300000) throw new Error('Invalid reference duration');
      durations.set(pair[index], ms);
    }
  }
  return { durationsMs: urls.map(url => durations.get(url)) };
}

export function createProbeServer(probe, timeoutMs = 12000) {
  // Batch jobs cannot consume either of the existing two Upscale slots.
  const active = { single: 0, batch: 0 };
  const options = { requestTimeout: 5000, headersTimeout: 4000, connectionsCheckingInterval: 1000 };
  return createServer(options, async (request, response) => {
    const reply = (status, data) => {
      if (response.destroyed || response.writableEnded) return;
      response.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
      response.end(JSON.stringify(data));
    };
    if (request.method !== 'POST' || request.url !== '/probe') return reply(404, { error: 'Not found' });
    const tooLarge = { error: 'Probe request exceeds the size limit' };
    if (Number(request.headers['content-length']) > MAX_BODY_BYTES) return reply(413, tooLarge);
    let payload;
    let size = 0;
    try {
      const chunks = [];
      for await (const chunk of request) {
        size += chunk.length;
        if (size > MAX_BODY_BYTES) return reply(413, tooLarge);
        chunks.push(chunk);
      }
      payload = JSON.parse(Buffer.concat(chunks).toString('utf8'));
    } catch {
      return reply(400, { error: 'Invalid probe request' });
    }
    const batch = payload?.urls !== undefined;
    if (batch) {
      if (!/^application\/json(?:\s*;|$)/i.test(request.headers['content-type'] ?? '')) {
        return reply(415, { error: 'JSON required' });
      }
      const urls = payload.urls;
      if (payload.url !== undefined || !Array.isArray(urls) || urls.length < 1 || urls.length > 10 || !urls.every(validBatchSource)) {
        return reply(400, { error: 'Expected 1 to 10 public HTTPS source URLs' });
      }
    } else {
      if (size > 2 * MAX_SOURCE_URL) return reply(413, tooLarge);
      const url = payload?.url;
      if (typeof url !== 'string' || url.length > MAX_SOURCE_URL || !/^https:\/\//i.test(url)) {
        return reply(400, { error: 'A public HTTPS source URL is required' });
      }
    }

    const kind = batch ? 'batch' : 'single';
    if (active[kind] >= 2) return reply(503, { error: 'Media probe is busy' });
    active[kind]++;
    const controller = new AbortController();
    response.once('close', () => controller.abort());
    const timer = setTimeout(() => {
      controller.abort();
      if (batch) reply(504, { error: 'Media probe timed out' });
      else reply(422, { error: 'Source video could not be verified' });
    }, timeoutMs);
    try {
      const result = batch
        ? await probeDurations(payload.urls, probe, controller.signal)
        : await probe(payload.url, controller.signal);
      return reply(200, result);
    } catch {
      // Signed URLs and ffprobe diagnostics must never reach callers or logs.
      return reply(422, { error: batch ? 'Video duration unavailable' : 'Source video could not be verified' });
    } finally {
      clearTimeout(timer);
      controller.abort();
      active[kind]--;
    }
  });
}

if (process.argv[1] && fileURLToPath(import.meta.url) === resolve(process.argv[1])) {
  const port = Number(process.env.USTORI_PROBE_PORT ?? 8791);
  const ffprobe = process.env.USTORI_FFPROBE ?? 'ffprobe';
  createProbeServer((url, signal) => probeSource(url, ffprobe, signal)).listen(port, '127.0.0.1', () => {
    console.log('UStori media probe listening on 127.0.0.1:' + port);
  });
}
