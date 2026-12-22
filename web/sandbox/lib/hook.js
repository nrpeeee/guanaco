// Loaded into every preview before its code: passes on console output and errors, and stands in
// for what an opaque origin doesn't have (storage, cookies, dialogs).
'use strict';
(() => {
  const up = m => parent.postMessage(m, '*');
  let logs = 0;
  const show = v => {
    try {
      if (v instanceof Error) return v.stack || String(v);
      if (typeof v === 'string') return v;
      if (v instanceof Element) return v.outerHTML.slice(0, 300);
      return JSON.stringify(v, null, 1) ?? String(v);
    } catch { return String(v); }
  };
  const log = (level, a) => {
    const text = a.map(show).join(' ');
    if (/React DevTools/.test(text) || ++logs > 500) return;
    up({ g: 'log', level, text: logs === 500 ? 'More output is not shown.' : text.slice(0, 4000) });
  };
  for (const level of ['log', 'info', 'warn', 'error', 'debug']) { const f = console[level]; console[level] = (...a) => { log(level, a); f.apply(console, a); }; }
  addEventListener('error', e => {
    if (e.target instanceof Element) return;
    if (/ResizeObserver loop/.test(e.message)) return;
    up({ g: 'error', message: e.message || show(e.error), stack: e.error?.stack || '', line: e.lineno });
  }, true);
  addEventListener('unhandledrejection', e => up({ g: 'error', message: 'Unhandled promise rejection: ' + (e.reason?.message || show(e.reason)), stack: e.reason?.stack || '' }));
  addEventListener('securitypolicyviolation', e => up({ g: 'blocked', what: e.blockedURI || e.violatedDirective }));
  addEventListener('load', () => up({ g: 'loaded' }));
  addEventListener('click', e => {
    const a = e.target.closest?.('a[href]');
    if (!a || e.defaultPrevented) return;
    const h = a.getAttribute('href');
    if (/^javascript:/i.test(h)) return;
    e.preventDefault();
    if (h.startsWith('#')) location.hash = h; else log('warn', ['Links do not open from the preview: ' + h]);
  });
  addEventListener('submit', e => e.preventDefault());
  const set = (o, k, value) => { try { Object.defineProperty(o, k, { value, configurable: true, writable: true }); } catch { } };
  for (const k of ['localStorage', 'sessionStorage']) {
    const m = new Map(), api = {
      getItem: x => m.has(String(x)) ? m.get(String(x)) : null, setItem: (x, v) => { m.set(String(x), String(v)); },
      removeItem: x => { m.delete(String(x)); }, clear: () => m.clear(), key: i => [...m.keys()][i] ?? null
    };
    set(window, k, new Proxy(api, {
      get: (t, p) => p === 'length' ? m.size : p in t ? t[p] : m.get(String(p)),
      set: (t, p, v) => { m.set(String(p), String(v)); return true; },
      deleteProperty: (t, p) => { m.delete(String(p)); return true; },
      ownKeys: () => [...m.keys()],
      getOwnPropertyDescriptor: (t, p) => m.has(p) ? { value: m.get(p), enumerable: true, configurable: true } : undefined
    }));
  }
  try { Object.defineProperty(document, 'cookie', { get: () => '', set() { } }); } catch { }
  set(window, 'alert', x => log('info', ['alert: ' + x]));
  set(window, 'confirm', x => { log('info', ['confirm: ' + x]); return true; });
  set(window, 'prompt', (x, d) => { log('info', ['prompt: ' + x]); return d ?? null; });
  for (const k of ['RTCPeerConnection', 'webkitRTCPeerConnection']) set(window, k, undefined);
})();
