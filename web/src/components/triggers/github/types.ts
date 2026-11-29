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
 * GitHub trigger preset types and pure authoring/serialization helpers (M5.1).
 */

import {
  getTriggerActions,
  type TriggerActionSpec,
  type TriggerDefinition,
  type TriggerMatchRuleSpec,
} from '../types.js';
import { canonicalDeepEqual } from '../trigger-list.js';
import { GITHUB_COMMAND_PRESET_ID, GITHUB_SOURCE_KIND } from './constants.js';

export { GITHUB_COMMAND_PRESET_ID, GITHUB_SOURCE_KIND };

export const AUTHOR_ASSOCIATIONS = [
  'OWNER',
  'MEMBER',
  'COLLABORATOR',
  'CONTRIBUTOR',
  'FIRST_TIME_CONTRIBUTOR',
  'FIRST_TIMER',
  'MANNEQUIN',
  'NONE',
] as const;

export const DEFAULT_ALLOWED_ASSOCIATIONS: readonly string[] = ['OWNER', 'MEMBER', 'COLLABORATOR'];

const TRUSTED_ASSOCIATIONS = new Set<string>(DEFAULT_ALLOWED_ASSOCIATIONS);

export type CommandOnTarget = 'pull_request' | 'issue' | 'any';

export interface GitHubCommandFormFields {
  command: string;
  on: CommandOnTarget;
  allowed_associations: string[];
  allow_bots: boolean;
  include_review_comments: boolean;
  include_forks: boolean;
  include_body: boolean;
}

export function createDefaultCommandFields(): GitHubCommandFormFields {
  return {
    command: '',
    on: 'pull_request',
    allowed_associations: [...DEFAULT_ALLOWED_ASSOCIATIONS],
    allow_bots: false,
    include_review_comments: true,
    include_forks: false,
    include_body: false,
  };
}

export interface TriggerPresetFieldSchema {
  name: string;
  type: string;
  enum?: string[];
  default?: unknown;
  required: boolean;
  help: string;
}

export interface TriggerPresetSchema {
  id: string;
  source: string;
  version: number;
  title: string;
  description: string;
  fields: TriggerPresetFieldSchema[];
  action_kinds: string[];
}

export interface CompiledTriggerMatch {
  types: string[];
  rules: TriggerMatchRuleSpec[];
}

export interface CompiledTriggerSubject {
  mode: string;
  coalesce_window?: string;
  expr?: string;
}

export interface CompiledTriggerForm {
  preset: string;
  version: number;
  fields: Record<string, unknown>;
}

export interface SuggestedTriggerAckComment {
  body: string;
}

export interface SuggestedTriggerAction {
  type: string;
  agentName?: string;
  template: string;
  task: string;
  branch?: string;
  labels?: Record<string, string>;
  ephemeral: boolean;
  githubToken: string;
  reuseMessage?: string;
  ackComment?: SuggestedTriggerAckComment;
  untrustedVars: string[];
}

export interface CompiledTriggerPreset {
  match: CompiledTriggerMatch;
  subject: CompiledTriggerSubject;
  form: CompiledTriggerForm;
  suggested_action?: SuggestedTriggerAction;
  suggested_actions?: SuggestedTriggerAction[];
}

export interface PresetFieldCompileError {
  field: string;
  code?: string;
  message: string;
}

/**
 * Extracts per-field validation errors from a Hub 400 preset-compile error body.
 */
export function parsePresetCompileFieldErrors(body: unknown): Record<string, string> {
  const out: Record<string, string> = {};
  if (!body || typeof body !== 'object') return out;
  const errObj = (body as { error?: { details?: Record<string, unknown> } }).error;
  const rawFields = errObj?.details?.['fields'];
  if (!Array.isArray(rawFields)) return out;
  for (const item of rawFields) {
    if (!item || typeof item !== 'object') continue;
    const rec = item as Record<string, unknown>;
    const field = typeof rec['field'] === 'string' ? rec['field'] : '';
    const msg = typeof rec['message'] === 'string' ? rec['message'] : '';
    if (field && msg) {
      out[field] = out[field] ? `${out[field]}; ${msg}` : msg;
    }
  }
  return out;
}

