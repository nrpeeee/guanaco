import { S, setSetting } from './state.js';
import { api, toast, $, ask, esc, ic } from './util.js';
import { cancelLlamaBootRetry, checkHealth, detectOllamaImageModels, llamaFix, ollamaFix, loadCatalog, renderModelList, startLlamaBootRetry, updateModelUI } from './models.js';
import { openLlamaModels, openModels } from './local-models.js';
import { modelIcon } from './model-icons.js';

// Provider lookup helpers

// ───────────────────────── providers ─────────────────────────
export const provById = id => S.providers.find(p => p.id === (id || 'ollama'));
export const provName = id => {
  if (id === 'local-image') return 'Image server';
  if (id === 'local-music') return 'ACE Music';
  if (id === 'comfyui') return provById(id)?.name || 'ComfyUI';
  return provById(id)?.name || (id === 'ollama' || !id ? 'Ollama' : id);
};
// With a model, also whether that model runs here: Ollama passes its cloud models on to ollama.com.
export const isLocal = (id, model) => {
  if (id === 'local-image' || id === 'local-music') return true;
  if (model && (provById(id)?.kind || id || 'ollama') === 'ollama'
    && (/:(.*-)?cloud$/i.test(model) || S.models.find(m => m.provider === (id || 'ollama') && m.id === model)?.local === false)) return false;
  const p = provById(id); return p ? p.local : (!id || id === 'ollama' || id === 'comfyui');
};
export const provParams = id => {
  if (id === 'local-image' || id === 'local-music' || id === 'comfyui') return [];
  return provById(id)?.params || ['temperature', 'top_p', 'top_k', 'repeat_penalty', 'num_ctx', 'max_tokens', 'seed', 'keep_alive'];
};

export async function loadProviders(notify = false) {
  try {
    const r = await api('/providers');
    S.providers = r.providers || []; S.protection = r.protection || ''; S.lan = !!r.lan; S.guest = !!r.guest;
    return true;
  } catch (e) { if (notify) toast('Couldn\'t load providers: ' + e.message, true); return false; }
}

// Providers dialog (cloud and custom endpoints)

// ───────────────────────── Providers modal ─────────────────────────
export async function openProviders() {
  $('#providersModal').classList.remove('hidden');
  await loadProviders(true);
  renderProviders();
}

function provStatus(p) {
  if (p.blocked) return ['warn', 'Blocked (-lan)'];
  if (p.kind === 'ollama') return S.online ? ['ok', 'Connected'] : ['bad', 'Offline'];
  if (!p.enabled) return p.kind === 'llamacpp' && S.llama?.ok ? ['warn', 'Running, off'] : ['off', 'Off'];
  if (p.kind === 'llamacpp' && S.llama && !S.llama.ok) return ['bad', 'Offline'];
  if (p.needs_key && !p.key_set) return ['warn', 'Needs key'];
  if (S.catalogErrors[p.id]) return ['bad', 'Error'];
  return ['ok', 'On'];
}

