import {readFile,writeFile} from 'node:fs/promises';
import {fileURLToPath} from 'node:url';
import {resolve} from 'node:path';
import {IMAGE_MODELS} from './image-models.js';
import {VIDEO_MODELS,PROMOTION_UNSUPPORTED} from './plugin.js';
import {SEEDANCE_26_MODELS} from './official-usage.js';

// Keep sale/procurement prices in the host, outside the generated plugin.
export async function buildCreditPlugin(config) {
 const models=config?.models, promotion=config?.promotionReservationCreditsPerVideo;
 if(!config || Object.keys(config).some(k=>!['models','promotionReservationCreditsPerVideo','officialFormula'].includes(k)) ||
    (config.officialFormula!==undefined && typeof config.officialFormula!=='boolean') ||
    !Array.isArray(models) || !models.length || new Set(models).size!==models.length ||
    models.some(model=>!Object.hasOwn(VIDEO_MODELS,model) && !Object.hasOwn(IMAGE_MODELS,model)))throw Error('Configure models with unique canonical model names; legacy reservationCreditsPerVideo must be replaced');
 // Accept an obsolete null setting, but never allow it to re-enable creation.
 if(promotion!==undefined && promotion!==null)throw Error(PROMOTION_UNSUPPORTED);
 let source=await readFile(new URL('./plugin.js',import.meta.url),'utf8');
 for(const name of ['buildSubmitRequest','buildQueryRequest','parseSubmitResponse','parseTaskResult','extractUsage','extractUsageOnComplete']) {
  const declaration='export function '+name+'(';
  if(source.split(declaration).length!==2)throw Error('Shared plugin hook contract changed: '+name);
  source=source.replace(declaration,'function seconds_'+name+'(');
 }
 const images=await readFile(new URL('./image-models.js',import.meta.url),'utf8');
 let built=source+'\n'+images+'\n// Generated credit variant; rebuild with build-credit-plugin.mjs.\nconst CREDIT_MODELS='+JSON.stringify(models)+';\n'+await readFile(new URL('./credit-hooks.js',import.meta.url),'utf8');
 if(config.officialFormula || models.some(model=>SEEDANCE_26_MODELS.includes(model))) {
  for(const name of ['extractUsage','buildSubmitRequest','parseSubmitResponse','parseTaskResult','extractUsageOnComplete']) {
   built=built.replace('export function '+name+'(','function legacy_'+name+'(');
  }
  built+='\nconst ALL_OFFICIAL='+Boolean(config.officialFormula)+';\n'+await readFile(new URL('./official-usage.js',import.meta.url),'utf8')+'\n'+await readFile(new URL('./official-hooks.js',import.meta.url),'utf8');
 }
 return built;
}
if(process.argv[1] && resolve(process.argv[1])===fileURLToPath(import.meta.url)) {
 const [configPath,outputPath]=process.argv.slice(2);
 if(!configPath || !outputPath)throw Error('Usage: node build-credit-plugin.mjs reservations.json output.js');
 const source=await buildCreditPlugin(JSON.parse(await readFile(configPath,'utf8')));
 // Refuse to overwrite existing sources or already reviewed release artifacts.
 await writeFile(outputPath,source,{flag:'wx',mode:0o600});
}
