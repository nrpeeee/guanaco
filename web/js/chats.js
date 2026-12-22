import { openChat, newChat, reopenChat } from './nav.js';
import { renderAll, scroller, renderTopbar, syncCompactProgress } from './render.js';
import { S, saveSettings } from './state.js';
import { ic, toast, uid, $, $$, api, ask, debounce, esc } from './util.js';
import { exportChat } from './export-import.js';
import { dropDraft } from './composer.js';
import { isLocal, provName } from './provider-settings.js';
import { curProv, currentModel } from './models.js';
import { splitThink } from './markdown.js';
import { contextUse, updateContextMeter } from './context-meter.js';

// Conversation branching (fork navigation)

// ── conversation branches ──
// A "fork" lives on the first message that differs between versions:
//   m.fork = { others: [tail, …], idx }   — the other versions' message tails, and this one's position among all.
export function forkNav(m) {
  const f = m.fork; if (!f) return '';
  const n = (f.others?.length || 0) + 1, idx = Number(f.idx) || 0;
  return `<span class="fork-nav"><button class="icon-btn" data-act="fork-prev" title="Previous version"${idx <= 0 ? ' disabled' : ''}>${ic('chevl')}</button><span class="fork-n">${idx + 1}/${n}</span><button class="icon-btn" data-act="fork-next" title="Next version"${idx >= n - 1 ? ' disabled' : ''}>${ic('chevr')}</button></span>`;
}
// Pull messages[i…] out into a stored alternative; returns the fork record for the first new message.
export function beginFork(chat, i) {
  const m0 = chat.messages[i], f = m0.fork; delete m0.fork;
  const tail = chat.messages.splice(i);
  const tails = f ? f.others.slice() : [];
  if (f) tails.splice(f.idx, 0, tail); else tails.push(tail);
  return { others: tails, idx: tails.length };
}
function forkSwitch(chat, i, j) {
  const m0 = chat.messages[i], f = m0.fork;
  const tails = f.others.slice();
  tails.splice(Number(f.idx) || 0, 0, chat.messages.slice(i));
  const target = tails.splice(j, 1)[0];
  if (!Array.isArray(target) || !target.length || !target.every(m => m && typeof m === 'object')) return false; // a malformed import
  delete m0.fork;
  chat.messages.splice(i, chat.messages.length, ...target);
  chat.messages[i].fork = { others: tails, idx: j };
  return true;
}
export function forkStep(chat, host, dir) {
  if (S.streams.has(chat.id)) { toast('Wait for the reply to finish'); return; }
  if (isCompacting(chat.id)) { toast('Wait for compaction to finish'); return; }
  const i = chat.messages.indexOf(host), f = host.fork;
  if (i < 0 || !Array.isArray(f?.others)) return;
  const j = (Number(f.idx) || 0) + dir;
  if (j < 0 || j > f.others.length) return;
  const st = scroller().scrollTop;
  if (!forkSwitch(chat, i, j)) { toast('That version can\'t be read', true); return; }
  renderAll(i); scroller().scrollTop = st;
  saveChat(chat, false);
}
export async function branchChat(chat, host) {
  const i = chat.messages.indexOf(host); if (i < 0) return;
  const msgs = JSON.parse(cleanForSave({ messages: chat.messages.slice(0, i + 1) })).messages;
  msgs.forEach(x => delete x.fork);
  settleToolCalls(msgs);
  const now = Date.now();
  const c = { id: uid(), title: (chat.title && chat.title !== 'New chat' ? chat.title : 'Chat') + ' (branch)', provider: chat.provider, model: chat.model, created: now, updated: now, pinned: false, system: chat.system, presetId: chat.presetId, params: { ...chat.params }, ...(chat.ragDocs?.length ? { ragDocs: [...chat.ragDocs] } : {}), messages: msgs };
  cacheChat(c);
  await saveChat(c, false);
  await openChat(c.id);
  toast('Branched into a new chat');
}

// ── context compaction (/compact) ──
const compacting = new Set(); // chat ids currently being compacted
export const isCompacting = id => !!id && compacting.has(id);

const compactFileTag = (name, text) => `<file name="${String(name).replace(/[\r\n"<>]+/g, "'")}">\n${String(text).replace(/<\/(file)/gi, '<\\/$1')}\n</file>`;

