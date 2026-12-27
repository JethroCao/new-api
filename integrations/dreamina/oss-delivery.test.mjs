import {test} from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp,rm,writeFile,readFile,stat} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {createHash} from 'node:crypto';
import {Bridge,validateConfig,createServer} from './bridge.mjs';
import * as plugin from './plugin.js';
import {OSSStorage} from './oss-storage.mjs';
const id='11111111-1111-4111-8111-111111111111';
const token='oss-delivery-local-only-token-32-characters';
const video=Buffer.from('000000186674797069736f6d0000020069736f6d','hex');
const digest=createHash('sha256').update(video).digest('hex');
const oss={bucket:'test-media',region:'oss-cn-hangzhou',prefix:'prod/videos',signedUrlSeconds:86400};
async function fixture(t){
 const dir=await mkdtemp(join(tmpdir(),'oss-delivery-'));t.after(()=>rm(dir,{recursive:true,force:true}));
 const cfg=validateConfig({token,dataDir:dir,cli:process.execPath,projectId:'c2679e06-fce3-4b3c-9038-3729d426c2b8',userId:'123',space:'personal',publicUrl:'http://127.0.0.1:8787',oss,
 models:{'seedance_2.5':{kind:'video',model:'seedance_2.5',maxCredits:100}}});
 const bridge=await Bridge.open(cfg,async()=>{throw Error('OSS must never generate or download from CLI again');});t.after(()=>bridge.close());
 const j={id,context:bridge.contextKey,key:'a'.repeat(64),digest:'b'.repeat(64),gatewayTaskId:'task_oss_test',status:'in_progress',created_at:1794370000,submitId:'22222222-2222-4222-8222-222222222222',terminalOperationState:'succeeded',
 request:{kind:'video',model:'seedance_2.5',seconds:5,n:1},inputs:[],files:[{filename:id+'-0.bin',resourceId:'video',mime:'video/mp4',size:video.length,sha256:digest}],
 outputStorage:{...oss,type:'oss',status:'pending'},timings:{download_completed_at_ms:Date.now()},diagnostics:{},downloadResources:['video']};
 await writeFile(join(dir,j.files[0].filename),video);await bridge.save(j);
 return {dir,bridge,j};
}
test('OSS delivery waits for upload, retries without generation, checkpoints and exposes fixed signed URLs',async t=>{
 const {bridge,j,dir}=await fixture(t);let attempts=0;
 bridge.oss={upload:async(file,path,dest,key)=>{attempts++;assert.deepEqual(await readFile(path),video);assert.match(key,/prod\/videos\/2026\/11\/11\/task_oss_test\/outputs\/001.mp4$/);if(attempts===1)throw Error('secret=https://leak.invalid/?token=secret');return {bucket:dest.bucket,region:dest.region,key,size:file.size,sha256:file.sha256,uploaded_at:Math.floor(Date.now()/1000)};},sign:async()=> 'https://test-media.oss-cn-hangzhou.aliyuncs.com/video?signature=test'};
 await bridge.uploadOutputs(j);assert.equal(j.status,'in_progress');assert.equal(j.attention,'oss_upload_failed');assert.equal(bridge.get(id,j).recovery.action,'retry_upload');assert.equal(bridge.get(id,j).phase,'uploading');assert.doesNotMatch(JSON.stringify(j),/leak.invalid/);
 await bridge.cleanupMedia();assert.equal((await stat(join(dir,j.files[0].filename))).size,video.length);
 await bridge.uploadOutputs(j);assert.equal(j.status,'completed');assert.equal(attempts,2);
 const receipt=bridge.get(id,j);assert.equal(receipt.storage,'oss');assert.equal(receipt.content_expires_at,undefined);
 assert.equal(receipt.video_url,receipt.video_urls[0]);assert.ok(receipt.download_url_expires_at>Math.floor(Date.now()/1000));
 const rendered=plugin.protocols.openai_video.render({},{status:'SUCCESS',data:receipt});assert.equal(rendered.video_url,receipt.video_url);assert.equal(rendered.content_expires_at,undefined);
 const persisted=JSON.parse(await readFile(join(dir,id+'.json'),'utf8'));assert.equal(persisted.files[0].oss.sha256,digest);
 assert.equal(plugin.protocols.openai_video.render({},{status:'IN_PROGRESS',data:receipt}).video_url,undefined);
});
test('gateway receipt permits early input cleanup only after every original CLI upload matches in order',async t=>{
 const {bridge,j,dir}=await fixture(t);
 for(const name of ['NEXORA_ARCHIVE_DREAMINA_INPUTS','NEXORA_ARCHIVE_PREFIX']){
  const original=process.env[name];
  t.after(()=>{if(original===undefined)delete process.env[name];else process.env[name]=original;});
  delete process.env[name];
 }
 for(const [index,bytes] of ['first','second'].entries()){
  const filename=id+'-input-'+index+'.png';
  await writeFile(join(dir,filename),bytes);
  j.inputs.push({filename,type:'image',uploaded:true,sha256:createHash('sha256').update(bytes).digest('hex')});
 }
 // The date is the bridge admission day in UTC, even when completion is a day later.
 j.created_at=Date.parse('2026-11-11T23:59:59Z')/1000;
 t.mock.timers.enable({apis:['Date'],now:Date.parse('2026-11-12T00:00:10Z')});
 j.outputStorage.prefix='company/media';
 const root='company/media/2026/11/11/task_oss_test';
 const receiptKey=root+'/inputs/verified.json';
 const hashes=j.inputs.map(input=>input.sha256),calls=[],checks=[];
 const files=[{name:'001.png',size:5,etag:'"FIRST"'},{name:'002.png',size:6,etag:'"SECOND"'}];
 const receipt={task_id:j.gatewayTaskId,sha256:hashes,files};
 const keys=files.map(file=>root+'/inputs/'+file.name);
 let marker,secondHeaders,slow=false;
 bridge.oss={
  upload:async(file,path,dest,key)=>({bucket:dest.bucket,region:dest.region,key,size:file.size,sha256:file.sha256}),
  sign:async()=> 'https://test.example/output',
  client:{get:async(key,options)=>{
   calls.push(key);
   assert.equal(options.headers.Range,'bytes=0-32768');
   assert.equal(options.timeout,2500);
   if(marker===undefined)throw Error('temporary storage error');
   return {content:Buffer.from(marker)};
  },head:async(key,{timeout})=>{
   checks.push({key,timeout});
   const i=keys.indexOf(key);
   if(slow)t.mock.timers.tick(i===0?14500:500);
   if(i===1 && secondHeaders instanceof Error)throw secondHeaders;
   return {res:{headers:{etag:files[i].etag,'content-length':String(files[i].size),
    'x-oss-meta-sha256':hashes[i],...(i===1?secondHeaders:{})}}};
  }},
 };
 await bridge.uploadOutputs(j);
 assert.equal(j.status,'completed');
 assert.equal(j.files[0].oss.key,root+'/outputs/001.mp4');
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 assert.deepEqual(calls,[],'disabled by default');
 process.env.NEXORA_ARCHIVE_DREAMINA_INPUTS='true';
 const invalidReceipts=[undefined,'invalid JSON',JSON.stringify(receipt).padEnd(32769),
     JSON.stringify({task_id:j.gatewayTaskId,sha256:hashes}),
     JSON.stringify({...receipt,task_id:'task_other'}),JSON.stringify({...receipt,sha256:hashes.slice(0,1)}),
     JSON.stringify({...receipt,sha256:hashes.toReversed()}),JSON.stringify({...receipt,files:files.slice(0,1)}),
     ...[{name:'001.png'},{name:'002.png/../other.png'},{name:'002.json'},{size:0},{etag:''}].map(patch=>
      JSON.stringify({...receipt,files:[files[0],{...files[1],...patch}]}))];
 for(marker of invalidReceipts){
  assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 }
 assert.deepEqual(calls,Array(invalidReceipts.length).fill(receiptKey));
 assert.deepEqual(checks,[],'reject an invalid receipt before probing any input');
 marker=JSON.stringify(receipt);
 j.inputs[0].uploaded=false;
 await bridge.save(j);
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 assert.equal(calls.length,invalidReceipts.length);
 j.inputs[0].uploaded=true;
 await bridge.save(j);
 for(secondHeaders of [Object.assign(Error('missing'),{status:404}),Object.assign(Error('denied'),{status:403}),
     {etag:'"REPLACED"'},{'content-length':'7'},{'x-oss-meta-sha256':hashes[0]}]){
  assert.equal((await bridge.cleanupMedia()).deleted_files,0);
  assert.deepEqual(checks.splice(0),keys.map(key=>({key,timeout:2500})));
 }
 secondHeaders=undefined;
 slow=true;
 assert.equal((await bridge.cleanupMedia()).deleted_files,0,'a late HEAD cannot authorize early deletion');
 assert.deepEqual(checks.splice(0),[{key:keys[0],timeout:2500},{key:keys[1],timeout:500}]);
 slow=false;
 for(const input of j.inputs)assert.ok((await stat(join(dir,input.filename))).isFile());
 // Changing the gateway's own archive prefix cannot redirect a bridge receipt.
 process.env.NEXORA_ARCHIVE_PREFIX='custom/tasks';
 const before=calls.length;
 assert.equal((await bridge.cleanupMedia()).deleted_files,2);
 assert.equal(calls.length,before+1,'one receipt per job, only for confirmed CLI uploads');
 assert.equal(calls.at(-1),receiptKey);
 assert.deepEqual(checks,keys.map(key=>({key,timeout:2500})));
 for(const input of j.inputs)await assert.rejects(stat(join(dir,input.filename)),{code:'ENOENT'});
 assert.deepEqual(await readFile(join(dir,j.files[0].filename)),video);
});

