// The side panel: live previews of code from a reply, and its console, errors and source
import { bundleHtml } from './artifact-kinds.js';
import { foldCard, highlightInto } from './markdown.js';
import { submitText } from './send.js';
import { isNativeDesktop, nativeSaveText } from './native.js';
import { S, setSetting } from './state.js';
import { openTools, runInSandbox, sandboxServer } from './tools.js';
import { $, $$, copyText, esc, ic, toast } from './util.js';

// A message's code blocks are kept on it as m._blocks (see renderMarkdown). The panel shows one of them:
// P = { chat, m, idx, tab: 'view' | 'code', ranKey, run, logs, problem, auto, shown }
let P = null, runSeq = 0;
const block = () => P?.m._blocks?.[P.idx];
// The room left for chat and panel. With too little for both, the panel covers the window.
const room = () => innerWidth - ($('#app').classList.contains('collapsed') || innerWidth <= 820 ? 0 : $('#sidebar').offsetWidth);
const wide = () => room() >= 800;

// Code that runs in the preview, with a page's separate css and js blocks put into it.
function bundle(m, idx) {
  const b = m._blocks[idx];
  if (b.d.kind !== 'html') return b.code;
  const of = lang => m._blocks.filter(x => x.d.lang === lang && !x.open).map(x => x.code);
  return bundleHtml(b.code, of('css'), of('javascript'));
}

// ───────────────────────── opening and closing ─────────────────────────
export function openArtifact(m, idx, { auto = false, tab = '' } = {}) {
  const b = m._blocks?.[idx]; if (!b) return;
  const same = P && P.m === m && P.idx === idx;
  if (!same) { stopRun(); P = { chat: S.chat, m, idx, tab: 'view', ranKey: null, run: 0, logs: [], problem: null, shown: null }; }
  P.auto = auto;
  P.tab = tab || (b.d.kind || (b.d.run && same) ? 'view' : 'code');
  $('#artPanel').classList.remove('hidden'); $('#artResize').classList.remove('hidden');
  document.documentElement.classList.add('art-on');
  setWidth(S.settings.artWidth, false);
  render();
}
export function closeArtifact(byUser = false) {
  if (!P) return;
  if (byUser) P.m._artClosed = true; // don't open by itself again for this reply
  stopRun(); P = null;
  $('#artPanel').classList.add('hidden'); $('#artResize').classList.add('hidden');
  document.documentElement.classList.remove('art-on');
  markCards();
}
export const panelOpen = () => !!P;

// The open chat changed or was redrawn: the panel only stays for a message that is still in it.
export function checkPanel() {
  if (!P) return;
  const there = S.chat === P.chat && S.chat?.messages.some(m => m === P.m || m.cols?.includes(P.m));
  if (there) markCards(); else closeArtifact();
}

// Called after a message was drawn. A reply that is being written (_fresh, until its turn is over) opens its
// preview by itself.
export function artifactsChanged(m, host) {
  const bs = m._blocks; if (!bs) return;
  if (m._fresh && !host && S.settings.artifactsAuto && wide() && !m._artClosed) {
    const i = bs.findLastIndex(b => b.d.kind);
    if (i >= 0 && !m._artSeen?.has(i) && (!P || P.auto || P.m !== m)) { (m._artSeen ??= new Set()).add(i); openArtifact(m, i, { auto: true }); return; }
  }
  if (P?.m === m) render();
}

const markCards = () => $$('#messages .art').forEach(c => c.classList.toggle('on', !!P && c._block === block()));