function compactWire(msgs) {
  const out = [];
  for (const m of msgs) {
    if (m.role === 'user') {
      let c = m.content || '';
      const files = (m.attachments || []).filter(a => (a.kind === 'file' && a.text != null) || (a.kind === 'folder' && a.files?.length));
      if (files.length) {
        const block = files.map(f => (f.kind === 'folder'
          ? f.files.map(x => compactFileTag(f.name + '/' + x.path, x.text)).join('\n\n')
          : compactFileTag(f.name, f.text))).join('\n\n');
        c = block + (c ? '\n\n' + c : '');
      }
      const imgs = (m.attachments || []).filter(a => a.kind === 'image');
      if (imgs.length || m.images?.length) {
        const n = m.images?.length || imgs.length;
        const names = imgs.map(a => a.name).filter(Boolean).join(', ');
        const note = `[${n} image${n === 1 ? '' : 's'} attached${names ? ': ' + names : ''}]`;
        c = note + (c ? '\n' + c : '');
      }
      const auds = (m.attachments || []).filter(a => a.kind === 'audio');
      if (auds.length || m.audio?.length) {
        const n = m.audio?.length || auds.length;
        const names = auds.map(a => a.name).filter(Boolean).join(', ');
        const note = `[${n} audio clip${n === 1 ? '' : 's'} attached${names ? ': ' + names : ''}]`;
        c = note + (c ? '\n' + c : '');
      }
      if (c.trim()) out.push({ role: 'user', content: c });
    } else if (m.role === 'assistant') {
      const pick = m.cols ? (m.cols[m.pick] || m.cols[0]) : m;
      if (!pick) continue;
      if (!pick.error && pick.toolCalls?.some(c => ['done', 'error', 'denied'].includes(c.status))) {
        const st = splitThink(pick.content || ''), done = pick.toolCalls.filter(c => ['done', 'error', 'denied'].includes(c.status));
        out.push({ role: 'assistant', content: st ? st.content : (pick.content || ''), tool_calls: done.map(c => ({ id: c.id, name: c.ns, args: c.args })) });
        done.forEach(c => out.push({ role: 'tool', tool_call_id: c.id, name: c.ns, content: c.result || '' }));
      } else if (pick.content) {
        const st = splitThink(pick.content);
        out.push({ role: 'assistant', content: st ? st.content : pick.content });
      }
    }
  }
  return out;
}

export async function compactChat(chat) {
  if (!chat?.messages?.length) return null;
  if (compacting.has(chat.id)) return null;
  if (S.streams.has(chat.id)) { toast('Wait for the reply to finish'); return null; }
  if (chat.messages.length === 1 && chat.messages[0].compacted) {
    toast('Chat is already compacted');
    return null;
  }
  const provider = curProv(), model = currentModel();
  if (!model) { toast('Pick a model first', true); return null; }
  if (!isLocal(provider, model) && !S.settings.cloudHelpers) {
    toast('Enable “Helper requests to cloud models” in Providers to compact cloud chats', true);
    return null;
  }
  const origId = chat.id;
  compacting.add(origId);
  try {
    await saveSettings.flush();
    // Keep the most recent user turn (and any reply/tool steps after it) uncompacted
    // when there are earlier turns to summarize; otherwise compact the whole chat.
    let split = chat.messages.length;
    const lastUser = chat.messages.findLastIndex(m => m.role === 'user');
    if (lastUser > 0) {
      const before = chat.messages.slice(0, lastUser);
      if (!(before.length === 1 && before[0].compacted)) split = lastUser;
    }
    const older = chat.messages.slice(0, split);
    const wire = compactWire(older);
    if (!wire.length) { toast('Nothing to compact in this chat'); return null; }
    const beforeCtx = contextUse(chat);
    if (S.chat === chat) syncCompactProgress(true);
    const res = await api('/compact', {
      method: 'POST',
      body: JSON.stringify({ provider, model, messages: wire }),
    });
    const summary = String(res?.summary || '').trim();
    if (!summary) throw new Error('Model returned an empty summary');
    if (older.some((m, i) => chat.messages[i] !== m)) throw new Error('the chat changed meanwhile');

    const maxExisting = chat.messages.reduce((mx, m) => Math.max(mx, Number(m?.created) || 0), 0);
    const now = Math.max(Date.now(), maxExisting);
    const summaryMsg = {
      id: uid(),
      role: 'assistant',
      content: summary,
      provider,
      model,
      created: now,
      compacted: { count: older.length, at: now },
    };

    chat.messages.splice(0, split, summaryMsg);
    const afterCtx = contextUse(chat);
    summaryMsg.compacted.beforeTokens = beforeCtx.used;
    summaryMsg.compacted.afterTokens = afterCtx.used;
    summaryMsg.compacted.maxTokens = afterCtx.max || beforeCtx.max || 0;

    compacting.delete(origId);
    await saveChat(chat);
    if (S.chat === chat) {
      renderAll();
      updateContextMeter();
    }
    return chat;
  } catch (e) {
    toast('Compact failed: ' + (e.message || e), true);
    return null;
  } finally {
    compacting.delete(origId);
    if (S.chat?.id === origId) syncCompactProgress();
  }
}