test('early cleanup skips mismatched or missing OSS output identities before reading any receipt',async t=>{
 const {bridge,j,dir}=await fixture(t);
 const original=process.env.NEXORA_ARCHIVE_DREAMINA_INPUTS;
 t.after(()=>{if(original===undefined)delete process.env.NEXORA_ARCHIVE_DREAMINA_INPUTS;else process.env.NEXORA_ARCHIVE_DREAMINA_INPUTS=original;});
 process.env.NEXORA_ARCHIVE_DREAMINA_INPUTS='true';
 const filename=id+'-input-0.png',sha256=createHash('sha256').update('reference').digest('hex');
 j.inputs=[{filename,type:'image',uploaded:true,sha256}];
 await writeFile(join(dir,filename),'reference');
 let calls=0;
 bridge.oss={
  upload:async(file,path,dest,key)=>({bucket:dest.bucket,region:dest.region,key,size:file.size,sha256:file.sha256}),
  sign:async()=> 'https://test.example/output',
  client:{get:async()=>{
   calls++;
   return {content:Buffer.from(JSON.stringify({task_id:j.gatewayTaskId,sha256:[sha256],files:[{name:'001.png',size:9,etag:'"ABC"'}]}))};
  },head:async()=>({res:{headers:{'content-length':'9','x-oss-meta-sha256':sha256,etag:'"ABC"'}}})},
 };
 await bridge.uploadOutputs(j);
 const output=j.files[0].oss;
 for(const patch of [
  {gatewayTaskId:undefined}, {created_at:j.created_at+86400},
  {outputStorage:{...j.outputStorage,prefix:'unrelated'}},
  {outputStorage:{...j.outputStorage,bucket:'other-bucket'}},
  {outputStorage:{...j.outputStorage,region:'oss-cn-beijing'}},
  ...[undefined,{...output,key:output.key.replace('task_oss_test','task_other')},
      {...output,key:output.key.replace('001.mp4','002.mp4')},
      {...output,bucket:'other-bucket'},{...output,region:'oss-cn-beijing'}]
    .map(oss=>({files:[{...j.files[0],oss}]})),
 ]){
  await bridge.save({...j,...patch});
  assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 }
 assert.equal(calls,0);
 assert.equal(await readFile(join(dir,filename),'utf8'),'reference');
 await bridge.save(j);
 assert.equal((await bridge.cleanupMedia()).deleted_files,1);
 assert.equal(calls,1);
});

