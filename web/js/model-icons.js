// Model family badges: a small colored letter chip per model family.
// Plain letter glyphs on purpose, not brand logos (no trademark or licensing
// issues, nothing extra to bundle, works offline and in both themes).
//
// Matching rules:
//  - the org prefix is stripped first ("hf.co/unsloth/", "bartowski/")
//  - patterns match only at a word start, so "o3" never hits "yolo3"
//  - the match that starts EARLIEST in the name wins, so fine-tunes and
//    distills resolve to their own family ("DeepSeek-R1-Distill-Qwen" -> DeepSeek,
//    "Qwen4-35B-A3B-Cyber" -> Qwen); ties go to the longer match (gpt-oss > gpt)

// [id, label, glyph, color, regex source (after the word-start boundary)]
const FAMILIES = [
  // local text
  ['qwen',     'Qwen (Alibaba)',        'Q',  '#615CED', 'qwen|qwq'],
  ['gemma',    'Gemma (Google)',        'Gm', '#1A73E8', 'gemma'],
  ['llama',    'Llama (Meta)',          'L',  '#0668E1', 'llama|codellama'],
  ['openai',   'OpenAI',                'O',  '#10A37F', 'gpt-?oss|gpt(?![a-z])|o[134](?![a-z0-9.])|chatgpt|davinci'],
  ['mistral',  'Mistral',               'M',  '#E8590C', 'mistral|mixtral|codestral|devstral|ministral|magistral|pixtral'],
  ['phi',      'Phi (Microsoft)',       'φ',  '#0078D4', 'phi(?![a-z])'],
  ['granite',  'Granite (IBM)',         'I',  '#0F62FE', 'granite'],
  ['nemotron', 'Nemotron (NVIDIA)',     'N',  '#5C9400', 'nemotron|nemochonk'],
  ['smollm',   'SmolLM (Hugging Face)', 'S',  '#B7791F', 'smollm|smolvlm'],
  ['lfm',      'LFM (Liquid AI)',       'LF', '#7C3AED', 'lfm'],
  ['deepseek', 'DeepSeek',              'D',  '#4D6BFE', 'deepseek'],
  ['jetbrains','Mellum (JetBrains)',    'J',  '#1F2937', 'mellum'],
  ['kimi',     'Kimi (Moonshot)',       'K',  '#2563EB', 'kimi'],
  ['glm',      'GLM (Zhipu)',           'Z',  '#3F51B5', 'glm|chatglm'],
  ['yi',       'Yi (01.AI)',            'Yi', '#0D9488', 'yi(?![a-z])'],
  ['intern',   'InternLM / InternVL',   'In', '#0284C7', 'internlm|internvl'],
  ['stepfun',  'StepFun',               'St', '#4F46E5', 'stepfun|step-?(?:[0-9]|r[0-9]|audio|video|flash)'],
  ['minimax',  'MiniMax',               'MM', '#E11D48', 'minimax'],
  ['olmo',     'OLMo (AllenAI)',        'OL', '#C026D3', 'olmo|molmo'],
  ['cohere',   'Command / Aya (Cohere)','Co', '#2F6F5E', 'command-?(?:r|a|light|nightly)?(?![a-z])|aya(?![a-z])|c4ai'],
  // cloud
  ['claude',   'Claude (Anthropic)',    'C',  '#D97757', 'claude'],
  ['gemini',   'Gemini (Google)',       'G',  '#7B61FF', 'gemini'],
  ['grok',     'Grok (xAI)',            'X',  '#111827', 'grok'],
  // image and audio
  ['flux',     'FLUX (Black Forest Labs)', 'F', '#0E7490', 'flux'],
  ['sd',       'Stable Diffusion',      'SD', '#9333EA', 'stable-?diffusion|sdxl|sd-?turbo|sd(?:[0-9.]+)?(?![a-z])'],
  ['ace',      'ACE music',             '♪',  '#DB2777', 'ace-?(?:music|step)|acestep'],
  ['whisper',  'Whisper (OpenAI)',      'W',  '#059669', 'whisper'],
];

// families with a bundled logo in vendor/model-icons/<id>.svg (whisper reuses OpenAI's)
const LOGO = new Set(['qwen', 'gemma', 'llama', 'openai', 'mistral', 'phi', 'granite', 'nemotron', 'smollm', 'lfm', 'deepseek', 'kimi', 'glm', 'yi', 'intern', 'stepfun', 'minimax', 'olmo', 'cohere', 'claude', 'gemini', 'grok', 'flux', 'sd']);
const LOGO_ALIAS = { whisper: 'openai' };

const RULES = FAMILIES.map(([id, label, glyph, color, src]) =>
  ({ id, label, glyph, color, re: new RegExp('(?:^|[^a-z0-9])(?:' + src + ')', 'g') }));

const cache = new Map();

/** Which family a model name belongs to, or null for the generic chip. */
export function modelFamily(name) {
  const key = String(name || '');
  if (cache.has(key)) return cache.get(key);
  // drop "hf.co/org/", "org/" and a trailing ":tag" so only the model name is matched
  const base = key.toLowerCase().split('/').pop().split(':')[0];
  let best = null, bestIdx = Infinity, bestLen = 0;
  for (const r of RULES) {
    r.re.lastIndex = 0;
    const m = r.re.exec(base);
    if (!m) continue;
    const start = m.index + (/[a-z0-9]/.test(m[0][0]) ? 0 : 1), len = m[0].length;
    if (start < bestIdx || (start === bestIdx && len > bestLen)) { best = r; bestIdx = start; bestLen = len; }
  }
  const fam = best && { id: best.id, label: best.label, glyph: best.glyph, color: best.color };
  cache.set(key, fam);
  return fam;
}

const escAttr = s => String(s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

/** HTML for the badge. fallback is the generic chip markup (the ic('chip') SVG). */
export function modelIcon(...names) {
  let fam = null;
  for (const n of names) { fam = modelFamily(n); if (fam) break; }
  if (!fam) return `<span class="mi mi-generic" aria-hidden="true">${modelIcon.fallback || ''}</span>`;
  const logo = LOGO_ALIAS[fam.id] || fam.id;
  if (LOGO.has(logo)) return `<span class="mi mi-img" title="${escAttr(fam.label)}" aria-hidden="true"><img src="vendor/model-icons/${logo}.svg" alt="" width="18" height="18" draggable="false"></span>`;
  return `<span class="mi" style="--c:${fam.color}" title="${escAttr(fam.label)}" aria-hidden="true">${escAttr(fam.glyph)}</span>`;
}
modelIcon.fallback = '';
