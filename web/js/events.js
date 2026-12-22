// Global event wiring
import { branchChat, forkStep, chatMenu, clearChatSearch, closeFloating, onChatSearch, renameChat } from './chats.js';
import { toggleActivity } from './activity.js';
import { cardClick, closeArtifact, panelOpen } from './artifacts.js';
import { pickCol, refreshMsg } from './compare.js';
import { addFiles, addFolders, autosize, dropAttachments, renderPending, updateSendBtn } from './composer.js';
import { bindContextMeter, queueContextMeter } from './context-meter.js';
import { syncRagToggle } from './documents.js';
import { exportChat, renderBackup } from './export-import.js';
import { llamaFix, ollamaFix, curProv, currentModel, findModel, loadCatalog, renderModelList, selectModel, updateModelUI } from './models.js';
import { openLlamaModels, openModels } from './local-models.js';
import { newChat, openChat, setSidebar } from './nav.js';
import { closeSlash, hasPlaceholder, nextPlaceholder, openPrompts, openSlash, renderPromptList, savePromptForm, slashKey, usePrompt, applyProfile, openProfile, presetById, renderSystemPanel, saveProfile, setDefaultSystem } from './prompts.js';
import { openProviders, isLocal, loadProviders, provById, provName } from './provider-settings.js';
import { saveGeneratedAudio, saveGeneratedImage, scroller, updateJump } from './render.js';
import { editUser, regenerate, send, stop, submitText } from './send.js';
import { applyTheme, renderThinkMode } from './settings-ui.js';
import { S, saveSettings, setSetting } from './state.js';
import { resolveTool } from './tools.js';
import { $, $$, ask, copyText, ic, chipName, toast } from './util.js';
import { speak, stopSpeak } from './voice.js';
import { isNativeDesktop, nativePickFiles, nativePickFolder, pickedToFiles } from './native.js';
import { modelIcon, modelFamily } from './model-icons.js';

// ───────────────────────── events ─────────────────────────
export function updateCmpUI() {
  $('#cmpToggle').classList.toggle('on', S.cmp.on);
  const b = $('#cmpModelBtn');
  b.classList.toggle('hidden', !S.cmp.on);
  const cn = S.cmp.model ? (findModel(S.cmp.provider, S.cmp.model)?.name || S.cmp.model) : '';
  $('#cmpName').textContent = cn ? chipName(cn) : 'Pick model';
  $('#cmpModelBtn').title = cn || 'Second model to compare with';
  const local = !S.cmp.model || isLocal(S.cmp.provider, S.cmp.model);
  b.classList.toggle('cloud', !!S.cmp.model && !local);
  const icEl = $('#cmpProvIc');
  if (icEl) {
    icEl.classList.toggle('hidden', !S.cmp.model);
    if (S.cmp.model) {
      icEl.innerHTML = modelFamily(S.cmp.model) ? modelIcon(S.cmp.model) : ic(local ? 'chip' : 'cloud');
      icEl.className = 'prov-ic ' + (local ? 'local' : 'cloud');
    }
  }
}
function pickCmpModel(provider, model) {
  if (provider === curProv() && model === currentModel()) { toast('Pick a different model than the main one', true); return; }
  S.cmp.provider = provider; S.cmp.model = model;
  if (!isLocal(provider, model)) toast(`${isLocal(provider) ? model + ' is a cloud model' : provName(provider) + ' is a cloud provider'} — the compared prompt will be sent there`);
  renderModelList(); updateCmpUI();
}