test('video cleanup re-reads the durable completion and verifies every OSS output before removing local copies',async t=>{
 const {bridge,j,dir}=await fixture(t);
 const env='DREAMINA_OSS_VIDEO_CLEANUP_FROM',original=process.env[env];
 t.after(()=>{if(original===undefined)delete process.env[env];else process.env[env]=original;});
 process.env[env]=String(j.created_at);
 j.request.n=2;
 j.files.push({...j.files[0],resourceId:'second',filename:id+'-1.bin'});
 j.downloadResources.push('second');
 await writeFile(join(dir,j.files[1].filename),video);
 const checked=[];
 let problem;
 bridge.oss=new OSSStorage(oss,{head:async key=>{
  checked.push(key);
  const headers={'content-length':String(video.length),'x-oss-meta-sha256':digest};
  if(key.endsWith('002.mp4')){
   if(problem==='missing')throw Object.assign(Error('missing'),{status:404});
   if(problem==='busy')bridge.inFlight.set(id,{lane:'oss'});
   if(problem==='slow')t.mock.timers.tick(26000);
   if(problem==='size')headers['content-length']='1';
   if(problem==='digest')headers['x-oss-meta-sha256']='0'.repeat(64);
  }
  return {res:{status:200,headers}};
 }},{signatureUrlV4:async(method,seconds,options,key)=>'https://test.example/'+key});
 // Simulate an interrupted final save after both intermediate checkpoints have succeeded.
 const save=bridge.save.bind(bridge);
 bridge.save=async job=>{
  if(job.status==='completed')throw Error('last write failed');
  return save(job);
 };
 await assert.rejects(bridge.uploadOutputs(j),/last write failed/);
 assert.equal(bridge.jobs.get(id).status,'completed');
 checked.length=0;
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 assert.deepEqual(checked,[],'the persisted checkpoint is still uploading');
 await save(j);
 process.env[env]=String(j.created_at+1);
 assert.equal((await bridge.cleanupMedia()).deleted_files,0,'older job stays on the existing retention schedule');
 process.env[env]=String(j.created_at);
 const other=structuredClone(j);
 other.files[1].oss.key=other.files[0].oss.key;
 await save(other);
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 assert.deepEqual(checked,[],'check the entire destination list before making requests');
 await save(j);
 t.mock.timers.enable({apis:['Date'],now:j.completed_at*1000});
 for(problem of ['missing','size','digest','slow','busy']){
  assert.equal((await bridge.cleanupMedia()).deleted_files,0,problem);
  bridge.inFlight.delete(id);
  assert.deepEqual(checked.splice(0),j.files.map(f=>f.oss.key));
  for(const f of j.files)assert.deepEqual(await readFile(join(dir,f.filename)),video);
 }
 problem=undefined;
 assert.deepEqual(await bridge.cleanupMedia(),{deleted_files:2,deleted_bytes:video.length*2,errors:0});
 assert.deepEqual(checked,j.files.map(f=>f.oss.key));
 for(const f of j.files)await assert.rejects(stat(join(dir,f.filename)),{code:'ENOENT'});
 assert.deepEqual(JSON.parse(await readFile(join(dir,id+'.json'),'utf8')),j);
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
});

