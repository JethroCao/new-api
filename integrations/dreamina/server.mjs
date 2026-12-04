import { readFile } from 'node:fs/promises';
import { isAbsolute, join, resolve } from 'node:path';
import { Bridge, validateConfig, createServer } from './bridge.mjs';
import {OSSStorage} from './oss-storage.mjs';
import { GatewayTaskReader } from './gateway-task-reader.mjs';

let bridge, server, timer, cleanupTimer, stopping = false;
async function stop(exitCode = 0) {
  if (stopping) return;
  stopping = true;
  clearTimeout(timer);
  clearInterval(cleanupTimer);
  if (server) await new Promise(done => { server.close(done); server.closeIdleConnections(); });
  if (bridge) await bridge.close();
  process.exitCode = exitCode;
}

try {
  if (!process.env.DREAMINA_BRIDGE_CONFIG) throw new Error('Set DREAMINA_BRIDGE_CONFIG to your configuration JSON path');
  const input = JSON.parse(await readFile(resolve(process.env.DREAMINA_BRIDGE_CONFIG), 'utf8'));
  const config = validateConfig({ ...input, token: process.env.DREAMINA_BRIDGE_TOKEN, databaseUrl:process.env.DREAMINA_DATABASE_URL });
  const oss = config.oss ? OSSStorage.fromEnvironment(config.oss) : null;
  const gatewayDatabaseUrl = process.env.DREAMINA_GATEWAY_DATABASE_URL;
  if (!!gatewayDatabaseUrl !== (config.gatewayChannelId !== undefined)) throw new Error('Set both DREAMINA_GATEWAY_DATABASE_URL and gatewayChannelId to enable gateway confirmation');
  // Preflight never creates a canvas, changes space, authorizes a debit, or
  // starts a login flow. The operator prepares a dedicated CLI profile.
  const probe = new Bridge(config);
  let archive;
  if (input.archiveConfig !== undefined) {
    if (typeof input.archiveConfig !== 'string' || !isAbsolute(input.archiveConfig)) throw new Error('Expected an absolute archive configuration path');
    const previous = JSON.parse(await readFile(input.archiveConfig, 'utf8'));
    const prior = validateConfig({...previous, token:config.token, databaseUrl:config.databaseUrl});
    if (config.storage !== 'database' || prior.storage !== 'database' ||
        !config.gatewayChannelId || prior.gatewayChannelId !== config.gatewayChannelId ||
        prior.space !== config.space || prior.publicUrl !== config.publicUrl ||
        resolve(prior.dataDir) === resolve(config.dataDir)) throw new Error('Archive must belong to the same team, channel, and public endpoint, with separate storage');
    // A historical account may have left the team. Its deliveries need only
    // the saved job and OSS access. Never run its CLI or start its scheduler.
    archive = new Bridge(prior, () => { throw new Error('Archived tasks cannot invoke the CLI'); });
    const marker = JSON.parse(await readFile(join(prior.dataDir, '.database-storage.json'), 'utf8'));
    if (marker.version !== 1 || marker.context !== archive.contextKey || archive.contextKey === probe.contextKey) throw new Error('Archived task storage identity mismatch');
    archive.oss = prior.oss ? OSSStorage.fromEnvironment(prior.oss) : null;
  }
  await probe.preflight();
  if (process.argv.includes('--check')) {
    if (gatewayDatabaseUrl) {
      const reader = await GatewayTaskReader.open({url:gatewayDatabaseUrl,channelId:config.gatewayChannelId});
      try { await reader.inspect([{id:'00000000-0000-0000-0000-000000000000',taskId:'task_gateway_configuration_probe'}]); }
      finally { await reader.close(); }
    }
    console.log('Dreamina context and model configuration verified (no generation performed).');
  } else {
    bridge = await Bridge.open(config);
    bridge.oss = oss;
    if (gatewayDatabaseUrl) bridge.gatewayTaskReader = await GatewayTaskReader.open({url:gatewayDatabaseUrl,channelId:config.gatewayChannelId});
    bridge.promptLimits = probe.promptLimits;
    bridge.catalogs = probe.catalogs;
    bridge.catalogCheckedAt = probe.catalogCheckedAt;
    bridge.onEvent = event => console.log(JSON.stringify(event));
    if (archive) {
      archive.store = bridge.store.readOnlyContext(archive.contextKey);
      if (!await archive.store.initialized()) throw new Error('Archived task storage is unavailable');
    }
    server = createServer(bridge, archive);
    await new Promise((done, reject) => { server.once('error', reject); server.listen(config.port, config.host, done); });
    console.log('Dreamina bridge listening on ' + config.host + ':' + config.port);
    async function poll() {
      if (stopping) return;
      // Keep scheduling free workers while other CLI calls are still waiting.
      timer = setTimeout(poll, config.pollMs);
      try { await bridge.tick(); } catch {
        console.error('Job persistence failed; bridge stopped to protect submission identities.');
        await stop(1); return;
      }
    }
    timer = setTimeout(poll, 0);
    cleanupTimer=setInterval(()=>{
      if(stopping||bridge.mediaCleanup)return;
      bridge.cleanupMedia().then(result=>console.log(JSON.stringify({event:'dreamina_media_cleanup',...result})))
        .catch(()=>console.error('Media cleanup failed; files retained for the next pass.'));
    },60000);
    process.once('SIGINT', () => void stop());
    process.once('SIGTERM', () => void stop());
  }
} catch (error) {
  // Configuration/preflight failures contain only our own messages. Never
  // print upstream responses, subprocess stderr, environment or credentials.
  console.error(error.code === 'EEXIST' ? 'Data directory locked. Verify its recorded PID has stopped before removing .lock.' : error.message);
  await stop(1);
}
