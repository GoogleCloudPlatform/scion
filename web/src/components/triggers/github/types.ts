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
import {
  GITHUB_COMMAND_PRESET_ID,
  GITHUB_COMMENT_ACTION_TYPE,
  GITHUB_COMMENT_DEFAULT_TARGET,
  GITHUB_EVENT_PRESET_IDS,
  GITHUB_ISSUE_OPENED_PRESET_ID,
  GITHUB_LABEL_ADDED_PRESET_ID,
  GITHUB_PR_OPENED_PRESET_ID,
  GITHUB_PR_UPDATED_PRESET_ID,
  GITHUB_REVIEW_SUBMITTED_PRESET_ID,
  GITHUB_SOURCE_KIND,
  isGitHubEventPresetId,
  isWellFormedGitHubCommandForm,
  isWellFormedGitHubEventForm,
  type GitHubEventPresetId,
  type GitHubTokenPolicy,
} from './constants.js';

export {
  GITHUB_COMMAND_PRESET_ID,
  GITHUB_COMMENT_ACTION_TYPE,
  GITHUB_COMMENT_DEFAULT_TARGET,
  GITHUB_EVENT_PRESET_IDS,
  GITHUB_ISSUE_OPENED_PRESET_ID,
  GITHUB_LABEL_ADDED_PRESET_ID,
  GITHUB_PR_OPENED_PRESET_ID,
  GITHUB_PR_UPDATED_PRESET_ID,
  GITHUB_REVIEW_SUBMITTED_PRESET_ID,
  GITHUB_SOURCE_KIND,
  isGitHubEventPresetId,
  type GitHubEventPresetId,
  type GitHubTokenPolicy,
};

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

export interface TriggerPresetFieldOptions {
  source: string;
}

export interface TriggerPresetFieldSchema {
  name: string;
  type: string;
  enum?: string[];
  default?: unknown;
  required: boolean;
  help: string;
  options?: TriggerPresetFieldOptions;
}

export type GitHubOptionsKind = 'labels' | 'branches' | 'commands_in_use';

export interface ProjectGitHubOptionsResponse {
  kind: string;
  values: string[];
  truncated?: boolean;
  fetched_at?: string;
  error?: string;
}

/**
 * Extracts the `kind` query parameter for `/api/v1/projects/{id}/github/options`
 * from a preset field's opaque `options.source` string (e.g. `"github.labels"` -> `"labels"`).
 */
