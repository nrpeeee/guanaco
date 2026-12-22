// Run with: node --test web/test
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { bundleHtml, describe, parseInfo } from '../js/artifact-kinds.js';
import { fenceClosed, groupTokens, heal, htmlDepth } from '../js/md-heal.js';
import { pageLines } from '../js/pdf.js';

test('heal closes what is half written', () => {
  const cases = {
    'some **bol': 'some **bol**', 'some **': 'some', 'a ~~b': 'a ~~b~~', 'use `cod': 'use `cod`', 'use `': 'use ',
    'see [docs](https://exa': 'see docs', 'pic ![alt](http://x': 'pic ', 'text <di': 'text ', 'a <b>bold</b>': 'a <b>bold</b>',
    'cost is $$x^2 +': 'cost is ', 'inline \\(x +': 'inline ', 'done **bold** now': 'done **bold** now', '2 * 3 and 4': '2 * 3 and 4',
    'text\n-': 'text\n', 'text\n==': 'text\n', 'text\n``': 'text\n', 'code `a**b` **c': 'code `a**b` **c**', '- one **a**\n- two **b': '- one **a**\n- two **b**',
    'a **b*': 'a **b**', 'a < b': 'a < b',
  };
  for (const [from, to] of Object.entries(cases)) assert.equal(heal(from).trimEnd(), to.trimEnd(), JSON.stringify(from));
});
test('fences', () => {
  assert.equal(fenceClosed('```js\nx\n```'), true);
  assert.equal(fenceClosed('```js\nx'), false);
  assert.equal(fenceClosed('````md\n```js\n```'), false);
  assert.equal(fenceClosed('```'), false);
  assert.equal(fenceClosed('    indented'), true);
});
test('raw HTML stays with what it wraps', () => {
  assert.equal(htmlDepth('<details><summary>x</summary>'), 1);
  assert.equal(htmlDepth('<br><img src="a>b">'), 0);
  const t = (type, raw) => ({ type, raw });
  assert.deepEqual(groupTokens([t('paragraph', 'a'), t('html', '<details>'), t('paragraph', 'b'), t('html', '</details>'), t('paragraph', 'c')]).map(g => g.length), [1, 3, 1]);
});
test('kinds of code', () => {
  const kind = (c, l) => describe(c, l).kind;
  assert.equal(kind('<!doctype html><html></html>', ''), 'html');
  assert.equal(kind('<b>x</b>', 'html'), '');
  assert.equal(kind('<svg viewBox="0 0 1 1"></svg>', 'xml'), 'svg');
  assert.equal(kind('graph TD; A-->B', 'mermaid'), 'mermaid');
  assert.equal(kind('export default function App() { return <p>x</p>; }', 'jsx'), 'react');
  assert.equal(kind('export default function App() {\n  return (\n    <p>x</p>\n  );\n}', 'js'), 'react');
  assert.equal(kind("const fs = require('fs');\n".repeat(20), 'js'), '');
  assert.equal(describe('print(1)\n'.repeat(20), 'py').card, true);
  assert.equal(describe('print(1)', 'py').run, true);
  assert.equal(describe('<title>My &amp; page</title><script></script>', 'html').title, 'My & page');
  assert.deepEqual(parseInfo('python:src/main.py'), { lang: 'python', file: 'main.py' });
});
test('separate css and js are put into the page', () => {
  const out = bundleHtml('<head><link rel="stylesheet" href="style.css"></head><body><script src="app.js"></script></body>', ['p{color:red}'], ['let a = "</script>"']);
  assert.match(out, /<style>p\{color:red\}<\/style>/);
  assert.match(out, /<script>let a = "<\\\/script>"<\/script>/);
  assert.doesNotMatch(out, /app\.js/);
  assert.equal(bundleHtml('<script src="https://cdn.x/y.js"></script>', [], []), '<script src="https://cdn.x/y.js"></script>');
});
test('pdf text keeps lines', () => {
  const it = (str, y) => ({ str, height: 10, transform: [1, 0, 0, 1, 0, y] });
  assert.equal(pageLines([it('Hello ', 100), it('world', 100), it('next', 88), it('para', 50)]), 'Hello world\nnext\n\npara');
});
