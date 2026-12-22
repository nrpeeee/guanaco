import { $, api, esc, ic, oneAtATime, toast, ask, fmtBytes, readNDJSON } from './util.js';
import { ollamaFix, capKey, loadCatalog } from './models.js';
import { S } from './state.js';
import { nativeNotify } from './native.js';
import { modelIcon } from './model-icons.js';

// llama.cpp models dialog: what a router-mode llama-server (--models-dir) has,
// which models are in memory, and load / unload buttons.

let llamaTimer = null;

const STATUS = { loaded: 'In memory', loading: 'Loading…', sleeping: 'Sleeping', downloading: 'Downloading…', incomplete: 'Incomplete', unloaded: '' };

export async function openLlamaModels() {
  $('#llamaModal').classList.remove('hidden');
  await refreshLlamaModels();
  clearInterval(llamaTimer);
  // keep the status column fresh while the dialog is open
  llamaTimer = setInterval(() => { if ($('#llamaModal').classList.contains('hidden')) clearInterval(llamaTimer); else if (!refreshLlamaModels.busy()) refreshLlamaModels(); }, 4000);
}

export const refreshLlamaModels = oneAtATime(async () => {
  let d;
  try { d = await api('/llamacpp/models'); }
  catch (e) {
    $('#llamaOffline').classList.remove('hidden'); $('#llamaOfflineMsg').textContent = e.message;
    $('#llamaList').innerHTML = ''; return;
  }
  $('#llamaOffline').classList.add('hidden');
  $('#llamaNote').textContent = d.router
    ? 'llama-server serves the .gguf files in its models folder. Add or remove files there; a model loads when a chat first uses it, or here.'
    : 'This llama-server was started with a single model (-m), so models can’t be loaded or unloaded here. Start it with --models-dir (scripts/llama-server.bat does) to switch models from Guanaco.';
  const list = [...(d.models || [])].sort((a, b) => (b.status === 'loaded') - (a.status === 'loaded') || a.id.localeCompare(b.id));
  $('#llamaList').innerHTML = list.map(m => {
    const mods = Array.isArray(m.modalities) ? m.modalities : [];
    const nonChat = mods.includes('music-gen') || mods.includes('image-gen');
    const modTag = mods.includes('music-gen') ? 'music-gen' : mods.includes('image-gen') ? 'image-gen' : mods.filter(x => x !== 'text').join(', ');
    const st = nonChat ? modTag : (m.failed ? 'Failed to load' : ([modTag, STATUS[m.status] ?? m.status ?? ''].filter(Boolean).join(' · ')));
    const btn = !d.router || nonChat ? '<span></span>'
      : m.status === 'loaded' || m.status === 'sleeping' ? `<button class="icon-btn sm" data-llunload="${esc(m.id)}" title="Unload from memory">${ic('x')}</button>`
        : m.status === 'unloaded' ? `<button class="icon-btn sm" data-llload="${esc(m.id)}" title="Load into memory">${ic('zap')}</button>` : '<span></span>';
    return `<div class="mt-row ll"><span class="nm" title="${esc(m.id)}">${modelIcon(m.id)}${esc(m.id)}</span><span class="c">${esc(st)}</span>${btn}</div>`;
  }).join('') || '<div class="mt-row ll"><span class="nm muted">No models found</span><span></span><span></span></div>';
});

export function bindLlamaModels() { $('#llamaList').onclick = llamaListClick; }

async function llamaListClick(e) {
  const un = e.target.closest('[data-llunload]')?.dataset.llunload, ld = e.target.closest('[data-llload]')?.dataset.llload;
  const model = un || ld; if (!model) return;
  const b = e.target.closest('button'); if (b) b.disabled = true;
  try {
    if (ld) refreshSoon();
    await api('/llamacpp/' + (un ? 'unload' : 'load'), { method: 'POST', body: JSON.stringify({ model }) });
    toast((un ? 'Unloaded ' : 'Loading ') + model);
  } catch (err) { toast(err.message, true); }
  refreshLlamaModels();
}

const refreshSoon = () => setTimeout(refreshLlamaModels, 600);

// Ollama models dialog (pull / delete)

// ───────────────────────── Ollama models modal ─────────────────────────
const POPULAR_MODELS = ['llama3.2:3b', 'qwen2.5-coder:7b', 'gemma3:4b', 'mistral:7b', 'phi4-mini', 'deepseek-r1:8b'];
let pullCtl = null, modelsTimer = null, modelTags = [];

export async function openModels() {
  $('#modelsModal').classList.remove('hidden');
  $('#pullChips').innerHTML = POPULAR_MODELS.map(n => `<button type="button" class="pull-chip" data-pull="${esc(n)}">${modelIcon(n)}${esc(n)}</button>`).join('');
  await refreshModelsModal();
  $('#pullName').focus();
  clearInterval(modelsTimer);
  // keep "loaded in memory" fresh while the dialog is open
  modelsTimer = setInterval(() => { if ($('#modelsModal').classList.contains('hidden')) clearInterval(modelsTimer); else if (!refreshModelsModal.busy()) refreshModelsModal(); }, 5000);
}

const refreshModelsModal = oneAtATime(async () => {
  let ps = [], ok = true;
  try { modelTags = (await api('/models')).models || []; } catch { modelTags = []; ok = false; }
  try { ps = (await api('/ps')).models || []; } catch { }
  $('#modelsOffline').classList.toggle('hidden', ok);
  $('#psList').innerHTML = ps.map(m => `<div class="mt-row ps"><span class="nm" title="${esc(m.name)}">${modelIcon(m.name)}${esc(m.name)}</span><span class="c">${fmtBytes(m.size_vram)} VRAM</span>
    <span class="c hide-sm">${m.size_vram < m.size ? Math.round(100 * m.size_vram / m.size) + '% GPU' : '100% GPU'}</span><button class="icon-btn sm" data-unload="${esc(m.name)}" title="Unload from memory">${ic('x')}</button></div>`).join('');
  renderModelTable();
});

