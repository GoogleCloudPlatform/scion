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

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

import {
  MAX_MANIFEST_BYTES,
  parseAndValidateManifestBytes,
  validateManifestObject,
} from './validate-pack.mjs';
import { RAIL_STATES, buildPreviewHtml, generatePreviewBundle } from './render-preview.mjs';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, '../../..');
const validateScript = path.join(__dirname, 'validate-pack.mjs');
const renderScript = path.join(__dirname, 'render-preview.mjs');
const pocketBotsPath = path.join(repoRoot, 'pkg/hub/avatars/pocket_bots_manifest.json');

function makeSampleFamilyPack(overrides = {}) {
  return {
    format_version: 1,
    pack_id: 'window-garden',
    content_version: '1.0.0',
    kind: 'family',
    display_name: 'Window Garden',
    description: 'Potted botanical companions with panel-less and visor faces.',
    author: 'Scion Studio',
    license: 'Apache-2.0',
    credits: 'Original vector geometry.',
    palettes: [
      {
        id: 'sage',
        label: 'Sage',
        light: '#d8f3dc',
        enamel: '#52b788',
        shadow: '#2d6a4f',
        rim: '#1b4332',
        eyes: '#e9f5db',
        gradients: {
          case: [
            { offset: 0, color: '#d8f3dc', opacity: 1 },
            { offset: 1, color: '#2d6a4f', opacity: 1 },
          ],
        },
      },
      {
        id: 'terracotta',
        label: 'Terracotta',
        light: '#ffd8be',
        enamel: '#e07a5f',
        shadow: '#9e4733',
        rim: '#5c2419',
        eyes: '#fff1e6',
      },
    ],
    bodies: [
      {
        id: 'sprout-pot',
        name: 'Sprout Pot',
        default_palette: 'sage',
        description: 'Clay planter with twin leaves',
        expression: 'smile',
        pale: false,
        face: {
          x: 28,
          y: 44,
          width: 44,
          height: 26,
          rx: 10,
          panel: 'none',
          pigment: 'rim',
        },
        back_accessories: [
          {
            kind: 'line-path',
            part: 'sprout',
            d: 'M50 30Q52 16 50 10',
            stroke: 'shadow',
            stroke_width: 4,
          },
          {
            kind: 'circle',
            part: 'sprout',
            cx: 50,
            cy: 10,
            r: 5,
            fill: 'light',
          },
        ],
        shell: [
          {
            kind: 'rect',
            x: 22,
            y: 30,
            width: 56,
            height: 52,
            rx: 16,
            fill: '@case',
            stroke: 'shadow',
            stroke_width: 1.2,
          },
        ],
        front_accessories: [
          {
            kind: 'line-path',
            detail: true,
            flat_only: true,
            d: 'M32 36H48',
            stroke: 'light',
            stroke_width: 2.5,
          },
        ],
        hero_layers: [
          {
            kind: 'circle',
            hero_only: true,
            cx: 36,
            cy: 40,
            r: 5,
            fill: 'highlight',
            opacity: 0.28,
          },
        ],
        gesture: {
          part: 'sprout',
          preset: 'antenna-flex',
          origin: '50px 30px',
          summary: 'Sprout sways on each landing',
        },
      },
      {
        id: 'fern-jar',
        name: 'Fern Jar',
        default_palette: 'terracotta',
        description: 'Glass terrarium with side fronds',
        expression: 'round',
        pale: false,
        face: {
          x: 26,
          y: 36,
          width: 48,
          height: 30,
          rx: 12,
          panel: 'visor',
        },
        back_accessories: [
          {
            kind: 'mirror',
            mirror_part: 'fronds',
            primitives: [
              {
                kind: 'path',
                d: 'M20 48Q8 40 12 58Z',
                fill: '@trim',
              },
            ],
          },
        ],
        shell: [
          {
            kind: 'circle',
            cx: 50,
            cy: 52,
            r: 30,
            fill: '@case',
          },
        ],
        gesture: {
          part: 'fronds',
          preset: 'fins-fan',
          origin: '22px 52px',
          summary: 'Side fronds fan outward during active state',
        },
      },
    ],
    ...overrides,
  };
}

