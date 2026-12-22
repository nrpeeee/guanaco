// MCP tools: servers, approval cards, running calls
import { saveChat } from './chats.js';
import { refreshMsg } from './compare.js';
import { curProv, currentModel } from './models.js';
import { isLocal, provById } from './provider-settings.js';
import { codeBlock } from './markdown.js';
import { scrollToBottom } from './render.js';
import { S, setSetting } from './state.js';
import { $, api, ask, esc, ic, toast } from './util.js';

// ───────────────────────── tools (MCP) ─────────────────────────
const TOOL_KINDS = ['ollama', 'llamacpp', 'openai-compatible'];
const toolsSupported = (prov, model) => { const p = provById(prov); return !!p && isLocal(prov, model) && TOOL_KINDS.includes(p.kind); };
export const toolsActive = (prov = curProv(), model = currentModel()) => S.settings.toolsOn && toolsSupported(prov, model) && S.mcp.servers.some(s => s.enabled);
const srvName = id => S.mcp.servers.find(s => s.id === id)?.name || id;
// "Always allow" grants are per tool AND tied to the server's current command line (its fingerprint),
// so reconfiguring a server revokes them. A server's own readOnlyHint is only a label, never a permission.
const waitKey = (msgId, cid) => `${msgId}|${cid}`;
const allowKey = (server, tool) => { const s = S.mcp.servers.find(x => x.id === server); return s ? `${server}|${s.fp}|${tool}` : ''; };
// One "always allow" covers all of the sandbox's tools but install_packages, the one that uses the network.
const isSandboxSafeTool = c => isSandbox(c.server) && c.tool !== 'install_packages';
const isAllowed = c => {
  if (!S.mcp.loaded) return false; // the fingerprints may be out of date: ask
  const al = S.settings.toolsAllow || [];
  const k = allowKey(c.server, c.tool);
  if (k && al.includes(k)) return true;
  if (isSandboxSafeTool(c)) { const wk = allowKey(c.server, '*'); if (wk && al.includes(wk)) return true; }
  return false;
};
function pruneAllow() {
  if (!S.mcp.loaded) return; // never judge grants against a list that failed to load
  const keep = (S.settings.toolsAllow || []).filter(k => { const [id, fp] = k.split('|'); return S.mcp.servers.some(s => s.id === id && s.fp === fp); });
  if (keep.length !== (S.settings.toolsAllow || []).length) setSetting('toolsAllow', keep);
}

export async function loadMcp() {
  try {
    const r = await api('/mcp');
    S.mcp.servers = r.servers || []; S.mcp.locked = !!r.locked; S.mcp.self = r.self || ''; S.mcp.loaded = true;
  } catch {
    S.mcp.loaded = false; // keep the servers known so far, so allowKey() and isSandbox() still work
  }
  updateToolsUI();
}
export function updateToolsUI() {
  const b = $('#toolsToggle'); if (!b) return;
  b.classList.toggle('hidden', !toolsSupported(curProv(), currentModel()) || S.mcp.locked);
  b.classList.toggle('on', toolsActive());
}