// ───────────────────────── drawing ─────────────────────────
function render() {
  const b = block(); if (!b) { closeArtifact(); return; }
  const d = b.d, busy = b.open, viewable = !!d.kind || d.run;
  $('#artTitle').textContent = d.title; $('#artTitle').title = d.title;
  $('#artSub').textContent = busy ? `Writing… ${d.lines} lines` : `${d.label} · ${d.lines} line${d.lines === 1 ? '' : 's'}`;
  const tab = busy || !viewable ? 'code' : P.tab; // half a page is not worth showing: the code is, while it is written
  $('#artTabs').classList.toggle('hidden', !viewable);
  for (const t of $$('#artTabs button')) { const on = t.dataset.v === tab; t.classList.toggle('on', on); t.setAttribute('aria-selected', on); t.disabled = busy && t.dataset.v === 'view'; if (t.dataset.v === 'view') t.textContent = d.kind ? 'Preview' : 'Output'; }
  $('#artRun').classList.toggle('hidden', !viewable); $('#artRun').disabled = busy;
  $('#artRun').title = d.kind ? 'Run again' : 'Run in the Guanaco sandbox';
  $('#artView').classList.toggle('hidden', tab !== 'view'); $('#artCode').classList.toggle('hidden', tab !== 'code');
  if (tab === 'code') drawCode(b);
  if (tab === 'view' && d.kind) {
    // A page whose css and js come in later blocks is run when the reply is complete.
    const waits = d.kind === 'html' && P.m._streaming && !/<\/html\s*>/i.test(b.code);
    const key = waits ? null : bundle(P.m, P.idx);
    if (!waits && key !== P.ranKey && !(P.m._streaming && P.ranKey !== null)) preview(key);
    else if (waits && P.ranKey === null) note('The preview starts when the reply is complete.');
  }
  if (tab === 'view' && !d.kind && !P.run && !P.output) offerRun(d);
  drawProblem(); drawLogs(); markCards();
}
function drawCode(b) {
  if (P.shown === b.code + b.open) return;
  const box = $('#artCode'), stick = b.open && box.scrollHeight - box.scrollTop - box.clientHeight < 60;
  P.shown = b.code + b.open;
  highlightInto($('code', box), b.code, b.d.lang, b.open);
  if (stick) box.scrollTop = box.scrollHeight;
}
const note = text => { $('#artView').innerHTML = `<div class="art-note"><p>${esc(text)}</p></div>`; };

function drawProblem() {
  const el = $('#artProblem'), p = P.problem;
  el.classList.toggle('hidden', !p); if (!p) return;
  $('.txt', el).textContent = p.message + (p.line && block()?.d.kind !== 'react' ? ` (line ${p.line})` : '');
  $('#artFix').classList.toggle('hidden', !!p.hung);
  $('#artHalt').classList.toggle('hidden', !p.hung);
}
function drawLogs() {
  const el = $('#artLogs'), n = P.logs.length;
  el.classList.toggle('hidden', !n || block()?.open); if (!n) return;
  $('summary span', el).textContent = `Console (${n})`;
  $('pre', el).innerHTML = P.logs.map(l => `<div class="lg ${l.level}">${esc(l.text)}</div>`).join('');
}
let logTimer = 0;
const logsSoon = () => { logTimer ||= setTimeout(() => { logTimer = 0; if (P) { drawLogs(); const pre = $('#artLogs pre'); pre.scrollTop = pre.scrollHeight; } }, 100); };

// ───────────────────────── running in the preview frame ─────────────────────────
// The frame is served under this machine's other loopback name, so the browser gives it a process of its
// own (cmd/guanaco/preview.go). Other devices only know one address and use that.
function frameUrl() {
  const u = new URL('/sandbox/frame.html', location.href);
  if (!S.lan && !ownName) u.hostname = u.hostname === '127.0.0.1' ? 'localhost' : '127.0.0.1';
  return u.href;
}
// The frame comes from our own name instead when the other one doesn't answer: some ad blockers forbid it, and
// after an endless loop the process of that name may still be busy. The policy of the page keeps it apart
// from the app either way.
let ownName = false;
let frame = null, pulse = 0;
function stopRun() {
  clearInterval(pulse); if (frame && P?.problem?.hung) ownName = !ownName;
  frame?.remove(); frame = null;
  if (P) { P.ctl?.abort(); P.ctl = null; P.run = 0; }
}
function preview(code) {
  stopRun();
  const run = P.run = ++runSeq, d = block().d;
  Object.assign(P, { ranKey: code, logs: [], problem: null, output: null });
  $('#artView').innerHTML = '';
  frame = document.createElement('iframe');
  frame.title = 'Preview of ' + d.title; frame.setAttribute('sandbox', 'allow-scripts allow-forms'); frame.referrerPolicy = 'no-referrer';
  frame.allow = "camera 'none'; microphone 'none'; geolocation 'none'; clipboard-read 'none'";
  frame.src = frameUrl();
  const first = frame;
  if (!S.lan) setTimeout(() => { if (frame === first && !first._ready) { ownName = !ownName; first.src = frameUrl(); } }, 2500);
  frame._job = { type: 'run', run, kind: d.kind, code, dark: getComputedStyle(document.documentElement).colorScheme === 'dark' };
  $('#artView').append(frame);
  // An endless loop keeps the frame from answering.
  let sent = 0, heard = 0;
  const f = frame; f._pong = n => { heard = n; if (P?.problem?.hung) { P.problem = null; drawProblem(); } };
  pulse = setInterval(() => {
    if (!f._ready || document.hidden) { heard = sent; return; }
    if (sent - heard >= 3 && !P.problem) { P.problem = { hung: true, message: 'The preview is not responding. It may be stuck in an endless loop.' }; drawProblem(); }
    f.contentWindow?.postMessage({ type: 'ping', n: ++sent }, '*');
  }, 2000);
}
addEventListener('message', e => {
  if (!frame || e.source !== frame.contentWindow || !P) return;
  const m = e.data; if (!m || typeof m !== 'object') return;
  if (m.g === 'ready') { if (!frame._ready) { frame._ready = true; frame.contentWindow.postMessage(frame._job, '*'); } return; }
  if (m.g === 'pong') { frame._pong(Number(m.n) || 0); return; }
  if (m.run !== P.run) return;
  if (m.g === 'log') { P.logs.push({ level: ['warn', 'error'].includes(m.level) ? m.level : 'log', text: String(m.text).slice(0, 4000) }); if (P.logs.length > 500) P.logs.shift(); logsSoon(); }
  else if (m.g === 'error') setProblem({ message: String(m.message).slice(0, 2000), stack: String(m.stack || '').slice(0, 4000), line: Number(m.line) || 0 });
  else if (m.g === 'blocked') setProblem({ message: `The preview has no network access, so this was blocked: ${String(m.what).slice(0, 300)}`, blocked: true });
});
// The first error is the cause more often than not. One about a blocked file explains the errors after it.
function setProblem(p) { if (P.problem && !P.problem.hung && !(p.blocked && !P.problem.blocked)) return; P.problem = p; drawProblem(); }

