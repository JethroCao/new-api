import {readdir,lstat,unlink} from 'node:fs/promises';
import {join} from 'node:path';
export const MEDIA_RETENTION_SECONDS=8*60*60;
const LOCAL_CACHE_SECONDS=4*60*60;
const uuid=/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const mediaName=/^([0-9a-f-]{36})-(?:input-\d+\.[a-z0-9]{1,8}|\d+\.bin(?:\.part)?)$/;
const timestamp=n=>Number.isSafeInteger(n)&&n>0?n:undefined;
export function mediaDeadlines(job){
 if((job?.request?.kind!=='video' && !(job?.request?.kind==='image' && job.billingMode==='credits'))||!['completed','failed'].includes(job.status))return {};
 const completed=timestamp(job.completed_at),downloaded=timestamp(job.timings?.download_completed_at_ms);
 const delivered=downloaded?Math.floor(downloaded/1000):completed;
 const end=completed||(job.status==='completed'?delivered:undefined);
 const deadlines={};
 if(end)deadlines.input_expires_at=end+LOCAL_CACHE_SECONDS;
 if(job.status==='completed' && job.outputStorage?.status==='ready'){
  // The bridge marks completion only after uploading and signing every file.
  if(completed)deadlines.local_content_expires_at=completed+LOCAL_CACHE_SECONDS;
 }else if(job.status==='completed' && delivered){
  deadlines.content_expires_at=Math.min(delivered+MEDIA_RETENTION_SECONDS,timestamp(job.deliveryExpiresAt)||Infinity);
 }
 return deadlines;
}
async function inputsArchived(job,inputReceipt){
 if(job.status!=='completed'||job.request.kind!=='video'||job.outputStorage?.status!=='ready'||
    !/^task_[A-Za-z0-9_-]{1,160}$/.test(job.gatewayTaskId||'')||!job.inputs?.length||
    !job.inputs.every((input,i)=>input?.uploaded===true&&/^[a-f0-9]{64}$/.test(input.sha256)&&
     input.filename?.startsWith(job.id+'-input-'+i+'.')))return false;
 try{
  const receipt=await inputReceipt(job);
  return receipt?.task_id===job.gatewayTaskId && Array.isArray(receipt.sha256) &&
   receipt.sha256.length===job.inputs.length && job.inputs.every((input,i)=>input.sha256===receipt.sha256[i]);
 }catch{
  // Missing, unreadable and invalid receipts keep the existing local TTL.
  return false;
 }
}
export async function cleanupMedia({dataDir,loadJobs,isBusy=()=>false,now=Date.now(),onError=()=>{},remove=unlink,inputReceipt,videoFrom,verifyVideos}){
 const groups=new Map();
 for(const entry of await readdir(dataDir,{withFileTypes:true})){
  if(!entry.isFile())continue; // Never follow symlinks or enter credential/recovery directories.
  const match=mediaName.exec(entry.name);if(!match||!uuid.test(match[1]))continue;
  if(!groups.has(match[1]))groups.set(match[1],[]);groups.get(match[1]).push(entry.name);
 }
 const ids=[...groups.keys()],result={deleted_files:0,deleted_bytes:0,errors:0};
 for(let offset=0;offset<ids.length;offset+=50){
  const batch=ids.slice(offset,offset+50),jobs=await loadJobs(batch);
  for(const id of batch){
   const job=jobs.get(id);if(!job||job.id!==id||isBusy(id))continue;
   if(job.outputStorage?.status==='uploading' || (job.status==='completed' && job.outputStorage && job.outputStorage.status!=='ready'))continue;
   const deadlines=mediaDeadlines(job);
   if(!deadlines.input_expires_at)continue;
   // Failed outputs and partial downloads keep their original recovery window.
   const recoveryExpires=timestamp(job.completed_at)?job.completed_at+MEDIA_RETENTION_SECONDS:undefined;
   const checkVideo=job.request.kind==='video' && job.status==='completed' && job.outputStorage?.status==='ready' &&
    timestamp(videoFrom) && timestamp(job.created_at)>=videoFrom && timestamp(job.completed_at) && job.completed_at>=job.created_at;
   let archived,videosVerified;
   for(const name of groups.get(id)){
    const input=(job.inputs||[]).some(f=>f.filename===name);
    const output=(job.files||[]).find(f=>f.filename===name);
    const partial=Array.from({length:Number.isSafeInteger(job.request?.n)&&job.request.n<=8?job.request.n:0},(_,i)=>id+'-'+i+'.bin.part').includes(name);
    let expires;
    if(output && job.outputStorage?.status==='ready'){
     if(!output.oss?.key)continue;
     expires=deadlines.local_content_expires_at;
     if(checkVideo){
      if(videosVerified===undefined){
       // Missing or mismatched objects must not fall through to a time-only deletion.
       try{videosVerified=await verifyVideos(job)===true;}
       catch{videosVerified=false;}
       if(!videosVerified && !isBusy(id)){
        result.errors++;onError({job_id:id,code:'oss_video_unverified'});
       }
      }
      if(!videosVerified)continue;
      expires=job.completed_at;
     }
    }else if(output)expires=deadlines.content_expires_at || recoveryExpires;
    else if(partial)expires=recoveryExpires;
    else if(input){
     expires=deadlines.input_expires_at;
     if(inputReceipt && now<expires*1000 && !isBusy(id)){
      archived??=await inputsArchived(job,inputReceipt);
      if(archived)expires=timestamp(job.completed_at);
     }
    }
    if(!expires||now<expires*1000||isBusy(id))continue;
    try{
     const path=join(dataDir,name),info=await lstat(path);if(!info.isFile())continue;
     if(isBusy(id) || (checkVideo && output && info.size!==output.size))continue;
     await remove(path);result.deleted_files++;result.deleted_bytes+=info.size;
    }catch(error){if(error.code==='ENOENT')continue;result.errors++;onError({job_id:id,code:error.code||'cleanup_failed'});}
   }
  }
 }
 return result;
}
