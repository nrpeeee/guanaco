// Markdown rendering and sanitising
import { describe, langLabel, parseInfo } from './artifact-kinds.js';
import { fenceClosed, groupTokens, heal } from './md-heal.js';
import { domainOf, esc, ic, safeHref } from './util.js';

// ───────────────────────── code ─────────────────────────
const highlight = (code, lang) => {
  const l = lang === 'svg' ? 'xml' : lang === 'jsx' ? 'javascript' : lang === 'tsx' ? 'typescript' : lang;
  try { if (l && hljs.getLanguage(l)) return hljs.highlight(code, { language: l, ignoreIllegals: true }).value; } catch { }
  return esc(code);
};
// Code that is still being written is highlighted again on every update, so past a size it waits for the end.
const codeHtml = (code, lang, live) => live && code.length > 6000 ? esc(code) : highlight(code, lang);
export const highlightInto = (el, code, lang, live = false) => { el.innerHTML = codeHtml(code, lang, live); };

// A highlighted code block with a Copy button (also used for tool-call code).
export function codeBlock(code, info, live = false) {
  const { lang } = parseInfo(info);
  return `<div class="code-block"><div class="code-head"><span>${esc(langLabel(lang || 'text'))}</span><button class="copy-code" type="button">${ic('copy')}<span>Copy</span></button></div><pre><code class="hljs">${codeHtml(code, lang, live)}</code></pre></div>`;
}

const CARD_ICON = { html: 'globe', svg: 'image', mermaid: 'branch', react: 'code', js: 'code' };
const cardSub = b => b.open ? `Writing… ${b.d.lines} lines` : `${b.d.kind ? 'Preview' : b.d.run ? 'Code · can run' : 'Code'} · ${b.d.label} · ${b.d.lines} line${b.d.lines === 1 ? '' : 's'}`;
const codeEl = html => { const t = document.createElement('template'); t.innerHTML = html; return t.content.firstElementChild; };

// A block of code as shown in a message: a card that opens in the side panel, or the code in place.
function blockEl(b, cards) {
  if (!cards || !b.d.card) return codeEl(codeBlock(b.code, b.info, b.open));
  const el = codeEl(`<div class="art"><div class="art-row"><button type="button" class="art-open" data-act="art-open"><span class="art-ic">${ic(CARD_ICON[b.d.kind] || 'file')}</span><span class="art-txt"><b></b><small></small></span></button><button type="button" class="icon-btn sm art-fold" data-act="art-fold" title="Show the code here" aria-label="Show the code here" aria-expanded="false">${ic('chev')}</button></div><div class="art-code"></div></div>`);
  updateCard(el, b);
  return el;
}
function updateCard(el, b) {
  el._block = b;
  el.classList.toggle('live', b.open);
  el.querySelector('.art-txt b').textContent = b.d.title;
  el.querySelector('.art-txt small').textContent = cardSub(b);
  if (el.classList.contains('open')) fillCard(el);
}
function fillCard(el) { el.querySelector('.art-code').innerHTML = codeBlock(el._block.code, el._block.info, el._block.open); }
export function foldCard(el) {
  const open = el.classList.toggle('open'), btn = el.querySelector('.art-fold');
  btn.setAttribute('aria-expanded', open); btn.title = open ? 'Hide the code' : 'Show the code here'; btn.setAttribute('aria-label', btn.title);
  if (open) fillCard(el); else el.querySelector('.art-code').innerHTML = '';
}
// The same block with more code in it: changed in place, so a click or a scroll position survives.
function updateBlock(el, b, cards) {
  if (cards && b.d.card) { if (!el.classList.contains('art')) return false; updateCard(el, b); return true; }
  if (!el.classList.contains('code-block')) return false;
  highlightInto(el.querySelector('code'), b.code, b.d.lang, b.open);
  return true;
}