/**
 * Parses `trigger.match.form` when it is a `github.command` preset form.
 */
export function parseGitHubCommandForm(
  form: unknown
): { preset: string; version: number; fields: GitHubCommandFormFields } | null {
  if (!form || typeof form !== 'object') return null;
  const rec = form as Record<string, unknown>;
  if (rec['preset'] !== GITHUB_COMMAND_PRESET_ID) return null;
  const version = typeof rec['version'] === 'number' ? rec['version'] : 1;
  const rawFields =
    rec['fields'] && typeof rec['fields'] === 'object'
      ? (rec['fields'] as Record<string, unknown>)
      : {};

  const onRaw = rawFields['on'];
  const on: CommandOnTarget =
    onRaw === 'issue' || onRaw === 'any' || onRaw === 'pull_request' ? onRaw : 'pull_request';

  const assocRaw = rawFields['allowed_associations'];
  const allowed_associations = Array.isArray(assocRaw)
    ? assocRaw.filter((v): v is string => typeof v === 'string')
    : [...DEFAULT_ALLOWED_ASSOCIATIONS];

  return {
    preset: GITHUB_COMMAND_PRESET_ID,
    version,
    fields: {
      command: typeof rawFields['command'] === 'string' ? rawFields['command'] : '',
      on,
      allowed_associations,
      allow_bots: Boolean(rawFields['allow_bots']),
      include_review_comments:
        typeof rawFields['include_review_comments'] === 'boolean'
          ? rawFields['include_review_comments']
          : true,
      include_forks: Boolean(rawFields['include_forks']),
      include_body: Boolean(rawFields['include_body']),
    },
  };
}

/**
 * Returns true if the trigger is a `github` trigger authored from the `github.command` preset.
 */
export function isGitHubCommandTrigger(tr: TriggerDefinition): boolean {
  if (tr.source?.kind !== GITHUB_SOURCE_KIND) return false;
  return parseGitHubCommandForm(tr.match?.form) !== null;
}

/**
 * Checks whether a trigger action has an acknowledgement comment configured.
 */
export function triggerHasAckComment(tr: TriggerDefinition): boolean {
  const actions = getTriggerActions(tr);
  return actions.some((a) => {
    const rec = a as unknown as Record<string, unknown>;
    const ack = rec['ackComment'];
    return Boolean(
      ack &&
      typeof ack === 'object' &&
      typeof (ack as Record<string, unknown>)['body'] === 'string' &&
      ((ack as Record<string, unknown>)['body'] as string).trim() !== ''
    );
  });
}

/**
 * Computes eligibility-widening warnings matching `cmd/trigger_preset.go`'s
 * `triggerPresetWideningReasons`:
 * - `allowed_associations` includes any value beyond OWNER, MEMBER, COLLABORATOR
 * - `include_forks` is true with a `dispatch_agent` action
 * - `allow_bots` is true with a `dispatch_agent` action
 */
export function computeWideningReasons(
  fields: Pick<GitHubCommandFormFields, 'allowed_associations' | 'include_forks' | 'allow_bots'>,
  actions: readonly TriggerActionSpec[]
): string[] {
  const reasons: string[] = [];
  const extra: string[] = [];
  const seen = new Set<string>();
  for (const raw of fields.allowed_associations) {
    const norm = raw.trim().toUpperCase();
    if (!norm || TRUSTED_ASSOCIATIONS.has(norm) || seen.has(norm)) continue;
    seen.add(norm);
    extra.push(norm);
  }
  if (extra.length > 0) {
    reasons.push(
      `allowed_associations includes ${extra.join(', ')} beyond OWNER, MEMBER, COLLABORATOR`
    );
  }
  const hasDispatch = actions.some((a) => a.type === 'dispatch_agent');
  if (hasDispatch) {
    if (fields.include_forks) {
      reasons.push('include_forks is enabled with a dispatch_agent action');
    }
    if (fields.allow_bots) {
      reasons.push('allow_bots is enabled with a dispatch_agent action');
    }
  }
  return reasons;
}

/**
 * Builds a concise human-readable "Fires on" description from command form fields.
 */
