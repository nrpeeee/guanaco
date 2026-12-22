// Navigation and routing between chats
import { fullChat } from './chats.js';
import { curProv, currentModel, findModel, renderModelList, updateModelUI } from './models.js';
import { loadDraft } from './composer.js';
import { focusMessage, renderAll, scroller, scrollToBottom } from './render.js';
import { S, saveSettings, setSetting } from './state.js';
import { $, toast } from './util.js';
import { stopSpeak } from './voice.js';

// ───────────────────────── navigation ─────────────────────────
export function newChat() {
  stopSpeak(); cancelOpen();
  S.chat = null;
  S.draft = { system: '', params: {} };
  if (location.hash) history.replaceState(null, '', location.pathname);
  loadDraft();
  renderAll();
  $('#input').focus();
}

let openSeq = 0;
// A chat that is still loading must not take over once the user went on with something else.
export const cancelOpen = () => { openSeq++; };
export async function openChat(id, opts = {}) {
  const msgId = typeof opts === 'string' ? opts : (opts?.msgId || '');
  const query = typeof opts === 'object' && opts ? (opts.query || '') : '';
  if (msgId && S.chat?.id === id) {
    if (focusMessage(msgId, query, true)) {
      if (innerWidth <= 820) setSidebar(false);
      return;
    }
  }
  stopSpeak();
  const seq = ++openSeq;
  try {
    const c = await fullChat(id);
    if (seq !== openSeq) return; // a newer click won while this one was loading
    S.chat = c; loadDraft();
    // Restore the chat's own provider/model only if it is still available —
    // never swap a missing model for something else behind the user's back.
    if (c.model && findModel(c.provider, c.model) && (c.model !== currentModel() || c.provider !== curProv())) {
      S.settings.provider = c.provider || 'ollama'; S.settings.model = c.model; saveSettings();
      renderModelList(); updateModelUI();
    }
    history.replaceState(null, '', '#/c/' + id);
    renderAll();
    if (!msgId || !focusMessage(msgId, query, false)) scrollToBottom(true);
    if (innerWidth <= 820) setSidebar(false);
  } catch (e) { if (seq !== openSeq) return; toast('Could not open chat: ' + e.message, true); newChat(); }
}

// Shows the stored version of the chat that is open, after it was changed elsewhere.
export async function reopenChat(id) {
  const seq = ++openSeq;
  try {
    const c = await fullChat(id);
    if (seq !== openSeq || S.chat?.id !== id) return;
    const top = scroller().scrollTop;
    S.chat = c; renderAll(); scroller().scrollTop = top;
  } catch (e) { if (seq === openSeq && S.chat?.id === id && e.status === 404) newChat(); }
}

export function setSidebar(open) {
  $('#app').classList.toggle('collapsed', !open);
  $('#openSidebar').classList.toggle('hidden', open);
  if (innerWidth > 820) setSetting('sidebarCollapsed', !open);
  window.dispatchEvent(new Event('resize')); // the chat and the preview share what is left
}
