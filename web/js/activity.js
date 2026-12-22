// What the model did on the way to an answer: its thinking and the tools it used.
// A turn can be several messages (think, use a tool, think again, answer). Everything between two
// pieces of text is shown as one line, "Thought for 8s, used the Guanaco sandbox twice", that opens into
// the steps. Only a tool call that needs an OK is always in view.
import { splitThink, renderMarkdown } from './markdown.js';
import { S } from './state.js';
import { callIcon, callNow, callTitle, isWaiting, toolCard, toolStep } from './tools.js';
import { $, ic } from './util.js';

// Thinking arrives in its own field, or inside <think> tags in the text.
export function parts(m) {
  const st = splitThink(m.content || ''), own = m.thinking || '';
  if (!st) return { thinking: own, content: m.content || '', open: false };
  return { thinking: (own ? own + '\n' : '') + st.thinking, content: st.content, open: st.open };
}

const calls = m => Array.isArray(m?.toolCalls) ? m.toolCalls : [];
const isReply = m => m?.role === 'assistant' && !m.cols;

// The messages of one turn: each but the last used tools and was continued by the next.
function runOf(m) {
  const all = S.chat?.messages || [], i = all.indexOf(m);
  if (i < 0) return [m];
  let a = i, b = i;
  while (isReply(all[a - 1]) && calls(all[a - 1]).length) a--;
  while (calls(all[b]).length && isReply(all[b + 1])) b++;
  return all.slice(a, b + 1);
}

// A group belongs to the message it starts in: above its text ('think') or below it ('tools').
function groupsOf(run) {
  const groups = []; let cur = null;
  const add = (m, slot, item) => { if (!cur) groups.push(cur = { owner: m, slot, items: [], tail: null }); cur.items.push(item); };
  for (const m of run) {
    const p = parts(m);
    if (m.sources?.length || m.docs?.length || m.docsNote) cur = null; // shown above the thinking
    if (p.thinking) add(m, 'think', { m, text: p.thinking, live: !!m._streaming && (p.open || !p.content) });
    else if (cur && m._streaming && !p.content) cur.tail = m; // nothing from it yet
    if (p.content.trim()) cur = null;
    for (const c of calls(m)) add(m, 'tools', { m, c });
    if (m.error) cur = null;
  }
  if (cur && run.at(-1)._more) cur.tail = run.at(-1); // its tools have run, the next message is about to start
  return groups;
}

