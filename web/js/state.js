// Shared state object S, defaults and settings persistence
import { api, debounce, toast } from './util.js';

// ───────────────────────── state ─────────────────────────
export const DEFAULT_PRESETS = [
  { id: 'default', name: 'Default', prompt: '' },
  { id: 'code', name: 'Coding assistant', prompt: 'You are an expert software engineer fluent in C, Go, Python, Rust and Bash. Give correct, idiomatic, production-quality code. Prefer complete runnable examples, explain non-obvious decisions briefly, and point out edge cases, undefined behavior and memory-safety issues.' },
  { id: 'sec', name: 'Security researcher', prompt: 'You are a senior security researcher specializing in embedded/IoT firmware, reverse engineering, and network protocols. Be technically precise, reference CWE classes where relevant, and reason step by step about attack surface, root cause, and mitigations.' },
  { id: 'concise', name: 'Concise', prompt: 'Answer as concisely as possible. No preamble, no summaries, no filler. Use code or bullet points only when they are clearer than prose.' },
];
export const DEFAULT_PROMPTS = [
  { id: 'p-review', name: 'Code review', text: 'Review this code for bugs, security issues and readability. List problems by severity, then show a fixed version:\n\n{{paste code}}' },
  { id: 'p-explain', name: 'Explain simply', text: 'Explain {{topic}} step by step, as if to someone smart who is new to it. Finish with one concrete example.' },
  { id: 'p-summary', name: 'Summarize', text: 'Summarize the following in five bullet points, then give a one-sentence takeaway:\n\n{{text}}' },
  { id: 'p-rewrite', name: 'Rewrite clearer', text: 'Rewrite this so it is clear and concise, keeping my meaning and tone. Show only the rewrite:\n\n{{text}}' },
  { id: 'p-translate', name: 'Translate', text: 'Translate the following into {{language}}. Keep formatting and technical terms intact:\n\n{{text}}' },
  { id: 'p-commit', name: 'Commit message', text: 'Write a conventional-commit message (subject under 72 chars, then a short body) for this diff:\n\n{{diff}}' },
];
export const DEFAULT_PARAMS = { temperature: 0.7, top_p: 0.9, top_k: 40, repeat_penalty: 1.1, num_ctx: 16384, num_predict: '', seed: '' };
export const PARAM_LABELS = { temperature: 'temperature', top_p: 'top-p', top_k: 'top-k', repeat_penalty: 'repeat penalty', num_ctx: 'context window', max_tokens: 'max tokens', seed: 'seed', keep_alive: 'keep-alive' };
export const DEFAULTS = {
  provider: 'ollama', model: '', userName: '', theme: 'dark', font: 'sans', autoTitle: true, enterSends: true,
  params: { ...DEFAULT_PARAMS }, keepAlive: '', jsonSchema: '', thinkMode: 'auto', expandThinking: false,
  searchOn: false, searchRewrite: true, searchResults: 4, searchEngine: 'duckduckgo', searxUrl: '',
  toolsOn: false, toolsAllow: [],
  ttsAuto: false, ttsMode: 'wasm', ttsOnline: false, ttsUrl: 'http://127.0.0.1:8880', ttsModel: 'kokoro', ttsVoice: '', ttsRate: 1, sttMode: 'off', whisperUrl: 'http://127.0.0.1:8081', whisperStyle: 'inference', whisperModel: '', sttLang: '',
  imageGenProvider: 'auto', imageGenUrl: '', imageGenModel: '', imageGenSize: '1024x1024', imageGenSteps: '',
  musicGenProvider: 'comfyui', musicGenUrl: '', musicGenModel: '', musicGenDuration: '', musicGenSteps: '',
  comfyuiCommand: '', comfyuiImageWorkflow: '', comfyuiMusicWorkflow: '',
  ragOn: false, ragProvider: 'ollama', ragModel: 'nomic-embed-text', ragK: 5, ragCloud: false,
  presets: DEFAULT_PRESETS, prompts: DEFAULT_PROMPTS, system: '', presetId: 'default', modelSystems: {}, sidebarCollapsed: false, artifactsAuto: true, artWidth: .45, cloudHelpers: false, lastLocal: null,
};