function renderProviders() {
  $('#provLan').classList.toggle('hidden', !S.lan);
  // Only the host's own browser is told these: they hold the access key.
  $('#provLanUrls').textContent = S.lanUrls?.length ? `Other devices on this network can open: ${S.lanUrls.join('  or  ')}` : '';
  $('#addProv').classList.toggle('hidden', S.lan);
  $('#provProtection').innerHTML = `${ic('key')} ${esc(S.protection)} Keys are write-only: they're never sent back to the browser, and never included in exports or settings.json.`;
  $('#cloudHelpers').checked = !!S.settings.cloudHelpers;
  const ro = S.lan ? 'disabled' : '';
  $('#provList').innerHTML = S.providers.map(p => {
    const [cls, label] = provStatus(p);
    const keyRow = (p.kind === 'ollama' || p.kind === 'comfyui') ? '' : (p.key_set
      ? `<div class="pv-row"><span class="pv-lbl">${ic('key')}API key</span><span class="pv-key">${esc(p.key_hint)} <em>${p.key_source?.startsWith('env:') ? 'from ' + esc(p.key_source.slice(4)) : 'stored'}</em></span>
          ${p.key_source === 'stored' ? `<button class="btn sm" data-act="replace" ${ro}>Replace</button><button class="btn sm danger" data-act="unkey" ${ro}>Remove</button>` : `<button class="btn sm" data-act="replace" ${ro}>Override</button>`}</div>`
      : `<div class="pv-row"><span class="pv-lbl">${ic('key')}API key</span><input class="input" type="password" data-f="key" placeholder="${esc(keyPlaceholder(p.kind))}${p.needs_key ? '' : ' (optional)'}" autocomplete="off" ${ro}><button class="btn sm primary" data-act="savekey" ${ro}>Save</button></div>`);
    const urlRow = p.kind === 'ollama'
      ? `<div class="pv-row"><span class="pv-lbl">${ic('globe')}URL</span><code class="pv-url">${esc(p.base_url)}</code><span class="muted small">set with <code>-ollama</code></span></div>`
      : `<div class="pv-row"><span class="pv-lbl">${ic('globe')}Base URL</span><input class="input" data-f="base" value="${esc(p.base_url || '')}" placeholder="${esc(p.default_base || 'https://…/v1')}" ${ro}>${p.custom ? '' : '<span class="muted small">optional</span>'}</div>`;
    const comfyRows = p.kind !== 'comfyui' ? '' : `
        <div class="pv-row"><span class="pv-lbl">${ic('term')}Launch</span><input class="input mono-ish" data-comfy="cmd" value="${esc(S.settings.comfyuiCommand || '')}" placeholder="Auto-detect %LOCALAPPDATA%\\Comfy-Desktop (or custom path/command)" ${ro}></div>
        <details class="add-prov comfy-wf-details">
          <summary><span class="muted small">Workflow JSON overrides (defaults: <code>zimage_api.json</code> &amp; <code>acestep_api.json</code>)</span></summary>
          <div class="add-body">
            <div class="row between"><span class="muted small"><b>Z-Image-Turbo</b> (blank = built-in <code>zimage_api.json</code>)</span><button type="button" class="btn sm" data-comfy-reset="imgwf" ${ro}>Reset default</button></div>
            <textarea class="input mono-ish" rows="4" data-comfy="imgwf" placeholder="Paste custom ComfyUI API workflow JSON to override zimage_api.json…" ${ro}>${esc(S.settings.comfyuiImageWorkflow || '')}</textarea>
            <span class="pv-test small" data-comfy-msg="imgwf"></span>
            <div class="row between"><span class="muted small"><b>ACE-Step 1.5</b> (blank = built-in <code>acestep_api.json</code>)</span><button type="button" class="btn sm" data-comfy-reset="muswf" ${ro}>Reset default</button></div>
            <textarea class="input mono-ish" rows="4" data-comfy="muswf" placeholder="Paste custom ComfyUI API workflow JSON to override acestep_api.json…" ${ro}>${esc(S.settings.comfyuiMusicWorkflow || '')}</textarea>
            <span class="pv-test small" data-comfy-msg="muswf"></span>
          </div>
        </details>`;
    const cardIcon = p.kind === 'ollama' ? 'guanaco' : p.kind === 'comfyui' ? 'image' : (p.local ? 'chip' : 'cloud');
    return `<div class="prov-card ${p.local ? 'loc' : 'cld'}${p.enabled ? '' : ' disabled'}" data-id="${esc(p.id)}">
      <div class="pv-head">
        <span class="pv-ic">${ic(cardIcon)}</span>
        <div class="pv-title">${p.custom ? `<input class="pv-name" data-f="name" value="${esc(p.name)}" ${ro}>` : `<b>${esc(p.name)}</b>`}
          <span class="pv-tags"><span class="tag ${p.local ? 'loc' : 'cld'}">${p.local ? 'Local' : 'Cloud'}</span>${p.kind === 'comfyui' ? '<span class="tag">Z-Image-Turbo · ACE-Step 1.5</span>' : ''}${p.custom ? '<span class="tag">OpenAI-compatible</span>' : ''}<span class="pill ${cls}">${label}</span></span></div>
        <div class="grow"></div>
        ${p.kind === 'ollama' ? `${S.online ? '' : '<button class="btn sm" data-act="ollamafix">Detect / start</button>'}<button class="btn sm" data-act="ollamamodels">Manage models</button>` : p.kind === 'llamacpp' ? `${S.llama?.ok ? '' : '<button class="btn sm" data-act="llamafix" ' + ro + '>Detect</button>'}<button class="btn sm" data-act="llamamodels">Models</button><input type="checkbox" class="switch" data-act="toggle" title="Enable" ${p.enabled ? 'checked' : ''} ${ro}>` : `<input type="checkbox" class="switch" data-act="toggle" title="Enable" ${p.enabled ? 'checked' : ''} ${ro}>`}
      </div>
      <div class="pv-body">
        ${urlRow}${keyRow}${comfyRows}
        <div class="pv-row end"><span class="pv-test muted small" data-test></span>
          ${p.custom ? `<button class="btn sm danger" data-act="remove" ${ro}>Remove endpoint</button>` : ''}
          <button class="btn sm" data-act="test" ${ro}>${ic('zap')}Test connection</button></div>
      </div></div>`;
  }).join('');
  renderImageGenSettings();
}
const keyPlaceholder = k => ({ openai: 'sk-…', anthropic: 'sk-ant-…', gemini: 'AIza…' }[k] || 'API key');

