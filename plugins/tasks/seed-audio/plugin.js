// Doubao Seed Audio 1.5 (Volcengine Ark). The vendor API is synchronous:
// POST /api/v3/contents/generations answers with the generated audio, video
// and subtitle URLs plus usage.duration_ms, the vendor's billing quantity.
// Four mutually exclusive tasks are selected by content[].role and share one
// usage schema: the task type (a pricing tier) and the output seconds.
const MODEL = "doubao-seed-audio-1-5-261128";
const SUBMIT_PATH = "/api/v3/contents/generations";

// Official ceilings from the Ark API reference: text/reference/dubbing output
// <= 6 min; audio separation sums at most six tracks of 6 min. The plugin
// cannot read an input media duration, so submission reserves the ceiling of
// its task and completion settles on usage.duration_ms.
const MAX_GENERATE_SECONDS = 360;
const MAX_SEPARATE_SECONDS = 2160;

const TASK_TEXT = "text";
const TASK_REFERENCE = "reference";
const TASK_REFERENCE_VIDEO = "reference_video";
const TASK_DUBBING = "dubbing";
const TASK_SEPARATE = "separate";

const OUTPUT_FORMATS = ["wav", "mp3", "pcm", "ogg_opus"];
const SAMPLE_RATES = [8000, 16000, 24000, 32000, 44100, 48000];
const INCLUDE_VALUES = ["video_url", "subtitles.srt", "subtitles.jsonl", "subtitles_source.srt", "subtitles_source.jsonl"];
const DUBBING_LANGUAGES = [
  "zh", "en", "ja", "ko", "de", "fr", "pt-BR", "th", "id", "vi", "ms", "fil", "it", "ru", "nl",
  "pl", "tr", "sv", "es-ES", "es-MX", "ar", "pt-PT", "fi", "da", "no", "cs", "hu", "el", "ro", "hi",
];

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function contentItems(body) {
  if (!Array.isArray(body.content)) throw new Error("content must be an array");
  const items = [];
  for (const item of body.content) {
    const entry = plainObject(item);
    if (!entry) throw new Error("content items must be objects");
    items.push(entry);
  }
  if (!items.length) throw new Error("content is required");
  return items;
}

// The vendor selects the task from content[].role and rejects mixed tasks.
// This classifies the request the same way and validates the documented
// combinations before anything is sent upstream.
function classifyTask(body) {
  let text = null;
  let referenceAudio = 0;
  let separateAudio = 0;
  let images = 0;
  let referenceVideos = 0;
  let dubbingVideos = 0;
  for (const item of contentItems(body)) {
    if (item.type === "text") {
      if (text !== null) throw new Error("only one text prompt is supported");
      if (item.role !== undefined) throw new Error("text content does not take a role");
      text = typeof item.text === "string" ? item.text : "";
    } else if (item.type === "audio_url") {
      const url = trimmed(plainObject(item.audio_url) && item.audio_url.url);
      if (!url) throw new Error("audio_url.url is required");
      if (item.role === "reference_audio") referenceAudio += 1;
      else if (item.role === "separate_audio") separateAudio += 1;
      else throw new Error("audio role must be reference_audio or separate_audio");
    } else if (item.type === "image_url") {
      const url = trimmed(plainObject(item.image_url) && item.image_url.url);
      if (!url) throw new Error("image_url.url is required");
      if (item.role !== "reference_image") throw new Error("image role must be reference_image");
      images += 1;
    } else if (item.type === "video_url") {
      const url = trimmed(plainObject(item.video_url) && item.video_url.url);
      if (!url) throw new Error("video_url.url is required");
      if (item.role === "reference_video") referenceVideos += 1;
      else if (item.role === "dubbing_video") dubbingVideos += 1;
      else throw new Error("video role must be reference_video or dubbing_video");
    } else {
      throw new Error("content type must be text, audio_url, image_url or video_url");
    }
  }

  if (dubbingVideos) {
    if (dubbingVideos > 1) throw new Error("at most one dubbing video is supported");
    if (text !== null || referenceAudio || separateAudio || images || referenceVideos)
      throw new Error("video dubbing accepts one video and no other content");
    return TASK_DUBBING;
  }
  if (separateAudio) {
    if (separateAudio > 1) throw new Error("at most one audio to separate is supported");
    if (referenceAudio || images || referenceVideos)
      throw new Error("audio separation accepts one audio and no other material");
    if (text === null || !trimmed(text)) throw new Error("a prompt describing the split is required");
    return TASK_SEPARATE;
  }
  if (text === null || !trimmed(text)) throw new Error("prompt text is required");
  if (images && (referenceAudio || referenceVideos))
    throw new Error("a reference image cannot be combined with audio or video");
  if (images > 1) throw new Error("at most one reference image is supported");
  if (referenceAudio > 6) throw new Error("at most 6 reference audios are supported");
  if (referenceVideos > 1) throw new Error("at most one reference video is supported");
  if (referenceVideos) return TASK_REFERENCE_VIDEO;
  if (referenceAudio || images) return TASK_REFERENCE;
  return TASK_TEXT;
}

