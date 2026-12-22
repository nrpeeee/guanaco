// Sending and streaming a reply
import { beginFork, cacheChat, compactChat, isCompacting, isDeleted, saveChat, upsertMeta } from './chats.js';
import { queueRender, refreshMsg, renderAssistant, renderUser, syncPick } from './compare.js';
import { autosize, clearDraft, isReading, maybeAutoRouteForMedia, updateSendBtn } from './composer.js';
import { noteContextSize } from './context-meter.js';
import { ragRequestOpts } from './documents.js';
import { openModelMenu } from './events.js';
import { splitThink } from './markdown.js';
import { cancelOpen } from './nav.js';
import { capKey, curProv, currentModel, detectOllamaImageModels, findModel, getCaps, hasCap, isAudioInputModel, isImageModel, isMusicModel, isTextChatModel } from './models.js';
import { isLocal, provById, provParams } from './provider-settings.js';
import { appendMsg, isNearBottom, renderAll, renderTopbar, scrollToBottom } from './render.js';
import { hasOwnParam, paramOf, S, systemOf } from './state.js';
import { parseJsonSchema } from './settings-ui.js';
import { closeSlash, presetById } from './prompts.js';
import { denyPending, runToolCalls, toolsActive } from './tools.js';
import { $, api, readNDJSON, toast, uid } from './util.js';
import { speak, stopSpeak } from './voice.js';
import { nativeNotify } from './native.js';

// ───────────────────────── sending & streaming ─────────────────────────
function newChatObj() {
  const now = Date.now();
  return { id: uid(), title: 'New chat', provider: curProv(), model: currentModel(), created: now, updated: now, pinned: false, system: S.draft.system || '', params: { ...S.draft.params }, ...(S.draft.ragDocs?.length ? { ragDocs: [...S.draft.ragDocs] } : {}), messages: [] };
}

// Attached text is data, not instructions: a name can't carry quotes or newlines, and a
// literal </file> inside the text can't close the wrapper early.
const fileTag = (name, text) => `<file name="${String(name).replace(/[\r\n"<>]+/g, "'")}">\n${String(text).replace(/<\/(file)/gi, '<\\/$1')}\n</file>`;

// Normalized wire format: images carry their MIME type so cloud APIs get it right.
function toWire(msgs, system) {
  const out = [];
  if (system?.trim()) out.push({ role: 'system', content: system.trim() });
  const compactIdx = msgs.findLastIndex(m => m?.compacted);
  const active = compactIdx >= 0 ? msgs.slice(compactIdx) : msgs;
  for (const m of active) {
    if (m.role === 'user') {
      let c = m.content || '';
      const files = (m.attachments || []).filter(a => (a.kind === 'file' && a.text != null) || (a.kind === 'folder' && a.files?.length));
      if (files.length) {
        const block = files.map(f => (f.kind === 'folder'
          ? f.files.map(x => fileTag(f.name + '/' + x.path, x.text)).join('\n\n')
          : fileTag(f.name, f.text))).join('\n\n');
        c = block + (c ? '\n\n' + c : '');
      }
      const o = { role: 'user', content: c };
      if (m.images?.length) {
        const mimes = (m.attachments || []).filter(a => a.kind === 'image').map(a => a.mime);
        // an imported chat may hold { mime, data } objects, as renderUser also accepts
        o.images = m.images.map((raw, i) => ({ mime: mimes[i] || raw?.mime || '', data: typeof raw === 'string' ? raw : (raw?.data || '') }));
      }
      if (m.audio?.length) {
        const metas = (m.attachments || []).filter(a => a.kind === 'audio');
        o.audio = m.audio.map((raw, i) => ({
          format: metas[i]?.format || raw?.format || '',
          mime: metas[i]?.mime || raw?.mime || '',
          data: typeof raw === 'string' ? raw : (raw?.data || ''),
        }));
      }
      out.push(o);
    } else if (m.role === 'assistant' && !m.error && m.toolCalls?.some(c => ['done', 'error', 'denied'].includes(c.status))) {
      const st = splitThink(m.content || ''), done = m.toolCalls.filter(c => ['done', 'error', 'denied'].includes(c.status));
      out.push({ role: 'assistant', content: st ? st.content : (m.content || ''), tool_calls: done.map(c => ({ id: c.id, name: c.ns, args: c.args })) });
      done.forEach(c => out.push({ role: 'tool', tool_call_id: c.id, name: c.ns, content: c.result || '' }));
    } else if (m.role === 'assistant' && m.content) { // also what came before an error: the user saw it and may refer to it
      const st = splitThink(m.content);
      const body = st ? st.content : m.content;
      out.push({ role: 'assistant', content: m.compacted ? `[Compacted summary of earlier conversation]\n\n${body}` : body });
    } else if (m.role === 'assistant' && m.images?.length && !m.error) {
      const prompt = m.imageGen?.prompt ? `: ${m.imageGen.prompt}` : '';
      out.push({ role: 'assistant', content: `[Generated ${m.images.length} image${m.images.length === 1 ? '' : 's'}${prompt}]` });
    } else if (m.role === 'assistant' && m.musicGen && m.audio?.length && !m.error) {
      const prompt = m.musicGen?.prompt ? `: ${m.musicGen.prompt}` : '';
      out.push({ role: 'assistant', content: `[Generated music${prompt}]` });
    }
  }
  return out;
}

// Only params the provider supports are sent (the server filters again).
function buildParams(provider, model, chat) {
  const own = chat || S.draft, p = Object.fromEntries(Object.keys(S.settings.params).map(k => [k, paramOf(own, k)])), allowed = provParams(provider), o = {};
  const num = v => v !== '' && v != null && !isNaN(v);
  if (allowed.includes('temperature') && num(p.temperature)) o.temperature = Number(p.temperature);
  const prof = presetById(chat?.presetId || S.settings.presetId);
  if (allowed.includes('temperature') && prof?.temperature != null && !hasOwnParam(own, 'temperature')) o.temperature = Number(prof.temperature);
  if (allowed.includes('top_p') && num(p.top_p)) o.top_p = Number(p.top_p);
  if (allowed.includes('top_k') && num(p.top_k)) o.top_k = Number(p.top_k);
  if (allowed.includes('repeat_penalty') && num(p.repeat_penalty)) o.repeat_penalty = Number(p.repeat_penalty);
  if (allowed.includes('num_ctx')) {
    // 0 = "Model default": Ollama itself would fall back to 4K, so send the model's real context length.
    const nc = Number(p.num_ctx) > 0 ? Number(p.num_ctx) : Number(S.caps[capKey(provider, model)]?.ctx) || 0;
    if (nc > 0) o.num_ctx = nc;
  }
  if (allowed.includes('max_tokens') && num(p.num_predict) && Number(p.num_predict) > 0) o.max_tokens = Number(p.num_predict);
  if (allowed.includes('seed') && num(p.seed)) o.seed = Number(p.seed);
  return o;
}

