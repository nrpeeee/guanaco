// Chat export and import, backup and restore
import { loadChats, refreshCache, removeChat, renderChatList } from './chats.js';
import { newChat } from './nav.js';
import { S } from './state.js';
import { $, $$, api, ask, copyText, fmtBytes, toast } from './util.js';
import { isNativeDesktop, nativePickFiles, nativeSaveBlob, PICKED_ARCHIVE_MAX, pickedToFiles } from './native.js';

// ───────────────────────── export / import ─────────────────────────
async function download(path, fallbackName) {
  let r;
  try { r = await fetch('/api' + path, { headers: { 'X-Guanaco': '1' } }); } catch { toast('Export failed: server unreachable', true); return; }
  if (!r.ok) { const e = await r.json().catch(() => null); toast('Export failed' + (e?.error ? ': ' + e.error : ''), true); return; }
  const cd = r.headers.get('content-disposition') || '';
  let name = fallbackName;
  const star = cd.match(/filename\*\s*=\s*(?:UTF-8|utf-8)''([^;]+)/);
  if (star) { try { name = decodeURIComponent(star[1].trim()); } catch { /* fall through */ } }
  else name = (cd.match(/filename="([^"]+)"/) || [])[1] || fallbackName;
  const blob = await r.blob();
  if (isNativeDesktop()) {
    const ext = name.includes('.') ? name.split('.').pop().toLowerCase() : '';
    const filterMap = {
      md: [{ name: 'Markdown', pattern: '*.md' }],
      json: [{ name: 'JSON', pattern: '*.json' }],
      txt: [{ name: 'Plain Text', pattern: '*.txt' }],
      zip: [{ name: 'Backup Archive', pattern: '*.zip' }],
    };
    try {
      const saved = await nativeSaveBlob(name, blob, filterMap[ext] || [], 'Save export');
      if (saved) {
        if (!saved.cancelled) toast('Saved to ' + saved.path);
        return;
      }
    } catch (e) { toast('Save failed: ' + e.message, true); return; }
  }
  const url = URL.createObjectURL(blob);
  const a = Object.assign(document.createElement('a'), { href: url, download: name });
  document.body.appendChild(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 2000);
}
export async function exportChat(id, fmt) {
  if (S.streams.has(id)) { toast('Wait for the reply to finish'); return; }
  if (fmt === 'copy') {
    try {
      const r = await fetch(`/api/chats/${id}/export?format=md`, { headers: { 'X-Guanaco': '1' } });
      if (!r.ok) { toast('Export failed', true); return; }
      if (await copyText(await r.text())) toast('Copied as Markdown');
    } catch { toast('Export failed: server unreachable', true); }
    return;
  }
  const q = fmt === 'md-think' ? 'format=md&thinking=1' : 'format=' + fmt;
  download(`/chats/${id}/export?${q}`, id + '.' + (fmt.startsWith('md') ? 'md' : fmt));
}

