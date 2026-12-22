// Pure text helpers for Markdown that is still being written (no DOM; tested in web/test)

// The last block of a reply often stops in the middle of something: "**bol", "[link](htt", "<di".
// heal() returns that block as it would read if it ended here, so half-typed markup doesn't flash by
// as symbols or change the layout for a moment.
export function heal(block) {
  // A lone marker on the last line: the start of a list item, heading, fence or rule.
  let s = block.replace(/(^|\n)[ \t]*(?:-{1,2}|=+|`{1,2}|~{1,2}|#{1,6}|[*+]|\d{1,3}[.)]?)[ \t]*$/, '$1');
  // Emphasis can't span list items, so only the last one counts.
  const items = [...s.matchAll(/\n(?=[ \t]*(?:[-*+]|\d{1,3}[.)])[ \t])/g)];
  const from = items.length ? items.at(-1).index + 1 : 0;
  return s.slice(0, from) + healInline(s.slice(from));
}

function healInline(s) {
  const open = []; // unclosed ** and ~~, innermost last
  for (let i = 0; i < s.length;) {
    const ch = s[i];
    if (ch === '\\') {
      if (s[i + 1] === '(' || s[i + 1] === '[') { // math: hidden until it is complete
        const end = s.indexOf(s[i + 1] === '(' ? '\\)' : '\\]', i + 2);
        if (end < 0) return close(s.slice(0, i), open);
        i = end + 2; continue;
      }
      i += 2; continue;
    }
    if (ch === '`') {
      let n = 1; while (s[i + n] === '`') n++;
      let end = i + n;
      for (; ;) { // the closing run has exactly as many backticks
        end = s.indexOf('`', end); if (end < 0) break;
        let k = 1; while (s[end + k] === '`') k++;
        if (k === n) break;
        end += k;
      }
      if (end < 0) return close(s.slice(i + n).trim() ? s + '`'.repeat(n) : s.slice(0, i), open);
      i = end + n; continue;
    }
    if (ch === '$' && s[i + 1] === '$') {
      const end = s.indexOf('$$', i + 2);
      if (end < 0) return close(s.slice(0, i), open);
      i = end + 2; continue;
    }
    const two = s.slice(i, i + 2);
    if (two === '**' || two === '~~') {
      if (open.at(-1)?.mark === two) open.pop(); else open.push({ mark: two, at: i });
      i += 2; continue;
    }
    i++;
  }
  let t = s.replace(/<\/?[a-zA-Z][^<>]*$|<$/, '');
  t = t.replace(/(!?)\[([^\[\]]*)\]\([^()\s]*$/, (_, img, text) => img ? '' : text);
  return close(t, open);
}

function close(s, open) {
  for (const o of open.toReversed()) {
    if (o.at >= s.length) continue;
    s = s.trimEnd();
    if (s.length <= o.at + 2) s = s.slice(0, o.at); // nothing after the marker yet
    else { if (s.endsWith('*') && o.mark === '**' && !s.endsWith('**')) s = s.slice(0, -1); s += o.mark; }
  }
  return s;
}

// Whether a fenced code block's source has its closing fence.
export function fenceClosed(raw) {
  const m = /^ {0,3}(`{3,}|~{3,})/.exec(raw); if (!m) return true; // indented code
  const last = raw.trimEnd().split('\n');
  return last.length > 1 && new RegExp(`^[ \\t]*${m[1][0]}{${m[1].length},}[ \\t]*$`).test(last.at(-1));
}

const VOID = /^(area|base|br|col|embed|hr|img|input|link|meta|source|track|wbr)$/i;
// How many tags a piece of raw HTML leaves open (negative: closes).
export function htmlDepth(raw) {
  let n = 0;
  for (const m of raw.replace(/<!--[\s\S]*?(-->|$)/g, '').matchAll(/<(\/?)([a-zA-Z][\w-]*)(?:"[^"]*"|'[^']*'|[^<>"'])*?(\/?)>/g)) {
    if (VOID.test(m[2]) || m[3]) continue;
    n += m[1] ? -1 : 1;
  }
  return n;
}

// Splits top-level tokens into groups that can be rendered on their own. Raw HTML that opens a tag
// (<details>) stays together with everything up to where it is closed.
export function groupTokens(tokens) {
  const out = []; let cur = null, depth = 0;
  for (const t of tokens) {
    if (cur) cur.push(t);
    else if (t.type === 'space' || t.type === 'def') continue;
    else out.push(cur = [t]);
    if (t.type === 'html') depth += htmlDepth(t.raw);
    if (depth <= 0) { cur = null; depth = 0; }
  }
  return out;
}
