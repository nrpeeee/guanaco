import { loadProviders, isLocal, provById, provName, provParams } from './provider-settings.js';
import { S, PARAM_LABELS, saveSettings } from './state.js';
import { $, api, toast, $$, esc, fmtBytes, fmtCtx, ic, chipName } from './util.js';
import { queueContextMeter } from './context-meter.js';
import { updateCmpUI } from './events.js';
import { updateToolsUI } from './tools.js';
import { modelIcon, modelFamily } from './model-icons.js';

modelIcon.fallback = ic('chip');
// Trigger-button icon: the model's family badge when known, else the provider/type icon.
const triggerIcon = (model, kind) => (model && modelFamily(model)) ? modelIcon(model) : ic(kind);

// Backend health indicator

// ───────────────────────── health ─────────────────────────
// Look for Ollama on its usual addresses; if it isn't running and is installed,
// offer to start it. quiet = automatic attempt (detect only, no toasts unless found).
let fixing = false;
export async function ollamaFix(quiet = false) {
  if (fixing) return; fixing = true;
  try {
    if (!quiet) toast('Looking for Ollama…');
    const d = await api('/ollama/detect', { method: 'POST' });
    if (d.ok) {
      if (!quiet || d.changed) toast(d.changed ? `Ollama found at ${d.url}` : 'Ollama is running');
      await checkHealth(); loadCatalog(); return;
    }
    if (quiet) return;
    if (d.installed || S.ollamaInstalled) {
      toast('Starting Ollama…');
      await api('/ollama/start', { method: 'POST' });
      toast('Ollama started'); await checkHealth(); loadCatalog(); return;
    }
    toast('Ollama not found. Install it from ollama.com, then click again', true);
  } catch (e) { if (!quiet) toast(e.message, true); }
  finally { fixing = false; }
}

// llama-server is started by the user (scripts/llama-server.bat), so this only detects it.
export async function llamaFix(quiet = false) {
  try {
    const d = await api('/llamacpp/detect', { method: 'POST' });
    if (d.ok) { if (!quiet) toast(d.changed ? `llama.cpp found at ${d.url}` : 'llama.cpp is running'); await checkHealth(); loadCatalog(true); return; }
    if (!quiet) toast('llama.cpp not found. Start it with scripts\\llama-server.bat (or llama-server -m model.gguf --port 8080), then click Detect', true);
  } catch (e) { if (!quiet) toast(e.message, true); }
}

let checking = false;
export async function checkHealth() {
  if (checking) return; checking = true;
  const st = $('#ollamaStatus');
  try {
    const h = await api('/health');
    const was = S.online; S.online = h.ok;
    const wasLlama = S.llama?.ok;
    const ll = h.llamacpp || {};
    S.llama = ll;
    S.ollamaInstalled = !!h.installed; $('#ollamaUrlTxt').textContent = h.ollama_url;
    S.ollamaVer = h.ollama; S.ollamaUrl = h.ollama_url; S.serverDown = false;
    S.lanUrls = h.lan_urls || [];
    renderStatus();
    if (h.ok && was === false) loadCatalog(); // the first load is boot's own
    if (ll.ok && ll.enabled && wasLlama === false) loadCatalog(true);
    if (!h.ok && !ll.ok && !S.autoDetected) { S.autoDetected = true; ollamaFix(true); }
  } catch {
    S.online = false; S.serverDown = true; st.className = 'status bad'; $('.txt', st).textContent = 'Guanaco server offline';
  } finally { checking = false; }
}

// Unified model catalog and model picker

// ───────────────────────── models (unified catalog) ─────────────────────────
export const curProv = () => S.settings.provider || 'ollama';
export const currentModel = () => S.settings.model;
export const capKey = (p, m) => (p || 'ollama') + '|' + m;
export const localImageEntry = () => S.settings.imageGenUrl
  ? { provider: 'local-image', id: S.settings.imageGenModel || 'local-image', name: S.settings.imageGenModel || 'Local image server', local: true, image_gen: true, modalities: ['image-gen'] }
  : null;