// ───────────────────────── backup / restore ─────────────────────────
// With -lan the server allows both only on the computer running it.
export function renderBackup() {
  for (const b of [$('#backupBtn'), $('#restoreBtn')]) { b.disabled = S.guest; b.title = S.guest ? 'Only on the computer running Guanaco' : ''; }
}
export function bindBackup() {
  $('#backupBtn').onclick = () => download('/backup', 'Guanaco-backup.zip');
  let restoreFile = null, restoreMode = 'merge';
  const modeNotes = { merge: 'Adds missing chats and updates older copies. Nothing is deleted.', replace: 'Deletes every current chat that is not in the backup, then restores the backup.' };
  const setMode = m => { restoreMode = m; $$('#restoreMode button').forEach(b => b.classList.toggle('on', b.dataset.v === m)); $('#restoreModeNote').textContent = modeNotes[m]; };
  const showRestoreDialog = f => {
    if (!f) return;
    restoreFile = f;
    $('#restoreFileName').textContent = `${restoreFile.name} (${fmtBytes(restoreFile.size)})`;
    $('#restoreSettings').checked = false; $('#restoreProviders').checked = false; $('#restoreProviders').disabled = !!S.lan; setMode('merge');
    $('#restoreModal').classList.remove('hidden');
  };
  $('#restoreBtn').onclick = async () => {
    if (!isNativeDesktop()) { $('#restoreFile').click(); return; }
    try {
      const r = await nativePickFiles({
        title: 'Restore from backup',
        filters: [{ name: 'Guanaco Backup', pattern: '*.zip' }],
        multiple: false,
      });
      if (r.cancelled || !r.files?.length) return;
      const items = await pickedToFiles(r.files, PICKED_ARCHIVE_MAX);
      if (items[0]) showRestoreDialog(items[0].file);
    } catch (e) { toast('Could not open backup: ' + e.message, true); }
  };
  $('#restoreFile').onchange = e => { const f = e.target.files[0]; e.target.value = ''; showRestoreDialog(f); };
  $('#restoreMode').onclick = e => { const v = e.target.closest('button')?.dataset.v; if (v) setMode(v); };
  $('#restoreGo').onclick = async () => {
    if (!restoreFile) return;
    if (restoreMode === 'replace' && !await ask({ title: 'Replace all chats?', msg: 'Chats that are not in the backup will be deleted permanently.', input: false, okText: 'Replace', danger: true })) return;
    const qs = new URLSearchParams({ mode: restoreMode });
    const withSettings = $('#restoreSettings').checked, withProviders = $('#restoreProviders').checked;
    if (withSettings) qs.set('settings', '1'); if (withProviders) qs.set('providers', '1');
    try {
      $('#restoreGo').disabled = true;
      const r = await api('/restore?' + qs, { method: 'POST', headers: { 'Content-Type': 'application/zip' }, body: restoreFile });
      $('#restoreModal').classList.add('hidden');
      toast(`Restored ${r.imported} chats${r.skipped ? `, ${r.skipped} already up to date` : ''}${r.removed ? `, removed ${r.removed}` : ''}${r.failed ? `, ${r.failed} failed` : ''}${r.settings_failed ? ', settings not restored' : ''}`, !!(r.failed || r.settings_failed));
      await loadChats(); refreshCache();
      if (r.settings || r.providers) setTimeout(() => location.reload(), 900);
    } catch (err) { toast('Restore failed: ' + err.message, true); }
    finally { $('#restoreGo').disabled = false; }
  };
  $('#exportAll').onclick = () => download('/export', 'Guanaco-export.json');
  const importChatsFile = async f => {
    if (!f) return;
    try { const r = await api('/import', { method: 'POST', body: await f.text() }); toast(`Imported ${r.imported} chats${r.skipped ? `, ${r.skipped} already up to date` : ''}${r.failed ? `, ${r.failed} failed` : ''}`, !!r.failed); await loadChats(); refreshCache(); }
    catch (err) { toast('Import failed: ' + err.message, true); }
  };
  $('#importBtn').onclick = async () => {
    if (!isNativeDesktop()) { $('#importFile').click(); return; }
    try {
      const r = await nativePickFiles({
        title: 'Import chats',
        filters: [{ name: 'JSON Export', pattern: '*.json' }],
        multiple: false,
      });
      if (r.cancelled || !r.files?.length) return;
      const items = await pickedToFiles(r.files, PICKED_ARCHIVE_MAX);
      if (items[0]) await importChatsFile(items[0].file);
    } catch (e) { toast('Import failed: ' + e.message, true); }
  };
  $('#importFile').onchange = e => { const f = e.target.files[0]; e.target.value = ''; importChatsFile(f); };
  $('#deleteAll').onclick = async () => {
    if (!await ask({ title: 'Delete all chats?', msg: `All ${S.chats.length} chats will be permanently deleted. Export first if you want a backup.`, input: false, okText: 'Delete all', danger: true })) return;
    const all = [...S.chats], failed = new Set();
    for (let i = 0; i < all.length; i += 8) {
      await Promise.all(all.slice(i, i + 8).map(async c => {
        try { await removeChat(c.id); } catch { failed.add(c.id); }
      }));
    }
    S.chats = S.chats.filter(c => failed.has(c.id)); S.cache.clear(); newChat(); renderChatList(); $('#prefsModal').classList.add('hidden');
    if (failed.size) toast(`${failed.size} chat${failed.size === 1 ? '' : 's'} couldn't be deleted`, true); else toast('All chats deleted');
  };
}
