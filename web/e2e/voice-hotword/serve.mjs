/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Isolated loopback test shell for VM-3C-hotword Slice 1 offline WASM verification.
 *
 * - Binds strictly to 127.0.0.1 (no external network access).
 * - Serves frozen local sherpa-onnx WASM/ONNX assets from HOTWORD_ENGINE_DIR
 *   (default: /scion-volumes/scratchpad/projects/voice-mode/live/wake-v2/static/engine)
 *   and synthetic fixtures from HOTWORD_FIXTURES_DIR — NEVER embedded in web/dist/client.
 * - Emits `script-src 'self' 'wasm-unsafe-eval'` and `Permissions-Policy: microphone=(self)`
 *   ONLY in this isolated loopback test shell (production pkg/hub/web_csp.go stays untouched).
 * - Provides a local mock Live WebSocket relay (/api/v1/voice/ws) that records exact
 *   outbound PCM bytes/samples and returns a neutral test acknowledgment.
 */

import http from 'node:http';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { createServer as createViteServer } from 'vite';

const PORT = Number(process.env.HOTWORD_E2E_PORT || 4577);
const ENGINE_DIR =
  process.env.HOTWORD_ENGINE_DIR ||
  '/scion-volumes/scratchpad/projects/voice-mode/live/wake-v2/static/engine';
const FIXTURES_DIR =
  process.env.HOTWORD_FIXTURES_DIR ||
  '/scion-volumes/scratchpad/projects/voice-mode/live/wake-v2/static/fixtures';
const SYNTHETIC_DIR =
  process.env.HOTWORD_SYNTHETIC_DIR ||
  '/scion-volumes/scratchpad/projects/voice-mode/implementation/vm-hotword-12921-s2-evidence/synthetic-corpus';

const MAX_WS_FRAME_BYTES = 1024 * 1024; // 1 MiB bound on lab WS frames

// Pinned SHA-256 digests for locally served sherpa-onnx WASM/ONNX assets.
// Missing assets or integrity mismatch leave hotword unavailable (no silent cloud fallback).
const PINNED_ENGINE_SHA256 = Object.freeze({
  'decoder.onnx': 'e40ff43297abe815e8898494c17e71bba2152d9d40fa3eb803f75d0f7533329a',
  'encoder.onnx': '1e721676515bcd42a186979733981213c66c80db680e1cc582dfedf3be76e678',
  'joiner.onnx': 'eae9da0c7e1e6c6a3f4cc42d167899c388f6c6701b94cb96320e4f55df79624c',
  'kws.js': '1f136505992ae7b2ae758866869a740670eb0b15fe68ad98e880d24ea6c9f857',
  'runtime.js': 'b54439c4cfe03d119077262c23e301efd3ba1dd5c75fa48006313d2ce07893f2',
  'runtime.wasm': '9c3a0caf3091c02b0027c5dfae4253bf9acecee3cd239008a46c0d6afe700b6a',
  'tokens.txt': 'fd2ded4050a55d2b1578870ba8697d02371980217806b7558bd0a5cc60f3ba53',
});

const MIME = {
  '.js': 'application/javascript; charset=utf-8',
  '.mjs': 'application/javascript; charset=utf-8',
  '.wasm': 'application/wasm',
  '.onnx': 'application/octet-stream',
  '.txt': 'text/plain; charset=utf-8',
  '.pcm': 'application/octet-stream',
  '.wav': 'audio/wav',
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
};

