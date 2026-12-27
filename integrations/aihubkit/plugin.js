const MODEL = "happywan_k1";
const RESOLUTIONS = ["480p", "720p", "1080p"];
const SIZES = {
  "854x480": ["480p", "16:9"], "480x854": ["480p", "9:16"],
  "1280x720": ["720p", "16:9"], "720x1280": ["720p", "9:16"],
  "1920x1080": ["1080p", "16:9"], "1080x1920": ["1080p", "9:16"],
};
const MEDIA = { image: "referenceImages", video: "referenceVideos", audio: "referenceAudios" };
const LIMITS = { referenceImages: 50, referenceVideos: 10, referenceAudios: 10 };
const PROOF = "_aihubkit_probe";
const FIELDS = [
  "model", "prompt", "duration", "seconds", "resolution", "size", "ratio", "aspect_ratio", "n", "mode",
  "references", "input_reference", "images", "videos", "audios", ...Object.values(MEDIA), PROOF,
];
const probeKey = {
  type: "string", format: "password", minLength: 32, maxLength: 128,
  title: { en: "Media probe signing key", zh: "媒体探测签名密钥" },
};

export const meta = {
  apiVersion: 1,
  key: "aihubkit",
  name: "AIHubKit HappyWan",
  icon: "text:AH",
  version: "1.0.0",
  author: { name: "Nexora" },
  description: { en: "HappyWan K1 video generation through AIHubKit", zh: "通过 AIHubKit 生成 HappyWan K1 视频" },
  baseUrl: "https://apitoken.aihubkit.com",
  website: "https://token.aihubkit.com",
  auth: "api_key",
  models: [MODEL],
  protocols: ["openai_video"],
  fetchMode: "per_task",
  scope: { models: [MODEL] },
  configSchema: { type: "object", properties: {
    probeUrl: { type: "string", format: "url", default: "http://127.0.0.1:8791/probe", title: { en: "Reference video probe endpoint", zh: "参考视频时长探测地址" } },
    probeKey,
  } },
  channelConfig: { type: "object", properties: { probeKey } },
  usageSchema: {
    seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } },
    input_video_seconds: { type: "number", unit: "second", description: { en: "Reference video unit price", zh: "参考视频单价" } },
    resolution: { enum: RESOLUTIONS, description: { en: "Output video resolution", zh: "输出视频分辨率" } },
  },
  usageExamples: [
    { label: "480p", facts: { seconds: 4, input_video_seconds: 0, resolution: "480p" } },
    { label: "720p", facts: { seconds: 8, input_video_seconds: 5, resolution: "720p" } },
    { label: "1080p", facts: { seconds: 45, input_video_seconds: 0, resolution: "1080p" } },
  ],
};

function durationSeconds(value) {
  if (typeof value === "string" && /^[1-9]\d?$/.test(value)) value = Number(value);
  return Number.isSafeInteger(value) && value >= 4 && value <= 45 ? value : null;
}

function resolveField(primary, alias, name) {
  if (primary !== undefined && alias !== undefined && primary !== alias) throw new Error("Conflicting " + name + " values");
  return primary === undefined ? alias : primary;
}