// Parse "/image <prompt> [--size 1024x1024] [--steps 20] [--seed 42] [--n 1] [--model name]"
export function parseImageCommand(text) {
  const m = /^\/image(?:\s+([\s\S]*))?$/i.exec(String(text || '').trim());
  if (!m) return null;
  let rest = (m[1] || '').trim();
  const out = { prompt: '', size: '', steps: 0, seed: null, n: 1, model: '', negativePrompt: '' };
  // Quoted --neg / --negative first so spaces inside quotes are preserved.
  rest = rest.replace(/(?:^|\s)--(?:neg|negative)(?:=|\s+)(?:"([^"]+)"|'([^']+)')/gi, (_, dq, sq) => {
    out.negativePrompt = (dq || sq || '').trim();
    return ' ';
  });
  // --size 1024x1024 | --size=1024x1024 | size=1024x1024
  rest = rest.replace(/(?:^|\s)(?:--size(?:=|\s+)|size=)(\d{2,4}[x×]\d{2,4})(?=\s|$)/gi, (_, v) => {
    out.size = v.toLowerCase().replace('×', 'x');
    return ' ';
  });
  // --steps 20 | --steps=20 | steps=20
  rest = rest.replace(/(?:^|\s)(?:--steps(?:=|\s+)|steps=)(\d+)(?=\s|$)/gi, (_, v) => {
    out.steps = Number(v);
    return ' ';
  });
  // --seed 42 | --seed=42 | seed=42
  rest = rest.replace(/(?:^|\s)(?:--seed(?:=|\s+)|seed=)(-?\d+)(?=\s|$)/gi, (_, v) => {
    out.seed = Number(v);
    return ' ';
  });
  // --n 2 | --n=2 | n=2
  rest = rest.replace(/(?:^|\s)(?:--n(?:=|\s+)|n=)(\d+)(?=\s|$)/gi, (_, v) => {
    out.n = Number(v);
    return ' ';
  });
  // --model name | --model=name | model=name
  rest = rest.replace(/(?:^|\s)(?:--model(?:=|\s+)|model=)([^\s]+)(?=\s|$)/gi, (_, v) => {
    out.model = v.trim();
    return ' ';
  });
  out.prompt = rest.replace(/\s+/g, ' ').trim();
  return out;
}

// Parse "/music <prompt> [--duration 30] [--steps 16] [--bpm 110] [--key \"C minor\"] [--seed 42] [--lyrics \"...\"] [--neg \"...\"] [--model name] [--instrumental]"
export function parseMusicCommand(text) {
  const m = /^\/music(?:\s+([\s\S]*))?$/i.exec(String(text || '').trim());
  if (!m) return null;
  let rest = (m[1] || '').trim();
  const out = { prompt: '', lyrics: '', negativePrompt: '', duration: 0, steps: 0, bpm: 0, keyscale: '', timesignature: '', seed: null, model: '', instrumental: false };
  rest = rest.replace(/(?:^|\s)--lyrics(?:=|\s+)(?:"([^"]+)"|'([^']+)')/gi, (_, dq, sq) => {
    out.lyrics = (dq || sq || '').trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)--(?:neg|negative)(?:=|\s+)(?:"([^"]+)"|'([^']+)')/gi, (_, dq, sq) => {
    out.negativePrompt = (dq || sq || '').trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)--(?:key|keyscale)(?:=|\s+)(?:"([^"]+)"|'([^']+)')/gi, (_, dq, sq) => {
    out.keyscale = (dq || sq || '').trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--(?:key|keyscale)(?:=|\s+)|key=)([A-Ga-g][#b]?\s+(?:major|minor|maj|min))(?=\s|$)/gi, (_, v) => {
    out.keyscale = v.trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--(?:key|keyscale)(?:=|\s+)|key=)([^\s]+)(?=\s|$)/gi, (_, v) => {
    out.keyscale = v.replace(/_/g, ' ').trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--bpm(?:=|\s+)|bpm=)(\d+)(?=\s|$)/gi, (_, v) => {
    out.bpm = Number(v);
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--(?:timesignature|time)(?:=|\s+)|timesignature=)([^\s]+)(?=\s|$)/gi, (_, v) => {
    out.timesignature = v.trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--(?:duration|dur)(?:=|\s+)|duration=)(\d+)(?=\s|$)/gi, (_, v) => {
    out.duration = Number(v);
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--steps(?:=|\s+)|steps=)(\d+)(?=\s|$)/gi, (_, v) => {
    out.steps = Number(v);
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--seed(?:=|\s+)|seed=)(-?\d+)(?=\s|$)/gi, (_, v) => {
    out.seed = Number(v);
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)(?:--model(?:=|\s+)|model=)([^\s]+)(?=\s|$)/gi, (_, v) => {
    out.model = v.trim();
    return ' ';
  });
  rest = rest.replace(/(?:^|\s)--instrumental(?=\s|$)/gi, () => {
    out.instrumental = true;
    return ' ';
  });
  out.prompt = rest.replace(/\s+/g, ' ').trim();
  return out;
}

function generatedImageName(prompt, mime, index) {
  const ext = mime === 'image/jpeg' ? 'jpg' : mime === 'image/webp' ? 'webp' : mime === 'image/gif' ? 'gif' : 'png';
  const slug = String(prompt || 'image').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 40) || 'image';
  return index > 0 ? `${slug}-${index}.${ext}` : `${slug}.${ext}`;
}

function generatedAudioName(prompt, format, index) {
  const ext = format === 'flac' ? 'flac' : format === 'mp3' ? 'mp3' : format === 'ogg' ? 'ogg' : 'wav';
  const slug = String(prompt || 'music').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 40) || 'music';
  return index > 0 ? `${slug}-${index}.${ext}` : `${slug}.${ext}`;
}

function canProviderRunImageGen(provId) {
  if (provId === 'local-image' || provId === 'ollama' || provId === 'comfyui') return true;
  const p = provById(provId);
  return !!(p?.enabled && p.local && p.kind === 'openai-compatible');
}