// Chat list, loading and saving

// ───────────────────────── chats list & search ─────────────────────────
let searchSeq = 0;
let searchCtrl = null;
let searchState = { query: '', results: null, loading: false };

function highlightText(text, query) {
  const raw = String(text ?? '');
  const terms = [...new Set(String(query || '').trim().split(/\s+/).filter(Boolean))]
    .sort((a, b) => b.length - a.length);
  if (!terms.length || !raw) return esc(raw);
  const re = new RegExp(terms.map(t => t.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|'), 'gi');
  let out = '', last = 0, m;
  while ((m = re.exec(raw))) {
    if (m.index > last) out += esc(raw.slice(last, m.index));
    out += `<mark class="sr-hl">${esc(m[0])}</mark>`;
    last = m.index + m[0].length;
    if (!m[0].length) re.lastIndex++;
  }
  return out + esc(raw.slice(last));
}

const runSearch = debounce(async (q, seq) => {
  searchCtrl?.abort();
  const ctrl = new AbortController();
  searchCtrl = ctrl;
  try {
    const results = await api('/chats/search?q=' + encodeURIComponent(q), { signal: ctrl.signal });
    if (seq !== searchSeq) return;
    searchState = { query: q, results: Array.isArray(results) ? results : [], loading: false };
    renderChatList();
  } catch (e) {
    if (e.name === 'AbortError' || seq !== searchSeq) return;
    searchState = { query: q, results: null, loading: false };
    renderChatList();
  }
}, 200);

export function onChatSearch() {
  const q = $('#chatSearch').value.trim();
  const seq = ++searchSeq;
  runSearch.cancel();
  searchCtrl?.abort();
  searchCtrl = null;
  if (!q) {
    searchState = { query: '', results: null, loading: false };
    renderChatList();
    return;
  }
  searchState = { query: q, results: searchState.query === q ? searchState.results : null, loading: true };
  renderChatList();
  runSearch(q, seq);
}

export function clearChatSearch() {
  const inp = $('#chatSearch');
  if (!inp || !inp.value) return false;
  inp.value = '';
  onChatSearch();
  return true;
}

function refreshActiveSearch() {
  const q = $('#chatSearch')?.value.trim();
  if (!q) return;
  const seq = ++searchSeq;
  runSearch(q, seq);
}

export async function loadChats() {
  try { S.chats = await api('/chats'); } catch { S.chats = []; }
  S.chats.forEach(c => deleted.delete(c.id)); // a restore or import can bring a deleted chat back
  renderChatList();
  refreshActiveSearch();
}

export function upsertMeta(chat) {
  if (deleted.has(chat.id)) return;
  const meta = { id: chat.id, title: chat.title, model: chat.model, provider: chat.provider, created: chat.created, updated: chat.updated, pinned: !!chat.pinned };
  const i = S.chats.findIndex(c => c.id === chat.id);
  if (i >= 0) S.chats[i] = meta; else S.chats.unshift(meta);
  if (i !== 0 || (S.chats[1] && S.chats[1].updated > meta.updated)) S.chats.sort((a, b) => b.updated - a.updated);
  renderChatList();
  refreshActiveSearch();
}

export function renderChatList() {
  const rawQ = $('#chatSearch').value.trim();
  const q = rawQ.toLowerCase();
  const el = $('#chatList');
  const put = html => { if (html !== el._html) { el.innerHTML = html; el._html = html; } }; // skip identical rebuilds: keeps hover/focus

  if (rawQ && searchState.query === rawQ && Array.isArray(searchState.results)) {
    const results = searchState.results.filter(r => !deleted.has(r.id));
    if (!results.length) { put('<div class="empty-list">No matching chats</div>'); return; }
    const byId = new Map(S.chats.map(c => [c.id, c]));
    put(`<div class="group">${results.length} matching chat${results.length === 1 ? '' : 's'}</div>` + results.map(r => {
      const meta = byId.get(r.id) || r;
      const matches = Array.isArray(r.matches) && r.matches.length ? r.matches
        : (r.snippet ? [{ message_id: r.message_id || '', snippet: r.snippet, in_code: !!r.in_code }] : []);
      const primary = matches[0];
      const extra = matches.slice(1, 3);
      const moreN = (r.match_count || matches.length) - (1 + extra.length);
      const primaryMsg = primary?.message_id || r.message_id || '';
      return `<div class="sr-card">`
        + `<div class="chat-item sr-item${primary ? ' has-snip' : ''}${S.chat?.id === r.id ? ' active' : ''}${S.streams.has(r.id) ? ' streaming' : ''}" data-id="${esc(r.id)}"${primaryMsg ? ` data-msg="${esc(primaryMsg)}"` : ''}>`
        + `<div class="sr-row">${meta.pinned ? `<span class="star">${ic('starf')}</span>` : ''}<span class="t">${highlightText(meta.title || 'New chat', rawQ)}</span>`
        + `${meta.provider && !isLocal(meta.provider) ? `<span class="ci-cloud" title="${esc(provName(meta.provider))}">${ic('cloud')}</span>` : ''}`
        + `<button class="more" data-more="${esc(r.id)}" title="Options">${ic('more')}</button></div>`
        + (primary ? `<div class="sr-snip${primary.in_code ? ' code' : ''}">${primary.in_code ? '<span class="sr-badge">code</span>' : ''}${highlightText(primary.snippet, rawQ)}</div>` : '')
        + `</div>`
        + extra.map(m => `<button type="button" class="sr-sub${m.in_code ? ' code' : ''}" data-id="${esc(r.id)}" data-msg="${esc(m.message_id || '')}">${m.in_code ? '<span class="sr-badge">code</span>' : ''}<span class="sr-sub-txt">${highlightText(m.snippet, rawQ)}</span></button>`).join('')
        + (moreN > 0 ? `<div class="sr-more">+${moreN} more match${moreN === 1 ? '' : 'es'}</div>` : '')
        + `</div>`;
    }).join(''));
    return;
  }

  const list = S.chats.filter(c => !q || (c.title || '').toLowerCase().includes(q));
  if (!list.length) { put(`<div class="empty-list">${q ? (searchState.loading ? 'Searching…' : 'No matching chats') : 'No chats yet'}</div>`); return; }
  const now = new Date(), day = 864e5;
  const startToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const groupOf = c => c.pinned ? 'Starred' : c.updated >= startToday ? 'Today' : c.updated >= startToday - day ? 'Yesterday'
    : c.updated >= startToday - 7 * day ? 'Previous 7 days' : c.updated >= startToday - 30 * day ? 'Previous 30 days' : 'Older';
  const order = ['Starred', 'Today', 'Yesterday', 'Previous 7 days', 'Previous 30 days', 'Older'];
  const groups = {};
  for (const c of list) (groups[groupOf(c)] ??= []).push(c);
  put(order.filter(g => groups[g]).map(g => `<div class="group">${g}</div>` + groups[g].map(c =>
    `<div class="chat-item${S.chat?.id === c.id ? ' active' : ''}${S.streams.has(c.id) ? ' streaming' : ''}" data-id="${esc(c.id)}">
      ${c.pinned ? `<span class="star">${ic('starf')}</span>` : ''}<span class="t">${esc(c.title || 'New chat')}</span>
      ${c.provider && !isLocal(c.provider) ? `<span class="ci-cloud" title="${esc(provName(c.provider))}">${ic('cloud')}</span>` : ''}
      <button class="more" data-more="${esc(c.id)}" title="Options">${ic('more')}</button></div>`).join('')).join(''));
}

let floatingMenu = null;
export function closeFloating() { floatingMenu?.remove(); floatingMenu = null; $$('.more.open').forEach(b => b.classList.remove('open')); }
export function chatMenu(btn, id) {
  closeFloating();
  const meta = S.chats.find(c => c.id === id); if (!meta) return;
  const m = document.createElement('div');
  m.className = 'menu floating';
  m.innerHTML = `<button data-a="pin">${ic(meta.pinned ? 'star' : 'starf')}${meta.pinned ? 'Unstar' : 'Star'}</button>
    <button data-a="rename">${ic('edit')}Rename</button>
    <button data-a="md">${ic('download')}Export Markdown</button>
    <button data-a="json">${ic('code')}Export JSON</button><hr>
    <button data-a="del" class="danger">${ic('trash')}Delete</button>`;
  document.body.appendChild(m);
  const r = btn.getBoundingClientRect();
  m.style.left = Math.min(r.left, innerWidth - 220) + 'px';
  m.style.top = Math.min(r.bottom + 4, innerHeight - m.offsetHeight - 8) + 'px';
  btn.classList.add('open'); floatingMenu = m;
  m.onclick = async e => {
    const a = e.target.closest('button')?.dataset.a; if (!a) return;
    closeFloating();
    if (a === 'pin') {
      try { const c = await fullChat(id); c.pinned = !c.pinned; await saveChat(c, false); }
      catch (err) { toast('Couldn\'t load the chat: ' + err.message, true); }
    }
    if (a === 'rename') renameChat(id);
    if (a === 'md' || a === 'json') exportChat(id, a);
    if (a === 'del') deleteChat(id);
  };
}

// Opened chats stay in memory, images included: keep the 20 used last. One that is open, streaming
// or not yet on disk is never dropped, as its memory copy is the only complete one.
const CACHE_MAX = 20;
export function cacheChat(c) {
  S.cache.delete(c.id); S.cache.set(c.id, c); // a Map keeps insertion order: the oldest comes first
  for (const id of [...S.cache.keys()]) {
    if (S.cache.size <= CACHE_MAX) break;
    if (id !== c.id && id !== S.chat?.id && !isBusy(id)) S.cache.delete(id);
  }
  return c;
}
const isBusy = id => S.streams.has(id) || compacting.has(id) || soon.has(id) || saves.has(id) || unsaved.has(id);

// Chats changed on disk behind our back (restore, import): read them again when they are needed. One
// with a reply or a save under way keeps its memory copy, and putChat sorts out the difference.
export function refreshCache() {
  for (const id of [...S.cache.keys()]) if (!isBusy(id)) { S.cache.delete(id); versions.delete(id); }
  if (S.chat && !isBusy(S.chat.id)) reopenChat(S.chat.id);
}

export async function fullChat(id) {
  if (S.cache.has(id)) return cacheChat(S.cache.get(id));
  const c = await readChat(id);
  if (S.cache.has(id)) return cacheChat(S.cache.get(id)); // loaded twice at once: there must be only one copy
  c.messages ??= [];
  c.provider ??= 'ollama';
  settleToolCalls(c.messages);
  return cacheChat(c);
}

async function readChat(id) {
  let v = '';
  const c = await api('/chats/' + id, { onResponse: r => { v = r.headers.get('ETag') || ''; } });
  if (v) versions.set(id, v);
  return c;
}

export async function renameChat(id) {
  let c;
  try { c = await fullChat(id); } catch (err) { toast('Couldn\'t load the chat: ' + err.message, true); return; }
  const t = await ask({ title: 'Rename chat', value: c.title || '' });
  if (t == null || !t.trim()) return;
  c.title = t.trim(); await saveChat(c, false);
  if (S.chat?.id === id) renderTopbar();
}

async function deleteChat(id) {
  const meta = S.chats.find(c => c.id === id);
  const ok = await ask({ title: 'Delete chat?', msg: `“${meta?.title || 'New chat'}” will be permanently deleted.`, input: false, okText: 'Delete', danger: true });
  if (!ok) return;
  try { await removeChat(id); }
  catch (e) { toast('Delete failed: ' + e.message, true); return; } // keep it in the list: it's still on disk
  forgetChat(id);
}
function forgetChat(id) {
  S.cache.delete(id); versions.delete(id); S.chats = S.chats.filter(c => c.id !== id);
  if (Array.isArray(searchState.results)) searchState.results = searchState.results.filter(r => r.id !== id);
  if (S.chat?.id === id) newChat(); else renderChatList();
  dropDraft(id);
}

// Deletes a chat on the server. A reply may still be streaming into it, and each of its saves
// would bring the chat back: block new saves, and let one that is already on its way land first.
const deleted = new Set();  // chat ids
const saves = new Map();    // chat id -> { chat, active, next }, see saveChat
const unsaved = new Set();  // chat ids whose last save failed
const versions = new Map(); // chat id -> the stored version our copy is based on (the server's ETag)
export const isDeleted = id => deleted.has(id);
export async function removeChat(id) {
  const stream = S.streams.get(id), busy = !!stream || saves.has(id);
  deleted.add(id);
  stream?.abort();
  const q = saves.get(id);
  if (q) await (q.next || q.active);
  try { await api('/chats/' + id, { method: 'DELETE' }); unsaved.delete(id); tabs?.postMessage({ gone: id }); }
  catch (e) {
    deleted.delete(id);
    if (busy && S.cache.has(id)) saveChat(S.cache.get(id), false); // still there: store what the block held back
    throw e;
  }
}

// Temporary display state lives on messages and compare columns, as "status" and "_…" keys. Only
// those are dropped: the same names elsewhere are data (a tool call's status, a tool's arguments).
// A reply saved while it is being written is marked: if it is ever loaded like that, it was never finished.
const cleanMsg = m => {
  if (!m || typeof m !== 'object') return m;
  const o = Object.fromEntries(Object.entries(m).filter(([k]) => k !== 'status' && !k.startsWith('_')));
  if (m._streaming) o.interrupted = true;
  if (Array.isArray(o.cols)) o.cols = o.cols.map(cleanMsg);
  if (Array.isArray(o.fork?.others)) o.fork = { ...o.fork, others: o.fork.others.map(t => Array.isArray(t) ? t.map(cleanMsg) : t) };
  return o;
};
export function cleanForSave(chat) {
  return JSON.stringify({ ...chat, messages: (chat.messages || []).map(cleanMsg) });
}
// Nothing is running in a chat that was just loaded, and chats saved by older versions have no
// tool call status at all.
export function settleToolCalls(msgs) {
  for (const m of Array.isArray(msgs) ? msgs : []) {
    if (!m || typeof m !== 'object') continue;
    for (const c of Array.isArray(m.toolCalls) ? m.toolCalls : []) {
      if (c.status === 'running') { c.status = 'error'; c.result = 'Interrupted before the tool finished.'; }
      else if (!c.status) c.status = !c.result ? 'pending' : /^(The user denied this tool call|Stopped by the user)\.$/.test(c.result) ? 'denied' : 'done';
    }
    settleToolCalls(m.cols);
    if (Array.isArray(m.fork?.others)) m.fork.others.forEach(settleToolCalls);
  }
}
// One save per chat runs at a time, so an older one can't finish last and overwrite a newer one. Calls
// made meanwhile share a single save that starts after it and stores the chat as it is by then.
// quiet: a save made in passing while a reply is written. If it fails, the one at the end says so.
export async function saveChat(chat, touch = true, quiet = false) {
  if (deleted.has(chat.id)) return false;
  const pending = soon.get(chat.id);
  if (pending) { clearTimeout(pending.timer); soon.delete(chat.id); }
  if (touch) chat.updated = Date.now();
  let q = saves.get(chat.id);
  if (!q) saves.set(chat.id, q = { chat, active: null, next: null, quiet: true });
  q.chat = chat; q.quiet &&= quiet;
  if (q.next) return q.next;
  if (q.active) return q.next = q.active.then(() => { q.active = q.next; q.next = null; return putChat(q); });
  return q.active = putChat(q);
}
// For text fields: saves once the user pauses (and flushes if the tab closes).
const soon = new Map(); // chat id -> { chat, timer }
export function saveSoon(chat) {
  const prev = soon.get(chat.id);
  if (prev) clearTimeout(prev.timer);
  const entry = { chat, timer: setTimeout(() => { soon.delete(chat.id); saveChat(chat, false); }, 400) };
  soon.set(chat.id, entry);
}
function flushSoon() {
  for (const [id, entry] of [...soon]) {
    clearTimeout(entry.timer);
    soon.delete(id);
    saveChat(entry.chat, false);
  }
}
// As in state.js: keepalive only when the page is going away, and only for a chat that fits its 64 KB limit.
let leaving = false;
const flushLeaving = () => { leaving = true; flushSoon(); leaving = false; }; // the requests are built synchronously
document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'hidden') flushLeaving(); });
window.addEventListener('pagehide', flushLeaving);
async function putChat(q) {
  const chat = q.chat, id = chat.id, quiet = q.quiet;
  q.quiet = true;
  let ok = false;
  const put = () => {
    const body = cleanForSave(chat);
    const request = keepalive => api('/chats/' + id, {
      method: 'PUT', body, keepalive, headers: versions.has(id) ? { 'If-Match': versions.get(id) } : {},
      onResponse: r => { const v = r.headers.get('ETag'); if (v) versions.set(id, v); },
    });
    if (!leaving || new Blob([body]).size >= 60 << 10) return request(false);
    // The limit is shared by all such requests under way: one that was refused for it goes out as a normal one.
    return request(true).catch(e => { if (e.status) throw e; return request(false); });
  };
  try {
    for (let tries = 0; !ok && !deleted.has(id); tries++) { // deleted while this save was waiting
      try { await put(); ok = true; }
      catch (e) { if (e.status !== 412 || tries > 2) throw e; await settleConflict(chat); }
    }
  } catch (e) { if (!quiet) toast('Save failed: ' + e.message, true); }
  if (ok) unsaved.delete(id); else if (!deleted.has(id)) unsaved.add(id);
  if (!q.next) saves.delete(id);
  if (ok) { upsertMeta(chat); tabs?.postMessage({ saved: id, v: versions.get(id) }); }
  return ok;
}