export function buildCommandFiresOnSentence(
  fields: GitHubCommandFormFields,
  appSlug?: string
): string {
  const cmd = fields.command.trim().replace(/^\/+/, '') || '<command>';
  const mention = appSlug ? `@${appSlug} /${cmd}` : `/${cmd}`;
  const target =
    fields.on === 'issue'
      ? 'an issue'
      : fields.on === 'any'
        ? 'a pull request or issue'
        : 'a pull request';
  const assocList =
    fields.allowed_associations.length > 0
      ? fields.allowed_associations.join(', ')
      : 'any association';
  const clauses: string[] = [];
  if (!fields.allow_bots) clauses.push('not from a bot');
  if (fields.on !== 'issue' && !fields.include_forks) clauses.push('not from a fork');
  if (fields.on !== 'issue' && fields.include_review_comments) {
    clauses.push('including review comments');
  }
  const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
  return `${mention} by ${assocList} on ${target}${suffix}.`;
}

/**
 * Normalizes a command word by trimming whitespace and removing any leading `/`.
 */
export function normalizeCommandWord(raw: string): string {
  return raw.trim().replace(/^\/+/, '');
}

/**
 * Normalizes an action for POST/PATCH so omitted/default fields match Go's
 * `hubclient.TriggerActionSpec` `omitempty` JSON serialization while preserving
 * any unknown keys (such as `ackComment` or `githubToken` on edit).
 */
export function sanitizeCommandActionForSave(action: TriggerActionSpec): Record<string, unknown> {
  const raw = action as unknown as Record<string, unknown>;
  const out: Record<string, unknown> = { type: action.type };

  const copyNonEmptyString = (key: string) => {
    const val = raw[key];
    if (typeof val === 'string' && val !== '') {
      out[key] = val;
    }
  };
  const copyTrueBool = (key: string) => {
    if (raw[key] === true) {
      out[key] = true;
    }
  };

  if (action.type === 'message') {
    copyNonEmptyString('agentId');
    copyNonEmptyString('agentName');
    copyNonEmptyString('message');
    copyTrueBool('interrupt');
    copyTrueBool('plain');
    copyTrueBool('wake');
    if (action.offline === 'queue') {
      out['offline'] = 'queue';
      if (typeof action.queueTtlSeconds === 'number' && action.queueTtlSeconds > 0) {
        out['queueTtlSeconds'] = action.queueTtlSeconds;
      }
    }
  } else if (action.type === 'dispatch_agent') {
    copyNonEmptyString('agentName');
    if (action.nameConflict && action.nameConflict !== 'suffix') {
      out['nameConflict'] = action.nameConflict;
    }
    copyNonEmptyString('template');
    copyNonEmptyString('task');
    copyNonEmptyString('branch');
    if (action.labels && Object.keys(action.labels).length > 0) {
      out['labels'] = { ...action.labels };
    }
    copyTrueBool('ephemeral');
    copyNonEmptyString('githubToken');
    copyNonEmptyString('agentRole');
    copyNonEmptyString('reuseMessage');
    if (raw['ackComment'] !== undefined && raw['ackComment'] !== null) {
      out['ackComment'] = raw['ackComment'];
    }
    copyTrueBool('noAuth');
  } else {
    // Preserve other/read-only action types verbatim.
    return { ...raw };
  }

  // Preserve any future/unknown keys not already handled above.
  const handled = new Set([
    'type',
    'agentId',
    'agentName',
    'message',
    'interrupt',
    'plain',
    'wake',
    'offline',
    'queueTtlSeconds',
    'nameConflict',
    'template',
    'task',
    'branch',
    'labels',
    'ephemeral',
    'githubToken',
    'agentRole',
    'reuseMessage',
    'ackComment',
    'untrustedVars',
    'noAuth',
  ]);
  for (const [k, v] of Object.entries(raw)) {
    if (!handled.has(k) && v !== undefined) {
      out[k] = v;
    }
  }

  return out;
}

export interface BuildCreateCommandTriggerParams {
  name: string;
  description?: string;
  compiled: CompiledTriggerPreset;
  actions: readonly TriggerActionSpec[];
  /** Optional subject mode override (e.g. 'reuse' on top of github.command's compiled 'new'). */
  subjectMode?: string;
}