// ───────────────────────── running in the Guanaco sandbox ─────────────────────────
function offerRun(d) {
  const ready = !!sandboxServer();
  $('#artView').innerHTML = `<div class="art-note"><p>${ready ? `Run this ${esc(d.label)} code in the Guanaco sandbox. It has no network and only sees its own work folder.`
    : S.lan ? 'Running code is turned off while Guanaco is shared on the network.'
      : `Running ${esc(d.label)} needs the Guanaco sandbox, which uses WSL containers, Docker or Podman. Add it under Tools.`}</p>${ready ? '<button class="btn primary" data-go="run">Run</button>' : S.lan ? '' : '<button class="btn" data-go="tools">Open Tools</button>'}</div>`;
}
async function runCode() {
  const b = block(), me = P; if (!b) return;
  if (!sandboxServer()) { P.output = null; P.run = 0; offerRun(b.d); return; }
  stopRun();
  const ctl = me.ctl = new AbortController(), run = me.run = ++runSeq;
  me.problem = null; me.logs = []; me.output = null; drawProblem(); drawLogs();
  $('#artView').innerHTML = '<div class="art-note"><p><span class="spinner"></span> Running…</p><button class="btn" data-go="stop">Stop</button></div>';
  let r;
  try { r = await runInSandbox(b.d.lang, b.code, ctl.signal); }
  catch (e) { r = { out: e.name === 'AbortError' ? 'Stopped.' : 'Could not run it: ' + e.message }; }
  if (P !== me || me.run !== run) return;
  me.ctl = null; me.output = r.out || '(no output)';
  $('#artView').innerHTML = `<pre class="art-out">${esc(me.output)}</pre>`;
  if (r.failed) { me.problem = { message: 'The program ended with an error.', stack: me.output }; drawProblem(); }
}

