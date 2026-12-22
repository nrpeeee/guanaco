// Message composer, attachments, send button
import { curProv, currentModel, findModelForNeeds, getCaps, isAudioInputModel, isVisionModel, selectModel } from './models.js';
import { provName } from './provider-settings.js';
import { queueContextMeter } from './context-meter.js';
import { isPdf, pdfText } from './pdf.js';
import { S } from './state.js';
import { $, chipName, esc, fmtBytes, ic, toast } from './util.js';

// ───────────────────────── composer ─────────────────────────
export function autosize() { const t = $('#input'); t.style.height = 'auto'; t.style.height = Math.min(t.scrollHeight, innerHeight * 0.4) + 'px'; }

export function updateSendBtn() {
  const b = $('#sendBtn');
  const streaming = S.chat && S.streams.has(S.chat.id);
  b.classList.toggle('stop', !!streaming);
  b.innerHTML = streaming ? ic('stop') : ic('up');
  b.title = streaming ? 'Stop (Esc)' : 'Send';
  b.disabled = !streaming && !$('#input').value.trim() && !S.pending.length;
}

export function fileCard(a) {
  if (a.kind === 'folder') {
    const n = a.count ?? a.files?.length ?? 0;
    return `<div class="file-card"><span class="ic">${ic('folder')}</span><div style="min-width:0"><div class="nm">${esc(a.name)}/</div><small>${n} file${n === 1 ? '' : 's'} · ${fmtBytes(a.size)}</small></div></div>`;
  }
  return `<div class="file-card"><span class="ic">${ic('file')}</span><div style="min-width:0"><div class="nm">${esc(a.name)}</div><small>${fmtBytes(a.size)}</small></div></div>`;
}

export function audioCard(a, src) {
  return `<div class="audio-pill"><div class="audio-head"><span class="ic">${ic('volume')}</span><span class="nm" title="${esc(a.name)}">${esc(a.name)}</span><small>${fmtBytes(a.size)}</small></div><audio controls preload="metadata" src="${esc(src)}"></audio></div>`;
}

export function renderPending() {
  $('#attachments').innerHTML = S.pending.map((a, i) => `<div class="att">${
    a.kind === 'image' ? `<img src="${esc(a.url)}" alt="">`
    : a.kind === 'audio' ? audioCard(a, a.url)
    : fileCard(a)
  }
    <button type="button" class="x" data-rm="${i}">${ic('x')}</button></div>`).join('');
  if (!S.pending.some(a => a.kind === 'image' || a.kind === 'audio')) hideRouteBanner();
  updateSendBtn(); queueContextMeter();
}

export function hideRouteBanner() {
  const b = $('#routeBanner');
  if (!b) return;
  b.classList.add('hidden');
  b.classList.remove('info');
}

function showRouteBanner({ text, btnLabel, onAction, info = false }) {
  const b = $('#routeBanner');
  if (!b) return;
  const txt = $('.txt', b), act = $('#routeActionBtn'), dis = $('#routeDismissBtn');
  if (txt) txt.textContent = text;
  if (act) {
    act.textContent = btnLabel || '';
    act.classList.toggle('hidden', !btnLabel || !onAction);
    act.onclick = onAction || null;
  }
  if (dis) dis.onclick = () => hideRouteBanner();
  b.classList.toggle('info', !!info);
  b.classList.remove('hidden');
}