export function openModelMenu(forCmp = false) {
  closeFloating();
  for (const id of ['#exportMenu', '#ctxMenu', '#plusMenu']) $(id)?.classList.add('hidden');
  const menu = $('#modelMenu'), want = forCmp ? 'cmp' : 'main';
  const opening = menu.classList.contains('hidden') || S.menuFor !== want;
  S.menuFor = want;
  menu.classList.toggle('hidden', !opening);
  if (opening) {
    S.modelQuery = ''; $('#modelSearch').value = ''; renderModelList();
    // open upward unless there isn't room (e.g. the centered composer on an empty chat)
    const r = $('#modelBtn').getBoundingClientRect(), above = r.top - 16, below = innerHeight - r.bottom - 16;
    const down = above < 360 && below > above;
    menu.classList.toggle('up', !down); menu.classList.toggle('down', down);
    menu.style.maxHeight = Math.min(560, Math.max(220, down ? below : above)) + 'px';
    const narrow = innerWidth <= 820;
    Object.assign(menu.style, narrow
      ? { position: 'fixed', left: '10px', right: '10px', width: 'auto', minWidth: '0', top: down ? (r.bottom + 8) + 'px' : 'auto', bottom: down ? 'auto' : (innerHeight - r.top + 8) + 'px' }
      : { position: '', left: '', right: '', width: '', minWidth: '', top: '', bottom: '' });
    setTimeout(() => $('#modelSearch').focus(), 10);
  }
}

// Ollama's model manager, or llama.cpp's when only llama-server is running.
function openLocalModels() {
  if (!S.online && S.llama?.ok) { openLlamaModels(); return; }
  openModels();
}