function audioConfig(body) {
  if (body.audio_config === undefined) return null;
  const config = plainObject(body.audio_config);
  if (!config) throw new Error("audio_config must be an object");
  return config;
}

function checkRate(config, key, min, max) {
  if (config[key] === undefined) return;
  const value = config[key];
  if (!Number.isInteger(value) || value < min || value > max)
    throw new Error(key + " must be an integer between " + min + " and " + max);
}

function validateOptions(body, task) {
  if (body.output_format !== undefined && !OUTPUT_FORMATS.includes(body.output_format))
    throw new Error("output_format must be one of " + OUTPUT_FORMATS.join(", "));
  if (body.watermark !== undefined && typeof body.watermark !== "boolean") throw new Error("watermark must be a boolean");
  if (body.include !== undefined) {
    if (!Array.isArray(body.include)) throw new Error("include must be an array");
    for (const value of body.include) {
      if (!INCLUDE_VALUES.includes(value)) throw new Error("unsupported include value: " + String(value));
      if (task === TASK_SEPARATE && value !== "video_url")
        throw new Error("audio separation does not return subtitles or a video");
      if (value === "video_url" && task !== TASK_REFERENCE_VIDEO && task !== TASK_DUBBING)
        throw new Error("video_url is only returned for a reference video or video dubbing");
      if ((value === "subtitles_source.srt" || value === "subtitles_source.jsonl") && task !== TASK_DUBBING)
        throw new Error(value + " is only returned for video dubbing");
    }
  }
  const config = audioConfig(body);
  if (config) {
    if (task === TASK_DUBBING || task === TASK_SEPARATE) {
      for (const key of ["speech_rate", "loudness_rate", "pitch_rate"])
        if (config[key] !== undefined) throw new Error(key + " is not supported by this task");
    }
    checkRate(config, "speech_rate", -50, 100);
    checkRate(config, "loudness_rate", -50, 100);
    checkRate(config, "pitch_rate", -12, 12);
    if (config.sample_rate !== undefined && !SAMPLE_RATES.includes(config.sample_rate))
      throw new Error("audio_config.sample_rate must be one of " + SAMPLE_RATES.join(", "));
    if (body.output_format === "ogg_opus" && config.sample_rate !== undefined && config.sample_rate !== 48000)
      throw new Error("ogg_opus only supports sample_rate 48000");
  }
  if (task !== TASK_DUBBING) {
    if (body.dubbing_config !== undefined) throw new Error("dubbing_config is only supported by video dubbing");
    return;
  }
  const dubbing = plainObject(body.dubbing_config);
  if (!dubbing) throw new Error("dubbing_config is required");
  if (!DUBBING_LANGUAGES.includes(trimmed(dubbing.target_language)))
    throw new Error("dubbing_config.target_language is required and must be a supported language");
  if (dubbing.custom_subtitle !== undefined && dubbing.glossaries !== undefined)
    throw new Error("dubbing_config.custom_subtitle and glossaries cannot be combined");
  if (dubbing.dialogue_enhancement !== undefined && !["off", "low", "medium", "high"].includes(dubbing.dialogue_enhancement))
    throw new Error("dubbing_config.dialogue_enhancement must be off, low, medium or high");
  if (dubbing.glossaries !== undefined && (!Array.isArray(dubbing.glossaries) || dubbing.glossaries.length > 20))
    throw new Error("dubbing_config.glossaries holds at most 20 entries");
}

function actionFor(task) {
  if (task === TASK_SEPARATE) return "separate_audio";
  if (task === TASK_DUBBING) return "dub_video";
  return "generate_audio";
}

function apiRoot(ctx) {
  return ctx.upstream && ctx.upstream.kind === "new_api" ? ctx.baseUrl + "/seed-audio" : ctx.baseUrl;
}

const AUDIO_USAGE_SCHEMA = {
  // Pricing tier. The official price differs for video-referenced generation,
  // video dubbing and audio separation.
  task: {
    enum: [TASK_TEXT, TASK_REFERENCE, TASK_REFERENCE_VIDEO, TASK_DUBBING, TASK_SEPARATE],
    enumLabels: {
      text: { en: "Text to audio", zh: "文生音频" },
      reference: { en: "Reference to audio", zh: "参考素材生音频" },
      reference_video: { en: "Video reference to audio", zh: "含参考视频生音频" },
      dubbing: { en: "Video dubbing", zh: "视频翻配" },
      separate: { en: "Audio separation", zh: "音频分轨" },
    },
    description: { en: "Audio task type", zh: "音频任务类型" },
  },
  // usage.duration_ms from the vendor, in seconds. Video speed changes do not
  // change it, and a composite separation track counts once.
  seconds: {
    type: "number",
    unit: "second",
    description: { en: "Audio generation unit price", zh: "音频生成单价" },
  },
};

