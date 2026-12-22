import { autosize, updateSendBtn } from './composer.js';
import { queueContextMeter } from './context-meter.js';
import { S, saveSettings } from './state.js';
import { $, esc, ic, toast, uid } from './util.js';
import { curProv, currentModel, findModel, selectModel } from './models.js';
import { isLocal } from './provider-settings.js';

// Prompt library and slash menu

// ───────────────────────── prompt library ─────────────────────────
export const PH_RE = /\{\{[^}\n]*\}\}/g;
export const hasPlaceholder = text => /\{\{[^}\n]*\}\}/.test(text);
const SLASH_CMDS = [
  { cmd: '/image ', name: '/image', text: 'Generate an image locally (optional: --size 1024x1024 --steps 12)', submit: false },
  { cmd: '/music ', name: '/music', text: 'Generate music locally via ComfyUI ACE-Step 1.5 (optional: --duration 30 --bpm 110 --key "C minor" --steps 16)', submit: false },
  { cmd: '/compact', name: '/compact', text: 'Compact older turns in this chat in place' },
];
function slashItems(q) {
  q = (q || '').toLowerCase();
  const cmds = SLASH_CMDS.filter(c => !q || c.name.slice(1).includes(q) || c.text.toLowerCase().includes(q));
  const prompts = S.settings.prompts.filter(p => !q || p.name.toLowerCase().includes(q) || p.text.toLowerCase().includes(q));
  return [...cmds, ...prompts];
}
function renderSlash() {
  const m = $('#slashMenu'), its = S.slash.items;
  m.innerHTML = (its.length ? its.map((p, i) => `<button type="button" class="sl-item${i === S.slash.idx ? ' sel' : ''}" data-i="${i}"><b>${esc(p.name)}</b><span>${esc(p.text.replace(/\s+/g, ' ').slice(0, 100))}</span></button>`).join('')
    : '<div class="mm-empty">No matching prompts</div>')
    + `<div class="sl-foot"><button type="button" data-sl="save">${ic('plus')}Save message as prompt</button><button type="button" data-sl="manage">${ic('book')}Manage prompts…</button></div>`;
  $('.sl-item.sel', m)?.scrollIntoView({ block: 'nearest' });
}
export function openSlash(q) {
  S.slash = { open: true, items: slashItems(q), idx: 0 };
  const m = $('#slashMenu');
  m.classList.remove('hidden');
  // The menu opens upward from the composer: never let it grow past the top of the window.
  const room = m.parentElement.getBoundingClientRect().top - ($('#topbar')?.getBoundingClientRect().bottom || 0) - 16;
  m.style.maxHeight = Math.max(120, Math.min(340, room)) + 'px';
  renderSlash();
}
export function closeSlash() { S.slash.open = false; $('#slashMenu').classList.add('hidden'); }
export function nextPlaceholder(from) {
  const ta = $('#input'); PH_RE.lastIndex = from;
  const m = PH_RE.exec(ta.value); if (!m) return false;
  ta.setSelectionRange(m.index, m.index + m[0].length); return true;
}
function submitComposer() {
  const form = $('#composer');
  if (form?.requestSubmit) form.requestSubmit();
  else form?.dispatchEvent(new Event('submit', { cancelable: true }));
}
export function usePrompt(p, submit = true) {
  const ta = $('#input');
  if (p.cmd) {
    ta.value = p.cmd; autosize(); updateSendBtn(); closeSlash();
    if (submit && p.submit !== false) submitComposer();
    else { ta.focus(); ta.setSelectionRange(ta.value.length, ta.value.length); }
    return;
  }
  ta.value = p.text; autosize(); updateSendBtn(); closeSlash(); ta.focus();
  if (!nextPlaceholder(0)) ta.setSelectionRange(ta.value.length, ta.value.length);
}
export function slashKey(e) {
  if (!S.slash.open) return false;
  const n = S.slash.items.length;
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); if (n) { S.slash.idx = (S.slash.idx + (e.key === 'ArrowDown' ? 1 : n - 1)) % n; renderSlash(); } return true; }
  if (e.key === 'Tab') { e.preventDefault(); if (n) usePrompt(S.slash.items[S.slash.idx], false); return true; }
  if (e.key === 'Enter') {
    if (!n) { closeSlash(); return false; }
    e.preventDefault();
    usePrompt(S.slash.items[S.slash.idx], true);
    return true;
  }
  if (e.key === 'Escape') { e.preventDefault(); closeSlash(); return true; }
  return false;
}
export function renderPromptList() {
  const L = S.settings.prompts;
  $('#promptList').innerHTML = L.length ? L.map(p => `<div class="pl-row" data-id="${esc(p.id)}"><div class="pl-txt"><b>${esc(p.name)}</b><span>${esc(p.text.replace(/\s+/g, ' ').slice(0, 110))}</span></div>
    <button class="icon-btn sm" data-pl="edit" title="Edit">${ic('edit')}</button><button class="icon-btn sm" data-pl="del" title="Delete">${ic('trash')}</button></div>`).join('')
    : '<div class="muted small">No prompts yet.</div>';
}
export function openPrompts(seedText) {
  closeSlash(); S.plEdit = null;
  $('#plName').value = ''; $('#plText').value = seedText || ''; $('#plSave').textContent = 'Add prompt';
  renderPromptList(); $('#promptsModal').classList.remove('hidden');
  setTimeout(() => $('#plName').focus(), 20);
}
export function savePromptForm() {
  const name = $('#plName').value.trim(), text = $('#plText').value;
  if (!name || !text.trim()) { toast('A prompt needs a name and some text', true); return; }
  const ex = S.plEdit && S.settings.prompts.find(p => p.id === S.plEdit);
  if (ex) { ex.name = name; ex.text = text; } else S.settings.prompts.push({ id: uid(), name, text });
  saveSettings(); S.plEdit = null;
  $('#plName').value = ''; $('#plText').value = ''; $('#plSave').textContent = 'Add prompt';
  renderPromptList();
}