test('validate-pack accepts built-in pocket_bots_manifest.json with --allow-builtin and rejects without it', () => {
  const raw = fs.readFileSync(pocketBotsPath);

  // Without allowBuiltin, reserved pack_id "pocket-bots" is rejected for external imports.
  const externalRes = parseAndValidateManifestBytes(raw);
  assert.equal(externalRes.valid, false);
  assert.ok(
    externalRes.issues.some((i) => i.path === 'pack_id' && i.code === 'reserved_pack_id'),
    'expected reserved_pack_id error for pocket-bots without --allow-builtin'
  );

  // With allowBuiltin, the full 20-body x 5-palette built-in manifest passes.
  const builtinRes = parseAndValidateManifestBytes(raw, { allowBuiltin: true });
  assert.equal(builtinRes.valid, true, JSON.stringify(builtinRes.issues));
  assert.equal(builtinRes.manifest.bodies.length, 20);
  assert.equal(builtinRes.manifest.palettes.length, 5);

  // CLI smoke check with --allow-builtin.
  const out = execFileSync(process.execPath, [validateScript, '--allow-builtin', pocketBotsPath], {
    encoding: 'utf8',
  });
  assert.match(out, /VALID avatar pack: pocket-bots@1 \(family\) — 20 bodies × 5 palettes/);
});

test('validate-pack accepts valid custom family pack and portrait pack', () => {
  const family = makeSampleFamilyPack();
  const famRes = parseAndValidateManifestBytes(Buffer.from(JSON.stringify(family)));
  assert.equal(famRes.valid, true, JSON.stringify(famRes.issues));

  const portrait = makeSampleFamilyPack({
    pack_id: 'single-sprout-portrait',
    kind: 'portrait',
    palettes: [family.palettes[0]],
    bodies: [family.bodies[0]],
  });
  const portRes = parseAndValidateManifestBytes(Buffer.from(JSON.stringify(portrait)), {
    requireKindPortrait: true,
  });
  assert.equal(portRes.valid, true, JSON.stringify(portRes.issues));
});