// The built-in sandbox (`guanaco mcp-sandbox`) is several tools to the model, but one thing to the
// user: its cards say in words what it does instead of showing tool names and raw arguments.
const isSandbox = id => S.mcp.servers.find(s => s.id === id)?.args?.[0] === 'mcp-sandbox';
const LANG_LABEL = { python: 'Python', py: 'Python', python3: 'Python', javascript: 'JavaScript', js: 'JavaScript', node: 'JavaScript', typescript: 'TypeScript', ts: 'TypeScript', bash: 'shell', sh: 'shell', shell: 'shell', c: 'C', cpp: 'C++', 'c++': 'C++', go: 'Go', rust: 'Rust', java: 'Java' };
const SANDBOX_TOOLS = { run_code: 'run code', run_command: 'run commands', write_file: 'write files', edit_file: 'edit files', delete_file: 'delete files', read_file: 'read files', list_files: 'list files', install_packages: 'install packages' };
// { what, body } of a sandbox call, or null when its arguments aren't as expected.
function sandboxView(c) {
  const a = c.args && typeof c.args === 'object' && !Array.isArray(c.args) ? c.args : {}, str = k => typeof a[k] === 'string';
  const part = (label, text, lang = '') => `<div class="tool-part">${esc(label)}</div>${codeBlock(text, lang)}`;
  const input = () => str('stdin') && a.stdin ? part('Input', a.stdin) : '';
  const file = String(a.path ?? ''), ext = /\.(\w{1,5})$/.exec(file)?.[1] || '';
  switch (c.tool) {
    case 'run_code': {
      if (!str('code')) return null;
      const l = String(a.language || '').trim().toLowerCase();
      return { what: `Run ${LANG_LABEL[l] || l} code`, body: codeBlock(a.code, l === 'node' ? 'javascript' : l) + input() };
    }
    case 'run_command': return str('command') ? { what: 'Run a command', body: codeBlock(a.command, 'bash') + input() } : null;
    case 'write_file': return file && str('content') ? { what: `Write ${file}`, body: codeBlock(a.content, ext) } : null;
    case 'edit_file': return file && str('old_text') && str('new_text') ? { what: `Edit ${file}`, body: part('Replace', a.old_text, ext) + part('With', a.new_text, ext) } : null;
    case 'delete_file': return file ? { what: `Delete ${file}`, body: '' } : null;
    case 'read_file': return file ? { what: `Read ${file}`, body: '' } : null;
    case 'list_files': return { what: file && file !== '.' ? `List the files in ${file}` : 'List its files', body: '' };
    case 'install_packages': {
      const p = [a.packages].flat().filter(x => typeof x === 'string').join(', ');
      const js = /^(node|js|javascript|ts|typescript|nodejs)/i.test(String(a.language || ''));
      return p ? { what: `Install ${p}`, body: `<div class="muted small tool-note">Downloads from ${js ? 'npm' : 'PyPI'} into the sandbox. Nothing is installed on your computer itself.</div>` } : null;
    }
  }
  return null;
}
// How a finished sandbox run went, and its output without the bookkeeping lines.
function sandboxResult(c) {
  let out = typeof c.result === 'string' ? c.result : '', bad = '';
  if (c.status === 'done' && /^run_/.test(c.tool)) { // it ran; say how the program itself ended
    if (/^(Timed out|Killed)/.test(out)) bad = out.startsWith('T') ? 'Timed out' : 'Killed';
    else if (!/^Exit code 0\b/.test(out)) bad = 'Ended with an error';
  }
  out = out.replace(/^Exit code 0 \([\d.]+ s\)\n/, '').replace(/^--- stdout ---\n/m, '').replace(/^--- stderr ---$/m, 'Errors and warnings:');
  return { out, bad };
}
const viewOf = c => isSandbox(c.server) ? sandboxView(c) : null;
export const isWaiting = (m, c) => S.mcp.waiters.has(waitKey(m.id, c.id));
export const callIcon = c => isSandbox(c.server) ? 'box' : 'zap';
// What a call used, for "Used … twice".
export const callTitle = c => isSandbox(c.server) ? 'the Guanaco sandbox' : c.server ? srvName(c.server) : c.tool;
const VERBS = { Run: ['Running', 'Ran'], Write: ['Writing', 'Wrote'], Edit: ['Editing', 'Edited'], Delete: ['Deleting', 'Deleted'], Read: ['Reading', 'Read'], List: ['Listing', 'Listed'], Install: ['Installing', 'Installed'] };
// The same call while it runs (form 0) and afterwards (form 1).
const inWords = (what, form) => what.replace(/^\w+/, v => VERBS[v]?.[form] || v);
export function callNow(c) {
  const v = viewOf(c);
  if (v) { const t = inWords(v.what, 0); return `Guanaco sandbox: ${t.charAt(0).toLowerCase() + t.slice(1)}`; }
  return `${isSandbox(c.server) ? 'Guanaco sandbox' : srvName(c.server)}: ${toolLabel(c.tool).toLowerCase()}`;
}

// "start_process" reads as "Start process".
const toolLabel = name => { const s = String(name || '').replace(/[_-]+/g, ' ').replace(/([a-z])([A-Z])/g, '$1 $2').trim().toLowerCase(); return s ? s[0].toUpperCase() + s.slice(1) : String(name); };
// One argument beside the code: "Timeout 10 s", "Shell powershell.exe".
function metaItem(k, v) {
  let key = k, val = typeof v === 'string' ? v : JSON.stringify(v);
  if (/_ms$/i.test(k) && typeof v === 'number') { key = k.slice(0, -3); val = v % 1000 ? `${v} ms` : `${v / 1000} s`; }
  return `<span><b>${esc(toolLabel(key))}</b> ${esc(val)}</span>`;
}
// The language of a command: the shell it names, else a Unix shell.
const shellLang = a => { const s = String(a.shell || a.interpreter || ''); return /pwsh|powershell/i.test(s) ? 'powershell' : /(^|\\|\/)cmd(\.exe)?$/i.test(s) ? 'dos' : 'bash'; };