async function resolveImageTarget(modelOverride = '') {
  const prefProv = S.settings.imageGenProvider || 'auto';
  const prefModel = (S.settings.imageGenModel || '').trim();
  const hasLocalUrl = !!(S.settings.imageGenUrl || '').trim();
  const comfyEnabled = !!provById('comfyui')?.enabled;

  if (modelOverride) {
    const found = S.models.find(m => m.local && m.id === modelOverride);
    if (found && canProviderRunImageGen(found.provider)) return { provider: found.provider, model: found.id };
    if (prefProv === 'comfyui' || comfyEnabled) return { provider: 'comfyui', model: modelOverride };
    if (hasLocalUrl) return { provider: 'local-image', model: modelOverride };
    if (prefProv !== 'auto' && prefProv !== 'ollama' && canProviderRunImageGen(prefProv)) return { provider: prefProv, model: modelOverride };
    return { provider: 'ollama', model: modelOverride };
  }

  if (currentModel() && isImageModel(curProv(), currentModel())) {
    if (curProv() === 'comfyui') return { provider: 'comfyui', model: currentModel() || 'z-image-turbo' };
    if (curProv() === 'local-image') {
      if (!hasLocalUrl) return { error: 'Set a local image server URL under Providers → Local image generation' };
      return { provider: 'local-image', model: prefModel };
    }
    if (canProviderRunImageGen(curProv())) return { provider: curProv(), model: currentModel() };
    if (prefProv === 'comfyui' || comfyEnabled) return { provider: 'comfyui', model: prefModel || 'z-image-turbo' };
    // Image GGUF discovered in a shared llama.cpp folder: route through the configured local image server.
    if (hasLocalUrl) return { provider: 'local-image', model: prefModel || currentModel() };
    if (prefProv !== 'auto' && prefProv !== 'ollama' && canProviderRunImageGen(prefProv)) return { provider: prefProv, model: prefModel || currentModel() };
    return { error: `${currentModel()} is an image-gen model — enable ComfyUI or configure a local image server under Providers` };
  }

  if (prefProv === 'comfyui') {
    return { provider: 'comfyui', model: prefModel || 'z-image-turbo' };
  }
  if (prefProv === 'local-image') {
    if (!hasLocalUrl) return { error: 'Set a local image server URL under Providers → Local image generation' };
    return { provider: 'local-image', model: prefModel };
  }
  if (prefProv === 'ollama') {
    if (prefModel) return { provider: 'ollama', model: prefModel };
    const detected = await detectOllamaImageModels();
    if (detected.length) return { provider: 'ollama', model: detected[0].id };
    return { error: 'No Ollama image model found — pull one (e.g. x/flux2-klein) or set a model in Providers' };
  }
  if (prefProv !== 'auto') {
    if (canProviderRunImageGen(prefProv)) return { provider: prefProv, model: prefModel };
  }

  // Auto-detect: prefer ComfyUI if enabled, then installed Ollama image models, then configured local image server.
  if (comfyEnabled) return { provider: 'comfyui', model: prefModel || 'z-image-turbo' };
  let detected = S.models.filter(m => m.provider === 'ollama' && m.image_gen);
  if (!detected.length && S.online) detected = await detectOllamaImageModels();
  if (detected.length) return { provider: 'ollama', model: detected[0].id };
  if (hasLocalUrl) {
    const sharedImg = S.models.find(m => m.local && m.image_gen);
    return { provider: 'local-image', model: prefModel || sharedImg?.id || '' };
  }
  const compatImg = S.models.find(m => m.local && m.image_gen && canProviderRunImageGen(m.provider));
  if (compatImg) return { provider: compatImg.provider, model: compatImg.id };
  if (prefModel) return { provider: 'ollama', model: prefModel };
  return { error: 'No local image model configured — enable ComfyUI, pull an Ollama image model, or set a local image server in Providers' };
}

function resolveMusicTarget(modelOverride = '') {
  return { provider: 'comfyui', model: modelOverride || 'ace-step-1.5' };
}

function buildImageGenOpts(parsed) {
  const defaultSteps = Number(S.settings.imageGenSteps);
  return {
    prompt: parsed.prompt,
    negativePrompt: parsed.negativePrompt || '',
    size: parsed.size || S.settings.imageGenSize || '',
    steps: parsed.steps > 0 ? parsed.steps : (Number.isFinite(defaultSteps) && defaultSteps > 0 ? defaultSteps : 0),
    seed: parsed.seed != null && Number.isFinite(parsed.seed) ? parsed.seed : null,
    n: parsed.n > 0 ? Math.min(4, parsed.n) : 1,
  };
}

function buildMusicGenOpts(parsed) {
  const defaultDur = Number(S.settings.musicGenDuration);
  const defaultSteps = Number(S.settings.musicGenSteps);
  return {
    prompt: parsed.prompt,
    lyrics: parsed.lyrics || '',
    negativePrompt: parsed.negativePrompt || '',
    duration: parsed.duration > 0 ? parsed.duration : (Number.isFinite(defaultDur) && defaultDur > 0 ? defaultDur : 0),
    steps: parsed.steps > 0 ? parsed.steps : (Number.isFinite(defaultSteps) && defaultSteps > 0 ? defaultSteps : 0),
    bpm: parsed.bpm > 0 ? parsed.bpm : 0,
    keyscale: parsed.keyscale || '',
    timesignature: parsed.timesignature || '',
    seed: parsed.seed != null && Number.isFinite(parsed.seed) ? parsed.seed : null,
    instrumental: !!parsed.instrumental,
  };
}