export const S = {
  settings: structuredClone(DEFAULTS),
  settingsLoaded: false, // saving stays off until the saved settings were read, or defaults would replace them
  providers: [],       // from /api/providers
  protection: '',
  lan: false,
  guest: false,        // -lan, and this browser is not on the computer running Guanaco
  models: [],          // unified catalog entries {provider,id,name,local,...}
  catalogErrors: {},
  caps: {},            // "provider|model" -> {capabilities, details, ctx}
  chats: [],
  cache: new Map(),
  chat: null,
  draft: { system: '', params: {} },
  streams: new Map(),
  pending: [],
  online: null, // null until the first health check answers
  modelQuery: '',
  slash: { open: false, items: [], idx: 0 },
  rag: { docs: [], busy: null },
  mcp: { servers: [], waiters: new Map(), edit: null, locked: false, loaded: false, self: '' },
  speak: { id: null },
  mic: { rec: null, state: 'idle', timer: 0 },
  profileEdit: null,
  menuFor: 'main',       // which button the model menu is choosing for: 'main' | 'cmp'
  cmp: { on: false, provider: '', model: '' },   // side-by-side compare (session only)
  shutdownToken: '',
};

// A generation setting: the chat's own value if it has one, else the one from Settings.
const isSet = v => v !== '' && v != null && !isNaN(v);
export const paramOf = (chat, k) => isSet(chat?.params?.[k]) ? chat.params[k] : S.settings.params[k];
export const hasOwnParam = (chat, k) => isSet(chat?.params?.[k]);

// Effective system prompt: chat override -> per-model override -> global default -> selected preset.
export const systemOf = (chat, provider = S.settings.provider, model = S.settings.model) => {
  const own = typeof chat?.system === 'string' ? chat.system.trim() : '';
  if (own) return own;
  const ms = S.settings.modelSystems;
  if (ms && typeof ms === 'object' && model) {
    const prov = provider || 'ollama';
    const byKey = typeof ms[prov + '|' + model] === 'string' ? ms[prov + '|' + model].trim() : '';
    if (byKey) return byKey;
    const byModel = typeof ms[model] === 'string' ? ms[model].trim() : '';
    if (byModel) return byModel;
  }
  const globalSys = typeof S.settings.system === 'string' ? S.settings.system.trim() : '';
  if (globalSys) return globalSys;
  const pid = S.settings.presetId;
  if (pid && pid !== 'default' && pid !== 'custom') {
    const p = S.settings.presets?.find(x => x.id === pid);
    if (typeof p?.prompt === 'string' && p.prompt.trim()) return p.prompt.trim();
  }
  return '';
};

// keepalive lets a request outlive the page, but browsers refuse such a request over 64 KB, which a
// prompt library can reach. So it is used only when the page is going away, and only when it fits.
let leaving = false;
const putSettings = () => {
  const body = JSON.stringify(S.settings);
  return api('/settings', { method: 'PUT', body, keepalive: leaving && new Blob([body]).size < 60 << 10 })
    .catch(e => { toast('Couldn\'t save settings: ' + e.message, true); });
};
export const saveSettings = debounce(() => S.settingsLoaded ? putSettings() : toast('Settings not saved: the saved settings could not be loaded', true), 400);
// Don't lose a change made just before the tab is hidden or closed.
const flushLeaving = () => { leaving = true; saveSettings.flush(); leaving = false; }; // the request is built synchronously
document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'hidden') flushLeaving(); });
window.addEventListener('pagehide', flushLeaving);
export function setSetting(k, v) { S.settings[k] = v; saveSettings(); }