/**
 * Builds the `POST /api/v1/projects/{id}/triggers` request body for a compiled
 * `github.command` preset using the P9 `actions[]` shape.
 */
export function buildGitHubCommandCreateRequest(
  params: BuildCreateCommandTriggerParams
): Record<string, unknown> {
  const { name, description, compiled, actions, subjectMode } = params;
  const req: Record<string, unknown> = {
    name: name.trim(),
  };
  if (description && description.trim() !== '') {
    req['description'] = description.trim();
  }
  req['source'] = {
    kind: GITHUB_SOURCE_KIND,
    id: '',
  };
  req['match'] = {
    types: [...compiled.match.types],
    rules: compiled.match.rules.map((r) => ({ dialect: r.dialect, expr: r.expr })),
    form: compiled.form,
  };
  req['actions'] = actions.map((a) => sanitizeCommandActionForSave(a));

  const effectiveMode = subjectMode || compiled.subject.mode || '';
  const effectiveExpr = compiled.subject.expr || '';
  const effectiveCoalesce = compiled.subject.coalesce_window || '';
  if (effectiveMode || effectiveExpr || effectiveCoalesce) {
    const subject: Record<string, unknown> = {};
    if (effectiveExpr) subject['expr'] = effectiveExpr;
    if (effectiveMode) subject['mode'] = effectiveMode;
    if (effectiveCoalesce) subject['coalesce_window'] = effectiveCoalesce;
    req['subject'] = subject;
  }

  return req;
}

export interface BuildPatchCommandTriggerParams {
  original: TriggerDefinition;
  name: string;
  compiled: CompiledTriggerPreset;
  actions: readonly TriggerActionSpec[];
  subjectMode: string;
}

/**
 * Builds a minimal `PATCH /api/v1/projects/{id}/triggers/{id}` payload sending
 * only fields that actually changed from `original`, using P6's `canonicalDeepEqual`.
 */
export function buildGitHubCommandPatchRequest(
  params: BuildPatchCommandTriggerParams
): Record<string, unknown> {
  const { original, name, compiled, actions, subjectMode } = params;
  const body: Record<string, unknown> = {};

  const trimmedName = name.trim();
  if (trimmedName !== original.name) {
    body['name'] = trimmedName;
  }

  const nextMatch = {
    types: [...compiled.match.types],
    rules: compiled.match.rules.map((r) => ({ dialect: r.dialect, expr: r.expr })),
    form: compiled.form,
  };
  const origRules =
    original.match.rules && original.match.rules.length > 0
      ? original.match.rules
      : original.match.expr
        ? [{ dialect: original.match.dialect || 'cel', expr: original.match.expr }]
        : [];
  const typesChanged = !canonicalDeepEqual(nextMatch.types, original.match.types ?? []);
  const rulesChanged = !canonicalDeepEqual(nextMatch.rules, origRules);
  const formChanged = !canonicalDeepEqual(nextMatch.form, original.match.form ?? null);
  if (typesChanged || rulesChanged || formChanged) {
    body['match'] = nextMatch;
  }

  const origMode = original.subject.mode || 'new';
  const origExpr = original.subject.expr ?? '';
  const origCoalesce = original.subject.coalesce_window ?? '';
  const nextMode = subjectMode || compiled.subject.mode || 'new';
  const nextExpr = compiled.subject.expr ?? origExpr;
  const nextCoalesce = compiled.subject.coalesce_window ?? origCoalesce;
  if (nextMode !== origMode || nextExpr !== origExpr || nextCoalesce !== origCoalesce) {
    const subject: Record<string, unknown> = { mode: nextMode };
    if (nextExpr) subject['expr'] = nextExpr;
    if (nextCoalesce) subject['coalesce_window'] = nextCoalesce;
    body['subject'] = subject;
  }

  const origActions = getTriggerActions(original);
  const sanitizedNextActions = actions.map((a) => sanitizeCommandActionForSave(a));
  const sanitizedOrigActions = origActions.map((a) => sanitizeCommandActionForSave(a));
  if (
    !canonicalDeepEqual(sanitizedNextActions, sanitizedOrigActions, {
      stripFalsyDefaults: true,
    })
  ) {
    body['actions'] = sanitizedNextActions;
  }

  return body;
}