function buildWorkerScript(tamperAsset = '', boundaryMode = 'validated_phrase_end') {
  const pinnedJson = JSON.stringify(PINNED_ENGINE_SHA256);
  return `
const PINNED_SHA256 = ${pinnedJson};
const TAMPER_ASSET = ${JSON.stringify(tamperAsset)};
const BOUNDARY_MODE = ${JSON.stringify(boundaryMode)};
async function sha256Hex(buf) {
  const digest = await crypto.subtle.digest('SHA-256', buf);
  return Array.from(new Uint8Array(digest)).map((b) => b.toString(16).padStart(2, '0')).join('');
}
async function fetchVerifiedAsset(name) {
  const expected = PINNED_SHA256[name];
  if (!expected) throw new Error('Unpinned engine asset: ' + name);
  const r = await fetch('/hotword-engine/' + name, { cache: 'no-store' });
  if (!r.ok) throw new Error('Missing engine asset: ' + name);
  const buf = await r.arrayBuffer();
  const actual = await sha256Hex(buf);
  const effectiveExpected = TAMPER_ASSET === name ? '0'.repeat(64) : expected;
  if (actual !== effectiveExpected) {
    throw new Error('Integrity check failed for ' + name);
  }
  return new Uint8Array(buf);
}
importScripts('/hotword-engine/runtime.js', '/hotword-engine/kws.js');
let engine, kws, stream, count = 0;
let generation = 0, currentMode;
function reset(mode) {
  if (stream) stream.free();
  stream = null;
  if (mode === currentMode && kws) {
    stream = kws.createStream();
    count = 0;
    return;
  }
  if (kws) kws.free();
  currentMode = mode;
  count = 0;
  const modelConfig = {
    transducer: { encoder: 'encoder.onnx', decoder: 'decoder.onnx', joiner: 'joiner.onnx' },
    tokens: 'tokens.txt',
    provider: 'cpu',
    numThreads: 1,
    debug: 0,
  };
  kws = createKws(engine, {
    featConfig: { samplingRate: 16000, featureDim: 80 },
    modelConfig,
    maxActivePaths: 8,
    numTrailingBlanks: 1,
    keywordsScore: 2,
    keywordsThreshold: mode === 'strict' ? 0.25 : mode === 'sensitive' ? 0.07 : 0.15,
    keywords: '▁HE Y ▁S I EN @scion',
  });
  stream = kws.createStream();
}
async function init() {
  const [rtBytes, kwsBytes, wasmBytes] = await Promise.all([
    fetchVerifiedAsset('runtime.js'),
    fetchVerifiedAsset('kws.js'),
    fetchVerifiedAsset('runtime.wasm'),
  ]);
  void rtBytes;
  void kwsBytes;
  const wasmBlobUrl = URL.createObjectURL(new Blob([wasmBytes], { type: 'application/wasm' }));
  try {
    engine = await Module({ locateFile: () => wasmBlobUrl });
  } finally {
    URL.revokeObjectURL(wasmBlobUrl);
  }
  for (const f of ['tokens.txt', 'encoder.onnx', 'decoder.onnx', 'joiner.onnx']) {
    const bytes = await fetchVerifiedAsset(f);
    engine.FS.writeFile('/' + f, bytes);
  }
  reset('normal');
  postMessage({ type: 'ready' });
}
onmessage = ({ data }) => {
  if (data.stop) {
    if (stream) stream.free();
    stream = null;
    return;
  }
  if (data.reset) {
    generation = data.generation;
    reset(data.reset);
    postMessage({ type: 'armed', generation });
    return;
  }
  if (data.done) {
    postMessage({ type: 'done', generation, seq: data.seq });
    return;
  }
  if (!stream) return;
  count += data.length;
  stream.acceptWaveform(16000, data);
  while (kws.isReady(stream)) {
    kws.decode(stream);
    const r = kws.getResult(stream);
    if (r.keyword) {
      stream.free();
      stream = null;
      let phraseStartSample;
      let phraseEndSample;
      if (
        BOUNDARY_MODE === 'validated_phrase_end' &&
        Array.isArray(r.timestamps) &&
        r.timestamps.length > 0 &&
        typeof r.start_time === 'number'
      ) {
        const firstSec = r.start_time + r.timestamps[0];
        const lastSec = r.start_time + r.timestamps[r.timestamps.length - 1];
        if (Number.isFinite(firstSec) && Number.isFinite(lastSec) && lastSec >= firstSec) {
          phraseStartSample = Math.max(0, Math.round(firstSec * 16000));
          // Advance 3 Zipformer2 encoder frames (120 ms) past the last emitted BPE token
          // to clear final-phoneme decay strictly after the wake phrase, clamped to count.
          phraseEndSample = Math.min(count, Math.max(phraseStartSample, Math.round((lastSec + 0.12) * 16000)));
        }
      }
      postMessage({
        type: 'wake',
        generation,
        samples: count,
        phraseStartSample,
        phraseEndSample,
      });
      return;
    }
  }
};
init().catch((e) => postMessage({ type: 'error', message: String(e) }));
`;
}

