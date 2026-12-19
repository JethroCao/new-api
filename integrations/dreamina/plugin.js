// Self-contained uploadable Task Plugin v1. The Node bridge imports this same
// catalogue/validator; no Node APIs or imports may be used in this file.
const SEEDANCE_RATIOS = ['21:9', '16:9', '4:3', '1:1', '3:4', '9:16'];
export const VIDEO_MODEL_ALIASES = {
  seedance26: 'seedance_2.6',
  seedance26_flash: 'seedance_2.6_flash',
};
export const VIDEO_MODELS = {
  'happyhorse_1.1': { resolutions: ['720P', '1080P'], minSeconds: 4, maxSeconds: 15, promptLimit: 2500, ratios: ['16:9', '9:16', '1:1', '4:3', '3:4', '4:5', '5:4', '9:21', '21:9'], frames: 1, references: { total: 9, image: 9, video: 0, audio: 0 }, requireVisual: true },
  'seedance_2.0_fast_vip': { resolutions: ['720p'], minSeconds: 4, maxSeconds: 15, promptLimit: 4000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 12, image: 9, video: 3, audio: 3 }, requireVisual: true },
  'seedance_2.0_mini': { resolutions: ['720p'], minSeconds: 4, maxSeconds: 15, promptLimit: 4000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 12, image: 9, video: 3, audio: 3 }, requireVisual: true },
  'seedance_2.0_vip': { resolutions: ['720p', '1080p', '4k'], minSeconds: 4, maxSeconds: 15, promptLimit: 4000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 12, image: 9, video: 3, audio: 3 }, requireVisual: true },
  'seedance_2.5': { resolutions: ['480p', '720p', '1080p'], minSeconds: 4, maxSeconds: 30, promptLimit: 15000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 50, image: 30, video: 10, audio: 10 }, requireVisual: false },
  'seedance_2.5_flash': { resolutions: ['480p', '720p'], minSeconds: 4, maxSeconds: 30, promptLimit: 15000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 50, image: 10, video: 5, audio: 5 }, requireVisual: false },
  'seedance_2.5_draft': { resolutions: ['480p'], minSeconds: 4, maxSeconds: 30, promptLimit: 15000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 50, image: 30, video: 10, audio: 10 }, requireVisual: false, draft: true },
  'seedance_2.6': { resolutions: ['720p', '1080p', '4k'], minSeconds: 4, maxSeconds: 30, promptLimit: 15000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 50, image: 30, video: 10, audio: 10 }, requireVisual: false },
  'seedance_2.6_flash': { resolutions: ['720p', '1080p'], minSeconds: 4, maxSeconds: 30, promptLimit: 15000, ratios: SEEDANCE_RATIOS, frames: 2, references: { total: 20, image: 10, video: 5, audio: 5 }, requireVisual: false },
  'seedance_pro_fast': { resolutions: ['720p', '1080p'], minSeconds: 5, maxSeconds: 10, promptLimit: 2000, ratios: SEEDANCE_RATIOS, frames: 1 },
  'wan_3.0': { resolutions: ['720P', '1080P'], minSeconds: 4, maxSeconds: 15, promptLimit: 20000, ratios: ['16:9', '4:3', '1:1', '3:4', '9:16'], frames: 2, references: { total: 20, image: 10, video: 5, audio: 5 }, requireVisual: true },
};
export function videoModelNames(models = Object.keys(VIDEO_MODELS)) {
  const names = [...models];
  for (const [alias, canonical] of Object.entries(VIDEO_MODEL_ALIASES)) {
    if (names.includes(canonical)) names.push(alias);
  }
  return [...new Set(names)];
}
const MAX_INPUT_BYTES = 64 * 1024 * 1024;
export const PROMOTION_UNSUPPORTED = '暂不支持样片转正，请直接创建普通视频任务';
export const meta = {
  apiVersion: 1, key: 'dreamina-cli', name: 'Dreamina CLI Video', icon: 'text:即梦', version: '0.3.2',
  'author': { name: 'JethroCao' },
  'description': { en: 'Video generation through the official Dreamina Canvas CLI', zh: '通过官方即梦画布 CLI 生成视频' },
  'models': videoModelNames().concat(['dreamina-video']),
  fetchMode: 'per_task', protocols: ['openai_video'],
  usageSchema: {
    seconds: { type: 'number', unit: 'second', description: { en: 'Video generation unit price', zh: '视频生成单价' } },
    resolution: { enum: ['480p', '720p', '1080p', '4k'], description: { en: 'Output video resolution', zh: '输出视频分辨率' } },
    // Preserve promote as a historical pricing fact, not a creation capability.
    mode: { enum: ['t2v', 'first_last_frame', 'm2v', 'promote'], description: { en: 'Video generation mode', zh: '视频生成模式' } },
    reference_video: { type: 'boolean', description: { en: 'Reference video present', zh: '存在参考视频' } },
  },
};

