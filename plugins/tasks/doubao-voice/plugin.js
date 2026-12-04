const MODEL = "volc.seedasr.auc";
const SUBMIT_PATH = "/api/v3/auc/bigmodel/submit";
const QUERY_PATH = "/api/v3/auc/bigmodel/query";

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function requiredString(value, name) {
  if (typeof value !== "string" || value.trim() === "") throw new Error(name + " is required");
  return value.trim();
}

function headerValue(headers, wanted) {
  if (!headers || typeof headers !== "object") return "";
  const target = wanted.toLowerCase();
  for (const key of Object.keys(headers)) {
    if (key.toLowerCase() !== target) continue;
    const value = headers[key];
    if (Array.isArray(value)) return typeof value[0] === "string" ? value[0] : "";
    return typeof value === "string" ? value : "";
  }
  return "";
}

function requestHeaderValue(ctx, wanted) {
  return headerValue(ctx.requestHeaders, wanted);
}

function requestBody(ctx) {
  if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
  const body = plainObject(ctx.body.value);
  if (!body) throw new Error("request body must be an object");
  const model = requiredString(body.model, "model");
  if (model.toLowerCase() !== MODEL) throw new Error("model must be " + MODEL);
  const audio = plainObject(body.audio);
  if (!audio) throw new Error("audio is required");
  // The vendor accepts either a fetchable URL or inline Base64 data, never both.
  const url = typeof audio.url === "string" ? audio.url.trim() : "";
  const data = typeof audio.data === "string" ? audio.data.trim() : "";
  if (!url && !data) throw new Error("audio.url or audio.data is required");
  if (url && data) throw new Error("audio.url and audio.data cannot be combined");
  requiredString(audio.format, "audio.format");
  const request = plainObject(body.request);
  if (!request) throw new Error("request is required");
  requiredString(request.model_name, "request.model_name");
  return body;
}

function vendorBody(body) {
  const sent = Object.assign({}, body);
  delete sent.model;
  return sent;
}

function apiRoot(ctx) {
  return ctx.upstream && ctx.upstream.kind === "new_api" ? ctx.baseUrl + "/doubao-voice" : ctx.baseUrl;
}

function requestHeaders(ctx, requestId) {
  return {
    "Content-Type": "application/json",
    Accept: "application/json",
    "X-Api-Key": ctx.apiKey,
    "X-Api-Resource-Id": MODEL,
    "X-Api-Request-Id": requestId,
    "X-Api-Sequence": "-1",
  };
}

function responseObject(task) {
  const data = plainObject(task.data) || {};
  return Object.assign({}, data, { task_id: task.task_id });
}

function responseStatusCode(response, body) {
  const headerCode = headerValue(response && response.headers, "X-Api-Status-Code");
  return String(headerCode || body["X-Api-Status-Code"] || body.status_code || "").toUpperCase();
}

function responseMessage(response, body) {
  const headerMessage = headerValue(response && response.headers, "X-Api-Message");
  return String(headerMessage || body["X-Api-Message"] || body.message || "");
}

export const meta = {
  apiVersion: 1,
  key: "doubao-voice",
  name: "Doubao Voice",
  description: {
    en: "Volcengine Doubao recording transcription",
    zh: "火山引擎豆包录音文件识别",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  models: [MODEL],
  fetchMode: "per_task",
  upstreams: ["vendor", "new_api"],
  usageSchema: {
    seconds: {
      type: "number",
      unit: "second",
      description: {
        en: "Audio transcription unit price",
        zh: "音频识别单价",
      },
    },
  },
  routes: [
    { method: "POST", path: SUBMIT_PATH, type: "submit", decode: "submitTask", render: "taskCreated" },
    { method: "POST", path: QUERY_PATH, type: "dynamic", decode: "queryTask", render: "taskStatus" },
  ],
};

export const native = {
  submitTask: function (ctx) {
    const body = requestBody(ctx);
    return { kind: "submit", model: MODEL, action: "transcribe", requestBody: body };
  },

  queryTask: function (ctx) {
    const taskId = requestHeaderValue(ctx, "X-Api-Request-Id");
    if (taskId) return { kind: "query", taskIds: [taskId] };
    if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
    const body = plainObject(ctx.body.value);
    if (!body) throw new Error("request body must be an object");
    return { kind: "query", taskIds: [requiredString(body.task_id, "task_id")] };
  },

  taskCreated: function (ctx, task) {
    return responseObject(task);
  },

  taskStatus: function (ctx, task) {
    const result = responseObject(task);
    if (task.status === "FAILURE") {
      result.status = "failed";
      result.error = { message: task.fail_reason || "task failed" };
    }
    return result;
  },
};

export function buildSubmitRequest(ctx) {
  const body = vendorBody(requestBody({ body: { kind: "json", value: ctx.requestBody } }));
  return {
    url: apiRoot(ctx) + SUBMIT_PATH,
    method: "POST",
    headers: requestHeaders(ctx, ctx.publicTaskId),
    body: body,
    action: "transcribe",
  };
}

export function parseSubmitResponse(ctx, resp) {
  const body = plainObject(resp.body) || {};
  const requestId = headerValue(resp.headers, "X-Api-Request-Id") || body.task_id || body.request_id || ctx.publicTaskId;
  const statusCode = responseStatusCode(resp, body);
  const message = responseMessage(resp, body);
  if (statusCode && statusCode !== "0" && statusCode !== "200" && statusCode !== "20000000" && statusCode !== "OK") {
    throw new Error(message || "Doubao Voice submit failed");
  }
  if (message && message.toUpperCase() !== "OK") throw new Error(message);
  return { taskId: requiredString(String(requestId), "task id"), taskData: Object.assign({}, body, { task_id: requestId }) };
}

export function buildQueryRequest(ctx) {
  return {
    url: apiRoot(ctx) + QUERY_PATH,
    method: "POST",
    headers: requestHeaders(ctx, ctx.taskId),
    body: {},
  };
}

export function parseTaskResult(ctx, body, response) {
  const resultBody = plainObject(body) || {};
  const statusCode = responseStatusCode(response, resultBody);
  const message = responseMessage(response, resultBody);
  if (statusCode && statusCode !== "0" && statusCode !== "200" && statusCode !== "20000000" && statusCode !== "OK") {
    return { status: "FAILURE", progress: "100%", reason: message || "Doubao Voice query failed" };
  }
  if (resultBody.result && typeof resultBody.result === "object" && typeof resultBody.result.text === "string") {
    return { status: "SUCCESS", progress: "100%" };
  }
  if (message && message.toUpperCase() !== "OK") {
    return { status: "FAILURE", progress: "100%", reason: message };
  }
  return { status: "IN_PROGRESS", progress: "50%" };
}

export function extractUsageOnComplete(task, taskResult, body) {
  const audioInfo = plainObject(body && body.audio_info);
  const durationMs = Number(audioInfo && audioInfo.duration);
  if (!Number.isFinite(durationMs) || durationMs <= 0) return {};
  return { seconds: durationMs / 1000 };
}

export function extractUsage() {
  // The vendor accepts recordings longer than the host's canonical task
  // duration ceiling, but the task usage contract currently bounds `second`
  // facts at 3600. Reserve that supported ceiling first; completion usage
  // settles to audio_info.duration and refunds the unused amount.
  return { seconds: 3600 };
}
