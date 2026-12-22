// Text from PDF files, with pdf.js (loaded the first time it is needed)

export const isPdf = f => f.type === 'application/pdf' || /\.pdf$/i.test(f.name || '');
const MAX_TEXT = 2 << 20; // characters: far more than a model can take in

let lib = null;
const load = () => lib ??= import('../vendor/pdfjs/pdf.min.mjs').then(m => {
  m.GlobalWorkerOptions.workerSrc = new URL('../vendor/pdfjs/pdf.worker.min.mjs', import.meta.url).href;
  return m;
}).catch(e => { lib = null; throw e; });

// One line per line on the page, with an empty line where the gap is larger than usual.
export function pageLines(items) {
  let out = '', y = null, h = 0;
  for (const it of items) {
    if (typeof it.str !== 'string') continue;
    const ny = it.transform[5], nh = it.height || h;
    if (y !== null && out && !out.endsWith('\n') && Math.abs(ny - y) > (nh || 10) * .5) out += Math.abs(ny - y) > (nh || 10) * 1.9 ? '\n\n' : '\n';
    out += it.str;
    if (it.hasEOL && !out.endsWith('\n')) out += '\n';
    if (it.str.trim()) { y = ny; h = nh; }
  }
  return out.replace(/[ \t]+\n/g, '\n').replace(/\n{3,}/g, '\n\n').trim();
}

// { text, pages, read, cut }. Text is '' for a scan, which only holds pictures of its pages.
export async function pdfText(file) {
  const pdfjs = await load();
  const task = pdfjs.getDocument({ data: new Uint8Array(await file.arrayBuffer()), isEvalSupported: false, useSystemFonts: false, disableFontFace: true, verbosity: 0 });
  let doc;
  try { doc = await task.promise; }
  catch (e) { task.destroy(); throw new Error(e?.name === 'PasswordException' ? 'it needs a password' : 'it is damaged or not a PDF'); }
  try {
    let text = '', n = 0, any = false;
    while (n < doc.numPages && text.length < MAX_TEXT) {
      const page = await doc.getPage(++n), t = pageLines((await page.getTextContent()).items);
      page.cleanup();
      if (t) any = true;
      text += `${n > 1 ? '\n\n' : ''}[Page ${n}]\n${t}`;
    }
    return { text: any ? text : '', pages: doc.numPages, read: n, cut: n < doc.numPages };
  } finally { task.destroy(); }
}
