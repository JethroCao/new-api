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
