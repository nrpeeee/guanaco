// Message rendering and scrolling
import { checkPanel } from './artifacts.js';
import { isCompacting, renderChatList } from './chats.js';
import { buildCompare, refreshMsg, renderAssistant, renderUser } from './compare.js';
import { updateSendBtn } from './composer.js';
import { queueContextMeter } from './context-meter.js';
import { syncRagToggle } from './documents.js';
import { curProv, currentModel, isImageModel, isMusicModel } from './models.js';
import { isNativeDesktop, nativeSaveBlob } from './native.js';
import { S } from './state.js';
import { renderSystemPanel } from './prompts.js';
import { $, esc, ic, toast } from './util.js';

// ───────────────────────── rendering ─────────────────────────
export function greeting() {
  const h = new Date().getHours();
  const raw = S.settings.userName?.trim();
  const n = raw ? raw.charAt(0).toUpperCase() + raw.slice(1) : '';
  const base = h < 5 ? 'Up late' : h < 12 ? 'Good morning' : h < 17 ? 'Good afternoon' : 'Good evening';
  return n ? `${esc(base)}, <span class="grad">${esc(n)}</span>` : esc(base);
}

export function renderTopbar() {
  const c = S.chat;
  $('#chatTitle').textContent = c?.messages.length ? (c.title || 'New chat') : '';
  $('#exportBtn').classList.toggle('hidden', !c?.messages.length);
  document.title = c?.title && c.messages.length ? `${c.title} · Guanaco` : 'Guanaco';
}

// from: the messages before this one are already on the page and did not change.
export function renderAll(from = 0) { renderAround(() => renderMessages(from)); }

// Shows the message just added at the end of the open chat, without rebuilding the ones before it.
export function appendMsg(m) {
  const box = $('#messages'), msgs = S.chat?.messages || [];
  box.querySelector('.compact-progress')?.remove();
  if (msgs.at(-1) !== m || box.children.length !== msgs.length - 1) { renderAll(); return; } // not in step: start over
  renderAround(() => {
    box.lastElementChild?.classList.remove('last');
    box.appendChild(buildMsg(m, true));
    const prev = msgs.at(-2);
    if (prev?.cols) refreshMsg(prev); // "Use this answer" is offered on the last message only
  });
}

// Inline progress indicator while /compact is running for the active chat.
export function syncCompactProgress(scroll = false) {
  const box = $('#messages'); if (!box) return;
  const active = !!(S.chat && isCompacting(S.chat.id));
  let el = box.querySelector('.compact-progress');
  if (!active) { el?.remove(); return; }
  if (!el) {
    el = document.createElement('div');
    el.className = 'compact-progress';
    el.setAttribute('role', 'status');
    el.setAttribute('aria-live', 'polite');
    el.innerHTML = `<div class="compact-progress-txt">Compacting our conversation so we can keep chatting…</div><div class="compact-progress-track"><div class="compact-progress-bar"></div></div>`;
    box.appendChild(el);
  } else if (box.lastElementChild !== el) {
    box.appendChild(el);
  }
  if (scroll) scrollToBottom(true);
}

function renderAround(messages) {
  const empty = !S.chat || !S.chat.messages.length;
  $('#app').classList.toggle('empty', empty);
  $('#greeting').innerHTML = greeting();
  $('#input').placeholder = isMusicModel(curProv(), currentModel())
    ? 'Describe music to generate…'
    : isImageModel(curProv(), currentModel())
      ? 'Describe an image to generate…'
      : (empty ? 'Message' : 'Reply…');
  renderTopbar();
  messages();
  updateJump();
  renderChatList();
  renderSystemPanel();
  syncRagToggle();
  updateSendBtn();
  queueContextMeter();
  checkPanel();
}

