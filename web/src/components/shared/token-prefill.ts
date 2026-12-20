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
 * Pure URL query parser and client-side validator for Access Token create
 * dialog prefill (/profile/tokens?...).
 *
 * Mirrors the descriptive metadata constraints in pkg/credentialmeta/metadata.go
 * so malformed, oversized, reserved, or secret-like values are dropped before
 * mutating dialog state and without echoing rejected values.
 */

import type { Project } from '../../shared/types.js';

export type PrefillBoundaryKind = 'project' | 'hub';

export interface TokenPrefillLabel {
  key: string;
  value: string;
}

export interface TokenPrefill {
  boundary: PrefillBoundaryKind;
  project?: string | undefined;
  projectSpecified?: boolean | undefined;
  scopes: string[];
  name?: string | undefined;
  expiry: string;
  purpose?: string | undefined;
  labels: TokenPrefillLabel[];
  drops: string[];
}

export interface ParsedTokenPrefillResult {
  prefill: TokenPrefill | null;
  remainingParams: URLSearchParams;
}

export const PREFILL_MAX_SCOPES = 64;
export const PREFILL_MAX_NAME_BYTES = 128;
export const PREFILL_MAX_PURPOSE_BYTES = 128;
export const PREFILL_MAX_LABELS = 8;
export const PREFILL_MAX_LABEL_KEY_BYTES = 32;
export const PREFILL_MAX_LABEL_VALUE_BYTES = 64;
export interface TokenExpiryPreset {
  readonly value: string;
  readonly label: string;
  readonly selectLabel: string;
  readonly durationMs: number;
}

const MINUTE_MS = 60 * 1000;
const HOUR_MS = 60 * MINUTE_MS;
const DAY_MS = 24 * HOUR_MS;

export const TOKEN_EXPIRY_PRESETS: readonly TokenExpiryPreset[] = [
  { value: '10m', label: '10 minutes', selectLabel: '10 minutes', durationMs: 10 * MINUTE_MS },
  { value: '1h', label: '1 hour', selectLabel: '1 hour', durationMs: HOUR_MS },
  { value: '1d', label: '1 day', selectLabel: '1 day', durationMs: DAY_MS },
  { value: '7', label: '7 days', selectLabel: '7 days', durationMs: 7 * DAY_MS },
  { value: '30', label: '30 days', selectLabel: '30 days', durationMs: 30 * DAY_MS },
  { value: '90', label: '90 days', selectLabel: '90 days', durationMs: 90 * DAY_MS },
  { value: '180', label: '180 days', selectLabel: '180 days', durationMs: 180 * DAY_MS },
  { value: '365', label: '365 days', selectLabel: '365 days (maximum)', durationMs: 365 * DAY_MS },
] as const;

export const TOKEN_EXPIRY_DURATION_MS: Readonly<Record<string, number>> = Object.freeze(
  Object.fromEntries(TOKEN_EXPIRY_PRESETS.map((p) => [p.value, p.durationMs]))
);

const TOKEN_EXPIRY_LABELS: Readonly<Record<string, string>> = Object.freeze(
  Object.fromEntries(TOKEN_EXPIRY_PRESETS.map((p) => [p.value, p.label]))
);

export function formatExpiryPresetLabel(preset: string): string {
  return Object.prototype.hasOwnProperty.call(TOKEN_EXPIRY_LABELS, preset)
    ? TOKEN_EXPIRY_LABELS[preset]
    : preset;
}

export function getExpiryPresetDurationMs(preset: string): number | undefined {
  return Object.prototype.hasOwnProperty.call(TOKEN_EXPIRY_DURATION_MS, preset)
    ? TOKEN_EXPIRY_DURATION_MS[preset]
    : undefined;
}

export const PREFILL_DEFAULT_EXPIRY = '1d';
export const PREFILL_ALLOWED_EXPIRY_PRESETS = new Set(TOKEN_EXPIRY_PRESETS.map((p) => p.value));

const ALLOWED_PREFILL_KEYS = new Set([
  'create',
  'boundary',
  'project',
  'scopes',
  'name',
  'expiry',
  'purpose',
  'label',
]);

const NON_CREATE_PREFILL_KEYS = [
  'boundary',
  'project',
  'scopes',
  'name',
  'expiry',
  'purpose',
  'label',
] as const;

