// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * Minimal static HTTP server for the built web client (`web/dist/client`)
 * used by the perf-budgets Playwright suite.
 *
 * Replaces `npm run dev` (Vite dev server) so no file watchers (inotify) are
 * opened and the suite measures the production bundle rather than unbundled
 * dev-server modules. Because Vite builds `src/client/main.ts` as a library-
 * style entry without emitting `dist/client/index.html` (the Go hub renders
 * the SPA shell in production), this server transforms `web/index.html` to
 * point at `/assets/main.js` and adds `<link rel="modulepreload">` hints from
 * `dist/client/.vite/manifest.json`, matching `pkg/hub/web.go`.
 */

import { existsSync, readFileSync, statSync } from 'node:fs';
import { createServer } from 'node:http';
import path, { extname, join, posix, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const WEB_DIR = resolve(fileURLToPath(new URL('../../', import.meta.url)));
const DIST_DIR = join(WEB_DIR, 'dist', 'client');
const INDEX_HTML_PATH = join(WEB_DIR, 'index.html');
const MANIFEST_PATH = join(DIST_DIR, '.vite', 'manifest.json');

const MIME_TYPES = {
  '.css': 'text/css; charset=utf-8',
  '.html': 'text/html; charset=utf-8',
  '.ico': 'image/x-icon',
  '.js': 'application/javascript; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.mjs': 'application/javascript; charset=utf-8',
  '.png': 'image/png',
  '.svg': 'image/svg+xml',
  '.txt': 'text/plain; charset=utf-8',
  '.webmanifest': 'application/manifest+json',
  '.woff': 'font/woff',
  '.woff2': 'font/woff2',
};

function parseArgs(argv) {
  let host = '127.0.0.1';
  let port = 4537;
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === '--host' && argv[i + 1]) {
      host = argv[++i];
    } else if (arg === '--port' && argv[i + 1]) {
      port = Number.parseInt(argv[++i], 10);
    }
  }
  if (!Number.isInteger(port) || port <= 0 || port > 65535) {
    throw new Error(`invalid --port: ${port}`);
  }
  return { host, port };
}

/**
 * Mirrors `shellModulePreloadsFromManifest` in `pkg/hub/web.go`: walks the
 * static `imports` of the `assets/main.js` entry in `.vite/manifest.json`
 * depth-first and returns `/assets/...` paths for `<link rel="modulepreload">`.
 */
function readModulePreloads(manifestPath) {
  if (!existsSync(manifestPath)) return [];
  const manifest = JSON.parse(readFileSync(manifestPath, 'utf8'));
  const entryKey = Object.keys(manifest).find(
    (k) => manifest[k]?.isEntry && manifest[k]?.file === 'assets/main.js'
  );
  if (!entryKey) return [];
  const preloads = [];
  const seen = new Set([entryKey]);
  const walk = (key) => {
    const imports = manifest[key]?.imports ?? [];
    for (const imp of imports) {
      if (seen.has(imp)) continue;
      seen.add(imp);
      const chunk = manifest[imp];
      if (!chunk?.file) continue;
      if (/^assets\/[A-Za-z0-9_./-]+\.js$/.test(chunk.file)) {
        preloads.push(`/${chunk.file}`);
      }
      walk(imp);
    }
  };
  walk(entryKey);
  return preloads;
}