function referenceURL(url) {
  if (typeof url !== "string" || url.length > 16384 || /[\s\\#\x00-\x1f\x7f]/.test(url) ||
      !/^https:\/\/(?:[a-z0-9-]+\.)+[a-z][a-z0-9-]*(?::443)?(?:[/?].*)?$/i.test(url)) {
    throw new Error("References must be public HTTPS URLs without credentials");
  }
  return url;
}

function normalizeInput(ctx, req) {
  if (!req || typeof req !== "object" || Array.isArray(req)) throw new Error("A JSON object is required");
  if ((ctx.upstreamModel || ctx.model) !== MODEL || (req.model !== undefined && req.model !== MODEL)) {
    throw new Error("AIHubKit only supports happywan_k1");
  }
  for (const key of Object.keys(req)) {
    if (!FIELDS.includes(key)) throw new Error("Unsupported happywan_k1 request field: " + key);
  }
  if (req.n !== undefined && req.n !== 1) throw new Error("n must be 1");
  if (typeof req.prompt !== "string" || !req.prompt.trim()) throw new Error("prompt is required");
  const duration = durationSeconds(req.duration === undefined ? req.seconds : req.duration);
  if (!duration || (req.seconds !== undefined && durationSeconds(req.seconds) !== duration)) {
    throw new Error("duration and seconds must specify the same integer between 4 and 45");
  }
  let resolution = typeof req.resolution === "string" ? req.resolution.toLowerCase() : req.resolution;
  let ratio = resolveField(req.ratio, req.aspect_ratio, "ratio");
  if (req.size !== undefined) {
    if (typeof req.size !== "string" || !Object.hasOwn(SIZES, req.size)) throw new Error("Unsupported video size");
    const size = SIZES[req.size];
    resolution = resolveField(resolution, size[0], "resolution");
    ratio = resolveField(ratio, size[1], "ratio");
  }
  if (!RESOLUTIONS.includes(resolution)) throw new Error("resolution must be 480p, 720p or 1080p");
  const input = { model: MODEL, prompt: req.prompt, duration, resolution };
  if (ratio !== undefined) {
    if (!["16:9", "9:16", "1:1", "4:3", "3:4", "21:9", "adaptive"].includes(ratio)) throw new Error("Invalid ratio");
    input.ratio = ratio;
  }

  if (req.references !== undefined) {
    if (!Array.isArray(req.references) || req.references.length > 70) throw new Error("Invalid references array");
    for (const ref of req.references) {
      if (typeof ref?.type !== "string" || !Object.hasOwn(MEDIA, ref.type) ||
          Object.keys(ref).some(k => k !== "type" && k !== "url")) throw new Error("Use references with type and url");
      (input[MEDIA[ref.type]] ||= []).push(referenceURL(ref.url));
    }
  }
  if (req.input_reference !== undefined) {
    if (req.references !== undefined) throw new Error("Use only one reference format");
    input.referenceImages = [referenceURL(req.input_reference)];
  }
  for (const [type, field] of Object.entries(MEDIA)) {
    const urls = req[field] === undefined ? req[type + "s"] : req[field];
    if (urls !== undefined) {
      if (req.references !== undefined || req.input_reference !== undefined ||
          (req[field] !== undefined && req[type + "s"] !== undefined)) throw new Error("Use only one reference format");
      if (!Array.isArray(urls) || urls.length > LIMITS[field]) throw new Error("Invalid " + field + " array");
      if (urls.length) input[field] = urls.map(referenceURL);
    }
    if (input[field]?.length > LIMITS[field]) throw new Error("Too many " + field);
  }
  const hasMedia = input.referenceImages || input.referenceVideos || input.referenceAudios;
  if (req.mode !== undefined && req.mode !== (hasMedia ? "m2v" : "t2v")) throw new Error("mode does not match the reference media");
  return input;
}

// Only ingress may probe external media. Bind the measurement to the final
// outbound fields so overrides cannot silently invalidate the reserved usage.
function signature(key, input, durationMs, issuedAt) {
  return utils.hmacSHA256(JSON.stringify([MODEL, input.referenceVideos, input.duration, input.resolution, durationMs, issuedAt]), key);
}

export function ingress(ctx, request) {
  if (ctx.format !== "task" || (ctx.upstreamModel || ctx.model) !== MODEL) return { action: "continue" };
  const reject = message => ({ action: "reject", code: "aihubkit.reference_video", message });
  let input;
  try {
    input = normalizeInput(ctx, request.body);
  } catch (err) {
    return reject(err.message);
  }
  const urls = input.referenceVideos;
  if (!urls) return { action: "continue" };
  const { probeUrl, probeKey: key } = ctx.config || {};
  if (!probeUrl || typeof key !== "string" || key.length < 32) return reject("Configure the AIHubKit reference video probe");
  let reply;
  try {
    reply = utils.fetch({ method: "POST", url: probeUrl, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ urls }) });
  } catch {
    return reject("Reference video probe unavailable");
  }
  const durations = reply.body?.durationsMs;
  if (reply.status !== 200 || !Array.isArray(durations) || durations.length !== urls.length ||
      !durations.every(ms => Number.isSafeInteger(ms) && ms > 0 && ms <= 300000)) {
    return reject("Could not verify all reference video durations");
  }
  const durationMs = durations.reduce((total, ms) => total + ms, 0);
  const issuedAt = utils.unixNow();
  const value = { durationMs, issuedAt, signature: signature(key, input, durationMs, issuedAt) };
  return { action: "continue", effects: [{ type: "json.patch", ops: [{ op: "add", path: "/" + PROOF, value }] }] };
}

function referenceSeconds(ctx, input) {
  if (!input.referenceVideos) return 0;
  const key = ctx.config?.probeKey;
  if (typeof key !== "string" || key.length < 32) throw new Error("Configure reference video verification on the AIHubKit channel");
  const proof = ctx.requestBody[PROOF];
  const now = utils.unixNow();
  const count = input.referenceVideos.length;
  if (!Number.isSafeInteger(proof?.durationMs) || proof.durationMs < count || proof.durationMs > count * 300000 ||
      !Number.isSafeInteger(proof.issuedAt) || proof.issuedAt > now + 5 || now - proof.issuedAt > 120 ||
      typeof proof.signature !== "string" || !/^[a-f0-9]{64}$/.test(proof.signature)) {
    throw new Error("A verified reference video duration is required");
  }
  const expected = signature(key, input, proof.durationMs, proof.issuedAt);
  let mismatch = 0;
  for (let i = 0; i < expected.length; i++) mismatch |= expected.charCodeAt(i) ^ proof.signature.charCodeAt(i);
  if (mismatch) throw new Error("Reference video duration proof does not match this request");
  // Preserve measured milliseconds. AIHubKit has not specified a rounding rule.
  return proof.durationMs / 1000;
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") throw new Error("Configure a task usage billing expression for happywan_k1");
  const input = normalizeInput(ctx, ctx.requestBody);
  return { seconds: input.duration, input_video_seconds: referenceSeconds(ctx, input), resolution: input.resolution };
}

