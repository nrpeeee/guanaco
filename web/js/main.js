/* Guanaco — frontend entry point. Native ES modules, no build step, no frameworks.
   Shutdown signal and boot sequence. */
import { loadChats } from './chats.js';
import { bindRag, loadRag } from './documents.js';
import { bindEvents, idFromHash } from './events.js';
import { bindArtifacts } from './artifacts.js';
import { applyTheme, bindSettings } from './settings-ui.js';
import { bindBackup } from './export-import.js';
import { checkHealth, loadCatalog, startLlamaBootRetry } from './models.js';
import { bindLlamaModels, bindModels } from './local-models.js';
import { bindProviders, loadProviders } from './provider-settings.js';
import { greeting, renderAll } from './render.js';
import { renderSystemPanel } from './prompts.js';
import { DEFAULTS, DEFAULT_PARAMS, DEFAULT_PRESETS, DEFAULT_PROMPTS, S } from './state.js';
import { bindTools, loadMcp } from './tools.js';
import { bindVoice } from './voice.js';
import { addFiles, addFolders, autosize } from './composer.js';
import { initNative, pickedToFiles } from './native.js';
import { newChat, openChat } from './nav.js';
import { $, api, ask, hydrateIcons, toast } from './util.js';

// ───────────────────────── shutdown ─────────────────────
// When the browser tab/window closes, signal the Go process to exit so it
// doesn't linger in the background. sendBeacon fires during unload and can't
// set headers, so /shutdown takes the per-run token in the body instead. A
// reload sends this too; the server waits a beat and cancels if the page
// comes back, so F5 doesn't leave you with a dead tab. Each tab also checks in
// on a timer, and the server only exits once no other tab is still alive.
// In -lan mode the server hands out no token and none of this runs.
// randomUUID needs a secure context; over plain http on a LAN address it doesn't exist.
const TAB_ID = 't' + (crypto.randomUUID?.() ?? [...crypto.getRandomValues(new Uint8Array(16))].map(b => b.toString(16).padStart(2, '0')).join(''));
const heartbeat = () => api('/tabs/alive', { method: 'POST', body: JSON.stringify({ id: TAB_ID }) }).catch(() => { });
window.addEventListener('beforeunload', () => {
  if (S.shutdownToken) navigator.sendBeacon('/shutdown', JSON.stringify({ token: S.shutdownToken, tab: TAB_ID }));
});
document.addEventListener('visibilitychange', () => { if (S.shutdownToken && document.visibilityState === 'visible') heartbeat(); });

// ───────────────────────── boot ─────────────────────────
(async function boot() {
  hydrateIcons();
  let settingsError = '';
  try {
    const saved = await api('/settings');
    S.settings = { ...structuredClone(DEFAULTS), ...saved, params: { ...DEFAULT_PARAMS, ...(saved.params || {}) }, modelSystems: { ...(saved.modelSystems || {}) } };
    if (!Array.isArray(S.settings.presets) || !S.settings.presets.length) S.settings.presets = structuredClone(DEFAULT_PRESETS);
    if (!Array.isArray(S.settings.prompts)) S.settings.prompts = structuredClone(DEFAULT_PROMPTS);
    if (typeof saved.system !== 'string' && S.settings.presetId) {
      const p = S.settings.presets.find(x => x.id === S.settings.presetId);
      if (p) S.settings.system = p.prompt || '';
    }
    if (!S.settings.provider) S.settings.provider = 'ollama';
    S.settingsLoaded = true;
  } catch (e) { settingsError = e.message || String(e); }
  try { S.shutdownToken = (await api('/shutdown-token')).token; } catch { }
  if (S.shutdownToken) { heartbeat(); setInterval(heartbeat, 20000); }
  S.draft = { system: '', params: {} };
  await initNative({
    onNewChat: () => newChat(),
    onThemeChange: () => { if (S.settings.theme === 'system') applyTheme(); },
    onFilesDropped: async entries => {
      $('#dropZone').classList.add('hidden');
      if (!entries.length) return;
      try {
        const items = await pickedToFiles(entries);
        const dirs = items.filter(x => x.rel && x.rel.includes('/'));
        const plain = items.filter(x => !x.rel || !x.rel.includes('/'));
        if (dirs.length) addFolders(dirs.map(x => ({ file: x.file, rel: x.rel })));
        if (plain.length) addFiles(plain.map(x => x.file));
      } catch (e) { toast('Could not attach dropped files: ' + e.message, true); }
    },
  });
  bindSettings();
  renderSystemPanel();
  bindEvents(); bindProviders(); bindModels(); bindLlamaModels(); bindBackup(); bindRag(); bindVoice(); bindTools(); bindArtifacts();
  if (S.settings.sidebarCollapsed || innerWidth <= 820) { $('#app').classList.add('collapsed'); $('#openSidebar').classList.remove('hidden'); }
  await Promise.all([checkHealth(), loadProviders()]);
  await Promise.all([loadCatalog(false, { startup: true }), loadChats(), loadRag(), loadMcp()]);
  startLlamaBootRetry();
  const id = idFromHash();
  if (id && S.chats.find(c => c.id === id)) await openChat(id); else renderAll();
  autosize();
  $('#input').focus();
  if (settingsError) ask({ title: 'Settings could not be loaded', msg: `${settingsError}. Defaults are in use for now, and nothing you change in settings will be saved.`, input: false });
  let healthTimer = null;
  const startHealthPoll = () => { if (!healthTimer) healthTimer = setInterval(checkHealth, 10000); };
  const stopHealthPoll = () => { if (healthTimer) { clearInterval(healthTimer); healthTimer = null; } };
  if (!document.hidden) startHealthPoll();
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) stopHealthPoll();
    else { checkHealth(); startHealthPoll(); }
  });
  setInterval(() => { if (!document.hidden && $('#app').classList.contains('empty')) $('#greeting').innerHTML = greeting(); }, 60000);
})();