// ───────────────────────── toolbar ─────────────────────────
function rerun() {
  const b = block(); if (!b || b.open) return;
  P.tab = 'view';
  if (b.d.kind) { P.ranKey = null; stopRun(); render(); if (P.ranKey === null) preview(bundle(P.m, P.idx)); } else { P.run = -1; render(); runCode(); }
}
async function download() {
  const b = block(); if (!b) return;
  const text = b.d.kind === 'html' ? bundle(P.m, P.idx) : b.code;
  const name = b.d.file || (b.d.title.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'code') + '.' + b.d.ext;
  if (isNativeDesktop()) {
    try {
      const saved = await nativeSaveText(name, text, [{ name: b.d.label || 'File', pattern: '*.' + b.d.ext }], 'Save code');
      if (!saved.cancelled) toast('Saved to ' + saved.path);
      return;
    } catch (e) { toast('Save failed: ' + e.message, true); return; }
  }
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain' })), a = Object.assign(document.createElement('a'), { href: url, download: name });
  document.body.append(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(url), 2000);
}
function fixWithAI() {
  const b = block(), p = P?.problem; if (!b || !p) return;
  if (S.streams.has(P.chat.id)) { toast('Wait for the reply to finish'); return; }
  const own = p.stack && !p.stack.includes(p.message) ? p.message + '\n' + p.stack : p.stack || p.message;
  const errs = P.logs.filter(l => l.level === 'error').slice(-5).map(l => l.text.slice(0, 600)).filter(t => !own.includes(t.slice(0, 80)));
  const trace = [own.slice(0, 3000) + (p.line ? `\n(line ${p.line})` : ''), ...errs].join('\n').replaceAll('```', "'''");
  const limits = !b.d.kind ? '' : b.d.kind === 'react' ? '\n\nThe preview has no network access, and only react and react-dom can be imported.' : b.d.kind === 'mermaid' ? '' : '\n\nThe preview has no network access: use no external scripts, styles, fonts or images.';
  if (submitText(`Running “${b.d.title}” gave this error:\n\n\`\`\`text\n${trace}\n\`\`\`${limits}\n\nFix it and give me the complete corrected code.`)) { if (wide()) P.auto = true; else closeArtifact(); } // when it covers the chat, show the chat
}

export function bindArtifacts() {
  $('#artClose').onclick = () => closeArtifact(true);
  $('#artRun').onclick = rerun;
  $('#artCopy').onclick = async () => { const b = block(); if (b && await copyText(b.code)) { $('#artCopy').innerHTML = ic('check'); setTimeout(() => $('#artCopy').innerHTML = ic('copy'), 1500); } };
  $('#artDownload').onclick = download;
  $('#artTabs').onclick = e => { const v = e.target.closest('button')?.dataset.v; if (v && P) { P.tab = v; P.auto = P.auto && v === 'view'; render(); } };
  $('#artFix').onclick = fixWithAI;
  $('#artHalt').onclick = () => { stopRun(); P.problem = null; drawProblem(); note('Stopped. Run it again with the button above.'); };
  $('#artDismiss').onclick = () => { if (P) { P.problem = P.problem?.hung ? P.problem : null; drawProblem(); } };
  $('#artView').onclick = e => {
    const go = e.target.closest('[data-go]')?.dataset.go;
    if (go === 'run') runCode(); else if (go === 'tools') openTools(); else if (go === 'stop') P?.ctl?.abort();
  };
  bindResize();
  addEventListener('resize', () => setWidth(S.settings.artWidth, false));
  setWidth(S.settings.artWidth, false);
}
// Clicks on a card in the messages.
export function cardClick(act, el, m) {
  const card = el.closest('.art'), idx = Number(card.dataset.idx);
  if (act === 'art-fold') { foldCard(card); return; }
  if (P && P.m === m && P.idx === idx) closeArtifact(true); else openArtifact(m, idx);
}

// The width is kept as a share of the window, so it suits another window size too.
function setWidth(share, save = true) {
  const s = Math.min(.7, Math.max(.25, Number(share) || .45));
  document.documentElement.classList.toggle('art-full', !wide());
  $('#artPanel').style.setProperty('--art-w', Math.max(320, Math.min(room() - 420, Math.round(innerWidth * s))) + 'px');
  $('#artResize').setAttribute('aria-valuenow', Math.round(s * 100));
  if (save) setSetting('artWidth', Math.round(s * 1000) / 1000);
}
function bindResize() {
  const h = $('#artResize');
  h.onpointerdown = e => {
    e.preventDefault(); h.setPointerCapture(e.pointerId); document.documentElement.classList.add('art-drag'); // the iframe would swallow the moves
    let s = 0;
    h.onpointermove = ev => { s = (innerWidth - ev.clientX) / innerWidth; setWidth(s, false); };
    h.onpointerup = h.onpointercancel = () => { h.onpointermove = h.onpointerup = h.onpointercancel = null; document.documentElement.classList.remove('art-drag'); if (s) setWidth(s); };
  };
  h.onkeydown = e => {
    const by = { ArrowLeft: .03, ArrowRight: -.03 }[e.key]; if (!by) return;
    e.preventDefault(); setWidth((Number(S.settings.artWidth) || .45) + by);
  };
}