export const findModel = (p, m) => {
  if (p === 'local-image') {
    const e = localImageEntry();
    return e && (!m || m === e.id || m === 'local-image') ? { ...e, id: m || e.id } : null;
  }
  return S.models.find(x => x.provider === (p || 'ollama') && x.id === m);
};
// Helper to exclude tokenizer/vocab and projector GGUF files
const isRunnableModel = m => {
  const name = (m.id || m.name || '').toLowerCase();
  return !name.startsWith('ggml-vocab-') && !name.startsWith('mmproj-') && !name.includes('/mmproj-');
};

const AUDIO_MODEL_RE = /(^|[-_/:.\\])(audio|omni|gemma[-_]?3n|ultravox|voxtral|phi[-_]?4[-_]?multimodal|minicpm[-_]?o|meralion|gemini)/i;
const MUSIC_GEN_MODEL_RE = /(^|[-_/:.\\])(ace[-_]?music|ace[-_]?step|musicgen|diffrhythm|heartmula)/i;
const IMAGE_GEN_MODEL_RE = /(^|[-_/:.\\])(flux([0-9.]|$|[-_.:])|z[-_]?image|sd(xl|1\.?5|2\.?1|3(\.?5)?|$|[-_.:])|stable[-_]?diffusion|qwen[-_]?image|lumina|pixart|auraflow|imagen|dall[-_]?e|hidream)/i;
const VISION_MODEL_RE = /(^|[-_/:.\\])(vl|vlm|vision|llava|bakllava|moondream|minicpm[-_]?v|minicpm[-_]?o|internvl|pixtral|qwen[0-9.]*[-_]?vl|qwen[0-9.]*[-_]?omni|gemma[-_]?3|gemma[-_]?3n|llama[-_]?3\.2[-_]?vision|llama[-_]?4|phi[-_]?3\.5[-_]?vision|phi[-_]?4[-_]?multimodal|molmo|smolvlm|granite[-_]?vision|mistral[-_]?small[-_]?3\.1|kimi[-_]?vl|glm[-_]?4\.?5v|cogvlm|paligemma)($|[-_/:.\\0-9])/i;
const GEMMA3_TEXT_ONLY_RE = /gemma[-_]?3[-_:]?(270m|1b)\b/i;

export const isAudioModelName = id => AUDIO_MODEL_RE.test(String(id || ''));
export const isMusicModelName = id => MUSIC_GEN_MODEL_RE.test(String(id || ''));
export const isImageModelName = id => IMAGE_GEN_MODEL_RE.test(String(id || ''));
export const isVisionModelName = id => {
  const s = String(id || '').trim();
  return VISION_MODEL_RE.test(s) && !GEMMA3_TEXT_ONLY_RE.test(s);
};

export function classifyModelModalities(entry) {
  if (!entry) return [];
  const id = entry.id || entry.name || '';
  if (entry.music_gen || entry.modalities?.includes('music-gen') || isMusicModelName(id)) return ['music-gen'];
  if (entry.image_gen || entry.modalities?.includes('image-gen') || isImageModelName(id)) return ['image-gen'];
  const mods = ['text'];
  const cap = S.caps[capKey(entry.provider, entry.id)];
  const hasVis = entry.vision === true || entry.modalities?.includes('vision') || cap?.capabilities?.includes('vision') || (entry.vision !== false && !cap && isVisionModelName(id));
  const hasAud = entry.audio === true || entry.modalities?.includes('audio') || cap?.capabilities?.includes('audio') || (entry.audio !== false && isAudioModelName(id));
  if (hasVis) mods.push('vision');
  if (hasAud) mods.push('audio');
  return mods;
}

function annotateCatalogModel(m) {
  const mods = classifyModelModalities(m);
  const out = { ...m, modalities: mods };
  if (mods.includes('music-gen')) {
    out.music_gen = true;
    out.image_gen = false;
    out.vision = false;
    out.audio = false;
  } else if (mods.includes('image-gen')) {
    out.image_gen = true;
    out.music_gen = false;
    out.vision = false;
    out.audio = false;
  }
  return out;
}

