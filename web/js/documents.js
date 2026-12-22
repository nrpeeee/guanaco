// Local document search (RAG) UI
import { saveChat } from './chats.js';
import { isAllowedTextFile } from './composer.js';
import { isPdf, pdfText } from './pdf.js';
import { isNativeDesktop, nativePickFiles, nativePickFolder, pickedToFiles } from './native.js';
import { openModels, pullModel } from './local-models.js';
import { S, setSetting } from './state.js';
import { $, api, esc, fmtBytes, ic, toast } from './util.js';

// ───────────────────────── documents (local search) ─────────────────────────
function ragTarget() { return S.chat || S.draft; }

// Returns the valid per-chat scoped doc IDs, or null when using global toggles.
export function chatRagDocIds(chat = ragTarget()) {
  const raw = chat?.ragDocs;
  if (!Array.isArray(raw) || !raw.length) return null;
  const known = new Set(S.rag.docs.map(d => d.id));
  const valid = raw.filter(id => known.has(id));
  return valid.length ? valid : null;
}

// Builds the ragOpts payload for /api/chat, or null when RAG is inactive.
export function ragRequestOpts(chat = ragTarget()) {
  if (!S.settings.ragOn) return null;
  const docIds = chatRagDocIds(chat);
  const active = docIds ? docIds.length > 0 : S.rag.docs.some(d => d.enabled);
  if (!active) return null;
  const opts = { enabled: true, k: Number(S.settings.ragK) || 5, allow_cloud: !!S.settings.ragCloud };
  if (docIds) opts.doc_ids = docIds;
  return opts;
}

export function syncRagToggle() {
  const docIds = chatRagDocIds();
  const hasDocs = docIds ? docIds.length > 0 : S.rag.docs.some(d => d.enabled);
  const on = !!(S.settings.ragOn && hasDocs);
  $('#ragToggle')?.classList.toggle('on', on);
  const badge = $('#ragMenuBadge');
  if (badge) {
    badge.textContent = docIds ? `On · ${docIds.length}` : 'On';
    badge.classList.toggle('hidden', !on);
  }
  const btn = $('#ragBtn');
  if (btn) {
    btn.classList.toggle('on', !!docIds);
    btn.title = docIds ? `Documents (${docIds.length} scoped to this chat)` : 'Documents';
  }
}

function toggleChatDoc(id) {
  const target = ragTarget();
  const cur = new Set(chatRagDocIds(target) || []);
  if (cur.has(id)) cur.delete(id);
  else cur.add(id);
  if (cur.size) {
    target.ragDocs = [...cur];
    if (!S.settings.ragOn) setSetting('ragOn', true);
  } else {
    delete target.ragDocs;
  }
  if (S.chat) saveChat(S.chat, false);
  syncRagToggle();
  renderRag();
}

function clearChatDocScope() {
  const target = ragTarget();
  if (!target.ragDocs) return;
  delete target.ragDocs;
  if (S.chat) saveChat(S.chat, false);
  syncRagToggle();
  renderRag();
}

