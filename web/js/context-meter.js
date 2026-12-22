// The ring next to the model picker: how full the model's context window is
import { capKey, curProv, currentModel } from './models.js';
import { provById } from './provider-settings.js';
import { isNearBottom, scrollToBottom } from './render.js';
import { ctxSetting, setParam } from './settings-ui.js';
import { S, systemOf } from './state.js';
import { $, esc, fmtCtx, fmtK } from './util.js';

// llama.cpp runs a model with the context it was started with, and says so after each reply.
const running = new Map(); // provider|model -> context size, as last reported
export function noteContextSize(m) { if (m.stats?.ctx_max) running.set(capKey(m.provider, m.model), m.stats.ctx_max); }

// About four characters make a token; exact numbers replace this as soon as the model reports them.
const len = v => typeof v === 'string' ? v.length : v == null ? 0 : JSON.stringify(v).length;
function guess(m) {
  let n = len(m.content) + len(m.thinking);
  for (const a of m.attachments || []) n += a.kind === 'folder' ? (a.files || []).reduce((s, f) => s + len(f.text), 0) : len(a.text);
  return Math.ceil((n + results(m)) / 4) + (m.images?.length || 0) * 300 + (m.audio?.length || 0) * 500;
}
const results = m => (m?.toolCalls || []).reduce((s, c) => s + len(c.result), 0);

export function contextUse(chat) {
  const allMsgs = chat?.messages || [], prov = curProv(), model = currentModel(), key = capKey(prov, model);
  const compactIdx = allMsgs.findLastIndex(m => m?.compacted);
  const msgs = compactIdx >= 0 ? allMsgs.slice(compactIdx) : allMsgs;
  const compactedAt = compactIdx >= 0 ? Number(msgs[0].compacted?.at || msgs[0].created || 0) : 0;
  const pick = m => m?.cols?.[m.pick] || m;
  const tokens = m => {
    const t = pick(m);
    if (!t?.stats?.prompt_eval_count) return 0;
    // Messages preserved from before /compact carry pre-compaction prompt_eval_count.
    if (compactedAt && (Number(t.created || m.created) || 0) <= compactedAt) return 0;
    return t.stats.prompt_eval_count + (t.stats.eval_count || 0);
  };
  const k = msgs.findLastIndex(m => tokens(m) > 0);
  const anchor = k >= 0 ? pick(msgs[k]) : null;
  // The last count covers everything up to that reply, but not the tool results that followed it.
  let used = k < 0 ? Math.ceil(len(systemOf(chat, prov, model)) / 4) : tokens(msgs[k]) + Math.ceil(results(anchor) / 4);
  const later = msgs.slice(k + 1);
  for (const m of later) used += guess(pick(m));
  const about = k < 0 || later.length > 0 || results(anchor) > 0 || anchor.model !== model;

  const trained = Number(S.caps[key]?.ctx) || 0, kind = provById(prov)?.kind;
  let max = trained;
  if (kind === 'llamacpp') {
    const m = allMsgs.findLast(x => { const t = pick(x); return t?.stats?.ctx_max && t.model === model; });
    max = running.get(key) || pick(m)?.stats?.ctx_max || 0; // not what it was trained for
  } else if (kind === 'ollama' || prov === 'ollama') { const set = ctxSetting(chat); max = set && trained ? Math.min(set, trained) : set || trained; }
  return { used, max, about };
}