function buildSpaShellHtml() {
  const mainBundle = join(DIST_DIR, 'assets', 'main.js');
  if (!existsSync(mainBundle)) {
    throw new Error(
      `Built client bundle not found at ${mainBundle}. Run "npm run build" in web/ first.`
    );
  }
  const preloads = readModulePreloads(MANIFEST_PATH);
  const preloadTags = preloads
    .map((href) => `  <link rel="modulepreload" href="${href}" />`)
    .join('\n');

  let html = readFileSync(INDEX_HTML_PATH, 'utf8');
  // Dev-only node_modules theme links do not exist in dist/client; Shoelace
  // theme CSS is bundled into dist/client/assets/shoelace-*.css and loaded by
  // Vite's preload helper at runtime, matching pkg/hub/web.go.
  html = html.replace(
    /^[ \t]*<link rel="stylesheet" href="\/node_modules\/@shoelace-style\/shoelace\/dist\/themes\/(?:light|dark)\.css" \/>\r?\n?/gm,
    ''
  );
  const devEntryTag = '<script type="module" src="/src/client/main.ts"></script>';
  if (!html.includes(devEntryTag)) {
    throw new Error(`Expected dev entry script tag in ${INDEX_HTML_PATH}`);
  }
  const prodEntryTags = preloadTags
    ? `${preloadTags}\n  <script type="module" src="/assets/main.js"></script>`
    : '<script type="module" src="/assets/main.js"></script>';
  html = html.replace(devEntryTag, prodEntryTags);
  return html;
}

export function resolveStaticCandidate(pathname, distDir = DIST_DIR, pathImpl = path) {
  let decoded;
  try {
    decoded = decodeURIComponent(pathname);
  } catch {
    return null;
  }
  if (decoded.includes('\0') || decoded.includes('\\')) return null;
  if (decoded.split('/').some((seg) => seg === '..')) return null;
  const rel = posix.normalize(decoded).replace(/^\/+/, '');
  if (!rel || rel === '.' || rel.startsWith('..')) return null;
  // Never serve dot-files or dot-directories (e.g. /.vite/manifest.json).
  if (rel.split('/').some((seg) => seg.startsWith('.'))) return null;
  const full = pathImpl.resolve(distDir, ...rel.split('/'));
  const relPath = pathImpl.relative(distDir, full);
  if (
    !relPath ||
    relPath === '..' ||
    relPath.startsWith(`..${pathImpl.sep}`) ||
    pathImpl.isAbsolute(relPath)
  ) {
    return null;
  }
  return full;
}

function resolveStaticFile(pathname) {
  const full = resolveStaticCandidate(pathname);
  if (!full) return null;
  if (!existsSync(full)) return null;
  const st = statSync(full);
  if (!st.isFile()) return null;
  return full;
}

function main() {
  const { host, port } = parseArgs(process.argv.slice(2));
  const spaHtml = buildSpaShellHtml();

  const server = createServer((req, res) => {
    if (req.method !== 'GET' && req.method !== 'HEAD') {
      res.writeHead(405, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('Method Not Allowed');
      return;
    }
    const url = new URL(req.url ?? '/', `http://${host}:${port}`);
    const pathname = url.pathname;

    const filePath = resolveStaticFile(pathname);
    if (filePath) {
      const contentType = MIME_TYPES[extname(filePath)] ?? 'application/octet-stream';
      const body = readFileSync(filePath);
      res.writeHead(200, {
        'Content-Type': contentType,
        'Content-Length': body.byteLength,
        'Cache-Control': pathname.startsWith('/assets/') ? 'public, max-age=31536000' : 'no-cache',
      });
      res.end(req.method === 'HEAD' ? undefined : body);
      return;
    }

    // Missing asset paths return 404 rather than silently serving the SPA shell.
    if (
      pathname.startsWith('/assets/') ||
      pathname.startsWith('/shoelace/') ||
      extname(pathname) !== ''
    ) {
      res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('Not Found');
      return;
    }

    const body = Buffer.from(spaHtml, 'utf8');
    res.writeHead(200, {
      'Content-Type': 'text/html; charset=utf-8',
      'Content-Length': body.byteLength,
      'Cache-Control': 'no-cache',
    });
    res.end(req.method === 'HEAD' ? undefined : body);
  });

  server.listen(port, host, () => {
    console.log(`perf-budgets static server listening on http://${host}:${port} (dist/client)`);
  });

  for (const signal of ['SIGINT', 'SIGTERM']) {
    process.on(signal, () => {
      server.close(() => process.exit(0));
    });
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main();
}