const duration = ms => { const s = Math.max(1, Math.round(ms / 1000)); return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${s % 60}s`; };
const times = n => n === 1 ? '' : n === 2 ? ' twice' : ` ${n} times`;

function summary(g) {
  const bits = [], used = new Map();
  const thought = g.items.filter(i => !i.c), ms = thought.reduce((n, i) => n + (i.m.thinkMs || 0), 0);
  if (thought.length) bits.push(ms ? `thought for ${duration(ms)}` : 'thought about it');
  let failed = 0, skipped = 0;
  for (const { c } of g.items) {
    if (!c) continue;
    if (c.status === 'pending' && S.streams.has(S.chat?.id)) continue; // not yet
    if (c.status === 'denied' || c.status === 'pending') { skipped++; continue; }
    if (c.status === 'error') failed++;
    const t = callTitle(c);
    used.set(t, (used.get(t) || 0) + 1);
  }
  for (const [t, n] of used) bits.push(`used ${t}${times(n)}`);
  if (failed) bits.push(`${failed} failed`);
  if (skipped) bits.push(`${skipped} not run`);
  const s = bits.join(', ');
  return s.charAt(0).toUpperCase() + s.slice(1);
}

// What is going on in a group right now, or '' when it is finished.
function doing(g) {
  if (g.items.some(i => i.c && isWaiting(i.m, i.c))) return ''; // its card says so
  const run = g.items.find(i => i.c?.status === 'running');
  if (run) return callNow(run.c) + '…';
  const t = g.items.find(i => i.live);
  if (t) { const ms = t.m._thinkStart ? Date.now() - t.m._thinkStart : 0; return ms > 3000 ? `Thinking… ${duration(ms)}` : 'Thinking…'; }
  if (g.tail) return g.tail.status || (g.tail._streaming ? 'Thinking…' : 'Working…');
  return g.items.some(i => i.c?.status === 'pending') && S.streams.has(S.chat?.id) ? 'Working…' : '';
}

const openKey = slot => '_open_' + slot;
export function toggleActivity(m, btn) {
  const box = btn.closest('.act');
  m[openKey(box.dataset.slot)] = !box.classList.contains('open');
}

function renderGroup(box, g) {
  if (!box.firstChild) box.innerHTML = `<div class="act" data-slot="${g.slot}"><button type="button" class="act-head" data-act="activity"><span class="lbl"></span><span class="chev">${ic('chevr')}</span></button><div class="act-body"></div><div class="act-ask"></div></div>`;
  const el = box.firstChild, now = doing(g), open = g.owner[openKey(g.slot)] ?? (!!now && S.settings.expandThinking);
  el.classList.toggle('open', open);
  $('.act-head', el).setAttribute('aria-expanded', open);
  const lbl = $('.lbl', el), text = now || summary(g);
  $('.act-head', el).classList.toggle('hidden', !text); // nothing but a question so far
  if (lbl.textContent !== text || lbl.classList.contains('shimmer') !== !!now) { lbl.textContent = text; lbl.classList.toggle('shimmer', !!now); }

  // Only changed steps are redrawn, so one the user opened stays open while others arrive.
  const body = $('.act-body', el), shown = open ? g.items.filter(i => !i.c || !isWaiting(i.m, i.c)) : [];
  const keep = new Set();
  shown.forEach((it, n) => {
    const key = it.m.id + '|' + (it.c ? it.c.id : 'think');
    keep.add(key);
    let row = [...body.children].find(r => r._key === key);
    if (!row) {
      row = document.createElement('div'); row._key = key; row.className = 'act-item' + (it.c ? '' : ' thought');
      row.innerHTML = `<span class="act-ic">${ic(it.c ? callIcon(it.c) : 'bulb')}</span><div class="act-main"></div>`;
    }
    if (body.children[n] !== row) body.insertBefore(row, body.children[n] || null);
    const main = $('.act-main', row), sig = it.c ? it.c.status + (it.c.result?.length || 0) + S.streams.has(S.chat?.id) : it.text.length + (it.live ? 'l' : '');
    if (row._sig === sig) return;
    row._sig = sig;
    if (it.c) { const was = $('details', main)?.open; main.innerHTML = toolStep(it.m, it.c); const d = $('details', main); if (d && was) d.open = true; return; }
    const stick = main.scrollHeight - main.scrollTop - main.clientHeight < 30;
    main.classList.toggle('live', it.live);
    if (it.live) { main.textContent = it.text; if (stick) main.scrollTop = main.scrollHeight; } else renderMarkdown(main, it.text);
  });
  for (const r of [...body.children]) if (!keep.has(r._key)) r.remove();

  const ask = $('.act-ask', el), asking = g.items.filter(i => i.c && isWaiting(i.m, i.c)), sig = asking.map(i => i.m.id + i.c.id).join();
  if (ask.dataset.k !== sig) { ask.dataset.k = sig; ask.innerHTML = asking.map(i => toolCard(i.m, i.c)).join(''); }
}

// Draws the groups of m's turn into the messages they belong to, and hides the messages that then
// have nothing of their own. Returns whether a group already says what m is doing.
export function renderActivity(el, m, host) {
  const run = host ? [m] : runOf(m), groups = groupsOf(run);
  run.forEach((x, n) => {
    const e = x === m ? el : $(`#messages .msg[data-id="${CSS.escape(x.id)}"]`);
    if (!e?._p) return;
    let own = false;
    for (const slot of ['think', 'tools']) {
      const g = groups.find(y => y.owner === x && y.slot === slot);
      if (g) { own = true; renderGroup(e._p[slot], g); } else if (e._p[slot].firstChild) e._p[slot].innerHTML = '';
    }
    if (host) return;
    const busy = S.streams.has(S.chat?.id) && S.chat.messages.at(-1) === x, mid = n < run.length - 1 || !!x._more;
    const empty = !own && !x.fork && !x.error && !x.sources?.length && !x.docs?.length && !x.docsNote && !x.toolLimit && !x.interrupted && !parts(x).content.trim();
    const told = groups.some(g => g.tail === x || g.items.some(i => i.m === x));
    e.classList.toggle('cont', n > 0);
    e.classList.toggle('mid', mid || busy); // the buttons come with the end of the turn
    e.classList.toggle('quiet', empty && (mid || (busy && told)));
  });
  return groups.some(g => g.tail === m);
}