function bounded(value, fallback, min, max, name) {
  if (value === undefined && fallback !== undefined) return fallback;
  if (typeof value === 'string' && /^\d{1,3}$/.test(value)) value = Number(value);
  if (!Number.isSafeInteger(value) || value < min || value > max) throw new Error(name + ' must be an integer between ' + min + ' and ' + max);
  return value;
}
function object(value) { return value && typeof value === 'object' && !Array.isArray(value); }
function has(o, key) { return Object.prototype.hasOwnProperty.call(o, key); }
export function canonicalModel(model) {
  if (model === 'dreamina-video') return 'seedance_2.5';
  return VIDEO_MODEL_ALIASES[model] || model;
}

export function normalizeVideo(req, model, allowFileRefs) {
  if (!object(req)) throw new Error('JSON object required');
  if (req.mode === 'promote' || req.draft_task_id !== undefined || req.source_job_id !== undefined) throw new Error(PROMOTION_UNSUPPORTED);
  model = canonicalModel(model);
  if (!has(VIDEO_MODELS, model)) throw new Error('Unsupported video model');
  const spec = VIDEO_MODELS[model];
  const allowed = ['model', 'kind', 'prompt', 'seconds', 'n', 'ratio', 'resolution', 'size', 'mode', 'references', 'input_reference'];
  for (const key of Object.keys(req)) if (allowed.indexOf(key) < 0) throw new Error('Unsupported field: ' + key);
  if (req.kind !== undefined && req.kind !== 'video') throw new Error('Media kind mismatch');
  const refs = req.references === undefined ? [] : req.references;
  if (!Array.isArray(refs) || refs.length > 50) throw new Error('references must be an array with at most 50 items');
  if (req.input_reference !== undefined && refs.length) throw new Error('Use either input_reference or references');
  const inputs = req.input_reference === undefined ? refs : [{ type: 'image', url: req.input_reference }];
  const references = inputs.map(function (ref) {
    if (!object(ref) || Object.keys(ref).some(k => ['type', 'url'].indexOf(k) < 0) || ['image', 'video', 'audio'].indexOf(ref.type) < 0) throw new Error('Each reference requires type and url');
    const u = ref.url;
    if (object(u)) {
      if (!allowFileRefs || typeof u.__fileRef !== 'string' || u.__fileRef.indexOf('request_file:') !== 0 || u.encoding !== 'dataUrl' || Object.keys(u).some(k => ['__fileRef','encoding','mimeType','maxBytes'].indexOf(k) < 0)) throw new Error('File placeholders must come from multipart uploads');
    } else if (typeof u !== 'string' || !(/^(https:\/\/|data:(image|video|audio)\/)/.test(u)) || /[\x00-\x20]/.test(u) || u.length > Math.ceil(MAX_INPUT_BYTES * 4 / 3) + 256) throw new Error('Reference must be an HTTPS URL or base64 media data URL');
    return { type: ref.type, url: u };
  });
  const mode = req.mode === undefined ? (references.length === 0 ? 't2v' : references.length === 1 && references[0].type === 'image' ? 'first_last_frame' : 'm2v') : req.mode;
  if (['t2v','first_last_frame','m2v'].indexOf(mode) < 0) throw new Error('Unsupported video mode');
  if (mode === 't2v' && references.length) throw new Error('t2v does not accept references');
  if (mode === 'first_last_frame' && (!references.length || references.length > spec.frames || references.some(r => r.type !== 'image'))) throw new Error('Unsupported first/last frame references');
  if (mode === 'm2v') {
    const caps = spec.references;
    if (!caps || !references.length || references.length > caps.total) throw new Error('Unsupported multimodal reference count');
    for (const type of ['image','video','audio']) if (references.filter(r => r.type === type).length > caps[type]) throw new Error('Too many ' + type + ' references');
    if (spec.requireVisual && !references.some(r => r.type !== 'audio')) throw new Error('This model requires an image or video reference');
  }
  const prompt = req.prompt === undefined ? '' : req.prompt;
  // The CLI normalizes whitespace in resource placeholders. Reserve the
  // entire opening delimiter, including escaped/unknown spellings, so prompt
  // parsing can never add resources outside the validated references array.
  if (typeof prompt !== 'string' || (mode === 't2v' && !prompt.trim()) || prompt.length > spec.promptLimit || /\0|\{\{/.test(prompt)) throw new Error('Invalid prompt; canvas placeholder delimiters are not allowed');
  let resolution = req.resolution, ratio = req.ratio;
  if (req.size !== undefined) {
    const sizes = { '854x480':['480p','16:9'], '480x854':['480p','9:16'], '1280x720':['720p','16:9'], '720x1280':['720p','9:16'], '1920x1080':['1080p','16:9'], '1080x1920':['1080p','9:16'], '3840x2160':['4k','16:9'], '2160x3840':['4k','9:16'] };
    if (!has(sizes, req.size)) throw new Error('Unsupported size; use resolution and ratio');
    const pair = sizes[req.size];
    if (resolution !== undefined && String(resolution).toLowerCase() !== pair[0] || ratio !== undefined && ratio !== pair[1]) throw new Error('size conflicts with resolution or ratio');
    resolution = pair[0]; ratio = pair[1];
  }
  if (resolution === undefined) resolution = spec.resolutions[0];
  resolution = spec.resolutions.find(v => typeof resolution === 'string' && v.toLowerCase() === resolution.toLowerCase());
  if (!resolution) throw new Error('Unsupported model resolution');
  if (ratio === undefined) ratio = '16:9';
  if (spec.ratios.indexOf(ratio) < 0) throw new Error('Unsupported model ratio');
  return { kind:'video', model:model, prompt:prompt, mode:mode, resolution:resolution, ratio:ratio,
    seconds:bounded(req.seconds,5,spec.minSeconds,spec.maxSeconds,'seconds'), n:bounded(req.n,1,1,4,'n'), references:references };
}

function decode(ctx) {
  if (ctx.operation !== 'create') throw new Error('Only video creation is supported');
  const body = ctx.body || {};
  let req;
  if (body.kind === 'json') req = body.value;
  else if (body.kind === 'multipart') {
    req = {};
    for (const key of Object.keys(body.fields || {})) {
      const values = body.fields[key];
      if (!Array.isArray(values) || values.length !== 1) throw new Error('Repeated field: ' + key);
      req[key] = key === 'references' ? JSON.parse(values[0]) : values[0];
    }
    const files = body.files || [];
    if (files.length) {
      if (req.references !== undefined || req.input_reference !== undefined) throw new Error('Do not mix uploaded files and reference URLs');
      req.references = files.map(function (f) {
        if (['input_reference','references','references[]'].indexOf(f.field) < 0) throw new Error('Unsupported reference file field');
        if (!Number.isSafeInteger(f.size) || f.size < 1 || f.size > MAX_INPUT_BYTES) throw new Error('Reference file size exceeds 64 MiB');
        const type = String(f.mimeType || '').split('/')[0];
        return { type:type, url:{__fileRef:f.ref,encoding:'dataUrl',mimeType:f.mimeType,maxBytes:MAX_INPUT_BYTES} };
      });
      if (files.reduce((sum,f)=>sum+f.size,0) > MAX_INPUT_BYTES) throw new Error('Total reference files exceed 64 MiB');
    }
  } else throw new Error('JSON or multipart body required');
  const normalized = normalizeVideo(req, ctx.upstreamModel || ctx.model, body.kind === 'multipart');
  return {kind:'submit',model:ctx.model,action:normalized.mode,requestBody:normalized};
}

function outbound(ctx) {
  if (ctx.action === 'promote') throw new Error(PROMOTION_UNSUPPORTED);
  return normalizeVideo(ctx.requestBody, ctx.upstreamModel || ctx.model, true);
}
function base(ctx) { return ctx.baseUrl.replace(/\/+$/, ''); }
function auth(ctx) { return { Authorization:'Bearer ' + ctx.apiKey }; }
export function buildSubmitRequest(ctx) {
  return bridgeSubmit(ctx,outbound(ctx));
}
function bridgeSubmit(ctx, body) {
  if (!ctx.publicTaskId) throw new Error('Gateway public task ID is required for idempotency');
  return {url:base(ctx)+'/v1/jobs',method:'POST',headers:Object.assign(auth(ctx),{'Content-Type':'application/json','Idempotency-Key':ctx.publicTaskId}),body:body};
}
function upstreamCreditQuote(response, job) {
  const headers=response && response.headers || {};
  const name=Object.keys(headers).find(k=>k.toLowerCase()==='x-upstream-credit-quote');
  if(!name)return undefined;
  // Submit responses expose http.Header (string[]); poll responses flatten
  // headers to strings. Both paths carry the same authenticated metadata.
  const encoded=Array.isArray(headers[name])?headers[name][0]:headers[name];
  let quote;
  if (typeof encoded === 'string' && encoded.length > 0 && encoded.length <= 4096 &&
      /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(encoded)) {
    try { quote = JSON.parse(utils.base64URLDecode(encoded.replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,''))); }
    catch { /* Invalid metadata is handled below. */ }
  }
  if (!object(quote) || quote.source !== 'dreamina_canvas_cli' ||
      !Number.isSafeInteger(quote.credits) || quote.credits < 0 || quote.credits > 1000000000 ||
      !Number.isSafeInteger(quote.quoted_at_ms) || quote.quoted_at_ms <= 0 ||
      !job || quote.model !== job.model || quote.mode !== job.mode || quote.resolution !== job.resolution ||
      quote.ratio !== job.ratio || quote.seconds !== job.seconds || quote.count !== job.n ||
      !(job.mode === 'promote' ? ['submission_response','operation_response'] : ['before_generation']).includes(quote.quote_stage) ||
      (job.billing && (has(job.billing, 'quote_status')
        ? job.billing.quoted_credits !== quote.credits
        : job.billing.basis !== 'accepted_quote' || job.billing.credits !== quote.credits))) {
    if (job?.billing) {
      throw Error('Credit billing quote metadata does not match the task receipt; original generation retained for review');
    }
    return undefined;
  }
  // Stock Task Plugin v1 persists this snapshot in private plugin state.
  // Never expose procurement metadata through taskData or renderers.
  return quote;
}
export function parseSubmitResponse(ctx, response) {
  if (!response.body || typeof response.body.id !== 'string' || !response.body.id) throw new Error('Bridge returned no task ID');
  const quote=upstreamCreditQuote(response, response.body);
  return {taskId:response.body.id,taskData:response.body,...(quote?{state:{creditQuote:quote}}:{})};
}
export function buildQueryRequest(ctx) { return {url:base(ctx)+'/v1/jobs/'+encodeURIComponent(ctx.taskId),method:'GET',headers:auth(ctx)}; }
// Shared by the adapter and plugin so old, unprefixed receipts also render
// correctly. Recovery advice and diagnostics remain separate from raw errors.
export function formatUpstreamError(code, message) {
  const validCode = Number.isSafeInteger(code) && code !== 0 ||
    typeof code === 'string' && /^[A-Za-z0-9_.:-]{1,128}$/.test(code) && code !== '0';
  const text = typeof message === 'string' && message.trim() ? message : 'Dreamina did not provide an error message';
  if (!validCode) return text.slice(0,4096);
  const prefix=String(code);
  if (text.startsWith(prefix+':') || text.startsWith(prefix+'：')) return text.slice(0,4096);
  return (prefix+'：'+text).slice(0,4096);
}

export function parseTaskResult(ctx, body, response) {
  if (response && response.status !== 200) throw new Error('Bridge query is temporarily unavailable');
  const statuses={queued:'QUEUED',in_progress:'IN_PROGRESS',completed:'SUCCESS',failed:'FAILURE'};
  const status=statuses[(body||{}).status] || 'UNKNOWN';
  const result={status:status};
  // The first authenticated quote remains the audit snapshot on later polls.
  if (body?.id === ctx.taskId && (!ctx.state?.creditQuote || body.billing)) {
    try {
      const quote = upstreamCreditQuote(response, body);
      if (quote && !ctx.state?.creditQuote) result.state = {...ctx.state, creditQuote: quote};
    } catch (error) {
      return {status: 'UNKNOWN', reason: error.message};
    }
  }
  if (status==='SUCCESS') result.progress='100%';
  if (status==='FAILURE') result.reason=body.error
    ? formatUpstreamError(body.error.upstream_code,body.error.message) : 'Dreamina generation failed';
  // Existing task log/details fields support text, so abnormal tasks need not
  // masquerade as a fixed 30% progress value or require a new gateway status.
  const action=body && body.recovery && body.recovery.action;
  const progress={manual_review:'提交状态待核查',retry_query:'查询异常，正在重查',retry_download:'正在获取视频',retry_upload:'正在上传视频'};
  if(progress[action])result.progress=progress[action];
  if (status==='UNKNOWN') result.reason='Unrecognized bridge task status';
  return result;
}
export function extractUsage(ctx) {
  const r=outbound(ctx);
  return {seconds:r.seconds*r.n,resolution:r.resolution.toLowerCase(),mode:r.mode,reference_video:r.references.some(x=>x.type==='video')};
}
export function extractUsageOnComplete(ctx,result,body) {
  if (!body || body.status!=='completed') return {};
  if (body.object!=='video') throw new Error('Unknown completed media kind');
  return {seconds:bounded(body.seconds,undefined,4,30,'seconds')*bounded(body.video_count,undefined,1,4,'video_count')};
}
export function listArtifacts(task) {
  if (task.status!=='SUCCESS' || !task.data) return [];
  if (task.data.object==='image') {
    const count=bounded(task.data.image_count,undefined,1,8,'image_count');
    return Array.from({length:count},(_,i)=>({key:i===0?'image':'image-'+(i+1),type:'image'}));
  }
  if (task.data.object!=='video') return [];
  const count=bounded(task.data.video_count,1,1,4,'video_count');
  return Array.from({length:count},(_,i)=>({key:i===0?'video':'video-'+(i+1),type:'video'}));
}
export function buildContentRequest(ctx) {
  const key=String(ctx.artifactKey||'');
  const image=ctx.data?.object==='image', kind=image?'image':'video';
  const index=key===kind?0:key.startsWith(kind+'-') && /^[2-8]$/.test(key.slice(6))?Number(key.slice(6))-1:-1;
  if (index<0 || index>=bounded(ctx.data && ctx.data[kind+'_count'],1,1,image?8:4,kind+'_count')) throw new Error('artifact_not_found');
  return {url:base(ctx)+'/v1/jobs/'+encodeURIComponent(ctx.upstreamTaskId)+'/content/'+index,method:ctx.clientRequest.method,headers:auth(ctx)};
}
export const protocols={openai_video:{decodeRequest:decode,render:function(ctx,task){
  const d=task.data||{}, result={};
  if(task.status==='SUCCESS'&&d.object==='video'&&d.storage!=='oss'){
    const downloaded=Number.isSafeInteger(d.timings&&d.timings.download_completed_at_ms)&&d.timings.download_completed_at_ms>0?Math.floor(d.timings.download_completed_at_ms/1000):d.completed_at;
    const expires=Number.isSafeInteger(d.content_expires_at)&&d.content_expires_at>0?d.content_expires_at:Number.isSafeInteger(downloaded)&&downloaded>0?downloaded+28800:undefined;
    if(expires){result.content_expires_at=expires;result.content_expired=Date.now()>=expires*1000;}
  }
  if(task.status==='SUCCESS' && d.storage==='oss' && Array.isArray(d.video_urls) && d.video_urls.length) {
    result.storage='oss';result.video_url=d.video_urls[0];result.video_urls=d.video_urls.slice();
    result.download_url_expires_at=d.download_url_expires_at;
  }
  for (const key of ['seconds','n','resolution','ratio','mode','warning']) if(d[key]!==undefined) result[key]=d[key];
  if(d.video_count!==undefined) result.video_count=task.status==='SUCCESS'?d.video_count:0;
  // Delivery follows the official host task status. The plugin does not
  // control the host's funding transaction or publish a separate settling state.
  const bridgeCompleted=d.status==='completed' || d.phase==='completed' || d.recovery?.action==='completed';
  if(task.status!=='SUCCESS' && bridgeCompleted) {
    if(task.status==='FAILURE') {
      const message=task.fail_reason || '任务失败，请核查原任务';
      return {...result,phase:'failed',error:{code:'video_generation_failed',message},
        recovery:{action:'review_failure',message,automatic_resubmit:false}};
    }
    return {...result,phase:'needs_attention',recovery:{action:'manual_review',
      message:'任务状态待核查，请稍后查询',automatic_resubmit:false}};
  }
  if(d.recovery && ['wait','completed','manual_review','retry_query','retry_download','retry_upload','add_credits_then_resubmit','fix_input_then_resubmit','review_failure','resubmit'].includes(d.recovery.action)) {
    result.recovery={action:d.recovery.action,message:String(d.recovery.message || '').slice(0,4096),automatic_resubmit:false};
  }
  if(d.phase)result.phase=d.phase;
  if(d.diagnostics) {
    result.diagnostics={};
    for(const key of ['last_query_at_ms','next_poll_at_ms','consecutive_query_errors'])if(Number.isSafeInteger(d.diagnostics[key]))result.diagnostics[key]=d.diagnostics[key];
    const e=d.diagnostics.last_error;
    if(e) {
      result.diagnostics.last_error={};
      for(const key of ['code','message','request_id','stage','at_ms','resolved_at_ms'])if(typeof e[key]==='string' || Number.isSafeInteger(e[key]))result.diagnostics.last_error[key]=e[key];
      if(Array.isArray(e.diagnostics))result.diagnostics.last_error.diagnostics=e.diagnostics.slice(0,8).flatMap(d=>
        d && typeof d.detail==='string' ? [{detail:d.detail.slice(0,1024),
          ...(typeof d.suggestion==='string'?{suggestion:d.suggestion.slice(0,1024)}:{})}] : []);
    }
  }
  if(task.status==='FAILURE') {
    result.error={code:'video_generation_failed',message:task.fail_reason||'Dreamina generation failed'};
    const upstream=d.error && d.error.upstream_code;
    if ((Number.isSafeInteger(upstream) && upstream!==0) || (typeof upstream==='string' && /^[A-Za-z0-9_.:-]{1,128}$/.test(upstream))) result.error.upstream_code=upstream;
  }
  return result;
}}};