// Auto-switch to a compatible local vision/audio model when media is attached to a text-only model,
// or offer a 1-click switch when only a cloud model (or active stream) is available.
export async function maybeAutoRouteForMedia(list = S.pending, { allowAuto = true, preferKind = '' } = {}) {
  const needImage = list.some(a => a.kind === 'image');
  const needAudio = list.some(a => a.kind === 'audio');
  if (!needImage && !needAudio) { hideRouteBanner(); return { ok: true }; }

  const prov = curProv(), model = currentModel();
  if (model) await getCaps(prov, model);

  const okImg = !needImage || isVisionModel(prov, model);
  const okAud = !needAudio || isAudioInputModel(prov, model);
  if (okImg && okAud) return { ok: true };

  let cands = findModelForNeeds({ image: needImage, audio: needAudio });
  if (!cands.local && !cands.sameCloud && !cands.cloud && needImage && needAudio && preferKind) {
    cands = findModelForNeeds({ image: preferKind === 'image', audio: preferKind === 'audio' });
  }
  const mediaLabel = needImage && needAudio ? 'image & audio' : needAudio ? 'audio' : 'image';
  const streaming = !!(S.chat && S.streams.has(S.chat.id));
  const autoCand = cands.local || cands.sameCloud;

  if (allowAuto && !streaming && autoCand) {
    const prev = { provider: prov, model };
    selectModel(autoCand.provider, autoCand.id);
    const label = autoCand.name || autoCand.id;
    toast(`Switched to ${label} for ${mediaLabel} input`);
    showRouteBanner({
      info: true,
      text: `Auto-switched to ${label} for ${mediaLabel} input.`,
      btnLabel: prev.model ? `Keep ${chipName(prev.model)}` : '',
      onAction: prev.model ? () => { selectModel(prev.provider, prev.model); hideRouteBanner(); } : null,
    });
    return { ok: true, switched: autoCand };
  }

  const offer = cands.local || cands.sameCloud || cands.cloud;
  if (offer) {
    const label = offer.name || offer.id;
    const where = offer.local ? '' : ` (${provName(offer.provider)}, cloud)`;
    showRouteBanner({
      text: `${model || 'Current model'} doesn't support ${mediaLabel} input — switch to ${label}${where}?`,
      btnLabel: `Switch to ${chipName(label)}`,
      onAction: () => {
        selectModel(offer.provider, offer.id);
        hideRouteBanner();
        toast(`Switched to ${label}`);
      },
    });
    return { ok: false, offered: offer };
  }

  hideRouteBanner();
  if (needAudio && !okAud) {
    toast(`${model || 'Current model'} does not support audio input — switch to an audio-capable model before sending`, true);
  } else if (needImage && !okImg) {
    toast(`${model || 'Current model'} may not support images — pick a vision-capable model if needed`);
  }
  return { ok: false };
}

// What was typed and attached but not sent stays with its chat ('' is the new chat) until the tab closes.
const drafts = new Map();
let draftOf = '';
export function loadDraft() {
  const id = S.chat?.id || ''; if (id === draftOf) return;
  const input = $('#input');
  if (input.value || S.pending.length || reading.has(S.pending)) drafts.set(draftOf, { text: input.value, files: S.pending }); else drafts.delete(draftOf);
  draftOf = id;
  const d = drafts.get(id) || { text: '', files: [] };
  drafts.delete(id);
  input.value = d.text; S.pending = d.files;
  renderPending(); autosize();
}
export const dropDraft = id => { drafts.delete(id); };
// The composer was emptied by sending, which may have turned the new chat into a real one.
export function clearDraft() {
  $('#input').value = ''; S.pending = []; draftOf = S.chat?.id || '';
  renderPending(); autosize();
}
// Files are read in the background: they belong to the message they were added to, also if another chat is open by then.
const reading = new Map(); // attachment list -> files still being read
export const isReading = () => reading.has(S.pending);
async function intoDraft(fn) {
  const list = S.pending;
  reading.set(list, (reading.get(list) || 0) + 1);
  try { await fn(list); }
  finally { const n = reading.get(list) - 1; if (n) reading.set(list, n); else reading.delete(list); renderPending(); }
}

export const TEXT_EXT = /\.(txt|md|markdown|c|h|cc|cpp|hpp|go|rs|py|js|mjs|ts|tsx|jsx|json|ya?ml|toml|ini|cfg|conf|sh|bash|zsh|ps1|bat|html?|css|scss|xml|csv|tsv|log|sql|java|kt|rb|php|lua|pl|asm|s|S|mk|cmake|dockerfile|env|diff|patch|gitignore|service|rules)$/i;
export const addFiles = files => intoDraft(list => addFilesInner(files, list));
// Whether text read from a file is really binary: a NUL byte, or many characters that
// failed to decode as UTF-8. Decided from the content, so any extension can be text.
export const looksBinary = text => {
  const s = text.slice(0, 8000);
  if (/\u0000/.test(s)) return true;
  const bad = (s.match(/�/g) || []).length;
  return s.length > 0 && bad / s.length > 0.02;
};
// What the model gets for a file it can't read (archive, executable, scanned PDF…): its name and
// size only, said plainly so it doesn't pretend to have seen the contents.
export const nameOnlyNote = (f, why) => `[${why || `${f.type || 'binary'} file, ${fmtBytes(f.size)}: this format can't be read as text`}. Only the file name is included, not its contents.]`;