// ───────────────────────── math ─────────────────────────
let live = false; // rendering a reply that is still being written
const mathToken = (raw, tex, display) => ({ type: display ? 'mathBlock' : 'mathInline', raw, tex: tex.trim(), display });
const MATH = {
  block: {
    name: 'mathBlock', level: 'block',
    start(src) { const m = /\n {0,3}(\$\$|\\\[)/.exec(src); return m ? m.index + 1 : undefined; },
    tokenizer(src) {
      const m = /^ {0,3}(?:\$\$([\s\S]+?)\$\$|\\\[([\s\S]+?)\\\])[ \t]*(?:\n+|$)/.exec(src);
      if (m) return mathToken(m[0], m[1] ?? m[2], true);
      if (live && /^ {0,3}(\$\$|\\\[)/.test(src) && !/^ {0,3}(\$\$[^\n]*\$\$|\\\[[^\n]*\\\])/.test(src)) return { ...mathToken(src, '', true), pending: true };
    },
  },
  inline: {
    name: 'mathInline', level: 'inline',
    start(src) { const i = src.search(/\$|\\[([]/); return i < 0 ? undefined : i; },
    tokenizer(src) {
      let m = /^(?:\$\$([^$]+?)\$\$|\\\[([\s\S]+?)\\\])/.exec(src);
      if (m) return { ...mathToken(m[0], m[1] ?? m[2], true), type: 'mathInline' };
      // "$5 and $10" is money: no space inside the dollars, no letter or digit right after them.
      m = /^\\\(([\s\S]+?)\\\)/.exec(src) || /^\$(?![\s$])((?:\\.|[^\\$\n])+?)(?<![\s\\])\$(?![\w$])/.exec(src);
      if (m) return mathToken(m[0], m[1], false);
    },
  },
};
function mathEl(t) {
  const el = document.createElement(t.display ? 'div' : 'span');
  el.className = 'math' + (t.display ? ' block' : '');
  if (t.pending) { el.classList.add('pending'); el.textContent = 'Writing a formula…'; return el; }
  try { el.innerHTML = katex.renderToString(t.tex, { displayMode: t.display, throwOnError: false, trust: false, maxExpand: 500, maxSize: 20, strict: 'ignore' }); }
  catch { el.textContent = t.raw; }
  return el;
}

// ───────────────────────── markdown ─────────────────────────
// Everything a model writes is sanitized as plain HTML without ids, classes or data attributes: the app
// finds its own controls by those, and <input id="input"> in a reply would take the message box's
// place. What the app adds itself (code blocks, formulas) is left out of that pass: the text only holds a
// marker with a number, and the marker is swapped for the real element afterwards. The random part
// keeps a reply from writing markers of its own.
const MARK = [...crypto.getRandomValues(new Uint8Array(12))].map(b => b.toString(16).padStart(2, '0')).join('');
let slots = [], codeTokens = [];
const slot = (tag, el) => `<${tag}>${MARK}:${slots.push(el) - 1}</${tag}>`;
let cards = false, blocks = [];

marked.use({
  gfm: true, breaks: false,
  extensions: [{ ...MATH.block, renderer: t => slot('pre', mathEl(t)) }, { ...MATH.inline, renderer: t => slot('code', mathEl(t)) }],
  renderer: {
    code(code, info) {
      const b = toBlock(code, info, live && !fenceClosed(codeTokens.shift()?.raw || ''));
      blocks.push(b);
      return slot('pre', blockEl(b, cards));
    },
    checkbox(checked) { return checked ? '☑ ' : '☐ '; }, // form controls are not let through
  },
});
const toBlock = (code, info, open) => ({ code, info: info || '', open, d: describe(code, info) });

DOMPurify.addHook('afterSanitizeAttributes', n => {
  if (n.tagName === 'A' && n.getAttribute('href')) {
    const raw = n.getAttribute('href');
    if (/^mailto:/i.test(raw)) { n.setAttribute('rel', 'noopener noreferrer'); return; }
    if (!safeHref(raw)) { n.removeAttribute('href'); return; }
    n.setAttribute('target', '_blank'); n.setAttribute('rel', 'noopener noreferrer');
  }
});
const CLEAN = {
  USE_PROFILES: { html: true }, RETURN_DOM_FRAGMENT: true, ALLOW_DATA_ATTR: false, ALLOW_ARIA_ATTR: false,
  FORBID_TAGS: ['style', 'form', 'input', 'button', 'textarea', 'select', 'option', 'optgroup', 'datalist', 'fieldset', 'legend', 'label', 'output', 'dialog', 'menu', 'audio', 'video', 'source', 'track', 'map', 'area'],
  FORBID_ATTR: ['id', 'name', 'class', 'style', 'for', 'form', 'popover', 'popovertarget', 'popovertargetaction', 'tabindex', 'accesskey', 'contenteditable', 'autofocus', 'role', 'slot', 'is', 'part', 'background'],
};

function tokensToFragment(tokens) {
  slots = []; blocks = []; codeTokens = [];
  marked.walkTokens(tokens, t => { if (t.type === 'code') codeTokens.push(t); });
  const frag = DOMPurify.sanitize(marked.parser(tokens), CLEAN);
  for (const el of frag.querySelectorAll('pre, code')) {
    const t = el.textContent;
    if (t.startsWith(MARK)) { const s = slots[Number(t.slice(MARK.length + 1))]; if (s) el.replaceWith(s); }
  }
  return frag;
}

// Renders Markdown into el and returns its code blocks, in order. Called again with more text it only
// touches the blocks that changed, so a long reply costs no more per update than a short one and what
// the reader selected, scrolled or opened further up stays as it is.
// opts: streaming (the text may stop anywhere), cards (code as cards), sources (for [1] citations).
export function renderMarkdown(el, text, opts = {}) {
  text = String(text || '').replace(/\r\n?/g, '\n');
  live = !!opts.streaming; cards = !!opts.cards;
  const tokens = marked.lexer(text), last = tokens.at(-1), links = JSON.stringify(tokens.links || {});
  if (live && last && !['code', 'mathBlock', 'space'].includes(last.type)) {
    const healed = heal(last.raw);
    if (healed !== last.raw) tokens.splice(-1, 1, ...marked.lexer(healed));
  }
  const base = links + (opts.sources?.length || 0) + cards;
  const old = el._md?.base === base ? el._md.groups : [];
  if (!old.length) el.replaceChildren();
  const now = groupTokens(tokens).map(ts => ({ ts, key: ts.map(t => t.raw).join('') + (live && ts.some(t => t.type === 'code' && !fenceClosed(t.raw)) ? '\u0000open' : '') }));
  let same = 0;
  while (same < old.length && same < now.length && old[same].key === now[same].key) same++;
  const groups = old.slice(0, same);
  for (let i = same; i < now.length; i++) {
    const { ts, key } = now[i], was = old[i], code = ts.length === 1 && ts[0].type === 'code';
    if (code && was?.code && was.nodes.length === 1) {
      const b = toBlock(ts[0].text, ts[0].lang, live && !fenceClosed(ts[0].raw));
      if (b.d.lang === was.blocks[0].d.lang && updateBlock(was.nodes[0], b, cards)) { groups.push({ key, code, nodes: was.nodes, blocks: [b] }); continue; }
    }
    const frag = tokensToFragment(Object.assign(ts, { links: tokens.links }));
    linkCitations(frag, opts.sources);
    const nodes = [...frag.childNodes], g = { key, code, nodes, blocks };
    const before = old.slice(i).find(x => x.nodes.length)?.nodes[0]; // what comes after it on the page
    el.insertBefore(frag, before?.parentNode === el ? before : null);
    was?.nodes.forEach(n => n.remove());
    groups.push(g);
  }
  for (const g of old.slice(now.length)) g.nodes.forEach(n => n.remove());
  el._md = { base, groups };
  live = false;
  const all = groups.flatMap(g => g.blocks);
  if (cards) { let i = 0; for (const g of groups) { for (const c of g.nodes.flatMap(n => n.nodeType !== 1 ? [] : n.matches('.art, .code-block') ? [n] : [...n.querySelectorAll('.art, .code-block')])) c.dataset.idx = i++; } }
  return all;
}

export function splitThink(content) {
  const m = content.match(/^\s*<think>([\s\S]*?)(<\/think>|$)/);
  if (!m) return null;
  return { thinking: m[1].trim(), content: content.slice(m[0].length).trimStart(), open: !m[2] };
}

function linkCitations(root, sources) {
  if (!sources?.length) return;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
    acceptNode: n => n.parentElement.closest('pre,code,a,.math,.art') ? NodeFilter.FILTER_REJECT : (/\[\d/.test(n.nodeValue) ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_SKIP),
  });
  const nodes = []; while (walker.nextNode()) nodes.push(walker.currentNode);
  const re = /\[(\d{1,2}(?:\s*[,–-]\s*\d{1,2})*)\]/g;
  for (const node of nodes) {
    const txt = node.nodeValue; let last = 0, m, frag = null;
    re.lastIndex = 0;
    while ((m = re.exec(txt))) {
      const nums = [];
      for (const part of m[1].split(/\s*,\s*/)) {
        const r = part.split(/\s*[–-]\s*/).map(Number);
        const [a, b] = r.length === 2 ? r : [r[0], r[0]];
        if (b - a > 20) continue;
        for (let n = a; n <= b; n++) if (n >= 1 && n <= sources.length) nums.push(n);
      }
      if (!nums.length) continue;
      frag ??= document.createDocumentFragment();
      frag.append(txt.slice(last, m.index));
      for (const n of nums) {
        const a = document.createElement('a');
        const href = safeHref(sources[n - 1].url);
        if (!href) { frag.append(`[${n}]`); continue; }
        a.className = 'cite'; a.href = href; a.target = '_blank'; a.rel = 'noopener noreferrer';
        a.title = `${sources[n - 1].title}\n${domainOf(sources[n - 1].url)}`; a.textContent = n;
        frag.append(a);
      }
      last = m.index + m[0].length;
    }
    if (frag) { frag.append(txt.slice(last)); node.replaceWith(frag); }
  }
}