test('validate-pack rejects malformed, oversized, and malicious manifests', () => {
  // 1. Oversized (> 512 KiB)
  const oversized = Buffer.alloc(MAX_MANIFEST_BYTES + 1, 'a');
  const overRes = parseAndValidateManifestBytes(oversized);
  assert.equal(overRes.valid, false);
  assert.equal(overRes.issues[0].code, 'payload_too_large');

  // 2. NUL byte
  const nulRes = parseAndValidateManifestBytes(Buffer.from('{"pack_id":"x\u0000y"}'));
  assert.equal(nulRes.valid, false);
  assert.equal(nulRes.issues[0].code, 'unsafe_content');

  // 3. Forbidden active / remote tokens
  for (const token of [
    '<script>alert(1)</script>',
    'javascript:alert(1)',
    'https://evil.example/a.svg',
    'url(#x)',
    'onclick=alert(1)',
    'onload',
  ]) {
    const bad = makeSampleFamilyPack({ description: `bad ${token}` });
    const res = parseAndValidateManifestBytes(Buffer.from(JSON.stringify(bad)));
    assert.equal(res.valid, false, `expected rejection for token ${token}`);
    assert.equal(res.issues[0].code, 'unsafe_content');
  }

  // 4. Unknown field
  const unknownField = makeSampleFamilyPack({ extra_field: true });
  const unkIssues = validateManifestObject(unknownField);
  assert.ok(unkIssues.some((i) => i.code === 'unknown_field' && i.path === 'extra_field'));

  // 5. Reserved pack IDs
  for (const reserved of ['off', 'mix', 'auto', 'default', 'none', 'pocket-bots']) {
    const bad = makeSampleFamilyPack({ pack_id: reserved });
    const issues = validateManifestObject(bad);
    assert.ok(
      issues.some((i) => i.code === 'reserved_pack_id'),
      `expected reserved_pack_id for ${reserved}`
    );
  }

  // 6. Gradient < 2 stops and non-monotonic offsets
  const badGrad = makeSampleFamilyPack();
  badGrad.palettes[0].gradients = {
    case: [{ offset: 0, color: '#ffffff' }],
    trim: [
      { offset: 0.8, color: '#ffffff' },
      { offset: 0.2, color: '#000000' },
    ],
  };
  const gradIssues = validateManifestObject(badGrad);
  assert.ok(gradIssues.some((i) => i.code === 'insufficient_gradient_stops'));
  assert.ok(gradIssues.some((i) => i.code === 'invalid_order'));

  // 7. Mirror depth > 3
  const deepMirror = makeSampleFamilyPack();
  deepMirror.bodies[0].back_accessories = [
    {
      kind: 'mirror',
      primitives: [
        {
          kind: 'mirror',
          primitives: [
            {
              kind: 'mirror',
              primitives: [
                {
                  kind: 'mirror',
                  primitives: [{ kind: 'circle', cx: 10, cy: 10, r: 2, fill: 'light' }],
                },
              ],
            },
          ],
        },
      ],
    },
  ];
  const mirrorIssues = validateManifestObject(deepMirror);
  assert.ok(mirrorIssues.some((i) => i.code === 'mirror_depth_exceeded'));

  // 8. Gesture referencing hero_only or detail part
  const badGesture = makeSampleFamilyPack();
  badGesture.bodies[0].back_accessories = [
    {
      kind: 'circle',
      part: 'sprout',
      hero_only: true,
      cx: 50,
      cy: 10,
      r: 5,
      fill: 'light',
    },
  ];
  const gestureIssues = validateManifestObject(badGesture);
  assert.ok(gestureIssues.some((i) => i.code === 'unknown_part_ref'));

  // 9. Bad SVG path grammar & non-M start
  const badPath = makeSampleFamilyPack();
  badPath.bodies[0].shell = [{ kind: 'path', d: 'L10 10 Z', fill: '@case' }];
  const pathIssues = validateManifestObject(badPath);
  assert.ok(pathIssues.some((i) => i.code === 'invalid_path'));

  const badPathChars = makeSampleFamilyPack();
  badPathChars.bodies[0].shell = [{ kind: 'path', d: 'M10 10;alert(1)', fill: '@case' }];
  const pathCharIssues = validateManifestObject(badPathChars);
  assert.ok(pathCharIssues.some((i) => i.code === 'invalid_path'));

  // 10. UTF-8 BOM prefix
  const validJson = JSON.stringify(makeSampleFamilyPack());
  const bomBuf = Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), Buffer.from(validJson, 'utf8')]);
  const bomRes = parseAndValidateManifestBytes(bomBuf);
  assert.equal(bomRes.valid, false);
  assert.equal(bomRes.issues[0].code, 'invalid_json');

  // 11. Non-integer JSON number literals for format_version (1.0, 1e0)
  for (const literal of ['1.0', '1e0']) {
    const floatVerJson = validJson.replace('"format_version":1', `"format_version":${literal}`);
    const floatVerRes = parseAndValidateManifestBytes(Buffer.from(floatVerJson, 'utf8'));
    assert.equal(floatVerRes.valid, false, `expected rejection for format_version ${literal}`);
    assert.equal(floatVerRes.issues[0].code, 'invalid_json');
    assert.equal(floatVerRes.issues[0].path, 'format_version');
  }

  // 12. Wrong-typed ignored fields on primitives (must match typed JSON decoding)
  const badPrimX = makeSampleFamilyPack();
  badPrimX.bodies[0].shell = [{ kind: 'path', d: 'M20 20H80V80H20Z', fill: '@case', x: 'abc' }];
  const badPrimXIssues = validateManifestObject(badPrimX);
  assert.ok(badPrimXIssues.some((i) => i.code === 'invalid_json' && i.path.endsWith('.x')));

  const badPrimChildren = makeSampleFamilyPack();
  badPrimChildren.bodies[0].shell = [
    { kind: 'path', d: 'M20 20H80V80H20Z', fill: '@case', primitives: 'zzz' },
  ];
  const badPrimChildrenIssues = validateManifestObject(badPrimChildren);
  assert.ok(
    badPrimChildrenIssues.some((i) => i.code === 'invalid_json' && i.path.endsWith('.primitives'))
  );

  const badNestedChild = makeSampleFamilyPack();
  badNestedChild.bodies[0].shell = [
    { kind: 'path', d: 'M20 20H80V80H20Z', fill: '@case', primitives: [{ x: 'bad' }] },
  ];
  const badNestedChildIssues = validateManifestObject(badNestedChild);
  assert.ok(
    badNestedChildIssues.some((i) => i.code === 'invalid_json' && i.path.endsWith('.primitives[0].x'))
  );
});

