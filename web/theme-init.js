(() => {
  const root = document.documentElement;
  let theme = 'dark', font = 'sans'; // as in DEFAULTS (state.js)
  try {
    const rawTheme = localStorage.getItem('Guanaco.theme');
    if (rawTheme !== null) {
      const parsed = JSON.parse(rawTheme);
      if (parsed === 'dark' || parsed === 'light' || parsed === 'system') theme = parsed;
    }
    const rawFont = localStorage.getItem('Guanaco.font');
    if (rawFont !== null) {
      const parsed = JSON.parse(rawFont);
      if (parsed === 'serif' || parsed === 'mono') font = parsed;
    }
  } catch {
    theme = 'dark';
  }
  root.dataset.font = font;
  if (theme === 'dark' || theme === 'light') {
    root.dataset.theme = theme;
  } else {
    delete root.dataset.theme;
  }
  const isDark = theme === 'dark' || (theme === 'system' && window.matchMedia?.('(prefers-color-scheme: dark)').matches);
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', isDark ? '#141415' : '#FAFAFA');
})();