// Side-by-side model comparison
import { parts, renderActivity } from './activity.js';
import { forkNav, saveChat } from './chats.js';
import { audioCard, fileCard } from './composer.js';
import { queueContextMeter } from './context-meter.js';
import { artifactsChanged } from './artifacts.js';
import { renderMarkdown } from './markdown.js';
import { capKey } from './models.js';
import { isLocal, provName } from './provider-settings.js';
import { isNearBottom, renderAssistantAudio, renderAssistantImages, scrollToBottom } from './render.js';
import { paramOf, S } from './state.js';
import { $, domainOf, esc, fav, fmtCtx, fmtK, ic, safeHref } from './util.js';
import { SPEAK_BTN } from './voice.js';
import { modelIcon } from './model-icons.js';

// ── side-by-side compare ──
// A compare reply is one message with m.cols = [colA, colB] (each a normal assistant object) and m.pick.
// The picked column is mirrored onto the message itself, so history, export and backups just see one answer.
export function syncPick(m) {
  const c = m.cols[m.pick] || m.cols[0];
  m.content = c.content || ''; m.provider = c.provider; m.model = c.model;
  for (const k of ['thinking', 'thinkMs', 'stats', 'error', 'stopped', 'sources', 'searchQuery', 'images', 'audio', 'attachments', 'imageGen', 'musicGen']) { if (c[k] !== undefined) m[k] = c[k]; else delete m[k]; }
}
export function buildCompare(el, m) {
  el.classList.add('cmp');
  el.innerHTML = `<div class="cmp-grid"></div><div class="msg-actions cmp-foot"><span class="fork-slot"></span><button class="icon-btn" data-act="regen" title="Run both models again">${ic('refresh')}</button><button class="icon-btn" data-act="branch" title="Branch into a new chat from here">${ic('branch')}</button></div>`;
  const grid = $('.cmp-grid', el);
  m.cols.forEach(c => {
    const ce = document.createElement('div');
    ce.className = 'cmp-col'; ce.dataset.id = c.id; ce._host = m;
    grid.appendChild(ce);
    renderAssistant(ce, c, m);
  });
  updateCmpFoot(el, m);
}
function updateCmpFoot(el, m) {
  const foot = $('.cmp-foot', el); if (!foot) return;
  foot.classList.toggle('hidden', m.cols.some(c => c._streaming));
  $('.fork-slot', foot).innerHTML = forkNav(m);
}
// Re-render a message after it changed (works for plain and compare messages).
export function refreshMsg(m) {
  const el = $(`#messages .msg[data-id="${CSS.escape(m.id)}"]`); if (!el) return;
  if (!m.cols) { renderAssistant(el, m); return; }
  m.cols.forEach(c => { const ce = $(`.cmp-col[data-id="${CSS.escape(c.id)}"]`, el); if (ce) renderAssistant(ce, c, m); });
  updateCmpFoot(el, m);
}
export function pickCol(chat, host, col) {
  if (S.streams.has(chat.id) || chat.messages.at(-1) !== host) return;
  host.pick = host.cols.indexOf(col);
  syncPick(host); refreshMsg(host); saveChat(chat, false);
}

export function renderUser(el, m) {
  const atts = m.attachments || [];
  let imgIdx = 0, audIdx = 0;
  const attHtml = atts.map(a => {
    if (a.kind === 'image') { const raw = m.images?.[imgIdx++], b64 = typeof raw === 'string' ? raw : (raw?.data || ''), mime = String(a.mime || raw?.mime || 'image/png').replace(/[^\w.+\/-]/g, ''); const src = `data:${mime};base64,${b64}`; return `<img class="att-img" src="${esc(src)}" alt="${esc(a.name)}">`; }
    if (a.kind === 'audio') { const raw = m.audio?.[audIdx++], b64 = typeof raw === 'string' ? raw : (raw?.data || ''), mime = String(a.mime || raw?.mime || (a.format === 'wav' ? 'audio/wav' : 'audio/mpeg')).replace(/[^\w.+\/-]/g, ''); const src = `data:${mime};base64,${b64}`; return audioCard(a, src); }
    return fileCard(a);
  }).join('');
  el.innerHTML = `<div class="user-col">${attHtml ? `<div class="att-row">${attHtml}</div>` : ''}
    ${m.content ? `<div class="bubble">${esc(m.content)}</div>` : ''}
    <div class="msg-actions">${forkNav(m)}<button class="icon-btn" data-act="copy" title="Copy">${ic('copy')}</button><button class="icon-btn" data-act="edit" title="Edit">${ic('edit')}</button></div></div>`;
}