export function modelModalities(p, m) {
  if (p === 'local-music') return ['music-gen'];
  if (p === 'local-image') return ['image-gen'];
  const entry = findModel(p, m);
  if (entry) return classifyModelModalities(entry);
  if (isMusicModelName(m)) return ['music-gen'];
  if (isImageModelName(m)) return ['image-gen'];
  const mods = ['text'];
  if (hasCap(p, m, 'vision') || isVisionModelName(m)) mods.push('vision');
  if (hasCap(p, m, 'audio') || isAudioModelName(m)) mods.push('audio');
  return mods;
}

const isEnabledProvider = provId => {
  const p = provById(provId);
  return !p || !!p.enabled;
};
const isNonChatProvider = provId => provId === 'comfyui' || provId === 'local-image' || provId === 'local-music';
const isAutoChatModel = m => {
  if (!m || !m.id || isNonChatProvider(m.provider)) return false;
  if (!isEnabledProvider(m.provider)) return false;
  return !m.image_gen && !m.music_gen && isTextChatModel(m.provider, m.id);
};
const enabledLlamaProvider = () => S.providers.find(p => p.kind === 'llamacpp' && p.enabled) || null;

let userSelectedModel = false;
let bootAutoSelected = false;

function pickDefaultChatModel() {
  const llamaProv = enabledLlamaProvider();
  const ll = S.settings.lastLocal;
  const llEntry = ll && findModel(ll.provider, ll.model);

  // 1. Prefer enabled llama.cpp local text-chat models first when local models exist.
  if (llamaProv) {
    const llamaModels = S.models.filter(m => m.provider === llamaProv.id && m.local && isAutoChatModel(m));
    if (llamaModels.length) {
      if (llEntry && llEntry.provider === llamaProv.id && isAutoChatModel(llEntry)) return llEntry;
      return llamaModels[0];
    }
  }

  // 2. Otherwise prefer saved lastLocal or any enabled local text-chat model.
  if (llEntry && llEntry.local && isAutoChatModel(llEntry)) return llEntry;
  const localChat = S.models.find(m => m.local && isAutoChatModel(m));
  if (localChat) return localChat;

  // 3. Never fall back to a cloud model: going to the cloud is the user's choice.
  return null;
}

export async function loadCatalog(fresh = false, { startup = false } = {}) {
  try {
    const r = await api('/catalog' + (fresh ? '?fresh=1' : ''));
    S.models = (r.models || []).filter(isRunnableModel).map(annotateCatalogModel);
    S.catalogErrors = r.errors || {};
  } catch (e) { S.models = []; S.catalogErrors = { ollama: e.message }; }

  const curP = curProv(), curM = currentModel();
  const curFound = findModel(curP, curM);
  const curValidChat = !!curFound && isAutoChatModel(curFound);
  const curInvalidStartup = startup && (isNonChatProvider(curP) || !isEnabledProvider(curP) || (curM && !isTextChatModel(curP, curM)));
  const llamaProv = enabledLlamaProvider();
  const llamaBooting = !!(llamaProv && S.catalogErrors[llamaProv.id]);

  // Preserve a saved local llama.cpp chat model in lastLocal while llama-server is booting.
  if (llamaBooting && curP === llamaProv.id && curM && isTextChatModel(curP, curM) && !S.settings.lastLocal) {
    S.settings.lastLocal = { provider: curP, model: curM };
  }

  // Upgrade an automatic boot fallback to llama.cpp once llama-server binds and exposes local chat models.
  const preferLlamaUpgrade = !userSelectedModel && llamaProv && curP !== llamaProv.id
    && S.models.some(m => m.provider === llamaProv.id && m.local && isAutoChatModel(m))
    && (!curM || !curValidChat || bootAutoSelected);

  // Never auto-select comfyui (or any image-gen / music-gen model) as the default model.
  if (!curFound || !isEnabledProvider(curP) || curInvalidStartup || preferLlamaUpgrade) {
    const chatSel = S.chat && findModel(S.chat.provider, S.chat.model);
    const picked = (chatSel && isAutoChatModel(chatSel) && (chatSel.local || !isLocal(curP, curM)) && !preferLlamaUpgrade) ? chatSel : pickDefaultChatModel();
    if (picked) {
      const was = (!startup && curM && !isNonChatProvider(curP) && isTextChatModel(curP, curM) && !bootAutoSelected)
        ? `${curM} (${provName(curP)})` : '';
      S.settings.provider = picked.provider;
      S.settings.model = picked.id;
      if (picked.local) S.settings.lastLocal = { provider: picked.provider, model: picked.id };
      bootAutoSelected = true;
      saveSettings();
      if (was && (picked.provider !== curP || picked.id !== curM)) toast(`${was} isn't available — switched to ${picked.local ? 'local ' : ''}${picked.id}`);
    } else if (curInvalidStartup || isNonChatProvider(curP) || !isEnabledProvider(curP) || isLocal(curP, curM)) {
      const repairedBad = isNonChatProvider(curP) || (curM && !isTextChatModel(curP, curM));
      if (isNonChatProvider(curP) || !isEnabledProvider(curP)) {
        S.settings.provider = llamaProv ? llamaProv.id : 'ollama';
      }
      // Remembered, so it is selected again once its server is up.
      if (curM && isLocal(curP, curM) && isTextChatModel(curP, curM)) S.settings.lastLocal = { provider: curP, model: curM };
      S.settings.model = '';
      if (repairedBad) saveSettings();
    }
    // an explicitly chosen cloud model whose list failed to load is kept as-is;
    // the request will fail visibly instead of being rerouted.
  }
  renderModelList(); updateModelUI();
  scheduleCatalogRetry();
}