// The arguments of a call to any other tool.
// Code-like arguments (run_code's "code", a shell "command") are shown as real, highlighted
// code with their line breaks, not as an escaped JSON string. Nothing is cut off: the box
// scrolls, so the part that matters can't hide past a cut-off before the user approves it.
function argsBody(c, waiting) {
  const a = c.args && typeof c.args === 'object' && !Array.isArray(c.args) ? c.args : null;
  // The "body" is the string argument that holds code or file text: a known key, else the longest
  // multi-line string. Its language comes from a language argument, or from the file's extension.
  const isText = k => typeof a[k] === 'string' && a[k];
  const codeKey = a && (['code', 'script', 'command', 'content', 'new_string', 'text'].find(isText)
    || Object.keys(a).filter(k => isText(k) && (a[k].includes('\n') || a[k].length > 200)).sort((x, y) => a[y].length - a[x].length)[0]);
  if (codeKey) {
    const ext = String(a.path || a.file || a.filename || '').split('.').pop().toLowerCase();
    const lang = String(a.language || '') || (codeKey === 'command' ? shellLang(a) : ext && ext.length < 6 ? ext : '');
    const rest = Object.entries(a).filter(([k]) => k !== codeKey);
    const meta = rest.length ? `<div class="tool-meta">${rest.map(([k, v]) => metaItem(k, v)).join('')}</div>` : '';
    return meta + codeBlock(a[codeKey], lang);
  }
  if (a && !Object.keys(a).length) return '';
  let args = ''; try { args = JSON.stringify(c.args, null, 2); } catch { args = String(c.args); }
  const long = args.length > 1500;
  return `<pre class="tool-args">${esc(long && !waiting ? args.slice(0, 1500) + '…' : args)}</pre>`
    + (long && waiting ? `<div class="muted small">Long arguments (${args.length.toLocaleString()} characters): scroll the box above to read all of them before you run this.</div>` : '');
}

// The card of a call that waits for an OK. It shows everything that would run, uncut.
export function toolCard(m, c) {
  const v = viewOf(c), b = (act, cls, text, title = '') => `<button class="btn ${cls}sm" data-act="${act}" data-mid="${esc(m.id)}" data-cid="${esc(c.id)}"${title ? ` title="${esc(title)}"` : ''}>${text}</button>`;
  const always = v ? (isSandboxSafeTool(c) ? 'Skip this question whenever the sandbox wants to run code or change files in /work; installing packages still asks (until you remove it in Tools)' : `Skip this question whenever the sandbox wants to ${SANDBOX_TOOLS[c.tool]} (until you remove it in Tools)`) : 'Skip this question for this tool from now on (until you remove it in Tools)';
  const head = v ? `${ic('box')}<b>Guanaco sandbox</b><span class="tool-srv tool-what">${esc(v.what)}</span>`
    : `${ic('zap')}<b title="${esc(c.tool)}">${esc(toolLabel(c.tool))}</b><span class="tool-srv">${esc(srvName(c.server))}</span>${c.readOnly ? '<span class="tool-ro" title="The server says this tool only reads. That is its own claim — Guanaco does not rely on it.">says read-only</span>' : ''}`;
  return `<div class="tool-card${v ? ' sandbox' : ''} pending"><div class="tool-head">${head}<span class="tool-st">Waiting for your OK</span></div>
    ${v ? v.body : argsBody(c, true)}
    <div class="tool-actions">${b('tool-allow', 'primary ', 'Run')}${b('tool-always', '', 'Run &amp; always allow', always)}${b('tool-deny', '', 'Deny')}</div></div>`;
}