test('render-preview generates hero sheet, 16/28 px collision review, 6-state motion preview, and escapes metadata safely', () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'avatar-preview-test-'));
  try {
    const pack = makeSampleFamilyPack({
      display_name: 'Window & Garden "Edition" <Preview>',
      author: `Alice & Bob '26`,
      credits: 'A < B & C > D',
    });
    const packPath = path.join(tmpDir, 'pack.json');
    const outDir = path.join(tmpDir, 'out');
    fs.writeFileSync(packPath, JSON.stringify(pack, null, 2));

    const res = generatePreviewBundle(packPath, outDir);
    assert.equal(res.outPath, path.join(outDir, 'index.html'));
    const html = fs.readFileSync(res.outPath, 'utf8');

    // No <script> tags at all in generated preview HTML.
    assert.doesNotMatch(html, /<script\b/i);

    // Metadata HTML-escaped safely.
    assert.match(html, /Window &amp; Garden &quot;Edition&quot; &lt;Preview&gt;/);
    assert.match(html, /Alice &amp; Bob &#39;26/);
    assert.match(html, /A &lt; B &amp; C &gt; D/);
    assert.doesNotMatch(html, /<Preview>/);

    // 1. Shaded hero sheet: 88 px on light & dark surfaces for all bodies & palettes.
    assert.match(html, /data-section="hero" data-surface="light"/);
    assert.match(html, /data-section="hero" data-surface="dark"/);
    assert.match(html, /width="88" height="88" viewBox="0 0 100 100"/);
    assert.match(html, /data-variant="shaded"/);

    // 2. Compact collision review: 16 px and 28 px on light & dark surfaces.
    assert.match(html, /data-section="collision" data-size="16" data-surface="light"/);
    assert.match(html, /data-section="collision" data-size="16" data-surface="dark"/);
    assert.match(html, /data-section="collision" data-size="28" data-surface="light"/);
    assert.match(html, /data-section="collision" data-size="28" data-surface="dark"/);
    assert.match(html, /width="16" height="16"/);
    assert.match(html, /width="28" height="28"/);

    // 3. Six-state motion preview with padded motion viewBox (36 px flat rail + 56 px shaded conversation) and per-body gestures.
    assert.match(html, /data-section="motion" data-surface="light" data-variant="flat" data-size="36"/);
    assert.match(html, /data-section="motion" data-surface="dark" data-variant="flat" data-size="36"/);
    assert.match(html, /data-section="motion" data-surface="light" data-variant="shaded" data-size="56"/);
    assert.match(html, /data-section="motion" data-surface="dark" data-variant="shaded" data-size="56"/);
    assert.match(html, /width="36" height="36" viewBox="-8 -8 116 116"/);
    assert.match(html, /width="56" height="56" viewBox="-8 -8 116 116"/);
    assert.match(html, /@keyframes avatar-shift \{ 0%, 100% \{ transform: translateX\(-8px\); \} 50% \{ transform: translateX\(8px\); \} \}/);
    assert.match(html, /avatar-shift 2\.5s/);
    for (const st of RAIL_STATES) {
      assert.ok(html.includes(`data-state="${st}"`), `missing motion state ${st}`);
    }
    assert.match(html, /gesture-antenna-flex/);
    assert.match(html, /gesture-fins-fan/);

    // CLI smoke test on built-in pocket-bots with --allow-builtin.
    const pbOut = path.join(tmpDir, 'pocket-bots-out');
    const cliOut = execFileSync(
      process.execPath,
      [renderScript, '--allow-builtin', pocketBotsPath, pbOut],
      { encoding: 'utf8' }
    );
    assert.match(cliOut, /Generated preview bundle for pocket-bots@1/);
    assert.ok(fs.existsSync(path.join(pbOut, 'index.html')));
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test('render-preview refuses invalid manifests without creating output', () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'avatar-preview-invalid-'));
  try {
    const badPath = path.join(tmpDir, 'bad.json');
    const outDir = path.join(tmpDir, 'out');
    fs.writeFileSync(badPath, JSON.stringify({ format_version: 99, pack_id: 'bad' }));
    assert.throws(() => generatePreviewBundle(badPath, outDir), /Refusing to render invalid/);
    assert.equal(fs.existsSync(path.join(outDir, 'index.html')), false);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test('buildPreviewHtml produces unique instance-scoped gradient IDs across all shaded SVGs', () => {
  const html = buildPreviewHtml(makeSampleFamilyPack());
  const matches = [...html.matchAll(/<linearGradient id="([^"]+)"/g)].map((m) => m[1]);
  assert.ok(matches.length > 0, 'expected shaded linearGradients');
  assert.equal(new Set(matches).size, matches.length, 'gradient IDs must be unique per SVG instance');
});