test('partial video delivery preserves sparse local indices and requires a verified OSS copy even after four hours',async t=>{
 const {bridge,j,dir}=await fixture(t);
 const env='DREAMINA_OSS_VIDEO_CLEANUP_FROM',original=process.env[env];
 t.after(()=>{if(original===undefined)delete process.env[env];else process.env[env]=original;});
 process.env[env]=String(j.created_at);
 j.request.n=2;
 j.downloadResources.unshift('missing');
 j.files[0].filename=id+'-1.bin';
 const path=join(dir,j.files[0].filename);
 await writeFile(path,video);
 let available=true;
 bridge.oss=new OSSStorage(oss,{head:async key=>{
  assert.ok(key.endsWith('/outputs/001.mp4'));
  if(!available)throw Error('temporarily unavailable');
  return {res:{status:200,headers:{'content-length':String(video.length),'x-oss-meta-sha256':digest}}};
 }},{signatureUrlV4:async()=> 'https://test.example/video'});
 await bridge.uploadOutputs(j);
 t.mock.timers.enable({apis:['Date'],now:(j.completed_at+14401)*1000});
 available=false;
 assert.equal((await bridge.cleanupMedia()).deleted_files,0);
 assert.deepEqual(await readFile(path),video);
 available=true;
 assert.equal((await bridge.cleanupMedia()).deleted_files,1);
 await assert.rejects(stat(path),{code:'ENOENT'});
 assert.deepEqual(await readFile(join(dir,id+'-0.bin')),video);
});