const LLAMA_BOOT_RETRY_DELAYS = [800, 2000, 4000];
let llamaRetryTimer = null;
let llamaRetryGen = 0;

export function cancelLlamaBootRetry() {
  llamaRetryGen++;
  if (llamaRetryTimer) {
    clearTimeout(llamaRetryTimer);
    llamaRetryTimer = null;
  }
}

// When llama.cpp is enabled on boot (or toggled on), retry discovery with
// short backoff (800ms, 2s, 4s) so the status badge updates and the chat model
// activates automatically once llama-server binds port 8080.
export function startLlamaBootRetry() {
  cancelLlamaBootRetry();
  const llamaProv = enabledLlamaProvider();
  if (!llamaProv) return;
  if (S.llama?.ok && S.models.some(m => m.provider === llamaProv.id && isAutoChatModel(m))) return;

  const gen = llamaRetryGen;
  let step = 0;
  const scheduleNext = () => {
    if (gen !== llamaRetryGen) return;
    const lp = enabledLlamaProvider();
    if (!lp) return;
    if (S.llama?.ok && S.models.some(m => m.provider === lp.id && isAutoChatModel(m))) return;
    if (step >= LLAMA_BOOT_RETRY_DELAYS.length) return;
    const delay = LLAMA_BOOT_RETRY_DELAYS[step++];
    llamaRetryTimer = setTimeout(async () => {
      llamaRetryTimer = null;
      if (gen !== llamaRetryGen) return;
      const curLp = enabledLlamaProvider();
      if (!curLp) return;
      await checkHealth();
      if (gen !== llamaRetryGen || !enabledLlamaProvider()) return;
      await loadCatalog(true);
      if (gen !== llamaRetryGen) return;
      if (!S.llama?.ok || !S.models.some(m => m.provider === curLp.id && isAutoChatModel(m))) {
        scheduleNext();
      }
    }, delay);
  };
  scheduleNext();
}

// Retry a few times with backoff while no enabled text-chat model loaded.
let catalogRetries = 0, catalogTimer = null;
function scheduleCatalogRetry() {
  if (S.models.some(isAutoChatModel)) { catalogRetries = 0; return; }
  if (catalogTimer || catalogRetries >= 3) return;
  if (!Object.keys(S.catalogErrors).some(id => provById(id)?.enabled)) return;
  const delay = 4000 * 2 ** catalogRetries++;
  catalogTimer = setTimeout(() => { catalogTimer = null; loadCatalog(true); }, delay);
}

const IMAGE_GEN_CAPS = new Set(['image', 'image_generation', 'image-generation', 'generate_image', 'diffusion']);
const IMAGE_GEN_ARCH_RE = /^(flux|flux2|zimage|z-image|sd|sdxl|sd3|stable-diffusion|diffusion|lumina|pixart|auraflow|qwen-image|imagen)/i;

