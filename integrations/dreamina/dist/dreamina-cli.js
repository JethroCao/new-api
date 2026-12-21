// Self-contained uploadable Task Plugin v1. The Node bridge imports this same
// catalogue/validator; no Node APIs or imports may be used in this file.
const SEEDANCE_RATIOS = ['21:9', '16:9', '4:3', '1:1', '3:4', '9:16'];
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
  return [...new Set(models)];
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
  return model;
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
function seconds_buildSubmitRequest(ctx) {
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
function seconds_parseSubmitResponse(ctx, response) {
  if (!response.body || typeof response.body.id !== 'string' || !response.body.id) throw new Error('Bridge returned no task ID');
  const quote=upstreamCreditQuote(response, response.body);
  return {taskId:response.body.id,taskData:response.body,...(quote?{state:{creditQuote:quote}}:{})};
}
function seconds_buildQueryRequest(ctx) { return {url:base(ctx)+'/v1/jobs/'+encodeURIComponent(ctx.taskId),method:'GET',headers:auth(ctx)}; }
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

function seconds_parseTaskResult(ctx, body, response) {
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
function seconds_extractUsage(ctx) {
  const r=outbound(ctx);
  return {seconds:r.seconds*r.n,resolution:r.resolution.toLowerCase(),mode:r.mode,reference_video:r.references.some(x=>x.type==='video')};
}
function seconds_extractUsageOnComplete(ctx,result,body) {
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

// Credits per output from the 2026-11-19 quote survey. The live, accepted
// batch quote is authoritative. Money per credit is configured in New API.
export const IMAGE_MODELS = {
  'high_aes_general_v50_flash': {rates:{'1.5K':3,'2K':3}, max:4, refs:10},
  'jimeng_smart_image_v1': {rates:{'1K':6,'2K':11,'4K':14}, max:4, refs:4},
  'jm_image_model_anycook': {rates:{'2K':1,'4K':2}, max:8, refs:4},
  'jm_image_model_yc_mj82': {rates:{'1K':5,'2K':7}, min:4, max:4, refs:20},
  'seedream_4.0': {rates:{'2K':1,'4K':2}, max:8, refs:6},
  'seedream_4.1': {rates:{'2K':1,'4K':2}, max:8, refs:6},
  'seedream_4.5': {rates:{'2K':3,'4K':4}, max:8, refs:6},
  'seedream_4.6': {rates:{'2K':1,'4K':2}, max:8, refs:6},
  'seedream_4.7': {rates:{'1K':1,'2K':1,'4K':2}, max:8, refs:6},
  'seedream_5.0_lite': {rates:{'2K':3,'4K':4}, max:8, refs:6},
  'seedream_5.0_pro': {rates:{'1.5K':5,'2K':8,'4K':12}, max:4, refs:10},
  'seedream_5.5': {rates:{'1.5K':4,'2K':6}, max:8, refs:10},
};

export function normalizeImage(req, model, allowUploads) {
  if (!Object.prototype.hasOwnProperty.call(IMAGE_MODELS,model)) throw Error('Unsupported image model');
  if (!req || typeof req !== 'object' || Array.isArray(req) ||
      Object.keys(req).some(key => !['model','kind','prompt','resolution','ratio','mode','n','references'].includes(key)) ||
      (req.kind !== undefined && req.kind !== 'image')) throw Error('Invalid image request');
  const spec = IMAGE_MODELS[model];
  let n = req.n === undefined ? spec.min || 1 : req.n;
  if (typeof n === 'string' && /^[1-8]$/.test(n)) n=Number(n);
  // Cap new admissions on both sides of the gateway. Older receipts retain
  // their original model limits when they are read for settlement.
  if (!Number.isSafeInteger(n) || n < (spec.min || 1) || n > Math.min(4,spec.max)) throw Error('Unsupported image count (maximum 4)');
  if (req.resolution !== undefined && typeof req.resolution !== 'string') throw Error('Unsupported image resolution');
  const resolution = req.resolution === undefined ? Object.keys(spec.rates)[0] : req.resolution.toUpperCase();
  if (!Object.prototype.hasOwnProperty.call(spec.rates,resolution)) throw Error('Unsupported image resolution');
  const ratio = req.ratio === undefined ? '1:1' : req.ratio;
  if (typeof ratio !== 'string' || !/^\d{1,2}:\d{1,2}$/.test(ratio)) throw Error('Invalid aspect ratio');
  if (typeof req.prompt !== 'string' || !req.prompt.trim() || req.prompt.length > 32000 || /\0|\{\{/.test(req.prompt)) throw Error('Invalid image prompt');
  const references = req.references === undefined ? [] : req.references;
  if (!Array.isArray(references) || references.length > spec.refs) throw Error('Invalid reference image count');
  for (const ref of references) {
    if (!ref || ref.type !== 'image' || Object.keys(ref).some(k=>!['type','url'].includes(k))) throw Error('Invalid reference image');
    const url = ref.url;
    if (typeof url === 'string' && /^(https:\/\/|data:image\/)/.test(url) && !/[\x00-\x20]/.test(url)) continue;
    if (allowUploads && url && typeof url === 'object' && typeof url.__fileRef === 'string' && url.__fileRef.startsWith('request_file:') &&
        url.encoding === 'dataUrl' && Object.keys(url).every(k=>['__fileRef','mimeType','encoding','maxBytes'].includes(k))) continue;
    throw Error('Expected a reference image URL or file');
  }
  const mode = references.length ? 'i2i' : 't2i';
  if (req.mode !== undefined && req.mode !== mode) throw Error('Image mode and reference count disagree');
  return {kind:'image',model,prompt:req.prompt,mode,resolution,ratio,n,references};
}

// Generated credit variant; rebuild with build-credit-plugin.mjs.
const CREDIT_MODELS=["seedance_2.5","seedance_2.5_flash","seedance_2.5_draft","seedance_2.6","seedance_2.6_flash","seedance_2.0_vip","seedance_2.0_fast_vip","seedance_2.0_mini","seedance_pro_fast","happyhorse_1.1","wan_3.0","high_aes_general_v50_flash","jimeng_smart_image_v1","jm_image_model_anycook","jm_image_model_yc_mj82","seedream_4.0","seedream_4.1","seedream_4.5","seedream_4.6","seedream_4.7","seedream_5.0_lite","seedream_5.0_pro","seedream_5.5"];
// Appended to the shared, self-contained protocol by build-credit-plugin.mjs.
meta.version='1.9.1';
meta.models=videoModelNames(CREDIT_MODELS).concat(CREDIT_MODELS.includes('seedance_2.5')?['dreamina-video']:[]);
meta.usageSchema={
 credits:{type:'number',unit:'credit',description:{en:'Dreamina credit unit price',zh:'即梦积分单价'}},
 resolution:{enum:['480p','720p','1080p','4k'],description:{en:'Output video resolution',zh:'输出视频分辨率'}},
};

const imageModels = CREDIT_MODELS.filter(model=>has(IMAGE_MODELS,model));
if (imageModels.length) {
  const videos = meta.models.filter(model=>!has(IMAGE_MODELS,model));
  meta.name='Dreamina CLI';
  meta.description={en:'Image and video generation through the official Dreamina Canvas CLI',zh:'通过官方即梦画布 CLI 生成图片和视频'};
  meta.protocols = [...(videos.length?[{name:'openai_video',models:videos}]:[]),{name:'openai_image',models:imageModels}];
  meta.usageProfiles=[{models:imageModels,schema:{
    credits:meta.usageSchema.credits,
    resolution:{enum:['1k','1.5k','2k','4k'],description:{en:'Output image resolution',zh:'输出图片分辨率'}},
  }}];
  protocols.openai_image={decodeRequest:decodeImage,render:(_ctx,task)=>({data:task.data.data.map(entry=>({url:entry.url}))})};
}

// The CLI takes a resolution tier and aspect ratio, never arbitrary pixels.
const imageSizes = {
  '1024x1024':['1K','1:1'], '1536x1536':['1.5K','1:1'], '2048x2048':['2K','1:1'], '4096x4096':['4K','1:1'],
  '1536x1024':['1.5K','3:2'], '1024x1536':['1.5K','2:3'],
  '2496x1664':['2K','3:2'], '1664x2496':['2K','2:3'], '2304x1728':['2K','4:3'], '1728x2304':['2K','3:4'],
  '2560x1440':['2K','16:9'], '1440x2560':['2K','9:16'], '2848x1600':['2K','16:9'], '1600x2848':['2K','9:16'],
  '3840x2160':['4K','16:9'], '2160x3840':['4K','9:16'],
};

function decodeImage(ctx) {
  const body=ctx.body || {};
  let raw, uploads=[];
  if (body.kind==='json' && object(body.value)) raw={...body.value};
  else if (body.kind==='multipart') {
    raw={};
    for (const [key,values] of Object.entries(body.fields||{})) {
      if (!Array.isArray(values) || values.length!==1) throw Error('Repeated field: '+key);
      raw[key]=values[0];
    }
    const files=body.files||[];
    const fields=new Set(files.map(f=>f.field));
    let ordered=files;
    if (files.length && !(fields.size===1 && (fields.has('image') || fields.has('image[]')))) {
      const indexed=files.map(file=>{
        const match=/^image\[(\d+)\]$/.exec(file.field);
        if (!match || !Number.isSafeInteger(Number(match[1]))) throw Error('Expected consistently numbered image uploads');
        return {index:Number(match[1]),file};
      });
      if (new Set(indexed.map(item=>item.index)).size!==indexed.length) throw Error('Duplicate image upload index');
      ordered=indexed.sort((a,b)=>a.index-b.index).map(item=>item.file);
    }
    let bytes=0;
    for (const f of ordered) {
      if (!String(f.mimeType).startsWith('image/')) throw Error('Expected an image upload');
      bytes+=bounded(f.size,undefined,1,MAX_INPUT_BYTES,'file size');
      if (bytes>MAX_INPUT_BYTES) throw Error('Total reference files exceed 64 MiB');
      uploads.push({__fileRef:f.ref,encoding:'dataUrl',mimeType:f.mimeType,maxBytes:MAX_INPUT_BYTES});
    }
  } else throw Error('JSON or multipart body required');
  const {image,response_format,size,stream,...req}=raw;
  if (stream!==undefined && stream!==false && !(body.kind==='multipart' && stream==='false')) throw Error('Image streaming is not supported');
  if (size!==undefined && size!=='auto') {
    if (typeof size!=='string') throw Error('Invalid image size');
    const pair=imageSizes[size.toLowerCase()];
    const tier=/^(1k|1\.5k|2k|4k)$/i.test(size)?size.toUpperCase():undefined;
    if (!tier && !has(imageSizes,size.toLowerCase())) throw Error('Unsupported image size; use resolution and ratio');
    const resolution=tier || pair[0];
    if (req.resolution!==undefined && (typeof req.resolution!=='string' || req.resolution.toUpperCase()!==resolution)) throw Error('size conflicts with resolution');
    req.resolution=resolution;
    if (!tier) {
      if (req.ratio!==undefined && req.ratio!==pair[1]) throw Error('size conflicts with ratio');
      req.ratio=pair[1];
    }
  }
  if (response_format!==undefined && !['url','b64_json'].includes(response_format)) throw Error('Unsupported response_format');
  if ((image!==undefined && (uploads.length || req.references!==undefined)) || (uploads.length && req.references!==undefined)) throw Error('Conflicting reference image inputs');
  if (image!==undefined) {
    const urls=Array.isArray(image)?image:[image];
    if (urls.some(url=>typeof url!=='string')) throw Error('Expected reference image URLs');
    req.references=urls.map(url=>({type:'image',url}));
  }
  if (uploads.length) req.references=uploads.map(url=>({type:'image',url}));
  const normalized=normalizeImage(req,ctx.upstreamModel||ctx.model,uploads.length>0);
  if (ctx.operation !== (normalized.mode==='i2i'?'edit':'generate')) throw Error('Use the edits endpoint with reference images and generations without them');
  return {kind:'submit',model:ctx.model,action:normalized.mode,requestBody:normalized};
}
function creditOutbound(ctx) {
  const model=ctx.upstreamModel||ctx.model;
  return has(IMAGE_MODELS,model)?normalizeImage(ctx.requestBody,model,true):outbound(ctx);
}
function deliveredCount(body) {
  return body.object==='image'?body.image_count:body.video_count;
}

// Measured with Canvas CLI 1.2.0 on 2026-11-05 (2,289 quote-only cases).
// Flash added from the 2026-11-13 survey (184 quote-only cases, CLI 1.2.0).
// Values are credits, not monetary prices or confirmed ledger deductions.
// Each tier is [no reference video, with reference video].
const CREDIT_RATES = {
 'seedance_2.5': {'480p':[12,9], '720p':[20,13], '1080p':[64,64]},
 'seedance_2.5_flash': {'480p':[7,7], '720p':[19,7]},
 'seedance_2.5_draft': {'480p':[9,9]},
 // Team Canvas quotes, 2026-12-19. Only the bridge reservation uses these.
 'seedance_2.6': {'720p':[26,20], '1080p':[64,64], '4k':[99,99]},
 'seedance_2.6_flash': {'720p':[4,4], '1080p':[18,18]},
 'seedance_2.0_vip': {'720p':[14,14], '1080p':[33,33], '4k':[80,80]},
 'seedance_2.0_fast_vip': {'720p':[6,6]},
 'seedance_2.0_mini': {'720p':[6,6]},
 'seedance_pro_fast': {'720p':[2,null], '1080p':[4,null]},
 'happyhorse_1.1': {'720p':[14,null], '1080p':[18,null]},
 'wan_3.0': {'720p':[14,14], '1080p':[33,33]},
};
// The official limit applies to the sum, not each reference separately.
const REFERENCE_VIDEO_SECONDS = {
 'seedance_2.6':30.2, 'seedance_2.6_flash':30.2,
 'seedance_2.5':30.2, 'seedance_2.5_draft':30.2, 'seedance_2.5_flash':30.2,
 'seedance_2.0_vip':15.4, 'seedance_2.0_fast_vip':15.4,
 'seedance_2.0_mini':15.4, 'wan_3.0':15,
};
function reservation(ctx,r=creditOutbound(ctx)) {
 if(!CREDIT_MODELS.includes(r.model))throw Error('Credit estimation is not configured for this model');
 if (r.kind==='image') return {version:2,request_id:ctx.publicTaskId,reserved_credits:IMAGE_MODELS[r.model].rates[r.resolution]*r.n};
 const video=r.references.some(ref=>ref.type==='video');
 const rates=CREDIT_RATES[r.model][r.resolution.toLowerCase()];
 // extractUsage cannot fetch or inspect uploaded media. Reserve the maximum
 // TOTAL video duration permitted by this model, never trust client metadata.
 // Quote law: round(sum(duration)) once, then add output seconds and apply n.
 // Image/audio references do not add credits in the surveyed combinations.
 const referenceSeconds=video?Math.floor(REFERENCE_VIDEO_SECONDS[r.model]+0.5):0;
 const credits=(r.seconds+referenceSeconds)*rates[video?1:0]*r.n;
 if(!Number.isSafeInteger(credits) || credits<1 || credits>1000000000)throw Error('Invalid estimated credits');
 return {version:2,request_id:ctx.publicTaskId,reserved_credits:credits};
}
function legacy_extractUsage(ctx) {
  if (ctx.usagePurpose === 'billing_ratios') {
    throw Error('Configure a credit billing expression for this Dreamina model');
  }
  const r=creditOutbound(ctx);
  return {credits:reservation(ctx,r).reserved_credits,resolution:r.resolution.toLowerCase()};
}
function legacy_buildSubmitRequest(ctx) {
 const r=creditOutbound(ctx), result=bridgeSubmit(ctx,r);
 result.headers['X-Dreamina-Billing']=JSON.stringify(reservation(ctx,r));
 result.headers['X-Dreamina-Receipt']='header-v1';
 return result;
}
export function buildQueryRequest(ctx) {
 const result=seconds_buildQueryRequest(ctx);
 result.headers['X-Dreamina-Receipt']='header-v1';
 return result;
}

// New bridges keep the billing receipt out of the body persisted as Task.Data.
// A legacy bridge may still return it in the body; private headers take priority
// only when both representations agree. Never reuse an earlier poll's receipt.
function receiptBody(body, response) {
 const headers=response && response.headers || {};
 const name=Object.keys(headers).find(key=>key.toLowerCase()==='x-dreamina-billing-receipt');
 if(!name)return body;
 const encoded=Array.isArray(headers[name])?headers[name][0]:headers[name];
 let receipt;
 if(typeof encoded==='string' && encoded.length>0 && encoded.length<=4096 &&
    /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(encoded)) {
  try {receipt=JSON.parse(utils.base64URLDecode(encoded.replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'')));}
  catch { /* Reject malformed authenticated metadata below. */ }
 }
 if(!object(body) || !object(receipt) || Object.keys(receipt).some(key=>!['id','billing'].includes(key)) ||
    receipt.id!==body.id || !object(receipt.billing) ||
    (has(body,'billing') && (!object(body.billing) || Object.keys(body.billing).length!==Object.keys(receipt.billing).length ||
      Object.keys(receipt.billing).some(key=>body.billing[key]!==receipt.billing[key])))) {
  throw Error('Credit billing receipt metadata does not match the task; original generation retained for review');
 }
 return {...body,billing:receipt.billing};
}
function legacy_parseSubmitResponse(ctx, response) {
  const body=receiptBody(response.body,response);
  const result = seconds_parseSubmitResponse(ctx, {...response,body});
  const {billing: privateReceipt, ...publicData}=result.taskData;
  result.taskData=publicData;
  const request = creditOutbound(ctx);
  const expected = reservation(ctx,request);
  result.state = {
    ...(result.state || {}),
    billingReceipt:privateReceipt,
    billing: {...expected, job_id: result.taskId, model: request.model, ...(request.kind==='video'?{seconds:request.seconds}:{}),
      n: request.n, mode: request.mode, resolution: request.resolution, ratio: request.ratio},
  };
  const stored = {taskId: result.taskId, publicTaskId: ctx.publicTaskId, state: result.state};
  const evidence = billingEvidence(stored, body);
  result.state = observeQuoteState(result.state, evidence);
  return result;
}

// Only a trusted bridge can identify a job created without the credit contract.
// Check the gateway's previous snapshot as well: a lost or invalid new receipt
// must not cause a paid job to settle against an old seconds expression.
function receiptUnit(ctx, body) {
  const previous = ctx.data;
  const frozen = ctx.state && ctx.state.billing;
  const keys = ['model','n','mode','resolution','ratio'];
  if (body?.object !== 'image') keys.push('seconds');

  if (!object(body) || body.object !== (frozen && has(IMAGE_MODELS,frozen.model) ? 'image' : 'video') || !ctx.taskId || body.id !== ctx.taskId) {
    throw Error('Credit billing task identity mismatch; original generation retained for review');
  }

  const receipt = body.billing;
  if (body.billing_mode === 'legacy_seconds') {
    if ((ctx.state && ['billing','quotedCredits','quoteStatus','acceptedQuoteCredits','settledCredits','deliveredCount'].some(key => has(ctx.state,key))) ||
        has(body, 'billing') ||
        !object(previous) || has(previous, 'billing') || previous.id !== ctx.taskId ||
        previous.object !== 'video' ||
        (has(previous, 'billing_mode') && previous.billing_mode !== 'legacy_seconds') ||
        keys.some(key => !has(previous, key) || previous[key] !== body[key])) {
      throw Error('Legacy billing identity is missing or inconsistent; original generation retained for review');
    }
    return 'seconds';
  }

  if ((has(body, 'billing_mode') && body.billing_mode !== 'credits') ||
      !object(frozen) || ![1, 2].includes(frozen.version) || !object(receipt) ||
      typeof ctx.publicTaskId !== 'string' || !ctx.publicTaskId ||
      !Number.isSafeInteger(frozen.reserved_credits) || frozen.reserved_credits < 1 || frozen.reserved_credits > 1000000000 ||
      receipt.version !== frozen.version || receipt.request_id !== frozen.request_id ||
      ctx.publicTaskId !== frozen.request_id || receipt.reserved_credits !== frozen.reserved_credits ||
      frozen.job_id !== ctx.taskId || keys.some(key => body[key] !== frozen[key])) {
    throw Error('Credit billing evidence is missing or inconsistent; original generation retained for review');
  }
  return 'credits';
}

// Validate immutable identity separately from the quotation. A genuine failure
// of this task can return its original error before any valid price exists.
function billingEvidence(ctx, body, unit = receiptUnit(ctx, body)) {
  if (unit === 'seconds') return {unit};
  const frozen = ctx.state.billing;
  const receipt = body.billing;
  const staged = has(receipt, 'quote_status') || has(receipt, 'quoted_credits');
  const hasAcceptedAmount = has(receipt, 'credits') || has(receipt, 'basis');
  const amount = staged ? receipt.quoted_credits : hasAcceptedAmount ? receipt.credits : undefined;
  let status = staged ? receipt.quote_status : undefined;
  if (!staged && hasAcceptedAmount) {
    // Older bridges used accepted_quote even if the run was rejected or
    // confirmation never happened. An acceptance timestamp or a successful
    // delivery is independent evidence from that same job.
    const t = body.timings || {};
    const accepted = t.accepted_at_ms > 0 || t.accepted_observed_at_ms > 0 ||
      (body.status === 'completed' && Number.isInteger(body.video_count) && body.video_count > 0);
    status = accepted ? 'accepted' : 'quoted';
  }
  const previous = ctx.data;
  const lastReceipt = previous?.id === ctx.taskId && previous.billing?.request_id === ctx.publicTaskId &&
    previous.billing.version === frozen.version && previous.billing.reserved_credits === frozen.reserved_credits ? previous.billing : undefined;
  if ((staged && (!['quoted', 'confirmed', 'accepted'].includes(status) ||
        ((status === 'accepted') !== hasAcceptedAmount))) ||
      (hasAcceptedAmount && (receipt.basis !== 'accepted_quote' || receipt.credits !== amount)) ||
      ((staged || hasAcceptedAmount) && (!Number.isSafeInteger(amount) || amount < 0 || amount > 1000000000)) ||
      (status === 'accepted' && frozen.version === 1 && amount > frozen.reserved_credits) ||
      (has(ctx.state, 'quotedCredits') && ctx.state.quotedCredits !== amount) ||
      (has(ctx.state, 'acceptedQuoteCredits') && ctx.state.acceptedQuoteCredits !== amount) ||
      (ctx.state.creditQuote && ctx.state.creditQuote.credits !== amount) ||
      (lastReceipt && has(lastReceipt, 'quoted_credits') && lastReceipt.quoted_credits !== amount) ||
      (lastReceipt?.basis === 'accepted_quote' && lastReceipt.credits !== amount)) {
    throw Error('Credit billing quote is missing or inconsistent; original generation retained for review');
  }
  return {unit: 'credits', quoted: amount, status, credits: status === 'accepted' ? amount : undefined};
}

function observeQuoteState(state, evidence) {
  if (evidence.quoted === undefined) return state;
  const phases = ['quoted', 'confirmed', 'accepted'];
  const status = phases.indexOf(state.quoteStatus) > phases.indexOf(evidence.status) ? state.quoteStatus : evidence.status;
  if (state.quotedCredits === evidence.quoted && state.quoteStatus === status &&
      (status === 'accepted' ? state.acceptedQuoteCredits === evidence.quoted : !has(state, 'acceptedQuoteCredits'))) return state;
  const next = {...state, quotedCredits: evidence.quoted, quoteStatus: status};
  if (status === 'accepted') next.acceptedQuoteCredits = evidence.quoted;
  else delete next.acceptedQuoteCredits; // old plugins persisted this name immediately after a quote
  return next;
}

// Terminal parsing and the host's settlement hook use the same evidence.
// A successful response needs verified usage before it can reach settlement.
function completionUsage(ctx, body, evidence) {
  if (body.content_expired === true || body.delivery_verified === false || body.terminal_proof === false ||
      (evidence.unit === 'credits' && (body.delivery_verified !== true || body.terminal_proof !== true))) {
    throw Error('Original operation or media delivery is not verified; original generation retained for review');
  }
  const delivered = deliveredCount(body);
  const image = body.object === 'image';
  if (image && (!Array.isArray(body.data) || body.data.length!==delivered ||
      body.data.some(entry=>!entry || typeof entry.url!=='string' || !/^https?:\/\//.test(entry.url)) ||
      new Set(body.data.map(entry=>entry.url)).size!==delivered)) throw Error('Image delivery receipt mismatch');
  if (!Number.isSafeInteger(body.n) || body.n < 1 || body.n > (image ? IMAGE_MODELS[body.model].max : 4) ||
      !Number.isSafeInteger(delivered) || delivered < 1 || delivered > body.n) {
    throw Error('Invalid or empty batch delivery count; original generation retained for review');
  }
  if (evidence.unit === 'seconds') {
    return seconds_extractUsageOnComplete(ctx, null, body);
  }
  if (evidence.credits === undefined) {
    throw Error('Credit billing quote is missing from the completed task; original generation retained for review');
  }
  // The batch is homogeneous. Leave fractional customer credits unrounded
  // until the host applies the price and converts money to quota.
  return {credits: evidence.credits * delivered / body.n, resolution: ctx.state.billing.resolution.toLowerCase()};
}

function legacy_parseTaskResult(ctx, body, response) {
  if (response && response.status !== 200) throw Error('Bridge query is temporarily unavailable');
  let result;
  try {
    body=receiptBody(body,response);
    // Bind every response (including failure) before inspecting upstream
    // errors, artifacts or quote metadata that might belong to another task.
    const unit = receiptUnit(ctx, body);
    result = seconds_parseTaskResult(ctx, body, response);
    if (result.status === 'UNKNOWN') return {status:'UNKNOWN', reason:'即梦任务回执待核查：' + result.reason};
    if (result.status === 'FAILURE' && body.status !== 'failed') throw Error(result.reason);
    if (result.status === 'FAILURE') {
      if ((unit === 'credits' || has(body, 'video_count')) && (deliveredCount(body) !== 0 || body.object==='image' && (!Array.isArray(body.data) || body.data.length!==0))) {
        throw Error('Failure receipt does not prove zero delivered outputs; original generation retained for review');
      }
      // A bound, zero-delivery failure needs no price to return the hold.
      // Explicit quote fields must still agree with the original acceptance:
      // absence and contradictory evidence are not interchangeable.
      if (unit === 'credits' && !['quote_status','quoted_credits','credits','basis'].some(key => has(body.billing,key))) {
        return result;
      }
    }
    const evidence = billingEvidence(ctx, body, unit);
    // A bound expired artifact cannot be newly delivered, but expiry is not
    // permission to refund a contradictory original quotation.
    if (result.status === 'SUCCESS' && body.content_expired === true) {
      return {status:'FAILURE', reason:body.object==='image'?'图片已超过保留期限，无法交付，预扣将退回':'视频已超过保留期限，无法交付，预扣将退回'};
    }
    const current = result.state || ctx.state;
    const next = observeQuoteState(current, evidence);
    if (unit === 'credits') result.state = {...next,billingReceipt:body.billing};
    else if (next !== current) result.state = next;
    if (result.status === 'SUCCESS') {
      const usage = completionUsage(ctx, body, evidence);
      if (unit === 'credits') {
        result.state = {...result.state, settledCredits:usage.credits, deliveredCount:deliveredCount(body)};
      }
    }
    return result;
  } catch (error) {
    // UNKNOWN rejects this receipt. The stock host still applies its own
    // consecutive-poll-failure and timeout policies, which can refund the task.
    return {status:'UNKNOWN', reason:'即梦任务回执待核查：' + error.message};
  }
}

function legacy_extractUsageOnComplete(ctx, result, body) {
  if (result.status !== 'SUCCESS' || body?.status !== 'completed') return {};
  if (!has(body,'billing') && body.billing_mode !== 'legacy_seconds') {
    // The stock adaptor passes the newly returned state on result.plugin_state;
    // ctx.state is the previous poll. Direct JavaScript callers use result.state.
    const state=result.plugin_state || result.state;
    if(!object(state) || !object(state.billingReceipt))throw Error('Current credit billing evidence is missing');
    ctx={...ctx,state};
    body={...body,billing:state.billingReceipt};
  }
  return completionUsage(ctx, body, billingEvidence(ctx, body));
}

const ALL_OFFICIAL=false;
// Published formula estimates, not Ark-reported completion_tokens. The Canvas
// CLI does not return those tokens. Prices remain in host expressions.
export const OFFICIAL_POLICY = 'official-formula-2026-11-23';
export const SEEDANCE_26_MODELS = ['seedance_2.6','seedance_2.6_flash'];
export const OFFICIAL_MODELS = [...SEEDANCE_26_MODELS,'seedance_2.5','seedance_2.5_flash','seedance_2.5_draft',
  'seedance_2.0_vip','seedance_2.0_fast_vip','seedance_2.0_mini','seedance_pro_fast',
  'happyhorse_1.1','wan_3.0','seedream_4.0','seedream_4.5','seedream_5.0_lite','seedream_5.0_pro','seedream_5.5'];

// Official minimum-token tables, 24 fps. Landscape/portrait pairs have equal
// area. Every supported 2.x duration/ratio row was checked against the table.
// https://bytedance.larkoffice.com/wiki/FXaYwxzJ5i5Zdik32ipcWzt7nxd
const OFFICIAL_DIMENSIONS = {
  '480p':{'16:9':[854,480],'4:3':[752,560],'1:1':[640,640],'21:9':[992,432]},
  '720p':{'16:9':[1280,720],'4:3':[1112,834],'1:1':[960,960],'21:9':[1470,630]},
  '1080p':{'16:9':[1920,1080],'4:3':[1664,1248],'1:1':[1440,1440],'21:9':[2206,946]},
  '4k':{'16:9':[3840,2160],'4:3':[3326,2494],'1:1':[2880,2880],'21:9':[4398,1886]},
};
export function officialRequest(request) {
  if (!OFFICIAL_MODELS.includes(request.model)) throw Error('Official pricing is unavailable for this model');
  return {model:request.model,kind:request.kind,n:request.n,resolution:request.resolution.toLowerCase(),
    ratio:request.ratio,...(request.kind==='video'?{seconds:request.seconds}:{}),
    input_images:request.references.filter(r=>r.type==='image').length,
    reference_video:request.references.some(r=>r.type==='video')};
}
export function officialReferenceLimit(model) {
  return model.startsWith('seedance_2.5') || SEEDANCE_26_MODELS.includes(model) ? 30.2 : model==='wan_3.0'?15:15.4;
}
export function officialUsage(r, inputSeconds, outputs) {
  if (!OFFICIAL_MODELS.includes(r.model) || !Number.isInteger(r.n) || r.n<1 || r.n>4 ||
      !Number.isInteger(r.input_images) || r.input_images<0 || r.input_images>30 ||
      typeof r.reference_video!=='boolean') throw Error('Invalid official billing identity');
  const estimate=outputs===undefined;
  const facts={video_tokens:0,video_seconds:0,image_count:0,large_image_count:0,
    input_images:r.model==='seedream_5.0_pro'?Math.max(r.input_images-1,0):r.input_images,
    reference_video:r.reference_video,resolution:r.resolution};
  if (r.kind==='image') {
    if (estimate) {facts.image_count=r.n;facts.large_image_count=r.n;return facts;}
    if (!Array.isArray(outputs) || !outputs.length || outputs.length>r.n) throw Error('Invalid delivered images');
    for (const out of outputs) {
      if (!Number.isSafeInteger(out.width) || !Number.isSafeInteger(out.height) ||
          out.width<1 || out.height<1 || out.width>16384 || out.height>16384) throw Error('Invalid image dimensions');
      facts.image_count++;
      if (out.width*out.height>2610000) facts.large_image_count++;
      if (r.model==='seedream_5.5' && out.width*out.height>4630000) throw Error('Image exceeds the published pricing range');
    }
    return facts;
  }
  if (!Number.isInteger(r.seconds) || r.seconds<4 || r.seconds>30) throw Error('Invalid output duration');
  if (estimate) inputSeconds=r.reference_video?officialReferenceLimit(r.model):0;
  if (!Number.isFinite(inputSeconds) || inputSeconds<0 || inputSeconds>officialReferenceLimit(r.model) ||
      (!r.reference_video && inputSeconds!==0) || (r.reference_video && inputSeconds===0)) throw Error('Invalid measured input video duration');
  const ratio={'9:16':'16:9','3:4':'4:3'}[r.ratio]||r.ratio;
  const dims=OFFICIAL_DIMENSIONS[r.resolution]?.[ratio];
  if (estimate) {
    // Pro Fast's official dimensions differ from 2.x. Reserve the largest
    // supported ratio area; settle using the actual delivered media metadata.
    let area=dims?.[0]*dims?.[1];
    if(r.model==='seedance_pro_fast') area=r.resolution==='720p'?1280*736:1920*1088;
    if (!Number.isFinite(area)) throw Error('Unsupported official video dimensions');
    outputs=Array.from({length:r.n},()=>({width:area,height:1,fps:24,duration:r.seconds}));
  }
  if (!Array.isArray(outputs) || !outputs.length || outputs.length>r.n) throw Error('Invalid delivered videos');
  for (const out of outputs) {
    const area=out.width*out.height;
    if (!Number.isFinite(area) || area<1 || area>128000000 || !Number.isFinite(out.fps) || out.fps<=0 || out.fps>60 ||
        !Number.isFinite(out.duration) || out.duration<=0 || out.duration>r.seconds+1) throw Error('Invalid video metadata');
    if (r.model==='happyhorse_1.1' || r.model==='wan_3.0') {
      facts.video_seconds+=out.duration+(r.model==='wan_3.0'?inputSeconds:0);
      continue;
    }
    let tokens=(inputSeconds+out.duration)*area*out.fps/1024;
    if (r.reference_video && r.model.startsWith('seedance_2.')) {
      if (!dims) throw Error('Unsupported minimum-token dimensions');
      // Equivalent to the published integer-duration minimum table. Its
      // entries round to the nearest token; do not round normal usage early.
      const minimum=Math.round(Math.ceil(r.seconds*5/3)*dims[0]*dims[1]*24/1024);
      tokens=Math.max(tokens,minimum);
    }
    facts.video_tokens+=tokens;
  }
  if (facts.video_tokens>1000000000 || facts.video_seconds>3600) throw Error('Official billing usage exceeds bounds');
  return facts;
}

// Opt-in wrapper. Legacy task states keep their frozen credit/seconds facts.
const officialSchema={
  credits:meta.usageSchema.credits,
  video_tokens:{type:'number',unit:'token',description:{en:'Video generation token unit price',zh:'视频生成 token 单价'}},
  video_seconds:{type:'number',unit:'second',description:{en:'Video generation unit price',zh:'视频生成单价'}},
  image_count:{type:'number',unit:'count',description:{en:'Image generation unit price',zh:'图片生成单价'}},
  large_image_count:{type:'number',unit:'count',description:{en:'Large image generation unit price',zh:'大尺寸图片生成单价'}},
  input_images:{type:'number',unit:'count',description:{en:'Reference image unit price',zh:'参考图片单价'}},
  reference_video:{type:'boolean',description:{en:'Includes reference video',zh:'包含参考视频'}},
  resolution:meta.usageSchema.resolution,
};
const officialExample={label:'720p · 5s',facts:{credits:100,video_tokens:108000,video_seconds:0,image_count:0,large_image_count:0,input_images:0,reference_video:false,resolution:'720p'}};
if (!ALL_OFFICIAL) {
  const models=SEEDANCE_26_MODELS.filter(model=>CREDIT_MODELS.includes(model));
  meta.usageProfiles=[...(meta.usageProfiles||[]),{models,schema:officialSchema,examples:[officialExample]}];
} else {
  meta.usageSchema=officialSchema;
  meta.usageExamples=[officialExample];
  if(imageModels.length) meta.usageProfiles=[{models:imageModels,schema:{...officialSchema,
  resolution:{enum:['1k','1.5k','2k','4k'],description:{en:'Output image resolution',zh:'输出图片分辨率'}}},
  examples:[{label:'2K · 1 image',facts:{...officialExample.facts,credits:1,video_tokens:0,image_count:1,large_image_count:1,resolution:'2k'}}]}];
}

function usesOfficialFormula(ctx) {
  return ALL_OFFICIAL || SEEDANCE_26_MODELS.includes(ctx.upstreamModel || ctx.model);
}

export function extractUsage(ctx) {
  if (!usesOfficialFormula(ctx)) return legacy_extractUsage(ctx);
  if (ctx.usagePurpose==='billing_ratios') throw Error('Configure a video token billing expression for this model');
  const request=creditOutbound(ctx);
  return {...officialUsage(officialRequest(request)),credits:reservation(ctx,request).reserved_credits};
}
export function buildSubmitRequest(ctx) {
  const result=legacy_buildSubmitRequest(ctx);
  if (!usesOfficialFormula(ctx)) return result;
  officialRequest(creditOutbound(ctx));
  const billing=JSON.parse(result.headers['X-Dreamina-Billing']);
  billing.pricing_policy=OFFICIAL_POLICY;
  result.headers['X-Dreamina-Billing']=JSON.stringify(billing);
  return result;
}
export function parseSubmitResponse(ctx,response) {
  if (!usesOfficialFormula(ctx)) return legacy_parseSubmitResponse(ctx,response);
  const body=receiptBody(response.body,response);
  if(body?.billing?.pricing_policy!==OFFICIAL_POLICY) throw Error('Bridge does not support the configured official pricing policy');
  const result=legacy_parseSubmitResponse(ctx,response);
  result.state.officialRequest=officialRequest(creditOutbound(ctx));
  return result;
}
function officialCompletion(ctx,result,body) {
  const state=result.plugin_state||result.state||ctx.state;
  if (!state?.officialRequest) return legacy_extractUsageOnComplete(ctx,result,body);
  const receipt=body.billing||state.billingReceipt;
  if(receipt?.pricing_policy!==OFFICIAL_POLICY || !object(receipt.official_usage)) throw Error('Official usage receipt is unavailable');
  const usage=receipt.official_usage;
  const r=state.officialRequest;
  const delivered=deliveredCount(body);
  if(usage.resolution!==r.resolution || usage.reference_video!==r.reference_video ||
     usage.input_images!==(r.model==='seedream_5.0_pro'?Math.max(r.input_images-1,0):r.input_images) ||
     Object.keys(usage).length!==7 || ['video_tokens','video_seconds','image_count','large_image_count','input_images'].some(k=>
       typeof usage[k]!=='number' || !Number.isFinite(usage[k]) || usage[k]<0) ||
     usage.video_tokens>1000000000 || usage.video_seconds>3600 ||
     !Number.isInteger(usage.image_count) || !Number.isInteger(usage.large_image_count) ||
     usage.large_image_count>usage.image_count || usage.image_count!==(r.kind==='image'?delivered:0) ||
     (r.kind==='image' && (usage.video_tokens!==0 || usage.video_seconds!==0)) ||
     (r.kind==='video' && (usage.image_count!==0 || usage.large_image_count!==0 ||
       (['happyhorse_1.1','wan_3.0'].includes(r.model)?usage.video_tokens!==0||usage.video_seconds<=0:usage.video_tokens<=0||usage.video_seconds!==0)))) {
    throw Error('Official usage receipt does not match the original task');
  }
  const legacy=legacy_extractUsageOnComplete({...ctx,state},result,body);
  return {...usage,credits:legacy.credits};
}
export function parseTaskResult(ctx,body,response) {
  const result=legacy_parseTaskResult(ctx,body,response);
  if(result.status==='SUCCESS' && ctx.state?.officialRequest) {
    try { officialCompletion(ctx,result,receiptBody(body,response)); }
    catch(error) {return {status:'UNKNOWN',reason:error.message};}
  }
  return result;
}
export function extractUsageOnComplete(ctx,result,body) {
  if(result.status!=='SUCCESS' || body?.status!=='completed') return {};
  return officialCompletion(ctx,result,body);
}