export function renderImageGenSettings() {
  const sel = $('#imgGenProvider');
  if (!sel) return;
  const comfy = provById('comfyui');
  const comfyBase = comfy?.base_url || comfy?.default_base || 'http://127.0.0.1:8188';
  const localCustom = S.providers.filter(p => p.enabled && p.local && p.kind === 'openai-compatible');
  const opts = [
    ['auto', 'Auto-detect (ComfyUI, Ollama, or local server)'],
    ['comfyui', `ComfyUI — Z-Image-Turbo (${comfyBase})`],
    ['ollama', 'Ollama (local image model)'],
    ['local-image', 'Local OpenAI-compatible server (sd-server / Forge / SwarmUI)'],
    ...localCustom.map(p => [p.id, `${p.name} (${p.base_url || 'local'})`]),
  ];
  sel.innerHTML = opts.map(([v, l]) => `<option value="${esc(v)}">${esc(l)}</option>`).join('');
  const cur = S.settings.imageGenProvider || 'auto';
  sel.value = opts.some(([v]) => v === cur) ? cur : 'auto';

  const showUrl = sel.value === 'local-image' || sel.value === 'auto';
  $('#imgGenUrlRow').classList.toggle('hidden', !showUrl);
  $('#imgGenPresets').classList.toggle('hidden', !showUrl || S.lan);

  const urlIn = $('#imgGenUrl');
  if (urlIn !== document.activeElement) urlIn.value = S.settings.imageGenUrl || '';
  urlIn.disabled = !!S.lan;

  const modelIn = $('#imgGenModel');
  if (modelIn !== document.activeElement) modelIn.value = S.settings.imageGenModel || '';
  modelIn.placeholder = sel.value === 'comfyui'
    ? 'Built-in Z-Image-Turbo workflow (zimage_api.json)'
    : sel.value === 'local-image'
      ? 'Optional model name (leave blank for sd-server default)'
      : 'Auto-detect Ollama image model (or enter model name)';

  const detected = S.models.filter(m => m.provider === 'ollama' && m.image_gen);
  const allLocal = S.models.filter(m => m.local);
  const dl = $('#imgGenModelList');
  if (dl) {
    const names = [...new Set([...detected.map(m => m.id), ...allLocal.map(m => m.id)])];
    dl.innerHTML = names.map(id => `<option value="${esc(id)}"></option>`).join('');
  }

  const sizeSel = $('#imgGenSize');
  if (sizeSel) sizeSel.value = S.settings.imageGenSize ?? '1024x1024';
  const stepsIn = $('#imgGenSteps');
  if (stepsIn && stepsIn !== document.activeElement) stepsIn.value = S.settings.imageGenSteps || '';

  const detEl = $('#imgGenDetected');
  if (detEl) {
    if (sel.value === 'comfyui' || (sel.value === 'auto' && comfy?.enabled)) {
      detEl.className = 'pv-test small ok';
      detEl.textContent = `ComfyUI (Z-Image-Turbo) at ${comfyBase}`;
    } else if (detected.length) {
      detEl.className = 'pv-test small ok';
      detEl.innerHTML = `Ollama image models: ${detected.map(m => `<span class="pv-mchip">${modelIcon(m.id)}${esc(m.id)}</span>`).join(' ')}`;
    } else if (S.settings.imageGenUrl) {
      detEl.className = 'pv-test muted small';
      detEl.textContent = `Local image server: ${S.settings.imageGenUrl}`;
    } else {
      detEl.className = 'pv-test muted small';
      detEl.textContent = 'No Ollama image models detected yet';
    }
  }
}