export function isImageGenShowInfo(info) {
  const caps = Array.isArray(info?.capabilities) ? info.capabilities.map(c => String(c).toLowerCase()) : [];
  if (caps.some(c => IMAGE_GEN_CAPS.has(c))) return true;
  if (caps.includes('completion')) return false;
  const fam = info?.details?.family || '';
  const fams = Array.isArray(info?.details?.families) ? info.details.families : [];
  const arch = info?.model_info?.['general.architecture'] || '';
  return [fam, arch, ...fams].some(x => {
    const s = String(x || '').trim();
    return s && (IMAGE_GEN_ARCH_RE.test(s) || /diffusion/i.test(s));
  });
}

export async function getCaps(provider, model) {
  if (!model) return null;
  if (provider === 'local-image') {
    const k = capKey(provider, model);
    S.caps[k] = { capabilities: ['image_gen'], details: {}, ctx: null };
    return S.caps[k];
  }
  if (provider === 'local-music' || isMusicModelName(model)) {
    const k = capKey(provider, model);
    S.caps[k] = { capabilities: ['music_gen'], details: {}, ctx: null };
    return S.caps[k];
  }
  const k = capKey(provider, model);
  if (S.caps[k]) return S.caps[k];
  const entry = findModel(provider, model);
  if (entry?.music_gen) {
    S.caps[k] = { capabilities: ['music_gen'], details: {}, ctx: null };
    return S.caps[k];
  }
  if (entry?.image_gen || isImageModelName(model)) {
    S.caps[k] = { capabilities: ['image_gen'], details: {}, ctx: null };
    return S.caps[k];
  }
  if ((provider || 'ollama') === 'ollama') {
    try {
      const info = await api('/show', { method: 'POST', body: JSON.stringify({ model }) });
      const mi = info.model_info || {};
      const ctxKey = Object.keys(mi).find(x => x.endsWith('.context_length'));
      const caps = Array.isArray(info.capabilities) ? [...info.capabilities] : ['completion'];
      if (!caps.includes('audio') && isAudioModelName(model)) caps.push('audio');
      if (isImageGenShowInfo(info) || entry?.image_gen) {
        if (!caps.includes('image_gen')) caps.push('image_gen');
        if (entry) { entry.image_gen = true; entry.modalities = ['image-gen']; }
      } else if (entry) {
        entry.vision = caps.includes('vision');
        entry.audio = caps.includes('audio');
        entry.modalities = classifyModelModalities(entry);
      }
      S.caps[k] = { capabilities: caps, details: info.details || {}, ctx: ctxKey ? mi[ctxKey] : null };
    } catch { return { capabilities: entry?.image_gen ? ['image_gen'] : ['completion'], details: {}, ctx: null }; } // not cached: Ollama may just be starting
  } else {
    const caps = ['completion'];
    if (entry?.vision === true || entry?.modalities?.includes('vision') || (entry?.vision !== false && isVisionModelName(model))) caps.push('vision');
    if (entry?.audio === true || entry?.modalities?.includes('audio') || (entry?.audio !== false && isAudioModelName(model))) caps.push('audio');
    // llama-server doesn't say which models think, and its chat templates take
    // enable_thinking either way, so llama.cpp models always get the Think toggle.
    if (entry?.thinking || (provById(provider)?.kind === 'llamacpp' && entry?.thinking !== false)) caps.push('thinking');
    S.caps[k] = { capabilities: caps, details: {}, ctx: entry?.context || null };
  }
  return S.caps[k];
}
export const hasCap = (p, m, c) => S.caps[capKey(p, m)]?.capabilities?.includes(c);
export const isMusicModel = (p, m) => p === 'local-music' || !!hasCap(p, m, 'music_gen') || !!findModel(p, m)?.music_gen || isMusicModelName(m);
export const isImageModel = (p, m) => (p === 'local-image' && !!S.settings.imageGenUrl) || !!hasCap(p, m, 'image_gen') || !!findModel(p, m)?.image_gen || (!isMusicModel(p, m) && isImageModelName(m));
export const isTextChatModel = (p, m) => !!m && !isImageModel(p, m) && !isMusicModel(p, m);
export const isVisionModel = (p, m) => isTextChatModel(p, m) && (!!hasCap(p, m, 'vision') || modelModalities(p, m).includes('vision'));
export const isAudioInputModel = (p, m) => isTextChatModel(p, m) && (!!hasCap(p, m, 'audio') || modelModalities(p, m).includes('audio'));