// One line of the activity list, for a call that runs, ran or will not run. Opens to its details.
export function toolStep(m, c) {
  const v = viewOf(c), st = c.status, over = st === 'done' || st === 'running';
  const queued = st === 'pending' && S.streams.has(S.chat?.id) && S.chat.messages.at(-1) === m; // after the one being asked about
  let { out, bad } = v ? sandboxResult(c) : { out: typeof c.result === 'string' ? c.result : '', bad: '' };
  const label = bad || (queued ? 'Up next' : { pending: 'Not run', error: 'Failed', denied: 'Denied' }[st]) || '';
  const what = v ? (over ? inWords(v.what, st === 'running' ? 0 : 1) : v.what) : toolLabel(c.tool);
  if (out.length > 4000) out = out.slice(0, 4000) + '\n…';
  const details = (v ? v.body : argsBody(c)) + (out ? `<div class="tool-part">${v ? 'Output' : 'Result'}</div><pre>${esc(out)}</pre>` : '');
  const line = `<span class="step-what${st === 'running' ? ' shimmer' : ''}">${esc(what)}</span>${v ? '' : `<span class="step-srv">${esc(isSandbox(c.server) ? 'Guanaco sandbox' : srvName(c.server))}</span>`}${label ? `<span class="step-st${bad || st === 'error' ? ' bad' : ''}">${esc(label)}</span>` : ''}`;
  return details ? `<details class="step"><summary>${line}</summary><div class="step-body">${details}</div></details>` : `<div class="step">${line}</div>`;
}
export function resolveTool(msgId, cid, decision) { const w = S.mcp.waiters.get(waitKey(msgId, cid)); if (w) w(decision); }
// Only this message's calls: another chat may be waiting for its own approval.
export function denyPending(msgId) { for (const [k, w] of [...S.mcp.waiters]) if (k.startsWith(waitKey(msgId, ''))) w('deny'); }
// The sandbox server, if it is set up and switched on, for code the user runs from the preview panel.
export const sandboxServer = () => S.mcp.locked ? null : S.mcp.servers.find(s => s.enabled && isSandbox(s.id)) || null;
export async function runInSandbox(language, code, signal) {
  const srv = sandboxServer();
  if (!srv) throw new Error('Guanaco sandbox is not enabled');
  const r = await api('/mcp/call', { method: 'POST', signal, body: JSON.stringify({ server: srv.id, tool: 'run_code', args: { language, code } }) });
  const c = { tool: 'run_code', status: r.is_error ? 'error' : 'done', result: r.text || '' }, { out, bad } = sandboxResult(c);
  return { out, failed: !!bad }; // an error of the sandbox itself (Docker isn't running) says so in out: the code is not to blame
}

const STOPPED = 'Stopped by the user.';
export async function runToolCalls(chat, am, signal) {
  await loadMcp(); // fresh fingerprints, so a reconfigured server can't ride on an old "always allow"
  for (const c of am.toolCalls.filter(x => x.status === 'pending')) {
    if (signal.aborted) { c.status = 'denied'; c.result = STOPPED; continue; }
    if (!c.known || !c.server) { c.status = 'error'; c.result = `There is no tool named "${c.ns}". Use only the tools you were given.`; refreshMsg(am); continue; }
    let decision = 'allow';
    if (!isAllowed(c)) {
      decision = await new Promise(res => {
        S.mcp.waiters.set(waitKey(am.id, c.id), d => { S.mcp.waiters.delete(waitKey(am.id, c.id)); res(d); });
        refreshMsg(am); if (S.chat === chat) scrollToBottom();
      });
    }
    if (decision === 'always') {
      const k = allowKey(c.server, isSandboxSafeTool(c) ? '*' : c.tool);
      if (k && !(S.settings.toolsAllow || []).includes(k)) setSetting('toolsAllow', [...(S.settings.toolsAllow || []), k]);
    } else if (decision !== 'allow') { c.status = 'denied'; c.result = signal.aborted ? STOPPED : 'The user denied this tool call.'; refreshMsg(am); continue; }
    c.status = 'running'; refreshMsg(am);
    try {
      const r = await api('/mcp/call', { method: 'POST', signal, body: JSON.stringify({ server: c.server, tool: c.tool, args: c.args }) });
      c.result = r.text || '(no output)'; c.status = r.is_error ? 'error' : 'done';
    } catch (e) {
      if (e.name === 'AbortError') { c.result = STOPPED; c.status = 'denied'; } // closing the request also ends the tool
      else { c.result = 'Tool call failed: ' + e.message; c.status = 'error'; }
    }
    refreshMsg(am);
    saveChat(chat, false, true);
  }
}