export async function loadRag() {
  try { S.rag.docs = (await api('/rag')).docs || []; } catch { S.rag.docs = []; }
  syncRagToggle();
}
function renderRag() {
  const provs = S.providers.filter(p => p.enabled && p.local);
  $('#ragProvSel').innerHTML = provs.map(p => `<option value="${esc(p.id)}">${esc(p.name)}</option>`).join('');
  if (!provs.some(p => p.id === S.settings.ragProvider) && provs[0]) setSetting('ragProvider', provs[0].id);
  $('#ragProvSel').value = S.settings.ragProvider;
  $('#ragModelIn').value = S.settings.ragModel;
  const re = /embed|bge|minilm|e5|gte|arctic|nomic/i;
  $('#ragModelList').innerHTML = S.models.filter(m => m.provider === S.settings.ragProvider && re.test(m.id)).map(m => `<option value="${esc(m.id)}">`).join('');
  const L = S.rag.docs;
  const scoped = chatRagDocIds();
  const scopedSet = scoped ? new Set(scoped) : null;
  const enabledCount = L.filter(d => d.enabled).length;
  const scopeBar = L.length ? (scopedSet
    ? `<div class="rag-scope-bar"><span class="muted small">Scoped to <b>${scopedSet.size}</b> document${scopedSet.size === 1 ? '' : 's'} for this chat (overrides global toggles).</span><button type="button" class="btn sm" data-rag="clear-scope">Use global</button></div>`
    : `<div class="rag-scope-bar"><span class="muted small">This chat uses global toggles (${enabledCount}/${L.length} enabled). Click <b>This chat</b> to scope specific documents.</span></div>`) : '';
  $('#ragList').innerHTML = L.length ? scopeBar + L.map(d => {
    const inChat = !!scopedSet?.has(d.id);
    const dimmed = scopedSet && !inChat;
    return `<div class="pl-row${inChat ? ' rag-in-chat' : ''}${dimmed ? ' rag-dim' : ''}" data-id="${esc(d.id)}"><div class="pl-txt"><b>${esc(d.name)}</b><span>${d.chunks} passages · ${fmtBytes(d.bytes)} · ${esc(d.model || 'keyword only')}</span></div>
    <button type="button" class="btn sm rag-chat-btn${inChat ? ' on' : ''}" data-rag="chat" aria-pressed="${inChat}" title="${inChat ? 'Scoped to this chat — click to remove' : 'Scope this document to the current chat'}">${inChat ? 'In chat' : 'This chat'}</button>
    <label class="rag-global" title="Global default (used in chats without a custom scope)"><span class="muted small">Global</span><input type="checkbox" class="switch" data-rag="on" ${d.enabled ? 'checked' : ''} ${S.guest ? 'disabled' : ''}></label>${S.guest ? '' : `<button class="icon-btn sm" data-rag="del" title="Remove">${ic('trash')}</button>`}</div>`;
  }).join('')
    : `<div class="muted small">No documents yet.${S.guest ? '' : ' Add some text files or a folder.'}</div>`;
  const busy = !!S.rag.busy;
  $('#ragCancel').classList.toggle('hidden', !busy);
  $('#ragAddFiles').disabled = $('#ragAddFolder').disabled = busy || S.guest;
  $('#ragTest').disabled = $('#ragProvSel').disabled = $('#ragModelIn').disabled = S.guest;
}
function ragMsg(t, err) { const m = $('#ragMsg'); m.textContent = t || ''; m.classList.toggle('err', !!err); }
async function openRag() { $('#ragModal').classList.remove('hidden'); ragMsg(S.guest ? 'You can scope documents for your chats. Only the computer running Guanaco can add, remove or change global defaults.' : ''); $('#ragPull').classList.add('hidden'); await loadRag(); renderRag(); }
function ragNeedsPull(msg) {
  const model = S.settings.ragModel;
  if (S.settings.ragProvider !== 'ollama' || !/not found|pull/i.test(msg)) return;
  const b = $('#ragPull'); b.textContent = `Pull ${model}`; b.dataset.model = model; b.classList.remove('hidden');
}
async function indexItems(items) {
  if (!items.length || S.rag.busy) return;
  const model = S.settings.ragModel.trim();
  const ctl = new AbortController(); S.rag.busy = ctl; renderRag();
  let ok = 0, failed = 0;
  $('#ragPull').classList.add('hidden');
  for (let i = 0; i < items.length; i++) {
    const it = items[i];
    ragMsg(`Indexing ${it.name} (${i + 1}/${items.length})…`);
    try {
      await api('/rag/docs', { method: 'POST', signal: ctl.signal, body: JSON.stringify({ name: it.name, text: it.text, provider: model ? S.settings.ragProvider : '', model }) });
      ok++;
    } catch (e) {
      if (e.name === 'AbortError') break;
      failed++; ragMsg(`${it.name}: ${e.message}`, true); ragNeedsPull(e.message);
      if (/embedding failed|not found|local|provider/i.test(e.message)) break; // systemic problem — don't repeat it for every file
    }
  }
  S.rag.busy = null;
  await loadRag(); renderRag();
  if (ok) ragMsg(`Indexed ${ok} file${ok === 1 ? '' : 's'}${model ? '' : ' (keyword-only)'}${failed ? `, ${failed} failed` : ''}.`);
}
async function ragFilesToItems(entries, folder) {
  const items = []; let skipped = 0;
  for (const entry of entries) {
    const f = entry.file || entry;
    const rel = folder ? (entry.rel || f.webkitRelativePath || f.name) : f.name;
    const pdf = isPdf(f);
    if (!isAllowedTextFile(f, rel, { folder, textMime: true, pdf: true })) { skipped++; continue; }
    if (items.length >= 400) { skipped++; continue; }
    if (pdf) ragMsg(`Reading ${f.name}…`);
    let text; try { text = pdf ? (await pdfText(f)).text : await f.text(); } catch { skipped++; continue; }
    if (/\u0000/.test(text.slice(0, 8000)) || !text.trim()) { skipped++; continue; }
    items.push({ name: folder ? rel : f.name, text });
  }
  if (skipped) toast(`${skipped} file${skipped === 1 ? '' : 's'} skipped (no text in them, too large, or secrets)`);
  return items;
}
export function bindRag() {
  $('#ragBtn').onclick = openRag;
  $('#ragToggle').onclick = () => {
    const hasDocs = !!chatRagDocIds() || S.rag.docs.some(d => d.enabled);
    if (!S.settings.ragOn && !hasDocs) { toast(S.rag.docs.length ? 'Enable a document or scope one to this chat first' : 'Add some documents first'); openRag(); return; }
    setSetting('ragOn', !S.settings.ragOn);
    syncRagToggle();
  };
  $('#ragProvSel').onchange = e => { setSetting('ragProvider', e.target.value); renderRag(); };
  $('#ragModelIn').oninput = e => setSetting('ragModel', e.target.value);
  $('#ragAddFiles').onclick = async () => {
    if (!isNativeDesktop()) { $('#ragFileIn').click(); return; }
    try {
      const r = await nativePickFiles({ title: 'Add documents', multiple: true });
      if (r.cancelled || !r.files?.length) return;
      ragMsg('Reading files…');
      const items = await pickedToFiles(r.files);
      ragMsg('');
      indexItems(await ragFilesToItems(items, false));
    } catch (e) { ragMsg(e.message, true); }
  };
  $('#ragAddFolder').onclick = async () => {
    if (!isNativeDesktop()) { $('#ragFolderIn').click(); return; }
    try {
      const r = await nativePickFolder({ title: 'Add folder of documents', includeFiles: true });
      if (r.cancelled) return;
      if (!r.files?.length) { ragMsg('No supported text or PDF files found in that folder.', true); return; }
      ragMsg(`Reading ${r.files.length} files…`);
      const items = await pickedToFiles(r.files);
      ragMsg('');
      indexItems(await ragFilesToItems(items, true));
    } catch (e) { ragMsg(e.message, true); }
  };
  $('#ragFileIn').onchange = async e => { const fl = [...e.target.files]; e.target.value = ''; indexItems(await ragFilesToItems(fl, false)); };
  $('#ragFolderIn').onchange = async e => { const fl = [...e.target.files]; e.target.value = ''; indexItems(await ragFilesToItems(fl, true)); };
  $('#ragCancel').onclick = () => S.rag.busy?.abort();
  $('#ragPull').onclick = async e => {
    const model = e.target.dataset.model; $('#ragModal').classList.add('hidden');
    await openModels(); $('#pullName').value = model; pullModel();
  };
  $('#ragTest').onclick = async () => {
    const model = S.settings.ragModel.trim();
    if (!model) { ragMsg('Leave blank for keyword-only (BM25) search, or enter a local embedding model to test hybrid search.'); return; }
    ragMsg('Testing…'); $('#ragPull').classList.add('hidden');
    try { const r = await api('/rag/test', { method: 'POST', body: JSON.stringify({ provider: S.settings.ragProvider, model }) }); ragMsg(`Works — ${r.dim}-dimensional embeddings.`); }
    catch (e) { ragMsg(e.message, true); ragNeedsPull(e.message); }
  };
  $('#ragList').onclick = async e => {
    const b = e.target.closest('[data-rag]'); if (!b || b.disabled) return;
    if (b.dataset.rag === 'clear-scope') { clearChatDocScope(); return; }
    const row = b.closest('.pl-row'); if (!row) return;
    const id = row.dataset.id;
    if (b.dataset.rag === 'chat') { toggleChatDoc(id); return; }
    try {
      if (b.dataset.rag === 'del') {
        await api('/rag/docs/' + id, { method: 'DELETE' });
        const target = ragTarget();
        if (Array.isArray(target.ragDocs) && target.ragDocs.includes(id)) {
          target.ragDocs = target.ragDocs.filter(x => x !== id);
          if (!target.ragDocs.length) delete target.ragDocs;
          if (S.chat) saveChat(S.chat, false);
        }
      } else {
        await api('/rag/docs/' + id, { method: 'PUT', body: JSON.stringify({ enabled: b.checked }) });
      }
      await loadRag(); renderRag();
    } catch (err) { toast(err.message, true); }
  };
}