// Find best available text-chat model matching required input modalities ('vision' / 'audio').
// Returns { local, sameCloud, cloud } so callers can auto-switch locally without silently leaking to cloud.
export function findModelForNeeds({ image = false, audio = false } = {}) {
  const cur = curProv();
  const candidates = S.models.filter(m => {
    const prov = provById(m.provider);
    if (prov && !prov.enabled) return false;
    if (!isTextChatModel(m.provider, m.id)) return false;
    const mods = classifyModelModalities(m);
    if (image && !mods.includes('vision')) return false;
    if (audio && !mods.includes('audio')) return false;
    return true;
  });
  const score = m => (m.provider === cur ? 4 : 0) + (m.local ? 2 : 0) + (m.vision === true || m.audio === true ? 1 : 0);
  candidates.sort((a, b) => score(b) - score(a));
  const local = candidates.find(m => m.local) || null;
  const sameCloud = !isLocal(cur, currentModel()) ? (candidates.find(m => !m.local && m.provider === cur) || null) : null;
  const cloud = candidates.find(m => !m.local) || null;
  return { local, sameCloud, cloud };
}

export function findBestModelForModality(modality) {
  if (modality === 'vision') return findModelForNeeds({ image: true });
  if (modality === 'audio') return findModelForNeeds({ audio: true });
  if (modality === 'image-gen') {
    const local = S.models.find(m => m.local && isImageModel(m.provider, m.id)) || localImageEntry();
    return { local, sameCloud: null, cloud: null };
  }
  if (modality === 'music-gen') {
    const local = S.models.find(m => m.local && isMusicModel(m.provider, m.id)) || null;
    return { local, sameCloud: null, cloud: null };
  }
  return { local: S.models.find(m => m.local && isTextChatModel(m.provider, m.id)) || null, sameCloud: null, cloud: null };
}

// Auto-detect Ollama image-capable models via POST /api/show.
export async function detectOllamaImageModels(force = false) {
  const ollamaModels = S.models.filter(m => m.provider === 'ollama');
  let changed = false;
  for (const m of ollamaModels) {
    const k = capKey('ollama', m.id);
    if (force) delete S.caps[k];
    if (!S.caps[k] && !m.image_gen) {
      const prev = !!m.image_gen;
      await getCaps('ollama', m.id);
      if (hasCap('ollama', m.id, 'image_gen')) {
        m.image_gen = true;
        if (!prev) changed = true;
      }
    }
  }
  if (changed) { renderModelList(); updateModelUI(); }
  return ollamaModels.filter(m => isImageModel('ollama', m.id));
}

// Footer status chip: the provider in use, green when reachable, "offline" when not.
// Ollama and llama.cpp are probed by /api/health; cloud and custom endpoints count as up
// unless their model list failed to load.
export function renderStatus() {
  const st = $('#ollamaStatus');
  if (!st || S.serverDown) return;
  const prov = curProv(), kind = provById(prov)?.kind || (prov === 'ollama' ? 'ollama' : '');
  if (kind === 'ollama' && S.online === null) return; // still connecting
  let ok, title;
  if (kind === 'ollama') { ok = S.online; title = ok ? `Ollama ${S.ollamaVer || ''} at ${S.ollamaUrl || ''}` : 'Ollama is not running. Click to detect or start it'; }
  else if (kind === 'llamacpp') { ok = !!S.llama?.ok; title = ok ? `llama.cpp at ${S.llama.url}` : 'llama.cpp is not running. Click to detect it'; }
  else { ok = !S.catalogErrors[prov]; title = ok ? provName(prov) : `${provName(prov)} could not be reached: ${S.catalogErrors[prov]}`; }
  st.className = 'status ' + (ok ? 'ok' : 'bad') + (ok ? '' : ' fixable');
  $('.txt', st).textContent = ok ? provName(prov) : (currentModel() ? `${provName(prov)} offline` : 'Offline');
  st.title = title;
}

