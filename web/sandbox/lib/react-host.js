// Runs compiled React code handed over in __preview_payload and shows its component.
'use strict';
(() => {
  const R = window.React, D = window.ReactDOM;
  for (const k of Object.keys(R)) {
    if (/^use[A-Z]/.test(k) || ['Fragment', 'createContext', 'memo', 'forwardRef'].includes(k)) window[k] = R[k];
  }
  let mounted = false;
  for (const k of ['createRoot', 'render', 'hydrateRoot']) {
    const f = D[k];
    if (typeof f === 'function') D[k] = function (...a) { mounted = true; return f.apply(D, a); };
  }
  const jsx = (type, props, key) => R.createElement(type, key === undefined ? props : { ...props, key });
  const mods = { react: R, 'react-dom': D, 'react-dom/client': D, 'react/jsx-runtime': { jsx, jsxs: jsx, Fragment: R.Fragment } };
  const require = n => {
    if (mods[n]) return mods[n];
    if (/\.css$/.test(n)) return {};
    throw new Error(`The module "${n}" isn't available in the preview. Only react and react-dom are.`);
  };

  // A context has a $$typeof too, but can't be shown.
  const RENDERABLE = new Set([Symbol.for('react.memo'), Symbol.for('react.forward_ref'), Symbol.for('react.lazy')]);
  const isRenderable = v => typeof v === 'function' || R.isValidElement(v) || (v !== null && typeof v === 'object' && RENDERABLE.has(v.$$typeof));
  window.__previewRenderable = isRenderable;

  class ErrorBoundary extends R.Component {
    constructor(props) { super(props); this.state = { error: null }; }
    static getDerivedStateFromError(error) { return { error }; }
    componentDidCatch(error, info) {
      parent.postMessage({ g: 'error', message: error?.message || String(error), stack: (error?.stack || '') + (info?.componentStack || ''), line: 0 }, '*');
    }
    render() {
      if (!this.state.error) return this.props.children;
      return R.createElement('pre', { style: { margin: 16, padding: 12, background: '#fef2f2', color: '#991b1b', borderRadius: 6, overflow: 'auto', fontSize: 13 } },
        String(this.state.error?.stack || this.state.error));
    }
  }

  window.__preview = fn => {
    const module = { exports: {} };
    fn(module.exports, module, require);
    if (mounted) return;
    let C = module.exports.default;
    if (!isRenderable(C) && isRenderable(module.exports)) C = module.exports;
    if (!isRenderable(C)) {
      if (Object.keys(module.exports).length === 0) return;
      throw new Error('No React component found to show. Export one as the default export.');
    }
    const child = R.isValidElement(C) ? C : R.createElement(C);
    D.createRoot(document.getElementById('root')).render(R.createElement(ErrorBoundary, null, child));
  };

  const el = document.getElementById('__preview_payload');
  if (!el) return;
  const { code, candidates } = JSON.parse(el.textContent);
  el.remove();

  // The probes for a component to show come after the user's code, so its line numbers stay right.
  const probes = (candidates || []).map(n => `try{if(__ok(${n}))return ${n};}catch{}`).join('');
  const s = document.createElement('script');
  s.textContent = `__preview(function(exports,module,require){${code}\n;if(exports.default===undefined){const __c=(function(__ok){${probes}})(__previewRenderable);if(__c!==undefined)exports.default=__c;}});`;
  document.body.appendChild(s);
})();
