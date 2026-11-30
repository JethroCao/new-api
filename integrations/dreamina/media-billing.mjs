import {execFile} from 'node:child_process';
import {promisify} from 'node:util';
const probe=promisify(execFile);

// Read only files already downloaded and checksum-verified by the bridge.
// Restrict protocols so embedded media references cannot make network calls.
export async function probeBillingMedia(path,kind) {
  const {stdout}=await probe('/usr/bin/ffprobe',['-v','error','-protocol_whitelist','file,pipe',
    '-select_streams','v:0','-show_entries','stream=width,height,avg_frame_rate,r_frame_rate,duration:format=duration',
    '-of','json',path],{timeout:15000,maxBuffer:65536});
  const raw=JSON.parse(stdout), stream=raw.streams?.[0];
  const width=stream?.width,height=stream?.height;
  if(!Number.isSafeInteger(width)||!Number.isSafeInteger(height)||width<1||height<1||width>16384||height>16384) throw Error('Media dimensions are unavailable');
  if(kind==='image') return {width,height};
  const rate=String(stream.avg_frame_rate||'').split('/').map(Number);
  let fps=rate.length===2?rate[0]/rate[1]:rate[0];
  if(!Number.isFinite(fps)||fps<=0) {
    const fallback=String(stream.r_frame_rate||'').split('/').map(Number);
    fps=fallback.length===2?fallback[0]/fallback[1]:fallback[0];
  }
  const duration=Number(stream.duration??raw.format?.duration);
  if(!Number.isFinite(fps)||fps<=0||fps>240||!Number.isFinite(duration)||duration<=0||duration>3600) throw Error('Media duration or frame rate is unavailable');
  return {width,height,fps,duration};
}
