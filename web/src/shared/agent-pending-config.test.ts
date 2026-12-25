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

import type { Agent } from './types.js';
import { hubEditability } from './__fixtures__/agent-editability.js';
import { buildHeldEditRows, formatResourceSpec, hasHeldEdits } from './agent-pending-config.js';

function makeAgent(extra: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker',
    projectId: 'proj-1',
    template: 'default',
    phase: 'running',
    appliedConfig: {
      model: 'claude-sonnet',
      thinkingLevel: 50,
      inlineConfig: {
        model: 'claude-sonnet',
        max_turns: 20,
        max_duration: '1h',
        user: 'scion',
        system_prompt: 'Original prompt',
        resources: {
          requests: { cpu: '500m', memory: '1Gi' },
          limits: { cpu: '2', memory: '4Gi' },
        },
      },
      env: { FOO: 'bar' },
    },
    editability: hubEditability('running', {
      'config.max_turns': { tier: 'T1', disposition: 'held', clearNeedsReincarnate: true },
      'config.model': { tier: 'T1', disposition: 'held' },
      'config.system_prompt': { tier: 'T2', disposition: 'reincarnate' },
    }),
    ...extra,
  } as Agent;
}

describe('agent-pending-config helpers', () => {
  it('returns empty rows and false when pendingConfig is absent or empty', () => {
    expect(hasHeldEdits(null)).toBe(false);
    expect(hasHeldEdits(makeAgent())).toBe(false);
    expect(hasHeldEdits(makeAgent({ pendingConfig: { config: {} } }))).toBe(false);
    expect(buildHeldEditRows(makeAgent())).toEqual([]);
  });

  it('builds sorted rows with current -> pending values and needsReincarnation flags', () => {
    const agent = makeAgent({
      pendingConfig: {
        config: {
          max_turns: 40,
          system_prompt: 'Be concise',
          max_duration: '0',
        },
        savedBy: 'user:u-1',
        savedByName: 'Alice',
        savedAt: '2026-10-20T12:00:00Z',
      },
    });
    expect(hasHeldEdits(agent)).toBe(true);
    expect(buildHeldEditRows(agent)).toEqual([
      {
        wireKey: 'config.max_duration',
        label: 'Max duration',
        currentValue: '1h',
        pendingValue: 'Unlimited',
        needsReincarnation: false,
      },
      {
        wireKey: 'config.max_turns',
        label: 'Max turns',
        currentValue: '20',
        pendingValue: '40',
        needsReincarnation: false,
      },
      {
        wireKey: 'config.system_prompt',
        label: 'System prompt',
        currentValue: 'Original prompt',
        pendingValue: 'Be concise',
        needsReincarnation: true,
      },
    ]);
  });

  it('formats null pending values as Clear (inherit) and marks clearNeedsReincarnate', () => {
    const agent = makeAgent({
      pendingConfig: {
        config: {
          max_turns: null,
        },
      },
    });
    expect(buildHeldEditRows(agent)).toEqual([
      {
        wireKey: 'config.max_turns',
        label: 'Max turns',
        currentValue: '20',
        pendingValue: 'Clear (inherit)',
        needsReincarnation: true,
      },
    ]);
  });

  it('formats resources, env, mcp_servers, telemetry, and gcp_identity', () => {
    expect(
      formatResourceSpec({
        requests: { cpu: '500m', memory: '1Gi' },
        limits: { cpu: '2', memory: '4Gi' },
        disk: '10Gi',
      })
    ).toBe('req: 500m / 1Gi, lim: 2 / 4Gi, disk: 10Gi');

    const agent = makeAgent({
      pendingConfig: {
        config: {
          env: { FOO: null, NEW: '1' },
          telemetry: { enabled: false },
          resources: { limits: { cpu: '4', memory: '8Gi' } },
        },
        agentRole: 'full',
        gcp_identity: {
          metadataMode: 'assign',
          serviceAccountEmail: 'sa@proj.iam.gserviceaccount.com',
        },
      },
    });
    const rows = buildHeldEditRows(agent);
    const byKey = Object.fromEntries(rows.map((r) => [r.wireKey, r]));
    expect(byKey['config.env'].pendingValue).toBe('FOO (removed), NEW=1');
    expect(byKey['config.telemetry'].pendingValue).toBe('Disabled');
    expect(byKey['config.resources'].pendingValue).toBe('lim: 4 / 8Gi');
    expect(byKey['agentRole']).toMatchObject({
      label: 'Agent role',
      pendingValue: 'full',
      needsReincarnation: true,
    });
    expect(byKey['gcp_identity']).toMatchObject({
      label: 'GCP Identity',
      pendingValue: 'assign (sa@proj.iam.gserviceaccount.com)',
      needsReincarnation: true,
    });
  });

  it('formats empty prompt strings as — instead of a blank cell', () => {
    const agent = makeAgent({
      appliedConfig: {
        inlineConfig: {
          system_prompt: '',
          agent_instructions: '   ',
          task: '',
        },
      },
      pendingConfig: {
        config: {
          system_prompt: '',
          agent_instructions: '   ',
          task: '',
        },
      },
    });
    const rows = buildHeldEditRows(agent);
    const byKey = Object.fromEntries(rows.map((r) => [r.wireKey, r]));
    expect(byKey['config.system_prompt'].currentValue).toBe('—');
    expect(byKey['config.system_prompt'].pendingValue).toBe('—');
    expect(byKey['config.agent_instructions'].currentValue).toBe('—');
    expect(byKey['config.agent_instructions'].pendingValue).toBe('—');
    expect(byKey['config.task'].currentValue).toBe('—');
    expect(byKey['config.task'].pendingValue).toBe('—');
  });
});