async function providerAction(card, act, el, { skipCatalog = false } = {}) {
  if (!card) return; // the dialog closed or the list failed to load
  const id = card.dataset.id;
  const testOut = $('[data-test]', card);
  let toggledLlamaOn = false;
  try {
    if (act === 'toggle') {
      const isLlama = provById(id)?.kind === 'llamacpp';
      await api(`/providers/${id}`, { method: 'PUT', body: JSON.stringify({ enabled: el.checked }) });
      if (isLlama) {
        if (el.checked) toggledLlamaOn = true;
        else cancelLlamaBootRetry();
        await checkHealth();
      }
    }
    if (act === 'savekey') {
      const key = $('[data-f=key]', card).value.trim(); if (!key) return;
      await api(`/providers/${id}/key`, { method: 'PUT', body: JSON.stringify({ key }) });
      toast('Key saved — testing…');
      await loadProviders(); renderProviders();
      const catalog = loadCatalog(true); // refresh the model list while the test runs
      await providerAction($(`.prov-card[data-id="${CSS.escape(id)}"]`), 'test', null, { skipCatalog: true });
      return catalog;
    }
    if (act === 'replace') {
      const key = await ask({ title: 'Replace API key', msg: `New key for ${provName(id)}. The old one is overwritten.`, value: '' });
      if (!key?.trim()) return;
      await api(`/providers/${id}/key`, { method: 'PUT', body: JSON.stringify({ key: key.trim() }) });
      toast('Key replaced');
    }
    if (act === 'unkey') {
      if (!await ask({ title: 'Remove API key?', msg: `${provName(id)} will stop working until you add a key again.`, input: false, okText: 'Remove', danger: true })) return;
      await api(`/providers/${id}/key`, { method: 'DELETE' });
    }
    if (act === 'remove') {
      if (!await ask({ title: 'Remove endpoint?', msg: `${provName(id)} and its stored key will be deleted. Chats are kept.`, input: false, okText: 'Remove', danger: true })) return;
      await api(`/providers/${id}`, { method: 'DELETE' });
    }
    if (act === 'test') {
      testOut.className = 'pv-test muted small'; testOut.innerHTML = '<span class="spinner"></span>Testing…';
      const r = await api(`/providers/${id}/test`, { method: 'POST' });
      testOut.className = 'pv-test small ' + (r.ok ? 'ok' : 'bad');
      testOut.textContent = r.ok ? `✓ ${r.models} models · ${r.ms} ms` : `✗ ${r.error}`;
      if (r.ok && !skipCatalog) loadCatalog(true);
      return;
    }
    if (act === 'ollamafix') { await ollamaFix(); await loadProviders(); renderProviders(); return; }
    if (act === 'llamafix') { await llamaFix(); await loadProviders(); renderProviders(); return; }
    if (act === 'llamamodels') { $('#providersModal').classList.add('hidden'); openLlamaModels(); return; }
    if (act === 'ollamamodels') { $('#providersModal').classList.add('hidden'); openModels(); return; }
  } catch (e) { toast(e.message, true); }
  await loadProviders(); renderProviders(); await loadCatalog(true);
  if (toggledLlamaOn) startLlamaBootRetry();
}

async function saveProviderField(card, field, value) {
  const id = card.dataset.id;
  try {
    await api(`/providers/${id}`, { method: 'PUT', body: JSON.stringify(field === 'base' ? { base_url: value } : { name: value }) });
    await loadProviders(); renderProviders(); loadCatalog(true);
    toast('Saved');
  } catch (e) { toast(e.message, true); }
}

async function addProvider() {
  const name = $('#newProvName').value.trim(), base_url = $('#newProvUrl').value.trim(), key = $('#newProvKey').value.trim();
  if (!base_url) { toast('Base URL is required', true); return; }
  try {
    const v = await api('/providers', { method: 'POST', body: JSON.stringify({ name, base_url, key }) });
    ['#newProvName', '#newProvUrl', '#newProvKey'].forEach(s => $(s).value = '');
    $('#addProv').open = false;
    await loadProviders(); renderProviders();
    await providerAction($(`.prov-card[data-id="${CSS.escape(v.id)}"]`), 'test');
  } catch (e) { toast(e.message, true); }
}

