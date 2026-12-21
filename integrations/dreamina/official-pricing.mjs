import {OFFICIAL_MODELS,OFFICIAL_POLICY} from './official-usage.js';

// Public list prices checked 2026-11-23. Do not stack package/promotional
// discounts. Site money convention is CNY 1:1; group ratios are untouched.
// https://docs.volcengine.com/docs/ark/model-pricing?lang=zh
// https://help.aliyun.com/zh/model-studio/model-pricing
const tokenRates={
  // Seedance 2.6 and Flash, checked against Ark model pricing 2026-12-19.
  'seedance_2.6':{'720p':[70,42],'1080p':[77,46],'4k':[31,19]},
  'seedance_2.6_flash':{'720p':[28,17],'1080p':[25,15]},
  'seedance_2.5':{'480p':[70,42],'720p':[70,42],'1080p':[77,46]},
  'seedance_2.5_draft':{'480p':[70,42]},
  'seedance_2.5_flash':{'480p':[46,28],'720p':[46,28]},
  'seedance_2.0_vip':{'720p':[46,28],'1080p':[51,31],'4k':[26,16]},
  'seedance_2.0_fast_vip':{'720p':[37,22]},
  'seedance_2.0_mini':{'720p':[23,14]},
  'seedance_pro_fast':{'720p':[4.2,4.2],'1080p':[4.2,4.2]},
};
export function buildOfficialPricing() {
  const expressions={};
  const discount=price=>Number((price*0.6).toFixed(10));
  for(const [model,tiers] of Object.entries(tokenRates)) {
    const branches=Object.entries(tiers).map(([resolution,[plain,reference]])=>({resolution,
      expr:`u("reference_video") == true ? tier("${resolution}-reference", u("video_tokens") * ${discount(reference)} / 1000000) : tier("${resolution}", u("video_tokens") * ${discount(plain)} / 1000000)`}));
    expressions[model]='v1:'+branches.map((b,i)=>i===branches.length-1?`(${b.expr})`:`u("resolution") == "${b.resolution}" ? (${b.expr}) : `).join('');
  }
  for(const [model,prices] of [['happyhorse_1.1',[0.9,1.2]],['wan_3.0',[0.6,1.2]]]) {
    expressions[model]=`v1:u("resolution") == "720p" ? tier("720p", u("video_seconds") * ${discount(prices[0])}) : tier("1080p", u("video_seconds") * ${discount(prices[1])})`;
  }
  for(const [model,price] of [['seedream_4.0',0.2],['seedream_4.5',0.25],['seedream_5.0_lite',0.22]]) {
    expressions[model]=`v1:tier("image", u("image_count") * ${discount(price)})`;
  }
  expressions['seedream_5.0_pro']='v1:tier("image", u("image_count") * 0.18 + u("large_image_count") * 0.18 + u("input_images") * 0.012)';
  expressions['seedream_5.5']='v1:tier("image", u("image_count") * 0.078 + u("large_image_count") * 0.06 + u("input_images") * 0.03)';
  if(Object.keys(expressions).length!==OFFICIAL_MODELS.length) throw Error('Incomplete official pricing plan');
  return {policy:OFFICIAL_POLICY,currency:'CNY',discount:0.6,expressions,
    removed:['high_aes_general_v50_flash','jimeng_smart_image_v1','jm_image_model_anycook','jm_image_model_yc_mj82','seedream_4.1','seedream_4.6','seedream_4.7']};
}