export async function send() {
  const text = $('#input').value.trim();
  if (!text && !S.pending.length) return;
  if (/^\/compact$/i.test(text)) {
    closeSlash();
    if (!S.chat?.messages?.length) { toast('Nothing to compact — start a chat first'); return; }
    if (S.streams.has(S.chat.id)) { toast('Wait for the reply to finish'); return; }
    if (isCompacting(S.chat.id)) { toast('Already compacting this chat…'); return; }
    if (!currentModel()) { toast('Pick a model first', true); return; }
    if (!isLocal(curProv(), currentModel()) && !S.settings.cloudHelpers) {
      toast('Enable “Helper requests to cloud models” in Providers to compact cloud chats', true);
      return;
    }
    const chat = S.chat;
    if (!S.pending.length) clearDraft();
    else { $('#input').value = ''; autosize(); updateSendBtn(); }
    await compactChat(chat);
    return;
  }
  const imgCmd = parseImageCommand(text);
  if (imgCmd) {
    closeSlash();
    if (!imgCmd.prompt) { toast('Usage: /image <prompt> [--size 1024x1024] [--steps 12]', true); return; }
    if (S.chat && S.streams.has(S.chat.id)) { toast('Wait for the current reply to finish'); return; }
    if (isCompacting(S.chat?.id)) { toast('Wait for compaction to finish'); return; }
    const target = await resolveImageTarget(imgCmd.model);
    if (target.error) { toast(target.error, true); return; }
    postImageGen(text, buildImageGenOpts(imgCmd), target, clearDraft);
    return;
  }
  const musCmd = parseMusicCommand(text);
  if (musCmd) {
    closeSlash();
    if (!musCmd.prompt) { toast('Usage: /music <prompt> [--duration 30] [--bpm 110] [--key "C minor"] [--steps 16]', true); return; }
    if (S.chat && S.streams.has(S.chat.id)) { toast('Wait for the current reply to finish'); return; }
    if (isCompacting(S.chat?.id)) { toast('Wait for compaction to finish'); return; }
    const target = resolveMusicTarget(musCmd.model);
    postMusicGen(text, buildMusicGenOpts(musCmd), target, clearDraft);
    return;
  }
  if (isReading()) { toast('Still reading the attached files…'); return; }
  if (S.pending.some(a => a.kind === 'image' || a.kind === 'audio')) {
    await maybeAutoRouteForMedia(S.pending);
  }
  if (currentModel()) {
    await getCaps(curProv(), currentModel());
    if (isMusicModel(curProv(), currentModel())) {
      if (!text) { toast('Describe music to generate', true); return; }
      if (S.chat && S.streams.has(S.chat.id)) { toast('Wait for the current reply to finish'); return; }
      if (isCompacting(S.chat?.id)) { toast('Wait for compaction to finish'); return; }
      postMusicGen(text, buildMusicGenOpts({ prompt: text, lyrics: '', negativePrompt: '', duration: 0, steps: 0, seed: null, instrumental: false }), resolveMusicTarget(), clearDraft);
      return;
    }
    if (isImageModel(curProv(), currentModel())) {
      if (!text) { toast('Describe an image to generate', true); return; }
      if (S.chat && S.streams.has(S.chat.id)) { toast('Wait for the current reply to finish'); return; }
      if (isCompacting(S.chat?.id)) { toast('Wait for compaction to finish'); return; }
      const target = await resolveImageTarget();
      if (target.error) { toast(target.error, true); return; }
      postImageGen(text, buildImageGenOpts({ prompt: text, size: '', steps: 0, seed: null, n: 1 }), target, clearDraft);
      return;
    }
  }
  if (S.pending.some(a => a.kind === 'audio') && currentModel()) {
    if (S.cmp.on && S.cmp.model) await getCaps(S.cmp.provider, S.cmp.model);
  }
  if (!canSend()) return;
  post(text, S.pending, clearDraft);
}
// Sends a text of the app's own (Fix with AI), leaving what the user is writing alone.
export function submitText(text) {
  if (!currentModel()) { toast('Pick a model first', true); return false; }
  if (!isTextChatModel(curProv(), currentModel())) { toast('Pick a text-chat model first', true); return false; }
  if (!S.chat || S.streams.has(S.chat.id)) return false;
  if (isCompacting(S.chat.id)) { toast('Wait for compaction to finish'); return false; }
  post(text, [], null, { single: true });
  return true;
}
function canSend() {
  if (isCompacting(S.chat?.id)) { toast('Wait for compaction to finish'); return false; }
  if (!currentModel()) { toast('Pick a model first — pull one from Ollama models or add a provider', true); return false; }
  if (!isTextChatModel(curProv(), currentModel())) {
    toast(`${currentModel()} is not a text-chat model — use /image or /music, or pick a text model`, true);
    return false;
  }
  const js = parseJsonSchema(S.settings.jsonSchema);
  if (!js.ok) { toast(`Structured Output schema error: ${js.error}`, true); return false; }
  if (S.pending.some(a => a.kind === 'audio')) {
    if (!isAudioInputModel(curProv(), currentModel())) {
      toast(`${currentModel()} does not support audio input — switch to an audio-capable model`, true);
      return false;
    }
    if (S.cmp.on && S.cmp.model && !isAudioInputModel(S.cmp.provider, S.cmp.model)) {
      toast(`${S.cmp.model} does not support audio input — pick an audio-capable comparison model`, true);
      return false;
    }
  }
  if (S.cmp.on) {
    if (!S.cmp.model) { toast('Pick the second model to compare with', true); openModelMenu(true); return false; }
    if (!findModel(S.cmp.provider, S.cmp.model)) { toast('The comparison model is no longer available — pick another', true); openModelMenu(true); return false; }
    if (!isTextChatModel(S.cmp.provider, S.cmp.model)) { toast('Pick a text-chat model to compare with', true); openModelMenu(true); return false; }
    if (S.cmp.provider === curProv() && S.cmp.model === currentModel()) { toast('Pick two different models to compare', true); openModelMenu(true); return false; }
  }
  return true;
}
function post(text, atts, sent, opts) {
  cancelOpen();
  if (!S.chat) { S.chat = newChatObj(); cacheChat(S.chat); history.replaceState(null, '', '#/c/' + S.chat.id); }
  const chat = S.chat;
  if (S.streams.has(chat.id)) return;
  stopSpeak();
  const prev = chat.messages.at(-1);
  const msg = {
    id: uid(), role: 'user', content: text, created: Date.now(),
    attachments: atts.map(a => a.kind === 'image'
      ? { kind: 'image', name: a.name, size: a.size, mime: a.mime }
      : a.kind === 'audio'
        ? { kind: 'audio', name: a.name, size: a.size, mime: a.mime, format: a.format }
        : a.kind === 'folder'
          ? { kind: 'folder', name: a.name, size: a.size, count: a.count, files: a.files }
          : { kind: 'file', name: a.name, size: a.size, text: a.text }),
    images: atts.filter(a => a.kind === 'image').map(a => a.data),
    audio: atts.filter(a => a.kind === 'audio').map(a => ({ format: a.format, mime: a.mime, data: a.data })),
  };
  if (!msg.images.length) delete msg.images;
  if (!msg.audio.length) delete msg.audio;
  if (!msg.attachments.length) delete msg.attachments;
  chat.messages.push(msg);
  if (prev?.role === 'assistant') refreshMsg(prev);
  sent?.();
  appendMsg(msg); scrollToBottom(true);
  generate(chat, opts);
}

function postImageGen(displayText, imgOpts, target, sent) {
  cancelOpen();
  if (!S.chat) { S.chat = newChatObj(); cacheChat(S.chat); history.replaceState(null, '', '#/c/' + S.chat.id); }
  const chat = S.chat;
  if (S.streams.has(chat.id)) return;
  stopSpeak();
  const prev = chat.messages.at(-1);
  const msg = { id: uid(), role: 'user', content: displayText, created: Date.now() };
  chat.messages.push(msg);
  if (prev?.role === 'assistant') refreshMsg(prev);
  sent?.();
  appendMsg(msg); scrollToBottom(true);
  runImageGen(chat, imgOpts, target);
}