function renderModelTable() {
  const q = $('#modelFilter').value.trim().toLowerCase(), sort = $('#modelSort').value;
  const total = modelTags.reduce((n, m) => n + (m.size || 0), 0);
  $('#modelTotal').textContent = modelTags.length ? `· ${modelTags.length} models, ${fmtBytes(total)} on disk` : '';
  const list = modelTags.filter(m => !q || m.name.toLowerCase().includes(q) || (m.details?.family || '').toLowerCase().includes(q));
  list.sort(sort === 'size' ? (a, b) => (b.size || 0) - (a.size || 0)
    : sort === 'recent' ? (a, b) => String(b.modified_at || '').localeCompare(String(a.modified_at || ''))
      : (a, b) => a.name.localeCompare(b.name));
  $('#modelTable').innerHTML = list.map(m => {
    const when = m.modified_at ? new Date(m.modified_at).toLocaleDateString('en-US', { year: 'numeric', month: 'short', day: 'numeric' }) : '';
    return `<div class="mt-row"><span class="nm" title="${esc(m.name)}${when ? ' · updated ' + esc(when) : ''}">${modelIcon(m.name)}${esc(m.name)}</span>
    <span class="c hide-sm">${esc(m.details?.parameter_size || '')}</span><span class="c hide-sm">${esc(m.details?.quantization_level || '')}</span>
    <span class="c">${fmtBytes(m.size)}</span><button class="icon-btn sm" data-delmodel="${esc(m.name)}" title="Delete">${ic('trash')}</button></div>`;
  }).join('');
}

async function pullOne(name, signal, bar, txt) {
  const r = await fetch('/api/pull', { method: 'POST', signal, headers: { 'X-Guanaco': '1', 'Content-Type': 'application/json' }, body: JSON.stringify({ model: name }) });
  let err = null;
  await readNDJSON(r, ev => {
    if (ev.error) { err = ev.error; return; }
    if (ev.total) { const pct = (ev.completed || 0) / ev.total * 100; bar.style.width = pct + '%'; txt.textContent = `${name}: ${ev.status} — ${fmtBytes(ev.completed || 0)} / ${fmtBytes(ev.total)} (${pct.toFixed(0)}%)`; }
    else txt.textContent = `${name}: ${ev.status || ''}`;
  });
  if (err) throw new Error(err);
}

export async function pullModel() {
  if (pullCtl) { toast('A download is already running'); return; }
  const names = $('#pullName').value.split(/[,\s]+/).map(s => s.trim()).filter(Boolean);
  if (!names.length) return;
  const box = $('#pullProgress'), bar = $('.bar i', box), txt = $('.txt', box);
  box.classList.remove('hidden'); bar.style.width = '0'; txt.textContent = 'Starting…';
  $('#pullBtn').disabled = $('#pullName').disabled = true; $('#pullCancel').classList.remove('hidden');
  pullCtl = new AbortController();
  try {
    for (const name of names) {
      bar.style.width = '0';
      await pullOne(name, pullCtl.signal, bar, txt);
      toast(`Pulled ${name}`);
      await refreshModelsModal(); loadCatalog();
    }
    txt.textContent = names.length > 1 ? `Pulled ${names.length} models` : `Pulled ${names[0]}`; bar.style.width = '100%';
    $('#pullName').value = '';
    nativeNotify('pull-done', 'Ollama download complete', names.length > 1 ? `Pulled ${names.length} models` : `Pulled ${names[0]}`);
  } catch (e) {
    if (e.name === 'AbortError') txt.textContent = 'Canceled (partial downloads resume next time)';
    else { txt.textContent = 'Error: ' + e.message; toast(e.message, true); nativeNotify('pull-err', 'Ollama download failed', String(e.message || e).slice(0, 140)); }
  } finally { $('#pullBtn').disabled = $('#pullName').disabled = false; $('#pullCancel').classList.add('hidden'); pullCtl = null; }
}

export function bindModels() {
  $('#pullBtn').onclick = pullModel;
  $('#pullCancel').onclick = () => pullCtl?.abort();
  $('#pullChips').onclick = e => { const n = e.target.closest('[data-pull]')?.dataset.pull; if (n && !pullCtl) { $('#pullName').value = n; $('#pullName').focus(); } };
  $('#modelFilter').oninput = renderModelTable;
  $('#modelSort').onchange = renderModelTable;
  $('#modelsFix').onclick = async () => { await ollamaFix(); refreshModelsModal(); };
  $('#psList').onclick = async e => {
    const name = e.target.closest('[data-unload]')?.dataset.unload; if (!name) return;
    try { await api('/unload', { method: 'POST', body: JSON.stringify({ model: name }) }); toast('Unloaded ' + name); refreshModelsModal(); }
    catch (err) { toast(err.message, true); }
  };
  $('#pullName').onkeydown = e => { if (e.key === 'Enter') pullModel(); };
  $('#modelTable').onclick = async e => {
    const name = e.target.closest('[data-delmodel]')?.dataset.delmodel; if (!name) return;
    if (!await ask({ title: 'Delete model?', msg: `${name} will be removed from disk.`, input: false, okText: 'Delete', danger: true })) return;
    try { await api('/delete-model', { method: 'POST', body: JSON.stringify({ model: name }) }); toast('Deleted ' + name); delete S.caps[capKey('ollama', name)]; refreshModelsModal(); loadCatalog(); }
    catch (err) { toast(err.message, true); }
  };
}
