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
 * The launch step and code labels (design wave 3 §3 E-e, ptone/scion#4670).
 * The vocabulary is read from the Go sources, so a step or code added there
 * without a label here fails this test.
 */

import { readFileSync } from 'fs';
import { resolve } from 'path';
import { describe, it, expect } from 'vitest';

import {
  formatBudgetRefusalMessage,
  LAUNCH_CODE_LABELS,
  LAUNCH_STEP_LABELS,
  launchCodeLabel,
  launchFailedTitle,
  launchKindTitle,
  launchStepLabel,
  parseBudgetLaunchRefusal,
} from './agent-launch-labels.js';

const REPO_ROOT = resolve(__dirname, '../../..');

function goSource(path: string): string {
  return readFileSync(resolve(REPO_ROOT, path), 'utf-8');
}

/**
 * The string values of the Go constants whose names start with prefix, in a
 * const block or a one-line const, typed or not. A constant of that prefix
 * defined as an alias of another identifier fails the test unless it is in
 * aliases (its value is checked separately).
 */
function goStringConstants(src: string, prefix: string, aliases: string[] = []): string[] {
  const lit = new RegExp(`^\\s*(?:const\\s+)?(${prefix}\\w*)(?:\\s+\\w+)?\\s*=\\s*"([^"]+)"`, 'gm');
  const alias = new RegExp(
    `^\\s*(?:const\\s+)?(${prefix}\\w*)(?:\\s+\\w+)?\\s*=\\s*[A-Za-z]`,
    'gm'
  );
  const unknownAliases = Array.from(src.matchAll(alias), (m) => m[1]).filter(
    (name) => !aliases.includes(name)
  );
  expect(unknownAliases, `${prefix} constants defined as aliases`).toEqual([]);
  return Array.from(src.matchAll(lit), (m) => m[2]);
}

describe('launch label vocabulary', () => {
  const launchCodes = goSource('pkg/api/launch_codes.go');

  it('labels every launch step in pkg/api', () => {
    const steps = goStringConstants(launchCodes, 'LaunchStep');
    // Guards the parser: launch_codes.go has 18 steps today.
    expect(steps.length).toBeGreaterThanOrEqual(18);
    expect(steps.filter((s) => !Object.hasOwn(LAUNCH_STEP_LABELS, s))).toEqual([]);
  });

  it('labels every launch code in pkg/api and the broker codes that reach launch.error', () => {
    // LaunchCodeHarnessConfigUnusable and LaunchCodeProjectPathNotInitialized
    // alias the broker codes checked below.
    const codes = goStringConstants(launchCodes, 'LaunchCode', [
      'LaunchCodeHarnessConfigUnusable',
      'LaunchCodeProjectPathNotInitialized',
    ]);
    expect(codes.length).toBeGreaterThanOrEqual(19);
    const brokerCodes = goStringConstants(
      goSource('pkg/api/broker_error_codes.go'),
      'BrokerErrCode(?:SkillResolution|HarnessConfigUnusable|StorageMigrationRequired|ProjectPathNotInitialized)'
    );
    expect([...brokerCodes].sort()).toEqual([
      'harness_config_unusable',
      'project_path_not_initialized',
      'skill_resolution_failed',
      'storage_migration_required',
    ]);
    expect([...codes, ...brokerCodes].filter((c) => !Object.hasOwn(LAUNCH_CODE_LABELS, c))).toEqual(
      []
    );
  });

  it("uses the broker's report text for each typed runtime failure", () => {
    const src = goSource('pkg/runtimebroker/run_launch.go');
    const block = src.slice(src.indexOf('var launchFailureText'));
    const entries = Array.from(
      block.slice(0, block.indexOf('\n}')).matchAll(/api\.LaunchCode(\w+):\s*"([^"]+)"/g),
      (m) => [m[1], m[2]] as const
    );
    expect(entries.length).toBeGreaterThanOrEqual(7);
    const codeOf = (name: string): string =>
      launchCodes.match(new RegExp(`^\\s*LaunchCode${name}\\s*=\\s*"([^"]+)"`, 'm'))![1];
    for (const [name, text] of entries) {
      // The broker's launch_timeout text is about the pod only.
      if (name === 'LaunchTimeout') continue;
      expect(launchCodeLabel(codeOf(name)), name).toBe(text);
    }
  });
});