const MAX_UNKNOWN_PARAM_NAMES = 5;
const MAX_SCOPE_ID_LENGTH = 64;
const MAX_PROJECT_PARAM_BYTES = 128;

const LABEL_KEY_PATTERN = /^[a-z][a-z0-9_.-]{0,31}$/;
const LABEL_VALUE_PATTERN = /^[A-Za-z0-9 _.:/@+=,-]*$/;
const SCOPE_ID_PATTERN = /^[a-z][a-z0-9_.-]*:[A-Za-z][A-Za-z0-9_.-]*$/;
const UNSAFE_RUNE_PATTERN = /[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u;

const RESERVED_LABEL_PREFIXES = ['scion.', 'hub.', 'x-'] as const;

const RESERVED_LABEL_KEYS = new Set([
  'agent',
  'agent_id',
  'actor',
  'principal',
  'principal_id',
  'principal_kind',
  'user',
  'user_id',
  'email',
  'on_behalf_of',
  'delegate',
  'delegator',
  'delegation',
  'ancestry',
  'creator',
  'created_by',
  'owner',
  'project_id',
  'broker_id',
  'credential',
  'credential_id',
  'token',
  'token_id',
  'role',
  'scope',
  'scopes',
  'permission',
  'permissions',
  'verified',
  'system',
  'executor',
  'initiator',
  'actor_binding',
  'verified_actor',
  // Reserved verified-actor label keys
  'actor_agent_id',
  'authorizing_user_id',
  'source_grant_id',
  'delegation_edge_id',
  'parent_grant_id',
  'exchange_agent_credential_id',
  'actor_kind',
]);

const textEncoder = new TextEncoder();

export function utf8ByteLength(value: string): number {
  return textEncoder.encode(value).length;
}

/** Reports whether value resembles credential material forbidden from metadata. */
export function looksSecret(value: string): boolean {
  const lower = value.toLowerCase();
  return lower.includes('scion_pat_') || lower.includes('scion_scim_') || lower.includes('bearer ');
}

/** Reports whether value contains Unicode Cc, Cf, Zl, or Zp characters. */
export function hasUnsafeRune(value: string): boolean {
  return UNSAFE_RUNE_PATTERN.test(value);
}

export function isValidLabelKey(key: string): boolean {
  return key.length > 0 && key.length <= PREFILL_MAX_LABEL_KEY_BYTES && LABEL_KEY_PATTERN.test(key);
}

export function isReservedLabelKey(key: string): boolean {
  const lower = key.toLowerCase();
  for (const prefix of RESERVED_LABEL_PREFIXES) {
    if (lower.startsWith(prefix)) return true;
  }
  const normalized = lower.replace(/-/g, '_');
  if (RESERVED_LABEL_KEYS.has(normalized)) return true;
  for (const reserved of RESERVED_LABEL_KEYS) {
    if (normalized.startsWith(`${reserved}.`)) return true;
  }
  return false;
}

export function isValidLabelValue(value: string): boolean {
  if (utf8ByteLength(value) > PREFILL_MAX_LABEL_VALUE_BYTES) return false;
  if (value !== value.trim()) return false;
  if (!LABEL_VALUE_PATTERN.test(value)) return false;
  if (looksSecret(value)) return false;
  return true;
}

function isValidCreateFlag(raw: string): boolean {
  const normalized = raw.trim().toLowerCase();
  return normalized === '1' || normalized === 'true';
}

function takeSingleValue(
  params: URLSearchParams,
  key: string,
  drops: string[]
): string | undefined {
  const values = params.getAll(key);
  if (values.length === 0) return undefined;
  const first = values[0];
  if (values.slice(1).some((v) => v !== first)) {
    drops.push(`Dropped duplicate ${key} parameter`);
  }
  return first;
}

function sanitizeUnknownKeyName(key: string): string {
  if (key.length === 0 || key.length > 40 || hasUnsafeRune(key) || looksSecret(key)) {
    return '(invalid)';
  }
  return key;
}

/**
 * Resolve a prefilled project identifier against the user's loaded projects.
 * Checks exact project.id match first, then unique case-insensitive project.slug.
 */
export function resolvePrefillProject(
  projectParam: string,
  projects: ReadonlyArray<Pick<Project, 'id' | 'name' | 'slug'>>
): Pick<Project, 'id' | 'name' | 'slug'> | null {
  const trimmed = projectParam.trim();
  if (!trimmed) return null;

  const byId = projects.find((p) => p.id === trimmed);
  if (byId) return byId;

  const lower = trimmed.toLowerCase();
  const slugMatches = projects.filter((p) => p.slug && p.slug.toLowerCase() === lower);
  if (slugMatches.length === 1) return slugMatches[0];

  return null;
}

/**
 * Parse and validate prefill query parameters from window.location.search.
 * Returns prefill = null and untouched params when no trigger parameter is present.
 */
export function parseTokenPrefillFromSearch(search: string): ParsedTokenPrefillResult {
  const params = new URLSearchParams(search);
  const remainingParams = new URLSearchParams(search);

  const hasNonCreateParam = NON_CREATE_PREFILL_KEYS.some((key) => params.has(key));
  const createValues = params.getAll('create');
  const hasValidCreateParam = createValues.length > 0 && isValidCreateFlag(createValues[0]);

  if (!hasNonCreateParam && !hasValidCreateParam) {
    return { prefill: null, remainingParams };
  }

  // Delete all consumed allow-listed parameters from remainingParams.
  for (const key of ALLOWED_PREFILL_KEYS) {
    remainingParams.delete(key);
  }

  const drops: string[] = [];

  // Report unknown query parameters (up to 5 names, never values).
  const unknownKeys: string[] = [];
  const seenUnknown = new Set<string>();
  for (const key of params.keys()) {
    if (!ALLOWED_PREFILL_KEYS.has(key) && !seenUnknown.has(key)) {
      seenUnknown.add(key);
      unknownKeys.push(sanitizeUnknownKeyName(key));
    }
  }
  if (unknownKeys.length > 0) {
    const shown = unknownKeys.slice(0, MAX_UNKNOWN_PARAM_NAMES);
    const extra = unknownKeys.length - shown.length;
    const suffix = extra > 0 ? ` (+${extra} more)` : '';
    drops.push(`Ignored unknown URL parameter(s): ${shown.join(', ')}${suffix}`);
  }

  // create
  const createRaw = takeSingleValue(params, 'create', drops);
  if (createRaw !== undefined && !isValidCreateFlag(createRaw)) {
    drops.push('Dropped invalid create parameter');
  }

  // boundary
  let boundary: PrefillBoundaryKind = 'project';
  const boundaryRaw = takeSingleValue(params, 'boundary', drops);
  if (boundaryRaw !== undefined) {
    const normalized = boundaryRaw.trim().toLowerCase();
    if (normalized === 'project' || normalized === 'hub') {
      boundary = normalized;
    } else {
      drops.push('Dropped invalid boundary parameter; defaulted to project');
    }
  }

  // project
  let project: string | undefined;
  let projectSpecified = false;
  const projectRaw = takeSingleValue(params, 'project', drops);
  if (projectRaw !== undefined) {
    if (boundary === 'hub') {
      drops.push('Project ignored for hub boundary');
    } else {
      projectSpecified = true;
      const trimmed = projectRaw.trim();
      if (
        !trimmed ||
        utf8ByteLength(trimmed) > MAX_PROJECT_PARAM_BYTES ||
        hasUnsafeRune(trimmed) ||
        looksSecret(trimmed)
      ) {
        drops.push('Project could not be preselected');
      } else {
        project = trimmed;
      }
    }
  }

  // scopes (comma-separated and/or repeated)
  const scopes: string[] = [];
  const seenScopes = new Set<string>();
  let invalidScopeCount = 0;
  let excessScopeCount = 0;
  for (const rawEntry of params.getAll('scopes')) {
    for (const part of rawEntry.split(',')) {
      const trimmed = part.trim();
      if (!trimmed) continue;
      if (
        trimmed.length > MAX_SCOPE_ID_LENGTH ||
        hasUnsafeRune(trimmed) ||
        looksSecret(trimmed) ||
        !SCOPE_ID_PATTERN.test(trimmed)
      ) {
        invalidScopeCount++;
        continue;
      }
      if (seenScopes.has(trimmed)) continue;
      if (scopes.length >= PREFILL_MAX_SCOPES) {
        excessScopeCount++;
        continue;
      }
      seenScopes.add(trimmed);
      scopes.push(trimmed);
    }
  }
  if (invalidScopeCount > 0) {
    drops.push(
      invalidScopeCount === 1
        ? 'Dropped invalid scope parameter'
        : `Dropped ${invalidScopeCount} invalid scope parameters`
    );
  }
  if (excessScopeCount > 0) {
    drops.push(`Dropped excess scopes beyond the ${PREFILL_MAX_SCOPES}-scope limit`);
  }

  // name
  let name: string | undefined;
  const nameRaw = takeSingleValue(params, 'name', drops);
  if (nameRaw !== undefined) {
    const trimmed = nameRaw.trim();
    if (trimmed.length > 0) {
      if (
        utf8ByteLength(trimmed) > PREFILL_MAX_NAME_BYTES ||
        hasUnsafeRune(trimmed) ||
        looksSecret(trimmed)
      ) {
        drops.push('Dropped invalid name');
      } else {
        name = trimmed;
      }
    }
  }

  // expiry
  let expiry = PREFILL_DEFAULT_EXPIRY;
  const expiryRaw = takeSingleValue(params, 'expiry', drops);
  if (expiryRaw !== undefined) {
    const trimmed = expiryRaw.trim();
    if (PREFILL_ALLOWED_EXPIRY_PRESETS.has(trimmed)) {
      expiry = trimmed;
    } else {
      drops.push(
        `Dropped invalid expiry parameter; defaulted to ${formatExpiryPresetLabel(PREFILL_DEFAULT_EXPIRY)}`
      );
    }
  }

  // purpose
  let purpose: string | undefined;
  const purposeRaw = takeSingleValue(params, 'purpose', drops);
  if (purposeRaw !== undefined) {
    const trimmed = purposeRaw.trim();
    if (trimmed.length > 0) {
      if (
        utf8ByteLength(trimmed) > PREFILL_MAX_PURPOSE_BYTES ||
        hasUnsafeRune(trimmed) ||
        looksSecret(trimmed)
      ) {
        drops.push('Dropped invalid purpose');
      } else {
        purpose = trimmed;
      }
    }
  }

  // label (repeatable label=key=value, stored in Map for prototype-pollution safety)
  const labelMap = new Map<string, string>();
  let invalidLabelCount = 0;
  let reservedLabelCount = 0;
  let duplicateLabelCount = 0;
  let excessLabelCount = 0;
  for (const rawLabel of params.getAll('label')) {
    const eqIdx = rawLabel.indexOf('=');
    if (eqIdx <= 0) {
      invalidLabelCount++;
      continue;
    }
    const key = rawLabel.slice(0, eqIdx);
    const value = rawLabel.slice(eqIdx + 1);
    if (!isValidLabelKey(key) || looksSecret(key)) {
      invalidLabelCount++;
      continue;
    }
    if (isReservedLabelKey(key)) {
      reservedLabelCount++;
      continue;
    }
    if (!isValidLabelValue(value)) {
      invalidLabelCount++;
      continue;
    }
    if (labelMap.has(key)) {
      duplicateLabelCount++;
      continue;
    }
    if (labelMap.size >= PREFILL_MAX_LABELS) {
      excessLabelCount++;
      continue;
    }
    labelMap.set(key, value);
  }
  if (invalidLabelCount > 0) {
    drops.push(
      invalidLabelCount === 1
        ? 'Dropped invalid label parameter'
        : `Dropped ${invalidLabelCount} invalid label parameters`
    );
  }
  if (reservedLabelCount > 0) {
    drops.push(
      reservedLabelCount === 1
        ? 'Dropped reserved label parameter'
        : `Dropped ${reservedLabelCount} reserved label parameters`
    );
  }
  if (duplicateLabelCount > 0) {
    drops.push(
      duplicateLabelCount === 1
        ? 'Dropped duplicate label parameter'
        : `Dropped ${duplicateLabelCount} duplicate label parameters`
    );
  }
  if (excessLabelCount > 0) {
    drops.push(`Dropped excess labels beyond the ${PREFILL_MAX_LABELS}-label limit`);
  }

  const labels: TokenPrefillLabel[] = Array.from(labelMap.entries(), ([key, value]) => ({
    key,
    value,
  }));

  return {
    prefill: {
      boundary,
      project,
      projectSpecified,
      scopes,
      name,
      expiry,
      purpose,
      labels,
      drops,
    },
    remainingParams,
  };
}
