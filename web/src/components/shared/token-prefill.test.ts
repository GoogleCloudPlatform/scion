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
  PREFILL_DEFAULT_EXPIRY,
  PREFILL_MAX_LABELS,
  PREFILL_MAX_SCOPES,
  TOKEN_EXPIRY_PRESETS,
  formatExpiryPresetLabel,
  getExpiryPresetDurationMs,
  hasUnsafeRune,
  isReservedLabelKey,
  isValidLabelKey,
  isValidLabelValue,
  looksSecret,
  parseTokenPrefillFromSearch,
  resolvePrefillProject,
} from './token-prefill.js';

describe('token-prefill parser and validators', () => {
  it('returns null and leaves URL untouched when no allow-listed parameter is present', () => {
    const empty = parseTokenPrefillFromSearch('');
    expect(empty.prefill).toBeNull();
    expect(empty.remainingParams.toString()).toBe('');

    const unrelated = parseTokenPrefillFromSearch('?tab=active&foo=bar');
    expect(unrelated.prefill).toBeNull();
    expect(unrelated.remainingParams.toString()).toBe('tab=active&foo=bar');

    const invalidCreateOnly = parseTokenPrefillFromSearch('?create=0&foo=bar');
    expect(invalidCreateOnly.prefill).toBeNull();
    expect(invalidCreateOnly.remainingParams.toString()).toBe('create=0&foo=bar');
  });

  it('triggers on create=1 or create=true with defaults and strips consumed params', () => {
    for (const qs of ['?create=1', '?create=true', '?create=TRUE']) {
      const { prefill, remainingParams } = parseTokenPrefillFromSearch(qs);
      expect(prefill).toEqual({
        boundary: 'project',
        project: undefined,
        projectSpecified: false,
        scopes: [],
        name: undefined,
        expiry: '1d',
        purpose: undefined,
        labels: [],
        drops: [],
      });
      expect(remainingParams.toString()).toBe('');
    }
  });

  it('parses a complete valid prefill URL and preserves unrelated params in remainingParams', () => {
    const qs =
      '?boundary=project&project=my-app&scopes=agent:list,agent:read&scopes=agent:create,agent:list' +
      '&name=ci-reader&expiry=30&purpose=Read+CI+status&label=env=staging&label=team=platform&utm=1';
    const { prefill, remainingParams } = parseTokenPrefillFromSearch(qs);

    expect(prefill).not.toBeNull();
    expect(prefill!.boundary).toBe('project');
    expect(prefill!.project).toBe('my-app');
    expect(prefill!.scopes).toEqual(['agent:list', 'agent:read', 'agent:create']);
    expect(prefill!.name).toBe('ci-reader');
    expect(prefill!.expiry).toBe('30');
    expect(prefill!.purpose).toBe('Read CI status');
    expect(prefill!.labels).toEqual([
      { key: 'env', value: 'staging' },
      { key: 'team', value: 'platform' },
    ]);
    expect(prefill!.drops).toEqual(['Ignored unknown URL parameter(s): utm']);
    expect(remainingParams.toString()).toBe('utm=1');
  });

  it('validates boundary and never widens invalid boundary to hub', () => {
    const hub = parseTokenPrefillFromSearch('?boundary=HUB');
    expect(hub.prefill!.boundary).toBe('hub');
    expect(hub.prefill!.drops).toEqual([]);

    const invalid = parseTokenPrefillFromSearch('?boundary=organization');
    expect(invalid.prefill!.boundary).toBe('project');
    expect(invalid.prefill!.drops).toContain(
      'Dropped invalid boundary parameter; defaulted to project'
    );
  });

  it('ignores project when boundary=hub with a visible notice', () => {
    const { prefill } = parseTokenPrefillFromSearch('?boundary=hub&project=proj-1');
    expect(prefill!.boundary).toBe('hub');
    expect(prefill!.project).toBeUndefined();
    expect(prefill!.drops).toContain('Project ignored for hub boundary');
  });

  it('accepts allow-listed expiry presets shortest-to-longest and fails safe to 1d on invalid values without echoing them', () => {
    expect(PREFILL_DEFAULT_EXPIRY).toBe('1d');
    expect(TOKEN_EXPIRY_PRESETS.map((p) => p.value)).toEqual([
      '10m',
      '1h',
      '1d',
      '7',
      '30',
      '90',
      '180',
      '365',
    ]);

    for (const valid of ['10m', '1h', '1d', '7', '30', '90', '180', '365']) {
      const { prefill } = parseTokenPrefillFromSearch(`?expiry=${valid}`);
      expect(prefill!.expiry).toBe(valid);
      expect(prefill!.drops).toEqual([]);
    }

    expect(getExpiryPresetDurationMs('10m')).toBe(10 * 60 * 1000);
    expect(getExpiryPresetDurationMs('1h')).toBe(60 * 60 * 1000);
    expect(getExpiryPresetDurationMs('1d')).toBe(24 * 60 * 60 * 1000);
    expect(getExpiryPresetDurationMs('7')).toBe(7 * 24 * 60 * 60 * 1000);
    expect(getExpiryPresetDurationMs('365')).toBe(365 * 24 * 60 * 60 * 1000);
    expect(getExpiryPresetDurationMs('15m')).toBeUndefined();
    expect(getExpiryPresetDurationMs('toString')).toBeUndefined();

    expect(formatExpiryPresetLabel('10m')).toBe('10 minutes');
    expect(formatExpiryPresetLabel('1h')).toBe('1 hour');
    expect(formatExpiryPresetLabel('1d')).toBe('1 day');
    expect(formatExpiryPresetLabel('7')).toBe('7 days');
    expect(formatExpiryPresetLabel('365')).toBe('365 days');

    for (const invalid of [
      '15m',
      '10m;foo',
      '0m',
      '-1h',
      '999d',
      '14',
      '0',
      '-5',
      '400',
      '999',
      'never',
      '30d',
      'scion_pat_secret_expiry',
    ]) {
      const { prefill } = parseTokenPrefillFromSearch(`?expiry=${encodeURIComponent(invalid)}`);
      expect(prefill!.expiry).toBe('1d');
      expect(prefill!.drops).toContain('Dropped invalid expiry parameter; defaulted to 1 day');
      expect(prefill!.drops.join(' ')).not.toContain(invalid);
    }
  });

  it('caps scopes at 64 entries and drops malformed or secret-like scope tokens without echoing them', () => {
    const many = Array.from({ length: PREFILL_MAX_SCOPES + 5 }, (_, i) => `agent:s${i}`).join(',');
    const { prefill } = parseTokenPrefillFromSearch(
      `?scopes=${many},scion_pat_supersecret123,not-a-scope`
    );
    expect(prefill!.scopes).toHaveLength(PREFILL_MAX_SCOPES);
    expect(prefill!.drops.join(' ')).toContain('Dropped 2 invalid scope parameters');
    expect(prefill!.drops.join(' ')).toContain('Dropped excess scopes beyond the 64-scope limit');
    expect(prefill!.drops.join(' ')).not.toContain('scion_pat_supersecret123');
    expect(prefill!.drops.join(' ')).not.toContain('not-a-scope');
  });

  it('rejects oversized, unsafe-rune, and secret-like name and purpose without echoing values', () => {
    const secretName = 'scion_pat_leaked_token_value';
    const secretPurpose = 'Bearer eyJhbGciOiJIUzI1NiJ9.secret';
    const { prefill: p1 } = parseTokenPrefillFromSearch(
      `?name=${encodeURIComponent(secretName)}&purpose=${encodeURIComponent(secretPurpose)}`
    );
    expect(p1!.name).toBeUndefined();
    expect(p1!.purpose).toBeUndefined();
    expect(p1!.drops).toEqual(['Dropped invalid name', 'Dropped invalid purpose']);
    expect(p1!.drops.join(' ')).not.toContain('scion_pat_');
    expect(p1!.drops.join(' ')).not.toContain('eyJhbGci');

    const longStr = 'a'.repeat(129);
    const unsafeStr = 'good\u202Ertl';
    const { prefill: p2 } = parseTokenPrefillFromSearch(
      `?name=${encodeURIComponent(longStr)}&purpose=${encodeURIComponent(unsafeStr)}`
    );
    expect(p2!.name).toBeUndefined();
    expect(p2!.purpose).toBeUndefined();
    expect(p2!.drops).toEqual(['Dropped invalid name', 'Dropped invalid purpose']);
  });

  it('handles labels safely with Map, enforces reserved/duplicate/excess limits, and never echoes rejected values', () => {
    const params = new URLSearchParams();
    params.append('label', '__proto__=polluted');
    params.append('label', 'constructor=ok');
    params.append('label', 'scion.internal=1');
    params.append('label', 'actor_agent_id=agent-1');
    params.append('label', 'actor-kind=bot');
    params.append('label', 'user.custom=foo');
    params.append('label', 'env=prod');
    params.append('label', 'env=staging');
    params.append('label', 'secret=scion_pat_hiddenvalue');
    params.append('label', 'badval= leading-space');
    params.append('label', 'noequals');
    for (let i = 1; i <= PREFILL_MAX_LABELS; i++) {
      params.append('label', `k${i}=v${i}`);
    }

    const { prefill } = parseTokenPrefillFromSearch(`?${params.toString()}`);
    expect(prefill).not.toBeNull();
    // constructor + env + k1..k6 = 8 labels (k7, k8 dropped as excess)
    expect(prefill!.labels).toHaveLength(PREFILL_MAX_LABELS);
    expect(prefill!.labels.map((l) => l.key)).toEqual([
      'constructor',
      'env',
      'k1',
      'k2',
      'k3',
      'k4',
      'k5',
      'k6',
    ]);
    // Ensure prototype was not polluted
    expect(({} as Record<string, unknown>).polluted).toBeUndefined();

    const dropText = prefill!.drops.join(' | ');
    expect(dropText).toContain('Dropped 4 invalid label parameters');
    expect(dropText).toContain('Dropped 4 reserved label parameters');
    expect(dropText).toContain('Dropped duplicate label parameter');
    expect(dropText).toContain('Dropped excess labels beyond the 8-label limit');
    expect(dropText).not.toContain('scion_pat_hiddenvalue');
    expect(dropText).not.toContain('polluted');
  });

  it('drops duplicate distinct single-value parameters while keeping the first value', () => {
    const { prefill } = parseTokenPrefillFromSearch(
      '?boundary=project&boundary=hub&name=first&name=second&expiry=7&expiry=365&create=1&create=0'
    );
    expect(prefill!.boundary).toBe('project');
    expect(prefill!.name).toBe('first');
    expect(prefill!.expiry).toBe('7');
    expect(prefill!.drops).toEqual([
      'Dropped duplicate create parameter',
      'Dropped duplicate boundary parameter',
      'Dropped duplicate name parameter',
      'Dropped duplicate expiry parameter',
    ]);
  });

  it('caps listed unknown parameter names at 5 and never lists secret-like names or values', () => {
    const { prefill } = parseTokenPrefillFromSearch(
      '?create=1&a=1&b=2&c=3&d=4&e=5&f=6&scion_pat_key=val'
    );
    expect(prefill!.drops).toEqual(['Ignored unknown URL parameter(s): a, b, c, d, e (+2 more)']);
    expect(prefill!.drops.join(' ')).not.toContain('scion_pat_key');
  });

  it('resolves project by exact id first, then unique case-insensitive slug', () => {
    const projects = [
      { id: 'p-1', name: 'Alpha', slug: 'alpha' },
      { id: 'p-2', name: 'Beta One', slug: 'beta' },
      { id: 'p-3', name: 'Beta Two', slug: 'BETA' },
    ];
    expect(resolvePrefillProject('p-1', projects)?.id).toBe('p-1');
    expect(resolvePrefillProject('ALPHA', projects)?.id).toBe('p-1');
    // Ambiguous slug match -> null
    expect(resolvePrefillProject('beta', projects)).toBeNull();
    // Missing -> null
    expect(resolvePrefillProject('missing', projects)).toBeNull();
  });

  it('accepts mixed-case ASCII action segments in scope IDs via comma-separated and repeated params', () => {
    const comma = parseTokenPrefillFromSearch('?scopes=group:addMember,group:removeMember');
    expect(comma.prefill!.scopes).toEqual(['group:addMember', 'group:removeMember']);
    expect(comma.prefill!.drops).toEqual([]);

    const repeated = parseTokenPrefillFromSearch(
      '?scopes=group:addMember&scopes=group:removeMember,agent:read'
    );
    expect(repeated.prefill!.scopes).toEqual([
      'group:addMember',
      'group:removeMember',
      'agent:read',
    ]);
    expect(repeated.prefill!.drops).toEqual([]);
  });

  it('marks projectSpecified=true even when an explicit project parameter is rejected as invalid', () => {
    const secretProject = parseTokenPrefillFromSearch(
      '?project=scion_pat_secret&scopes=agent:list'
    );
    expect(secretProject.prefill!.project).toBeUndefined();
    expect(secretProject.prefill!.projectSpecified).toBe(true);
    expect(secretProject.prefill!.drops).toContain('Project could not be preselected');

    const emptyProject = parseTokenPrefillFromSearch('?project=&scopes=agent:list');
    expect(emptyProject.prefill!.project).toBeUndefined();
    expect(emptyProject.prefill!.projectSpecified).toBe(true);
    expect(emptyProject.prefill!.drops).toContain('Project could not be preselected');

    const hubWithProject = parseTokenPrefillFromSearch('?boundary=hub&project=my-app');
    expect(hubWithProject.prefill!.project).toBeUndefined();
    expect(hubWithProject.prefill!.projectSpecified).toBe(false);
  });

  it('validates helper predicates accurately', () => {
    expect(looksSecret('scion_pat_abc')).toBe(true);
    expect(looksSecret('SCION_SCIM_xyz')).toBe(true);
    expect(looksSecret('Bearer token123')).toBe(true);
    expect(looksSecret('ci-deploy-token')).toBe(false);

    expect(hasUnsafeRune('line1\nline2')).toBe(true);
    expect(hasUnsafeRune('zero\u200Bwidth')).toBe(true);
    expect(hasUnsafeRune('clean ascii + unicode café')).toBe(false);

    expect(isValidLabelKey('env_1.prod-a')).toBe(true);
    expect(isValidLabelKey('__proto__')).toBe(false);
    expect(isValidLabelKey('Upper')).toBe(false);

    expect(isReservedLabelKey('scion.foo')).toBe(true);
    expect(isReservedLabelKey('hub.bar')).toBe(true);
    expect(isReservedLabelKey('x-custom')).toBe(true);
    expect(isReservedLabelKey('created-by')).toBe(true);
    expect(isReservedLabelKey('actor_agent_id')).toBe(true);
    expect(isReservedLabelKey('env')).toBe(false);

    expect(isValidLabelValue('prod-us/east:1+2=3,4@5')).toBe(true);
    expect(isValidLabelValue(' leading')).toBe(false);
    expect(isValidLabelValue('trailing ')).toBe(false);
    expect(isValidLabelValue('a'.repeat(65))).toBe(false);
  });
});
