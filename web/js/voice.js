// Read-aloud and dictation
import { autosize, updateSendBtn } from './composer.js';
import { splitThink } from './markdown.js';
import { S, saveSettings, setSetting } from './state.js';
import { $, ask, esc, ic, toast } from './util.js';

// ───────────────────────── voice ─────────────────────────
// Read-aloud supports 3 engines:
//   1. wasm    (default) — Kokoro-82M running locally in a browser Web Worker
//   2. browser — window.speechSynthesis (on-device by default; opt-in online voices)
//   3. server  — local OpenAI-compatible TTS server proxied through /api/tts
const synth = window.speechSynthesis || null;
export const SPEAK_BTN = () => `<button class="icon-btn" data-act="speak" title="Read aloud">${ic('volume')}</button>`;

const WASM_VOICES = [
  ['af_heart', 'Heart (US Female)'],
  ['af_bella', 'Bella (US Female)'],
  ['af_nicole', 'Nicole (US Female)'],
  ['af_sarah', 'Sarah (US Female)'],
  ['af_sky', 'Sky (US Female)'],
  ['af_nova', 'Nova (US Female)'],
  ['am_michael', 'Michael (US Male)'],
  ['am_adam', 'Adam (US Male)'],
  ['am_fenrir', 'Fenrir (US Male)'],
  ['am_puck', 'Puck (US Male)'],
  ['bf_emma', 'Emma (UK Female)'],
  ['bf_isabella', 'Isabella (UK Female)'],
  ['bm_george', 'George (UK Male)'],
  ['bm_lewis', 'Lewis (UK Male)'],
];

const ttsMode = () => S.settings.ttsMode || 'wasm';
const browserVoices = () => (synth?.getVoices() || []).filter(v => S.settings.ttsOnline || v.localService);

let audioCtx = null, activeSource = null, ttsAbort = null;
let serverVoices = [];
let worker = null, reqSeq = 0, wasmStatus = '';
// Set once the voice model has loaded, so returning users get it pre-warmed (no first-use download toast).
// The voice worker tried the GPU and it failed once; stop trying it on later visits.
const noGpu = () => { try { return !!localStorage.getItem('guanaco_tts_nogpu'); } catch { return false; } };
const kokoroCached = () => { try { return !!localStorage.getItem('guanaco_kokoro_cached'); } catch { return false; } };
const workerWaiters = new Map();

function ensureAudioCtx() {
  if (!audioCtx) audioCtx = new (window.AudioContext || window.webkitAudioContext)();
  if (audioCtx.state === 'suspended') audioCtx.resume();
  return audioCtx;
}
function stopAudio() {
  ttsAbort?.abort();
  ttsAbort = null;
  if (activeSource) {
    try { activeSource.onended = null; activeSource.stop(); } catch { }
    activeSource = null;
  }
}
function playAudioBuffer(buf) {
  return new Promise(resolve => {
    const ctx = ensureAudioCtx();
    const src = ctx.createBufferSource();
    src.buffer = buf;
    src.connect(ctx.destination);
    activeSource = src;
    src.onended = () => { if (activeSource === src) activeSource = null; resolve(); };
    src.start();
  });
}
function getWasmWorker() {
  if (!worker) {
    worker = new Worker(new URL('./tts-worker.js', import.meta.url), { type: 'module' });
    worker.postMessage({ type: 'config', webgpu: !noGpu() });
    worker.onmessage = e => {
      const m = e.data || {};
      if (m.type === 'nogpu') {
        try { localStorage.setItem('guanaco_tts_nogpu', '1'); } catch { }
        return;
      }
      if (m.type === 'ready') {
        try { localStorage.setItem('guanaco_kokoro_cached', '1'); } catch { }
        return;
      }
      if (m.type === 'status') {
        wasmStatus = m.msg || '';
        if (!$('#voiceModal').classList.contains('hidden') && ttsMode() === 'wasm') {
          $('#ttsNote').textContent = wasmStatus;
        }
        return;
      }
      const w = workerWaiters.get(m.id);
      if (!w) return;
      workerWaiters.delete(m.id);
      if (m.type === 'audio') w.resolve(m);
      else w.reject(new Error(m.error || 'WASM TTS failed'));
    };
    worker.onerror = e => {
      const err = new Error(e.message || 'Voice worker failed to start');
      for (const w of workerWaiters.values()) w.reject(err);
      workerWaiters.clear();
      worker = null;
    };
  }
  return worker;
}
function wasmSynthesize(text, voice, speed) {
  return new Promise((resolve, reject) => {
    const id = ++reqSeq;
    workerWaiters.set(id, { resolve, reject });
    getWasmWorker().postMessage({ id, text, voice, speed });
  });
}

