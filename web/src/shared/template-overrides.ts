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
 * Pure helpers for the Project Settings editor of per-template default
 * overrides (`templateOverrides`, ptone/scion#7880).
 */

import { normalizeModelAlias } from './model-utils.js';
import type { ProjectTemplateOverride, Template } from './types.js';

/** The project settings field this module edits. */
export const TEMPLATE_OVERRIDES_FIELD = 'templateOverrides';

/** Maximum number of per-template override entries accepted by the Hub. */
export const MAX_TEMPLATE_OVERRIDES = 100;

/** Allowed lowercase template slug pattern (matches Hub PUT validation). */
export const TEMPLATE_SLUG_RE = /^[a-z0-9][a-z0-9._-]{0,127}$/;

/** Portable model aliases offered in the model picker. */
export const MODEL_SIZE_ALIASES = ['auto', 'small', 'medium', 'large', 'extra-large'] as const;
export type ModelSizeAlias = (typeof MODEL_SIZE_ALIASES)[number];
export type TemplateOverrideModelSelection = '' | ModelSizeAlias | 'other';

/** One editor row. `key` is stable across edits, for keyed rendering. */
export interface TemplateOverrideRow {
  key: number;
  slug: string;
  /** True when the user enters a custom slug (e.g. for a broker-local template). */
  customSlug: boolean;
  harnessConfig: string;
  modelSelection: TemplateOverrideModelSelection;
  customModel: string;
  /** String value for the thinking level input ('' = inherit, or '1'..'100'). */
  thinkingLevelText: string;
}

/** Normalize a template slug key the same way the Hub does. */
export function normalizeTemplateSlug(raw: string): string {
  return raw.trim().toLowerCase();
}

function isModelSizeAlias(v: string): v is ModelSizeAlias {
  return (MODEL_SIZE_ALIASES as readonly string[]).includes(v);
}

/** Effective model value for a row, trimmed. */
export function rowEffectiveModel(row: TemplateOverrideRow): string {
  return row.modelSelection === 'other' ? row.customModel.trim() : row.modelSelection;
}

/** Parse a row's thinkingLevelText into a validated integer 1..100, null (unset), or 'invalid'. */
export function parseRowThinkingLevel(text: string): number | null | 'invalid' {
  const trimmed = text.trim();
  if (!trimmed) return null;
  if (!/^\d+$/.test(trimmed)) return 'invalid';
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 1 || n > 100) return 'invalid';
  return n;
}

/** Convert a stored templateOverrides map to sorted editor rows. */
export function templateOverrideRowsFromMap(
  map: Record<string, ProjectTemplateOverride> | null | undefined,
  knownSlugs: ReadonlySet<string>,
  nextKey: () => number
): TemplateOverrideRow[] {
  const m = map ?? {};
  return Object.keys(m)
    .sort()
    .map((slug) => {
      const entry = m[slug] ?? {};
      let modelSelection: TemplateOverrideModelSelection = '';
      let customModel = '';
      if (entry.model) {
        const norm = normalizeModelAlias(entry.model);
        if (isModelSizeAlias(norm)) {
          modelSelection = norm;
        } else {
          modelSelection = 'other';
          customModel = entry.model;
        }
      }
      const tl =
        typeof entry.thinkingLevel === 'number'
          ? String(Math.min(100, Math.max(1, Math.round(entry.thinkingLevel))))
          : '';
      return {
        key: nextKey(),
        slug,
        customSlug: knownSlugs.size > 0 && !knownSlugs.has(slug),
        harnessConfig: entry.harnessConfig || '',
        modelSelection,
        customModel,
        thinkingLevelText: tl,
      };
    });
}

/** Build the PUT payload map from editor rows. Incomplete/invalid rows are omitted. */
export function templateOverrideMapFromRows(
  rows: readonly TemplateOverrideRow[]
): Record<string, ProjectTemplateOverride> {
  const out: Record<string, ProjectTemplateOverride> = {};
  for (const row of rows) {
    const slug = normalizeTemplateSlug(row.slug);
    if (!slug) continue;
    const hc = row.harnessConfig.trim();
    const model = rowEffectiveModel(row);
    const tl = parseRowThinkingLevel(row.thinkingLevelText);
    const entry: ProjectTemplateOverride = {};
    if (hc) entry.harnessConfig = hc;
    if (model) entry.model = model;
    if (typeof tl === 'number') entry.thinkingLevel = tl;
    if (entry.harnessConfig || entry.model || typeof entry.thinkingLevel === 'number') {
      out[slug] = entry;
    }
  }
  return out;
}

