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
  MAX_TEMPLATE_OVERRIDES,
  sameTemplateOverrideMap,
  templateOverrideCollectionProblem,
  templateOverrideMapFromRows,
  templateOverrideModelMismatchHint,
  templateOverrideRowProblem,
  templateOverrideRowsFromMap,
  type TemplateOverrideRow,
} from './template-overrides.js';

function makeRow(overrides: Partial<TemplateOverrideRow> = {}): TemplateOverrideRow {
  return {
    key: 1,
    slug: 'developer',
    customSlug: false,
    harnessConfig: '',
    modelSelection: '',
    customModel: '',
    thinkingLevelText: '',
    ...overrides,
  };
}

describe('template-overrides pure helpers', () => {
  it('round-trips stored map to sorted rows and back', () => {
    let k = 0;
    const known = new Set(['coordinator', 'developer']);
    const stored = {
      developer: { harnessConfig: 'antigravity', model: 'large', thinkingLevel: 75 },
      researcher: { model: 'claude-opus-4-8' },
      coordinator: { harnessConfig: 'antigravity', model: 'xl' },
    };

    const rows = templateOverrideRowsFromMap(stored, known, () => ++k);
    expect(rows.map((r) => r.slug)).toEqual(['coordinator', 'developer', 'researcher']);
    expect(rows[0]).toMatchObject({
      slug: 'coordinator',
      customSlug: false,
      harnessConfig: 'antigravity',
      modelSelection: 'extra-large',
      customModel: '',
      thinkingLevelText: '',
    });
    expect(rows[1]).toMatchObject({
      slug: 'developer',
      customSlug: false,
      harnessConfig: 'antigravity',
      modelSelection: 'large',
      thinkingLevelText: '75',
    });
    expect(rows[2]).toMatchObject({
      slug: 'researcher',
      customSlug: true,
      modelSelection: 'other',
      customModel: 'claude-opus-4-8',
    });

    expect(templateOverrideMapFromRows(rows)).toEqual({
      coordinator: { harnessConfig: 'antigravity', model: 'extra-large' },
      developer: { harnessConfig: 'antigravity', model: 'large', thinkingLevel: 75 },
      researcher: { model: 'claude-opus-4-8' },
    });
  });

  it('compares maps deeply with sameTemplateOverrideMap', () => {
    expect(sameTemplateOverrideMap(undefined, {})).toBe(true);
    expect(
      sameTemplateOverrideMap(
        { dev: { harnessConfig: 'a', model: 'large' } },
        { dev: { harnessConfig: 'a', model: 'large', thinkingLevel: null } }
      )
    ).toBe(true);
    expect(
      sameTemplateOverrideMap(
        { dev: { harnessConfig: 'a', model: 'large' } },
        { dev: { harnessConfig: 'a', model: 'medium' } }
      )
    ).toBe(false);
    expect(
      sameTemplateOverrideMap(
        { dev: { harnessConfig: 'a', thinkingLevel: 50 } },
        { dev: { harnessConfig: 'a', thinkingLevel: 60 } }
      )
    ).toBe(false);
  });

  it('validates row slug, duplicates, shell harnessConfig, model, thinkingLevel, and emptiness', () => {
    // Missing slug
    const emptySlug = makeRow({ slug: '', modelSelection: 'large' });
    expect(templateOverrideRowProblem(emptySlug, [emptySlug])).toContain('template slug');

    // Invalid slug
    const badSlug = makeRow({ slug: '../evil', modelSelection: 'large' });
    expect(templateOverrideRowProblem(badSlug, [badSlug])).toContain('Template slug must start');

    // Case-folding duplicate slug
    const r1 = makeRow({ key: 1, slug: 'Developer', modelSelection: 'large' });
    const r2 = makeRow({ key: 2, slug: 'developer', modelSelection: 'medium' });
    expect(templateOverrideRowProblem(r1, [r1, r2])).toContain('already has an override');

    // Disallowed shell harnessConfig (case-insensitive)
    const shellRow = makeRow({ harnessConfig: 'SHELL' });
    expect(templateOverrideRowProblem(shellRow, [shellRow])).toContain('"shell"');

    // Invalid harnessConfig path chars
    const badHc = makeRow({ harnessConfig: 'a/b' });
    expect(templateOverrideRowProblem(badHc, [badHc])).toContain('Harness config name is invalid');

    // Custom model starting with '-' or containing spaces
    const dashModel = makeRow({ modelSelection: 'other', customModel: '--flag' });
    expect(templateOverrideRowProblem(dashModel, [dashModel])).toContain('start with "-"');
    const spaceModel = makeRow({ modelSelection: 'other', customModel: 'bad model' });
    expect(templateOverrideRowProblem(spaceModel, [spaceModel])).toContain('whitespace');

    // Invalid thinkingLevel
    for (const bad of ['0', '101', '-5', '12.5', 'abc']) {
      const tlRow = makeRow({ thinkingLevelText: bad });
      expect(templateOverrideRowProblem(tlRow, [tlRow]), bad).toContain('between 1 and 100');
    }

    // All three fields empty
    const emptyFields = makeRow();
    expect(templateOverrideRowProblem(emptyFields, [emptyFields])).toContain(
      'Set at least one override'
    );

    // Valid row
    const valid = makeRow({
      slug: 'v1.developer_a-1',
      harnessConfig: 'antigravity',
      modelSelection: 'large',
      thinkingLevelText: '80',
    });
    expect(templateOverrideRowProblem(valid, [valid])).toBe('');
  });

  it('enforces max collection size', () => {
    const ok = Array.from({ length: MAX_TEMPLATE_OVERRIDES }, (_, i) =>
      makeRow({ key: i, slug: `t-${i}`, modelSelection: 'small' })
    );
    expect(templateOverrideCollectionProblem(ok)).toBe('');
    const tooMany = [...ok, makeRow({ key: 999, slug: 'overflow', modelSelection: 'small' })];
    expect(templateOverrideCollectionProblem(tooMany)).toContain(String(MAX_TEMPLATE_OVERRIDES));
  });

  it('produces a subtle hint when harnessConfig is overridden on a template with a concrete model', () => {
    const catalog = [
      { slug: 'concrete-tmpl', name: 'concrete-tmpl', agentConfig: { model: 'claude-sonnet-4-6' } },
      { slug: 'alias-tmpl', name: 'alias-tmpl', agentConfig: { model: 'large' } },
    ];
    expect(
      templateOverrideModelMismatchHint(
        makeRow({ slug: 'concrete-tmpl', harnessConfig: 'antigravity' }),
        catalog
      )
    ).toContain('claude-sonnet-4-6');
    expect(
      templateOverrideModelMismatchHint(
        makeRow({ slug: 'concrete-tmpl', harnessConfig: 'antigravity', modelSelection: 'large' }),
        catalog
      )
    ).toBe('');
    expect(
      templateOverrideModelMismatchHint(
        makeRow({ slug: 'alias-tmpl', harnessConfig: 'antigravity' }),
        catalog
      )
    ).toBe('');
  });
});