const LAB_HTML = `<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>Scion Voice Hotword Lab (Offline Loopback)</title>
    <link rel="stylesheet" href="/src/styles/theme.css" />
    <style>
      body {
        margin: 0;
        background: var(--scion-bg);
        color: var(--scion-text);
        font-family: var(--scion-font-sans);
      }
      .lab-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 0.75rem 1rem;
        border-bottom: 1px solid var(--scion-border);
        background: var(--scion-surface);
      }
      .lab-brand {
        font-weight: 600;
        font-size: 0.9375rem;
      }
      .lab-main {
        max-width: 64rem;
        margin: 0 auto;
        padding: 1rem;
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }
      .lab-test-banner,
      .lab-receipt-card {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        padding: 0.75rem 1rem;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }
      .lab-test-heading {
        margin: 0;
        font-size: 0.9375rem;
        font-weight: 600;
      }
      .lab-test-copy {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
        line-height: 1.45;
      }
      .lab-receipt-row {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
      }
      .lab-receipt-status {
        margin: 0;
        font-size: 0.875rem;
        font-weight: 600;
      }
      .lab-replay-actions {
        display: inline-flex;
        flex-wrap: wrap;
        gap: 0.5rem;
      }
      .lab-btn {
        padding: 0.375rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        font-size: 0.8125rem;
        font-weight: 500;
        cursor: pointer;
      }
      .lab-btn:disabled {
        opacity: 0.55;
        cursor: not-allowed;
      }
    </style>
  </head>
  <body>
    <header class="lab-header">
      <span class="lab-brand">Hotword test · On this device</span>
      <scion-voice-mic-button id="toolbar-mic"></scion-voice-mic-button>
    </header>
    <main class="lab-main">
      <section class="lab-test-banner" data-lab-isolation-banner aria-label="Hotword test notice">
        <p class="lab-test-heading" data-lab-heading>Hotword test · On this device</p>
        <p class="lab-test-copy" data-lab-promise></p>
        <p class="lab-test-copy" data-lab-replay-disclosure>
          Optional local replay holds only your latest decoded test request in volatile memory. Kept in this tab until the next attempt or Stop.
        </p>
      </section>
      <scion-page-voice id="voice-page"></scion-page-voice>
      <section class="lab-receipt-card" data-lab-receipt-panel aria-label="Test request receipt">
        <div class="lab-receipt-row">
          <p class="lab-receipt-status" data-lab-receipt-status role="status" aria-live="polite">
            No test request captured yet.
          </p>
          <div class="lab-replay-actions">
            <button type="button" class="lab-btn" data-lab-play-replay disabled>
              Play last test request
            </button>
            <button type="button" class="lab-btn" data-lab-clear-replay disabled>
              Clear
            </button>
          </div>
        </div>
        <p class="lab-test-copy" data-lab-replay-note>
          Kept in this tab until the next attempt or Stop.
        </p>
      </section>
    </main>
    <script type="module" src="/e2e/voice-hotword/lab-entry.ts"></script>
  </body>
</html>`;