test('OSS client checks remote metadata, uses private streamed PUT and signs public V4 URL',async t=>{
 const {dir,j}=await fixture(t);const requests=[];
 const client={head:async()=>{throw Object.assign(Error('missing'),{status:404});},putStream:async(key,stream,opts)=>{const chunks=[];for await(const c of stream)chunks.push(c);assert.deepEqual(Buffer.concat(chunks),video);requests.push(opts);return {res:{status:200}};}};
 const store=new OSSStorage(oss,client,{signatureUrlV4:async(method,seconds,options,key)=>{assert.equal(method,'GET');assert.equal(seconds,86400);return 'https://test-media.oss-cn-hangzhou.aliyuncs.com/'+key+'?signed=yes';}});
 client.head=async()=>requests.length?{res:{headers:{'content-length':String(video.length),'x-oss-meta-sha256':digest}}}:Promise.reject(Object.assign(Error('missing'),{status:404}));
 const saved=await store.upload(j.files[0],join(dir,j.files[0].filename),j.outputStorage,'prod/videos/test.mp4');assert.equal(saved.sha256,digest);assert.equal(requests[0].headers['x-oss-object-acl'],'private');assert.equal(requests[0].contentLength,video.length);
 await store.upload(j.files[0],join(dir,j.files[0].filename),j.outputStorage,'prod/videos/test.mp4');assert.equal(requests.length,1,'lost receipt recovers via HEAD');
 assert.match(await store.sign(saved,86400),/^https:/);
});

test('partial batch upload checkpoints survive restart and settle only delivered videos',async t=>{
 const {bridge,j,dir}=await fixture(t);
 const {buildCreditPlugin}=await import('./build-credit-plugin.mjs');
 const p=await import('data:text/javascript;base64,'+Buffer.from(await buildCreditPlugin({models:['seedance_2.5']})).toString('base64'));
 j.request={...j.request,n:3,mode:'t2v',ratio:'16:9',resolution:'480p'};
 j.billingMode='credits';j.billing={version:2,request_id:j.gatewayTaskId,reserved_credits:180};
 const ack=bridge.get(id,{...j,status:'queued'});
 const ctx={publicTaskId:j.gatewayTaskId,model:'seedance_2.5',upstreamModel:'seedance_2.5',requestBody:{...j.request,prompt:'waves'}};
 const submitted=p.parseSubmitResponse(ctx,{body:ack});
 j.upstreamCreditQuote={credits:300};j.timings.accepted_at_ms=Date.now();
 j.files.push({...j.files[0],filename:id+'-1.bin',resourceId:'video2'});j.downloadResources.push('video2');
 await writeFile(join(dir,j.files[1].filename),video);
 const uploads=[];let failSecond=true;
 const remote={upload:async(file,path,dest,key)=>{uploads.push(key);if(key.endsWith('002.mp4')&&failSecond)throw Error('transient');return {bucket:dest.bucket,region:dest.region,key,size:file.size,sha256:file.sha256};},sign:async o=>'https://test-media.oss-cn-hangzhou.aliyuncs.com/'+o.key+'?signed=yes'};
 bridge.oss=remote;await bridge.uploadOutputs(j);
 assert.equal(j.status,'in_progress');assert.ok(j.files[0].oss);assert.equal(j.files[1].oss,undefined);
 const poll={taskId:id,publicTaskId:j.gatewayTaskId,state:submitted.state};
 const waiting=await bridge.observe(id,j),pending=p.parseTaskResult(poll,waiting,{status:200});
 assert.equal(pending.status,'IN_PROGRESS');assert.deepEqual(p.extractUsageOnComplete(poll,pending,waiting),{});
 await bridge.close();const reopened=await Bridge.open(bridge.config,async()=>{throw Error('must not regenerate');});t.after(()=>reopened.close());
 reopened.oss=remote;failSecond=false;const restored=await reopened.loadJob(id);await reopened.uploadOutputs(restored);
 assert.equal(uploads.filter(k=>k.endsWith('001.mp4')).length,1);
 const receipt=await reopened.observe(id,restored),result=p.parseTaskResult(poll,receipt,{status:200});
 assert.equal(result.status,'SUCCESS');assert.deepEqual(p.extractUsageOnComplete(poll,result,receipt),{credits:200,resolution:'480p'});
 assert.equal(p.listArtifacts({status:'SUCCESS',data:receipt}).length,2);assert.equal(p.protocols.openai_video.render({}, {status:'SUCCESS',data:receipt}).video_urls.length,2);
 assert.equal(receipt.billing.credits,300,'preserve full accepted quote, bill 2/3 of it');
});

