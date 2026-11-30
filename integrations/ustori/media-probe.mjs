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

export function createProbeServer(probe) {
  let active = 0;
  return createServer({ requestTimeout: 5000, headersTimeout: 4000 }, async (request, response) => {
    const reply = (status, data) => {
      response.writeHead(status, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
      response.end(JSON.stringify(data));
    };
    if (request.method !== 'POST' || request.url !== '/probe') return reply(404, { error: 'Not found' });
    if (active >= 2) return reply(503, { error: 'Media probe is busy' });
    const signal = AbortSignal.timeout(12000);
    let payload = '';
    active++;
    try {
      for await (const chunk of request.setEncoding('utf8')) {
        payload += chunk;
        if (payload.length > 2 * MAX_SOURCE_URL) return reply(413, { error: 'Probe request exceeds the size limit' });
      }
      const url = JSON.parse(payload)?.url;
      if (typeof url !== 'string' || url.length > MAX_SOURCE_URL || !/^https:\/\//i.test(url)) {
        return reply(400, { error: 'A public HTTPS source URL is required' });
      }
      return reply(200, await probe(url, signal));
    } catch {
      // Input URLs may contain signed query strings. Return no parser,
      // transport, or subprocess details.
      return reply(422, { error: 'Source video could not be verified' });
    } finally {
      active--;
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