// Minimal RFC 6455 WebSocket frame encoder/decoder for the local mock Live relay.
function sendWsText(socket, text) {
  const payload = Buffer.from(text, 'utf8');
  let header;
  if (payload.length < 126) {
    header = Buffer.from([0x81, payload.length]);
  } else if (payload.length < 65536) {
    header = Buffer.alloc(4);
    header[0] = 0x81;
    header[1] = 126;
    header.writeUInt16BE(payload.length, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = 0x81;
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(payload.length), 2);
  }
  socket.write(Buffer.concat([header, payload]));
}

function sendWsClose(socket, code = 1000) {
  const buf = Buffer.alloc(4);
  buf[0] = 0x88;
  buf[1] = 2;
  buf.writeUInt16BE(code, 2);
  socket.write(buf);
}

const mockStats = {
  preActivationBinaryBytes: 0,
  utterances: [],
  activeUtterance: null,
};

function resetMockStats() {
  mockStats.preActivationBinaryBytes = 0;
  mockStats.utterances = [];
  mockStats.activeUtterance = null;
}

function handleWsConnection(socket, head) {
  let buf = head && head.length ? Buffer.from(head) : Buffer.alloc(0);

  const drain = () => {
    while (buf.length >= 2) {
      const b0 = buf[0];
      const b1 = buf[1];
      const opcode = b0 & 0x0f;
      const masked = (b1 & 0x80) !== 0;
      let len = b1 & 0x7f;
      let offset = 2;
      if (len === 126) {
        if (buf.length < 4) return;
        len = buf.readUInt16BE(2);
        offset = 4;
      } else if (len === 127) {
        if (buf.length < 10) return;
        len = Number(buf.readBigUInt64BE(2));
        offset = 10;
      }
      const maskLen = masked ? 4 : 0;
      if (!Number.isSafeInteger(len) || len < 0 || len > MAX_WS_FRAME_BYTES) {
        sendWsClose(socket, 1009);
        socket.end();
        return;
      }
      if (buf.length < offset + maskLen + len) return;
      const maskKey = masked ? buf.subarray(offset, offset + 4) : null;
      const payload = Buffer.from(buf.subarray(offset + maskLen, offset + maskLen + len));
      buf = buf.subarray(offset + maskLen + len);
      if (maskKey) {
        for (let i = 0; i < payload.length; i++) payload[i] ^= maskKey[i & 3];
      }

      if (opcode === 0x08) {
        sendWsClose(socket, 1000);
        socket.end();
        return;
      }
      if (opcode === 0x09) {
        // Pong
        const pong = Buffer.concat([Buffer.from([0x8a, payload.length]), payload]);
        socket.write(pong);
        continue;
      }
      if (opcode === 0x01) {
        let msg;
        try {
          msg = JSON.parse(payload.toString('utf8'));
        } catch {
          sendWsClose(socket, 1007);
          socket.end();
          return;
        }
        if (!msg || typeof msg !== 'object') return;
        if (msg.type === 'session.hello') {
          sendWsText(
            socket,
            JSON.stringify({
              v: 1,
              type: 'session.ready',
              session_id: 'vs_hotword_lab_1',
              epoch: 1,
              audio: {
                encoding: 'pcm16',
                sample_rate_hz: 24000,
                channels: 1,
                frame_duration_ms: 20,
              },
              credit_window_frames: 24,
              idle_timeout_ms: 120000,
              pending_count: 0,
              reconciled: true,
              auto_turns: true,
            })
          );
        } else if (msg.type === 'input.start') {
          const rec = {
            utteranceId: msg.utterance_id,
            streamId: msg.stream_id,
            trigger: msg.trigger,
            frames: 0,
            pcmBytes: 0,
            pcmChunks: [],
            disposition: null,
            reason: null,
            ackSummary: null,
          };
          mockStats.activeUtterance = rec;
          mockStats.utterances.push(rec);
        } else if (msg.type === 'input.end') {
          const cur = mockStats.activeUtterance;
          if (cur && cur.utteranceId === msg.utterance_id) {
            cur.disposition = msg.disposition;
            cur.reason = msg.reason;
            mockStats.activeUtterance = null;
            if (msg.disposition === 'commit') {
              const ms = Math.round((cur.pcmBytes / 2 / 24000) * 1000);
              const summary = `Test acknowledgment: received ${ms} ms of audio.`;
              cur.ackSummary = summary;
              sendWsText(
                socket,
                JSON.stringify({
                  v: 1,
                  type: 'tool.result',
                  utterance_id: msg.utterance_id,
                  tool: 'mock_test_ack',
                  status: 'ok',
                  summary,
                })
              );
            }
          }
        }
      } else if (opcode === 0x02) {
        const pcmSlice = payload.length > 36 ? payload.subarray(36) : Buffer.alloc(0);
        const pcmBytes = pcmSlice.length;
        if (!mockStats.activeUtterance) {
          mockStats.preActivationBinaryBytes += pcmBytes;
        } else {
          mockStats.activeUtterance.frames++;
          mockStats.activeUtterance.pcmBytes += pcmBytes;
          mockStats.activeUtterance.pcmChunks.push(Buffer.from(pcmSlice));
        }
      }
    }
  };
  socket.on('data', (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    drain();
  });
  if (buf.length > 0) drain();
}