export async function updateModelUI() {
  renderStatus();
  const prov = curProv(), model = currentModel(), local = isLocal(prov, model);
  const entry = findModel(prov, model);
  const imgModel = isImageModel(prov, model);
  const musModel = isMusicModel(prov, model);
  $('#modelName').textContent = model ? chipName(entry?.name || model) : (S.models.length ? 'Select model' : 'No models');
  $('#modelBtn').title = model ? (entry?.name || model) : '';
  $('#modelProvIc').innerHTML = triggerIcon(model, musModel ? 'music' : imgModel ? 'image' : (local ? 'chip' : 'cloud'));
  $('#modelProvIc').className = 'prov-ic ' + (local ? 'local' : 'cloud');
  $('#modelCloud').textContent = provName(prov);
  $('#modelCloud').classList.toggle('hidden', local || !model);
  $('#composer').classList.toggle('cloud', !local && !!model);
  $('#disclaimer').innerHTML = !local && model
    ? `${ic('cloud')} Messages in this chat are sent to <b>${esc(provName(prov))}</b>. Local models never leave your PC.`
    : musModel
      ? 'Local music generation — describe music to generate, or use <code>/music</code> with <code>--duration</code> / <code>--seed</code>.'
      : imgModel
        ? 'Local image generation — describe an image to generate, or use <code>/image</code> with <code>--size</code> / <code>--steps</code>.'
        : 'Models can make mistakes. Double-check important answers.';
  const inp = $('#input');
  if (inp) {
    const empty = !S.chat || !S.chat.messages.length;
    inp.placeholder = musModel ? 'Describe music to generate…' : imgModel ? 'Describe an image to generate…' : (empty ? 'Message' : 'Reply…');
  }
  applyParamVisibility();

  await getCaps(prov, model); // for hasCap below
  if (prov !== curProv() || model !== currentModel()) return; // selection changed meanwhile
  const nowImg = isImageModel(prov, model), nowMus = isMusicModel(prov, model);
  if (nowImg !== imgModel || nowMus !== musModel) {
    $('#modelProvIc').innerHTML = triggerIcon(model, nowMus ? 'music' : nowImg ? 'image' : (local ? 'chip' : 'cloud'));
    if (inp) inp.placeholder = nowMus ? 'Describe music to generate…' : nowImg ? 'Describe an image to generate…' : ((!S.chat || !S.chat.messages.length) ? 'Message' : 'Reply…');
  }
  const think = hasCap(prov, model, 'thinking');
  $('#thinkToggle').classList.toggle('hidden', !think);
  $('#thinkToggle').classList.toggle('on', think && S.settings.thinkMode === 'on');
  updateCmpUI(); updateToolsUI(); queueContextMeter();
}

// Hide generation controls the current provider doesn't support.
function applyParamVisibility() {
  const allowed = provParams(curProv());
  const hidden = [];
  $$('#pane-settings [data-param]').forEach(el => {
    const ok = allowed.includes(el.dataset.param);
    el.classList.toggle('hidden', !ok);
    if (!ok) hidden.push(PARAM_LABELS[el.dataset.param]);
  });
  const note = $('#paramNote');
  note.classList.toggle('hidden', !hidden.length);
  note.textContent = hidden.length ? `${provName(curProv())} doesn't support ${hidden.join(', ')} — those stay Ollama-only and aren't sent.` : '';
  $('#paramProv').textContent = provName(curProv());
}

