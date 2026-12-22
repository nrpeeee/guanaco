// What a code block is and what can be done with it (no DOM; tested in web/test)

export const LANG_ALIAS = { shell: 'bash', sh: 'bash', zsh: 'bash', node: 'javascript', js: 'javascript', mjs: 'javascript', ts: 'typescript', py: 'python', python3: 'python', 'c++': 'cpp', h: 'c', hpp: 'cpp', rs: 'rust', golang: 'go', yml: 'yaml', md: 'markdown', ps1: 'powershell', bat: 'dos', cmd: 'dos', htm: 'html', react: 'jsx' };
const NAMES = { html: 'HTML', svg: 'SVG', css: 'CSS', javascript: 'JavaScript', typescript: 'TypeScript', jsx: 'React', tsx: 'React', mermaid: 'Mermaid diagram', python: 'Python', bash: 'Shell', cpp: 'C++', c: 'C', csharp: 'C#', json: 'JSON', yaml: 'YAML', xml: 'XML', sql: 'SQL', php: 'PHP', markdown: 'Markdown', dos: 'Batch', powershell: 'PowerShell', '': 'Text', text: 'Text' };
// The name a code block's header shows: "Shell", not "bash"; an unknown language as it was written.
export const langLabel = lang => NAMES[lang] ?? ({ go: 'Go', rust: 'Rust', java: 'Java', ruby: 'Ruby', kotlin: 'Kotlin', swift: 'Swift', lua: 'Lua', diff: 'Diff', ini: 'INI', toml: 'TOML', dockerfile: 'Dockerfile', makefile: 'Makefile' }[lang] || lang);
const EXT = { html: 'html', svg: 'svg', css: 'css', javascript: 'js', typescript: 'ts', jsx: 'jsx', tsx: 'tsx', mermaid: 'mmd', python: 'py', bash: 'sh', cpp: 'cpp', c: 'c', go: 'go', rust: 'rs', java: 'java', json: 'json', yaml: 'yaml', xml: 'xml', sql: 'sql', markdown: 'md', powershell: 'ps1', dos: 'bat', ruby: 'rb', php: 'php', csharp: 'cs', kotlin: 'kt', swift: 'swift', diff: 'diff' };
// Languages the Guanaco sandbox runs: see sandboxLangs in cmd/guanaco/sandbox.go.
const SANDBOX = ['python', 'javascript', 'typescript', 'bash', 'c', 'cpp', 'go', 'rust', 'java'];
const CARD_LINES = 16; // shorter code that can't be previewed reads better in place