function statsLine(m) {
  const s = m.stats, bits = [];
  const prov = m.provider || 'ollama', local = isLocal(prov, m.model);
  if (m.model) bits.push(m.model);
  if (prov !== 'ollama') bits.push(provName(prov));
  if (s?.eval_count) bits.push(`${s.eval_count} tok`);
  if (s?.tps) bits.push(`${s.tps.toFixed(1)} tok/s`);
  if (s?.image_size) bits.push(String(s.image_size).replace('x', '×'));
  if (s?.image_steps) bits.push(`${s.image_steps} steps`);
  if (s?.image_count && s?.total_ms) bits.push(`${(s.total_ms / 1000).toFixed(1)}s`);
  if (s?.music_duration) bits.push(`${s.music_duration}s`);
  if (s?.music_steps) bits.push(`${s.music_steps} steps`);
  if (s?.audio_count && s?.total_ms) bits.push(`${(s.total_ms / 1000).toFixed(1)}s`);
  if (s && (s.prompt_eval_count || s.eval_count)) {
    if (prov === 'ollama') {
      const used = (s.prompt_eval_count || 0) + (s.eval_count || 0), max = s.num_ctx || Number(paramOf(S.chat, 'num_ctx')) || S.caps[capKey(prov, m.model)]?.ctx;
      bits.push(`ctx ${fmtK(used)}${max ? '/' + fmtCtx(max) : ''}`);
    } else if (s.ctx_max) { // llama.cpp reports the context size it runs the model with
      bits.push(`ctx ${fmtK((s.prompt_eval_count || 0) + (s.eval_count || 0))}/${fmtCtx(s.ctx_max)}`);
    } else if (s.prompt_eval_count) bits.push(`${fmtK(s.prompt_eval_count)} in`);
  }
  const first = s?.ttft_ms || (!local && s?.load_ms); // older replies only have it for cloud models
  if (first) bits.push(`${(first / 1000).toFixed(first < 1000 ? 2 : 1)}s to first token`);
  if (m.stopped) bits.push('stopped');
  if (s?.done_reason === 'length') bits.push('hit token limit');
  return bits.join(' · ');
}

// Why a reply that looks finished is not.
function noteOf(m) {
  if (m._streaming || m.error) return '';
  if (m.stats?.done_reason === 'length') return 'This reply hit the token limit and may be incomplete.';
  if (m.stats?.done_reason === 'interrupted') return 'This reply is incomplete: the model server closed the connection early.';
  if (m.stats?.done_reason === 'unload') return 'This reply is incomplete: the model was unloaded before finishing.';
  if (m.interrupted) return 'This reply is incomplete: Guanaco was closed while it was being written.';
  if (m.toolLimit) return `Paused after ${m.toolLimit} rounds of tool use. Send “continue” to let it go on.`;
  return '';
}

function canContinue(m, host) {
  if (host || m._streaming || m.error || !S.chat || S.streams.has(S.chat.id) || S.chat.messages.at(-1) !== m) return false;
  const dr = m.stats?.done_reason;
  return dr === 'length' || dr === 'interrupted' || dr === 'unload' || !!m.interrupted || !!m.toolLimit;
}

function renderCompacted(el, m) {
  const c = m.compacted || {};
  const n = Number(c.count) || 0;
  const before = Number(c.beforeTokens) || 0;
  const after = Number(c.afterTokens) || 0;
  const max = Number(c.maxTokens) || 0;
  const open = !!m._compactOpen, showRaw = !!m._compactRaw;

  const bits = [];
  if (before > 0) {
    if (max > 0) {
      const bp = Math.min(100, Math.round(before / max * 100));
      const ap = Math.min(100, Math.round(after / max * 100));
      bits.push(`${bp}% → ${ap}% context`);
    } else {
      bits.push(`${fmtK(before)} → ${fmtK(after)} tokens`);
    }
    const saved = Math.max(0, before - after);
    if (saved > 0) bits.push(`${fmtK(saved)} tokens saved`);
  }
  const sub = n ? `${n} earlier ${n === 1 ? 'message' : 'messages'} summarized` : 'Earlier messages summarized';
  const meta = bits.length ? bits.join(' · ') : sub;

  el._p = null;
  el.innerHTML = `<div class="compact-row${open ? ' open' : ''}">
    <button type="button" class="compact-pill" data-act="compact-toggle" aria-expanded="${open}">
      <span class="compact-line"></span>
      <span class="compact-label">Compacted conversation</span>
      <span class="compact-line"></span>
    </button>
    <div class="compact-pop${open ? ' open' : ''}" role="dialog" aria-label="Compacted conversation details">
      <div class="compact-pop-title">Summarized earlier messages</div>
      <div class="compact-pop-meta">${esc(meta)}</div>
      ${bits.length && n ? `<div class="compact-pop-sub">${esc(sub)}</div>` : ''}
      ${m.content ? `<div class="compact-pop-actions"><button type="button" class="link-btn compact-raw-btn" data-act="compact-raw">${showRaw ? 'Hide summary' : 'View summary'}</button></div>` : ''}
      ${showRaw && m.content ? `<pre class="compact-raw-body">${esc(m.content)}</pre>` : ''}
    </div>
  </div>`;
  queueContextMeter();
}

