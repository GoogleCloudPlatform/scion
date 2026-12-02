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

import { describe, it, expect } from 'vitest';
import {
  MAX_ATTACHMENT_NAME_RUNES,
  deduplicateAttachmentFiles,
  reduceAttachmentName,
} from './attachment-name.js';

function makeFile(
  name: string,
  content = 'x',
  type = 'image/png',
  lastModified = 1700000000000
): File {
  return new File([content], name, { type, lastModified });
}

describe('reduceAttachmentName (mirrors pkg/messaging/attachment_name.go)', () => {
  const cases: Array<[string, string, string]> = [
    ['empty falls back to attachment', '', 'attachment'],
    ['short name unchanged', 'report-2026_1.txt', 'report-2026_1.txt'],
    ['spaces and symbols become underscores', 'my screenshot (1).png', 'my_screenshot__1_.png'],
    ['leading dot gets attachment prefix', '.env', 'attachment-.env'],
    ['leading dash gets attachment prefix', '-flag.txt', 'attachment--flag.txt'],
    ['exact limit with extension unchanged', `${'a'.repeat(116)}.txt`, `${'a'.repeat(116)}.txt`],
    ['one over limit preserves extension', `${'a'.repeat(117)}.txt`, `${'a'.repeat(116)}.txt`],
    [
      'truncation does not expose earlier blocked-looking suffix',
      `${'x'.repeat(117)}.sh_notes.txt`,
      `${'x'.repeat(116)}.txt`,
    ],
    [
      'multi-dot name preserves final extension',
      `${'x'.repeat(120)}.tar.gz`,
      `${'x'.repeat(117)}.gz`,
    ],
    [
      'leading dot near limit preserves extension after prefix',
      `.${'a'.repeat(115)}.txt`,
      `attachment-.${'a'.repeat(104)}.txt`,
    ],
    [
      'leading dash near limit preserves extension after prefix',
      `-${'a'.repeat(115)}.pdf`,
      `attachment--${'a'.repeat(104)}.pdf`,
    ],
    ['multibyte utf8 stem preserves extension', `${'é'.repeat(120)}.txt`, `${'_'.repeat(116)}.txt`],
    ['astral plane emoji counts as one rune', '😀.png', '_.png'],
    ['no extension truncates to limit', 'x'.repeat(150), 'x'.repeat(120)],
    ['trailing dot alone is not kept as extension', `${'x'.repeat(125)}.`, 'x'.repeat(120)],
    [
      'longest preservable extension keeps 1-rune stem',
      `${'a'.repeat(10)}.${'b'.repeat(118)}`,
      `a.${'b'.repeat(118)}`,
    ],
    [
      'extension at limit falls back to prefix truncation',
      `a.${'b'.repeat(119)}`,
      `a.${'b'.repeat(118)}`,
    ],
    [
      'extension over limit falls back to prefix truncation',
      `a.${'b'.repeat(130)}`,
      `a.${'b'.repeat(118)}`,
    ],
  ];

  for (const [label, input, want] of cases) {
    it(label, () => {
      const got = reduceAttachmentName(input);
      expect(got).toBe(want);
      expect(got).toMatch(/^[A-Za-z0-9._-]+$/);
      expect(got.startsWith('.') || got.startsWith('-')).toBe(false);
      expect(got.length).toBeLessThanOrEqual(MAX_ATTACHMENT_NAME_RUNES);
    });
  }
});