const IMAGE_MAX = 20 << 20, AUDIO_MAX = 25 << 20, TEXT_MAX = 5 << 20;

export function audioFormatOf(f) {
  const mime = (f.type || '').toLowerCase();
  const name = (f.name || '').toLowerCase();
  if (mime === 'audio/wav' || mime === 'audio/x-wav' || mime === 'audio/wave' || name.endsWith('.wav')) return 'wav';
  if (mime === 'audio/mpeg' || mime === 'audio/mp3' || name.endsWith('.mp3')) return 'mp3';
  return '';
}

async function readImage(f, name) {
  const url = await new Promise(r => { const fr = new FileReader(); fr.onload = () => r(fr.result); fr.onerror = () => r(null); fr.readAsDataURL(f); });
  return url ? { kind: 'image', name, size: f.size, mime: f.type, url, data: url.split(',')[1] } : null;
}

async function readAudio(f, name, format) {
  const url = await new Promise(r => { const fr = new FileReader(); fr.onload = () => r(fr.result); fr.onerror = () => r(null); fr.readAsDataURL(f); });
  if (!url) return null;
  const data = String(url).split(',')[1] || '';
  const mime = format === 'wav' ? 'audio/wav' : 'audio/mpeg';
  return { kind: 'audio', name, size: f.size, mime, format, url: `data:${mime};base64,${data}`, data };
}