// The stored chat is not the one our copy came from: another tab or device saved it. Nothing may get
// lost, so messages only that version has are kept, as a chat of their own if both sides went on.
async function settleConflict(chat) {
  let theirs;
  try { theirs = await readChat(chat.id); } // also takes over its version, so the next save goes through
  catch (e) { if (e.status !== 404) throw e; versions.delete(chat.id); return; } // deleted there, still in use here
  const a = chat.messages, b = Array.isArray(theirs.messages) ? theirs.messages : [];
  const same = n => { for (let i = 0; i < n; i++) if (a[i]?.id !== b[i]?.id) return false; return true; };
  if (b.length <= a.length && same(b.length)) return; // ours has it all
  if (!S.streams.has(chat.id) && same(a.length)) { // ours only lags behind
    settleToolCalls(b); chat.messages = b;
    if (S.chat === chat) renderAll();
    return;
  }
  const copy = { ...theirs, id: uid(), title: (theirs.title || 'Chat') + ' (other copy)', pinned: false };
  await api('/chats/' + copy.id, { method: 'PUT', body: cleanForSave(copy) });
  upsertMeta(copy);
  toast('This chat was also changed in another window. That version was kept as a separate chat.');
}

// Other tabs of this browser say what they saved or deleted, so an old copy isn't shown or continued.
const tabs = typeof BroadcastChannel === 'function' ? new BroadcastChannel('guanaco-chats') : null;
let listTimer = 0;
if (tabs) tabs.onmessage = e => {
  const { saved, gone, v } = e.data || {};
  if (gone) {
    S.streams.get(gone)?.abort();
    deleted.add(gone); forgetChat(gone);
    return;
  }
  if (!saved || versions.get(saved) === v) return;
  clearTimeout(listTimer); listTimer = setTimeout(loadChats, 400);
  if (isBusy(saved)) return;
  S.cache.delete(saved); versions.delete(saved);
  if (S.chat?.id === saved && !document.querySelector('#messages .edit-box')) reopenChat(saved);
};