describe('launch labels', () => {
  it('labels the steps and codes the design names', () => {
    expect(launchStepLabel('container_create')).toBe(
      'preparing the container (image pull, volume mounts)'
    );
    expect(launchStepLabel('awaiting_capacity')).toBe('waiting for node capacity');
    expect(launchCodeLabel('image_pull_failed')).toBe('the agent image could not be pulled');
    expect(launchCodeLabel('image_digest_required')).toBe(
      'the runtime requires an agent image pinned by sha256 digest'
    );
    expect(launchCodeLabel('runtime_unavailable')).toBe(
      'the container runtime is not running or could not be reached; start the container runtime and retry'
    );
    expect(launchCodeLabel('volume_mount_failed')).toBe('an agent volume could not be mounted');
    expect(launchCodeLabel('volume_unhealthy')).toBe('an agent volume is mounted but not usable');
    expect(launchCodeLabel('launch_timeout')).toBe('the launch timed out');
    expect(launchCodeLabel('budget_exhausted')).toBe('the usage budget has been exhausted');
    expect(launchCodeLabel('budget_unmeasured')).toBe(
      "usage is not measured or priced under this project's policy"
    );
    expect(launchCodeLabel('budget_exhausted')).not.toMatch(/token/i);
    expect(launchCodeLabel('budget_unmeasured')).not.toMatch(/token/i);
    expect(launchCodeLabel('retired_project_layout')).toBe(
      'the project directory on this broker uses a retired layout; run scion doctor on the broker host'
    );
    expect(launchCodeLabel('private_state_permissions')).toBe(
      'broker state directories are group or world writable; run scion doctor on the broker host'
    );
  });

  it('shows a step or code without a label with "_" as a space', () => {
    expect(launchStepLabel('warming_up_node')).toBe('warming up node');
    expect(launchCodeLabel('quota_exceeded')).toBe('quota exceeded');
    // Object prototype keys are not labels.
    expect(launchStepLabel('constructor')).toBe('constructor');
  });

  // The hub always sends these, but a missing value must not throw.
  it('shows nothing for a missing step or code', () => {
    expect(launchStepLabel(undefined)).toBe('');
    expect(launchStepLabel(null)).toBe('');
    expect(launchCodeLabel(undefined)).toBe('');
    expect(launchCodeLabel(null)).toBe('');
  });

  it('titles a launch without a kind as a create', () => {
    expect(launchKindTitle(undefined)).toBe('Launching');
    expect(launchFailedTitle(null)).toBe('Agent create did not complete');
  });

  it.each([
    ['create', undefined, 'Launching', 'Agent create did not complete'],
    ['start', undefined, 'Starting', 'Agent start did not complete'],
    ['start', 'stopped', 'Starting', 'Agent start did not complete'],
    ['start', 'created', 'Starting', 'Agent start did not complete'],
    ['start', 'suspended', 'Resuming', 'Agent resume did not complete'],
    ['restart', 'running', 'Restarting', 'Agent restart did not complete'],
    ['', undefined, 'Launching', 'Agent create did not complete'],
  ])('titles a %s launch (priorPhase=%s)', (kind, priorPhase, inFlight, failed) => {
    expect(launchKindTitle(kind, priorPhase)).toBe(inFlight);
    expect(launchFailedTitle(kind, priorPhase)).toBe(failed);
  });
});