const AUDIO_USAGE_EXAMPLES = [
  { label: "Text · 60s", facts: { task: TASK_TEXT, seconds: 60 } },
  { label: "Reference · 60s", facts: { task: TASK_REFERENCE, seconds: 60 } },
  { label: "Video reference · 60s", facts: { task: TASK_REFERENCE_VIDEO, seconds: 60 } },
  { label: "Dubbing · 60s", facts: { task: TASK_DUBBING, seconds: 60 } },
  { label: "Separation · 60s", facts: { task: TASK_SEPARATE, seconds: 60 } },
];

export const meta = {
  apiVersion: 1,
  key: "seed-audio",
  name: "Seed Audio",
  icon: "Doubao.Color",
  description: {
    en: "Volcengine Doubao Seed Audio 1.5 generation, dubbing and separation",
    zh: "火山引擎豆包 Seed Audio 1.5 音频生成、视频翻配与音频分轨",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  channelTypes: [45], // VolcEngine-type channels serve Ark models with the same wire format
  models: [MODEL],
  fetchMode: "per_task",
  upstreams: ["vendor", "new_api"],
  usageSchema: AUDIO_USAGE_SCHEMA,
  usageExamples: AUDIO_USAGE_EXAMPLES,
  routes: [
    // Ark answers this route synchronously and there is no task to re-query:
    // the complete response is delivered once and never persisted.
    { method: "POST", path: SUBMIT_PATH, type: "submit", decode: "createAudio", render: "audioCreated", retainResult: false },
  ],
};

export const native = {
  createAudio: function (ctx) {
    if (!ctx.body || ctx.body.kind !== "json") throw new Error("JSON body required");
    const body = plainObject(ctx.body.value);
    if (!body) throw new Error("request body must be an object");
    const model = trimmed(body.model);
    if (!model) throw new Error("model is required");
    if (model.toLowerCase() !== MODEL) throw new Error("model must be " + MODEL);
    const task = classifyTask(body);
    validateOptions(body, task);
    return { kind: "submit", model: model, action: actionFor(task), requestBody: body };
  },
  // The synchronous reply is the vendor's own body, with the gateway task id
  // in place of the vendor request id.
  audioCreated: function (ctx, task) {
    const data = plainObject(task.data) || {};
    return Object.assign({}, data, { id: task.task_id });
  },
};

export function buildSubmitRequest(ctx) {
  const body = Object.assign({}, ctx.requestBody || {});
  body.model = ctx.upstreamModel || body.model;
  return {
    url: apiRoot(ctx) + SUBMIT_PATH,
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: body,
    action: actionFor(classifyTask(body)),
  };
}

// Reserve the longest output the task can produce; completion settles on the
// vendor's usage.duration_ms.
export function extractUsage(ctx) {
  const task = classifyTask(ctx.requestBody || {});
  return {
    task: task,
    seconds: task === TASK_SEPARATE ? MAX_SEPARATE_SECONDS : MAX_GENERATE_SECONDS,
  };
}

export function parseSubmitResponse(ctx, resp) {
  const body = plainObject(resp && resp.body);
  if (!body) throw new Error("invalid audio generation response");
  const taskId = trimmed(ctx.publicTaskId);
  if (!taskId) throw new Error("missing gateway task id");
  const content = plainObject(body.content) || {};
  const audios = Array.isArray(content.audios) ? content.audios.filter((item) => trimmed(plainObject(item) && item.url)) : [];
  if (!audios.length) {
    const error = plainObject(body.error);
    const failure = error
      ? (trimmed(error.code) || "upstream_error") + ": " + (trimmed(error.message) || "audio generation failed")
      : "audio generation returned no audio";
    // The vendor does not bill audio that was not delivered (review failures
    // included), so a terminal failure settles to zero.
    return { taskId: taskId, taskData: body, immediate: { status: "FAILURE", reason: failure } };
  }
  return { taskId: taskId, taskData: body, immediate: { status: "SUCCESS", progress: "100%", url: trimmed(audios[0].url) } };
}

// The vendor API is synchronous and every successful submission is terminal,
// so the required task-part query hooks never run. They exist because a plugin
// with a task part must export them.
export function buildQueryRequest(ctx) {
  return {
    url: apiRoot(ctx) + SUBMIT_PATH + "/" + ctx.taskId,
    method: "GET",
    headers: { Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
  };
}

export function parseTaskResult() {
  return { status: "UNKNOWN" };
}

// usage.duration_ms is the vendor's billing quantity. A missing, fractional,
// negative or oversized value keeps the reserved quantity instead of guessing.
export function extractUsageOnComplete(task, taskResult, body) {
  const usage = plainObject(body && body.usage);
  if (!usage) return {};
  const durationMs = usage.duration_ms;
  if (!Number.isFinite(durationMs) || durationMs < 0) return {};
  return { seconds: Math.min(durationMs / 1000, MAX_SEPARATE_SECONDS) };
}