function videosURL(ctx) {
  return ctx.baseUrl.replace(/\/+$/, "") + "/v1/videos";
}

export function buildSubmitRequest(ctx) {
  const body = normalizeInput(ctx, ctx.requestBody);
  referenceSeconds(ctx, body);
  return {
    method: "POST", url: videosURL(ctx),
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" }, body,
  };
}

function receiptID(body) {
  const id = body?.id ?? body?.task_id;
  if (typeof id !== "string" || !/^[A-Za-z0-9_-]{1,128}$/.test(id) ||
      (body.task_id !== undefined && body.task_id !== id)) return null;
  return id;
}

export function parseSubmitResponse(ctx, response) {
  const taskId = receiptID(response.body);
  if (!taskId) throw new Error("AIHubKit did not return a valid task ID");
  const { resolution } = normalizeInput(ctx, ctx.requestBody);
  return { taskId, taskData: { status: response.body.status }, state: { resolution } };
}

export function buildQueryRequest(ctx) {
  return { method: "GET", url: videosURL(ctx) + "/" + encodeURIComponent(ctx.taskId), headers: { Authorization: "Bearer " + ctx.apiKey } };
}

export function parseTaskResult(ctx, body, response) {
  if (response?.status && (response.status < 200 || response.status >= 300)) {
    return { status: "UNKNOWN", reason: "AIHubKit video query returned HTTP " + response.status };
  }
  if (!ctx.taskId || receiptID(body) !== ctx.taskId || (body.model && body.model !== MODEL)) {
    return { status: "UNKNOWN", reason: "AIHubKit video receipt does not match this task" };
  }
  switch (body.status) {
    case "queued":
      return { status: "QUEUED" };
    case "in_progress":
    case "processing":
    case "running": {
      const result = { status: "IN_PROGRESS" };
      if (Number.isInteger(body.progress) && body.progress > 0 && body.progress < 100) result.progress = body.progress + "%";
      return result;
    }
    case "completed": {
      const actual = durationSeconds(body.seconds ?? body.duration);
      if (((body.seconds != null || body.duration != null) && !actual) ||
          (body.duration != null && actual !== durationSeconds(body.duration)) ||
          (body.resolution != null && (typeof body.resolution !== "string" || body.resolution.toLowerCase() !== ctx.state?.resolution))) {
        return { status: "UNKNOWN", reason: "Inconsistent AIHubKit video usage receipt" };
      }
      return { status: "SUCCESS" };
    }
    case "failed":
    case "cancelled":
    case "canceled": {
      const message = typeof body.error?.message === "string" ? body.error.message.trim() : "";
      return { status: "FAILURE", reason: message || "AIHubKit video generation failed" };
    }
    default:
      return { status: "UNKNOWN", reason: "AIHubKit video status is unconfirmed" };
  }
}

export function extractUsageOnComplete(ctx, result, body) {
  if (result.status !== "SUCCESS") return null;
  // fee is a monetary amount, not seconds. Only replace the output duration
  // when the provider reports it. Retain measured input seconds in the snapshot.
  const seconds = durationSeconds(body.seconds ?? body.duration);
  return seconds ? { seconds } : null;
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{ key: "video", type: "video" }] : [];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video" || ctx.status !== "SUCCESS") throw new Error("artifact_not_found");
  // The response URL can use a different domain. Only send the key to the channel.
  return {
    method: ctx.clientRequest.method, url: videosURL(ctx) + "/" + encodeURIComponent(ctx.upstreamTaskId) + "/content",
    headers: { Authorization: "Bearer " + ctx.apiKey },
  };
}

export const protocols = {
  openai_video: {
    decodeRequest(ctx) {
      if (ctx.body?.kind !== "json" || ctx.operation !== "create") throw new Error("Use JSON with POST /v1/videos");
      const req = ctx.body.value;
      const input = normalizeInput(ctx, req);
      const action = input.referenceVideos || input.referenceAudios ? "reference_to_video" : input.referenceImages ? "image_to_video" : "text_to_video";
      if (input.referenceVideos && req[PROOF] !== undefined) input[PROOF] = req[PROOF];
      return { kind: "submit", model: ctx.model, action, requestBody: input };
    },
    render(_ctx, task) {
      if (task.status === "FAILURE") return { error: { code: "video_generation_failed", message: task.fail_reason || "Video generation failed" } };
      if (task.status !== "SUCCESS") return {};
      return { video_url: "/v1/videos/" + encodeURIComponent(task.task_id) + "/content" };
    },
  },
};