// Called on every redraw, so it waits a moment and then looks once.
let timer = 0;
export function queueContextMeter() { timer ||= setTimeout(() => { timer = 0; updateContextMeter(); }, 250); }
// Before a message is sent: does it still fit, with what is attached and typed? Servers don't complain
// when it doesn't, they silently drop the start of the chat or of the file.
const ROOM = 600; // for at least a short answer
const SIZES = [8192, 16384, 32768, 65536, 131072, 262144];
function updateWarning() {
  const el = $('#ctxWarn'), model = currentModel(), next = guess({ content: $('#input').value, attachments: S.pending.filter(a => a.kind !== 'image' && a.kind !== 'audio'), images: S.pending.filter(a => a.kind === 'image'), audio: S.pending.filter(a => a.kind === 'audio') });
  const busy = S.chat && S.streams.has(S.chat.id);
  const { used, max } = model && !busy ? contextUse(S.chat || S.draft) : { used: 0, max: 0 }, need = used + next + ROOM;
  const over = max > 0 && need > max, near = max > 0 && !over && used > max * .85;
  const end = isNearBottom(), was = el.classList.contains('hidden');
  el.classList.toggle('hidden', !over && !near);
  if (end && was !== (!over && !near)) scrollToBottom(true); // it takes its room from the messages
  if (!over && !near) return;
  const trained = Number(S.caps[capKey(curProv(), model)]?.ctx) || 0, ollama = provById(curProv())?.kind === 'ollama' || curProv() === 'ollama';
  const bigger = ollama ? SIZES.find(n => n > max && n >= need * 1.2 && n <= trained) || (trained > max ? trained : 0) : 0;
  el.classList.toggle('over', over);
  $('.txt', el).textContent = over ? `This needs about ${fmtK(need - ROOM)} tokens, but the context window is ${fmtCtx(max)}. The model would not see all of it. Send /compact to compact this chat in place.`
    : `This chat fills ${Math.round(used / max * 100)}% of the context window (${fmtCtx(max)}). Send /compact to summarize older turns in place.`;
  const b = $('#ctxGrowBtn', el); b.classList.toggle('hidden', !bigger);
  if (bigger) { b.textContent = `Use ${fmtCtx(bigger)}`; b.title = 'For this chat only. A larger window needs more memory and can be slower.'; b.onclick = () => setParam('num_ctx', bigger); }
}

export function updateContextMeter() {
  if (timer) { clearTimeout(timer); timer = 0; }
  updateWarning();
  const b = $('#ctxBtn'); if (!b) return;
  const on = !!S.chat?.messages.length && !!currentModel();
  b.parentElement.classList.toggle('hidden', !on);
  if (!on) return;
  const { used, max, about } = contextUse(S.chat), part = max ? Math.min(1, used / max) : 0, pct = Math.round(part * 100);
  const level = part >= .9 ? 'full' : part >= .75 ? 'high' : '';
  b.className = 'ctx-btn ' + level;
  $('.ring-on', b).style.strokeDasharray = `${(part * 100).toFixed(1)} 100`;
  const short = max ? pct + '%' : fmtK(used);
  $('.ctx-n', b).textContent = short;
  const text = `${about ? 'About ' : ''}${fmtK(used)}${max ? ` of ${fmtCtx(max)}` : ''} tokens`;
  b.title = `Context: ${text}`; b.setAttribute('aria-label', `Context: ${text}${max ? `, ${pct}% full` : ''}`);
  $('#ctxMenu').innerHTML = `<div class="ctx-top"><b>Context</b><span>${max ? pct + '% full' : ''}</span></div>
    ${max ? `<div class="ctx-bar ${level}"><i style="width:${pct}%"></i></div>` : ''}
    <div class="ctx-txt">${esc(text)}</div>
    <div class="ctx-note">${level ? 'Nearly full. The model may soon fail to answer or forget the start of this chat. Send /compact to summarize older turns in place.'
      : max ? 'How much of this chat the model can keep in mind: your messages, files, tool results and its replies. Send /compact to summarize older turns in place.'
        : 'The limit of this model shows up after its first reply, if its server reports one.'}</div>`;
}

export function bindContextMeter() {
  $('#ctxBtn').onclick = e => {
    e.stopPropagation();
    for (const id of ['#plusMenu', '#modelMenu', '#exportMenu']) $(id)?.classList.add('hidden');
    updateContextMeter(); $('#ctxMenu').classList.toggle('hidden');
  };
  document.addEventListener('click', e => { if (!e.target.closest('#ctxMenu, #ctxBtn')) $('#ctxMenu').classList.add('hidden'); }, true); // also when the click opens another menu
}
