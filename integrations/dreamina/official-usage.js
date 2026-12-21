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