describe('deduplicateAttachmentFiles (#10709)', () => {
  it('leaves non-colliding files untouched with original File instances', () => {
    const a = makeFile('alpha.png');
    const b = makeFile('beta.txt', 'hello', 'text/plain');
    const result = deduplicateAttachmentFiles([a, b], ['gamma.pdf']);

    expect(result).toHaveLength(2);
    expect(result[0]).toBe(a);
    expect(result[1]).toBe(b);
    expect(result.map((f) => f.name)).toEqual(['alpha.png', 'beta.txt']);
  });

  it('renames repeated image.png files within a batch and preserves file metadata', () => {
    const f1 = makeFile('image.png', 'one', 'image/png', 1001);
    const f2 = makeFile('image.png', 'two', 'image/png', 1002);
    const f3 = makeFile('image.png', 'three', 'image/png', 1003);

    const result = deduplicateAttachmentFiles([f1, f2, f3], []);

    expect(result.map((f) => f.name)).toEqual(['image.png', 'image (2).png', 'image (3).png']);
    expect(result[0]).toBe(f1);
    expect(result[1].type).toBe('image/png');
    expect(result[1].lastModified).toBe(1002);
    expect(result[2].size).toBe(f3.size);
  });

  it('deduplicates against already-queued names and skips occupied numbers', () => {
    const incoming = [makeFile('image.png'), makeFile('image.png')];
    const result = deduplicateAttachmentFiles(incoming, ['image.png', 'image (2).png']);

    expect(result.map((f) => f.name)).toEqual(['image (3).png', 'image (4).png']);
  });

  it('detects case-insensitive collisions', () => {
    const result = deduplicateAttachmentFiles([makeFile('IMAGE.PNG')], ['image.png']);

    expect(result.map((f) => f.name)).toEqual(['IMAGE (2).PNG']);
  });

  it('detects collisions after delivered-name mapping (space vs underscore, non-ASCII, leading dot)', () => {
    const spaceVsUnderscore = deduplicateAttachmentFiles(
      [makeFile('my_file.png')],
      ['my file.png']
    );
    expect(spaceVsUnderscore.map((f) => f.name)).toEqual(['my_file (2).png']);

    const unicodeCollision = deduplicateAttachmentFiles([makeFile('cafè.txt')], ['café.txt']);
    expect(unicodeCollision.map((f) => f.name)).toEqual(['cafè (2).txt']);
    expect(reduceAttachmentName(unicodeCollision[0].name).toLowerCase()).not.toBe(
      reduceAttachmentName('café.txt').toLowerCase()
    );

    const leadingDotCollision = deduplicateAttachmentFiles([makeFile('.env')], ['attachment-.env']);
    expect(leadingDotCollision.map((f) => f.name)).toEqual(['.env (2)']);
    expect(reduceAttachmentName(leadingDotCollision[0].name).toLowerCase()).not.toBe(
      reduceAttachmentName('attachment-.env').toLowerCase()
    );
  });

  it('avoids generating a candidate whose reduced name collides with an existing file', () => {
    const result = deduplicateAttachmentFiles(
      [makeFile('image.png')],
      ['image.png', 'image__2_.png']
    );
    expect(result.map((f) => f.name)).toEqual(['image (3).png']);
  });

  it('handles files without extensions, dotfiles, and multi-dot names', () => {
    const result = deduplicateAttachmentFiles(
      [makeFile('README'), makeFile('.gitignore'), makeFile('archive.tar.gz'), makeFile('note.')],
      ['README', '.gitignore', 'archive.tar.gz', 'note.']
    );
    expect(result.map((f) => f.name)).toEqual([
      'README (2)',
      '.gitignore (2)',
      'archive.tar (2).gz',
      'note. (2)',
    ]);
  });

  it('deduplicates over-limit names (>120 runes) so reduced delivered names stay unique', () => {
    const existing = `${'a'.repeat(125)}.png`;
    const incoming1 = makeFile(`${'a'.repeat(126)}.png`);
    const incoming2 = makeFile(`${'a'.repeat(127)}.png`);

    const result = deduplicateAttachmentFiles([incoming1, incoming2], [existing]);
    const reducedNames = [existing, ...result.map((f) => f.name)].map((n) =>
      reduceAttachmentName(n).toLowerCase()
    );

    expect(new Set(reducedNames).size).toBe(3);
    expect(result[0].name.endsWith(' (2).png')).toBe(true);
    expect(result[1].name.endsWith(' (3).png')).toBe(true);
  });
});