// System prompt panel and assistant profiles

// ───────────────────────── system prompt panel ─────────────────────────
export const presetById = id => S.settings.presets.find(p => p.id === id);
export function sysTarget() { return S.chat || S.draft; }
export function renderSystemPanel() {
  const sel = $('#presetSelect');
  sel.innerHTML = S.settings.presets.map(p => `<option value="${esc(p.id)}">${esc(p.name)}</option>`).join('') + `<option value="custom">Custom</option>`;
  sel.value = presetById(S.settings.presetId) ? S.settings.presetId : 'custom';
  const sp = $('#systemPrompt');
  if (sp !== document.activeElement && sp.value !== (S.settings.system || '')) sp.value = S.settings.system || '';
  $('#presetDel').disabled = !presetById(sel.value) || sel.value === 'default';
  $('#presetEdit').disabled = $('#presetDel').disabled;
  const p = presetById(S.settings.presetId), bits = [];
  if (p?.model) bits.push(`model ${p.model.id}`);
  if (p?.temperature != null) bits.push(`temperature ${p.temperature}`);
  $('#profileInfo').textContent = bits.length ? 'Profile also sets: ' + bits.join(' · ') : '';
  $('#profileInfo').classList.toggle('hidden', !bits.length);
}
// Model settings default system prompt: persists across chats and reloads.
export function setDefaultSystem(text) {
  S.settings.system = text;
  if (presetById(S.settings.presetId)?.prompt !== text) S.settings.presetId = 'custom';
  saveSettings();
  renderSystemPanel();
  queueContextMeter();
}

// A profile = a preset plus optional defaults. The model is only auto-selected if it is local (never silently go to the cloud).
export function applyProfile(p) {
  if (!p) return;
  if (p.model && isLocal(p.model.provider, p.model.id) && findModel(p.model.provider, p.model.id)) {
    if (!(S.streams.size && S.chat && S.streams.has(S.chat.id)) && (p.model.provider !== curProv() || p.model.id !== currentModel())) selectModel(p.model.provider, p.model.id);
  } else if (p.model) toast(`${p.model.id} isn't available — keeping the current model`);
}
export function openProfile(id) {
  const p = id ? presetById(id) : null;
  S.profileEdit = p ? p.id : null;
  $('#pfTitle').textContent = p ? 'Edit profile' : 'New profile';
  $('#pfName').value = p ? p.name : '';
  $('#pfPrompt').value = p ? p.prompt : ($('#systemPrompt').value || S.settings.system || '');
  const sel = $('#pfModel');
  sel.innerHTML = '<option value="">Keep whatever model is selected</option>' + S.models.filter(m => m.local).map(m => `<option value="${esc(m.provider)}|${esc(m.id)}">${esc(m.name || m.id)}</option>`).join('');
  if (p?.model && !S.models.some(m => m.local && m.provider === p.model.provider && m.id === p.model.id)) {
    // keep the assignment even while the model list is unavailable (Ollama not started yet)
    sel.insertAdjacentHTML('beforeend', `<option value="${esc(p.model.provider)}|${esc(p.model.id)}">${esc(p.model.id)} (unavailable)</option>`);
  }
  sel.value = p?.model ? `${p.model.provider}|${p.model.id}` : '';
  $('#pfTemp').value = p?.temperature ?? '';
  $('#profileModal').classList.remove('hidden');
  setTimeout(() => $('#pfName').focus(), 20);
}
export function saveProfile() {
  const name = $('#pfName').value.trim();
  if (!name) { toast('Give the profile a name', true); return; }
  const o = { name, prompt: $('#pfPrompt').value };
  const mv = $('#pfModel').value;
  if (mv) { const i = mv.indexOf('|'); o.model = { provider: mv.slice(0, i), id: mv.slice(i + 1) }; }
  const tv = $('#pfTemp').value.trim();
  const tn = Number(tv);
  if (tv !== '' && Number.isFinite(tn)) o.temperature = Math.min(2, Math.max(0, tn));
  let p = S.profileEdit && presetById(S.profileEdit);
  if (p) { delete p.model; delete p.temperature; Object.assign(p, o); }
  else { p = { id: uid(), ...o }; S.settings.presets.push(p); }
  S.settings.presetId = p.id; S.settings.system = p.prompt;
  saveSettings(); $('#profileModal').classList.add('hidden');
  renderSystemPanel(); applyProfile(p);
  queueContextMeter();
  toast('Profile saved');
}