// A long chat opens with its end drawn and the rest as empty shells, which are filled in right after.
const AT_ONCE = 24;
let filling = 0, seen = null, pinnedEl = null, pinBound = false;
function renderMessages(from) {
  const box = $('#messages'), msgs = S.chat?.messages || [];
  box.querySelector('.compact-progress')?.remove();
  if (from && (from > msgs.length || !msgs.slice(0, from).every((m, i) => box.children[i]?.dataset.id === m.id))) from = 0; // not in step
  if (!from) { pinnedEl = null; clearSearchMarks(); }
  while (box.children.length > from) box.lastElementChild.remove();
  box.lastElementChild?.classList.toggle('last', from === msgs.length);
  const add = document.createDocumentFragment();
  for (let i = from; i < msgs.length; i++) {
    add.append(buildMsg(msgs[i], i === msgs.length - 1, i < msgs.length - AT_ONCE));
  }
  box.append(add);
  if (from && msgs[from - 1].cols) refreshMsg(msgs[from - 1]);
  syncCompactProgress();
  fillShells();
}
const anchors = CSS.supports('overflow-anchor', 'auto'); // else the page would move while messages above grow
function fillShells() {
  const run = ++filling, chat = S.chat, shells = [...$('#messages').querySelectorAll('.shell')];
  if (!shells.length) { pinnedEl = null; return; }
  const byId = new Map(chat.messages.map(m => [m.id, m]));
  // One that is scrolled to before its turn is filled at once.
  seen?.disconnect();
  seen = new IntersectionObserver(es => { for (const { isIntersecting, target: el } of es) if (isIntersecting) { seen.unobserve(el); const m = byId.get(el.dataset.id); if (m && el.classList.contains('shell')) fillMsg(el, m); } }, { root: scroller(), rootMargin: '1200px 0px' });
  shells.forEach(el => seen.observe(el));
  const step = () => {
    if (run !== filling || S.chat !== chat) return;
    const s = scroller(), end = performance.now() + 12, height = s.scrollHeight, top = s.scrollTop, atEnd = height - top - s.clientHeight < 4;
    const pinTop = pinnedEl?.isConnected ? pinnedEl.getBoundingClientRect().top : null;
    while (shells.length && performance.now() < end) { const el = shells.pop(), m = byId.get(el.dataset.id); if (m && el.isConnected && el.classList.contains('shell')) fillMsg(el, m); }
    if (pinTop != null && pinnedEl?.isConnected) s.scrollTop += pinnedEl.getBoundingClientRect().top - pinTop;
    else if (atEnd) s.scrollTop = s.scrollHeight;
    else if (!anchors) s.scrollTop = top + s.scrollHeight - height;
    if (shells.length) setTimeout(step, 4);
    else pinnedEl = null;
  };
  setTimeout(step, 30);
}

function buildMsg(m, isLast, shell = false) {
  const el = document.createElement('div');
  el.className = `msg ${m.role}${m.compacted ? ' compacted' : ''}${isLast ? ' last' : ''}`;
  el.dataset.id = m.id;
  if (shell) el.classList.add('shell'); else fillMsg(el, m);
  return el;
}
function fillMsg(el, m) {
  el.classList.remove('shell');
  if (m.role === 'user') renderUser(el, m);
  else if (m.cols) buildCompare(el, m);
  else renderAssistant(el, m);
}

// ───────────────────────── inline generated images ─────────────────────────
function imageExtOf(mime) {
  switch (String(mime || '').toLowerCase()) {
    case 'image/jpeg': case 'image/jpg': return 'jpg';
    case 'image/webp': return 'webp';
    case 'image/gif': return 'gif';
    default: return 'png';
  }
}

function assistantImageEntries(m) {
  if (!Array.isArray(m?.images) || !m.images.length) return [];
  const imgAtts = (m.attachments || []).filter(a => a.kind === 'image');
  return m.images.map((raw, i) => {
    const att = imgAtts[i] || {};
    const b64 = typeof raw === 'string' ? raw : (raw?.data || '');
    const mime = String(att.mime || raw?.mime || 'image/png').replace(/[^\w.+\/-]/g, '');
    const ext = imageExtOf(mime);
    const name = att.name || `generated-${i + 1}.${ext}`;
    return { b64, mime, name, ext };
  }).filter(x => x.b64);
}

export function renderAssistantImages(container, m) {
  if (!container) return;
  const entries = assistantImageEntries(m);
  const key = entries.length ? `${m.id}|${entries.length}|${entries[0].b64.slice(0, 24)}` : '';
  if (container.dataset.imgKey === key) return;
  container.dataset.imgKey = key;
  if (!entries.length) {
    container.innerHTML = '';
    return;
  }
  const metaBits = [];
  if (m.imageGen?.size) metaBits.push(m.imageGen.size.replace('x', '×'));
  if (m.imageGen?.steps) metaBits.push(`${m.imageGen.steps} steps`);
  const metaTxt = metaBits.join(' · ');
  const altBase = m.imageGen?.prompt || 'Generated image';
  container.innerHTML = `<div class="gen-img-grid${entries.length > 1 ? ' multi' : ''}">${entries.map((im, i) => {
    const src = `data:${im.mime};base64,${im.b64}`;
    const label = metaTxt || im.name;
    return `<figure class="gen-img-card">
      <img class="gen-img att-img" src="${esc(src)}" alt="${esc(altBase)}" loading="lazy">
      <figcaption class="gen-img-bar">
        <span class="gen-img-meta" title="${esc(im.name)}">${esc(label)}</span>
        <button type="button" class="btn sm gen-img-save" data-act="save-image" data-img-idx="${i}" title="Save image">${ic('download')}<span>Save</span></button>
      </figcaption>
    </figure>`;
  }).join('')}</div>`;
}

