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
 * <scion-agent-config-form>: the shared agent configuration form
 * (ptone/scion#3952).
 *
 * One field table, AGENT_CONFIG_FIELDS, drives rendering, validation and
 * emission, so adding a field is one row. The form:
 *
 * - emits only the fields the user touched (collectConfigPatch for the
 *   config object, collectTopLevel for the request's top-level keys).
 *   Touched state is kept per field, never inferred from "value differs from
 *   the loaded one", because Shoelace fires no change event when a user
 *   re-picks the value already shown. For the same reason a field whose
 *   shown value would be an inherited one starts blank, with the inherited
 *   value as a placeholder, so any pick is a change.
 * - treats Clear as "inherit". In edit mode a cleared field is sent as an
 *   explicit null and the hub reverts it to the inherited value; in create
 *   mode it is simply not sent. Limits also offer Unlimited, sent as 0 (or
 *   "0" for a duration); clearing never means unlimited.
 * - shows, per field, whether it is editable now, held, needs a
 *   reincarnation, or is locked (with the reason), from the hub's
 *   editability for the agent and the caller.
 * - shows an unset field's inherited value as a placeholder labelled with
 *   its source, never as the control's value.
 *
 * Create mode renders every field in the five Additional Options tabs. Edit
 * mode renders every field that has edit semantics (or the fields named by
 * fieldKeys) as sections, in one of two groupings of the same table: by
 * function (an Agent group for the edit-only identity fields, then the
 * create form's tabs) or by tier (what the agent's phase does with an
 * edit). A summary strip counts the fields by disposition.
 *
 * Which dispositions can be saved today is decided in one place,
 * SAVEABLE_DISPOSITIONS: held and reincarnate-only edits are saveable and
 * held by the hub until a start or reincarnation applies them.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { repeat } from 'lit/directives/repeat.js';

import type {
  AgentEditability,
  AgentEditDisposition,
  AgentEditTier,
  AgentFieldEditState,
  AgentInlineConfig,
  AgentMCPServerConfig,
  AgentResourceSpec,
  AgentSecretInput,
  AgentSuspendPolicy,
  AgentTimezoneSource,
  CapabilityField,
  HarnessAdvancedCapabilities,
  MessageMode,
  ResolvedAgentAvatar,
  SecretType,
  TelemetryConfig,
} from '../../shared/types.js';
import './avatars/agent-avatar.js';
import { getBranding } from '../../client/branding.js';
import {
  ensureAvatarCatalogLoaded,
  getCompiledAvatarPack,
  getInstalledFamilyPacks,
  subscribeAvatarCatalog,
} from './avatars/manifest.js';
import { resolveRenderableAvatar } from './avatars/resolve.js';
import {
  emptyAgentSecretRow,
  isAgentSecretRowEmpty,
  MAX_CREATE_AGENT_SECRETS,
  toCreateAgentSecrets,
  validateAgentSecretRows,
  type AgentSecretDraftRow,
} from '../../shared/agent-create-secrets.js';
import {
  AGENT_SECRETS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
  neverSuspendEnabled,
  scmMultiProviderEnabled,
} from '../../utils/feature-flags.js';
import { lookupScmWebHost } from '../../shared/scm.js';
import { normalizeSkillURIClient } from './injected-skills-panel.js';
import type { AgentConfigPlaceholder } from '../../shared/agent-config-inherited.js';
import { isZeroDurationLimit } from '../../shared/duration-limit.js';
import type { GcpIdentityState, GcpMetadataMode } from '../../shared/gcp-identity-state.js';
import { MESSAGE_MODE_DISPLAY } from '../../shared/message-mode.js';
import { isValidTimeZone } from '../../utils/time.js';
import {
  assignStatusStyles,
  renderAssignStatusHelp,
  renderServiceAccountOption,
} from './gcp-sa-picker-options.js';
import { autoResizeTextareaStyles } from './styles.js';
import type { EnvEntry } from './env-editor.js';
import type { MCPServersChangeDetail } from './mcp-servers-editor.js';
import type { ScionSecretValueField, SecretValueChangeDetail } from './secret-value-field.js';
import type { TimezoneChangeDetail } from './timezone-picker.js';
import './env-editor.js';
import './mcp-servers-editor.js';
import './message-mode-badge.js';
import './secret-value-field.js';
import './timezone-picker.js';

export type { AgentConfigPlaceholder } from '../../shared/agent-config-inherited.js';

/**
 * The function groups of the form: the create form's Additional Options
 * tabs, and in edit mode the Agent group first (name, next task and the
 * fields fixed at creation).
 */
export type AgentConfigTab =
  | 'agent'
  | 'general'
  | 'auth'
  | 'prompts'
  | 'limits'
  | 'environment'
  | 'mcp'
  | 'skills'
  | 'secrets';

export const AGENT_CONFIG_TABS: ReadonlyArray<{ id: AgentConfigTab; label: string }> = [
  { id: 'agent', label: 'Agent' },
  { id: 'general', label: 'General' },
  { id: 'auth', label: 'Auth & Security' },
  { id: 'prompts', label: 'Prompts' },
  { id: 'limits', label: 'Limits & Resources' },
  { id: 'environment', label: 'Environment & Labels' },
  { id: 'mcp', label: 'MCP Servers' },
  { id: 'skills', label: 'Skills' },
  { id: 'secrets', label: 'Secrets' },
];

const GCP_SKILL_COMPONENT_RE = /^[a-zA-Z0-9][a-zA-Z0-9._-]*$/;
const BARE_SKILL_NAME_RE = /^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$/;

/**
 * Validates a per-agent skill URI in the create form. Returns null when empty
 * or valid, or an actionable error message when invalid/unsupported.
 */
export function validateAgentSkillURIClient(
  input: string,
  multiProvider = scmMultiProviderEnabled()
): string | null {
  const trimmed = input.trim();
  if (!trimmed) return null;
  const lower = trimmed.toLowerCase();

  if (lower.startsWith('gcp-skill://')) {
    let rest = trimmed.slice('gcp-skill://'.length);
    const atIdx = rest.lastIndexOf('@');
    if (atIdx >= 0) {
      const ver = rest.slice(atIdx + 1);
      rest = rest.slice(0, atIdx);
      if (!ver) return 'Invalid gcp-skill:// URI: empty version after @';
    }
    const parts = rest.split('/');
    if (parts.length !== 2 || !parts[0] || !parts[1]) {
      return 'Invalid gcp-skill:// URI: expected gcp-skill://alias/SKILL_ID[@version]';
    }
    if (!GCP_SKILL_COMPONENT_RE.test(parts[0])) {
      return `Invalid gcp-skill:// URI: invalid alias "${parts[0]}"`;
    }
    if (!GCP_SKILL_COMPONENT_RE.test(parts[1])) {
      return `Invalid gcp-skill:// URI: invalid skill ID "${parts[1]}"`;
    }
    return null;
  }

  try {
    normalizeSkillURIClient(trimmed, multiProvider);
  } catch (err) {
    return err instanceof Error ? err.message : String(err);
  }

  if (lower.startsWith('https://') || lower.startsWith('http://')) {
    let parsed: URL;
    try {
      parsed = new URL(trimmed);
    } catch {
      return 'Invalid URL; supported formats: skill://, gh://, GitHub URLs, gcp-skill://';
    }
    const entry = lookupScmWebHost(parsed.hostname);
    if (
      !entry ||
      (entry.provider !== 'github' && !(multiProvider && parsed.protocol === 'https:'))
    ) {
      return 'Unsupported URL host; supported formats: skill://, gh://, GitHub URLs, gcp-skill://';
    }
    return null;
  }

  if (lower.startsWith('skill://')) {
    if (trimmed.slice('skill://'.length).trim() === '') {
      return 'Invalid skill:// URI: missing skill name';
    }
    return null;
  }

  const schemeIdx = trimmed.indexOf('://');
  if (schemeIdx >= 0) {
    const scheme = lower.slice(0, schemeIdx);
    const allowed = multiProvider ? ['gh', 'gl', 'ado', 'bb'] : ['gh'];
    if (!allowed.includes(scheme)) {
      return `Unsupported scheme "${trimmed.slice(0, schemeIdx)}"; supported formats: skill://, gh://, GitHub URLs, gcp-skill://`;
    }
    return null;
  }

  if (trimmed.includes('/') || trimmed.includes('..') || !BARE_SKILL_NAME_RE.test(trimmed)) {
    return 'Invalid skill name: bare names must be kebab-case (lowercase letters, digits, hyphens)';
  }
  return null;
}

/** How the edit form groups its fields. */
export type AgentConfigGrouping = 'function' | 'tier';

/**
 * Dispositions an edit can be saved with. Held edits (a running agent's
 * container-creation fields) are stored by the hub for the next start
 * (ptone/scion#3976, ptone/scion#3977); reincarnate-only edits (prompts,
 * role, GCP identity after creation) are stored by the hub and applied at
 * the next reincarnation (ptone/scion#3978, ptone/scion#3979).
 */
export const SAVEABLE_DISPOSITIONS: ReadonlySet<AgentEditDisposition> = new Set([
  'now',
  'immediate',
  'held',
  'reincarnate',
]);

/** How a field is edited and emitted. */
export type AgentConfigControl = AgentConfigFieldDef['control'];

/** Keys of AgentInlineConfig whose value is a number. */
type NumberConfigKey = {
  [K in keyof AgentInlineConfig]-?: NonNullable<AgentInlineConfig[K]> extends number ? K : never;
}[keyof AgentInlineConfig];

/** Keys of AgentInlineConfig whose value is a string. */
type StringConfigKey = {
  [K in keyof AgentInlineConfig]-?: NonNullable<AgentInlineConfig[K]> extends string ? K : never;
}[keyof AgentInlineConfig];

/**
 * The config object the form emits: a subset of AgentInlineConfig in which
 * null means "clear, inherit". Typed so the compiler checks that each field
 * emits its key's JSON type (a duration is a string, so Unlimited is "0").
 */
export type AgentConfigPatch = {
  [K in keyof AgentInlineConfig]?: K extends 'env'
    ? Record<string, string | null> | null
    : NonNullable<AgentInlineConfig[K]> | null;
};

/** The create or PATCH request's top-level keys the form owns. */
export interface AgentConfigTopLevel {
  /** Edit mode only. */
  name?: string;
  branch?: string;
  agentRole?: string;
  messageMode?: string;
  labels?: Record<string, string>;
  gcp_identity?: { metadata_mode: GcpMetadataMode; service_account_id?: string };
  /** Edit mode only: a zone name pins it, "" unpins it. */
  explicitTimezone?: string;
  /** Edit mode only (when lifecycle.never_suspend is on): "auto" or "never". */
  suspendPolicy?: AgentSuspendPolicy;
  /** Optional explicit avatar assignment (family, body, palette). Omitted for Auto. */
  avatar?: { family: string; body: string; palette: string };
}

/**
 * The agent's current values outside its inline config, for edit mode:
 * the top-level fields, the live env, and the display values of the fields
 * fixed at creation.
 */
export interface AgentConfigEditValues {
  name?: string | undefined;
  labels?: Record<string, string> | undefined;
  explicitTimezone?: string | undefined;
  /** The pin was adopted from a TZ an older hub saved in env. */
  explicitTimezoneLegacy?: boolean | undefined;
  /** Container TZ the agent's next start gets ("" with source "none" when none is sent). */
  resolvedTimezone?: string | undefined;
  /** Rung of the agent TZ chain that supplied resolvedTimezone. */
  timezoneSource?: AgentTimezoneSource | undefined;
  suspendPolicy?: AgentSuspendPolicy | undefined;
  messageMode?: string | undefined;
  agentRole?: string | undefined;
  /** The agent's live env (AppliedConfig.Env). */
  env?: Record<string, string> | undefined;
  /**
   * False when the hub withheld the agent's env from the caller (it is
   * returned only with attach access). The env fields are then locked, since
   * editing config.env also requires attach access.
   */
  envVisible?: boolean | undefined;
  /**
   * The requester's explicit env record (CreateInputs.InlineConfig.Env when
   * the agent has CreateInputs, else InlineConfig.Env): tells an explicit
   * auto-expose choice from a project-derived one in env.
   */
  explicitEnv?: Record<string, string> | undefined;
  /** The hub's default for auto-expose ports (public settings). */
  autoExposeHubDefault?: boolean | undefined;
  /** Display values of the fixed fields, by field key (projectId, template, branch, ...). */
  fixed?: Record<string, string> | undefined;
  /** The agent's detail page, linked from read-only fields. */
  detailHref?: string | undefined;
  /** The agent's current resolved avatar (when Hub avatars are enabled). */
  avatar?: ResolvedAgentAvatar | undefined;
}

/** A choice of a select control. */
export interface AgentConfigOption {
  value: string;
  label: string;
}

interface AgentConfigFieldBase {
  /**
   * The field's key: the hub's editability key ("config.<json key>", or a
   * top-level request key), or a form-only key for a compound control.
   */
  key: string;
  tab: AgentConfigTab;
  label: string;
  /**
   * The hub editability key the field follows, when it is not key (the
   * auto-expose control writes env keys, so it follows config.env).
   */
  editabilityKey?: string;
  /** The field's tier; used when the hub sends no editability (create mode). */
  tier: AgentEditTier;
  help: string;
  /** The harness capability that gates the field, if any. */
  capability?: (caps: HarnessAdvancedCapabilities) => CapabilityField | undefined;
  /** The field exists in edit mode only (the create page has its own control, or none). */
  editOnly?: boolean;
  /**
   * Edit mode shows the field read-only, with a pointer to where it is
   * changed (the message mode has its own endpoint and card).
   */
  readOnlyInEdit?: boolean;
  /**
   * Edit mode cannot clear the field: the hub ignores an empty value (it
   * keeps the stored one), so the field can only be replaced. No Clear is
   * offered and an emptied control sends nothing.
   */
  replaceOnlyInEdit?: boolean;
}

/** One row of the field table. control decides how it is edited and emitted. */
export type AgentConfigFieldDef = AgentConfigFieldBase &
  (
    | { control: 'limit-count'; configKey: NumberConfigKey }
    | { control: 'text' | 'textarea' | 'limit-duration'; configKey: StringConfigKey }
    | { control: 'model'; configKey: 'model' }
    | { control: 'thinking'; configKey: 'thinking_level' }
    | { control: 'choice'; configKey: StringConfigKey; options: ReadonlyArray<AgentConfigOption> }
    | {
        control: 'top-choice';
        topKey: 'agentRole' | 'messageMode';
        options: ReadonlyArray<AgentConfigOption>;
      }
    | { control: 'telemetry'; configKey: 'telemetry' }
    | { control: 'resources'; configKey: 'resources' }
    | { control: 'mcp-servers'; configKey: 'mcp_servers' }
    | {
        control:
          | 'branch'
          | 'auto-expose'
          | 'env'
          | 'labels'
          | 'gcp-identity'
          | 'name'
          | 'timezone'
          | 'suspend-policy'
          | 'avatar'
          | 'fixed';
      }
  );

/** Model aliases the harnesses resolve. */
export const MODEL_ALIASES: ReadonlyArray<AgentConfigOption> = [
  { value: 'auto', label: 'Auto' },
  { value: 'small', label: 'Small' },
  { value: 'medium', label: 'Medium' },
  { value: 'large', label: 'Large' },
  { value: 'extra-large', label: 'Extra Large' },
];

const TOGGLE_OPTIONS: ReadonlyArray<AgentConfigOption> = [
  { value: 'true', label: 'Enabled' },
  { value: 'false', label: 'Disabled' },
];

const ROLE_OPTIONS: ReadonlyArray<AgentConfigOption> = [
  { value: 'none', label: 'None (no hub access)' },
  { value: 'readonly', label: 'Read-only' },
  { value: 'baseline', label: 'Baseline (standard)' },
  { value: 'full', label: 'Full (requires admin)' },
];

const MESSAGE_MODE_OPTIONS: ReadonlyArray<AgentConfigOption> = (
  Object.entries(MESSAGE_MODE_DISPLAY) as Array<
    [MessageMode, (typeof MESSAGE_MODE_DISPLAY)[MessageMode]]
  >
).map(([mode, d]) => ({ value: mode, label: `${d.label} — ${d.description}` }));

const HARNESS_AUTH_OPTIONS: ReadonlyArray<AgentConfigOption> = [
  { value: 'api-key', label: 'Provider API Key' },
  { value: 'oauth-token', label: 'OAuth Token (env var)' },
  { value: 'vertex-ai', label: 'Vertex Model Garden' },
  { value: 'bedrock', label: 'AWS Bedrock' },
  { value: 'auth-file', label: 'Harness credential file' },
  { value: 'none', label: 'No Authentication' },
];

/** The five sub-fields of config.resources, by placeholder key. */
const RESOURCE_FIELDS: ReadonlyArray<{
  sub: string;
  label: string;
  example: string;
  get: (r: AgentResourceSpec | undefined) => string | undefined;
}> = [
  {
    sub: 'requests.cpu',
    label: 'CPU request',
    example: 'e.g. 2 or 500m',
    get: (r) => r?.requests?.cpu,
  },
  {
    sub: 'requests.memory',
    label: 'Memory request',
    example: 'e.g. 4Gi',
    get: (r) => r?.requests?.memory,
  },
  { sub: 'limits.cpu', label: 'CPU limit', example: 'e.g. 4', get: (r) => r?.limits?.cpu },
  {
    sub: 'limits.memory',
    label: 'Memory limit',
    example: 'e.g. 8Gi',
    get: (r) => r?.limits?.memory,
  },
  { sub: 'disk', label: 'Disk', example: 'e.g. 20Gi', get: (r) => r?.disk },
];

export const AGENT_CONFIG_FIELDS: ReadonlyArray<AgentConfigFieldDef> = [
  // Agent (edit mode)
  {
    key: 'name',
    control: 'name',
    tab: 'agent',
    label: 'Agent name',
    tier: 'T0',
    help: 'The display name. It can be replaced, not emptied.',
    editOnly: true,
    replaceOnlyInEdit: true,
  },
  {
    key: 'config.task',
    configKey: 'task',
    control: 'textarea',
    tab: 'agent',
    label: 'Next task',
    tier: 'T1',
    help: 'Given to the agent when it starts fresh; a resume continues the conversation and does not send it. It can be replaced, not emptied.',
    editOnly: true,
    replaceOnlyInEdit: true,
  },
  {
    key: 'projectId',
    control: 'fixed',
    tab: 'agent',
    label: 'Project',
    tier: 'TX',
    help: '',
    editOnly: true,
  },
  {
    key: 'template',
    control: 'fixed',
    tab: 'agent',
    label: 'Template',
    tier: 'TX',
    help: '',
    editOnly: true,
  },
  {
    key: 'harnessConfig',
    control: 'fixed',
    tab: 'agent',
    label: 'Harness config',
    tier: 'TX',
    help: '',
    editOnly: true,
  },
  {
    key: 'runtimeBrokerId',
    control: 'fixed',
    tab: 'agent',
    label: 'Runtime broker',
    tier: 'TX',
    help: '',
    editOnly: true,
  },
  {
    key: 'profile',
    control: 'fixed',
    tab: 'agent',
    label: 'Runtime profile',
    tier: 'TX',
    help: '',
    editOnly: true,
  },
  // General
  {
    key: 'branch',
    control: 'branch',
    tab: 'general',
    label: 'Branch',
    tier: 'TX',
    help: "Git branch for this agent's workspace; defaults to the agent name.",
  },
  {
    key: 'avatar',
    control: 'avatar',
    editabilityKey: 'name',
    tab: 'general',
    label: 'Avatar',
    tier: 'T0',
    help: 'Auto lets the Hub assign a unique Pocket Bot for this project, or choose a specific character and finish.',
  },
  {
    key: 'config.model',
    configKey: 'model',
    tab: 'general',
    label: 'Model',
    control: 'model',
    tier: 'T1',
    help: 'Model ID or size alias the harness runs.',
  },
  {
    key: 'config.thinking_level',
    configKey: 'thinking_level',
    tab: 'general',
    label: 'Thinking level',
    control: 'thinking',
    tier: 'T1',
    help: '0 is minimal reasoning, 100 is maximum.',
  },
  {
    key: 'config.image',
    configKey: 'image',
    tab: 'general',
    label: 'Container image',
    control: 'text',
    tier: 'T1',
    help: 'Overrides the container image.',
  },
  {
    key: 'config.user',
    configKey: 'user',
    tab: 'general',
    label: 'Container user',
    control: 'text',
    tier: 'T1',
    help: 'Unix user inside the container.',
  },
  {
    key: 'config.telemetry',
    configKey: 'telemetry',
    tab: 'general',
    label: 'Telemetry',
    control: 'telemetry',
    tier: 'T1',
    help: 'Collect telemetry data for this agent.',
    capability: (c) => c.telemetry?.enabled,
  },
  {
    key: 'autoExpose',
    control: 'auto-expose',
    tab: 'general',
    label: 'Auto-expose ports',
    editabilityKey: 'config.env',
    tier: 'T1',
    help: "Detect and expose TCP listening ports from this agent's container.",
  },
  {
    key: 'explicitTimezone',
    control: 'timezone',
    tab: 'general',
    label: 'Timezone',
    tier: 'T1',
    help: "Pins the container's timezone. Clear unpins it.",
    editOnly: true,
  },
  {
    key: 'suspendPolicy',
    control: 'suspend-policy',
    tab: 'general',
    label: 'Never suspend',
    tier: 'T0',
    help: 'Skips automatic idle/stalled and bulk suspends; manual suspend requires force.',
    editOnly: true,
  },
  // Auth & Security
  {
    key: 'agentRole',
    control: 'top-choice',
    topKey: 'agentRole',
    options: ROLE_OPTIONS,
    tab: 'auth',
    label: 'Agent role',
    tier: 'T3',
    help: 'Authorization role for hub API access.',
    replaceOnlyInEdit: true,
  },
  {
    key: 'messageMode',
    control: 'top-choice',
    topKey: 'messageMode',
    options: MESSAGE_MODE_OPTIONS,
    tab: 'auth',
    label: 'Message mode',
    tier: 'T0',
    help: 'Who this agent can message and be messaged by.',
    readOnlyInEdit: true,
  },
  {
    key: 'config.auth_selectedType',
    configKey: 'auth_selectedType',
    control: 'choice',
    options: HARNESS_AUTH_OPTIONS,
    tab: 'auth',
    label: 'Harness authentication',
    tier: 'T1',
    help: 'Overrides how the harness authenticates.',
  },
  {
    key: 'gcp_identity',
    control: 'gcp-identity',
    tab: 'auth',
    label: 'GCP Identity',
    tier: 'T3',
    help: '',
  },
  // Prompts
  {
    key: 'config.system_prompt',
    configKey: 'system_prompt',
    control: 'textarea',
    tab: 'prompts',
    label: 'System prompt',
    tier: 'T2',
    help: 'Inline text or a file:// URI.',
    capability: (c) => c.prompts?.system_prompt,
  },
  {
    key: 'config.agent_instructions',
    configKey: 'agent_instructions',
    control: 'textarea',
    tab: 'prompts',
    label: 'Agent instructions',
    tier: 'T2',
    help: 'Inline text or a file:// URI.',
    capability: (c) => c.prompts?.agent_instructions,
  },
  // Limits & Resources
  {
    key: 'config.max_turns',
    configKey: 'max_turns',
    tab: 'limits',
    label: 'Max turns',
    control: 'limit-count',
    tier: 'T1',
    help: 'Stop the agent after this many turns (cooperative budget guardrail, not a security boundary).',
    capability: (c) => c.limits?.max_turns,
  },
  {
    key: 'config.max_model_calls',
    configKey: 'max_model_calls',
    tab: 'limits',
    label: 'Max model calls',
    control: 'limit-count',
    tier: 'T1',
    help: 'Stop the agent after this many model calls (cooperative budget guardrail, not a security boundary).',
    capability: (c) => c.limits?.max_model_calls,
  },
  {
    key: 'config.max_duration',
    configKey: 'max_duration',
    tab: 'limits',
    label: 'Max duration',
    control: 'limit-duration',
    tier: 'T1',
    help: 'Stop the agent after this long, e.g. 30m or 2h.',
    capability: (c) => c.limits?.max_duration,
  },
  {
    key: 'config.resources',
    configKey: 'resources',
    control: 'resources',
    tab: 'limits',
    label: 'Resources',
    tier: 'T1',
    help: 'Container CPU, memory and disk.',
  },
  // Environment & Labels
  {
    key: 'config.env',
    control: 'env',
    tab: 'environment',
    label: 'Environment variables',
    tier: 'T1',
    help: '',
  },
  {
    key: 'labels',
    control: 'labels',
    tab: 'environment',
    label: 'Labels',
    tier: 'T0',
    help: 'Optional key-value labels to organize agents (max 16).',
  },
  // MCP Servers
  {
    key: 'config.mcp_servers',
    configKey: 'mcp_servers',
    control: 'mcp-servers',
    tab: 'mcp',
    label: 'MCP Servers',
    tier: 'T1',
    help: '',
  },
];

/** Per-field edit state of a single-value control. touched is derived from it, see isTouched. */
interface FieldDraft {
  /** The user typed into or picked in the control. */
  typed: boolean;
  text: string;
  /** The user pressed Clear: inherit. */
  cleared: boolean;
  /** The user chose Unlimited: send 0. */
  unlimited: boolean;
}

function isTouched(d: FieldDraft | undefined): d is FieldDraft {
  return !!d && (d.typed || d.cleared || d.unlimited);
}

/** The auto-expose control's edit state; present once the user operated it. */
interface AutoExposeDraft {
  enabled: '' | 'true' | 'false';
  mode: string;
  list: string;
  interval: string;
}

/** A Go duration, e.g. "90s", "1h30m". */
const DURATION_RE = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/;

/** The disposition of a field the hub gave no editability for (create mode). */
const CREATE_MODE_STATE: AgentFieldEditState = { tier: 'T1', disposition: 'now' };

/** The env keys the auto-expose control owns, rather than the env editor. */
const AUTO_EXPOSE_ENV_KEYS: ReadonlySet<string> = new Set([
  'SCION_AUTO_EXPOSE_PORTS',
  'SCION_AUTO_EXPOSE_MODE',
  'SCION_AUTO_EXPOSE_PORTS_LIST',
  'SCION_AUTO_EXPOSE_INTERVAL',
]);

/**
 * The agent's timezone is not an env entry: the hub keeps it in
 * explicitTimezone (the Timezone field) and ignores config.env.TZ, so the
 * env editor never shows, sends or removes it.
 */
const TZ_ENV_KEY = 'TZ';

/**
 * Why Unlimited is disabled on a count limit whose editability sets
 * unlimitedUnsupported (a bare flag): the hub's refusal reasons for such a
 * change, unlimited_not_supported_by_broker and broker_unknown
 * (pkg/hub/agent_config_unlimited.go), in one text.
 */
export const UNLIMITED_UNSUPPORTED_REASON =
  'Unlimited is not available for this agent: its runtime broker cannot apply Unlimited over an inherited limit, or it has no runtime broker.';

/** Why the env fields are locked for a caller the hub does not show the env to. */
export const ENV_HIDDEN_REASON =
  "You cannot see this agent's environment, so it cannot be edited here.";

/**
 * Where an agent's auto-expose value comes from: the requester set it
 * (explicit record), the hub derived it from the project or a template
 * config (in the live env only), or it is inherited (absent from the live
 * env: a template's value, if any, applies, otherwise the hub default).
 */
export type AutoExposeSource = 'explicit' | 'project/template' | 'inherited';

/** The source label of each AutoExposeSource. */
export const AUTO_EXPOSE_SOURCE_LABELS: Record<AutoExposeSource, string> = {
  explicit: 'explicit',
  'project/template': 'project/template',
  inherited: 'inherited (hub default shown; template may override)',
};

/** Human-readable labels for `Agent.timezoneSource` values (pkg/hub/agent_tz.go). */
export const TIMEZONE_SOURCE_LABELS: Record<string, string> = {
  user: 'user TZ setting',
  project: 'project TZ setting',
  hub: 'hub TZ setting',
  broker: 'broker TZ setting',
  progeny: 'ancestor TZ setting',
  'hub-default': 'hub default',
  none: 'image default',
};

const DEFAULT_UNPINNED_TIMEZONE_PLACEHOLDER =
  'Not pinned: resolved at start from a TZ setting (user, project, hub or broker), then the hub default, then UTC';

function unpinnedTimezonePlaceholder(
  resolvedTimezone?: string,
  timezoneSource?: AgentTimezoneSource
): string {
  if (
    resolvedTimezone === undefined ||
    timezoneSource === 'explicit' ||
    timezoneSource === 'legacy'
  ) {
    return DEFAULT_UNPINNED_TIMEZONE_PLACEHOLDER;
  }
  if (resolvedTimezone === '') {
    if (timezoneSource === 'none') {
      return `Not pinned: currently UTC (from ${TIMEZONE_SOURCE_LABELS['none']})`;
    }
    return DEFAULT_UNPINNED_TIMEZONE_PLACEHOLDER;
  }
  if (timezoneSource) {
    const label = Object.hasOwn(TIMEZONE_SOURCE_LABELS, timezoneSource)
      ? TIMEZONE_SOURCE_LABELS[timezoneSource]
      : timezoneSource;
    return `Not pinned: currently ${resolvedTimezone} (from ${label})`;
  }
  return `Not pinned: currently ${resolvedTimezone}`;
}

/**
 * The effective SCION_AUTO_EXPOSE_PORTS of an agent and its source. The
 * live env holds the explicit or project-derived value; when it lacks the
 * key the value is inherited, and the hub default is shown (the page cannot
 * see a template's value, which the broker applies first).
 */
export function effectiveAutoExposePorts(
  liveEnv: Record<string, string> | undefined,
  explicitEnv: Record<string, string> | undefined,
  hubDefault: boolean
): { enabled: boolean; source: AutoExposeSource } {
  const value = liveEnv?.SCION_AUTO_EXPOSE_PORTS;
  if (value === undefined) return { enabled: hubDefault, source: 'inherited' };
  const source: AutoExposeSource =
    explicitEnv?.SCION_AUTO_EXPOSE_PORTS !== undefined ? 'explicit' : 'project/template';
  return { enabled: value === 'true', source };
}

/** The sections of the by-tier grouping, in display order. */
export type AgentTierSection = 'container' | 'reincarnate' | 'immediate' | 'fixed';

export const AGENT_TIER_SECTIONS: readonly AgentTierSection[] = [
  'container',
  'reincarnate',
  'immediate',
  'fixed',
];

/**
 * The by-tier section of a field: its tier, except that a principal field
 * the phase lets the user write now (the GCP identity of a created agent)
 * sits with the fields that apply at the next start.
 */
export function tierSectionOf(st: AgentFieldEditState): AgentTierSection {
  switch (st.tier) {
    case 'T0':
      return 'immediate';
    case 'T1':
      return 'container';
    case 'T2':
    case 'T3':
      return st.disposition === 'now' ? 'container' : 'reincarnate';
    default:
      return 'fixed';
  }
}

/** Phases with a live container, or one being created or removed. */
const LIVE_PHASES: ReadonlySet<string> = new Set([
  'provisioning',
  'cloning',
  'starting',
  'running',
  'stopping',
]);

/** The title of a by-tier section: what the agent's phase does with an edit there. */
export function tierSectionTitle(section: AgentTierSection, phase: string | undefined): string {
  switch (section) {
    case 'container':
      if (phase === 'suspended') return 'Applies at resume';
      if (phase && LIVE_PHASES.has(phase)) return 'Held until the next start';
      return 'Applies at next start';
    case 'reincarnate':
      return 'Needs reincarnation';
    case 'immediate':
      return 'Takes effect immediately';
    case 'fixed':
      return 'Fixed';
  }
}

/** One rendered section of the edit form. */
export interface AgentConfigSection {
  id: string;
  title: string;
  fields: ReadonlyArray<AgentConfigFieldDef>;
}

/** Event detail of `agent-config-change`, fired on every edit. */
export interface AgentConfigChangeDetail {
  /** Keys of the touched fields. */
  touched: string[];
}

/** Hub-level run-limit ceilings surfaced from GET .../settings/resolved. */
export interface AgentLimitCeilings {
  max_turns?: number;
  max_model_calls?: number;
  max_duration?: string;
}

@customElement('scion-agent-config-form')
export class ScionAgentConfigForm extends LitElement {
  /** 'create' renders every field as editable now; 'edit' follows editability. */
  @property() mode: 'create' | 'edit' = 'edit';

  /**
   * The keys of the fields to render. Unset renders every field that has
   * semantics in the current mode. A filter over AGENT_CONFIG_FIELDS, so
   * rendering, validation and emission stay table-driven.
   */
  @property({ attribute: false }) fieldKeys: readonly string[] | null = null;

  /** The stored values (the agent's inline config). */
  @property({ attribute: false }) values: AgentInlineConfig = {};

  /** Inherited values for unset fields, by field key. */
  @property({ attribute: false }) placeholders: Record<string, AgentConfigPlaceholder> = {};

  /** Active Hub run-limit ceilings from resolved project settings, when configured. */
  @property({ attribute: false }) limitCeilings: AgentLimitCeilings | null = null;

  /** The hub's per-field editability for the agent and the caller. */
  @property({ attribute: false }) editability: AgentEditability | null = null;

  @property({ attribute: false }) harnessCapabilities: HarnessAdvancedCapabilities | null = null;

  /** Disables every control, e.g. while a save is in flight. */
  @property({ type: Boolean }) disabled = false;

  /** Whether the Branch field applies (the project has a git remote, not a shared workspace). */
  @property({ type: Boolean }) branchAvailable = false;

  /** Whether telemetry is enforced by the hub operator (disables opting out). */
  @property({ type: Boolean }) telemetryLockedByHub = false;

  /** The GCP identity picker's state, owned by the page. */
  @property({ attribute: false }) gcpIdentity: GcpIdentityState | null = null;

  /** Edit mode: the agent's values outside its inline config. */
  @property({ attribute: false }) editValues: AgentConfigEditValues = {};

  /** Edit mode: group the sections by function (the default) or by tier. */
  @property() grouping: AgentConfigGrouping = 'function';

  /** Edit mode: show the summary strip counting the fields by disposition. */
  @property({ type: Boolean }) showTierSummary = true;

  /** Create mode: hide the Skills tab (e.g. when a shell harness is selected). */
  @property({ type: Boolean }) hideSkills = false;

  /** Create mode: hide the MCP Servers tab (e.g. when a shell harness is selected). */
  @property({ type: Boolean }) hideMcp = false;

  @state() private drafts: Record<string, FieldDraft> = {};
  @state() private resourceDrafts: Record<string, string> = {};
  @state() private autoExpose: AutoExposeDraft | null = null;
  @state() private envEntries: EnvEntry[] | null = null;
  @state() private labelEntries: Array<{ key: string; value: string }> | null = null;
  @state() private avatarDraft: {
    family: string;
    version?: string;
    body: string;
    palette: string;
  } | null = null;
  private unsubscribeAvatarCatalog: (() => void) | null = null;
  @state() private mcpServersDraft: Record<string, AgentMCPServerConfig> | null = null;
  @state() private mcpServersErrors: string[] = [];
  @state() private skillRows: Array<{ uri: string; error?: string | undefined }> = [];
  /**
   * Create-time agent secrets (behind hub.agent_secrets). Held strictly in
   * memory here: never written to drafts, localStorage, sessionStorage, URL,
   * logs or config.env. Cleared on disconnect, reset(), and clearSecrets().
   */
  @state() private secretRows: AgentSecretDraftRow[] = [];
  /** Bumped when the GCP identity state changes, to re-render. */
  @state() private gcpVersion = 0;

  private unsubscribeGcp: (() => void) | null = null;

  private readonly boundOnFeatureFlagsChanged = (): void => {
    if (!this.createSecretsEnabled) {
      this.clearSecrets();
    }
    this.requestUpdate();
  };

  /** Clears ephemeral create-time secrets on pagehide so bfcache cannot restore them. */
  private readonly boundOnPageHide = (): void => {
    this.clearSecrets();
  };

  /** Whether the create-mode MCP Servers tab is shown. */
  private get createMcpEnabled(): boolean {
    return this.mode === 'create' && !this.hideMcp && !this.hideSkills;
  }

  /** Whether the create-mode Skills tab is shown. */
  private get createSkillsEnabled(): boolean {
    return this.mode === 'create' && !this.hideSkills;
  }

  /** Whether the create-mode Secrets tab is enabled. */
  private get createSecretsEnabled(): boolean {
    return this.mode === 'create' && isFeatureEnabled(AGENT_SECRETS_FLAG);
  }

  /** The tabs create mode shows: every group except Agent, plus MCP/Skills/Secrets when enabled. */
  private get createTabs(): ReadonlyArray<{ id: AgentConfigTab; label: string }> {
    const showMcp = this.createMcpEnabled;
    const showSkills = this.createSkillsEnabled;
    const showSecrets = this.createSecretsEnabled;
    return AGENT_CONFIG_TABS.filter(
      (t) =>
        t.id !== 'agent' &&
        (t.id !== 'mcp' || showMcp) &&
        (t.id !== 'skills' || showSkills) &&
        (t.id !== 'secrets' || showSecrets)
    );
  }

  /** The rendered fields. */
  get fields(): ReadonlyArray<AgentConfigFieldDef> {
    const edit = this.mode === 'edit';
    return AGENT_CONFIG_FIELDS.filter((f) => {
      if (this.fieldKeys) return this.fieldKeys.includes(f.key);
      if (!edit && f.editOnly) return false;
      // An agent's branch is shown read-only in edit mode whatever its project.
      if (!edit && f.control === 'branch' && !this.branchAvailable) return false;
      if (!edit && f.control === 'mcp-servers' && !this.createMcpEnabled) return false;
      if (f.control === 'gcp-identity' && !this.gcpIdentity) return false;
      if (f.control === 'suspend-policy' && !neverSuspendEnabled()) return false;
      return true;
    });
  }

  /**
   * The edit form's sections in the current grouping. Grouping is a
   * partition key over the rendered fields, so every field is in exactly
   * one section of either grouping.
   */
  get sections(): AgentConfigSection[] {
    const fields = this.fields;
    if (this.grouping === 'tier') {
      const phase = this.editability?.phase;
      return AGENT_TIER_SECTIONS.map((id) => ({
        id,
        title: tierSectionTitle(id, phase),
        fields: fields.filter((f) => tierSectionOf(this.fieldState(f)) === id),
      })).filter((g) => g.fields.length > 0);
    }
    return AGENT_CONFIG_TABS.map((t) => ({
      id: t.id,
      title: t.label,
      fields: fields.filter((f) => f.tab === t.id),
    })).filter((g) => g.fields.length > 0);
  }

  /** Whether an edit of f can be saved now; see SAVEABLE_DISPOSITIONS. */
  fieldSaveable(f: AgentConfigFieldDef): boolean {
    if (this.mode === 'edit' && f.readOnlyInEdit) return false;
    if (f.control === 'fixed') return false;
    if (this.mode === 'edit' && f.control === 'branch') return false;
    return SAVEABLE_DISPOSITIONS.has(this.fieldState(f).disposition);
  }

  /** Keys of the fields the user touched. */
  get touchedKeys(): string[] {
    return this.fields.filter((f) => this.fieldTouched(f)).map((f) => f.key);
  }

  private fieldTouched(f: AgentConfigFieldDef): boolean {
    switch (f.control) {
      case 'resources':
        return Object.keys(this.resourceDrafts).length > 0;
      case 'auto-expose':
        return this.autoExpose !== null;
      case 'env':
        return this.envEntries !== null;
      case 'labels':
        return this.labelEntries !== null;
      case 'avatar':
        return this.avatarDraft !== null;
      case 'mcp-servers':
        return this.mcpServersDraft !== null;
      case 'fixed':
        return false;
      case 'gcp-identity':
        return !!this.gcpIdentity?.gcpIdentityUserSet;
      default: {
        const d = this.drafts[f.key];
        // A replace-only field emptied in edit mode is not an edit: the hub
        // would keep the stored value, so nothing is pending.
        if (this.mode === 'edit' && f.replaceOnlyInEdit && d && d.text.trim() === '') return false;
        return isTouched(d);
      }
    }
  }

  /**
   * The config object for a PATCH or create request: only touched fields.
   * A cleared field is an explicit null in edit mode and absent in create
   * mode; Unlimited is 0.
   */
  collectConfigPatch(): AgentConfigPatch {
    const out: AgentConfigPatch = {};
    const create = this.mode === 'create';
    const env: Record<string, string> = {};
    // The auto-expose control's keys, merged after the custom env entries so
    // the control wins over a custom entry of the same name.
    const autoExposeEnv: Record<string, string> = {};
    let envTouched = false;
    for (const f of this.fields) {
      if (!this.fieldTouched(f) || !this.fieldSaveable(f)) continue;
      const d = this.drafts[f.key];
      switch (f.control) {
        case 'limit-count': {
          const v = emitCount(d);
          if (v !== null || !create) out[f.configKey] = v;
          break;
        }
        case 'text':
        case 'textarea':
        case 'limit-duration':
        case 'choice':
        case 'model': {
          const v = emitString(f.control, d);
          // A replace-only field's emptied control is not a clear: nothing is sent.
          if (v === null && f.replaceOnlyInEdit) break;
          if (v !== null || !create) out[f.configKey] = v;
          break;
        }
        case 'thinking': {
          const v = d.cleared ? null : Number.parseInt(d.text, 10);
          if (v !== null || !create) out.thinking_level = v;
          break;
        }
        case 'telemetry': {
          if (this.telemetryLockedByHub) break;
          const v: TelemetryConfig | null =
            d.cleared || d.text === '' ? null : { enabled: d.text === 'true' };
          if (v !== null || !create) out.telemetry = v;
          break;
        }
        case 'resources': {
          const v = this.emitResources();
          if (v !== null || !create) out.resources = v;
          break;
        }
        case 'auto-expose': {
          const a = this.autoExpose!;
          if (a.enabled === '') break;
          envTouched = true;
          autoExposeEnv.SCION_AUTO_EXPOSE_PORTS = a.enabled;
          if (a.enabled === 'true') {
            autoExposeEnv.SCION_AUTO_EXPOSE_MODE = a.mode;
            autoExposeEnv.SCION_AUTO_EXPOSE_PORTS_LIST = a.list;
            autoExposeEnv.SCION_AUTO_EXPOSE_INTERVAL = a.interval.trim() || '3s';
          }
          break;
        }
        case 'mcp-servers': {
          const draft = this.mcpServersDraft ?? {};
          if (Object.keys(draft).length > 0) {
            out.mcp_servers = draft;
          } else if (!create) {
            out.mcp_servers = null;
          }
          break;
        }
        case 'env':
          if (!create) {
            envTouched = true;
            break;
          }
          for (const e of this.envEntries ?? []) {
            if (e.key) {
              env[e.key] = e.value;
              envTouched = true;
            }
          }
          break;
        default:
          break;
      }
    }
    if (this.createSkillsEnabled) {
      const skills = this.skillRows
        .map((row) => row.uri.trim())
        .filter((uri) => uri.length > 0)
        .map((uri) => ({ uri }));
      if (skills.length > 0) {
        out.skills = skills;
      }
    }
    if (!envTouched) return out;
    if (create) {
      out.env = { ...env, ...autoExposeEnv };
      return out;
    }
    // Edit mode: the hub merges config.env by key (explicit null removes a
    // key; absent keys are kept). Send only added/changed keys and explicit
    // nulls for stored keys that were deleted or renamed away, skipping TZ
    // and auto-expose keys. Auto-expose keys are sent only when that control
    // was used.
    const envDelta: Record<string, string | null> = {};
    if (this.envEntries !== null) {
      const stored = new Map(this.storedEnvEntries().map((e) => [e.key, e.value]));
      const next = new Map<string, string>();
      for (const e of this.envEntries) {
        if (e.key && e.key !== TZ_ENV_KEY && !AUTO_EXPOSE_ENV_KEYS.has(e.key)) {
          next.set(e.key, e.value);
        }
      }
      for (const [k, v] of next) {
        if (!stored.has(k) || stored.get(k) !== v) envDelta[k] = v;
      }
      for (const k of stored.keys()) {
        if (!next.has(k)) envDelta[k] = null;
      }
    }
    const merged: Record<string, string | null> = { ...envDelta, ...autoExposeEnv };
    if (Object.keys(merged).length > 0) out.env = merged;
    return out;
  }

  /** The request's top-level keys: only touched fields. */
  collectTopLevel(): AgentConfigTopLevel {
    const out: AgentConfigTopLevel = {};
    const create = this.mode === 'create';
    for (const f of this.fields) {
      if (!this.fieldTouched(f) || !this.fieldSaveable(f)) continue;
      switch (f.control) {
        case 'name': {
          const v = this.drafts[f.key].text.trim();
          if (v) out.name = v;
          break;
        }
        case 'timezone': {
          const d = this.drafts[f.key];
          // Clear unpins: "" reverts to the zone resolved at start.
          out.explicitTimezone = d.cleared ? '' : d.text.trim();
          break;
        }
        case 'suspend-policy': {
          out.suspendPolicy = this.drafts[f.key].text === 'never' ? 'never' : 'auto';
          break;
        }
        case 'branch': {
          const v = emitString('text', this.drafts[f.key]);
          if (v) out.branch = v;
          break;
        }
        case 'top-choice': {
          const v = emitString('choice', this.drafts[f.key]);
          if (v) out[f.topKey] = v;
          break;
        }
        case 'labels': {
          const valid = (this.labelEntries ?? []).filter((l) => l.key.trim());
          // The hub replaces the agent's labels with the map sent, so edit
          // mode sends the whole map, empty when every label was removed.
          if (valid.length > 0 || !create) {
            out.labels = Object.fromEntries(valid.map((l) => [l.key.trim(), l.value.trim()]));
          }
          break;
        }
        case 'avatar': {
          if (this.avatarDraft) {
            out.avatar = {
              family: this.avatarDraft.family,
              ...(this.avatarDraft.version && this.avatarDraft.family !== 'pocket-bots'
                ? { version: this.avatarDraft.version }
                : {}),
              body: this.avatarDraft.body,
              palette: this.avatarDraft.palette,
            };
          }
          break;
        }
        case 'gcp-identity': {
          const v = this.gcpIdentity?.toRequest();
          if (v) out.gcp_identity = v;
          break;
        }
        default:
          break;
      }
    }
    return out;
  }

  /** Validation errors of the touched fields; empty when the form can be sent. */
  validate(): string[] {
    const errors: string[] = [];
    for (const f of this.fields) {
      if (f.control === 'gcp-identity') {
        const err = this.gcpIdentity?.validate();
        if (err) errors.push(err);
        continue;
      }
      if (f.control === 'mcp-servers') {
        if (this.fieldTouched(f) && this.fieldSaveable(f) && this.mcpServersErrors.length > 0) {
          errors.push(...this.mcpServersErrors);
        }
        continue;
      }
      const d = this.drafts[f.key];
      if (!isTouched(d) || d.cleared || d.unlimited) continue;
      const text = d.text.trim();
      if (text === '') continue;
      if (f.control === 'timezone' && !isValidTimeZone(text)) {
        errors.push(`"${text}" is not a valid IANA timezone name.`);
      }
      if (f.control === 'limit-count' && !/^[1-9]\d*$/.test(text)) {
        errors.push(`${f.label} must be a whole number greater than 0, or Unlimited.`);
      }
      if (f.control === 'limit-duration' && !DURATION_RE.test(text)) {
        errors.push(`${f.label} must be a duration such as 30m or 2h, or Unlimited.`);
      }
    }
    if (this.createSkillsEnabled && this.skillRows.length > 0) {
      let changed = false;
      const nextRows = this.skillRows.map((row, idx) => {
        const err = validateAgentSkillURIClient(row.uri);
        if (err) {
          errors.push(`Skill #${idx + 1}: ${err}`);
        }
        if ((row.error ?? undefined) !== (err ?? undefined)) {
          changed = true;
          return { ...row, error: err ?? undefined };
        }
        return row;
      });
      if (changed) {
        this.skillRows = nextRows;
      }
    }
    if (this.createSecretsEnabled) {
      errors.push(...validateAgentSecretRows(this.secretRows));
    }
    return errors;
  }

  /**
   * Returns create-time agent secrets for the CreateAgentRequest `secrets`
   * field. Empty when none were entered, in edit mode, or with the experiment
   * off, so callers omit `secrets` from the request body.
   */
  collectSecrets(): AgentSecretInput[] {
    if (!this.createSecretsEnabled) return [];
    return toCreateAgentSecrets(this.secretRows);
  }

  private clearSecretFields(): void {
    this.shadowRoot
      ?.querySelectorAll<ScionSecretValueField>('scion-secret-value-field')
      .forEach((field) => field.clear());
  }

  /** Clears all in-memory create-time secret values immediately. */
  clearSecrets(): void {
    this.clearSecretFields();
    if (this.secretRows.length === 0) return;
    this.secretRows = [];
    this.emitChange();
  }

  /**
   * Required env keys still without a value (edit mode): rows the agent's
   * env lists with an empty value, which a start refuses.
   */
  missingRequiredEnv(): string[] {
    if (this.mode !== 'edit') return [];
    const rows = this.envEntries ?? this.storedEnvEntries();
    return this.requiredEnvKeys().filter((k) => !rows.find((e) => e.key === k)?.value);
  }

  /** Forgets every edit, e.g. after a successful save. */
  reset(): void {
    this.drafts = {};
    this.resourceDrafts = {};
    this.autoExpose = null;
    this.envEntries = null;
    this.labelEntries = null;
    this.avatarDraft = null;
    this.mcpServersDraft = null;
    this.mcpServersErrors = [];
    this.skillRows = [];
    this.clearSecretFields();
    this.secretRows = [];
    this.emitChange();
  }

  /** Shows one tab (create mode). */
  showTab(tab: AgentConfigTab): void {
    const group = this.shadowRoot?.querySelector('sl-tab-group') as
      | (Element & { show?: (panel: string) => void })
      | null;
    group?.show?.(tab);
  }

  /** The hub's state for f, narrowed by the harness capability. */
  fieldState(f: AgentConfigFieldDef): AgentFieldEditState {
    let st: AgentFieldEditState =
      this.mode === 'create'
        ? { ...CREATE_MODE_STATE, tier: f.tier }
        : (this.editability?.fields[f.editabilityKey ?? f.key] ?? {
            tier: f.tier,
            disposition: 'locked',
            reason: 'The hub did not report whether this field can be edited.',
          });
    if (
      this.mode === 'edit' &&
      this.editValues.envVisible === false &&
      (f.control === 'env' || f.control === 'auto-expose' || f.control === 'mcp-servers') &&
      st.disposition !== 'locked'
    ) {
      st = { ...st, disposition: 'locked', reason: ENV_HIDDEN_REASON };
    }
    const cap =
      f.capability && this.harnessCapabilities ? f.capability(this.harnessCapabilities) : undefined;
    if (cap?.support === 'no' && st.disposition !== 'locked') {
      st = {
        ...st,
        disposition: 'locked',
        reason: cap.reason || "This agent's harness does not support this field.",
      };
    }
    return st;
  }

  override willUpdate(changed: Map<string, unknown>): void {
    super.willUpdate(changed);
    if (changed.has('gcpIdentity')) this.subscribeGcp();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.subscribeGcp();
    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
      window.addEventListener('pagehide', this.boundOnPageHide);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.unsubscribeGcp?.();
    this.unsubscribeGcp = null;
    this.unsubscribeAvatarCatalog?.();
    this.unsubscribeAvatarCatalog = null;
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
      window.removeEventListener('pagehide', this.boundOnPageHide);
    }
    this.clearSecretFields();
    this.secretRows = [];
  }

  private subscribeGcp(): void {
    this.unsubscribeGcp?.();
    this.unsubscribeGcp = this.gcpIdentity?.subscribe(() => this.gcpVersion++) ?? null;
  }

  private storedText(f: AgentConfigFieldDef): string {
    if (this.mode === 'edit') {
      switch (f.control) {
        case 'name':
          return this.editValues.name ?? '';
        case 'timezone':
          return this.editValues.explicitTimezone ?? '';
        case 'suspend-policy':
          return this.editValues.suspendPolicy ?? 'auto';
        case 'top-choice':
          return (
            (f.topKey === 'agentRole' ? this.editValues.agentRole : this.editValues.messageMode) ??
            ''
          );
        default:
          break;
      }
    }
    if (!('configKey' in f)) return '';
    const v = this.values?.[f.configKey];
    if (v === undefined || v === null || v === '' || v === 0) return '';
    if (typeof v === 'object') {
      if (f.control === 'telemetry') {
        const enabled = (v as TelemetryConfig).enabled;
        return enabled === undefined ? '' : String(enabled);
      }
      return '';
    }
    if (this.storedUnlimited(f)) return '';
    return String(v);
  }

  /** Edit mode: the agent's env rows the env editor owns (not auto-expose, not TZ). */
  private storedEnvEntries(): EnvEntry[] {
    if (this.mode !== 'edit') return [];
    return Object.entries(this.editValues.env ?? {})
      .filter(([key]) => !AUTO_EXPOSE_ENV_KEYS.has(key) && key !== TZ_ENV_KEY)
      .map(([key, value]) => ({ key, value }));
  }

  /** Env keys the agent lists with an empty value: required, to be filled before a start. */
  private requiredEnvKeys(): string[] {
    return this.storedEnvEntries()
      .filter((e) => e.key && !e.value)
      .map((e) => e.key);
  }

  /** Edit mode: the agent's effective auto-expose value and its source. */
  private autoExposeEffective(): { enabled: boolean; source: AutoExposeSource } {
    return effectiveAutoExposePorts(
      this.editValues.env,
      this.editValues.explicitEnv,
      this.editValues.autoExposeHubDefault ?? false
    );
  }

  /**
   * Edit mode: the auto-expose control's starting state. The value shows
   * only when it is the agent's explicit choice; a project-derived or
   * inherited value starts blank (shown as the placeholder), so picking it
   * is a change. The sub-fields start from the live env.
   */
  private storedAutoExpose(): AutoExposeDraft {
    const env = this.mode === 'edit' ? (this.editValues.env ?? {}) : {};
    const explicit = this.mode === 'edit' && this.autoExposeEffective().source === 'explicit';
    const ports = explicit ? env.SCION_AUTO_EXPOSE_PORTS : undefined;
    return {
      enabled: ports === 'true' || ports === 'false' ? ports : '',
      mode: env.SCION_AUTO_EXPOSE_MODE || 'allowlist',
      list: env.SCION_AUTO_EXPOSE_PORTS_LIST ?? '',
      interval: env.SCION_AUTO_EXPOSE_INTERVAL || '3s',
    };
  }

  /** Edit mode: the agent's labels as editor rows. */
  private storedLabelEntries(): Array<{ key: string; value: string }> {
    if (this.mode !== 'edit') return [];
    return Object.entries(this.editValues.labels ?? {}).map(([key, value]) => ({ key, value }));
  }

  /**
   * Whether the stored value of a limit is Unlimited: any Go zero-duration
   * spelling ("0", "0s", "0m", "0h", etc.) for a duration, 0 for a count limit
   * (absent or null is inherit).
   */
  private storedUnlimited(f: AgentConfigFieldDef): boolean {
    if (f.control === 'limit-duration') return isZeroDurationLimit(this.values?.[f.configKey]);
    if (f.control === 'limit-count') return this.values?.[f.configKey] === 0;
    return false;
  }

  /**
   * The hub reports that the agent's broker cannot apply Unlimited on this
   * count limit (editability unlimitedUnsupported): the Unlimited control is
   * disabled, while a stored Unlimited still shows as such.
   */
  private unlimitedUnsupported(f: AgentConfigFieldDef): boolean {
    return (
      this.mode === 'edit' &&
      f.control === 'limit-count' &&
      !!this.fieldState(f).unlimitedUnsupported
    );
  }

  private editField(key: string, patch: Partial<FieldDraft>, f: AgentConfigFieldDef): void {
    const prev = this.drafts[key] ?? {
      typed: false,
      text: this.storedText(f),
      cleared: false,
      unlimited: false,
    };
    this.drafts = { ...this.drafts, [key]: { ...prev, ...patch } };
    this.emitChange();
  }

  /**
   * Clear: inherit. In create mode the field simply becomes untouched again
   * (nothing stored to clear); in edit mode it is sent as null.
   */
  private clearField(f: AgentConfigFieldDef): void {
    // Nothing stored on the agent (create mode, or an edit-mode field that
    // only inherits): there is nothing to revert, so Clear just drops the
    // user's edit and nothing is sent.
    if (this.mode === 'create' || !this.hasStoredValue(f)) {
      const next = { ...this.drafts };
      delete next[f.key];
      this.drafts = next;
      this.emitChange();
      return;
    }
    this.editField(f.key, { cleared: true, typed: false, unlimited: false, text: '' }, f);
  }

  private emitChange(): void {
    this.dispatchEvent(
      new CustomEvent<AgentConfigChangeDetail>('agent-config-change', {
        detail: { touched: this.touchedKeys },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitResources(): AgentResourceSpec | null {
    const get = (sub: string): string =>
      (
        this.resourceDrafts[sub] ??
        RESOURCE_FIELDS.find((r) => r.sub === sub)!.get(this.values?.resources) ??
        ''
      ).trim();
    const spec: AgentResourceSpec = {};
    const rc = get('requests.cpu');
    const rm = get('requests.memory');
    const lc = get('limits.cpu');
    const lm = get('limits.memory');
    const disk = get('disk');
    if (rc || rm) spec.requests = { ...(rc ? { cpu: rc } : {}), ...(rm ? { memory: rm } : {}) };
    if (lc || lm) spec.limits = { ...(lc ? { cpu: lc } : {}), ...(lm ? { memory: lm } : {}) };
    if (disk) spec.disk = disk;
    return Object.keys(spec).length > 0 ? spec : null;
  }

  private applyText(st: AgentFieldEditState): string {
    if (st.disposition === 'immediate') return 'Takes effect immediately';
    const phase = this.editability?.phase;
    if (this.mode === 'create' || phase === 'created') return 'Applies at first start';
    if (phase === 'suspended') return 'Applies at resume';
    return 'Applies at next start';
  }

  private dispositionLabel(d: AgentEditDisposition): string {
    switch (d) {
      case 'now':
        return this.editability?.phase === 'suspended' ? 'apply at resume' : 'apply at next start';
      case 'held':
        return 'held until next start';
      case 'reincarnate':
        return 'need reincarnation';
      case 'immediate':
        return 'apply immediately';
      case 'locked':
        return 'locked';
    }
  }

  private renderSummary(): TemplateResult {
    const counts = new Map<AgentEditDisposition, number>();
    for (const f of this.fields) {
      const d = this.fieldState(f).disposition;
      counts.set(d, (counts.get(d) ?? 0) + 1);
    }
    const order: AgentEditDisposition[] = ['now', 'immediate', 'held', 'reincarnate', 'locked'];
    return html`
      <div class="summary" data-testid="tier-summary">
        ${order
          .filter((d) => (counts.get(d) ?? 0) > 0)
          .map(
            (d) =>
              html`<span class="chip chip-${d}" data-disposition=${d}
                >${counts.get(d)} ${this.dispositionLabel(d)}</span
              >`
          )}
      </div>
    `;
  }

  /**
   * Whether a start keeps the previous value for this draft: a clear.
   * Unlimited is a value (0, or "0" for a duration) that the next start
   * applies; a broker that cannot apply it on a count limit is reported by
   * unlimitedUnsupported, which disables the control instead.
   */
  private keptByStart(d: FieldDraft): boolean {
    return d.cleared;
  }

  private renderStatus(f: AgentConfigFieldDef, st: AgentFieldEditState, d: FieldDraft | undefined) {
    switch (st.disposition) {
      case 'locked':
        return html`<div class="status locked" data-testid="locked-reason">
          <sl-icon name="lock"></sl-icon><span>${st.reason || 'Not editable.'}</span>
        </div>`;
      case 'held':
        return html`<div class="status">
          <sl-badge variant="warning" pill
            ><sl-icon name="hourglass-split"></sl-icon> Held — applies at next start</sl-badge
          >
          ${st.clearNeedsReincarnate && d && this.keptByStart(d)
            ? html`<span class="clear-note" data-testid="clear-note">
                Clearing is held as a whole until a reincarnation; a start does not apply it and
                keeps the previous value.</span
              >`
            : nothing}
          ${this.unlimitedUnsupportedNote(f)}${this.notSaveableNote(st)}
        </div>`;
      case 'reincarnate':
        return html`<div class="status">
          <sl-badge variant="neutral" pill data-testid="reincarnate-badge"
            ><sl-icon name="arrow-repeat"></sl-icon> Needs reincarnation
            ${st.tier === 'T3' ? '(changes identity)' : '(re-renders prompts)'}</sl-badge
          >
          ${this.notSaveableNote(st)}
        </div>`;
      default: {
        const session = st.note === 'session' ? ' (the conversation continues)' : '';
        const clearNote =
          st.clearNeedsReincarnate && d && this.keptByStart(d)
            ? html`<span class="clear-note" data-testid="clear-note">
                Clearing takes effect at the next reincarnation; a plain start keeps the previous
                value.</span
              >`
            : nothing;
        const unlimitedNote = this.unlimitedUnsupportedNote(f);
        const ceilingNote = this.limitCeilingNote(f);
        const help = f.help ? `${f.help} ` : '';
        return html`<div class="status help">
          <span>${help}${this.applyText(st)}${session}.</span
          >${ceilingNote}${clearNote}${unlimitedNote}
        </div>`;
      }
    }
  }

  /** Active Hub ceiling for a limit field, or undefined when none applies. */
  private ceilingFor(f: AgentConfigFieldDef): number | string | undefined {
    const c = this.limitCeilings;
    if (!c) return undefined;
    switch (f.key) {
      case 'config.max_turns':
        return typeof c.max_turns === 'number' && c.max_turns > 0 ? c.max_turns : undefined;
      case 'config.max_model_calls':
        return typeof c.max_model_calls === 'number' && c.max_model_calls > 0
          ? c.max_model_calls
          : undefined;
      case 'config.max_duration':
        return typeof c.max_duration === 'string' && c.max_duration.trim() !== ''
          ? c.max_duration.trim()
          : undefined;
      default:
        return undefined;
    }
  }

  private limitCeilingNote(f: AgentConfigFieldDef) {
    const ceiling = this.ceilingFor(f);
    if (ceiling === undefined) return nothing;
    return html`<span class="ceiling-note" data-testid="limit-ceiling">
      Hub ceiling: ${ceiling}.</span
    >`;
  }

  /** Why the Unlimited control is disabled, wherever that control is shown. */
  private unlimitedUnsupportedNote(f: AgentConfigFieldDef) {
    if (this.ceilingFor(f) !== undefined) return nothing;
    if (!this.unlimitedUnsupported(f)) return nothing;
    return html`<span class="unlimited-note" data-testid="unlimited-unsupported">
      ${UNLIMITED_UNSUPPORTED_REASON}</span
    >`;
  }

  /** Under a held or reincarnate-only field whose disposition cannot be saved yet. */
  private notSaveableNote(st: AgentFieldEditState) {
    if (SAVEABLE_DISPOSITIONS.has(st.disposition)) return nothing;
    return html`<span class="not-saveable" data-testid="not-saveable"
      >Saving this edit is not available yet.</span
    >`;
  }

  /** How an inherited value reads in a control: an option's label, else the value. */
  private displayValue(f: AgentConfigFieldDef, value: string): string {
    const options =
      f.control === 'choice' || f.control === 'top-choice'
        ? f.options
        : f.control === 'telemetry' || f.control === 'auto-expose'
          ? TOGGLE_OPTIONS
          : null;
    const match = options?.find((o) => o.value === value);
    return match ? match.label.split(' — ')[0] : value;
  }

  private placeholderFor(f: AgentConfigFieldDef, key = f.key): string {
    const p = this.placeholders?.[key];
    if (!p) return 'Inherited';
    return p.value
      ? `${this.displayValue(f, p.value)} (${p.source})`
      : `Inherited from ${p.source}`;
  }

  /** Edit mode: the agent stores its own value for f (not only an inherited one). */
  private hasStoredValue(f: AgentConfigFieldDef): boolean {
    return this.storedText(f) !== '' || this.storedUnlimited(f);
  }

  private renderClear(f: AgentConfigFieldDef, off: boolean, d: FieldDraft | undefined) {
    if (this.mode === 'edit' && f.replaceOnlyInEdit) return nothing;
    // Edit mode: Clear reverts a value the agent stores to the inherited
    // one, so a field that only inherits offers it only to drop an edit.
    const nothingToClear =
      this.mode === 'create' || !this.hasStoredValue(f) ? !isTouched(d) : !!d?.cleared;
    return html`<sl-button
      size="small"
      class="clear"
      ?disabled=${off || nothingToClear}
      @click=${() => this.clearField(f)}
      >Clear</sl-button
    >`;
  }

  private renderLabel(f: AgentConfigFieldDef, st: AgentFieldEditState, id: string) {
    return html`<label class="label" for=${id}>
      ${st.disposition === 'locked'
        ? html`<sl-icon name="lock" class="label-lock"></sl-icon>`
        : nothing}
      ${f.label}
      ${this.fieldTouched(f)
        ? html`<span class="edited" data-testid="edited">edited</span>`
        : nothing}
    </label>`;
  }

  private renderField(f: AgentConfigFieldDef): TemplateResult {
    const st = this.fieldState(f);
    const d = this.drafts[f.key];
    const off = this.disabled || !this.fieldSaveable(f);
    const id = `input-${f.key.replace(/[^a-zA-Z0-9]+/g, '-')}`;
    if (this.mode === 'edit' && f.readOnlyInEdit) return this.renderMessageModeReadOnly(f, st);
    let control: TemplateResult;
    switch (f.control) {
      case 'gcp-identity':
        return this.renderGcpIdentity(f, st, off);
      case 'env':
        control = this.renderEnv(off);
        break;
      case 'labels':
        control = this.renderLabels(off);
        break;
      case 'mcp-servers':
        control = this.renderMcpServers(off);
        break;
      case 'fixed':
        control = this.renderFixed(f, id);
        break;
      case 'branch':
        control = this.mode === 'edit' ? this.renderFixed(f, id) : this.renderText(f, off, d, id);
        break;
      case 'timezone':
        control = this.renderTimezone(f, off, d, id);
        break;
      case 'suspend-policy':
        control = this.renderSuspendPolicy(f, off, d, id);
        break;
      case 'avatar':
        control = this.renderAvatar(off, id);
        break;
      case 'resources':
        control = this.renderResources(off, st.disposition === 'held');
        break;
      case 'auto-expose':
        control = this.renderAutoExpose(f, off, id);
        break;
      case 'thinking':
        control = this.renderThinking(f, off, d, id);
        break;
      case 'choice':
      case 'top-choice':
      case 'telemetry':
        control = this.renderChoice(f, off, d, id);
        break;
      case 'model':
        control = this.renderModel(f, off, d, id);
        break;
      default:
        control = this.renderText(f, off, d, id);
    }
    return html`
      <div
        class="field"
        data-key=${f.key}
        data-control=${f.control}
        data-disposition=${st.disposition}
        data-tier=${st.tier}
      >
        ${this.renderLabel(f, st, id)} ${control} ${this.renderOverrideNote(f)}
        ${this.renderStatus(f, st, d)}
      </div>
    `;
  }

  /** A field fixed at creation: its value, read-only. */
  private renderFixed(f: AgentConfigFieldDef, id: string) {
    const value = this.editValues.fixed?.[f.key] ?? '';
    return html`<div class="row">
      <sl-input
        id=${id}
        size="small"
        readonly
        .value=${value}
        placeholder=${f.control === 'branch' ? "The agent's own branch" : 'Not set'}
      ></sl-input>
    </div>`;
  }

  /**
   * The message mode in edit mode: read-only. It changes through its own
   * endpoint, with its own permission, from the Messaging card.
   */
  private renderMessageModeReadOnly(f: AgentConfigFieldDef, st: AgentFieldEditState) {
    const mode = this.editValues.messageMode || 'project';
    const href = this.editValues.detailHref;
    return html`<div
      class="field"
      data-key=${f.key}
      data-disposition=${st.disposition}
      data-tier=${st.tier}
      data-testid="message-mode-readonly"
    >
      <span class="label">${f.label}</span>
      <scion-message-mode-badge mode=${mode} size="medium"></scion-message-mode-badge>
      <div class="status help">
        <span
          >Changed on the Messaging card of the
          ${href
            ? html`<a href=${href} data-testid="message-mode-detail-link">agent's page</a>`
            : "agent's page"}
          (Configuration tab), which takes effect immediately.</span
        >
      </div>
    </div>`;
  }

  /**
   * Timezone: the agent's pin, edited with the shared picker. Clear unpins
   * it, so the zone is resolved at start again.
   */
  private renderTimezone(
    f: AgentConfigFieldDef,
    off: boolean,
    d: FieldDraft | undefined,
    id: string
  ) {
    const text = d ? d.text : this.storedText(f);
    const unpinned = d?.cleared
      ? DEFAULT_UNPINNED_TIMEZONE_PLACEHOLDER
      : unpinnedTimezonePlaceholder(
          this.editValues.resolvedTimezone,
          this.editValues.timezoneSource
        );
    const legacy =
      !d && this.editValues.explicitTimezoneLegacy && text
        ? html`<div class="inherited" data-testid="timezone-legacy">
            Pinned from an earlier TZ setting.
          </div>`
        : nothing;
    return html`<div class="row">
        <scion-timezone-picker
          id=${id}
          label=""
          size=${this.mode === 'edit' ? 'small' : 'medium'}
          .value=${text}
          placeholder=${d?.cleared ? `Unpinned — ${unpinned}` : text ? text : unpinned}
          ?disabled=${off}
          @timezone-change=${(e: CustomEvent<TimezoneChangeDetail>) => {
            const zone = e.detail.timezone;
            if (zone) this.editField(f.key, { typed: true, cleared: false, text: zone }, f);
          }}
        ></scion-timezone-picker>
        ${this.renderClear(f, off || (!d && !this.storedText(f)), d)}
      </div>
      ${legacy}`;
  }

  /**
   * Never suspend toggle: switches between "never" and "auto" (T0 metadata,
   * immediate in any phase).
   */
  private selectAvatarFamily(familyId: string): void {
    const pack = getCompiledAvatarPack(familyId);
    if (!pack || pack.bodyIds.length === 0) return;
    const firstBody = pack.bodies[pack.bodyIds[0]];
    const palette = firstBody.defaultFinish || pack.paletteIds[0] || '';
    const existing = this.mode === 'edit' ? resolveRenderableAvatar(this.editValues.avatar) : null;
    if (
      existing &&
      existing.family === pack.packId &&
      existing.body === firstBody.id &&
      existing.finish === palette
    ) {
      this.avatarDraft = null;
    } else {
      this.avatarDraft = {
        family: pack.packId,
        version: pack.contentVersion,
        body: firstBody.id,
        palette,
      };
    }
    this.emitChange();
  }

  private selectAvatarBody(body: string): void {
    if (!body) {
      this.avatarDraft = null;
      this.emitChange();
      return;
    }
    const existing = this.mode === 'edit' ? resolveRenderableAvatar(this.editValues.avatar) : null;
    const familyId = this.avatarDraft?.family ?? existing?.family ?? 'pocket-bots';
    const pack = getCompiledAvatarPack(familyId);
    if (!pack || !pack.bodies[body]) return;
    const bodyDef = pack.bodies[body];
    const currentPal = this.avatarDraft?.palette ?? existing?.finish ?? '';
    const palette = currentPal && pack.palettes[currentPal] ? currentPal : bodyDef.defaultFinish;
    if (
      existing &&
      existing.family === pack.packId &&
      existing.body === body &&
      existing.finish === palette
    ) {
      this.avatarDraft = null;
    } else {
      this.avatarDraft = {
        family: pack.packId,
        version: pack.contentVersion,
        body,
        palette,
      };
    }
    this.emitChange();
  }

  private selectAvatarFinish(palette: string): void {
    const existing = this.mode === 'edit' ? resolveRenderableAvatar(this.editValues.avatar) : null;
    const familyId = this.avatarDraft?.family ?? existing?.family ?? 'pocket-bots';
    const pack = getCompiledAvatarPack(familyId);
    if (!pack || !pack.palettes[palette]) return;
    const body = this.avatarDraft?.body ?? existing?.body ?? pack.bodyIds[0] ?? 'pip';
    if (
      existing &&
      existing.family === pack.packId &&
      existing.body === body &&
      existing.finish === palette
    ) {
      this.avatarDraft = null;
    } else {
      this.avatarDraft = {
        family: pack.packId,
        version: pack.contentVersion,
        body,
        palette,
      };
    }
    this.emitChange();
  }

  private renderAvatar(off: boolean, id: string): TemplateResult {
    if (!this.unsubscribeAvatarCatalog) {
      this.unsubscribeAvatarCatalog = subscribeAvatarCatalog(() => this.requestUpdate());
      void ensureAvatarCatalogLoaded();
    }
    const branding = getBranding();
    const hubAvatarsOff = !branding?.agentAvatars || branding.agentAvatars === 'off';
    const families = getInstalledFamilyPacks();
    const existing = this.mode === 'edit' ? resolveRenderableAvatar(this.editValues.avatar) : null;
    const activeFamily =
      this.avatarDraft?.family ??
      existing?.family ??
      (branding?.agentAvatars &&
      branding.agentAvatars !== 'off' &&
      branding.agentAvatars !== 'mix' &&
      getCompiledAvatarPack(branding.agentAvatars)
        ? branding.agentAvatars
        : 'pocket-bots');
    const pack = getCompiledAvatarPack(activeFamily) ?? getCompiledAvatarPack('pocket-bots')!;
    const activeBody = this.avatarDraft?.body ?? existing?.body ?? '';
    const activeFinish = this.avatarDraft?.palette ?? existing?.finish ?? '';
    const autoLabel = this.mode === 'edit' && existing ? 'Keep current' : 'Auto (assigned by Hub)';
    const activeBodyDef = activeBody ? pack.bodies[activeBody] : undefined;

    return html`
      <div class="avatar-picker" data-testid="avatar-picker">
        <div
          class="avatar-preview ${activeBody ? 'has-avatar' : ''}"
          title=${activeBodyDef ? activeBodyDef.name : autoLabel}
        >
          ${activeBody && activeFinish
            ? html`<scion-agent-avatar
                family=${pack.packId}
                version=${pack.contentVersion}
                body=${activeBody}
                finish=${activeFinish}
                .manifest=${!this.avatarDraft && existing?.manifest ? existing.manifest : null}
                placement="conversation"
                size="56"
                state="static"
              ></scion-agent-avatar>`
            : html`<sl-icon name="cpu" aria-hidden="true"></sl-icon>`}
        </div>
        <div class="avatar-picker-controls">
          ${families.length > 1
            ? html`
                <sl-select
                  label="Family"
                  size="small"
                  hoist
                  .value=${pack.packId}
                  ?disabled=${off}
                  @sl-change=${(e: Event) =>
                    this.selectAvatarFamily((e.target as HTMLElement & { value: string }).value)}
                >
                  ${families.map(
                    (fam) => html`<sl-option value=${fam.packId}>${fam.displayName}</sl-option>`
                  )}
                </sl-select>
              `
            : nothing}
          <sl-select
            id=${id}
            label="Character"
            size="small"
            hoist
            .value=${activeBody}
            ?disabled=${off}
            @sl-change=${(e: Event) =>
              this.selectAvatarBody((e.target as HTMLElement & { value: string }).value)}
          >
            <sl-option value="">${autoLabel}</sl-option>
            ${pack.bodyIds.map(
              (bodyId) => html`<sl-option value=${bodyId}>${pack.bodies[bodyId].name}</sl-option>`
            )}
          </sl-select>
          <div class="avatar-finish-row" role="group" aria-label="Avatar finish">
            ${pack.paletteIds.map(
              (finishId) => html`
                <button
                  type="button"
                  class="avatar-finish-btn ${activeFinish === finishId ? 'selected' : ''}"
                  aria-pressed=${activeFinish === finishId ? 'true' : 'false'}
                  ?disabled=${off}
                  @click=${() => this.selectAvatarFinish(finishId)}
                >
                  <span
                    class="avatar-finish-dot"
                    style="background:${pack.palettes[finishId].enamel}"
                    aria-hidden="true"
                  ></span>
                  <span>${pack.palettes[finishId].label}</span>
                </button>
              `
            )}
          </div>
          ${hubAvatarsOff
            ? html`<span class="hint" data-testid="avatar-picker-hub-off">
                Hub agent avatars are currently Off in Appearance settings. Selections are saved and
                will appear once avatars are enabled.
              </span>`
            : nothing}
        </div>
      </div>
    `;
  }

  private renderSuspendPolicy(
    f: AgentConfigFieldDef,
    off: boolean,
    d: FieldDraft | undefined,
    id: string
  ) {
    const value = d ? d.text : this.storedText(f);
    const checked = value === 'never';
    return html`<div class="row">
      <sl-checkbox
        id=${id}
        data-testid="suspend-policy-toggle"
        size=${this.mode === 'edit' ? 'small' : 'medium'}
        ?checked=${checked}
        ?disabled=${off}
        @sl-change=${(e: Event) => {
          const next = (e.target as HTMLInputElement).checked ? 'never' : 'auto';
          this.editField(f.key, { typed: true, cleared: false, text: next }, f);
        }}
      >
        Prevent automatic idle/stalled and bulk suspension
      </sl-checkbox>
    </div>`;
  }

  /** A choice that an override setting will replace today is still recorded. */
  private renderOverrideNote(f: AgentConfigFieldDef) {
    const p = this.placeholders?.[f.key];
    if (!p?.override || !this.fieldTouched(f)) return nothing;
    return html`<div class="override-note" data-testid="override-note">
      The ${p.source.split(';')[0]} applies instead of this choice today; the choice is kept and
      applies if that setting is removed.
    </div>`;
  }

  private renderText(f: AgentConfigFieldDef, off: boolean, d: FieldDraft | undefined, id: string) {
    const text = d ? d.text : this.storedText(f);
    const unlimited = d ? d.unlimited : this.storedUnlimited(f);
    const isLimit = f.control === 'limit-count' || f.control === 'limit-duration';
    const ceiling = isLimit ? this.ceilingFor(f) : undefined;
    const hasCeiling = ceiling !== undefined;
    const numericMax =
      f.control === 'limit-count' && typeof ceiling === 'number' ? String(ceiling) : nothing;
    const placeholder = d?.cleared ? `Cleared — ${this.placeholderFor(f)}` : this.placeholderFor(f);
    const onInput = (e: Event) =>
      this.editField(
        f.key,
        { typed: true, cleared: false, text: (e.target as HTMLInputElement).value },
        f
      );
    return html`<div class="row">
      ${f.control === 'textarea'
        ? html`<sl-textarea
            id=${id}
            size="small"
            rows="5"
            resize="auto"
            .value=${text}
            placeholder=${placeholder}
            ?disabled=${off}
            @sl-input=${onInput}
          ></sl-textarea>`
        : html`<sl-input
            id=${id}
            size="small"
            type=${f.control === 'limit-count' && hasCeiling ? 'number' : 'text'}
            max=${numericMax}
            .value=${unlimited ? '' : text}
            placeholder=${unlimited && !hasCeiling ? 'Unlimited' : placeholder}
            inputmode=${f.control === 'limit-count' ? 'numeric' : 'text'}
            ?disabled=${off || (unlimited && !hasCeiling)}
            @sl-input=${onInput}
          ></sl-input>`}
      ${isLimit && !hasCeiling
        ? html`<sl-checkbox
            size="small"
            class="unlimited"
            ?checked=${unlimited}
            ?disabled=${off || this.unlimitedUnsupported(f)}
            @sl-change=${(e: Event) => {
              const checked = (e.target as HTMLInputElement).checked;
              // Unchecking a stored Unlimited, with nothing typed, removes
              // it: the field reverts to its inherited value.
              const removesStored = !checked && this.storedUnlimited(f) && !d?.typed;
              this.editField(f.key, { unlimited: checked, cleared: removesStored }, f);
            }}
            >Unlimited</sl-checkbox
          >`
        : nothing}
      ${this.renderClear(f, off, d)}
    </div>`;
  }

  /**
   * Model: a free-text model ID plus a size-alias picker. The alias picker
   * starts blank and only fills the text, so any pick is a change.
   */
  private renderModel(f: AgentConfigFieldDef, off: boolean, d: FieldDraft | undefined, id: string) {
    const text = d ? d.text : this.storedText(f);
    const placeholder = d?.cleared ? `Cleared — ${this.placeholderFor(f)}` : this.placeholderFor(f);
    const alias = MODEL_ALIASES.some((a) => a.value === text.trim()) ? text.trim() : '';
    return html`<div class="row">
      <sl-input
        id=${id}
        size="small"
        .value=${text}
        placeholder=${placeholder}
        ?disabled=${off}
        @sl-input=${(e: Event) =>
          this.editField(
            f.key,
            { typed: true, cleared: false, text: (e.target as HTMLInputElement).value },
            f
          )}
      ></sl-input>
      <sl-select
        size="small"
        class="alias"
        placeholder="Size alias"
        .value=${alias}
        ?disabled=${off}
        @sl-change=${(e: Event) => {
          const v = (e.target as HTMLElement & { value: string }).value;
          if (v) this.editField(f.key, { typed: true, cleared: false, text: v }, f);
        }}
      >
        ${MODEL_ALIASES.map((a) => html`<sl-option value=${a.value}>${a.label}</sl-option>`)}
      </sl-select>
      ${this.renderClear(f, off, d)}
    </div>`;
  }

  /** A select that starts blank (inherit), with explicit picks only. */
  private renderChoice(
    f: AgentConfigFieldDef,
    off: boolean,
    d: FieldDraft | undefined,
    id: string
  ) {
    if (f.control === 'telemetry' && this.telemetryLockedByHub) {
      return html`<div class="row">
        <sl-select
          id=${id}
          size="small"
          .value=${'true'}
          help-text="Required by hub operator"
          disabled
        >
          <sl-option value="true">Enabled</sl-option>
        </sl-select>
      </div>`;
    }
    const options =
      f.control === 'choice' || f.control === 'top-choice' ? f.options : TOGGLE_OPTIONS;
    const value = d ? (d.cleared ? '' : d.text) : this.storedText(f);
    const placeholder = d?.cleared ? `Cleared — ${this.placeholderFor(f)}` : this.placeholderFor(f);
    return html`<div class="row">
      <sl-select
        id=${id}
        size="small"
        .value=${value}
        placeholder=${placeholder}
        ?disabled=${off}
        @sl-change=${(e: Event) => {
          const v = (e.target as HTMLElement & { value: string }).value;
          if (v) this.editField(f.key, { typed: true, cleared: false, text: v }, f);
        }}
      >
        ${options.map((o) => html`<sl-option value=${o.value}>${o.label}</sl-option>`)}
      </sl-select>
      ${this.renderClear(f, off, d)}
    </div>`;
  }

  /** Thinking level: inherited until Set is checked; Clear unchecks it. */
  private renderThinking(
    f: AgentConfigFieldDef,
    off: boolean,
    d: FieldDraft | undefined,
    id: string
  ) {
    const stored = this.storedText(f);
    const set = d ? !d.cleared && d.typed : stored !== '';
    const inheritedValue = this.placeholders?.[f.key]?.value;
    // While inherited, the slider shows the inherited value when it is
    // known, and is hidden otherwise: it never shows a made-up position.
    const shown = set ? (d?.typed ? d.text : stored) : inheritedValue;
    const value = shown === undefined ? undefined : Number.parseInt(shown, 10);
    const inherited = d?.cleared ? `Cleared — ${this.placeholderFor(f)}` : this.placeholderFor(f);
    return html`<div class="row">
        ${value === undefined
          ? nothing
          : html`<sl-range
              id=${id}
              min="0"
              max="100"
              step="1"
              .value=${value}
              ?disabled=${off || !set}
              @sl-input=${(e: Event) =>
                this.editField(
                  f.key,
                  {
                    typed: true,
                    cleared: false,
                    text: String((e.target as HTMLElement & { value: number }).value),
                  },
                  f
                )}
            ></sl-range>`}
        <span class="range-value">${set ? value : ''}</span>
        <sl-checkbox
          size="small"
          class="set"
          ?checked=${set}
          ?disabled=${off}
          @sl-change=${(e: Event) => {
            if ((e.target as HTMLInputElement).checked) {
              // Start from the inherited value when known, else the middle.
              const start = inheritedValue ?? '50';
              this.editField(f.key, { typed: true, cleared: false, text: start }, f);
            } else {
              this.clearField(f);
            }
          }}
          >Set</sl-checkbox
        >
      </div>
      ${set ? nothing : html`<div class="inherited" data-testid="inherited">${inherited}</div>`}`;
  }

  private renderResources(off: boolean, held: boolean) {
    return html`<div class="grid">
        ${RESOURCE_FIELDS.map((r) => {
          const key = `config.resources.${r.sub}`;
          const text = this.resourceDrafts[r.sub] ?? r.get(this.values?.resources) ?? '';
          const p = this.placeholders?.[key];
          const placeholder = p?.value ? `${p.value} (${p.source})` : `Inherited (${r.example})`;
          return html`<div class="sub" data-sub=${r.sub}>
            <span class="sub-label">${r.label}</span>
            <sl-input
              size="small"
              .value=${text}
              placeholder=${placeholder}
              ?disabled=${off}
              @sl-input=${(e: Event) => {
                this.resourceDrafts = {
                  ...this.resourceDrafts,
                  [r.sub]: (e.target as HTMLInputElement).value,
                };
                this.emitChange();
              }}
            ></sl-input>
          </div>`;
        })}
        ${Object.keys(this.resourceDrafts).length > 0
          ? html`<sl-button
              size="small"
              class=${this.mode === 'edit' ? 'undo' : 'clear'}
              ?disabled=${off}
              @click=${() => {
                this.resourceDrafts = {};
                this.emitChange();
              }}
              >${this.mode === 'edit' ? 'Undo' : 'Clear'}</sl-button
            >`
          : nothing}
      </div>
      ${this.resourcesRemoveStored()
        ? html`<div class="status">
            <span class="clear-note" data-testid="clear-note"
              >${held
                ? 'Removing a value holds the whole resources edit until a reincarnation, including the values a start could apply; a start keeps the previous values.'
                : 'Clearing a resource limit takes effect at the next reincarnation; a plain start keeps the previous value.'}</span
            >
          </div>`
        : nothing}`;
  }

  /**
   * Edit mode: the user emptied a resource value the agent stores, and the
   * hub reports that the agent's broker cannot apply that clear at the next
   * start, so the removal reaches the agent only at its next reincarnation.
   * Emptying every sub-field sends a whole-key clear (resources: null), which
   * needs reincarnation only when clearNeedsReincarnate is true (broker lacks
   * clearedFields); a partial removal (other sub-fields remain set) needs
   * reincarnation when subfieldClearUnsupported is true (broker lacks
   * clearedResourceSubfields).
   */
  private resourcesRemoveStored(): boolean {
    if (this.mode !== 'edit') return false;
    const st = this.editability?.fields['config.resources'];
    if (!st) return false;
    const removedAny = RESOURCE_FIELDS.some((r) => {
      const draft = this.resourceDrafts[r.sub];
      return draft !== undefined && draft.trim() === '' && !!r.get(this.values?.resources);
    });
    if (!removedAny) return false;
    return this.emitResources() === null
      ? st.clearNeedsReincarnate === true
      : st.subfieldClearUnsupported === true;
  }

  private renderAutoExpose(f: AgentConfigFieldDef, off: boolean, id: string) {
    const a = this.autoExpose;
    // What the control shows: the user's edit, else (edit mode) the agent's
    // stored keys. The first edit starts from the stored state.
    const shown = a ?? (this.mode === 'edit' ? this.storedAutoExpose() : null);
    const update = (patch: Partial<AutoExposeDraft>) => {
      this.autoExpose = {
        ...(shown ?? { enabled: '', mode: 'allowlist', list: '', interval: '3s' }),
        ...patch,
      };
      this.emitChange();
    };
    const edit = this.mode === 'edit';
    const eff = edit ? this.autoExposeEffective() : null;
    const placeholder =
      eff && eff.source !== 'explicit'
        ? `${eff.enabled ? 'Enabled' : 'Disabled'} (${AUTO_EXPOSE_SOURCE_LABELS[eff.source]})`
        : this.placeholderFor(f);
    return html`<div class="row">
        <sl-select
          id=${id}
          size="small"
          .value=${shown?.enabled ?? ''}
          placeholder=${placeholder}
          ?disabled=${off}
          @sl-change=${(e: Event) => {
            const v = (e.target as HTMLElement & { value: string })
              .value as AutoExposeDraft['enabled'];
            if (v) update({ enabled: v });
          }}
        >
          ${TOGGLE_OPTIONS.map((o) => html`<sl-option value=${o.value}>${o.label}</sl-option>`)}
        </sl-select>
        <sl-button
          size="small"
          class=${edit ? 'undo' : 'clear'}
          ?disabled=${off || !a}
          @click=${() => {
            this.autoExpose = null;
            this.emitChange();
          }}
          >${edit ? 'Undo' : 'Clear'}</sl-button
        >
      </div>
      ${eff
        ? html`<div class="inherited" data-testid="auto-expose-source">
            Source:
            ${a ? 'explicit (unsaved)' : AUTO_EXPOSE_SOURCE_LABELS[eff.source]}${eff.source ===
              'explicit' || a
              ? nothing
              : '. Pick a value to set it on this agent.'}
          </div>`
        : nothing}
      ${shown?.enabled === 'true'
        ? html`<div class="grid auto-expose-sub">
            <div class="sub">
              <span class="sub-label">Port filter mode</span>
              <sl-select
                size="small"
                class="ae-mode"
                .value=${shown.mode}
                ?disabled=${off}
                @sl-change=${(e: Event) =>
                  update({ mode: (e.target as HTMLElement & { value: string }).value })}
              >
                <sl-option value="allowlist">Allowlist</sl-option>
                <sl-option value="denylist">Denylist</sl-option>
              </sl-select>
            </div>
            <div class="sub">
              <span class="sub-label">Port filter list</span>
              <sl-input
                size="small"
                class="ae-list"
                placeholder="e.g. 3000,5173,8080"
                .value=${shown.list}
                ?disabled=${off}
                @sl-input=${(e: Event) => update({ list: (e.target as HTMLInputElement).value })}
              ></sl-input>
            </div>
            <div class="sub">
              <span class="sub-label">Scan interval</span>
              <sl-input
                size="small"
                class="ae-interval"
                placeholder="3s"
                .value=${shown.interval}
                ?disabled=${off}
                @sl-input=${(e: Event) =>
                  update({ interval: (e.target as HTMLInputElement).value })}
              ></sl-input>
            </div>
          </div>`
        : nothing}`;
  }

  /**
   * The env editor. It has no disabled state, so a field that cannot be
   * saved shows its rows read-only instead; a locked field is never emitted.
   * Edit mode starts from the agent's env (without the auto-expose keys and
   * TZ, which other fields own).
   */
  private renderEnv(off: boolean) {
    const entries = this.envEntries ?? this.storedEnvEntries();
    if (this.mode === 'edit' && this.editValues.envVisible === false) {
      // The hub withheld the env: say so, and claim nothing about it.
      return html`<div class="inherited" data-testid="env-hidden">
        The environment is hidden from you.
      </div>`;
    }
    if (off && this.mode === 'edit') {
      return html`<div class="env-readonly" data-testid="env-readonly">
        ${entries.length === 0
          ? html`<span class="inherited">No environment variables.</span>`
          : entries.map((e) => html`<div><code>${e.key}</code>=${e.value}</div>`)}
      </div>`;
    }
    return html`${this.mode === 'edit'
        ? html`<div class="hint">TZ is not set here: the Timezone field pins the timezone.</div>
            <div class="hint" data-testid="env-merge-note">
              Only added, changed, or removed variables are sent. Values this page cannot show you,
              such as GITHUB_TOKEN, are kept.
            </div>`
        : nothing}
      <scion-env-editor
        .entries=${entries}
        .requiredKeys=${this.requiredEnvKeys()}
        @env-change=${(e: CustomEvent<{ entries: EnvEntry[] }>) => {
          this.envEntries = e.detail.entries;
          this.emitChange();
        }}
      ></scion-env-editor>`;
  }

  private renderMcpServers(off: boolean) {
    const servers = this.mcpServersDraft ?? this.values.mcp_servers ?? {};
    const envVisible = this.mode === 'edit' ? this.editValues.envVisible !== false : true;
    return html`<scion-mcp-servers-editor
      .servers=${servers}
      ?disabled=${this.disabled}
      ?readOnly=${off}
      .envVisible=${envVisible}
      .mcpCapabilities=${this.harnessCapabilities?.mcp ?? null}
      @mcp-servers-change=${(e: CustomEvent<MCPServersChangeDetail>) => {
        this.mcpServersDraft = e.detail.servers;
        this.mcpServersErrors = e.detail.errors;
        this.emitChange();
      }}
    ></scion-mcp-servers-editor>`;
  }

  private renderLabels(off: boolean) {
    const entries = this.labelEntries ?? this.storedLabelEntries();
    const set = (next: Array<{ key: string; value: string }>) => {
      this.labelEntries = next;
      this.emitChange();
    };
    return html`<div class="labels">
      ${entries.map(
        (entry, i) => html`
          <div class="label-row">
            <sl-input
              size="small"
              placeholder="key"
              class="label-key"
              .value=${entry.key}
              ?disabled=${off}
              @sl-input=${(e: Event) => {
                const next = [...entries];
                next[i] = { ...next[i], key: (e.target as HTMLInputElement).value };
                set(next);
              }}
            ></sl-input>
            <sl-input
              size="small"
              placeholder="value"
              class="label-value"
              .value=${entry.value}
              ?disabled=${off}
              @sl-input=${(e: Event) => {
                const next = [...entries];
                next[i] = { ...next[i], value: (e.target as HTMLInputElement).value };
                set(next);
              }}
            ></sl-input>
            <sl-icon-button
              name="x-lg"
              label="Remove"
              ?disabled=${off}
              @click=${() => set(entries.filter((_, idx) => idx !== i))}
            ></sl-icon-button>
          </div>
        `
      )}
      ${entries.length < 16
        ? html`<sl-button
            size="small"
            variant="text"
            class="add-label"
            ?disabled=${off}
            @click=${() => set([...entries, { key: '', value: '' }])}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add label
          </sl-button>`
        : nothing}
    </div>`;
  }

  /**
   * GCP identity: blank with the "No mode chosen" hint until the user picks
   * (unless an applied project default is the outcome); any pick, including
   * Block, is a choice. The rules live in GcpIdentityState.
   */
  private renderGcpIdentity(
    f: AgentConfigFieldDef,
    st: AgentFieldEditState,
    off: boolean
  ): TemplateResult {
    const g = this.gcpIdentity!;
    void this.gcpVersion;
    const placeholder =
      this.mode === 'create' && this.placeholders?.[f.key]
        ? this.placeholderFor(f)
        : 'Choose an identity...';
    return html`
      <div
        class="field form-field"
        data-key=${f.key}
        data-disposition=${st.disposition}
        data-tier=${st.tier}
      >
        ${this.renderLabel(f, st, 'input-gcp_identity')}
        <sl-select
          id="input-gcp_identity"
          size=${this.mode === 'edit' ? 'small' : 'medium'}
          placeholder=${placeholder}
          .value=${g.pickerBlank ? '' : g.gcpMetadataMode}
          ?disabled=${off}
          @sl-change=${(e: Event) => {
            const v = (e.target as HTMLElement & { value: string }).value as GcpMetadataMode;
            if (v) g.pickMode(v);
            this.emitChange();
          }}
        >
          <sl-option value="block">Block</sl-option>
          ${g.gcpServiceAccounts.length > 0
            ? html`<sl-option value="assign">Assign Service Account</sl-option>`
            : ''}
          <sl-option value="passthrough">Passthrough</sl-option>
        </sl-select>
        <div class="hint">${g.hint}</div>
        ${this.mode === 'edit' ? this.renderStatus(f, st, undefined) : nothing}
      </div>
      ${g.gcpMetadataMode === 'assign' && !g.noIdentityModeChosen
        ? html`
            <div class="field form-field" data-key="gcp_identity.service_account">
              <label class="label">Service Account</label>
              ${g.verifiedGCPServiceAccounts.length > 0
                ? html`
                    <sl-select
                      placeholder="Select a service account..."
                      size=${this.mode === 'edit' ? 'small' : 'medium'}
                      .value=${g.gcpServiceAccountId}
                      ?disabled=${off}
                      @sl-change=${(e: Event) => {
                        g.pickServiceAccount((e.target as HTMLElement & { value: string }).value);
                        this.emitChange();
                      }}
                    >
                      ${g.pickerServiceAccounts.map((sa) => renderServiceAccountOption(sa))}
                      ${renderAssignStatusHelp(g.selectedAssignStatus)}
                    </sl-select>
                  `
                : html`
                    <div class="hint">
                      No verified service accounts available. Register and verify service accounts
                      in project settings.
                    </div>
                  `}
            </div>
          `
        : nothing}
    `;
  }

  private updateSecretRow(index: number, patch: Partial<AgentSecretDraftRow>): void {
    this.secretRows = this.secretRows.map((row, i) => (i === index ? { ...row, ...patch } : row));
    this.emitChange();
  }

  private addSecretRow(): void {
    if (this.secretRows.length >= MAX_CREATE_AGENT_SECRETS) return;
    this.secretRows = [...this.secretRows, emptyAgentSecretRow()];
    this.emitChange();
  }

  private removeSecretRow(index: number): void {
    this.secretRows = this.secretRows.filter((_, i) => i !== index);
    this.emitChange();
  }

  private renderCreateSecretsTab(): TemplateResult {
    const activeCount = this.secretRows.filter((r) => !isAgentSecretRowEmpty(r)).length;
    return html`
      <div class="secrets-editor" data-testid="create-secrets-editor">
        <div class="hint secrets-intro">
          Encrypted secrets stored only for this agent. Values are write-only, go directly to the
          secret backend at creation, and are never saved in drafts or the agent's environment
          config. For secrets shared across agents, use
          <a href="/profile/secrets" data-testid="profile-secrets-link">Profile Secrets</a>.
        </div>

        ${repeat(
          this.secretRows,
          (row) => row.id,
          (row, i) => html`
            <div class="secret-row" data-testid="secret-row" data-index=${i}>
              <div class="secret-row-top">
                <sl-input
                  size="small"
                  label=${row.type === 'file' ? 'Name' : 'Key'}
                  data-field="key"
                  placeholder=${row.type === 'file' ? 'e.g. ssh_deploy_key' : 'e.g. GITHUB_TOKEN'}
                  .value=${row.key}
                  ?disabled=${this.disabled}
                  @sl-input=${(e: Event) =>
                    this.updateSecretRow(i, {
                      key: (e.target as HTMLElement & { value: string }).value,
                    })}
                ></sl-input>

                <sl-select
                  size="small"
                  data-field="type"
                  .value=${row.type}
                  ?disabled=${this.disabled}
                  @sl-change=${(e: Event) => {
                    const nextType = (e.target as HTMLElement & { value: string })
                      .value as SecretType;
                    this.updateSecretRow(i, {
                      type: nextType,
                      ...(nextType !== 'file' ? { target: '' } : {}),
                      injectionMode: nextType === 'on_demand' ? 'as_needed' : 'always',
                    });
                  }}
                >
                  <span slot="label" class="type-label-with-help">
                    Type
                    <sl-tooltip hoist data-testid="secret-type-tooltip">
                      <div slot="content" class="secret-type-tooltip">
                        <div><strong>Environment:</strong> injected as an env var at start.</div>
                        <div><strong>File:</strong> written to the target path at start.</div>
                        <div>
                          <strong>On demand:</strong> never placed in the container — the agent
                          reads it with <code>scion secret get --value KEY</code> and sees it in
                          <code>scion secret list</code>.
                        </div>
                      </div>
                      <sl-icon
                        name="info-circle"
                        class="type-help-icon"
                        tabindex="0"
                        aria-label="Secret type help"
                      ></sl-icon>
                    </sl-tooltip>
                  </span>
                  <sl-option value="environment">Environment</sl-option>
                  <sl-option value="file">File</sl-option>
                  <sl-option value="on_demand">On demand</sl-option>
                </sl-select>

                <sl-icon-button
                  class="secret-remove-btn"
                  name="trash"
                  label="Remove secret"
                  data-action="remove"
                  ?disabled=${this.disabled}
                  @click=${() => this.removeSecretRow(i)}
                ></sl-icon-button>
              </div>

              <div class="secret-row-value">
                <scion-secret-value-field
                  data-field="value"
                  .label=${'Value'}
                  .secretKey=${row.key}
                  .rowId=${row.id}
                  .allowFileLoad=${row.type === 'file'}
                  .disabled=${this.disabled}
                  .showError=${true}
                  @secret-value-change=${(e: CustomEvent<SecretValueChangeDetail>) =>
                    this.updateSecretRow(i, { value: e.detail.value })}
                ></scion-secret-value-field>
              </div>

              ${row.type === 'file'
                ? html`
                    <div class="secret-row-target">
                      <sl-input
                        size="small"
                        label="Target path (required)"
                        data-field="target"
                        placeholder="e.g. ~/.ssh/id_ed25519 or /etc/app/key.pem"
                        .value=${row.target}
                        ?disabled=${this.disabled}
                        @sl-input=${(e: Event) =>
                          this.updateSecretRow(i, {
                            target: (e.target as HTMLElement & { value: string }).value,
                          })}
                      ></sl-input>
                    </div>
                  `
                : nothing}
            </div>
          `
        )}

        <div class="secrets-footer">
          <sl-button
            size="small"
            variant="default"
            data-testid="add-secret-row"
            ?disabled=${this.disabled || this.secretRows.length >= MAX_CREATE_AGENT_SECRETS}
            @click=${() => this.addSecretRow()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add Secret
          </sl-button>
          ${activeCount > 0
            ? html`<span class="hint" data-testid="secrets-count"
                >${activeCount} / ${MAX_CREATE_AGENT_SECRETS} secrets</span
              >`
            : nothing}
        </div>
      </div>
    `;
  }

  private renderCreateSkillsTab(): TemplateResult {
    const off = this.disabled;
    const set = (next: Array<{ uri: string; error?: string | undefined }>) => {
      this.skillRows = next;
      this.emitChange();
    };
    return html`
      <div class="skills-tab" data-testid="skills-tab">
        <p class="hint skills-help">
          Skills added here are appended to the template's skills. Supported formats:
          <code>skill://</code>, bare skill names, <code>gh://</code>, GitHub URLs, and
          <code>gcp-skill://</code>.
        </p>
        ${this.skillRows.map(
          (row, i) => html`
            <div class="skill-row-group" data-testid="skill-row">
              <div class="skill-row">
                <sl-input
                  size="small"
                  label="Skill URI"
                  placeholder="skill://my-skill or gh://org/repo/path@ref"
                  .value=${row.uri}
                  ?disabled=${off}
                  @sl-input=${(e: Event) => {
                    const next = [...this.skillRows];
                    const uri = (e.target as HTMLInputElement).value;
                    next[i] = {
                      uri,
                      error: row.error
                        ? (validateAgentSkillURIClient(uri) ?? undefined)
                        : undefined,
                    };
                    set(next);
                  }}
                  @sl-blur=${() => {
                    const err = validateAgentSkillURIClient(row.uri);
                    if ((row.error ?? undefined) !== (err ?? undefined)) {
                      const next = [...this.skillRows];
                      next[i] = { ...row, error: err ?? undefined };
                      this.skillRows = next;
                    }
                  }}
                ></sl-input>
                <sl-icon-button
                  name="x-lg"
                  label="Remove skill"
                  ?disabled=${off}
                  @click=${() => set(this.skillRows.filter((_, idx) => idx !== i))}
                ></sl-icon-button>
              </div>
              ${row.error
                ? html`<div class="skill-row-error" data-testid="skill-row-error">
                    ${row.error}
                  </div>`
                : nothing}
            </div>
          `
        )}
        <sl-button
          size="small"
          variant="text"
          class="add-skill"
          data-testid="add-skill-btn"
          ?disabled=${off}
          @click=${() => set([...this.skillRows, { uri: '' }])}
        >
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Add skill
        </sl-button>
      </div>
    `;
  }

  override render() {
    if (this.mode === 'create') {
      const groups = this.createTabs.map((t) => ({
        ...t,
        fields: this.fields.filter((f) => f.tab === t.id),
      }));
      return html`
        <sl-tab-group>
          ${groups.map(
            (g, i) =>
              html`<sl-tab slot="nav" panel=${g.id} ?active=${i === 0} data-testid="tab-${g.id}"
                >${g.label}</sl-tab
              >`
          )}
          ${groups.map(
            (g) => html`
              <sl-tab-panel name=${g.id}>
                <section class="group" data-tab=${g.id}>
                  ${g.id === 'skills'
                    ? this.renderCreateSkillsTab()
                    : g.id === 'secrets'
                      ? this.renderCreateSecretsTab()
                      : g.fields.map((f) => this.renderField(f))}
                </section>
              </sl-tab-panel>
            `
          )}
        </sl-tab-group>
      `;
    }
    const tier = this.grouping === 'tier';
    // Edit mode: each section is a card, as on the agent and project
    // settings pages, with its fields on a responsive grid (.fields).
    return html`
      ${this.showTierSummary ? this.renderSummary() : nothing}
      ${this.sections.map(
        (g) => html`
          <section
            class="group card"
            data-grouping=${this.grouping}
            data-section=${g.id}
            data-tab=${tier ? nothing : g.id}
          >
            <h3>${g.title}</h3>
            <div class="fields">
              ${tier && g.id === 'reincarnate'
                ? this.renderReincarnateSection(g.fields)
                : g.fields.map((f) => this.renderField(f))}
            </div>
          </section>
        `
      )}
    `;
  }

  /** The Needs reincarnation section: the identity fields under their own sub-heading. */
  private renderReincarnateSection(fields: ReadonlyArray<AgentConfigFieldDef>) {
    const identity = fields.filter((f) => this.fieldState(f).tier === 'T3');
    const rest = fields.filter((f) => this.fieldState(f).tier !== 'T3');
    return html`${rest.map((f) => this.renderField(f))}
    ${identity.length > 0
      ? html`<h4 class="subhead" data-testid="identity-subhead">Changes identity</h4>
          ${identity.map((f) => this.renderField(f))}`
      : nothing}`;
  }

  static override styles = [
    autoResizeTextareaStyles,
    css`
      ${assignStatusStyles}
      :host {
        display: block;
      }
      sl-tab-group {
        --indicator-color: var(--scion-primary, #3b82f6);
      }
      sl-tab::part(base) {
        padding-inline: var(--sl-spacing-x-small, 0.5rem);
      }
      sl-tab-group::part(body) {
        padding-top: 1.25rem;
      }
      .summary {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
        margin-bottom: 1rem;
      }
      .chip {
        font-size: var(--sl-font-size-small);
        padding: 0.125rem 0.625rem;
        border-radius: var(--sl-border-radius-pill);
        border: 1px solid var(--sl-color-neutral-300);
        background: var(--sl-color-neutral-50);
      }
      .chip-now,
      .chip-immediate {
        border-color: var(--sl-color-success-300);
        background: var(--sl-color-success-50);
      }
      .chip-held,
      .chip-reincarnate {
        border-color: var(--sl-color-warning-300);
        background: var(--sl-color-warning-50);
      }
      .group {
        margin-bottom: 1.25rem;
      }
      .group h3 {
        font-size: var(--sl-font-size-medium);
        margin: 0 0 0.75rem;
        display: flex;
        align-items: center;
        gap: 0.375rem;
      }
      .field {
        margin-bottom: 1rem;
      }
      .label {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        font-weight: var(--sl-font-weight-semibold);
        margin-bottom: 0.25rem;
      }
      .edited {
        font-size: var(--sl-font-size-x-small);
        font-weight: normal;
        color: var(--sl-color-primary-600);
      }
      .row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }
      .row sl-input,
      .row sl-select:not(.alias),
      .row sl-textarea,
      .row sl-range {
        flex: 1 1 auto;
        max-width: 28rem;
      }
      .row sl-select.alias {
        width: 9rem;
      }
      .range-value {
        min-width: 2rem;
        text-align: right;
        font-variant-numeric: tabular-nums;
      }
      .grid {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.5rem 1rem;
        max-width: 36rem;
      }
      .sub {
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }
      .sub-label {
        font-size: var(--sl-font-size-small);
        color: var(--sl-color-neutral-700);
      }
      .auto-expose-sub {
        margin-top: 0.5rem;
      }
      .label-row {
        display: flex;
        gap: 0.5rem;
        margin-bottom: 0.5rem;
        align-items: center;
      }
      .label-row sl-input {
        flex: 1;
      }
      .skills-help {
        margin: 0 0 0.75rem;
      }
      .skill-row-group {
        margin-bottom: 0.75rem;
      }
      .skill-row {
        display: flex;
        gap: 0.5rem;
        align-items: flex-end;
      }
      .skill-row sl-input {
        flex: 1;
      }
      .skill-row-error {
        margin-top: 0.25rem;
        font-size: var(--sl-font-size-small);
        color: var(--sl-color-danger-600);
      }
      .status,
      .hint,
      .inherited,
      .override-note {
        margin-top: 0.25rem;
        font-size: var(--sl-font-size-small);
        color: var(--sl-color-neutral-600);
      }
      .status {
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }
      .status.locked {
        flex-direction: row;
        align-items: center;
        gap: 0.375rem;
      }
      .clear-note,
      .unlimited-note,
      .override-note,
      .not-saveable {
        color: var(--sl-color-warning-700, #b45309);
      }
      .subhead {
        font-size: var(--sl-font-size-small);
        font-weight: var(--sl-font-weight-semibold);
        color: var(--sl-color-neutral-700);
        margin: 0.5rem 0 0.75rem;
      }
      .env-readonly {
        font-size: var(--sl-font-size-small);
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }
      scion-timezone-picker {
        flex: 1 1 auto;
        max-width: 28rem;
      }
      .secrets-editor {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }
      .secrets-intro {
        margin-top: 0;
      }
      .secret-row {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        padding: 0.75rem;
        border: 1px solid var(--scion-border, var(--sl-color-neutral-200));
        border-radius: var(--scion-radius, var(--sl-border-radius-medium));
        background: var(--scion-bg-subtle, var(--sl-color-neutral-50));
      }
      .secret-row-top {
        display: grid;
        grid-template-columns: 1fr 9.5rem auto;
        gap: 0.5rem;
        align-items: end;
      }
      .type-label-with-help {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
      }
      .type-help-icon {
        font-size: 0.875rem;
        color: var(--scion-text-muted);
        cursor: help;
        vertical-align: middle;
      }
      .secret-type-tooltip {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        text-align: left;
        max-width: 24rem;
        line-height: 1.4;
      }
      .secret-type-tooltip code {
        font-family: var(--scion-font-mono);
        font-size: 0.9em;
      }
      .secret-row-value {
        display: flex;
        align-items: flex-start;
      }
      .secret-row-value scion-secret-value-field {
        flex: 1 1 auto;
        min-width: 0;
      }
      .secret-remove-btn {
        flex-shrink: 0;
      }
      .secrets-footer {
        display: flex;
        align-items: center;
        gap: 0.75rem;
      }

      /* ---- Edit mode: card sections, as on the agent and project settings pages ---- */
      .group.card {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        padding: 1.5rem;
        margin-bottom: 1.5rem;
      }
      .group.card h3 {
        font-size: 1.125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 1.25rem;
        padding-bottom: 0.75rem;
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }
      /* Short fields pair up on wide screens; long ones take the full row;
       narrow screens get one column. Each column's minimum is half the row
       less 1.5rem: with the 2rem gap, three columns can never fit, and the
       0.5rem left over keeps two columns from dropping to one when the
       width rounds by a subpixel (fractional widths, 125%/150% scaling). */
      .group.card .fields {
        display: grid;
        grid-template-columns: repeat(
          auto-fit,
          minmax(max(min(100%, 22rem), calc(50% - 1.5rem)), 1fr)
        );
        gap: 1.25rem 2rem;
        align-items: start;
      }
      .group.card .field {
        margin-bottom: 0;
        min-width: 0;
      }
      .group.card .field[data-control='textarea'],
      .group.card .field[data-control='env'],
      .group.card .field[data-control='labels'],
      .group.card .field[data-control='resources'],
      .group.card .field[data-control='suspend-policy'],
      .group.card .field[data-key^='gcp_identity'],
      .group.card .subhead {
        grid-column: 1 / -1;
      }
      .group.card .subhead {
        margin: 0.25rem 0 0;
      }
      .group.card .label {
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
      }
      .group.card .row sl-input,
      .group.card .row sl-select:not(.alias),
      .group.card .row sl-textarea,
      .group.card .row sl-range,
      .group.card scion-timezone-picker {
        max-width: none;
      }
      .group.card .field[data-control='textarea'] .row {
        align-items: flex-start;
      }
      .group.card .grid {
        max-width: none;
      }
      .group.card .status,
      .group.card .hint,
      .group.card .inherited,
      .group.card .sub-label,
      .group.card .env-readonly {
        color: var(--scion-text-muted, #64748b);
      }

      .avatar-picker {
        display: flex;
        align-items: flex-start;
        gap: 0.875rem;
        flex-wrap: wrap;
      }

      .avatar-preview {
        width: 64px;
        height: 64px;
        display: flex;
        align-items: center;
        justify-content: center;
        border: 1px dashed var(--scion-border, #cbd5e1);
        border-radius: var(--scion-radius, 6px);
        background: var(--scion-bg-subtle, #f8fafc);
        color: var(--scion-text-muted, #64748b);
        flex-shrink: 0;
      }

      .avatar-preview.has-avatar {
        border-style: solid;
      }

      .avatar-preview sl-icon {
        font-size: 1.5rem;
      }

      .avatar-picker-controls {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        flex: 1 1 14rem;
        min-width: 0;
      }

      .avatar-finish-row {
        display: flex;
        flex-wrap: wrap;
        gap: 0.375rem;
      }

      .avatar-finish-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.25rem 0.5rem;
        border: 1px solid var(--scion-border, #cbd5e1);
        border-radius: var(--scion-radius-sm, 4px);
        background: var(--scion-surface, #ffffff);
        color: var(--scion-text, #1e293b);
        font-size: 0.8125rem;
        font-family: inherit;
        cursor: pointer;
        transition:
          border-color 0.15s ease,
          background 0.15s ease;
      }

      .avatar-finish-btn:hover:not(:disabled) {
        background: var(--scion-bg-subtle, #f1f5f9);
      }

      .avatar-finish-btn.selected {
        border-color: var(--scion-primary, #3b82f6);
        background: var(--scion-primary-tint, #eff6ff);
        font-weight: 600;
      }

      .avatar-finish-btn:focus-visible {
        outline: 2px solid var(--scion-primary, #3b82f6);
        outline-offset: 1px;
      }

      .avatar-finish-btn:disabled {
        opacity: 0.5;
        cursor: not-allowed;
      }

      .avatar-finish-dot {
        width: 0.625rem;
        height: 0.625rem;
        border-radius: 50%;
        flex-shrink: 0;
      }
    `,
  ];
}

/** The value of a touched count limit: null clears, 0 is Unlimited. */
function emitCount(d: FieldDraft): number | null {
  if (d.cleared) return null;
  if (d.unlimited) return 0;
  const text = d.text.trim();
  return text === '' ? null : Number.parseInt(text, 10);
}

/**
 * The value of a touched string field: null clears. Unlimited on a duration
 * is "0", which the hub parses as no limit (a JSON number would not decode
 * into the string field).
 */
function emitString(control: AgentConfigControl, d: FieldDraft): string | null {
  if (d.cleared) return null;
  if (d.unlimited && control === 'limit-duration') return '0';
  const text = control === 'textarea' ? d.text : d.text.trim();
  return text.trim() === '' ? null : text;
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-config-form': ScionAgentConfigForm;
  }
}
