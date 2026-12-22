// Runs inside the preview iframe (see cmd/guanaco/preview.go for what confines it). This outer page
// stays put; each run gets a fresh sandboxed inner frame with an opaque origin of its own (it also
// inherits this page's policy), and what that frame reports (errors, console output) is passed on to the app.
'use strict';

const LIB = new URL('lib/', location.href).href;
let inner = null, run = 0;

// Only the page that embeds us gives orders. It is told nothing but what the preview printed.
const tell = m => parent.postMessage({ ...m, run }, '*');

addEventListener('message', e => {
  const m = e.data;
  if (!m || typeof m !== 'object') return;
  if (e.source === parent) {
    if (m.type === 'ping') tell({ g: 'pong', n: m.n });
    else if (m.type === 'run') start(m);
  } else if (inner && e.source === inner.contentWindow) forward(m);
});

// The inner frame runs untrusted code: copy known fields of known messages, cut to size.
const str = (v, n) => String(v ?? '').slice(0, n);
function forward(m) {
  if (m.g === 'log') tell({ g: 'log', level: ['warn', 'error', 'info', 'debug'].includes(m.level) ? m.level : 'log', text: str(m.text, 4000) });
  else if (m.g === 'error') tell({ g: 'error', message: str(m.message, 2000), stack: str(m.stack, 4000), line: Number(m.line) || 0 });
  else if (m.g === 'blocked') tell({ g: 'blocked', what: str(m.what, 300) });
  else if (m.g === 'loaded') tell({ g: 'loaded' });
}

async function start(m) {
  run = m.run;
  inner?.remove(); inner = null;
  let doc;
  try { doc = await build(m); }
  catch (e) { if (run === m.run) tell({ g: 'error', message: str(e?.message || e, 2000), stack: '', line: e?.loc?.line || 0 }); return; }
  if (run !== m.run) return; // a newer run took over while this one was compiling
  inner = document.createElement('iframe');
  inner.title = 'Preview';
  inner.sandbox = 'allow-scripts allow-forms'; // its own opaque origin: it can't touch this page or Babel
  inner.srcdoc = doc;
  document.body.append(inner);
}

// ── what goes into the inner frame ──
const json = v => JSON.stringify(v).replace(/</g, '\\u003c');
const lib = f => `<script src="${LIB}${f}"></script>`;
const payload = v => `<script id="__preview_payload" type="application/json">${json(v)}</script>`;
const HOOK = lib('hook.js');
const PLAIN = '<style>body{margin:0;font-family:system-ui,sans-serif}</style>';
const ROOTS = '<div id="root"></div><div id="app"></div>';
const isModule = code => /^\s*(import\s*[\w{*'"]|export\s)/m.test(code);
const importsReact = code => /\bfrom\s+['"]react(?:-dom)?(?:\/|['"])|\brequire\s*\(\s*['"]react(?:-dom)?(?:\/|['"])/.test(code);

// The hook goes first, but after a doctype, so a page stays in standards mode. No newline: line numbers stay right.
function injectIntoHTML(html, snippet) {
  const s = String(html);
  if (/<head(?:\s[^>]*)?>/i.test(s)) return s.replace(/<head(?:\s[^>]*)?>/i, m => m + snippet);
  if (/<html(?:\s[^>]*)?>/i.test(s)) return s.replace(/<html(?:\s[^>]*)?>/i, m => m + '<head>' + snippet + '</head>');
  if (/^\s*<!doctype\b[^>]*>/i.test(s)) return s.replace(/^\s*<!doctype\b[^>]*>/i, m => m + snippet);
  return '<!doctype html>' + snippet + s;
}

async function build({ kind, code, dark }) {
  switch (kind) {
    case 'svg':
      return '<!doctype html>' + HOOK
        + '<style>body{margin:0;min-height:100vh;display:grid;place-items:center}svg{max-width:100%;max-height:100vh}</style>' + code;
    case 'mermaid':
      return '<!doctype html>' + HOOK
        + `<style>body{margin:0;min-height:100vh;display:grid;place-items:center;background:${dark ? '#0f1729' : '#fff'}}svg{max-width:96vw;height:auto}</style><div id="out"></div>`
        + lib('mermaid.min.js') + payload({ code, dark: !!dark })
        + `<script>const p=JSON.parse(document.getElementById('__preview_payload').textContent);mermaid.initialize({startOnLoad:false,securityLevel:'strict',theme:p.dark?'dark':'default'});mermaid.render('diagram',p.code).then(r=>{document.getElementById('out').innerHTML=r.svg},e=>parent.postMessage({g:'error',message:'Mermaid: '+(e&&e.message||e)},'*'));</script>`;
    case 'js':
      if (!isModule(code)) return '<!doctype html>' + HOOK + PLAIN + ROOTS + payload({ mode: 'script', code }) + lib('js-host.js');
      return importsReact(code) ? react(code) : jsModule(code);
    case 'react':
      return react(code);
    default:
      return injectIntoHTML(code, HOOK);
  }
}

let babel = null;
const loadBabel = () => babel ??= new Promise((res, rej) => {
  const s = document.createElement('script'); s.src = LIB + 'babel.min.js';
  s.onload = () => res(self.Babel); s.onerror = () => { babel = null; rej(new Error('The JSX compiler could not be loaded.')); };
  document.head.append(s);
});

async function compile(code, filename, presets) {
  const B = await loadBabel();
  return B.transform(code, {
    filename, sourceType: 'module', retainLines: true, compact: false, comments: false,
    presets, plugins: ['transform-modules-commonjs'],
  }).code;
}

async function jsModule(code) {
  const out = await compile(code, 'preview.ts', [['typescript', { isTSX: false, allExtensions: true }]]);
  return '<!doctype html>' + HOOK + PLAIN + ROOTS + payload({ mode: 'module', code: out }) + lib('js-host.js');
}

// Names that may be the component to show when nothing is the default export: App, else the last one defined.
function componentCandidates(code) {
  const re = /^\s*(?:export\s+(?:default\s+)?)?(?:(?:async\s+)?function\s+([A-Z]\w*)|class\s+([A-Z]\w*)|(?:const|let|var)\s+([A-Z]\w*)\s*=\s*(?:(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$]\w*)\s*=>|function\b|(?:React\.)?(?:memo|forwardRef)\s*\())/gm;
  const found = [...new Set([...code.matchAll(re)].map(m => m[1] || m[2] || m[3]).filter(n => /[a-z]/.test(n)))].reverse();
  return found.includes('App') ? ['App', ...found.filter(n => n !== 'App')] : found;
}

async function react(code) {
  const out = await compile(code, 'preview.tsx', [['react', { runtime: 'classic' }], ['typescript', { isTSX: true, allExtensions: true }]]);
  return '<!doctype html>' + HOOK + PLAIN + ROOTS + lib('react.development.js') + lib('react-dom.development.js')
    + payload({ code: out, candidates: componentCandidates(code) }) + lib('react-host.js');
}

tell({ g: 'ready' });