export function parseGitHubOptionsKind(source: string | undefined): GitHubOptionsKind | null {
  switch (source) {
    case 'github.labels':
      return 'labels';
    case 'github.branches':
      return 'branches';
    case 'github.commands_in_use':
      return 'commands_in_use';
    default:
      return null;
  }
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
  if (!isWellFormedGitHubCommandForm(form)) return null;
  const rec = form as Record<string, unknown>;
  const version = typeof rec['version'] === 'number' ? rec['version'] : 1;
  const rawFields = rec['fields'] as Record<string, unknown>;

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
  fields: {
    allowed_associations?: readonly string[];
    include_forks?: boolean;
    allow_bots?: boolean;
  },
  actions: readonly TriggerActionSpec[]
): string[] {
  const reasons: string[] = [];
  const extra: string[] = [];
  const seen = new Set<string>();
  for (const raw of fields.allowed_associations ?? []) {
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
 * Preset-generic action sanitizer for POST/PATCH across all GitHub presets
 * (`github.command` and event automation presets). Matches Go's
 * `hubclient.TriggerActionSpec` `omitempty` JSON serialization while preserving
 * any unknown keys. Kept under the M5.1 `*Command*` name for compatibility.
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
    } else if (action.offline === 'start') {
      out['offline'] = 'start';
      copyNonEmptyString('template');
      copyNonEmptyString('githubToken');
      copyNonEmptyString('agentRole');
      copyTrueBool('noAuth');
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
    if (raw['ackComment'] && typeof raw['ackComment'] === 'object') {
      const ackBody = (raw['ackComment'] as Record<string, unknown>)['body'];
      if (typeof ackBody === 'string' && ackBody.trim() !== '') {
        out['ackComment'] = { body: ackBody };
      }
    }
    copyTrueBool('noAuth');
  } else if (action.type === GITHUB_COMMENT_ACTION_TYPE) {
    copyNonEmptyString('body');
    const targetVal = typeof raw['target'] === 'string' ? raw['target'].trim() : '';
    out['target'] = targetVal || GITHUB_COMMENT_DEFAULT_TARGET;
    copyTrueBool('replyInThread');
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
    'agentRoleSource',
    'reuseMessage',
    'ackComment',
    'untrustedVars',
    'noAuth',
    'body',
    'target',
    'replyInThread',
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
 * Preset-generic `POST /api/v1/projects/{id}/triggers` request builder for any
 * compiled GitHub preset (`github.command` and event automation presets) using
 * the P9 `actions[]` shape. Aliased as `buildGitHubPresetCreateRequest`.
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
 * Preset-generic minimal `PATCH /api/v1/projects/{id}/triggers/{id}` builder
 * for any GitHub preset (`github.command` and event automation presets),
 * sending only fields that changed from `original` via P6's `canonicalDeepEqual`.
 * Aliased as `buildGitHubPresetPatchRequest`.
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
  const nextExpr = compiled.subject.expr ?? '';
  const nextCoalesce = compiled.subject.coalesce_window ?? '';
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

// ---------------------------------------------------------------------------
// GitHub action helpers (`github.comment`, `ackComment`, `githubToken`)
// ---------------------------------------------------------------------------

export const DEFAULT_ACK_COMMENT_BODY =
  'Started **${result.agent_name}** for ${event.subject} — [open agent](${result.agent_url}). Triggered by @${event.attributes.sender}.';

export function createDefaultGitHubCommentAction(): TriggerActionSpec {
  return {
    type: GITHUB_COMMENT_ACTION_TYPE,
    body: '',
    target: GITHUB_COMMENT_DEFAULT_TARGET,
    replyInThread: false,
  };
}

export function getActionGitHubToken(action: TriggerActionSpec): GitHubTokenPolicy {
  const raw = (action as unknown as Record<string, unknown>)['githubToken'];
  if (raw === 'installation' || raw === 'user_preferred') {
    return raw;
  }
  return '';
}

export function setActionGitHubToken(
  action: TriggerActionSpec,
  token: GitHubTokenPolicy
): TriggerActionSpec {
  const copy = { ...(action as unknown as Record<string, unknown>) };
  if (token === '') {
    delete copy['githubToken'];
  } else {
    copy['githubToken'] = token;
  }
  // RQ-B / Condition A (ptone/scion#9837): clients never clear or derive
  // agentRole/agentRoleSource; echo verbatim and let Hub nextDispatchRole decide.
  return copy as unknown as TriggerActionSpec;
}

export function getActionAckCommentBody(action: TriggerActionSpec): string | null {
  const raw = (action as unknown as Record<string, unknown>)['ackComment'];
  if (!raw || typeof raw !== 'object') return null;
  const body = (raw as Record<string, unknown>)['body'];
  return typeof body === 'string' ? body : null;
}

export function setActionAckComment(
  action: TriggerActionSpec,
  body: string | null
): TriggerActionSpec {
  const copy = { ...(action as unknown as Record<string, unknown>) };
  if (body === null) {
    delete copy['ackComment'];
  } else {
    copy['ackComment'] = { body };
  }
  return copy as unknown as TriggerActionSpec;
}

/**
 * Returns true if any `dispatch_agent` action has `ackComment` enabled with a
 * blank body. Callers disable Save and show an inline validation error so an
 * enabled ack is never silently dropped during sanitization.
 */
export function hasBlankAckComment(actions: readonly TriggerActionSpec[]): boolean {
  return actions.some((a) => {
    if (a.type !== 'dispatch_agent') return false;
    const body = getActionAckCommentBody(a);
    return body !== null && body.trim() === '';
  });
}

// ---------------------------------------------------------------------------
// Event automation presets (M5.3a: pr_opened, pr_updated, issue_opened,
// label_added, review_submitted)
// ---------------------------------------------------------------------------

export const REVIEW_SUBMITTED_STATES = ['approved', 'changes_requested', 'commented'] as const;
export type ReviewSubmittedState = (typeof REVIEW_SUBMITTED_STATES)[number];

export interface GitHubPROpenedFormFields {
  base_branches: string[];
  include_drafts: boolean;
  include_forks: boolean;
  allowed_associations: string[];
  allow_bots: boolean;
}

export interface GitHubPRUpdatedFormFields {
  base_branches: string[];
  include_drafts: boolean;
  include_forks: boolean;
  allowed_associations: string[];
  allow_bots: boolean;
  coalesce_window: string;
}

export interface GitHubIssueOpenedFormFields {
  labels_any: string[];
  allowed_associations: string[];
  allow_bots: boolean;
}

export interface GitHubLabelAddedFormFields {
  label: string;
  on: CommandOnTarget;
  include_forks: boolean;
  allow_bots: boolean;
}

export interface GitHubReviewSubmittedFormFields {
  states: ReviewSubmittedState[];
  allowed_associations: string[];
  include_forks: boolean;
  allow_bots: boolean;
}

export type GitHubEventFormFields =
  | GitHubPROpenedFormFields
  | GitHubPRUpdatedFormFields
  | GitHubIssueOpenedFormFields
  | GitHubLabelAddedFormFields
  | GitHubReviewSubmittedFormFields;

export interface ParsedGitHubEventForm {
  preset: GitHubEventPresetId;
  version: number;
  fields: GitHubEventFormFields;
}

export interface EventPresetMeta {
  id: GitHubEventPresetId;
  label: string;
  description: string;
  icon: string;
  defaultSubjectMode: 'new' | 'reuse';
  defaultNamePrefix: string;
}

export const EVENT_PRESET_META: Record<GitHubEventPresetId, EventPresetMeta> = {
  [GITHUB_PR_OPENED_PRESET_ID]: {
    id: GITHUB_PR_OPENED_PRESET_ID,
    label: 'PR opened',
    description: 'Pull request opened, reopened, or marked ready for review',
    icon: 'git',
    defaultSubjectMode: 'new',
    defaultNamePrefix: 'github-pr-opened',
  },
  [GITHUB_PR_UPDATED_PRESET_ID]: {
    id: GITHUB_PR_UPDATED_PRESET_ID,
    label: 'PR updated',
    description: 'New commits pushed to a pull request (coalesced)',
    icon: 'arrow-repeat',
    defaultSubjectMode: 'reuse',
    defaultNamePrefix: 'github-pr-updated',
  },
  [GITHUB_ISSUE_OPENED_PRESET_ID]: {
    id: GITHUB_ISSUE_OPENED_PRESET_ID,
    label: 'Issue opened',
    description: 'New issue opened, optionally filtered by labels',
    icon: 'exclamation-circle',
    defaultSubjectMode: 'new',
    defaultNamePrefix: 'github-issue-opened',
  },
  [GITHUB_LABEL_ADDED_PRESET_ID]: {
    id: GITHUB_LABEL_ADDED_PRESET_ID,
    label: 'Label added',
    description: 'A specific label is added to a pull request or issue',
    icon: 'lightning-charge',
    defaultSubjectMode: 'new',
    defaultNamePrefix: 'github-label-added',
  },
  [GITHUB_REVIEW_SUBMITTED_PRESET_ID]: {
    id: GITHUB_REVIEW_SUBMITTED_PRESET_ID,
    label: 'Review submitted',
    description: 'Pull request review submitted in selected states',
    icon: 'chat-left-text',
    defaultSubjectMode: 'new',
    defaultNamePrefix: 'github-review-submitted',
  },
};

export function createDefaultEventFields(presetId: GitHubEventPresetId): GitHubEventFormFields {
  switch (presetId) {
    case GITHUB_PR_OPENED_PRESET_ID:
      return {
        base_branches: ['default'],
        include_drafts: false,
        include_forks: false,
        allowed_associations: [...DEFAULT_ALLOWED_ASSOCIATIONS],
        allow_bots: false,
      };
    case GITHUB_PR_UPDATED_PRESET_ID:
      return {
        base_branches: ['default'],
        include_drafts: false,
        include_forks: false,
        allowed_associations: [...DEFAULT_ALLOWED_ASSOCIATIONS],
        allow_bots: false,
        coalesce_window: '30s',
      };
    case GITHUB_ISSUE_OPENED_PRESET_ID:
      return {
        labels_any: [],
        allowed_associations: [...DEFAULT_ALLOWED_ASSOCIATIONS],
        allow_bots: false,
      };
    case GITHUB_LABEL_ADDED_PRESET_ID:
      return {
        label: '',
        on: 'any',
        include_forks: false,
        allow_bots: false,
      };
    case GITHUB_REVIEW_SUBMITTED_PRESET_ID:
      return {
        states: ['changes_requested'],
        allowed_associations: [...DEFAULT_ALLOWED_ASSOCIATIONS],
        include_forks: false,
        allow_bots: false,
      };
  }
}

function asStringList(raw: unknown, fallback: readonly string[]): string[] {
  if (!Array.isArray(raw)) return [...fallback];
  return raw.filter((v): v is string => typeof v === 'string');
}

export function parseGitHubEventForm(form: unknown): ParsedGitHubEventForm | null {
  if (!isWellFormedGitHubEventForm(form)) return null;
  const rec = form as Record<string, unknown>;
  const preset = rec['preset'] as GitHubEventPresetId;
  const version = typeof rec['version'] === 'number' ? rec['version'] : 1;
  const rawFields =
    rec['fields'] && typeof rec['fields'] === 'object'
      ? (rec['fields'] as Record<string, unknown>)
      : {};

  switch (preset) {
    case GITHUB_PR_OPENED_PRESET_ID:
      return {
        preset,
        version,
        fields: {
          base_branches: asStringList(rawFields['base_branches'], ['default']),
          include_drafts: Boolean(rawFields['include_drafts']),
          include_forks: Boolean(rawFields['include_forks']),
          allowed_associations: asStringList(
            rawFields['allowed_associations'],
            DEFAULT_ALLOWED_ASSOCIATIONS
          ),
          allow_bots: Boolean(rawFields['allow_bots']),
        },
      };
    case GITHUB_PR_UPDATED_PRESET_ID:
      return {
        preset,
        version,
        fields: {
          base_branches: asStringList(rawFields['base_branches'], ['default']),
          include_drafts: Boolean(rawFields['include_drafts']),
          include_forks: Boolean(rawFields['include_forks']),
          allowed_associations: asStringList(
            rawFields['allowed_associations'],
            DEFAULT_ALLOWED_ASSOCIATIONS
          ),
          allow_bots: Boolean(rawFields['allow_bots']),
          coalesce_window:
            typeof rawFields['coalesce_window'] === 'string' ? rawFields['coalesce_window'] : '30s',
        },
      };
    case GITHUB_ISSUE_OPENED_PRESET_ID:
      return {
        preset,
        version,
        fields: {
          labels_any: asStringList(rawFields['labels_any'], []),
          allowed_associations: asStringList(
            rawFields['allowed_associations'],
            DEFAULT_ALLOWED_ASSOCIATIONS
          ),
          allow_bots: Boolean(rawFields['allow_bots']),
        },
      };
    case GITHUB_LABEL_ADDED_PRESET_ID: {
      const onRaw = rawFields['on'];
      const on: CommandOnTarget =
        onRaw === 'issue' || onRaw === 'pull_request' || onRaw === 'any' ? onRaw : 'any';
      return {
        preset,
        version,
        fields: {
          label: typeof rawFields['label'] === 'string' ? rawFields['label'] : '',
          on,
          include_forks: Boolean(rawFields['include_forks']),
          allow_bots: Boolean(rawFields['allow_bots']),
        },
      };
    }
    case GITHUB_REVIEW_SUBMITTED_PRESET_ID: {
      const rawStates = asStringList(rawFields['states'], ['changes_requested']).filter(
        (s): s is ReviewSubmittedState =>
          s === 'approved' || s === 'changes_requested' || s === 'commented'
      );
      return {
        preset,
        version,
        fields: {
          states: rawStates.length > 0 ? rawStates : ['changes_requested'],
          allowed_associations: asStringList(
            rawFields['allowed_associations'],
            DEFAULT_ALLOWED_ASSOCIATIONS
          ),
          include_forks: Boolean(rawFields['include_forks']),
          allow_bots: Boolean(rawFields['allow_bots']),
        },
      };
    }
  }
}

export function isGitHubEventAutomationTrigger(tr: TriggerDefinition): boolean {
  if (tr.source?.kind !== GITHUB_SOURCE_KIND) return false;
  return parseGitHubEventForm(tr.match?.form) !== null;
}

/**
 * Parses a comma- or newline-separated list input into trimmed non-empty strings.
 */
export function parseListInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[,\n]/)) {
    const trimmed = part.trim();
    if (!trimmed || seen.has(trimmed)) continue;
    seen.add(trimmed);
    out.push(trimmed);
  }
  return out;
}