test('OSS cleanup leaves durable links and legacy GET HEAD Range downloads work without local videos',async t=>{
 const {bridge,j,dir}=await fixture(t);const {createServer: httpServer}=await import('node:http');
 const requests=[];const remote=httpServer((req,res)=>{
  requests.push({method:req.method,authorization:req.headers.authorization,range:req.headers.range});
  if(req.headers.range==='bytes=999-') {res.writeHead(416,{'Content-Range':'bytes */'+video.length,'Content-Length':0});res.end();return;}
  const slice=req.headers.range?video.subarray(0,8):video;
  res.writeHead(req.headers.range?206:200,{'Content-Type':'video/mp4','Content-Length':slice.length,'Accept-Ranges':'bytes',...(req.headers.range?{'Content-Range':'bytes 0-7/'+video.length}:{})});
  res.end(req.method==='HEAD'?undefined:slice);
 });
 await new Promise(r=>remote.listen(0,'127.0.0.1',r));t.after(()=>new Promise(r=>remote.close(r)));
 const remoteURL='http://127.0.0.1:'+remote.address().port+'/video?signature=local-only';
 bridge.oss={upload:async(f,path,d,k)=>({bucket:d.bucket,region:d.region,key:k,size:f.size,sha256:f.sha256}),sign:async()=>remoteURL};
 await bridge.uploadOutputs(j);const originalURL=j.outputStorage.urls[0],expiration=j.outputStorage.urlExpiresAt;
 t.mock.timers.enable({apis:['Date'],now:(j.completed_at+14400)*1000-1});
 await bridge.cleanupMedia();assert.equal((await stat(join(dir,j.files[0].filename))).size,video.length);
 t.mock.timers.tick(1);
 await bridge.cleanupMedia();await assert.rejects(stat(join(dir,j.files[0].filename)),{code:'ENOENT'});
 const server=createServer(bridge);await new Promise(r=>server.listen(0,'127.0.0.1',r));t.after(()=>new Promise(r=>server.close(r)));
 const base='http://127.0.0.1:'+server.address().port+'/v1/jobs/'+id,headers={Authorization:'Bearer '+token};
 assert.equal((await fetch(base)).status,401);assert.equal((await fetch(base+'/content/0')).status,401);
 const receipt=await (await fetch(base,{headers})).json();assert.equal(receipt.video_url,originalURL);assert.equal(receipt.content_expired,undefined);
 for(const [method,range,status,length] of [['GET',null,200,video.length],['HEAD',null,200,0],['GET','bytes=0-7',206,8],['GET','bytes=999-',416,0]]) {
  const r=await fetch(base+'/content/0',{method,headers:{...headers,...(range?{Range:range}:{})}});assert.equal(r.status,status);assert.equal((await r.arrayBuffer()).byteLength,length);
 }
 assert.ok(requests.every(r=>r.authorization===undefined),'gateway bearer never reaches object storage');
 t.mock.timers.tick(86400000);
 const expired=await (await fetch(base,{headers})).json();assert.equal(expired.video_url,originalURL);assert.equal(expired.download_url_expires_at,expiration,'GET never extends the signed snapshot');
 assert.equal((await fetch(base+'/content/0',{headers})).status,200,'proxy obtains a fresh server-side signature');
});

test('OSS upload concurrency is bounded independently of polling and never dispatches the same job twice',async t=>{
 const {bridge,j}=await fixture(t);bridge.config.ossWorkers=1;
 j.outputStorage.status='uploading';j.diagnostics.next_context_check_at_ms=Date.now()+60000;
 const second=structuredClone(j);second.id='33333333-3333-4333-8333-333333333333';second.key='c'.repeat(64);await bridge.save(second);
 const poll=structuredClone(j);poll.id='44444444-4444-4444-8444-444444444444';poll.key='d'.repeat(64);delete poll.downloadResources;delete poll.outputStorage;delete poll.diagnostics.next_context_check_at_ms;await bridge.save(poll);
 let release;const gate=new Promise(r=>release=r),ran=[];
 bridge.processJob=async job=>{ran.push(job.id);if(job.outputStorage)await gate;else job.status='completed';};
 const first=bridge.dispatchReadyJobs();await Promise.resolve();const overlap=bridge.dispatchReadyJobs();await Promise.resolve();
 assert.deepEqual(ran,[id,poll.id]);assert.equal(bridge.inFlight.get(id).lane,'oss');release();await Promise.all([first,overlap]);
});