export function renderAssistant(el, m, host) {
  if (m.compacted && !host) { renderCompacted(el, m); return; }
  const streaming = !!m._streaming;
  const { thinking, content, open } = parts(m), isThinking = streaming && (open || (thinking && !content));

  if (!el._p) {
    el.innerHTML = `${host ? '<div class="cmp-head"></div>' : '<div class="msg-head"></div>'}<div class="p-compact"></div><div class="p-src"></div><div class="p-docs"></div><div class="p-status"></div><div class="p-think"></div><div class="prose"></div><div class="p-images"></div><div class="p-audio"></div><div class="p-tools"></div><div class="p-err"></div>
      <div class="msg-actions"><span class="fork-slot"></span><button class="icon-btn" data-act="copy" title="Copy">${ic('copy')}</button>${SPEAK_BTN()}${host
        ? '<button class="btn sm pick" data-act="pick"></button>'
        : `${m.compacted ? '' : `<button class="icon-btn" data-act="regen" title="Regenerate with the selected model">${ic('refresh')}</button>`}<button class="icon-btn" data-act="branch" title="Branch into a new chat from here">${ic('branch')}</button>`}<span class="stats"></span></div>`;
    el._p = { head: $(host ? '.cmp-head' : '.msg-head', el), compact: $('.p-compact', el), fork: $('.fork-slot', el), pick: $('.pick', el), src: $('.p-src', el), docs: $('.p-docs', el), status: $('.p-status', el), think: $('.p-think', el), prose: $('.prose', el), images: $('.p-images', el), audio: $('.p-audio', el), tools: $('.p-tools', el), err: $('.p-err', el), actions: $('.msg-actions', el), stats: $('.stats', el) };
  }
  const p = el._p;
  if (m.compacted) {
    const n = Number(m.compacted.count) || 0;
    const label = n ? `Compacted context · ${n} earlier ${n === 1 ? 'message' : 'messages'} summarized` : 'Compacted context';
    if (p.compact.dataset.lbl !== label) {
      p.compact.dataset.lbl = label;
      p.compact.innerHTML = `<div class="compact-divider"><span>${esc(label)}</span></div>`;
    }
  } else if (p.compact.innerHTML) {
    p.compact.dataset.lbl = '';
    p.compact.innerHTML = '';
  }

  if (m.sources?.length) {
    if (!p.src.firstChild || p.src.dataset.n != m.sources.length) {
      p.src.dataset.n = m.sources.length;
      p.src.innerHTML = `<div class="sources${m._srcOpen ? ' open' : ''}"><button class="src-toggle" data-act="sources"><span class="favs">${m.sources.slice(0, 4).map(s => fav(s.url)).join('')}</span>${m.sources.length} sources${m.searchQuery ? ` · “${esc(m.searchQuery.length > 50 ? m.searchQuery.slice(0, 50) + '…' : m.searchQuery)}”` : ''}</button>
        <div class="src-list">${m.sources.map((s, i) => { const h = safeHref(s.url), inner = `<span class="dom">${fav(s.url)}${i + 1} · ${esc(domainOf(s.url))}</span><span class="ttl">${esc(s.title)}</span>`; return h ? `<a class="src-card" href="${esc(h)}" target="_blank" rel="noopener noreferrer">${inner}</a>` : `<span class="src-card">${inner}</span>`; }).join('')}</div></div>`;
    }
  } else p.src.innerHTML = '';

  const dk = (m.docs?.length || 0) + '|' + (m.docsNote || '');
  if (p.docs.dataset.k !== dk) {
    p.docs.dataset.k = dk;
    const names = [...new Set((m.docs || []).map(d => d.doc))];
    p.docs.innerHTML = (m.docs?.length ? `<div class="sources docs${m._docsOpen ? ' open' : ''}"><button class="src-toggle" data-act="docs"><span class="favs doc-ic">${ic('file')}</span>${m.docs.length} passage${m.docs.length === 1 ? '' : 's'} from ${esc(names.length > 2 ? names.length + ' documents' : names.join(', '))}</button>
        <div class="src-list">${m.docs.map((d, i) => `<div class="src-card"><span class="dom">D${i + 1} · ${esc(d.doc)} · ${Math.round((d.score || 0) * 100)}%</span><span class="ttl doc-ttl">${esc(d.text.length > 280 ? d.text.slice(0, 280) + '…' : d.text)}</span></div>`).join('')}</div></div>` : '')
      + (m.docsNote ? `<div class="docs-note">${ic('alert')}<span>${esc(m.docsNote)}</span></div>` : '');
  }

  const told = renderActivity(el, m, host); // thinking and tools
  p.status.innerHTML = told ? '' : m.status ? `<div class="meta-status"><span class="spinner"></span><span class="shimmer">${esc(m.status)}</span></div>`
    : (streaming && !content && !thinking ? `<div class="meta-status"><span class="spinner"></span>${m.provider && !isLocal(m.provider, m.model) ? `<span class="shimmer">Waiting for ${esc(provName(m.provider))}…</span>` : ''}</div>` : '');

  // Markdown parse + syntax highlighting is by far the most expensive work
  // here, and it used to run on every animation frame for the whole message,
  // which is O(n²) over a reply. Skip it when nothing changed, and while
  // streaming cap it to ~11 fps; the final frame always renders.
  const now = performance.now();
  const srcN = m.sources?.length || 0;
  if (content !== p._mdContent || srcN !== p._mdSrcN || streaming !== p._mdLive) {
    const wait = streaming ? 90 - (now - (p._mdAt ?? -90)) : 0;
    if (wait <= 0) {
      clearTimeout(p._mdTimer); p._mdTimer = 0;
      p._mdContent = content; p._mdSrcN = srcN; p._mdAt = now; p._mdLive = streaming;
      p.prose.querySelector('.cursor')?.remove();
      m._blocks = renderMarkdown(p.prose, content, { streaming, cards: true, sources: m.sources });
      if (m._blocks.length) artifactsChanged(m, host);
    } else if (!p._mdTimer) { // the model may pause here: show what is held back even if nothing follows
      const chat = S.chat;
      p._mdTimer = setTimeout(() => { p._mdTimer = 0; queueRender(chat, m); }, wait);
    }
  }
  // When the re-render above is skipped, the cursor from an earlier frame is
  // still there: drop it, so a frame never shows two and a finished reply none.
  p.prose.querySelector('.cursor')?.remove();
  if (streaming && content && !isThinking) {
    let last = p.prose.lastElementChild;
    while (last?.lastElementChild && /^(UL|OL|LI|BLOCKQUOTE)$/.test(last.tagName)) last = last.lastElementChild;
    if (last && /^(P|LI|H[1-6])$/.test(last.tagName)) last.insertAdjacentHTML('beforeend', '<span class="cursor"></span>');
  }

  renderAssistantImages(p.images, m);
  renderAssistantAudio(p.audio, m);

  p.err.innerHTML = m.error ? `<div class="err-box">${ic('alert')}<span>${esc(m.error)}</span></div>` : '';
  const note = noteOf(m);
  if (note) p.err.innerHTML = `<div class="note-box">${ic('alert')}<span>${esc(note)}</span>${canContinue(m, host) ? '<button class="btn sm note-act" data-act="continue">Continue</button>' : ''}</div>`;

  p.actions.classList.toggle('hidden', streaming);
  if (!streaming) p.stats.textContent = statsLine(m);
  if (!host) {
    p.fork.innerHTML = forkNav(m);
    if (m.model) {
      const key = `${m.provider || 'ollama'}|${m.model}`;
      if (p.head.dataset.k !== key) {
        p.head.dataset.k = key;
        p.head.innerHTML = `${modelIcon(m.model)}<span class="msg-model">${esc(m.model)}</span>${m.provider && !isLocal(m.provider, m.model) ? `<span class="msg-prov">${esc(provName(m.provider))}</span>` : ''}`;
      }
      p.head.classList.remove('hidden');
    } else {
      p.head.classList.add('hidden');
    }
  }
  if (host) {
    const picked = host.cols[host.pick] === m;
    p.head.innerHTML = `${m.model ? modelIcon(m.model) : ''}<span class="cmp-model">${esc(m.model || '')}</span><span class="cmp-prov">${esc(provName(m.provider))}${isLocal(m.provider, m.model) ? '' : ' · cloud'}</span>${picked ? `<span class="cmp-badge">${ic('check')}Using this</span>` : ''}`;
    el.classList.toggle('picked', picked);
    const canPick = !streaming && S.chat?.messages.at(-1) === host && !S.streams.has(S.chat.id);
    p.pick.classList.toggle('hidden', !canPick || picked);
    p.pick.textContent = 'Use this answer';
  }
  queueContextMeter();
}

let renderQueued = new Set();
export function queueRender(chat, m) {
  if (S.chat !== chat) return;
  if (renderQueued.has(m.id)) return;
  renderQueued.add(m.id);
  requestAnimationFrame(() => {
    renderQueued.delete(m.id);
    if (S.chat !== chat) return;
    const el = $(`#messages [data-id="${CSS.escape(m.id)}"]`);
    if (el) { const near = isNearBottom(); renderAssistant(el, m, el._host); if (near) scrollToBottom(); }
  });
}