/**
 * Computes a default trigger name for an event automation preset.
 */
export function defaultEventTriggerName(
  presetId: GitHubEventPresetId,
  fields?: GitHubEventFormFields
): string {
  const prefix = EVENT_PRESET_META[presetId].defaultNamePrefix;
  if (presetId === GITHUB_LABEL_ADDED_PRESET_ID && fields && 'label' in fields) {
    const slug = fields.label
      .trim()
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, '-')
      .replace(/^-+|-+$/g, '');
    if (slug) return `github-label-${slug}`;
  }
  return prefix;
}

/**
 * Builds a concise human-readable "Fires on" sentence for an event automation preset.
 */
export function buildEventFiresOnSentence(
  presetId: GitHubEventPresetId,
  fields: GitHubEventFormFields
): string {
  switch (presetId) {
    case GITHUB_PR_OPENED_PRESET_ID: {
      const f = fields as GitHubPROpenedFormFields;
      const branches =
        f.base_branches.length > 0
          ? `into ${f.base_branches.map((b) => (b === 'default' ? 'the default branch' : b)).join(', ')}`
          : 'into any branch';
      const clauses: string[] = [];
      if (!f.include_drafts) clauses.push('not drafts');
      if (!f.include_forks) clauses.push('not forks');
      if (!f.allow_bots) clauses.push('not bots');
      const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
      return `When a PR ${branches} is opened${suffix}.`;
    }
    case GITHUB_PR_UPDATED_PRESET_ID: {
      const f = fields as GitHubPRUpdatedFormFields;
      const branches =
        f.base_branches.length > 0
          ? `into ${f.base_branches.map((b) => (b === 'default' ? 'the default branch' : b)).join(', ')}`
          : 'into any branch';
      const clauses: string[] = [];
      if (!f.include_drafts) clauses.push('not drafts');
      if (!f.include_forks) clauses.push('not forks');
      if (!f.allow_bots) clauses.push('not bots');
      if (f.coalesce_window && f.coalesce_window !== '0s' && f.coalesce_window !== '0') {
        clauses.push(`coalesce ${f.coalesce_window}`);
      }
      const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
      return `When a PR ${branches} is updated${suffix}.`;
    }
    case GITHUB_ISSUE_OPENED_PRESET_ID: {
      const f = fields as GitHubIssueOpenedFormFields;
      const labelsPart = f.labels_any.length > 0 ? ` with label ${f.labels_any.join(' or ')}` : '';
      const clauses: string[] = [];
      if (!f.allow_bots) clauses.push('not bots');
      const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
      return `When an issue is opened${labelsPart}${suffix}.`;
    }
    case GITHUB_LABEL_ADDED_PRESET_ID: {
      const f = fields as GitHubLabelAddedFormFields;
      const label = f.label.trim() || '<label>';
      const target =
        f.on === 'issue'
          ? 'an issue'
          : f.on === 'pull_request'
            ? 'a pull request'
            : 'a PR or issue';
      const clauses: string[] = [];
      if (f.on !== 'issue' && !f.include_forks) clauses.push('not forks');
      if (!f.allow_bots) clauses.push('not bots');
      const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
      return `When label "${label}" is added to ${target}${suffix}.`;
    }
    case GITHUB_REVIEW_SUBMITTED_PRESET_ID: {
      const f = fields as GitHubReviewSubmittedFormFields;
      const states = f.states.length > 0 ? f.states.join(', ') : 'any state';
      const clauses: string[] = [];
      if (!f.include_forks) clauses.push('not forks');
      if (!f.allow_bots) clauses.push('not bots');
      const suffix = clauses.length > 0 ? ` (${clauses.join(', ')})` : '';
      return `When a PR review (${states}) is submitted${suffix}.`;
    }
  }
}

// Preset-generic aliases for the M5.1 `*Command*` request builders above.
export const buildGitHubPresetCreateRequest = buildGitHubCommandCreateRequest;
export const buildGitHubPresetPatchRequest = buildGitHubCommandPatchRequest;