export function bindEvents() {
  const input = $('#input');
  input.addEventListener('input', () => {
    autosize(); updateSendBtn(); queueContextMeter();
    const m = /^\/([^\s]*)$/.exec(input.value);
    if (m) openSlash(m[1]); else if (S.slash.open) closeSlash();
  });
  input.addEventListener('keydown', e => {
    if (slashKey(e)) return;
    if (e.key === 'Tab' && !e.shiftKey && !e.isComposing && hasPlaceholder(input.value)) { // jump between {{placeholders}}
      e.preventDefault();
      if (!nextPlaceholder(input.selectionEnd)) nextPlaceholder(0);
      return;
    }
    if (e.key === 'Enter' && !e.isComposing) {
      if ((S.settings.enterSends && !e.shiftKey) || e.ctrlKey || e.metaKey) { e.preventDefault(); if (!(S.chat && S.streams.has(S.chat.id))) send(); }
    }
  });
  input.addEventListener('paste', e => {
    const files = [...(e.clipboardData?.files || [])];
    if (files.length) { e.preventDefault(); addFiles(files); }
  });
  $('#composer').onsubmit = e => { e.preventDefault(); if (S.chat && S.streams.has(S.chat.id)) stop(); else send(); };
  $('#composer').onclick = e => { if (e.target === e.currentTarget || e.target.classList.contains('composer-bar')) input.focus(); };
  $('#plusMenuBtn').onclick = e => {
    e.stopPropagation();
    $('#modelMenu').classList.add('hidden');
    $('#exportMenu').classList.add('hidden');
    syncRagToggle();
    $('#plusMenu').classList.toggle('hidden');
  };
  $('#attachBtn').onclick = async () => {
    $('#plusMenu').classList.add('hidden');
    if (!isNativeDesktop()) { $('#fileInput').click(); return; }
    try {
      const r = await nativePickFiles({ title: 'Attach files', multiple: true });
      if (r.cancelled || !r.files?.length) return;
      const items = await pickedToFiles(r.files);
      if (items.length) addFiles(items.map(x => x.file));
    } catch (e) { toast('Could not attach files: ' + e.message, true); }
  };
  $('#fileInput').onchange = e => { addFiles([...e.target.files]); e.target.value = ''; };
  $('#folderBtn').onclick = async () => {
    $('#plusMenu').classList.add('hidden');
    if (!isNativeDesktop()) { $('#folderInput').click(); return; }
    try {
      const r = await nativePickFolder({ title: 'Attach folder', includeFiles: true });
      if (r.cancelled) return;
      if (!r.files?.length) { toast('No supported files found in that folder', true); return; }
      const items = await pickedToFiles(r.files);
      if (items.length) addFolders(items.map(x => ({ file: x.file, rel: x.rel || x.file.name })));
    } catch (e) { toast('Could not attach folder: ' + e.message, true); }
  };
  $('#folderInput').onchange = e => {
    const fl = [...e.target.files]; e.target.value = '';
    if (fl.length) addFolders(fl.map(f => ({ file: f, rel: f.webkitRelativePath || f.name })));
  };
  $('#attachments').onclick = e => { const i = e.target.closest('[data-rm]')?.dataset.rm; if (i != null) { S.pending.splice(Number(i), 1); renderPending(); } };
  $('#searchToggle').onclick = () => { setSetting('searchOn', !S.settings.searchOn); $('#searchToggle').classList.toggle('on', S.settings.searchOn); };
  $('#thinkToggle').onclick = () => { setSetting('thinkMode', S.settings.thinkMode === 'on' ? 'off' : 'on'); renderThinkMode(); updateModelUI(); };
  $('#suggest').onclick = e => { const p = e.target.closest('button')?.dataset.p; if (p) { input.value = p; autosize(); input.focus(); updateSendBtn(); } };

  // model menu
  $('#modelBtn').onclick = e => { e.stopPropagation(); openModelMenu(); };
  $('#promptsBtn').onclick = e => {
    e.stopPropagation();
    $('#plusMenu').classList.add('hidden');
    if (S.slash.open) closeSlash(); else { $('#modelMenu').classList.add('hidden'); openSlash(''); }
  };
  $('#ragMenuBtn').onclick = () => { $('#plusMenu').classList.add('hidden'); $('#ragToggle').click(); };
  $('#slashMenu').onclick = e => {
    const it = e.target.closest('.sl-item'), act = e.target.closest('[data-sl]')?.dataset.sl;
    if (it) usePrompt(S.slash.items[Number(it.dataset.i)]);
    else if (act === 'manage') openPrompts();
    else if (act === 'save') { const t = input.value.trim(); if (!t) { toast('Type a message first, then save it as a prompt'); return; } openPrompts(t.startsWith('/') ? '' : input.value); }
  };
  $('#managePrompts').onclick = () => { $('#prefsModal').classList.add('hidden'); openPrompts(); };
  $('#plSave').onclick = savePromptForm;
  $('#plClear').onclick = () => { S.plEdit = null; $('#plName').value = ''; $('#plText').value = ''; $('#plSave').textContent = 'Add prompt'; };
  $('#promptList').onclick = e => {
    const b = e.target.closest('[data-pl]'); if (!b) return;
    const id = b.closest('.pl-row').dataset.id, p = S.settings.prompts.find(x => x.id === id); if (!p) return;
    if (b.dataset.pl === 'edit') { S.plEdit = id; $('#plName').value = p.name; $('#plText').value = p.text; $('#plSave').textContent = 'Save changes'; $('#plName').focus(); }
    else { S.settings.prompts = S.settings.prompts.filter(x => x.id !== id); if (S.plEdit === id) S.plEdit = null; saveSettings(); renderPromptList(); }
  };
  $('#cmpToggle').onclick = e => {
    e.stopPropagation();
    S.cmp.on = !S.cmp.on; updateCmpUI();
    if (S.cmp.on && !S.cmp.model) openModelMenu(true); else $('#modelMenu').classList.add('hidden');
  };
  $('#cmpModelBtn').onclick = e => { e.stopPropagation(); openModelMenu(true); };
  $('#modelSearch').oninput = e => { S.modelQuery = e.target.value; renderModelList(); };
  $('#modelSearch').onkeydown = e => {
    if (e.key === 'Enter') { e.preventDefault(); const first = $('#modelList .mm-item'); if (first) first.click(); }
    if (e.key === 'Escape') { $('#modelMenu').classList.add('hidden'); input.focus(); }
  };
  $('#modelRefresh').onclick = async e => { e.stopPropagation(); $('#modelRefresh').classList.add('spin'); await loadProviders(); await loadCatalog(true); $('#modelRefresh').classList.remove('spin'); };
  $('#modelMenu').onclick = e => {
    const b = e.target.closest('button'); if (!b || b.id === 'modelRefresh') return;
    if (b.dataset.manage != null) { $('#modelMenu').classList.add('hidden'); openLocalModels(); }
    else if (b.dataset.providers != null) { $('#modelMenu').classList.add('hidden'); openProviders(); }
    else if (b.dataset.model != null) {
      $('#modelMenu').classList.add('hidden');
      if (S.menuFor === 'cmp') pickCmpModel(b.dataset.prov, b.dataset.model); else selectModel(b.dataset.prov, b.dataset.model);
      input.focus();
    }
  };

  $('#exportBtn').onclick = e => { e.stopPropagation(); $('#modelMenu').classList.add('hidden'); $('#exportMenu').classList.toggle('hidden'); };
  $('#exportMenu').onclick = e => { const f = e.target.closest('button')?.dataset.fmt; if (f && S.chat) { $('#exportMenu').classList.add('hidden'); exportChat(S.chat.id, f); } };
  $('#chatTitle').onclick = () => S.chat && renameChat(S.chat.id);

  document.addEventListener('click', e => {
    if (!e.target.closest('.menu-wrap')) {
      $('#modelMenu').classList.add('hidden');
      $('#exportMenu').classList.add('hidden');
      $('#plusMenu')?.classList.add('hidden');
    }
    if (S.slash.open && !e.target.closest('#slashMenu')) closeSlash();
    if (!e.target.closest('.menu.floating') && !e.target.closest('.more')) closeFloating();
    if (!e.target.closest('.compact-row') && S.chat?.messages) {
      for (const m of S.chat.messages) {
        if (m._compactOpen) { m._compactOpen = false; m._compactRaw = false; refreshMsg(m); }
      }
    }
  });

  bindContextMeter();

  // sidebar
  $('#newChatBtn').onclick = newChat;
  $('#collapseBtn').onclick = () => setSidebar(false);
  $('#openSidebar').onclick = () => setSidebar(true);
  $('#scrim').onclick = () => setSidebar(false);
  $$('.seg-btn').forEach(b => b.onclick = () => {
    $$('.seg-btn').forEach(x => { x.classList.toggle('active', x === b); x.setAttribute('aria-selected', String(x === b)); });
    $('#pane-chats').classList.toggle('hidden', b.dataset.tab !== 'chats');
    $('#pane-settings').classList.toggle('hidden', b.dataset.tab !== 'settings');
  });
  $('#setOpen').onclick = () => { const o = $('#pane-settings').classList.contains('hidden'); $$('.seg-btn')[o ? 1 : 0].click(); };
  $('#setClose').onclick = () => $$('.seg-btn')[0].click();
  $$('.pref-nav [data-goto]').forEach(b => b.onclick = () => {
    $$('.pref-nav [data-goto]').forEach(x => x.classList.toggle('on', x === b));
    document.getElementById(b.dataset.goto)?.scrollIntoView({ behavior: 'smooth', block: 'start' });
  });
  $('#chatSearch').oninput = onChatSearch;
  $('#chatSearch').onkeydown = e => {
    if (e.key === 'Escape' && clearChatSearch()) { e.stopPropagation(); e.preventDefault(); return; }
    if (e.key === 'Enter') {
      const first = $('#chatList .chat-item');
      if (first) { e.preventDefault(); first.click(); }
    }
  };
  $('#chatList').onclick = e => {
    const more = e.target.closest('[data-more]');
    if (more) { e.stopPropagation(); if (more.classList.contains('open')) closeFloating(); else chatMenu(more, more.dataset.more); return; }
    const item = e.target.closest('[data-id]');
    if (item) {
      const msgId = item.dataset.msg || '';
      const query = $('#chatSearch').value.trim();
      openChat(item.dataset.id, msgId ? { msgId, query } : undefined);
    }
  };

  // system prompt (Model settings default)
  $('#presetSelect').onchange = e => {
    const p = presetById(e.target.value);
    S.settings.presetId = e.target.value;
    if (p) S.settings.system = p.prompt;
    saveSettings();
    renderSystemPanel(); applyProfile(p); queueContextMeter();
  };
  $('#systemPrompt').oninput = e => setDefaultSystem(e.target.value);
  $('#presetSave').onclick = () => openProfile(null);
  $('#presetEdit').onclick = () => openProfile($('#presetSelect').value);
  $('#pfSave').onclick = saveProfile;
  $('#pfName').onkeydown = e => { if (e.key === 'Enter') saveProfile(); };
  $('#presetDel').onclick = async () => {
    const id = $('#presetSelect').value, p = presetById(id);
    if (!p || id === 'default') return;
    if (!await ask({ title: 'Delete preset?', msg: `“${p.name}” will be removed.`, input: false, okText: 'Delete', danger: true })) return;
    S.settings.presets = S.settings.presets.filter(x => x.id !== id);
    S.settings.presetId = 'custom'; saveSettings(); renderSystemPanel();
  };

  // messages (delegated)
  $('#messages').onclick = async e => {
    const cc = e.target.closest('.copy-code');
    if (cc) {
      const code = cc.closest('.code-block').querySelector('code').textContent;
      if (!await copyText(code)) return;
      cc.innerHTML = ic('check') + '<span>Copied</span>'; setTimeout(() => cc.innerHTML = ic('copy') + '<span>Copy</span>', 1500);
      return;
    }
    const img = e.target.closest('.att-img');
    if (img) { lightbox(img.src); return; }
    const b = e.target.closest('[data-act]'); if (!b) return;
    const el = b.closest('.msg'), host = S.chat?.messages.find(x => x.id === el.dataset.id); if (!host) return;
    const colEl = b.closest('.cmp-col'), m = colEl ? host.cols?.find(c => c.id === colEl.dataset.id) : host; if (!m) return;
    switch (b.dataset.act) {
      case 'copy': if (!await copyText(m.content || m.imageGen?.prompt || m.musicGen?.prompt || '')) break; b.innerHTML = ic('check'); setTimeout(() => b.innerHTML = ic('copy'), 1500); break;
      case 'save-image': saveGeneratedImage(m, Number(b.dataset.imgIdx || 0)); break;
      case 'save-audio': saveGeneratedAudio(m, Number(b.dataset.audioIdx || 0)); break;
      case 'continue': submitText('Continue'); break;
      case 'regen': regenerate(host.id); break;
      case 'pick': pickCol(S.chat, host, m); break;
      case 'tool-allow': resolveTool(b.dataset.mid, b.dataset.cid, 'allow'); break;
      case 'tool-always': resolveTool(b.dataset.mid, b.dataset.cid, 'always'); break;
      case 'tool-deny': resolveTool(b.dataset.mid, b.dataset.cid, 'deny'); break;
      case 'speak': if (S.speak.id === m.id) stopSpeak(); else speak(m.id, m.content); break;
      case 'branch': branchChat(S.chat, host); break;
      case 'fork-prev': forkStep(S.chat, host, -1); break;
      case 'fork-next': forkStep(S.chat, host, 1); break;
      case 'edit': editUser(el, m); break;
      case 'art-open': case 'art-fold': cardClick(b.dataset.act, b, m); break;
      case 'activity': toggleActivity(m, b); refreshMsg(host); break;
      case 'docs': m._docsOpen = !m._docsOpen; b.closest('.sources').classList.toggle('open', m._docsOpen); break;
      case 'sources': m._srcOpen = !m._srcOpen; b.closest('.sources').classList.toggle('open', m._srcOpen); break;
      case 'compact-toggle': m._compactOpen = !m._compactOpen; if (!m._compactOpen) m._compactRaw = false; refreshMsg(host); break;
      case 'compact-raw': m._compactOpen = true; m._compactRaw = !m._compactRaw; refreshMsg(host); break;
    }
  };

  scroller().addEventListener('scroll', updateJump, { passive: true });
  $('#jumpBtn').onclick = () => { scroller().scrollTo({ top: scroller().scrollHeight, behavior: 'smooth' }); };

  const main = $('#main'), hideDrop = () => $('#dropZone').classList.add('hidden');
  main.addEventListener('dragenter', e => { if ([...(e.dataTransfer?.types || [])].includes('Files')) $('#dropZone').classList.remove('hidden'); });
  main.addEventListener('dragleave', e => { if (!e.relatedTarget || !main.contains(e.relatedTarget)) hideDrop(); });
  main.addEventListener('dragover', e => e.preventDefault());
  main.addEventListener('drop', e => { e.preventDefault(); hideDrop(); dropAttachments(e.dataTransfer); });
  window.addEventListener('blur', hideDrop);
  window.addEventListener('dragend', hideDrop);
  window.addEventListener('drop', hideDrop);

  // modals
  $$('[data-close]').forEach(b => b.onclick = () => b.closest('.modal').classList.add('hidden'));
  $$('.modal').forEach(m => m.addEventListener('mousedown', e => { if (e.target === m && m.id !== 'promptModal') m.classList.add('hidden'); }));
  $('#modelsBtn').onclick = openLocalModels;
  $('#providersBtn').onclick = openProviders;
  $('#prefsBtn').onclick = () => { renderBackup(); $('#prefsModal').classList.remove('hidden'); };
  $('#ollamaStatus').onclick = () => {
    const k = provById(curProv())?.kind || (curProv() === 'ollama' ? 'ollama' : '');
    if (k === 'ollama') { if (S.online) openModels(); else ollamaFix(); }
    else if (k === 'llamacpp') { if (S.llama?.ok) openLlamaModels(); else llamaFix(); }
    else openProviders();
  };

  $('#themeSel').onclick = e => { const v = e.target.closest('button')?.dataset.v; if (v) { setSetting('theme', v); applyTheme(); } };
  $('#fontSel').onclick = e => { const v = e.target.closest('button')?.dataset.v; if (v) { setSetting('font', v); applyTheme(); } };
  document.addEventListener('keydown', e => {
    const mod = e.ctrlKey || e.metaKey;
    if (e.key === 'Escape') {
      const open = $$('.modal:not(.hidden)').filter(m => m.id !== 'promptModal');
      hideDrop();
      if (document.querySelector('.lightbox')) { document.querySelector('.lightbox').remove(); return; } // a .modal too, but removed, not hidden
      if (open.length) { open.forEach(m => m.classList.add('hidden')); return; }
      if (S.chat && S.streams.has(S.chat.id)) { stop(); return; }
      closeFloating(); const menus = ['#modelMenu', '#exportMenu', '#ctxMenu', '#plusMenu'].map(x => $(x)).filter(x => x && !x.classList.contains('hidden'));
      if (menus.length) menus.forEach(x => x.classList.add('hidden')); else if (panelOpen() && !e.target.closest('textarea')?.value) closeArtifact(true);
    }
    if (mod && e.shiftKey && e.key.toLowerCase() === 'o') { e.preventDefault(); newChat(); }
    if (mod && !e.shiftKey && e.key.toLowerCase() === 'k') { e.preventDefault(); setSidebar(true); $$('.seg-btn')[0].click(); $('#chatSearch').focus(); }
    if (mod && !e.shiftKey && e.key === '/') { e.preventDefault(); openModelMenu(); }
    if (mod && e.key === '.') { e.preventDefault(); setSidebar($('#app').classList.contains('collapsed')); }
  });

  window.addEventListener('hashchange', () => { const id = idFromHash(); if (id && id !== S.chat?.id) openChat(id); });
}

function lightbox(src) {
  const d = document.createElement('div');
  d.className = 'lightbox modal';
  const img = document.createElement('img');
  img.src = src;
  Object.assign(img.style, { maxWidth: '92vw', maxHeight: '90vh', borderRadius: '12px', boxShadow: 'var(--shadow-lg)' });
  d.append(img);
  d.onclick = () => d.remove();
  document.body.appendChild(d);
}

export const idFromHash = () => (location.hash.match(/^#\/c\/([A-Za-z0-9_-]+)/) || [])[1];