// command-line style splitting (no backslash escapes, so Windows paths survive)
function splitCmd(s) {
  const out = []; let cur = '', q = null, has = false;
  for (const ch of s) {
    if (q) { if (ch === q) q = null; else cur += ch; }
    else if (ch === '"' || ch === "'") { q = ch; has = true; }
    else if (/\s/.test(ch)) { if (cur || has) { out.push(cur); cur = ''; has = false; } }
    else cur += ch;
  }
  if (cur || has) out.push(cur);
  return out;
}
// Quote so splitCmd gets the exact argument back. An argument holding both kinds of quote is
// written as adjacent pieces: "a"'"'"b".
const quoteArg = a => {
  if (a === '') return '""';
  if (!/[\s"']/.test(a)) return a;
  if (!a.includes('"')) return `"${a}"`;
  if (!a.includes("'")) return `'${a}'`;
  return a.split('"').map(p => p ? `"${p}"` : '').join(`'"'`);
};
const joinCmd = c => [c.command, ...(c.args || [])].map(quoteArg).join(' ');
// KEY=value lines: keys are trimmed and must be non-empty, values are kept exactly.
export function parseEnvLines(text) {
  const env = {};
  for (const line of text.split('\n')) { const i = line.indexOf('='); const k = i > 0 ? line.slice(0, i).trim() : ''; if (k) env[k] = line.slice(i + 1).replace(/\r$/, ''); }
  return env;
}
const formatEnvLines = env => Object.entries(env || {}).map(([k, v]) => `${k}=${v}`).join('\n');
const TOOL_PRESETS = [
  { name: 'Files', cmd: 'npx -y @modelcontextprotocol/server-filesystem C:\\Users\\you\\Documents', hint: 'Read and search files in ONE folder you name' },
  { name: 'Fetch', cmd: 'uvx mcp-server-fetch', hint: 'Fetch web pages (uses the network)' },
  { name: 'Memory', cmd: 'npx -y @modelcontextprotocol/server-memory', hint: 'A small notebook the model can write to' },
];
// The built-in code sandbox is this program run as `<exe> mcp-sandbox` (needs WSL containers, Docker or Podman).
const presets = () => (S.mcp.self
  ? [{ name: 'Guanaco sandbox', cmd: `${quoteArg(S.mcp.self)} mcp-sandbox`, hint: 'Run code in a container that has common Python and Node.js packages but no network; it asks before downloading more (on Windows it needs WSL 3: run wsl --update; Docker and Podman also work)' }, ...TOOL_PRESETS]
  : TOOL_PRESETS);
function tsMsg(t, err) { const m = $('#tsMsg'); m.textContent = t || ''; m.classList.toggle('err', !!err); }
function tsClear() { S.mcp.edit = null; $('#tsName').value = ''; $('#tsCmd').value = ''; $('#tsEnv').value = ''; $('#tsFormTitle').textContent = 'Add a tool server'; $('#tsSave').textContent = 'Save server'; }
function renderTools() {
  pruneAllow();
  const al = S.settings.toolsAllow || [];
  $('#toolsAllowList').innerHTML = al.length ? al.map((k, i) => { const [id, , ...t] = k.split('|'), tool = t.join('|'), sb = isSandbox(id) && (tool === '*' ? 'run code and manage /work files' : SANDBOX_TOOLS[tool]); return `<div class="pl-row"><div class="pl-txt"><b>${sb ? 'Guanaco sandbox' : esc(tool)}</b><span>${esc(sb || srvName(id))}</span></div><button class="btn sm" data-allow-rm="${i}">Ask again</button></div>`; }).join('')
    : '<div class="muted small">None. Every tool call asks first.</div>';
  $('#tsPresets').innerHTML = presets().map((p, i) => `<button type="button" class="pull-chip" data-preset="${i}" title="${esc(p.hint)}">${esc(p.name)}</button>`).join('');
  $('#toolList').innerHTML = S.mcp.servers.length ? S.mcp.servers.map(s => `<div class="pl-row ts-row" data-id="${esc(s.id)}"><div class="pl-txt"><b>${esc(s.name)} <span class="ts-st ${esc(s.status)}">${s.status === 'running' ? s.tools.length + ' tool' + (s.tools.length === 1 ? '' : 's') : s.status}</span></b><span>${esc(joinCmd(s))}</span>${s.error ? `<span class="ts-err">${esc(s.error.slice(0, 220))}</span>` : ''}</div>
      <button class="btn sm" data-ts="start">${s.status === 'running' ? 'Restart' : 'Start'}</button>
      <input type="checkbox" class="switch" data-ts="on" title="Offer these tools to the model" ${s.enabled ? 'checked' : ''}>
      <button class="icon-btn sm" data-ts="edit" title="Edit">${ic('edit')}</button><button class="icon-btn sm" data-ts="del" title="Remove">${ic('trash')}</button></div>`).join('')
    : '<div class="muted small">No tool servers yet. Pick an example below, adjust it, and save.</div>';
}
export async function openTools() { $('#toolsModal').classList.remove('hidden'); tsMsg(''); await loadMcp(); renderTools(); }
export function bindTools() {
  $('#toolsToggle').onclick = () => {
    if (!S.settings.toolsOn && !S.mcp.servers.some(s => s.enabled)) { toast('Add a tool server first'); openTools(); return; }
    setSetting('toolsOn', !S.settings.toolsOn); updateToolsUI();
  };
  $('#manageTools').onclick = () => { $('#prefsModal').classList.add('hidden'); openTools(); };
  $('#toolsAllowList').onclick = e => {
    const i = e.target.closest('[data-allow-rm]')?.dataset.allowRm; if (i == null) return;
    setSetting('toolsAllow', (S.settings.toolsAllow || []).filter((_, j) => j !== +i)); renderTools();
  };
  $('#tsPresets').onclick = e => { const p = presets()[e.target.closest('[data-preset]')?.dataset.preset]; if (p) { $('#tsName').value = p.name; $('#tsCmd').value = p.cmd; $('#tsCmd').focus(); } };
  $('#tsClear').onclick = tsClear;
  $('#tsSave').onclick = async () => {
    const parts = splitCmd($('#tsCmd').value.trim()), name = $('#tsName').value.trim();
    if (!name || !parts.length) { tsMsg('A name and a command are required', true); return; }
    const env = parseEnvLines($('#tsEnv').value);
    const ex = S.mcp.edit && S.mcp.servers.find(s => s.id === S.mcp.edit);
    try {
      await api('/mcp/servers', { method: 'POST', body: JSON.stringify({ id: ex?.id || '', name, command: parts[0], args: parts.slice(1), env, enabled: ex ? ex.enabled : true }) });
      tsClear(); tsMsg('Saved. Press Start to check that it works.'); await loadMcp(); renderTools();
    } catch (e) { tsMsg(e.message, true); }
  };
  $('#toolList').onclick = async e => {
    const b = e.target.closest('[data-ts]'); if (!b) return;
    const id = b.closest('.ts-row').dataset.id, s = S.mcp.servers.find(x => x.id === id); if (!s) return;
    try {
      if (b.dataset.ts === 'start') {
        b.disabled = true; b.textContent = 'Starting…'; tsMsg(`Starting ${s.name}… (the first run of npx/uvx can take a minute)`);
        await api(`/mcp/servers/${id}/stop`, { method: 'POST' }).catch(() => { });
        try { await api(`/mcp/servers/${id}/start`, { method: 'POST' }); tsMsg(`${s.name} is running.`); } catch (err) { tsMsg(err.message, true); }
      } else if (b.dataset.ts === 'on') {
        await api('/mcp/servers', { method: 'POST', body: JSON.stringify({ id, name: s.name, command: s.command, args: s.args, env: s.env, enabled: b.checked }) });
      } else if (b.dataset.ts === 'edit') {
        S.mcp.edit = id; $('#tsName').value = s.name; $('#tsCmd').value = joinCmd(s);
        $('#tsEnv').value = formatEnvLines(s.env);
        $('#tsFormTitle').textContent = 'Edit tool server'; $('#tsSave').textContent = 'Save changes'; $('#tsName').focus(); return;
      } else if (b.dataset.ts === 'del') {
        if (!await ask({ title: 'Remove tool server?', msg: `${s.name} will be stopped and removed.`, input: false, okText: 'Remove', danger: true })) return;
        await api('/mcp/servers/' + id, { method: 'DELETE' });
        if (S.mcp.edit === id) tsClear();
      }
    } catch (err) { tsMsg(err.message, true); }
    await loadMcp(); renderTools();
  };
}