/** Whether two templateOverrides maps hold the exact same normalized entries. */
export function sameTemplateOverrideMap(
  a: Record<string, ProjectTemplateOverride> | null | undefined,
  b: Record<string, ProjectTemplateOverride> | null | undefined
): boolean {
  const ma = a ?? {};
  const mb = b ?? {};
  const ak = Object.keys(ma);
  const bk = Object.keys(mb);
  if (ak.length !== bk.length) return false;
  return ak.every((k) => {
    const ea = ma[k];
    const eb = mb[k];
    if (!ea || !eb) return false;
    return (
      (ea.harnessConfig || '') === (eb.harnessConfig || '') &&
      (ea.model || '') === (eb.model || '') &&
      (ea.thinkingLevel ?? null) === (eb.thinkingLevel ?? null)
    );
  });
}

function hasControlChars(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function isValidHarnessConfigName(name: string): boolean {
  if (name.length > 128 || hasControlChars(name)) return false;
  if (name === '.' || name === '..') return false;
  if (name.includes('/') || name.includes('\\') || name.includes(':')) return false;
  return true;
}

/**
 * Client-side validation error for a single template override row, or '' when valid.
 * Mirrors the Hub's PUT validation rules in pkg/hub/project_settings_handlers.go.
 */
export function templateOverrideRowProblem(
  row: TemplateOverrideRow,
  rows: readonly TemplateOverrideRow[]
): string {
  const slug = normalizeTemplateSlug(row.slug);
  if (!slug) {
    return 'Choose or enter a template slug, or remove this row.';
  }
  if (!TEMPLATE_SLUG_RE.test(slug)) {
    return 'Template slug must start with a letter or digit and use only lowercase letters, digits, ".", "_", or "-" (max 128 chars).';
  }
  if (rows.some((r) => r !== row && normalizeTemplateSlug(r.slug) === slug)) {
    return `Template "${slug}" already has an override row.`;
  }

  const hc = row.harnessConfig.trim();
  if (hc) {
    if (hc.toLowerCase() === 'shell') {
      return 'Harness config "shell" cannot be used as a template override.';
    }
    if (!isValidHarnessConfigName(hc)) {
      return 'Harness config name is invalid (max 128 chars, no path separators or control characters).';
    }
  }

  const model = rowEffectiveModel(row);
  if (row.modelSelection === 'other' && !model) {
    return 'Enter a model ID or choose Inherit.';
  }
  if (model) {
    if (model.length > 256 || hasControlChars(model)) {
      return 'Model must be at most 256 characters with no control characters.';
    }
    if (model.startsWith('-') || /[ \t\r\n]/.test(model)) {
      return 'Model must not start with "-" or contain whitespace.';
    }
  }

  const tl = parseRowThinkingLevel(row.thinkingLevelText);
  if (tl === 'invalid') {
    return 'Thinking level must be a whole number between 1 and 100, or empty to inherit.';
  }

  if (!hc && !model && tl === null) {
    return 'Set at least one override (harness config, model, or thinking level), or remove this row.';
  }

  return '';
}

/** Collection-level validation problem, or '' when valid. */
export function templateOverrideCollectionProblem(rows: readonly TemplateOverrideRow[]): string {
  if (rows.length > MAX_TEMPLATE_OVERRIDES) {
    return `At most ${MAX_TEMPLATE_OVERRIDES} template overrides are allowed per project.`;
  }
  return '';
}

/**
 * Subtle hint when a row overrides harnessConfig without overriding model on a
 * catalog template that declares a concrete (non-size-alias) model ID.
 */
export function templateOverrideModelMismatchHint(
  row: TemplateOverrideRow,
  catalog: readonly Pick<Template, 'slug' | 'name' | 'agentConfig'>[]
): string {
  if (!row.harnessConfig.trim() || rowEffectiveModel(row)) return '';
  const slug = normalizeTemplateSlug(row.slug);
  if (!slug) return '';
  const tmpl = catalog.find((t) => normalizeTemplateSlug(t.slug || t.name) === slug);
  const tmplModel = tmpl?.agentConfig?.model?.trim();
  if (!tmplModel) return '';
  if (isModelSizeAlias(normalizeModelAlias(tmplModel))) return '';
  return `Template "${slug}" declares concrete model "${tmplModel}"; consider also setting a model override if this harness config uses a different vendor.`;
}