export function renderModelList() {
  const q = S.modelQuery.trim().toLowerCase();
  const list = $('#modelList');
  const enabled = S.providers.filter(p => p.enabled);
  if (!enabled.length && !S.models.length) { list.innerHTML = `<div class="mm-empty">Can't reach the Guanaco server.</div>`; return; }
  let html = S.menuFor === 'cmp' ? `<div class="mm-hint">Compare ${esc(currentModel() || 'the selected model')} with…</div>` : '';
  for (const p of enabled) {
    const ms = S.models.filter(m => {
      if (m.provider !== p.id) return false;
      if (S.menuFor === 'cmp' && !isTextChatModel(m.provider, m.id)) return false;
      if (!q) return true;
      const mods = classifyModelModalities(m);
      return m.id.toLowerCase().includes(q) || (m.name || '').toLowerCase().includes(q) || mods.some(x => x.includes(q));
    });
    const err = S.catalogErrors[p.id];
    if (q && !ms.length) continue;
    html += `<div class="mm-group"><span class="mm-gh ${p.local ? 'loc' : 'cld'}">${ic(p.local ? 'chip' : 'cloud')}${esc(p.name)}<em>${p.local ? 'local' : 'cloud'}</em></span>`;
    if (err) html += `<div class="mm-err">${ic('alert')}<span>${esc(err)}</span></div>`;
    else if (!ms.length) html += `<div class="mm-empty">${p.kind === 'ollama' ? 'No models yet — pull one from Ollama models.' : 'No models'}</div>`;
    for (const m of ms) {
      const sel = S.menuFor === 'cmp' ? (m.provider === S.cmp.provider && m.id === S.cmp.model) : (m.provider === curProv() && m.id === currentModel());
      const d = m.details || {};
      const mods = classifyModelModalities(m);
      const modTag = mods.includes('music-gen') ? 'music-gen'
        : mods.includes('image-gen') ? 'image-gen'
          : mods.filter(x => x !== 'text').join(' · ');
      const sub = m.local && p.kind === 'ollama' ? [modTag, d.parameter_size, d.quantization_level, fmtBytes(m.size)].filter(Boolean).join(' · ')
        : [p.local && !m.local ? 'cloud' : '', modTag, m.name !== m.id ? m.id : '', m.thinking ? 'thinking' : '', m.context ? fmtCtx(m.context) + ' ctx' : ''].filter(Boolean).join(' · ');
      html += `<button type="button" class="mm-item${sel ? ' sel' : ''}" data-prov="${esc(m.provider)}" data-model="${esc(m.id)}">
        <div class="mm-top">${modelIcon(m.id, m.name)}<span class="mm-name">${esc(m.name || m.id)}</span>${sel ? `<span class="check-ic">${ic('check')}</span>` : ''}</div>
        ${sub ? `<span class="mm-sub">${esc(sub)}</span>` : ''}</button>`;
    }
    html += '</div>';
  }
  const imgSrv = S.menuFor !== 'cmp' ? localImageEntry() : null;
  if (imgSrv && (!q || imgSrv.id.toLowerCase().includes(q) || imgSrv.name.toLowerCase().includes(q) || 'image-gen'.includes(q))) {
    const sel = curProv() === 'local-image';
    html += `<div class="mm-group"><span class="mm-gh loc">${ic('image')}Local image server<em>local</em></span>
      <button type="button" class="mm-item${sel ? ' sel' : ''}" data-prov="local-image" data-model="${esc(imgSrv.id)}">
        <div class="mm-top">${modelIcon(imgSrv.id, imgSrv.name)}<span class="mm-name">${esc(imgSrv.name)}</span>${sel ? `<span class="check-ic">${ic('check')}</span>` : ''}</div>
        <span class="mm-sub">${esc('image-gen · ' + S.settings.imageGenUrl)}</span></button></div>`;
  }
  if (!S.providers.some(p => !p.local && p.enabled) && !q) html += `<button type="button" class="mm-add" data-providers>${ic('plus')}Add OpenAI, Anthropic, Gemini or a custom endpoint…</button>`;
  list.innerHTML = html || `<div class="mm-empty">No models match “${esc(q)}”</div>`;
}

export function selectModel(provider, model) {
  userSelectedModel = true;
  bootAutoSelected = false;
  const wasLocal = isLocal(curProv(), currentModel()), nowLocal = isLocal(provider, model);
  S.settings.provider = provider; S.settings.model = model;
  if (nowLocal && isTextChatModel(provider, model)) S.settings.lastLocal = { provider, model };
  saveSettings();
  if (S.chat) { S.chat.provider = provider; S.chat.model = model; }
  if (wasLocal && !nowLocal) toast(`Switched to ${provName(provider)} — messages will be sent to the cloud`);
  renderModelList(); updateModelUI(); queueContextMeter();
}