function cancelWasm() {
  if (!workerWaiters.size) return;
  const err = new DOMException('Cancelled', 'AbortError');
  for (const w of workerWaiters.values()) w.reject(err);
  workerWaiters.clear();
  if (worker) {
    worker.terminate();
    worker = null;
    wasmStatus = '';
  }
}

function speechText(content) {
  const st = splitThink(content);
  let s = st ? st.content : (content || '');
  // Omit fenced code blocks and markdown tables.
  s = s.replace(/(^|\n)[ \t]*(`{3,}|~{3,})[^\n]*\n[\s\S]*?(?:\n[ \t]*\2[ \t]*(?=\n|$)|$)/g, '$1 (code omitted). \n');
  s = s.replace(/(^|\n)[ \t]*\|[^\n]+\n[ \t]*\|[ \t:|-]+\|?[ \t]*(?:\n[ \t]*\|[^\n]+)*/g, '$1 (code omitted). \n');
  // Strip display math, links/images, inline code ticks, superscripts/HTML tags, and markdown punctuation.
  s = s.replace(/\$\$[\s\S]*?\$\$/g, ' ').replace(/\\\[[\s\S]*?\\\]/g, ' ');
  s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1').replace(/\[([^\]]+)\]\([^)]*\)/g, '$1');
  s = s.replace(/`([^`\n]+)`/g, '$1');
  s = s.replace(/<sup\b[^>]*>[\s\S]*?<\/sup>/gi, '').replace(/<[^>]+>/g, ' ');
  s = s.replace(/^[ \t]*([-*_])(?:[ \t]*\1){2,}[ \t]*$/gm, '');
  s = s.replace(/^[ \t]*(?:#{1,6}[ \t]+|>[ \t]*|[-*+][ \t]+)/gm, '');
  s = s.replace(/(\*\*|__|~~|\*|_)/g, '');
  return s.replace(/\[\d+\]/g, '').replace(/https?:\/\/\S+/g, ' link ').replace(/[ \t]+/g, ' ').replace(/[*_`#>]/g, '').replace(/\n{2,}/g, '\n').trim();
}
function speechChunks(t, fastFirst = false) {
  const out = []; let cur = '';
  const limit = () => (fastFirst && out.length === 0 ? 90 : 220);
  for (let p of t.split(/(?<=[.!?…。！？])\s+|\n+/).map(x => x.trim()).filter(Boolean)) {
    while (p.length > limit()) {
      const max = limit();
      let i = p.lastIndexOf(' ', max);
      if (i < Math.min(40, max)) i = max;
      out.push(p.slice(0, i));
      p = p.slice(i).trim();
    }
    if (fastFirst && out.length === 0 && !cur) {
      out.push(p);
    } else if (cur && (cur + ' ' + p).length > limit()) {
      out.push(cur); cur = p;
    } else {
      cur = cur ? cur + ' ' + p : p;
    }
  }
  if (cur) out.push(cur);
  return out;
}
let marked = null;
function paintSpeak(id, on) {
  if (!id) return;
  const b = $(`#messages [data-id="${CSS.escape(id)}"] [data-act=speak]`);
  if (b) { b.classList.toggle('on', on); b.innerHTML = ic(on ? 'stop' : 'volume'); b.title = on ? 'Stop reading' : 'Read aloud'; }
}
function markSpeaking() {
  if (marked && marked !== S.speak.id) paintSpeak(marked, false);
  marked = S.speak.id; paintSpeak(marked, true);
}
let speakGen = 0;
export function stopSpeak() {
  speakGen++;
  S.speak.id = null;
  stopAudio();
  cancelWasm();
  synth?.cancel();
  markSpeaking();
}
function pickBrowserVoice() {
  const vs = browserVoices();
  return vs.find(v => v.voiceURI === S.settings.ttsVoice) || vs.find(v => v.lang === navigator.language) || vs.find(v => v.lang.startsWith(navigator.language.slice(0, 2))) || vs[0];
}
async function voicesReady() {
  if (!synth || synth.getVoices().length) return;
  await new Promise(res => { const t = setTimeout(res, 1500); synth.addEventListener('voiceschanged', () => { clearTimeout(t); res(); }, { once: true }); });
}
function pickWasmVoice() {
  const saved = S.settings.ttsVoice;
  return WASM_VOICES.some(([id]) => id === saved) ? saved : 'af_heart';
}
function pickServerVoice() {
  const saved = S.settings.ttsVoice;
  if (saved && (serverVoices.includes(saved) || !saved.includes(' '))) return saved;
  return serverVoices[0] || 'af_heart';
}

function speakBrowser(parts, gen, onEnd) {
  const v = pickBrowserVoice();
  if (!v) { toast('No browser voices available — switch to Built-in AI voice or install a system voice', true); onEnd?.(); return false; }
  const next = i => {
    if (gen !== speakGen) return;
    if (i >= parts.length) { onEnd?.(); return; }
    const u = new SpeechSynthesisUtterance(parts[i]);
    u.voice = v; u.lang = v.lang; u.rate = Number(S.settings.ttsRate) || 1;
    u.onend = () => next(i + 1);
    u.onerror = () => { if (gen === speakGen) onEnd?.(); };
    synth.speak(u);
  };
  next(0);
  return true;
}
function speakWasm(parts, gen, onEnd) {
  const voice = pickWasmVoice(), speed = Number(S.settings.ttsRate) || 1;
  if (!wasmStatus && !kokoroCached()) {
    toast('Loading built-in AI voice (first time downloads the voice model, up to ~330 MB)…');
  }
  (async () => {
    let pending = null;
    try {
      pending = wasmSynthesize(parts[0], voice, speed);
      for (let i = 0; i < parts.length; i++) {
        const { pcm, sampleRate } = await pending;
        pending = null;
        if (gen !== speakGen) return;
        // Start making the next chunk while this one plays.
        if (i + 1 < parts.length) {
          pending = wasmSynthesize(parts[i + 1], voice, speed);
          pending.catch(() => {});
        }
        const ctx = ensureAudioCtx();
        const buf = ctx.createBuffer(1, pcm.length, sampleRate);
        buf.copyToChannel(pcm, 0);
        await playAudioBuffer(buf);
        if (gen !== speakGen) return;
      }
      if (gen === speakGen) onEnd?.();
    } catch (err) {
      if (gen === speakGen && err?.name !== 'AbortError') {
        toast('Built-in AI voice failed: ' + (err.message || err), true);
        onEnd?.();
      }
    }
  })();
  return true;
}
function speakServer(parts, gen, onEnd) {
  const voice = pickServerVoice(), speed = Number(S.settings.ttsRate) || 1, model = S.settings.ttsModel || 'kokoro';
  (async () => {
    try {
      for (const chunk of parts) {
        if (gen !== speakGen) return;
        ttsAbort = new AbortController();
        const r = await fetch('/api/tts', {
          method: 'POST',
          headers: { 'X-Guanaco': '1', 'Content-Type': 'application/json' },
          signal: ttsAbort.signal,
          body: JSON.stringify({ model, input: chunk, voice, speed })
        });
        if (!r.ok) {
          const j = await r.json().catch(() => ({}));
          throw new Error(j.error || `HTTP ${r.status}`);
        }
        const raw = await r.arrayBuffer();
        if (gen !== speakGen) return;
        const buf = await ensureAudioCtx().decodeAudioData(raw);
        if (gen !== speakGen) return;
        await playAudioBuffer(buf);
      }
      if (gen === speakGen) onEnd?.();
    } catch (err) {
      if (err.name !== 'AbortError') toast('Local TTS server failed: ' + err.message, true);
      if (gen === speakGen) onEnd?.();
    }
  })();
  return true;
}

function speakText(text, onEnd) {
  const parts = speechChunks(text, ttsMode() !== 'browser'), gen = ++speakGen;
  stopAudio();
  cancelWasm();
  synth?.cancel();
  const mode = ttsMode();
  if (mode === 'browser') return speakBrowser(parts, gen, onEnd);
  if (mode === 'server') return speakServer(parts, gen, onEnd);
  return speakWasm(parts, gen, onEnd);
}
export async function speak(id, content) {
  speakGen++;
  stopAudio();
  cancelWasm();
  synth?.cancel();
  const text = speechText(content || '');
  if (!text) return;
  S.speak.id = id; markSpeaking();
  if (ttsMode() === 'browser') await voicesReady();
  if (S.speak.id !== id) return;
  if (!speakText(text, () => { if (S.speak.id === id) { S.speak.id = null; markSpeaking(); } })) { S.speak.id = null; markSpeaking(); }
}

// ── dictation ──
function setMic(state) {
  S.mic.state = state;
  const b = $('#micBtn');
  b.classList.toggle('rec', state === 'rec'); b.classList.toggle('busy', state === 'busy');
  b.title = state === 'rec' ? 'Stop dictation' : state === 'busy' ? 'Transcribing…' : 'Dictate';
}
function insertAtCursor(text) {
  text = (text || '').trim(); if (!text) return;
  const t = $('#input'), a = t.selectionStart ?? t.value.length, b = t.selectionEnd ?? a;
  const before = t.value.slice(0, a), pre = before && !/\s$/.test(before) ? ' ' : '';
  t.value = before + pre + text + t.value.slice(b);
  t.setSelectionRange(a + pre.length + text.length, a + pre.length + text.length);
  autosize(); updateSendBtn(); t.focus();
}
function encodeWav(samples, rate) {
  const buf = new ArrayBuffer(44 + samples.length * 2), v = new DataView(buf);
  const w = (o, s) => [...s].forEach((c, i) => v.setUint8(o + i, c.charCodeAt(0)));
  w(0, 'RIFF'); v.setUint32(4, 36 + samples.length * 2, true); w(8, 'WAVEfmt '); v.setUint32(16, 16, true);
  v.setUint16(20, 1, true); v.setUint16(22, 1, true); v.setUint32(24, rate, true); v.setUint32(28, rate * 2, true); v.setUint16(32, 2, true); v.setUint16(34, 16, true);
  w(36, 'data'); v.setUint32(40, samples.length * 2, true);
  for (let i = 0; i < samples.length; i++) { const x = Math.max(-1, Math.min(1, samples[i])); v.setInt16(44 + i * 2, x < 0 ? x * 0x8000 : x * 0x7fff, true); }
  return new Blob([buf], { type: 'audio/wav' });
}
async function blobToWav16k(blob) {
  const ac = new (window.AudioContext || window.webkitAudioContext)();
  let decoded; try { decoded = await ac.decodeAudioData(await blob.arrayBuffer()); } finally { ac.close(); }
  const off = new OfflineAudioContext(1, Math.max(1, Math.ceil(decoded.duration * 16000)), 16000);
  const src = off.createBufferSource(); src.buffer = decoded; src.connect(off.destination); src.start();
  return encodeWav((await off.startRendering()).getChannelData(0), 16000);
}
async function transcribeWav(wav) {
  const q = new URLSearchParams({ style: S.settings.whisperStyle, model: S.settings.whisperModel || '', lang: S.settings.sttLang || '' });
  const r = await fetch('/api/transcribe?' + q, { method: 'POST', headers: { 'X-Guanaco': '1', 'Content-Type': 'audio/wav' }, body: wav });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j.text || '';
}
async function startWhisper() {
  setMic('starting');
  let stream;
  try { stream = await navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true } }); }
  catch (e) { toast('Microphone unavailable: ' + (e.message || e.name), true); setMic('idle'); return; }
  const release = () => stream.getTracks().forEach(t => t.stop());
  const chunks = [];
  let mr;
  try { mr = new MediaRecorder(stream); }
  catch (e) { release(); toast('Recording failed: ' + (e.message || e.name), true); setMic('idle'); return; }
  mr.ondataavailable = e => { if (e.data.size) chunks.push(e.data); };
  mr.onstop = async () => {
    release(); clearTimeout(S.mic.timer); setMic('busy');
    try { insertAtCursor(await transcribeWav(await blobToWav16k(new Blob(chunks, { type: mr.mimeType })))); }
    catch (e) { toast('Dictation failed: ' + e.message, true); }
    finally { setMic('idle'); }
  };
  try { mr.start(); }
  catch (e) { release(); toast('Recording failed: ' + (e.message || e.name), true); setMic('idle'); return; }
  S.mic.rec = mr; setMic('rec');
  S.mic.timer = setTimeout(stopMic, 120000);
}
function startBrowserDictation() {
  const SR = window.SpeechRecognition || window.webkitSpeechRecognition;
  if (!SR) { toast('This browser has no built-in dictation — use a local whisper server instead', true); return; }
  const rec = new SR(), input = $('#input'), base = input.value;
  rec.continuous = true; rec.interimResults = true; rec.lang = S.settings.sttLang || navigator.language;
  if ('processLocally' in rec) rec.processLocally = true;
  rec.onresult = e => {
    let fin = '', interim = '';
    for (let i = 0; i < e.results.length; i++) (e.results[i].isFinal ? (fin += e.results[i][0].transcript) : (interim += e.results[i][0].transcript));
    const add = (fin + interim).trim();
    input.value = base + (base && add && !/\s$/.test(base) ? ' ' : '') + add; autosize(); updateSendBtn();
  };
  rec.onerror = e => { if (e.error !== 'aborted' && e.error !== 'no-speech') toast('Dictation: ' + e.error, true); };
  rec.onend = () => setMic('idle');
  try { rec.start(); S.mic.rec = rec; setMic('rec'); } catch (e) { toast('Dictation: ' + e.message, true); }
}
function stopMic() { try { S.mic.rec?.stop(); } catch { } }
function toggleMic() {
  if (S.mic.state === 'rec') return stopMic();
  if (S.mic.state === 'busy' || S.mic.state === 'starting') return;
  if (S.settings.sttMode === 'whisper') startWhisper(); else if (S.settings.sttMode === 'browser') startBrowserDictation();
}
function applyVoiceUI() {
  $('#micBtn').classList.toggle('hidden', S.settings.sttMode === 'off');
}

async function loadServerVoices(showMsg = false) {
  const m = $('#ttsServerMsg');
  if (showMsg) { m.textContent = 'Connecting…'; m.classList.remove('err'); }
  try {
    await saveSettings.flush();
    const r = await fetch('/api/tts/voices', { headers: { 'X-Guanaco': '1' } });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(j.error || r.statusText);
    serverVoices = Array.isArray(j.voices) ? j.voices : [];
    $('#ttsVoice').innerHTML = (serverVoices.length ? serverVoices : ['af_heart']).map(v => `<option value="${esc(v)}">${esc(v)}</option>`).join('');
    const picked = pickServerVoice();
    $('#ttsVoice').value = picked;
    if (picked && picked !== S.settings.ttsVoice) setSetting('ttsVoice', picked);
    $('#ttsNote').textContent = `${serverVoices.length} voice${serverVoices.length === 1 ? '' : 's'} available on your local TTS server.`;
    if (showMsg) m.textContent = `Connected — found ${serverVoices.length} voices.`;
  } catch (err) {
    $('#ttsVoice').innerHTML = '<option value="af_heart">af_heart (default)</option>';
    $('#ttsNote').textContent = 'Could not reach the local TTS server.';
    if (showMsg) { m.textContent = err.message; m.classList.add('err'); }
  }
}

async function renderVoice() {
  const mode = ttsMode();
  $('#ttsMode').value = mode;
  $('#ttsAuto').checked = !!S.settings.ttsAuto;
  $('#ttsOnline').checked = !!S.settings.ttsOnline;
  $('#ttsRate').value = S.settings.ttsRate || 1;
  $('#ttsRateVal').textContent = Number(S.settings.ttsRate || 1).toFixed(2) + '×';
  $('#ttsOnlineRow').classList.toggle('hidden', mode !== 'browser');
  $('#ttsServerBox').classList.toggle('hidden', mode !== 'server');
  $('#ttsUrl').value = S.settings.ttsUrl || 'http://127.0.0.1:8880';
  $('#ttsModel').value = S.settings.ttsModel || 'kokoro';

  if (mode === 'wasm') {
    $('#ttsVoice').innerHTML = WASM_VOICES.map(([id, label]) => `<option value="${esc(id)}">${esc(label)}</option>`).join('');
    const picked = pickWasmVoice();
    $('#ttsVoice').value = picked;
    if (picked !== S.settings.ttsVoice) setSetting('ttsVoice', picked);
    $('#ttsNote').textContent = wasmStatus || 'Runs 100% locally in your browser, on the GPU when available (WebGPU) or the CPU (WebAssembly). Downloads the voice model once (about 330 MB for GPU, 92 MB for CPU) and caches it.';
  } else if (mode === 'browser') {
    await voicesReady();
    const vs = browserVoices();
    $('#ttsVoice').innerHTML = '<option value="">System default</option>' + vs.map(v => `<option value="${esc(v.voiceURI)}">${esc(v.name)} (${esc(v.lang)})${v.localService ? '' : ' · online'}</option>`).join('');
    $('#ttsVoice').value = vs.some(v => v.voiceURI === S.settings.ttsVoice) ? S.settings.ttsVoice : '';
    $('#ttsNote').textContent = !synth ? 'This browser has no speech synthesis.' : vs.length ? `${vs.length} browser voice${vs.length === 1 ? '' : 's'} available.${S.settings.ttsOnline ? '' : ' Online voices are hidden unless enabled below.'}` : 'No on-device voices found — switch to Built-in AI voice or enable online voices.';
  } else {
    await loadServerVoices(false);
  }

  $('#sttMode').value = S.settings.sttMode;
  $('#whisperBox').classList.toggle('hidden', S.settings.sttMode !== 'whisper');
  $('#browserSttNote').classList.toggle('hidden', S.settings.sttMode !== 'browser');
  $('#whisperUrl').value = S.settings.whisperUrl; $('#whisperStyle').value = S.settings.whisperStyle; $('#whisperModel').value = S.settings.whisperModel; $('#sttLang').value = S.settings.sttLang;
  $('#whisperModelRow').classList.toggle('hidden', S.settings.whisperStyle !== 'openai');
}

export function bindVoice() {
  if (synth) synth.onvoiceschanged = () => { if (!$('#voiceModal').classList.contains('hidden') && ttsMode() === 'browser') renderVoice(); };
  $('#voiceBtn').onclick = () => { $('#prefsModal').classList.add('hidden'); renderVoice(); $('#voiceModal').classList.remove('hidden'); };
  $('#ttsAuto').onchange = e => setSetting('ttsAuto', e.target.checked);
  $('#ttsMode').onchange = e => { setSetting('ttsMode', e.target.value); renderVoice(); };
  $('#ttsOnline').onchange = async e => {
    if (e.target.checked) {
      const ok = await ask({ title: 'Allow online browser voices?', msg: 'Chrome and Edge send reply text to Google or Microsoft servers to synthesize online voices. For 100% local speech, use the Built-in AI voice or a local TTS server instead.', input: false, okText: 'Allow online voices' });
      if (!ok) { e.target.checked = false; return; }
    }
    setSetting('ttsOnline', e.target.checked);
    renderVoice();
  };
  $('#ttsUrl').oninput = e => setSetting('ttsUrl', e.target.value.trim());
  $('#ttsModel').oninput = e => setSetting('ttsModel', e.target.value.trim());
  $('#ttsServerTest').onclick = () => loadServerVoices(true);
  $('#ttsVoice').onchange = e => setSetting('ttsVoice', e.target.value);
  $('#ttsRate').oninput = e => { setSetting('ttsRate', Number(e.target.value)); $('#ttsRateVal').textContent = Number(e.target.value).toFixed(2) + '×'; };
  $('#ttsTest').onclick = async () => {
    stopSpeak();
    if (ttsMode() === 'browser') await voicesReady();
    speakText('This is how replies will sound when read aloud.');
  };
  $('#sttMode').onchange = async e => {
    const v = e.target.value;
    if (v === 'browser') {
      const SR = window.SpeechRecognition || window.webkitSpeechRecognition;
      const local = SR && 'processLocally' in SR.prototype;
      const ok = await ask({ title: 'Use browser dictation?', msg: local ? 'Your browser can transcribe on-device, which keeps audio on this computer. That needs the browser\'s language pack for your language; if it isn\'t installed, dictation will fail instead of using a server.' : 'Chrome and Edge send dictation audio to Google or Microsoft servers. For fully local dictation, use a whisper server instead.', input: false, okText: 'Use it anyway' });
      if (!ok) { e.target.value = S.settings.sttMode; return; }
    }
    setSetting('sttMode', v); applyVoiceUI(); renderVoice();
  };
  $('#whisperUrl').oninput = e => setSetting('whisperUrl', e.target.value.trim());
  $('#whisperStyle').onchange = e => { setSetting('whisperStyle', e.target.value); renderVoice(); };
  $('#whisperModel').oninput = e => setSetting('whisperModel', e.target.value.trim());
  $('#sttLang').oninput = e => setSetting('sttLang', e.target.value.trim());
  $('#whisperTest').onclick = async () => {
    const m = $('#whisperMsg'); m.textContent = 'Testing…'; m.classList.remove('err');
    try {
      await saveSettings.flush();
      await transcribeWav(encodeWav(new Float32Array(8000), 16000)); m.textContent = 'Connected — the server accepted audio.';
    } catch (err) { m.textContent = err.message; m.classList.add('err'); }
  };
  $('#micBtn').onclick = toggleMic;
  applyVoiceUI();
  // Returning users: load the voice model in the background so the first read-aloud starts fast.
  setTimeout(() => {
    if (ttsMode() === 'wasm' && kokoroCached()) getWasmWorker().postMessage({ type: 'warmup' });
  }, 1500);
}