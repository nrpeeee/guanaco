// In-browser neural TTS worker (Kokoro-82M via ONNX Runtime Web).
// Uses the GPU (WebGPU, fp32) when the browser has one and falls back to WebAssembly (q8, CPU).
const MODEL = 'onnx-community/Kokoro-82M-v1.0-ONNX';
let ttsPromise = null;
let backend = '';        // 'webgpu' or 'wasm' once loaded
let allowGpu = true;     // the page can turn this off (config message); a GPU failure also does
let gpuBroken = false;

async function gpuAvailable() {
  try { return !!(allowGpu && self.navigator?.gpu && await self.navigator.gpu.requestAdapter()); } catch { return false; }
}

async function getTTS() {
  if (!ttsPromise) {
    ttsPromise = (async () => {
      self.postMessage({ type: 'status', msg: 'Loading local AI voice model…' });
      const { KokoroTTS } = await import('https://cdn.jsdelivr.net/npm/kokoro-js@1.2.1/+esm');
      const load = (device, dtype) => KokoroTTS.from_pretrained(MODEL, {
        dtype,
        device,
        progress_callback: p => {
          if (p?.status === 'progress' && typeof p.progress === 'number') {
            self.postMessage({ type: 'status', msg: `Downloading AI voice model… ${Math.round(p.progress)}%` });
          }
        }
      });
      let tts = null;
      if (await gpuAvailable()) {
        try {
          self.postMessage({ type: 'status', msg: 'Loading AI voice model on the GPU…' });
          tts = await load('webgpu', 'fp32');
          backend = 'webgpu';
        } catch (err) {
          gpuBroken = true; allowGpu = false;
          self.postMessage({ type: 'nogpu' });
        }
      }
      if (!tts) {
        tts = await load('wasm', 'q8');
        backend = 'wasm';
      }
      self.postMessage({ type: 'ready', backend });
      self.postMessage({ type: 'status', msg: `Built-in AI voice ready (100% local in browser, ${backend === 'webgpu' ? 'GPU' : 'CPU'}).` });
      return tts;
    })().catch(err => {
      ttsPromise = null;
      throw err;
    });
  }
  return ttsPromise;
}

// A GPU can load fine and still fail when it runs; switch to WebAssembly once and retry.
async function synth(text, opts) {
  const tts = await getTTS();
  try {
    return await tts.generate(text, opts);
  } catch (err) {
    if (backend === 'webgpu' && !gpuBroken) {
      gpuBroken = true; allowGpu = false; ttsPromise = null;
      self.postMessage({ type: 'nogpu' });
      return (await getTTS()).generate(text, opts);
    }
    throw err;
  }
}

self.onmessage = async e => {
  const { type, id, text, voice, speed, webgpu } = e.data || {};
  if (type === 'config') {
    if (webgpu === false) allowGpu = false;
    return;
  }
  if (type === 'warmup') {
    getTTS().catch(() => {});
    return;
  }
  try {
    const out = await synth(text, { voice: voice || 'af_heart', speed: Number(speed) || 1 });
    const pcm = out.audio instanceof Float32Array ? out.audio : new Float32Array(out.audio);
    self.postMessage({ type: 'audio', id, pcm, sampleRate: out.sampling_rate || 24000 }, [pcm.buffer]);
  } catch (err) {
    self.postMessage({ type: 'error', id, error: err?.message || String(err) });
  }
};
