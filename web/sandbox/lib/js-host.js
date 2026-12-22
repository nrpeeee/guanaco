// Runs a plain script, or an ES module compiled to CommonJS, handed over in __preview_payload.
'use strict';
(() => {
  const el = document.getElementById('__preview_payload');
  if (!el) return;
  const { mode, code } = JSON.parse(el.textContent);
  el.remove();

  const s = document.createElement('script');
  if (mode === 'module') {
    const require = n => {
      if (/\.css$/.test(n)) return {};
      throw new Error(`The module "${n}" isn't available in the preview.`);
    };
    window.__previewJS = fn => {
      const module = { exports: {} };
      fn(module.exports, module, require);
    };
    // Line 1 stays line 1 of the user's source.
    s.textContent = `__previewJS(function(exports,module,require){${code}\n});`;
  } else {
    s.textContent = code;
  }
  document.body.appendChild(s);
})();
