// Native desktop bridge (Wails v3). Safe no-op in browser mode and for -lan guests.
import { api, fmtBytes, toast } from './util.js';

let isNative = false;
let osDark = null;

export const isNativeDesktop = () => isNative;
export const nativeDarkMode = () => (isNative ? osDark : null);

export async function initNative({ onNewChat, onThemeChange, onFilesDropped } = {}) {
  try {
    const caps = await api('/native/capabilities');
    isNative = !!caps?.native;
    if (!isNative) return false;
    osDark = !!caps.darkMode;
  } catch {
    return false;
  }

  window.addEventListener('guanaco:theme-changed', e => {
    osDark = !!e.detail?.dark;
    onThemeChange?.(osDark);
  });

  window.addEventListener('guanaco:new-chat', () => {
    onNewChat?.();
  });

  window.addEventListener('guanaco:files-dropped', e => {
    onFilesDropped?.(Array.isArray(e.detail) ? e.detail : []);
  });

  // Open external http(s) links in the OS default browser instead of leaving the WebView.
  document.addEventListener('click', e => {
    const a = e.target.closest('a[href]');
    if (!a || a.hasAttribute('download')) return;
    let u;
    try { u = new URL(a.getAttribute('href'), location.href); } catch { return; }
    if ((u.protocol === 'http:' || u.protocol === 'https:') && u.origin !== location.origin) {
      e.preventDefault();
      api('/native/open-url', { method: 'POST', body: JSON.stringify({ url: u.href }) }).catch(() => { });
    }
  });

  return true;
}

export const nativePickFiles = ({ title = 'Open file', filters = [], multiple = true } = {}) =>
  api('/native/pick-files', { method: 'POST', body: JSON.stringify({ title, filters, multiple }) });

export const nativePickFolder = ({ title = 'Select folder', defaultDir = '', includeFiles = true } = {}) =>
  api('/native/pick-dir', { method: 'POST', body: JSON.stringify({ title, defaultDir, includeFiles }) });

const MIME_BY_EXT = {
  png: 'image/png', jpg: 'image/jpeg', jpeg: 'image/jpeg', gif: 'image/gif',
  webp: 'image/webp', bmp: 'image/bmp', svg: 'image/svg+xml',
  mp3: 'audio/mpeg', wav: 'audio/wav',
  pdf: 'application/pdf', json: 'application/json', zip: 'application/zip',
  md: 'text/markdown', txt: 'text/plain', csv: 'text/csv',
};
const guessMime = name => {
  const ext = String(name || '').split('.').pop().toLowerCase();
  return MIME_BY_EXT[ext] || '';
};

// Reads user-approved file tokens from the local server into browser File objects.
// Files that are too large or can't be read are left out, and the user is told which.
export const PICKED_MAX = 50 << 20, PICKED_ARCHIVE_MAX = 512 << 20; // the server takes backups and imports up to 512 MB
export async function pickedToFiles(pickedList, maxSize = PICKED_MAX) {
  const out = [], tooLarge = [], unread = [];
  for (const it of pickedList || []) {
    if (!it?.token) { unread.push(it?.name || 'file'); continue; }
    if (typeof it.size === 'number' && it.size > maxSize) { tooLarge.push(it.name); continue; }
    try {
      const r = await fetch('/api/native/file/' + encodeURIComponent(it.token), {
        headers: { 'X-Guanaco': '1' },
      });
      if (!r.ok) { unread.push(it.name); continue; }
      const blob = await r.blob();
      const type = (blob.type && blob.type !== 'application/octet-stream') ? blob.type : guessMime(it.name);
      const file = new File([blob], it.name, { type });
      out.push({ file, rel: it.rel || it.name, path: it.path || '' });
    } catch { unread.push(it.name); }
  }
  const names = l => l.slice(0, 3).join(', ') + (l.length > 3 ? ` and ${l.length - 3} more` : '');
  if (tooLarge.length) toast(`${names(tooLarge)}: files up to ${fmtBytes(maxSize)}`, true);
  if (unread.length) toast(`${names(unread)}: couldn't read ${unread.length === 1 ? 'it' : 'them'}`, true);
  return out;
}

export const nativeSaveText = (defaultName, content, filters = [], title = 'Save file') =>
  api('/native/save-file', { method: 'POST', body: JSON.stringify({ title, defaultName, filters, content }) });

// Returns null if the blob exceeds ~45 MB so callers can fall back to browser download
// (matches the 64 MB JSON body limit after base64 expansion).
const MAX_BASE64_BLOB = 45 << 20;
function blobToBase64(blob) {
  return new Promise((resolve, reject) => {
    const fr = new FileReader();
    fr.onload = () => resolve(String(fr.result).split(',')[1] || '');
    fr.onerror = () => reject(fr.error || new Error('could not read file data'));
    fr.readAsDataURL(blob);
  });
}
export async function nativeSaveBlob(defaultName, blob, filters = [], title = 'Save file') {
  if (blob.size > MAX_BASE64_BLOB) return null;
  const contentBase64 = await blobToBase64(blob);
  return api('/native/save-file', { method: 'POST', body: JSON.stringify({ title, defaultName, filters, contentBase64 }) });
}

export function nativeNotify(id, title, body) {
  if (!isNative) return;
  api('/native/notify', {
    method: 'POST',
    body: JSON.stringify({ id: String(id || ''), title: String(title || 'Guanaco'), body: String(body || '').slice(0, 240) }),
  }).catch(() => { });
}