export async function saveGeneratedImage(m, idx = 0) {
  const entries = assistantImageEntries(m);
  const im = entries[idx] || entries[0];
  if (!im) return;
  try {
    const bin = atob(im.b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const blob = new Blob([bytes], { type: im.mime });
    const name = im.name.includes('.') ? im.name : `${im.name}.${im.ext}`;
    if (isNativeDesktop()) {
      const filters = [{ name: 'Image', pattern: `*.${im.ext};*.png;*.jpg;*.webp` }];
      const saved = await nativeSaveBlob(name, blob, filters, 'Save generated image');
      if (saved) {
        if (!saved.cancelled) toast('Saved to ' + saved.path);
        return;
      }
    }
    const url = URL.createObjectURL(blob);
    const a = Object.assign(document.createElement('a'), { href: url, download: name });
    document.body.appendChild(a); a.click(); a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 2000);
  } catch (e) {
    toast('Could not save image: ' + (e.message || e), true);
  }
}

// ───────────────────────── inline generated audio / music ─────────────────────────
function audioExtOf(mime, format) {
  const f = String(format || '').toLowerCase();
  if (f === 'flac' || f === 'wav' || f === 'mp3' || f === 'ogg') return f;
  switch (String(mime || '').toLowerCase()) {
    case 'audio/flac': case 'audio/x-flac': return 'flac';
    case 'audio/mpeg': case 'audio/mp3': return 'mp3';
    case 'audio/ogg': return 'ogg';
    default: return 'wav';
  }
}

function assistantAudioEntries(m) {
  if (!Array.isArray(m?.audio) || !m.audio.length) return [];
  const audAtts = (m.attachments || []).filter(a => a.kind === 'audio');
  return m.audio.map((raw, i) => {
    const att = audAtts[i] || {};
    const b64 = typeof raw === 'string' ? raw : (raw?.data || '');
    const format = String(att.format || raw?.format || '').toLowerCase();
    const mime = String(att.mime || raw?.mime || (format === 'flac' ? 'audio/flac' : format === 'mp3' ? 'audio/mpeg' : format === 'ogg' ? 'audio/ogg' : 'audio/wav')).replace(/[^\w.+\/-]/g, '');
    const ext = audioExtOf(mime, format);
    const name = att.name || `generated-${i + 1}.${ext}`;
    return { b64, mime, ext, name };
  }).filter(x => x.b64);
}

export function renderAssistantAudio(container, m) {
  if (!container) return;
  const entries = assistantAudioEntries(m);
  const key = entries.length ? `${m.id}|${entries.length}|${entries[0].b64.slice(0, 24)}` : '';
  if (container.dataset.audioKey === key) return;
  container.dataset.audioKey = key;
  if (!entries.length) {
    container.innerHTML = '';
    return;
  }
  const metaBits = [];
  if (m.musicGen?.duration) metaBits.push(`${m.musicGen.duration}s`);
  if (m.musicGen?.steps) metaBits.push(`${m.musicGen.steps} steps`);
  const metaTxt = metaBits.join(' · ');
  container.innerHTML = `<div class="gen-audio-list">${entries.map((au, i) => {
    const src = `data:${au.mime};base64,${au.b64}`;
    const label = m.musicGen?.prompt ? m.musicGen.prompt : au.name;
    const sub = [au.ext.toUpperCase(), metaTxt].filter(Boolean).join(' · ');
    return `<div class="gen-audio-card">
      <div class="gen-audio-bar">
        <span class="gen-audio-ic">${ic('music')}</span>
        <div class="gen-audio-info">
          <span class="gen-audio-title" title="${esc(label)}">${esc(label)}</span>
          ${sub ? `<span class="gen-audio-meta">${esc(sub)}</span>` : ''}
        </div>
        <button type="button" class="btn sm gen-audio-save" data-act="save-audio" data-audio-idx="${i}" title="Save audio">${ic('download')}<span>Save</span></button>
      </div>
      <audio controls preload="metadata" src="${esc(src)}"></audio>
    </div>`;
  }).join('')}</div>`;
}

export async function saveGeneratedAudio(m, idx = 0) {
  const entries = assistantAudioEntries(m);
  const au = entries[idx] || entries[0];
  if (!au) return;
  try {
    const bin = atob(au.b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const blob = new Blob([bytes], { type: au.mime });
    const name = au.name.includes('.') ? au.name : `${au.name}.${au.ext}`;
    if (isNativeDesktop()) {
      const filters = [{ name: 'Audio', pattern: `*.${au.ext};*.flac;*.wav;*.mp3;*.ogg` }];
      const saved = await nativeSaveBlob(name, blob, filters, 'Save generated audio');
      if (saved) {
        if (!saved.cancelled) toast('Saved to ' + saved.path);
        return;
      }
    }
    const url = URL.createObjectURL(blob);
    const a = Object.assign(document.createElement('a'), { href: url, download: name });
    document.body.appendChild(a); a.click(); a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 2000);
  } catch (e) {
    toast('Could not save audio: ' + (e.message || e), true);
  }
}


