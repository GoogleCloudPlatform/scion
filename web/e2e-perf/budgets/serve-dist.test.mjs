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

import test from 'node:test';
import assert from 'node:assert/strict';
import path from 'node:path';

import { resolveStaticCandidate } from './serve-dist.mjs';

test('resolveStaticCandidate resolves valid assets on POSIX and Windows', () => {
  assert.equal(
    resolveStaticCandidate('/assets/main.js', '/repo/web/dist/client', path.posix),
    '/repo/web/dist/client/assets/main.js'
  );
  assert.equal(
    resolveStaticCandidate('/assets/main.js', 'C:\\repo\\web\\dist\\client', path.win32),
    'C:\\repo\\web\\dist\\client\\assets\\main.js'
  );
  assert.equal(
    resolveStaticCandidate(
      '/shoelace/assets/icons/cpu.svg',
      'C:\\repo\\web\\dist\\client',
      path.win32
    ),
    'C:\\repo\\web\\dist\\client\\shoelace\\assets\\icons\\cpu.svg'
  );
});

test('resolveStaticCandidate rejects traversal, dot-files, backslashes, and malformed encodings', () => {
  const cases = [
    '/',
    '/../package.json',
    '/%2e%2e/package.json',
    '/assets/../../package.json',
    '/..%5cpackage.json',
    '/assets\\..\\..\\package.json',
    '/.vite/manifest.json',
    '/assets/.hidden',
    '/assets/main.js%00.png',
    '/%E0%A4%A',
  ];
  for (const pathname of cases) {
    assert.equal(
      resolveStaticCandidate(pathname, '/repo/web/dist/client', path.posix),
      null,
      `POSIX should reject ${pathname}`
    );
    assert.equal(
      resolveStaticCandidate(pathname, 'C:\\repo\\web\\dist\\client', path.win32),
      null,
      `Windows should reject ${pathname}`
    );
  }
});