// "js title=app.js", "python:main.py" and "html index.html" all occur.
export function parseInfo(info) {
  const s = String(info || '').trim(), m = /^([^\s:{]*)(.*)$/.exec(s);
  const lang = m[1].toLowerCase(), file = /([\w.\-/]+\.\w{1,8})\b/.exec(m[2])?.[1] || '';
  return { lang: LANG_ALIAS[lang] || lang, file: file.split('/').pop() };
}

const isNodeJs = c => /\brequire\s*\(\s*['"]|\bprocess\.|\bmodule\.exports\b|\b__dirname\b|from\s+['"](node:|fs|path|http|express|os|child_process)/.test(c);
const usesPage = c => /\bdocument\.|\bwindow\.|\bcanvas\b|requestAnimationFrame|addEventListener/.test(c);
const hasJsx = c => /(return|=>|\()\s*\(?\s*<[A-Za-z>]/.test(c);

// kind: how the preview shows it ('' = it can't). lang: a highlight.js name. run: the Guanaco sandbox can run it.
export function describe(code, info) {
  let { lang, file } = parseInfo(info);
  const head = code.trimStart().slice(0, 300);
  if (!lang && /^(<!doctype html|<html[\s>])/i.test(head)) lang = 'html';
  if ((lang === 'xml' || lang === 'html' || !lang) && /^(<\?xml[^>]*>\s*)?<svg[\s>]/i.test(head)) lang = 'svg';
  let kind = '';
  if (lang === 'html' || lang === 'svg' || lang === 'mermaid') kind = lang;
  else if (lang === 'jsx' || lang === 'tsx') kind = 'react';
  else if ((lang === 'javascript' || lang === 'typescript') && hasJsx(code) && !isNodeJs(code)) { kind = 'react'; lang = lang === 'typescript' ? 'tsx' : 'jsx'; }
  else if (lang === 'javascript' && usesPage(code) && !isNodeJs(code)) kind = 'js';

  const lines = code.split('\n').length;
  // A scrap of markup in an explanation is not a page.
  const whole = kind === 'html' ? lines >= 8 || /<(!doctype|html|script|style|body)\b/i.test(code)
    : kind === 'react' ? lines >= 6 || /\bexport\s+default\b/.test(code) : kind === 'js' ? lines >= 8 : !!kind;
  if (!whole) kind = '';
  return { kind, lang, file, lines, card: !!kind || lines >= CARD_LINES, run: !kind && SANDBOX.includes(lang), label: NAMES[lang] ?? lang, title: titleOf(code, kind, lang, file), ext: EXT[lang] || 'txt' };
}

const strip = s => s.replace(/<[^>]*>/g, '').replace(/&amp;/g, '&').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/\s+/g, ' ').trim().slice(0, 60);
function titleOf(code, kind, lang, file) {
  const pick = re => { const m = re.exec(code); return m ? strip(m[1]) : ''; };
  let t = '';
  if (kind === 'html') t = pick(/<title[^>]*>([\s\S]*?)<\/title>/i) || pick(/<h1[^>]*>([\s\S]*?)<\/h1>/i);
  else if (kind === 'svg') t = pick(/<title[^>]*>([\s\S]*?)<\/title>/i);
  else if (kind === 'react') t = pick(/export\s+default\s+(?:function|class)\s+([A-Z]\w*)/) || pick(/export\s+default\s+([A-Z]\w*)/) || pick(/(?:function|const|class)\s+([A-Z]\w*)/);
  else if (kind === 'mermaid') t = pick(/^\s*title:?\s+(.+)$/m);
  if (t) return t;
  if (file) return file;
  // "# app.py" or "// src/main.go" on the first line
  const c = /^\s*(?:#|\/\/|--|\/\*|<!--)\s*([\w.\-/]+\.\w{1,8})\b/.exec(code); if (c) return c[1].split('/').pop();
  return { html: 'Web page', svg: 'Drawing', mermaid: 'Diagram', react: 'React component', js: 'Script' }[kind] || `${NAMES[lang] ?? lang} code`;
}

// A page often comes as separate html, css and js blocks. Returns the html with the blocks it needs put in.
export function bundleHtml(html, css, js) {
  const local = ref => !/^(https?:)?\/\//i.test(ref) && !ref.startsWith('data:');
  let styles = css.slice(), scripts = js.slice();
  const style = s => `<style>${s.replace(/<\/(style)/gi, '<\\/$1')}</style>`, script = s => `<script>${s.replace(/<\/(script)/gi, '<\\/$1')}</script>`;
  let out = html.replace(/<link\b[^>]*\bhref\s*=\s*["']([^"']+\.css)["'][^>]*>/gi, (m, ref) => local(ref) && styles.length ? style(styles.shift()) : m);
  const late = []; // a script in <head> that was an external file may rely on "defer"
  out = out.replace(/<script\b([^>]*)\bsrc\s*=\s*["']([^"']+\.m?js)["']([^>]*)>\s*<\/script>/gi, (m, a, ref, b) => {
    if (!local(ref) || !scripts.length) return m;
    const s = scripts.shift();
    if (/\bdefer\b|type\s*=\s*["']module/i.test(a + b)) { late.push(s); return ''; }
    return script(s);
  });
  // Nothing refers to them: they belong to a page that has none of its own.
  // Styles go inside <head>, or at least after the doctype: anything before it means quirks mode.
  if (styles.length === css.length && !/<style\b/i.test(html)) {
    const tag = /<head\b[^>]*>/i.exec(out) || /<html\b[^>]*>/i.exec(out) || /<!doctype\b[^>]*>/i.exec(out);
    const at = tag ? tag.index + tag[0].length : 0;
    out = out.slice(0, at) + styles.map(style).join('') + out.slice(at);
  }
  if (scripts.length === js.length && !/<script\b/i.test(html)) late.push(...scripts);
  const end = late.map(script).join('');
  if (!end) return out;
  const at = out.search(/<\/body\s*>/i);
  return at < 0 ? out + end : out.slice(0, at) + end + out.slice(at);
}