test('OSS SDK rejects remote checksum conflict and local corruption and generates public V4 signatures offline',async t=>{
 const {j,dir}=await fixture(t);let puts=0;
 const client={head:async()=>({res:{headers:{'content-length':video.length,'x-oss-meta-sha256':'wrong'}}}),putStream:async()=>puts++};
 const store=new OSSStorage(oss,client,{});
 await assert.rejects(store.upload(j.files[0],join(dir,j.files[0].filename),j.outputStorage,'x'),/integrity mismatch/);
 client.head=async()=>{throw Object.assign(Error('missing'),{status:404});};await writeFile(join(dir,j.files[0].filename),Buffer.alloc(video.length));
 await assert.rejects(store.upload(j.files[0],join(dir,j.files[0].filename),j.outputStorage,'x'),/digest mismatch/);assert.equal(puts,0);
 assert.throws(()=>OSSStorage.fromEnvironment(oss,{}),/Set DREAMINA_OSS/);
 const real=OSSStorage.fromEnvironment({...oss,internal:true},{DREAMINA_OSS_ACCESS_KEY_ID:'local-only-ak',DREAMINA_OSS_ACCESS_KEY_SECRET:'local-only-sk'});
 const signed=new URL(await real.sign({bucket:oss.bucket,region:oss.region,key:'prod/videos/test.mp4'},86400));
 assert.equal(signed.protocol,'https:');assert.equal(signed.hostname,'test-media.oss-cn-hangzhou.aliyuncs.com');assert.equal(signed.searchParams.get('x-oss-expires'),'86400');assert.ok(signed.searchParams.get('x-oss-signature'));
 await assert.rejects(real.sign({bucket:'different',region:oss.region,key:'x'},86400),/destination/);
});

test('OSS metadata round trips the existing database payload without schema changes',async t=>{
 const {DatabaseStore}=await import('./database-store.mjs');const {randomUUID}=await import('node:crypto');
 const {bridge,j,dir}=await fixture(t);const context=createHash('sha256').update(randomUUID()).digest('hex');
 const url=process.env.DREAMINA_TEST_DATABASE_URL || 'sqlite://'+join(dir,'oss.sqlite');
 let store=await DatabaseStore.open({url,context});t.after(()=>store.close());await store.initialize([],null);
 j.context=context;j.status='completed';j.outputStorage={...j.outputStorage,status:'ready',urls:['https://test-media.example/video?signed=local'],urlExpiresAt:1794456400};
 j.files[0].oss={bucket:oss.bucket,region:oss.region,key:'prod/videos/task_test/outputs/001.mp4',size:video.length,sha256:digest};
 await store.save(j);await store.close();store=await DatabaseStore.open({url,context});
 assert.deepEqual(await store.get(id),j);assert.equal(await store.findKey(j.key),id);
 await bridge.close();
});