// ───────────────────────── scrolling ─────────────────────────
export const scroller = () => $('#scroller');
export const isNearBottom = () => { const s = scroller(); return s.scrollHeight - s.scrollTop - s.clientHeight < 120; };
export function scrollToBottom(force) { const s = scroller(); if (force || isNearBottom()) s.scrollTop = s.scrollHeight; }
// The jump-to-bottom button: only in a chat that is scrolled up. Also run on
// every render, because switching to an empty chat fires no scroll event.
export const updateJump = () => $('#jumpBtn').classList.toggle('hidden', isNearBottom() || $('#app').classList.contains('empty'));

let hitTimer = 0, markTimer = 0;
function clearSearchMarks() {
  clearTimeout(markTimer); markTimer = 0;
  for (const mark of document.querySelectorAll('#messages mark.msg-hl')) {
    const p = mark.parentNode;
    if (!p) continue;
    p.replaceChild(document.createTextNode(mark.textContent), mark);
    p.normalize();
  }
}

function markMatchesIn(root, query) {
  const terms = [...new Set(String(query || '').trim().split(/\s+/).filter(Boolean))]
    .sort((a, b) => b.length - a.length);
  if (!terms.length) return null;
  const re = new RegExp(terms.map(t => t.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|'), 'gi');
  const containers = [...root.querySelectorAll('.bubble, .prose')];
  let first = null, count = 0;
  for (const c of containers) {
    const tw = document.createTreeWalker(c, NodeFilter.SHOW_TEXT, {
      acceptNode(n) {
        if (!n.nodeValue) return NodeFilter.FILTER_REJECT;
        const p = n.parentElement;
        if (!p || p.closest('.katex, .code-head, .msg-actions, button, mark.msg-hl')) return NodeFilter.FILTER_REJECT;
        return NodeFilter.FILTER_ACCEPT;
      },
    });
    const nodes = [];
    for (let n; (n = tw.nextNode());) nodes.push(n);
    for (const node of nodes) {
      if (count >= 40) break;
      const txt = node.nodeValue;
      re.lastIndex = 0;
      let m, last = 0, frag = null;
      while (count < 40 && (m = re.exec(txt))) {
        if (!m[0].length) { re.lastIndex++; continue; }
        if (!frag) frag = document.createDocumentFragment();
        if (m.index > last) frag.append(txt.slice(last, m.index));
        const mk = document.createElement('mark');
        mk.className = 'msg-hl';
        mk.textContent = m[0];
        if (!first) first = mk;
        frag.append(mk);
        last = m.index + m[0].length;
        count++;
      }
      if (frag) {
        if (last < txt.length) frag.append(txt.slice(last));
        node.parentNode.replaceChild(frag, node);
      }
    }
  }
  return first;
}

// Scrolls to and highlights a matched message (filling shells around it synchronously so
// its layout is ready immediately and stays anchored while remaining shells load).
export function focusMessage(msgId, query = '', smooth = false) {
  if (!msgId) return false;
  const box = $('#messages'), msgs = S.chat?.messages || [];
  const idx = msgs.findIndex(m => m.id === msgId);
  if (idx < 0) return false;
  const el = box.querySelector(`.msg[data-id="${CSS.escape(msgId)}"]`);
  if (!el) return false;

  if (!pinBound) {
    pinBound = true;
    const unpin = () => { pinnedEl = null; };
    const s = scroller();
    s.addEventListener('wheel', unpin, { passive: true });
    s.addEventListener('pointerdown', unpin, { passive: true });
    s.addEventListener('touchstart', unpin, { passive: true });
  }

  for (let i = Math.max(0, idx - 4); i <= Math.min(msgs.length - 1, idx + 4); i++) {
    const child = box.children[i];
    if (child?.classList.contains('shell') && child.dataset.id === msgs[i].id) fillMsg(child, msgs[i]);
  }
  if (el.classList.contains('shell')) fillMsg(el, msgs[idx]);

  clearSearchMarks();
  const firstMark = query ? markMatchesIn(el, query) : null;
  const target = firstMark || el;
  target.scrollIntoView({ block: 'center', behavior: smooth ? 'smooth' : 'auto' });
  pinnedEl = target;
  updateJump();

  clearTimeout(hitTimer);
  document.querySelectorAll('#messages .msg.search-hit').forEach(x => x.classList.remove('search-hit'));
  void el.offsetWidth;
  el.classList.add('search-hit');
  hitTimer = setTimeout(() => { el.classList.remove('search-hit'); }, 2600);
  if (firstMark) markTimer = setTimeout(clearSearchMarks, 6000);
  return true;
}