async function addFilesInner(files, list) {
  for (const f of files) {
    if (f.type.startsWith('image/')) {
      if (f.size > IMAGE_MAX) { toast(`${f.name || 'image'}: images up to ${fmtBytes(IMAGE_MAX)}`, true); continue; }
      const img = await readImage(f, f.name || 'pasted image');
      if (!img) { toast(`${f.name || 'image'}: couldn't read it`, true); continue; }
      list.push(img);
      if (list === S.pending) await maybeAutoRouteForMedia(list, { preferKind: 'image' });
      continue;
    }
    const audioFmt = audioFormatOf(f);
    if (audioFmt) {
      if (f.size > AUDIO_MAX) { toast(`${f.name || 'audio'}: audio files up to ${fmtBytes(AUDIO_MAX)}`, true); continue; }
      const au = await readAudio(f, f.name || `audio.${audioFmt}`, audioFmt);
      if (!au) { toast(`${f.name || 'audio'}: couldn't read it`, true); continue; }
      list.push(au);
      if (list === S.pending) await maybeAutoRouteForMedia(list, { preferKind: 'audio' });
      continue;
    }
    if (isPdf(f)) {
      if (f.size > 50 << 20) { toast(`${f.name}: PDFs up to 50 MB`, true); continue; }
      const r = await pdfText(f).catch(e => ({ error: e.message || String(e) }));
      if (r.error || !r.text) {
        list.push({ kind: 'file', name: f.name, size: f.size, text: nameOnlyNote(f, r.error ? `PDF file that could not be read (${r.error})` : `PDF file of ${r.pages} pages without any text in it, probably a scan`), nameOnly: true });
        toast(`${f.name}: ${r.error ? `couldn't read it (${r.error})` : 'no text in it, probably a scan'}. The model only sees its name.`, true);
      } else {
        list.push({ kind: 'file', name: f.name, size: f.size, text: r.text });
        if (r.cut) toast(`${f.name}: only the first ${r.read} of ${r.pages} pages are included`);
      }
      continue;
    }
    // Any other file: sent as text when it is text, otherwise attached by name only.
    let text;
    try { text = await f.slice(0, Math.min(f.size, TEXT_MAX)).text(); } catch { toast(`${f.name}: couldn't read it`, true); continue; }
    if (looksBinary(text)) {
      list.push({ kind: 'file', name: f.name, size: f.size, text: nameOnlyNote(f), nameOnly: true });
      toast(`${f.name}: not a text file — the model will see its name, not its contents`);
    } else if (f.size > TEXT_MAX) {
      toast(`${f.name}: text files up to ${fmtBytes(TEXT_MAX)}`, true);
    } else {
      list.push({ kind: 'file', name: f.name, size: f.size, text });
    }
  }
}

// A folder arrives as one attachment (plus its images); junk folders and secrets are skipped.
// The text budget keeps a folder within a local model's context; files past it are listed by name.
const FOLDER_MAX_FILES = 300, FOLDER_MAX_IMAGES = 8, FOLDER_MAX_ONE = 64 << 10, FOLDER_MAX_TOTAL = 160 << 10;
export const FOLDER_SKIP = /(^|\/)(\.git|\.hg|\.svn|node_modules|bower_components|vendor|dist|build|out|target|bin|obj|__pycache__|\.venv|venv|\.idea|\.vscode|coverage|\.next|\.nuxt|\.cache|Pods|DerivedData)(\/|$)/i;
export const FOLDER_SECRET = /(^|\/)(\.env[^/]*|\.npmrc|\.netrc|id_(rsa|dsa|ecdsa|ed25519)[^/]*|[^/]*\.(pem|key|p12|pfx|jks|keystore|secret|kdbx))$/i;
export const FOLDER_KEEP_DOT = /(^|\/)(\.gitignore|\.dockerignore|\.editorconfig|\.gitattributes)$/i;

const entryFile = entry => new Promise(res => entry.file(res, () => res(null)));

// Junk folders, likely secrets and hidden files are never attached from a folder.
const folderSkips = rel => FOLDER_SECRET.test(rel) || FOLDER_SKIP.test(rel) || (rel.split('/').pop().startsWith('.') && !FOLDER_KEEP_DOT.test(rel));
const WALK_MAX = 4000;
// Junk is left out here already, so that it can't use up the limit before the real files are reached.
async function walkEntry(entry, rel, out) {
  if (entry.isDirectory ? FOLDER_SKIP.test(rel) : folderSkips(rel)) return;
  if (out.length >= WALK_MAX) { out.cut = true; return; }
  if (entry.isFile) { const f = await entryFile(entry); if (f) out.push({ file: f, rel }); return; }
  if (!entry.isDirectory) return;
  const reader = entry.createReader();
  for (;;) {
    const batch = await new Promise(res => reader.readEntries(res, () => res([])));
    if (!batch.length) break;
    for (const child of batch) await walkEntry(child, rel + '/' + child.name, out);
  }
}

export function dropAttachments(dt) { return intoDraft(list => dropInner(dt, list)); }
async function dropInner(dt, list) {
  const entries = [...(dt.items || [])].filter(i => i.kind === 'file').map(i => i.webkitGetAsEntry?.()).filter(Boolean);
  if (!entries.length) { if (dt.files?.length) await addFilesInner([...dt.files], list); return; }
  const dirs = entries.filter(en => en.isDirectory), plain = entries.filter(en => en.isFile);
  const files = Promise.all(plain.map(entryFile)); // now: the browser closes the drop after this event
  if (dirs.length) {
    for (const en of dirs) {
      const pairs = [];
      await walkEntry(en, en.name, pairs);
      if (pairs.cut) toast(`${en.name}: very large folder, only its first ${WALK_MAX} files were looked at`, true);
      if (pairs.length) await addFoldersInner(pairs, list); else toast(`Nothing to attach from ${en.name}`, true);
    }
  }
  if (plain.length) await addFilesInner((await files).filter(Boolean), list);
}

export const addFolders = pairs => intoDraft(list => addFoldersInner(pairs, list));
async function addFoldersInner(pairs, into) {
  if (!pairs.length) return;
  const groups = new Map();
  for (const p of pairs) {
    const rel = p.rel || p.file.name;
    const root = rel.includes('/') ? rel.split('/')[0] : 'Files';
    if (!groups.has(root)) groups.set(root, []);
    groups.get(root).push({ file: p.file, rel });
  }
  for (const [root, list] of groups) await addFolder(root, list, into);
}

const TEXT_NAME = /^(Dockerfile|Makefile|LICENSE|README)$/i;
// The checks shared by chat attachments and RAG indexing: junk folders, secrets, dotfiles,
// images/PDFs, size, and "does it look like text". `rel` is the path within the picked folder
// (or just the file name for a single file); NUL-byte sniffing happens after reading.
export function isAllowedTextFile(file, rel, { folder = true, maxBytes = 5 << 20, textMime = false, pdf = false } = {}) {
  const base = rel.split('/').pop() || '';
  if (!rel || FOLDER_SECRET.test(rel)) return false;
  if (folder && (FOLDER_SKIP.test(rel) || (base.startsWith('.') && !FOLDER_KEEP_DOT.test(rel)))) return false;
  if (pdf && isPdf(file)) return file.size <= 50 << 20;
  if (file.type.startsWith('image/') || file.type === 'application/pdf' || file.size > maxBytes) return false;
  if (TEXT_EXT.test(file.name)) return true;
  if (textMime && file.type.startsWith('text/')) return true;
  return TEXT_NAME.test(file.name);
}

// Every file in the folder is attached: text files with their contents (within the size
// budget), images as images, and anything else by name, so the model still sees the
// folder's layout. Only junk folders (.git, node_modules…), likely secrets (.env, keys)
// and hidden files are left out.
async function addFolder(root, list, into) {
  const files = [], images = [];
  let bytes = 0, skipped = 0, nameOnly = 0;
  for (const { file, rel } of list) {
    const path = rel.startsWith(root + '/') ? rel.slice(root.length + 1) : rel;
    if (!path || folderSkips(rel)) { skipped++; continue; }
    if (files.length + images.length >= FOLDER_MAX_FILES) { skipped++; continue; }
    if (file.type.startsWith('image/') && file.size <= IMAGE_MAX && images.length < FOLDER_MAX_IMAGES) {
      const img = await readImage(file, `${root}/${path}`);
      if (img) { images.push(img); continue; }
    }
    let text = null, why = '';
    if (isPdf(file) && file.size <= 20 << 20) {
      const r = await pdfText(file).catch(() => null);
      if (r?.text && bytes + r.text.length <= FOLDER_MAX_TOTAL) text = r.text;
      else why = r?.text ? 'PDF left out because the folder reached its size limit' : 'PDF without readable text';
    } else if (file.size > FOLDER_MAX_ONE) {
      why = `file of ${fmtBytes(file.size)}, too large to include (${fmtBytes(FOLDER_MAX_ONE)} per file)`;
    } else {
      try { text = await file.text(); } catch { why = 'file that could not be read'; }
      if (text != null && looksBinary(text)) { text = null; why = ''; }
      else if (text != null && bytes + text.length > FOLDER_MAX_TOTAL) { text = null; why = `text file of ${fmtBytes(file.size)}, left out because the folder reached its ${fmtBytes(FOLDER_MAX_TOTAL)} limit`; }
    }
    if (text == null) { files.push({ path, size: file.size, text: nameOnlyNote(file, why), nameOnly: true }); nameOnly++; continue; }
    files.push({ path, size: file.size, text });
    bytes += text.length;
  }
  if (!files.length && !images.length) { toast(`Nothing to attach from ${root}`, true); return; }
  if (files.length) into.push({ kind: 'folder', name: root, size: bytes, count: files.length, files });
  into.push(...images);
  if (images.length && into === S.pending) await maybeAutoRouteForMedia(into, { preferKind: 'image' });
  const parts = [`${files.length - nameOnly} with contents`];
  if (nameOnly) parts.push(`${nameOnly} by name only`);
  if (images.length) parts.push(`${images.length} image${images.length === 1 ? '' : 's'}`);
  if (skipped) parts.push(`${skipped} skipped`);
  toast(`${root}: ${parts.join(', ')}`);
}
