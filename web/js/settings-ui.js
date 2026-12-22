import { saveSoon } from './chats.js';
import { queueContextMeter } from './context-meter.js';
import { updateModelUI } from './models.js';
import { paramOf, S, DEFAULT_PARAMS, saveSettings, setSetting } from './state.js';
import { sysTarget } from './prompts.js';
import { $, $$, toast } from './util.js';
import { greeting } from './render.js';
import { nativeDarkMode } from './native.js';

export function setParam(k, v) {
  const t = sysTarget(), p = { ...t.params };
  if (v === '' || v == null) delete p[k]; else p[k] = Number(v);
  t.params = p;
  if (S.chat) saveSoon(S.chat);
  queueContextMeter();
}
export const ctxSetting = chat => Number(paramOf(chat || S.draft, 'num_ctx')) || 0;

// Preferences dialog bindings

// ───────────────────────── settings binding ─────────────────────────
export function applyTheme() {
  const t = S.settings.theme;
  const osDark = nativeDarkMode();
  if (t === 'system') {
    if (osDark !== null) document.documentElement.dataset.theme = osDark ? 'dark' : 'light';
    else delete document.documentElement.dataset.theme;
  } else {
    document.documentElement.dataset.theme = t;
  }
  try { localStorage.setItem('Guanaco.theme', JSON.stringify(t)); localStorage.setItem('Guanaco.font', JSON.stringify(S.settings.font || '')); } catch { }
  document.documentElement.dataset.font = S.settings.font;
  const dark = t === 'system' ? (osDark ?? matchMedia('(prefers-color-scheme: dark)').matches) : t === 'dark';
  document.querySelector('meta[name="theme-color"]')?.setAttribute('content', dark ? '#141415' : '#FAFAFA');
  $$('#themeSel button').forEach(b => b.classList.toggle('on', b.dataset.v === t));
  $$('#fontSel button').forEach(b => b.classList.toggle('on', b.dataset.v === S.settings.font));
}

export const renderThinkMode = () => $$('#thinkMode button').forEach(b => b.classList.toggle('on', b.dataset.v === S.settings.thinkMode));

const EXAMPLE_JSON_SCHEMA = JSON.stringify({
  type: 'object',
  properties: {
    summary: { type: 'string' },
    items: { type: 'array', items: { type: 'string' } },
  },
  required: ['summary', 'items'],
  additionalProperties: false,
}, null, 2);

export function parseJsonSchema(raw) {
  const s = typeof raw === 'string' ? raw.trim() : '';
  if (!s) return { ok: true, empty: true, value: null };
  try {
    const val = JSON.parse(s);
    if (!val || typeof val !== 'object' || Array.isArray(val)) {
      return { ok: false, empty: false, error: 'Must be a JSON object' };
    }
    return { ok: true, empty: false, value: val };
  } catch (e) {
    return { ok: false, empty: false, error: 'Invalid JSON' };
  }
}

function updateJsonSchemaUI() {
  const el = $('#jsonSchema'), st = $('#jsonSchemaStatus');
  if (!el || !st) return;
  const res = parseJsonSchema(el.value);
  el.classList.toggle('bad', !res.ok);
  st.classList.toggle('bad', !res.ok);
  st.classList.toggle('ok', res.ok && !res.empty);
  st.textContent = res.empty ? 'optional' : (res.ok ? 'valid' : res.error);
}

export function bindSettings() {
  const p = S.settings.params;
  const sliders = [['temperature', 'tempOut', 'temperature'], ['topP', 'topPOut', 'top_p'], ['topK', 'topKOut', 'top_k'], ['repeatPenalty', 'repeatOut', 'repeat_penalty']];
  for (const [id, out, key] of sliders) {
    const el = $('#' + id); el.value = p[key]; $('#' + out).textContent = p[key];
    el.oninput = () => { p[key] = Number(el.value); $('#' + out).textContent = el.value; saveSettings(); };
  }
  $('#numCtx').value = String(p.num_ctx || 0);
  $('#numCtx').onchange = e => { p.num_ctx = Number(e.target.value); saveSettings(); queueContextMeter(); };
  $('#numPredict').value = p.num_predict; $('#numPredict').oninput = e => { p.num_predict = e.target.value; saveSettings(); };
  $('#seed').value = p.seed; $('#seed').oninput = e => { p.seed = e.target.value; saveSettings(); };
  $('#keepAlive').value = S.settings.keepAlive; $('#keepAlive').onchange = e => setSetting('keepAlive', e.target.value);
  $('#resetParams').onclick = () => { S.settings.params = { ...DEFAULT_PARAMS }; saveSettings(); bindSettings(); toast('Parameters reset'); };

  const jsEl = $('#jsonSchema');
  if (jsEl) {
    jsEl.value = S.settings.jsonSchema || '';
    updateJsonSchemaUI();
    jsEl.oninput = () => { setSetting('jsonSchema', jsEl.value); updateJsonSchemaUI(); };
    $('#jsonSchemaPreset').onclick = () => { jsEl.value = EXAMPLE_JSON_SCHEMA; setSetting('jsonSchema', jsEl.value); updateJsonSchemaUI(); };
    $('#jsonSchemaClear').onclick = () => { jsEl.value = ''; setSetting('jsonSchema', ''); updateJsonSchemaUI(); };
  }

  renderThinkMode(); $('#thinkMode').onclick = e => { const v = e.target.closest('button')?.dataset.v; if (v) { setSetting('thinkMode', v); renderThinkMode(); updateModelUI(); } };
  $('#expandThinking').checked = S.settings.expandThinking; $('#expandThinking').onchange = e => setSetting('expandThinking', e.target.checked);

  $('#searchRewrite').checked = S.settings.searchRewrite; $('#searchRewrite').onchange = e => setSetting('searchRewrite', e.target.checked);
  $('#searchResults').value = String(S.settings.searchResults); $('#searchResults').onchange = e => setSetting('searchResults', Number(e.target.value));
  $('#searchEngine').value = S.settings.searchEngine;
  $('#searxUrl').classList.toggle('hidden', S.settings.searchEngine !== 'searxng');
  $('#searchEngine').onchange = e => { setSetting('searchEngine', e.target.value); $('#searxUrl').classList.toggle('hidden', e.target.value !== 'searxng'); };
  $('#searxUrl').value = S.settings.searxUrl; $('#searxUrl').oninput = e => setSetting('searxUrl', e.target.value.trim());
  $('#searchToggle').classList.toggle('on', S.settings.searchOn);
  $('#ragCloud').checked = !!S.settings.ragCloud; $('#ragCloud').onchange = e => setSetting('ragCloud', e.target.checked);

  $('#userName').value = S.settings.userName; $('#userName').oninput = e => { setSetting('userName', e.target.value); $('#greeting').innerHTML = greeting(); };
  $('#autoTitle').checked = S.settings.autoTitle; $('#autoTitle').onchange = e => setSetting('autoTitle', e.target.checked);
  $('#artifactsAuto').checked = S.settings.artifactsAuto; $('#artifactsAuto').onchange = e => setSetting('artifactsAuto', e.target.checked);
  $('#enterSends').checked = S.settings.enterSends; $('#enterSends').onchange = e => setSetting('enterSends', e.target.checked);
  applyTheme();
}