test('POST admission freezes destination, downloads once, then uploads before publishing completion',async t=>{
 const {bridge,j}=await fixture(t);j.status='failed';await bridge.save(j);bridge.config.pollIntervalMs=0;
 const {quotedCLI}=await import('./fixtures/quote-cli.mjs');
 const catalog=JSON.parse(await readFile(new URL('./fixtures/video-models.json',import.meta.url),'utf8'));
 let runs=0,downloads=0,uploads=0;
 bridge.cli=quotedCLI(async args=>{
  if(args[0]==='space')return {kind:'personal',userId:'123'};
  if(args[0]==='model')return catalog;
  if(args[0]==='node'&&args[1]==='run'){runs++;return {submission:{state:'accepted'}};}
  if(args[0]==='operation')return {state:'succeeded',resources:[{resourceId:'video-post',state:'succeeded'}]};
  if(args[0]==='resource'&&args[1]==='download'){
   downloads++;const path=args.find(v=>v.startsWith('--output=')).slice(9);await writeFile(path,video);return {resourceId:args[2],path,size:video.length,sha256:digest};
  }
  throw Error('unexpected mock CLI command '+args.slice(0,2).join(' '));
 });
 await bridge.preflight();
 bridge.oss={upload:async(f,path,d,k)=>{uploads++;assert.equal(d.prefix,'prod/videos');return {bucket:d.bucket,region:d.region,key:k,size:f.size,sha256:f.sha256};},sign:async()=> 'https://test-media.example/post.mp4?signed=test'};
 const server=createServer(bridge);await new Promise(r=>server.listen(0,'127.0.0.1',r));t.after(()=>new Promise(r=>server.close(r)));
 const url='http://127.0.0.1:'+server.address().port+'/v1/jobs',headers={Authorization:'Bearer '+token,'Content-Type':'application/json','Idempotency-Key':'task_post_oss'};
 const response=await fetch(url,{method:'POST',headers,body:JSON.stringify({kind:'video',model:'seedance_2.5',prompt:'waves',seconds:5,resolution:'480p'})});
 assert.equal(response.status,202);const ack=await response.json();
 bridge.config.oss.prefix='changed-for-future-jobs';
 await fetch(url+'/'+ack.id,{headers});
 await bridge.tick();await bridge.tick();await bridge.tick();
 const downloaded=bridge.jobs.get(ack.id);assert.equal(downloaded.status,'in_progress');assert.equal(downloaded.outputStorage.status,'uploading');assert.equal(uploads,0);
 await bridge.tick();const completed=await(await fetch(url+'/'+ack.id,{headers})).json();
 assert.equal(completed.status,'completed');assert.equal(completed.video_urls.length,1);assert.equal(runs,1);assert.equal(downloads,1);assert.equal(uploads,1);
});

test('verified image signs its original media type and returns the public OSS URL in data',async t=>{
 const {bridge,j,dir}=await fixture(t);
 j.request={kind:'image',model:'seedream_4.7',resolution:'2K',ratio:'1:1',mode:'t2i',n:1};
 j.billingMode='credits';
 const bytes=Buffer.from('89504e470d0a1a0a00000000','hex');
 const file=j.files[0];
 Object.assign(file,{mime:'image/png',resourceId:'image',size:bytes.length,sha256:createHash('sha256').update(bytes).digest('hex')});
 await writeFile(join(dir,file.filename),bytes);
 const url='https://cdn.example.org/image.png?signature=test';
 bridge.oss={
  upload:async(f,path,dest,key)=>{
   assert.equal(f.mime,'image/png');assert.match(key,/\/outputs\/001\.png$/);assert.deepEqual(await readFile(path),bytes);
   return {key,size:f.size,sha256:f.sha256,bucket:dest.bucket,region:dest.region};
  },
  sign:async()=>url,
 };
 await bridge.uploadOutputs(j);
 const receipt=await bridge.verifyDelivery(j);
 assert.deepEqual(receipt.data,[{url}]);assert.equal(receipt.video_url,undefined);
 assert.equal(receipt.image_count,1);assert.equal(receipt.delivery_verified,true);

 // The input and local output need not still exist when the host first collects the result.
 t.mock.timers.enable({apis:['Date'],now:(j.outputStorage.urlExpiresAt+1)*1000});
 await bridge.cleanupMedia();
 await assert.rejects(stat(join(dir,file.filename)),{code:'ENOENT'});
 bridge.oss.sign=async()=>{throw Error('sensitive signing details');};
 const pending=await bridge.observe(j.id,j);
 assert.equal(pending.status,'in_progress');
 assert.equal(pending.delivery_verified,false);
 assert.deepEqual(pending.data,[]);
 assert.equal(pending.image_count,0);
 assert.doesNotMatch(JSON.stringify(pending),/signature=test|sensitive signing/);
 let renewed=0;
 bridge.oss.sign=async(object,ttl)=>{
   renewed++;assert.equal(object.key,file.oss.key);assert.equal(ttl,j.outputStorage.signedUrlSeconds);
   return 'https://cdn.example.org/image.png?signature=fresh';
 };
 const [fresh,concurrent]=await Promise.all([bridge.observe(j.id,j),bridge.observe(j.id,j)]);
 assert.equal(renewed,1);assert.deepEqual(fresh,concurrent);
 assert.equal(fresh.data[0].url,'https://cdn.example.org/image.png?signature=fresh');
 assert.ok(fresh.download_url_expires_at>Math.floor(Date.now()/1000));
 assert.equal(fresh.delivery_verified,true);assert.equal(fresh.status,'completed');
});