function serveStaticFile(res, baseDir, relPath) {
  const resolvedBase = path.resolve(baseDir);
  const fullPath = path.resolve(resolvedBase, relPath);
  const rel = path.relative(resolvedBase, fullPath);
  if (
    !rel ||
    rel.startsWith('..') ||
    path.isAbsolute(rel) ||
    !fs.existsSync(fullPath) ||
    fs.statSync(fullPath).isDirectory()
  ) {
    res.writeHead(404);
    res.end('Not found');
    return;
  }
  const ext = path.extname(fullPath);
  res.writeHead(200, {
    'Content-Type': MIME[ext] || 'application/octet-stream',
    'Cache-Control': 'no-store',
  });
  fs.createReadStream(fullPath).pipe(res);
}

function isLoopbackHost(hostHeader) {
  return /^(127\.0\.0\.1|localhost)(:\d+)?$/i.test(String(hostHeader || ''));
}

function isAllowedLoopbackOrigin(originHeader) {
  if (!originHeader) return true;
  const escapedPort = String(PORT);
  return (
    originHeader === `http://127.0.0.1:${escapedPort}` ||
    originHeader === `http://localhost:${escapedPort}`
  );
}

async function main() {
  const webRoot = path.resolve(import.meta.dirname, '../..');
  const vite = await createViteServer({
    root: webRoot,
    server: {
      middlewareMode: true,
      watch: null,
      hmr: false,
    },
    appType: 'custom',
  });

  const server = http.createServer((req, res) => {
    if (!isLoopbackHost(req.headers.host)) {
      res.writeHead(403);
      res.end('Forbidden');
      return;
    }
    const url = new URL(req.url || '/', `http://127.0.0.1:${PORT}`);
    if (url.pathname === '/__health') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          ok: true,
          engineAvailable: fs.existsSync(path.join(ENGINE_DIR, 'runtime.wasm')),
          fixturesAvailable: fs.existsSync(path.join(FIXTURES_DIR, 'p3.pcm')),
          syntheticAvailable: fs.existsSync(path.join(SYNTHETIC_DIR, 'inbox_normal.pcm')),
        })
      );
      return;
    }
    if (url.pathname === '/__mock/stats') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          preActivationBinaryBytes: mockStats.preActivationBinaryBytes,
          utterances: mockStats.utterances.map((u) => ({
            utteranceId: u.utteranceId,
            streamId: u.streamId,
            trigger: u.trigger,
            frames: u.frames,
            pcmBytes: u.pcmBytes,
            disposition: u.disposition,
            reason: u.reason,
            ackSummary: u.ackSummary,
            pcmBase64: Buffer.concat(u.pcmChunks).toString('base64'),
          })),
        })
      );
      return;
    }
    if (url.pathname === '/__mock/reset' && req.method === 'POST') {
      if (!isAllowedLoopbackOrigin(req.headers.origin)) {
        res.writeHead(403);
        res.end('Forbidden');
        return;
      }
      resetMockStats();
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end('{"ok":true}');
      return;
    }
    if (url.pathname === '/hotword-worker.js') {
      const tamper = url.searchParams.get('tamper') || '';
      const boundary = url.searchParams.get('boundary') || 'validated_phrase_end';
      res.writeHead(200, {
        'Content-Type': 'application/javascript; charset=utf-8',
        'Cache-Control': 'no-store',
      });
      res.end(buildWorkerScript(tamper, boundary));
      return;
    }
    if (url.pathname.startsWith('/hotword-engine/')) {
      serveStaticFile(res, ENGINE_DIR, url.pathname.slice('/hotword-engine/'.length));
      return;
    }
    if (url.pathname.startsWith('/hotword-fixtures/')) {
      serveStaticFile(res, FIXTURES_DIR, url.pathname.slice('/hotword-fixtures/'.length));
      return;
    }
    if (url.pathname.startsWith('/hotword-synthetic/')) {
      serveStaticFile(res, SYNTHETIC_DIR, url.pathname.slice('/hotword-synthetic/'.length));
      return;
    }
    if (url.pathname === '/auth/me') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          id: 'lab-user-1',
          email: 'lab@example.test',
          preferences: { voiceMode: 'hotword', voiceHotwordPhrases: [] },
        })
      );
      return;
    }
    if (url.pathname === '/api/v1/voice/voices') {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ provider: 'mock', status: 'available', voices: [] }));
      return;
    }
    if (url.pathname.startsWith('/api/v1/voice/')) {
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ items: [], pending_count: 0, revision: 1 }));
      return;
    }
    if (url.pathname === '/' || url.pathname === '/voice-hotword-lab.html') {
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Permissions-Policy': 'microphone=(self)',
        'Content-Security-Policy':
          "default-src 'self'; script-src 'self' 'wasm-unsafe-eval' 'unsafe-inline'; worker-src 'self'; connect-src 'self' ws://127.0.0.1:*; style-src 'self' 'unsafe-inline'; img-src 'self' data:",
      });
      res.end(LAB_HTML);
      return;
    }

    vite.middlewares(req, res, () => {
      res.writeHead(404);
      res.end('Not found');
    });
  });

  server.on('upgrade', (req, socket, head) => {
    if (!isLoopbackHost(req.headers.host) || !isAllowedLoopbackOrigin(req.headers.origin)) {
      socket.destroy();
      return;
    }
    const url = new URL(req.url || '/', `http://127.0.0.1:${PORT}`);
    if (url.pathname !== '/api/v1/voice/ws') {
      socket.destroy();
      return;
    }
    const key = req.headers['sec-websocket-key'];
    const accept = crypto
      .createHash('sha1')
      .update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`)
      .digest('base64');
    const proto = req.headers['sec-websocket-protocol'];
    const protoHeader = proto
      ? [`Sec-WebSocket-Protocol: ${String(proto).split(',')[0].trim()}`]
      : [];
    socket.write(
      [
        'HTTP/1.1 101 Switching Protocols',
        'Upgrade: websocket',
        'Connection: Upgrade',
        `Sec-WebSocket-Accept: ${accept}`,
        ...protoHeader,
        '',
        '',
      ].join('\r\n')
    );
    handleWsConnection(socket, head);
  });

  server.listen(PORT, '127.0.0.1', () => {
    console.info(`voice-hotword loopback shell listening on http://127.0.0.1:${PORT}`);
  });
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