describe('typed budget refusal parsing & formatting (429 vs 403)', () => {
  it('lists all visible blockers with action, consumed/cap, unit, local+UTC reset, override expiry, and hidden blocker notice', () => {
    const parsed = parseBudgetLaunchRefusal(
      429,
      'budget_exhausted',
      {
        limit: 'llm_units_per_project_week',
        unit: 'quota_millis',
        scopeKind: 'project',
        scopeId: 'proj-atlas',
        consumed: 40_000,
        consumed_exact: '40000',
        max: 40_000,
        cap_exact: '40000',
        windowEnd: '2027-01-04T00:00:00Z',
        blockers: [
          {
            limit: 'llm_units_per_project_week',
            action: 'pause_new',
            unit: 'quota_millis',
            scopeKind: 'project',
            scopeId: 'proj-atlas',
            consumed: 40_000,
            consumed_exact: '40000',
            max: 40_000,
            cap_exact: '40000',
            windowEnd: '2027-01-04T00:00:00Z',
            overrideUntil: '2026-12-30T12:00:00Z',
          },
          {
            limit: 'llm_units_per_user_week',
            action: 'suspend_and_pause',
            unit: 'quota_millis',
            scopeKind: 'user',
            scopeId: 'sam',
            consumed: 100_000,
            consumed_exact: '100000',
            max: 100_000,
            cap_exact: '100000',
            windowEnd: '2027-01-04T00:00:00Z',
          },
        ],
        hasHiddenBlockers: true,
        hiddenBlockerCount: 1,
      },
      'budget exhausted'
    );

    expect(parsed.kind).toBe('budget_exhausted');
    expect(parsed.visibleBlockers.length).toBe(2);
    expect(parsed.hasHiddenBlockers).toBe(true);
    expect(parsed.fullMessage).toContain('Shared Project Weekly Quota');
    expect(parsed.fullMessage).toContain('40 units / 40 units');
    expect(parsed.fullMessage).toContain('Jan 4, 2027, 00:00 UTC');
    expect(parsed.fullMessage).toContain('override until');
    expect(parsed.fullMessage).toContain('Personal Weekly Quota');
    expect(parsed.fullMessage).toContain('Suspend & pause');
    expect(parsed.fullMessage).toContain('Additional applicable quota restriction applies.');
    expect(parsed.fullMessage).toContain('Wait for the window reset');
  });

  it('shows only a generic notice without leaking names or IDs when all blockers are hidden', () => {
    const parsed = parseBudgetLaunchRefusal(
      429,
      'budget_exhausted',
      {
        limit: 'hidden',
        scopeKind: 'hidden',
        scopeId: '',
        blockers: [],
        hasHiddenBlockers: true,
        hiddenBlockerCount: 2,
      },
      'quota exhausted'
    );

    expect(parsed.kind).toBe('budget_exhausted');
    expect(parsed.visibleBlockers).toEqual([]);
    expect(parsed.hasHiddenBlockers).toBe(true);
    expect(parsed.fullMessage).toContain('Additional applicable quota restriction applies.');
    expect(parsed.fullMessage).not.toContain('hidden');
  });

  it('distinguishes 403 budget_unmeasured (unpriced cost vs unmeasured harness) and provider 429 rate limits', () => {
    const unpriced = parseBudgetLaunchRefusal(
      403,
      'budget_unmeasured',
      { coverageStatus: 'unpriced' },
      'unpriced metered usage'
    );
    expect(unpriced.kind).toBe('budget_unmeasured');
    expect(unpriced.fullMessage).toContain('missing model pricing');
    expect(unpriced.fullMessage).toContain('Admin → Pricing');

    const unmeasured = parseBudgetLaunchRefusal(
      403,
      'budget_unmeasured',
      { coverageStatus: 'unmeasured' },
      'harness not measured'
    );
    expect(unmeasured.kind).toBe('budget_unmeasured');
    expect(unmeasured.fullMessage).toContain('usage measurement is unavailable or stale');

    const provider429 = parseBudgetLaunchRefusal(
      429,
      'rate_limited',
      undefined,
      'Provider rate limit exceeded'
    );
    expect(provider429.kind).toBe('provider_rate_limit');
    expect(formatBudgetRefusalMessage(429, 'rate_limited', undefined, 'Provider rate limit')).toBe(
      'Provider rate limit'
    );
  });

  it('renders stop_and_pause blockers alongside hidden-scope redaction without leaking names or IDs', () => {
    const parsed = parseBudgetLaunchRefusal(
      429,
      'budget_exhausted',
      {
        limit: 'llm_units_per_project_week',
        unit: 'quota_millis',
        scopeKind: 'project',
        scopeId: 'proj-atlas',
        consumed: 40_000,
        consumed_exact: '40000',
        max: 40_000,
        cap_exact: '40000',
        windowEnd: '2027-01-04T00:00:00Z',
        blockers: [
          {
            limit: 'llm_units_per_project_week',
            action: 'stop_and_pause',
            unit: 'quota_millis',
            scopeKind: 'project',
            scopeId: 'proj-atlas',
            consumed: 40_000,
            consumed_exact: '40000',
            max: 40_000,
            cap_exact: '40000',
            windowEnd: '2027-01-04T00:00:00Z',
          },
        ],
        hasHiddenBlockers: true,
        hiddenBlockerCount: 2,
      },
      'quota exhausted'
    );

    expect(parsed.kind).toBe('budget_exhausted');
    expect(parsed.visibleBlockers).toHaveLength(1);
    expect(parsed.visibleBlockers[0].action).toBe('stop_and_pause');
    expect(parsed.hasHiddenBlockers).toBe(true);
    expect(parsed.fullMessage).toContain('Shared Project Weekly Quota');
    expect(parsed.fullMessage).toContain('action: Stop & pause');
    expect(parsed.fullMessage).toContain('Additional applicable quota restriction applies.');
    expect(parsed.fullMessage).not.toContain('hidden');
  });
});