export function bindProviders() {
  $('#provList').addEventListener('click', e => {
    const rst = e.target.closest('[data-comfy-reset]');
    if (rst) {
      const k = rst.dataset.comfyReset;
      const card = rst.closest('.prov-card');
      const ta = $(`[data-comfy="${k}"]`, card);
      const msg = $(`[data-comfy-msg="${k}"]`, card);
      if (ta) ta.value = '';
      if (msg) { msg.className = 'pv-test small ok'; msg.textContent = 'Reset to built-in default workflow'; }
      setSetting(k === 'imgwf' ? 'comfyuiImageWorkflow' : 'comfyuiMusicWorkflow', '');
      return;
    }
    const b = e.target.closest('[data-act]'); if (!b || b.type === 'checkbox') return;
    providerAction(b.closest('.prov-card'), b.dataset.act, b);
  });
  $('#provList').addEventListener('input', e => {
    const ck = e.target.dataset?.comfy;
    if (!ck) return;
    if (ck === 'cmd') {
      setSetting('comfyuiCommand', e.target.value.trim());
      return;
    }
    if (ck === 'imgwf' || ck === 'muswf') {
      const card = e.target.closest('.prov-card');
      const msg = $(`[data-comfy-msg="${ck}"]`, card);
      const raw = e.target.value.trim();
      const settingKey = ck === 'imgwf' ? 'comfyuiImageWorkflow' : 'comfyuiMusicWorkflow';
      if (!raw) {
        if (msg) { msg.className = 'pv-test muted small'; msg.textContent = ''; }
        setSetting(settingKey, '');
        return;
      }
      try {
        const parsed = JSON.parse(raw);
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('Workflow JSON must be an object');
        if (msg) { msg.className = 'pv-test small ok'; msg.textContent = `Valid JSON (${Object.keys(parsed).length} nodes)`; }
        setSetting(settingKey, raw);
      } catch (err) {
        if (msg) { msg.className = 'pv-test small bad'; msg.textContent = 'Invalid JSON: ' + err.message; }
      }
    }
  });
  $('#provList').addEventListener('change', e => {
    const b = e.target.closest('input[type=checkbox][data-act]');
    if (b) providerAction(b.closest('.prov-card'), b.dataset.act, b);
  });
  $('#provList').addEventListener('keydown', e => {
    const f = e.target.dataset?.f; if (e.key !== 'Enter' || !f) return;
    const card = e.target.closest('.prov-card');
    if (f === 'key') providerAction(card, 'savekey');
    else e.target.blur();
  });
  $('#provList').addEventListener('focusout', e => {
    const f = e.target.dataset?.f; if (f !== 'base' && f !== 'name') return;
    const card = e.target.closest('.prov-card'), p = provById(card.dataset.id);
    const v = e.target.value.trim(), cur = f === 'base' ? (p.base_url || '') : p.name;
    if (v !== cur) saveProviderField(card, f, v);
  });
  $('#provPresets').onclick = e => {
    const b = e.target.closest('button'); if (!b) return;
    $('#newProvName').value = b.dataset.n; $('#newProvUrl').value = b.dataset.u;
    $('#newProvKey').focus();
  };
  $('#newProvAdd').onclick = addProvider;
  $('#cloudHelpers').onchange = e => setSetting('cloudHelpers', e.target.checked);

  // Local image generation settings
  const imgProv = $('#imgGenProvider');
  if (imgProv) {
    imgProv.onchange = e => {
      setSetting('imageGenProvider', e.target.value);
      renderImageGenSettings();
      renderModelList();
      updateModelUI();
    };
    $('#imgGenPresets').onclick = e => {
      const b = e.target.closest('button'); if (!b) return;
      if (b.dataset.p === 'comfyui') {
        setSetting('imageGenProvider', 'comfyui');
        renderImageGenSettings();
        renderModelList();
        updateModelUI();
        toast('Set image generation backend to ComfyUI (Z-Image-Turbo)');
        return;
      }
      setSetting('imageGenProvider', 'local-image');
      setSetting('imageGenUrl', b.dataset.u || '');
      if (b.dataset.m !== undefined) setSetting('imageGenModel', b.dataset.m);
      renderImageGenSettings();
      renderModelList();
      updateModelUI();
      toast(`Set local image server to ${b.textContent}`);
    };
    $('#imgGenUrl').oninput = e => {
      setSetting('imageGenUrl', e.target.value.trim());
      renderModelList();
      updateModelUI();
    };
    $('#imgGenModel').oninput = e => {
      setSetting('imageGenModel', e.target.value.trim());
      renderModelList();
      updateModelUI();
    };
    $('#imgGenSize').onchange = e => setSetting('imageGenSize', e.target.value);
    $('#imgGenSteps').oninput = e => {
      const v = e.target.value.trim();
      const n = Number(v);
      setSetting('imageGenSteps', v === '' || !Number.isFinite(n) ? '' : String(Math.max(1, Math.min(200, Math.round(n)))));
    };
    $('#imgGenDetectBtn').onclick = async () => {
      const out = $('#imgGenDetected');
      out.className = 'pv-test muted small';
      out.innerHTML = '<span class="spinner"></span>Checking Ollama models via /api/show…';
      try {
        const found = await detectOllamaImageModels(true);
        renderImageGenSettings();
        toast(found.length ? `Found ${found.length} Ollama image model${found.length === 1 ? '' : 's'}` : 'No Ollama image-capable models found');
      } catch (e) {
        out.className = 'pv-test small bad';
        out.textContent = e.message || 'Detection failed';
      }
    };
  }
}
