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
 * Formatting helpers for the Held-edits card on the agent detail
 * Configuration tab (ptone/scion#3977).
 */

import type { Agent, AgentInlineConfig, AgentResourceSpec, GCPIdentityConfig } from './types.js';
import { isZeroDurationLimit } from './duration-limit.js';

function formatLimitValue(value: number | string | undefined): string {
  if (value == null || value === '') return '—';
  if (value === 0 || isZeroDurationLimit(value)) return 'Unlimited';
  return String(value);
}

export interface HeldEditRow {
  /** Wire key, e.g. "config.max_turns", "config.system_prompt", "agentRole". */
  wireKey: string;
  /** Human-readable field label matching the Edit form. */
  label: string;
  /** Formatted current value from the agent's applied config. */
  currentValue: string;
  /** Formatted pending value from pendingConfig. */
  pendingValue: string;
  /** True when applying this edit requires a reincarnation. */
  needsReincarnation: boolean;
}

const HELD_TOP_LEVEL_KEYS = ['agentRole', 'gcp_identity'] as const;

const FALLBACK_REINCARNATE_KEYS = new Set([
  'config.system_prompt',
  'config.agent_instructions',
  'config.skills',
  'config.services',
  'config.secrets',
  'agentRole',
  'gcp_identity',
]);

const FIELD_LABELS: Record<string, string> = {
  'config.model': 'Model',
  'config.thinking_level': 'Thinking level',
  'config.image': 'Image',
  'config.user': 'Container user',
  'config.task': 'Next task',
  'config.telemetry': 'Telemetry',
  'config.auth_selectedType': 'Harness authentication',
  'config.max_turns': 'Max turns',
  'config.max_model_calls': 'Max model calls',
  'config.max_duration': 'Max duration',
  'config.resources': 'Resources',
  'config.env': 'Environment variables',
  'config.mcp_servers': 'MCP servers',
  'config.system_prompt': 'System prompt',
  'config.agent_instructions': 'Agent instructions',
  'config.volumes': 'Volumes',
  'config.services': 'Services',
  'config.skills': 'Skills',
  'config.secrets': 'Secrets',
  agentRole: 'Agent role',
  gcp_identity: 'GCP Identity',
};

const MAX_TEXT_PREVIEW = 80;

function truncateText(text: string): string {
  const singleLine = text.replace(/\s+/g, ' ').trim();
  if (singleLine.length <= MAX_TEXT_PREVIEW) return singleLine;
  return `${singleLine.slice(0, MAX_TEXT_PREVIEW - 1)}…`;
}

function fieldLabel(wireKey: string): string {
  if (Object.hasOwn(FIELD_LABELS, wireKey)) return FIELD_LABELS[wireKey];
  return wireKey.replace(/^config\./, '').replace(/_/g, ' ');
}

/** Formats a ResourceSpec into a compact single-line summary. */
export function formatResourceSpec(spec: AgentResourceSpec | null | undefined): string {
  if (!spec || typeof spec !== 'object') return '—';
  const parts: string[] = [];
  const reqCpu = spec.requests?.cpu?.trim();
  const reqMem = spec.requests?.memory?.trim();
  if (reqCpu || reqMem) {
    parts.push(`req: ${[reqCpu, reqMem].filter(Boolean).join(' / ')}`);
  }
  const limCpu = spec.limits?.cpu?.trim();
  const limMem = spec.limits?.memory?.trim();
  if (limCpu || limMem) {
    parts.push(`lim: ${[limCpu, limMem].filter(Boolean).join(' / ')}`);
  }
  const disk = spec.disk?.trim();
  if (disk) parts.push(`disk: ${disk}`);
  return parts.length > 0 ? parts.join(', ') : '—';
}

function formatGcpIdentity(raw: unknown): string {
  if (!raw || typeof raw !== 'object') return '—';
  const g = raw as Partial<GCPIdentityConfig> & {
    metadata_mode?: string;
    service_account_id?: string;
    service_account_email?: string;
  };
  const mode = g.metadataMode ?? g.metadata_mode;
  const sa =
    g.serviceAccountEmail ?? g.service_account_email ?? g.serviceAccountId ?? g.service_account_id;
  if (!mode) return '—';
  if (mode === 'assign' && sa) return `assign (${sa})`;
  return mode;
}

function formatMapEntries(raw: Record<string, unknown>, showValues: boolean): string {
  const entries = Object.entries(raw);
  if (entries.length === 0) return '—';
  const formatted = entries.slice(0, 4).map(([k, v]) => {
    if (v === null) return `${k} (removed)`;
    return showValues && typeof v === 'string' ? `${k}=${truncateText(v)}` : k;
  });
  if (entries.length > 4) {
    formatted.push(`+${entries.length - 4} more`);
  }
  return formatted.join(', ');
}

function fallbackString(value: unknown): string {
  if (typeof value === 'string') return value.trim() === '' ? '—' : truncateText(value);
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  try {
    return truncateText(JSON.stringify(value));
  } catch {
    return '—';
  }
}

function formatValue(wireKey: string, value: unknown, isPending: boolean): string {
  if (value === null) return isPending ? 'Clear (inherit)' : '—';
  if (value === undefined) return '—';

  switch (wireKey) {
    case 'config.max_turns':
    case 'config.max_model_calls':
    case 'config.max_duration':
      return formatLimitValue(value as number | string | undefined);
    case 'config.telemetry': {
      if (typeof value === 'object') {
        const enabled = (value as { enabled?: boolean }).enabled;
        if (enabled === false) return 'Disabled';
        if (enabled === true) return 'Enabled';
      }
      return fallbackString(value);
    }
    case 'config.resources':
      return formatResourceSpec(value);
    case 'config.env':
      if (typeof value === 'object') {
        return formatMapEntries(value as Record<string, unknown>, true);
      }
      return fallbackString(value);
    case 'config.mcp_servers':
      if (typeof value === 'object') {
        return formatMapEntries(value as Record<string, unknown>, false);
      }
      return fallbackString(value);
    case 'config.system_prompt':
    case 'config.agent_instructions':
    case 'config.task':
      return typeof value === 'string' ? truncateText(value) : fallbackString(value);
    case 'gcp_identity':
      return formatGcpIdentity(value);
    default:
      if (Array.isArray(value)) {
        return value.length === 0
          ? 'None'
          : `${value.length} ${value.length === 1 ? 'item' : 'items'}`;
      }
      return fallbackString(value);
  }
}

function currentRawValue(agent: Agent, wireKey: string): unknown {
  const applied = agent.appliedConfig;
  const inline = applied?.inlineConfig;
  if (wireKey === 'agentRole') return applied?.agentRole;
  if (wireKey === 'gcp_identity') return applied?.gcpIdentity;
  if (!wireKey.startsWith('config.')) return undefined;

  const configKey = wireKey.slice('config.'.length) as keyof AgentInlineConfig;
  switch (configKey) {
    case 'model':
      return inline?.model ?? applied?.model;
    case 'thinking_level':
      return inline?.thinking_level ?? applied?.thinkingLevel;
    case 'image':
      return agent.image || inline?.image || applied?.image;
    case 'task':
      return inline?.task || applied?.task;
    case 'env':
      return applied?.env ?? inline?.env;
    default:
      return inline?.[configKey];
  }
}

/**
 * Returns the sorted held-edit rows for an agent's `pendingConfig`, or an
 * empty array when no pending edits are present.
 */
export function buildHeldEditRows(agent: Agent | null | undefined): HeldEditRow[] {
  const pending = agent?.pendingConfig;
  if (!agent || !pending) return [];

  const entries: Array<{ wireKey: string; rawPending: unknown }> = [];
  for (const [k, v] of Object.entries(pending.config ?? {})) {
    entries.push({ wireKey: `config.${k}`, rawPending: v });
  }
  for (const k of HELD_TOP_LEVEL_KEYS) {
    if (pending[k] !== undefined) {
      entries.push({ wireKey: k, rawPending: pending[k] });
    }
  }
  entries.sort((a, b) => a.wireKey.localeCompare(b.wireKey));

  const fields = agent.editability?.fields ?? {};
  return entries.map(({ wireKey, rawPending }) => {
    const fieldState = fields[wireKey];
    const isT2OrT3 = fieldState
      ? fieldState.tier === 'T2' || fieldState.tier === 'T3'
      : FALLBACK_REINCARNATE_KEYS.has(wireKey);
    const clearNeedsReincarnate = rawPending === null && Boolean(fieldState?.clearNeedsReincarnate);
    return {
      wireKey,
      label: fieldLabel(wireKey),
      currentValue: formatValue(wireKey, currentRawValue(agent, wireKey), false),
      pendingValue: formatValue(wireKey, rawPending, true),
      needsReincarnation: isT2OrT3 || clearNeedsReincarnate,
    };
  });
}

/** Whether the agent has any held edits in `pendingConfig`. */
export function hasHeldEdits(agent: Agent | null | undefined): boolean {
  const pending = agent?.pendingConfig;
  if (!pending) return false;
  if (Object.keys(pending.config ?? {}).length > 0) return true;
  return HELD_TOP_LEVEL_KEYS.some((k) => pending[k] !== undefined);
}