async function runImageGen(chat, imgOpts, target, opts = {}) {
  const ctrl = new AbortController();
  const am = {
    id: uid(),
    role: 'assistant',
    content: '',
    provider: target.provider,
    model: target.model || (target.provider === 'local-image' ? 'local-image' : ''),
    created: Date.now(),
    status: 'Generating image…',
    imageGen: {
      prompt: imgOpts.prompt,
      negativePrompt: imgOpts.negativePrompt || '',
      size: imgOpts.size || '',
      steps: imgOpts.steps || 0,
      seed: imgOpts.seed ?? null,
      n: imgOpts.n || 1,
    },
    _streaming: true,
    _fresh: true,
  };
  if (opts.fork) am.fork = opts.fork;
  S.streams.set(chat.id, { abort() { ctrl.abort(); } });
  chat.messages.push(am);
  if (S.chat === chat) { appendMsg(am); scrollToBottom(true); }
  saveChat(chat);

  let good = false;
  try {
    const payload = {
      provider: target.provider,
      model: target.model || '',
      prompt: imgOpts.prompt,
      n: imgOpts.n || 1,
    };
    if (imgOpts.size) payload.size = imgOpts.size;
    if (imgOpts.steps > 0) payload.steps = imgOpts.steps;
    if (imgOpts.negativePrompt) payload.negative_prompt = imgOpts.negativePrompt;
    if (imgOpts.seed != null) payload.seed = imgOpts.seed;

    const r = await fetch('/api/images/generate', {
      method: 'POST',
      headers: { 'X-Guanaco': '1', 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
      signal: ctrl.signal,
    });
    if (!r.ok) {
      const txt = await r.text().catch(() => '');
      let msg; try { msg = JSON.parse(txt).error; } catch { }
      throw new Error(msg || txt.trim().slice(0, 300) || `${r.status} ${r.statusText}`);
    }
    const res = await r.json();
    const imgs = Array.isArray(res.images) ? res.images.filter(x => x?.data) : [];
    if (!imgs.length) throw new Error('Image server returned no images');
    am.attachments = imgs.map((im, i) => ({
      kind: 'image',
      name: generatedImageName(imgOpts.prompt, im.mime || 'image/png', imgs.length > 1 ? i + 1 : 0),
      size: Math.floor((im.data.length * 3) / 4),
      mime: im.mime || 'image/png',
    }));
    am.images = imgs.map(im => im.data);
    if (res.model) am.model = res.model;
    am.stats = {
      total_ms: res.total_ms || 0,
      load_ms: res.load_ms || 0,
      provider: res.provider || target.provider,
      local: true,
      done_reason: 'stop',
      image_count: imgs.length,
      image_size: res.size || imgOpts.size || '',
      image_steps: res.steps || imgOpts.steps || 0,
    };
    good = true;
  } catch (e) {
    if (e.name === 'AbortError') am.stopped = true;
    else am.error = e.message || String(e);
  } finally {
    delete am.status;
    delete am._streaming;
    S.streams.delete(chat.id);
    if (S.chat === chat) {
      const near = isNearBottom();
      refreshMsg(am);
      updateSendBtn();
      if (near) scrollToBottom();
    }
    delete am._fresh;
    await saveChat(chat);
    if (!ctrl.signal.aborted && !isDeleted(chat.id)) {
      const title = chat.title && chat.title !== 'New chat' ? chat.title : 'Guanaco';
      if (good) nativeNotify(chat.id, title, `Image generated: ${imgOpts.prompt.slice(0, 100)}`);
      else if (am.error) nativeNotify(chat.id, 'Guanaco — Error', String(am.error).slice(0, 140));
    }
    if (good && chat.title === 'New chat' && !isDeleted(chat.id)) {
      chat.title = imgOpts.prompt.split(/\s+/).slice(0, 7).join(' ').slice(0, 60) || 'Generated image';
      if (S.chat === chat) renderTopbar();
      upsertMeta(chat);
      await saveChat(chat, false);
      if (S.chat === chat) renderTopbar();
    }
  }
}

function postMusicGen(displayText, musicOpts, target, sent) {
  cancelOpen();
  if (!S.chat) { S.chat = newChatObj(); cacheChat(S.chat); history.replaceState(null, '', '#/c/' + S.chat.id); }
  const chat = S.chat;
  if (S.streams.has(chat.id)) return;
  stopSpeak();
  const prev = chat.messages.at(-1);
  const msg = { id: uid(), role: 'user', content: displayText, created: Date.now() };
  chat.messages.push(msg);
  if (prev?.role === 'assistant') refreshMsg(prev);
  sent?.();
  appendMsg(msg); scrollToBottom(true);
  runMusicGen(chat, musicOpts, target);
}

async function runMusicGen(chat, musicOpts, target, opts = {}) {
  const ctrl = new AbortController();
  const am = {
    id: uid(),
    role: 'assistant',
    content: '',
    provider: target.provider || 'local-music',
    model: target.model || 'ace-music',
    created: Date.now(),
    status: `Generating music${musicOpts.duration ? ` (${musicOpts.duration}s)` : ''}…`,
    musicGen: {
      prompt: musicOpts.prompt,
      lyrics: musicOpts.lyrics || '',
      negativePrompt: musicOpts.negativePrompt || '',
      duration: musicOpts.duration || 0,
      steps: musicOpts.steps || 0,
      bpm: musicOpts.bpm || 0,
      keyscale: musicOpts.keyscale || '',
      timesignature: musicOpts.timesignature || '',
      seed: musicOpts.seed ?? null,
      instrumental: !!musicOpts.instrumental,
    },
    _streaming: true,
    _fresh: true,
  };
  if (opts.fork) am.fork = opts.fork;
  S.streams.set(chat.id, { abort() { ctrl.abort(); } });
  chat.messages.push(am);
  if (S.chat === chat) { appendMsg(am); scrollToBottom(true); }
  saveChat(chat);

  let good = false;
  try {
    const payload = { provider: target.provider || 'local-music', prompt: musicOpts.prompt };
    if (target.model && target.model !== 'ace-music') payload.model = target.model;
    if (musicOpts.lyrics) payload.lyrics = musicOpts.lyrics;
    if (musicOpts.negativePrompt) payload.negative_prompt = musicOpts.negativePrompt;
    if (musicOpts.duration > 0) payload.duration = musicOpts.duration;
    if (musicOpts.steps > 0) payload.steps = musicOpts.steps;
    if (musicOpts.bpm > 0) payload.bpm = musicOpts.bpm;
    if (musicOpts.keyscale) payload.keyscale = musicOpts.keyscale;
    if (musicOpts.timesignature) payload.timesignature = musicOpts.timesignature;
    if (musicOpts.seed != null) payload.seed = musicOpts.seed;
    if (musicOpts.instrumental) payload.instrumental = true;

    const r = await fetch('/api/music/generate', {
      method: 'POST',
      headers: { 'X-Guanaco': '1', 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
      signal: ctrl.signal,
    });
    if (!r.ok) {
      const txt = await r.text().catch(() => '');
      let msg; try { msg = JSON.parse(txt).error; } catch { }
      throw new Error(msg || txt.trim().slice(0, 300) || `${r.status} ${r.statusText}`);
    }
    const res = await r.json();
    const tracks = Array.isArray(res.audio) ? res.audio.filter(x => x?.data) : [];
    if (!tracks.length) throw new Error('Music server returned no audio');
    am.attachments = tracks.map((au, i) => {
      const fmt = au.format || (au.mime === 'audio/flac' ? 'flac' : au.mime === 'audio/mpeg' ? 'mp3' : au.mime === 'audio/ogg' ? 'ogg' : 'wav');
      const mime = au.mime || (fmt === 'flac' ? 'audio/flac' : fmt === 'mp3' ? 'audio/mpeg' : fmt === 'ogg' ? 'audio/ogg' : 'audio/wav');
      return {
        kind: 'audio',
        name: generatedAudioName(musicOpts.prompt, fmt, tracks.length > 1 ? i + 1 : 0),
        size: Math.floor((au.data.length * 3) / 4),
        mime,
        format: fmt,
      };
    });
    am.audio = tracks.map((au, i) => ({
      format: am.attachments[i].format,
      mime: am.attachments[i].mime,
      data: au.data,
    }));
    if (res.model) am.model = res.model;
    am.stats = {
      total_ms: res.total_ms || 0,
      provider: res.provider || target.provider || 'local-music',
      local: true,
      done_reason: 'stop',
      audio_count: tracks.length,
      music_duration: res.duration || musicOpts.duration || 0,
      music_steps: res.steps || musicOpts.steps || 0,
    };
    good = true;
  } catch (e) {
    if (e.name === 'AbortError') am.stopped = true;
    else am.error = e.message || String(e);
  } finally {
    delete am.status;
    delete am._streaming;
    S.streams.delete(chat.id);
    if (S.chat === chat) {
      const near = isNearBottom();
      refreshMsg(am);
      updateSendBtn();
      if (near) scrollToBottom();
    }
    delete am._fresh;
    await saveChat(chat);
    if (!ctrl.signal.aborted && !isDeleted(chat.id)) {
      const title = chat.title && chat.title !== 'New chat' ? chat.title : 'Guanaco';
      if (good) nativeNotify(chat.id, title, `Music generated: ${musicOpts.prompt.slice(0, 100)}`);
      else if (am.error) nativeNotify(chat.id, 'Guanaco — Error', String(am.error).slice(0, 140));
    }
    if (good && chat.title === 'New chat' && !isDeleted(chat.id)) {
      chat.title = musicOpts.prompt.split(/\s+/).slice(0, 7).join(' ').slice(0, 60) || 'Generated music';
      if (S.chat === chat) renderTopbar();
      upsertMeta(chat);
      await saveChat(chat, false);
      if (S.chat === chat) renderTopbar();
    }
  }
}

// Stream one assistant reply (or one compare column) into `am`.
async function streamInto(chat, am, history, ctrl, host0) {
  const { provider, model } = am, local = isLocal(provider, model);
  delete am.status;
  let thinkStart = 0, ended = false;
  try {
    await getCaps(provider, model);
    ctrl.signal.throwIfAborted();
    const sys = systemOf(chat, provider, model);
    const wire = toWire(history, sys);
    if (wire.some(m => m.audio?.length) && !hasCap(provider, model, 'audio')) {
      throw new Error(`${model} does not support audio input — switch to an audio-capable model`);
    }
    const body = { provider, model, messages: wire, params: buildParams(provider, model, chat) };
    if (sys) body.system = sys;
    if (provParams(provider).includes('keep_alive') && S.settings.keepAlive) body.keep_alive = S.settings.keepAlive;
    if (hasCap(provider, model, 'thinking') && S.settings.thinkMode !== 'auto') body.think = S.settings.thinkMode === 'on';
    if (S.settings.searchOn) body.search = {
      enabled: true, results: Number(S.settings.searchResults), engine: S.settings.searchEngine, searx_url: S.settings.searxUrl,
      rewrite: S.settings.searchRewrite && (local || S.settings.cloudHelpers),
    };
    if (toolsActive(provider, model) && !host0) body.tools = true;
    const js = parseJsonSchema(S.settings.jsonSchema);
    if (js.ok && !js.empty) body.json_schema = js.value;
    const rag = ragRequestOpts(chat);
    if (rag) body.rag = rag;
    const r = await fetch('/api/chat', { method: 'POST', headers: { 'X-Guanaco': '1', 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal: ctrl.signal });
    await readNDJSON(r, ev => {
      switch (ev.t) {
        case 'status': am.status = ev.c; break;
        case 'replace_content': am.content = ev.c ?? ''; break;
        case 'images': {
          const imgs = Array.isArray(ev.images) ? ev.images.filter(x => x?.data) : [];
          if (imgs.length) {
            const meta = ev.meta || {};
            const baseIdx = (am.images || []).length;
            am.attachments = (am.attachments || []).concat(imgs.map((im, i) => ({
              kind: 'image',
              name: generatedImageName(meta.prompt || 'image', im.mime || 'image/png', baseIdx + imgs.length > 1 ? baseIdx + i + 1 : 0),
              size: Math.floor((im.data.length * 3) / 4),
              mime: im.mime || 'image/png',
            })));
            am.images = (am.images || []).concat(imgs.map(im => im.data));
            am.imageGen = { prompt: meta.prompt || '', size: meta.size || '', steps: meta.steps || 0, seed: meta.seed ?? null, fromTool: true };
          }
          break;
        }
        case 'audio': {
          const tracks = Array.isArray(ev.audio) ? ev.audio.filter(x => x?.data) : [];
          if (tracks.length) {
            const meta = ev.meta || {};
            const baseIdx = (am.audio || []).length;
            const newAtts = tracks.map((au, i) => {
              const fmt = au.format || (au.mime === 'audio/flac' ? 'flac' : au.mime === 'audio/mpeg' ? 'mp3' : au.mime === 'audio/ogg' ? 'ogg' : 'wav');
              const mime = au.mime || (fmt === 'flac' ? 'audio/flac' : fmt === 'mp3' ? 'audio/mpeg' : fmt === 'ogg' ? 'audio/ogg' : 'audio/wav');
              return {
                kind: 'audio',
                name: generatedAudioName(meta.prompt || meta.tags || 'music', fmt, baseIdx + tracks.length > 1 ? baseIdx + i + 1 : 0),
                size: Math.floor((au.data.length * 3) / 4),
                mime,
                format: fmt,
              };
            });
            am.attachments = (am.attachments || []).concat(newAtts);
            am.audio = (am.audio || []).concat(tracks.map((au, i) => ({
              format: newAtts[i].format,
              mime: newAtts[i].mime,
              data: au.data,
            })));
            am.musicGen = { prompt: meta.prompt || meta.tags || '', lyrics: meta.lyrics || '', duration: meta.duration || 0, steps: meta.steps || 0, seed: meta.seed ?? null, fromTool: true };
          }
          break;
        }
        case 'sources': am.sources = ev.sources; am.searchQuery = ev.query; break;
        case 'tool_calls':
          if (ev.replace_content !== undefined) am.content = ev.replace_content; // calls written as text, taken out
          am.toolCalls = (am.toolCalls || []).concat(ev.calls.map(c => ({ id: c.id, ns: c.ns, server: c.server, tool: c.tool || c.ns, args: c.args || {}, readOnly: !!c.read_only, known: !!c.known, status: 'pending' })));
          break;
        case 'docs': am.docs = (ev.docs || []).map(d => ({ doc: d.doc, idx: d.idx, score: d.score, text: (d.text || '').slice(0, 700) })); am.docsNote = ev.skipped; if (!am.docs.length) delete am.docs; break;
        case 'delta':
          if (ev.th) { if (!thinkStart) am._thinkStart = thinkStart = Date.now(); am.thinking += ev.th; }
          if (ev.c) {
            if (thinkStart && !am.thinkMs) am.thinkMs = Date.now() - thinkStart;
            if (!thinkStart && /^\s*<think>/.test(am.content + ev.c)) am._thinkStart = thinkStart = Date.now();
            am.content += ev.c;
            if (thinkStart && !am.thinkMs && /<\/think>/.test(am.content)) am.thinkMs = Date.now() - thinkStart;
          }
          break;
        case 'done': ended = true; am.stats = ev.stats; if (body.params.num_ctx) am.stats.num_ctx = body.params.num_ctx; noteContextSize(am); break;
        case 'error': ended = true; am.error = ev.c; break;
      }
      queueRender(chat, am);
    });
    if (!ended) am.error = 'Guanaco closed the connection before the reply was complete.';
  } catch (e) {
    if (e.name === 'AbortError') am.stopped = true;
    else am.error = e.message || String(e);
  } finally {
    delete am.status;
    const st = splitThink(am.content);
    if (st) { am.thinking = (am.thinking ? am.thinking + '\n' : '') + st.thinking; am.content = st.content; }
    if (thinkStart && !am.thinkMs) am.thinkMs = Date.now() - thinkStart;
    if (!am.thinking) delete am.thinking;
    delete am._streaming;
    if (S.chat === chat) { const el = $(`#messages [data-id="${CSS.escape(am.id)}"]`); if (el) renderAssistant(el, am, el._host); }
  }
}

const MAX_STEPS = 8; // rounds of tool use in one turn

// Runs one turn: the reply, the tools it asks for, the reply that follows, and so on. The turn has a single
// entry in S.streams from start to end, so Stop works at any moment of it.
// opts.fork: fork record to attach to the new reply; opts.cmp: [{provider, model}, …] to run side by side;
// opts.single: no comparison, even when it is switched on.
async function generate(chat, opts = {}) {
  // A turn uses the provider + model the user has selected right now. No fallbacks. Its later steps stay
  // with that model: the selection may have changed since (opening another chat does that), and tool
  // results must not go to a model the user didn't ask.
  const { provider, model } = { provider: curProv(), model: currentModel() };
  chat.provider = provider; chat.model = model;
  const ctrl = new AbortController();
  let am = null;
  S.streams.set(chat.id, { abort() { ctrl.abort(); if (am) denyPending(am.id); } });

  // What has arrived so far is saved now and then, so closing the window in the middle of a long reply
  // doesn't lose it. A chat that takes long to store (many images) is stored less often.
  let saved = 0, wait = 5000;
  const msgProgress = m => {
    if (!m) return 0;
    let n = (m.content?.length || 0) + (m.thinking?.length || 0) + (m.error?.length || 0);
    if (m.toolCalls?.length) {
      for (const c of m.toolCalls) n += (c.result?.length || 0) + (c.status?.length || 0) + 1;
    }
    return n;
  };
  const progress = () => {
    let n = chat.messages.length;
    if (am?.cols) {
      for (const c of am.cols) n += msgProgress(c);
    } else {
      n += msgProgress(am);
    }
    return n;
  };
  const checkpoint = async () => {
    const n = progress();
    if (n !== saved) { const t = performance.now(); if (await saveChat(chat, false, true)) saved = n; wait = Math.max(5000, (performance.now() - t) * 20); }
    if (S.streams.has(chat.id) && !ctrl.signal.aborted) timer = setTimeout(checkpoint, wait);
  };
  let timer = setTimeout(checkpoint, wait), good = false;
  try {
    for (let step = 0; ; step++) {
      const specs = step ? null : opts.cmp || (!opts.single && S.cmp.on && S.cmp.model ? [{ provider, model }, { provider: S.cmp.provider, model: S.cmp.model }] : null);
      const before = am;
      am = newReply(provider, model, specs);
      if (opts.fork && !step) am.fork = opts.fork;
      const history = chat.messages.slice();
      chat.messages.push(am);
      if (before) { delete before._more; delete before._fresh; }
      if (S.chat === chat) { const near = isNearBottom(); appendMsg(am); scrollToBottom(!step || near); }
      saveChat(chat);
      await runReply(chat, am, history, ctrl);
      good ||= (am.cols || [am]).some(t => !t.error);
      if (am.cols || ctrl.signal.aborted || !am.toolCalls?.some(c => c.status === 'pending')) break;
      await runToolCalls(chat, am, ctrl.signal);
      if (ctrl.signal.aborted) break;
      if (step + 1 >= MAX_STEPS) { am.toolLimit = MAX_STEPS; break; }
      am._more = true;
      if (S.chat === chat) refreshMsg(am);
    }
  } finally {
    clearTimeout(timer);
    S.streams.delete(chat.id);
    if (am) {
      delete am._more;
      if (S.chat === chat) { refreshMsg(am); updateSendBtn(); }
      delete am._fresh;
      if (S.settings.ttsAuto && S.chat === chat && !ctrl.signal.aborted && am.content && !am.error) speak(am.id, am.content);
    } else if (S.chat === chat) {
      updateSendBtn();
    }
    await saveChat(chat);
    if (!ctrl.signal.aborted && am && !isDeleted(chat.id)) {
      const title = chat.title && chat.title !== 'New chat' ? chat.title : 'Guanaco';
      if (good) {
        const preview = (am.content || '').replace(/\s+/g, ' ').trim().slice(0, 140) || 'Reply complete';
        nativeNotify(chat.id, title, preview);
      } else if (am.error) {
        nativeNotify(chat.id, 'Guanaco — Error', String(am.error).slice(0, 140));
      }
    }
    if (good && chat.title === 'New chat' && !isDeleted(chat.id)) autoTitle(chat, provider, model);
  }
}

function newReply(provider, model, specs) {
  const mk = (p, mo) => ({ id: uid(), role: 'assistant', content: '', thinking: '', provider: p, model: mo, created: Date.now(), _streaming: true, _fresh: true });
  if (!specs) return mk(provider, model);
  const cols = specs.map(sp => mk(sp.provider, sp.model));
  // Two local models run one after the other (they would fight over VRAM / swap constantly); anything involving a cloud model runs in parallel.
  if (cols.every(c => isLocal(c.provider, c.model))) cols[1].status = `Waiting for ${cols[0].model} to finish…`;
  return { id: uid(), role: 'assistant', content: '', provider: cols[0].provider, model: cols[0].model, created: Date.now(), cols, pick: 0 };
}
async function runReply(chat, am, history, ctrl) {
  const targets = am.cols || [am];
  const go = t => {
    if (ctrl.signal.aborted) { t.stopped = true; delete t.status; delete t._streaming; return; }
    return streamInto(chat, t, history, ctrl, !!am.cols);
  };
  if (am.cols && targets.every(c => isLocal(c.provider, c.model))) for (const t of targets) await go(t);
  else await Promise.all(targets.map(go));
  if (am.cols) syncPick(am);
}

async function autoTitle(chat, provider, model) {
  const first = chat.messages.find(m => m.role === 'user');
  if (!first) return;
  const fallback = (first.content || first.attachments?.[0]?.name || 'New chat').split(/\s+/).slice(0, 7).join(' ').slice(0, 60);
  chat.title = fallback;
  if (S.chat === chat) renderTopbar();
  upsertMeta(chat);
  // Cloud chats only get a model-written title if the user allowed helper calls.
  const allowed = isLocal(provider, model) || S.settings.cloudHelpers;
  if (S.settings.autoTitle && first.content && allowed) {
    try {
      const r = await api('/title', { method: 'POST', body: JSON.stringify({ provider, model, text: first.content }) });
      if (r.title && chat.title === fallback) chat.title = r.title; // not if the user renamed it meanwhile
    } catch { }
  }
  await saveChat(chat, false);
  if (S.chat === chat) renderTopbar();
}

export function stop() { if (S.chat) S.streams.get(S.chat.id)?.abort(); }

export async function regenerate(msgId) {
  const chat = S.chat; if (!chat || S.streams.has(chat.id)) return;
  if (isCompacting(chat.id)) { toast('Wait for compaction to finish'); return; }
  const i = chat.messages.findIndex(m => m.id === msgId);
  if (i < 0) return;
  const orig = chat.messages[i];
  if (orig.musicGen && !orig.musicGen.fromTool && !orig.cols) {
    const target = orig.provider === 'comfyui'
      ? { provider: 'comfyui', model: orig.model || 'ace-step-1.5' }
      : resolveMusicTarget(orig.model && orig.model !== 'ace-music' ? orig.model : '');
    const fork = beginFork(chat, i);
    renderAll(i);
    runMusicGen(chat, orig.musicGen, target, { fork });
    return;
  }
  if (orig.imageGen && !orig.imageGen.fromTool && !orig.cols) {
    const target = orig.provider && canProviderRunImageGen(orig.provider)
      ? { provider: orig.provider, model: orig.provider === 'local-image' ? (S.settings.imageGenModel || orig.model || '') : (orig.model || '') }
      : await resolveImageTarget();
    if (target.error) { toast(target.error, true); return; }
    if (S.streams.has(chat.id) || isCompacting(chat.id) || chat.messages[i] !== orig) return; // changed while the target was looked up
    const fork = beginFork(chat, i);
    renderAll(i);
    runImageGen(chat, orig.imageGen, target, { fork });
    return;
  }
  // A compare reply re-runs the same pair of models; either way the old reply is kept as another version.
  const cmp = orig.cols ? orig.cols.map(c => ({ provider: c.provider, model: c.model })) : null;
  if (cmp && !cmp.every(sp => findModel(sp.provider, sp.model))) { toast('One of the compared models is no longer available', true); return; }
  const fork = beginFork(chat, i);
  renderAll(i);
  generate(chat, { fork, cmp });
}

export function editUser(el, m) {
  const chat = S.chat; if (!chat || S.streams.has(chat.id)) return;
  if (isCompacting(chat.id)) { toast('Wait for compaction to finish'); return; }
  const col = $('.user-col', el);
  col.innerHTML = `<div class="edit-box"><textarea></textarea><div class="row"><button class="btn" data-x>Cancel</button><button class="btn primary" data-s>Save & submit</button></div></div>`;
  const ta = $('textarea', col); ta.value = m.content;
  const fit = () => { ta.style.height = 'auto'; ta.style.height = ta.scrollHeight + 'px'; };
  fit(); ta.oninput = fit; ta.focus(); ta.setSelectionRange(ta.value.length, ta.value.length);
  $('[data-x]', col).onclick = () => renderUser(el, m);
  const save = async () => {
    const v = ta.value.trim(); if (!v && !m.attachments?.length) return;
    if (S.streams.has(chat.id)) { toast('Wait for the reply to finish'); return; } // started after the edit was opened
    if (isCompacting(chat.id)) { toast('Wait for compaction to finish'); return; }
    const i = chat.messages.indexOf(m); if (i < 0) return;
    if (v === m.content) { const nx = chat.messages[i + 1]; if (nx) regenerate(nx.id); else renderUser(el, m); return; }
    const imgCmd = parseImageCommand(v);
    const musCmd = parseMusicCommand(v);
    let imgTarget = null, imgOpts = null, musTarget = null, musOpts = null;
    if (imgCmd) {
      if (!imgCmd.prompt) { toast('Usage: /image <prompt> [--size 1024x1024] [--steps 12]', true); return; }
      imgTarget = await resolveImageTarget(imgCmd.model);
      if (imgTarget.error) { toast(imgTarget.error, true); return; }
      imgOpts = buildImageGenOpts(imgCmd);
    } else if (musCmd) {
      if (!musCmd.prompt) { toast('Usage: /music <prompt> [--duration 30] [--bpm 110] [--key "C minor"] [--steps 16]', true); return; }
      musTarget = resolveMusicTarget(musCmd.model);
      musOpts = buildMusicGenOpts(musCmd);
    } else if (currentModel() && isMusicModel(curProv(), currentModel())) {
      musTarget = resolveMusicTarget();
      musOpts = buildMusicGenOpts({ prompt: v, lyrics: '', negativePrompt: '', duration: 0, steps: 0, seed: null, instrumental: false });
    } else if (currentModel() && isImageModel(curProv(), currentModel())) {
      imgTarget = await resolveImageTarget();
      if (imgTarget.error) { toast(imgTarget.error, true); return; }
      imgOpts = buildImageGenOpts({ prompt: v, size: '', steps: 0, seed: null, n: 1 });
    }
    if (S.streams.has(chat.id) || isCompacting(chat.id) || chat.messages[i] !== m) { toast('The chat changed meanwhile, try again'); return; } // while the target was looked up
    // Edit = new version of this message; the old message and everything after it stays reachable via the ‹ n/N › switcher.
    const nm = { ...m, id: uid(), content: v, created: Date.now() };
    delete nm.fork;
    nm.fork = beginFork(chat, i);
    chat.messages.push(nm);
    renderAll(i); scrollToBottom(true);
    if (imgTarget && imgOpts) runImageGen(chat, imgOpts, imgTarget);
    else if (musTarget && musOpts) runMusicGen(chat, musOpts, musTarget);
    else generate(chat);
  };
  $('[data-s]', col).onclick = save;
  ta.onkeydown = e => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); save(); } if (e.key === 'Escape') renderUser(el, m); };
}
