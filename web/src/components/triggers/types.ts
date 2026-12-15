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
 * Shared TypeScript types for Project Triggers (Stage 2 §9.1 / §9.2,
 * GAR extension points, and P9 action-array readiness).
 */

import type { Capabilities } from '../../shared/types.js';

export interface WebhookEndpointBoundAgent {
  id: string;
  name?: string;
}

export interface WebhookEndpointRateLimit {
  perSecond?: number;
  burst?: number;
}

export interface WebhookEndpointTestSample {
  name: string;
  title: string;
  type?: string;
  subject?: string;
  payload: Record<string, unknown>;
}

export interface WebhookEndpointTestInfo {
  live: boolean;
  samples: WebhookEndpointTestSample[];
}

export interface WebhookEndpoint {
  id: string;
  projectId: string;
  name: string;
  description?: string;
  url: string;
  /** 'hmac' | 'hub_token' */
  auth: string;
  allowProjectAgents?: boolean;
  signatureMode: string;
  maxBodyBytes: number;
  rateLimit?: WebhookEndpointRateLimit;
  replayWindowSeconds: number;
  secretVersion: number;
  secretRotatedAt?: string;
  configVersion: number;
  /** 'active' | 'disabled' */
  status: string;
  boundAgent?: WebhookEndpointBoundAgent;
  /** 'agent' | 'persistent' | '' */
  boundLifetime?: string;
  lastReceivedAt?: string;
  receiveCount: number;
  rejectCount: number;
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
  test?: WebhookEndpointTestInfo;
}

export interface WebhookEndpointCreated extends WebhookEndpoint {
  secret?: string;
  triggerId?: string;
  trigger?: TriggerDefinition;
}

export interface WebhookEndpointRotated extends WebhookEndpoint {
  secret: string;
  graceWindowExpires?: string;
}

export interface ListWebhookEndpointsResponse {
  scope?: string;
  endpoints: WebhookEndpoint[];
  nextCursor?: string;
  totalCount: number;
  serverTime?: string;
}

export interface TriggerSourceSpec {
  kind: string;
  id: string;
}

export interface TriggerMatchRuleSpec {
  dialect: string;
  expr: string;
}

export interface TriggerMatchSpec {
  types?: string[];
  dialect?: string;
  expr?: string;
  rules: TriggerMatchRuleSpec[];
  form?: unknown;
  rulesBroken?: boolean;
}

/**
 * Closed trigger action-type identifiers matching `pkg/store/trigger_store.go`
 * (`TriggerActionMessage`, `TriggerActionDispatchAgent`, `TriggerActionExec`,
 * `TriggerActionGitHubComment`).
 */
export const TRIGGER_ACTION_TYPES = Object.freeze({
  MESSAGE: 'message',
  DISPATCH_AGENT: 'dispatch_agent',
  EXEC: 'exec',
  GITHUB_COMMENT: 'github.comment',
} as const);

export type TriggerActionType = (typeof TRIGGER_ACTION_TYPES)[keyof typeof TRIGGER_ACTION_TYPES];

export interface MessageHistorySpec {
  messages?: number;
  since?: string;
}

export interface TriggerActionSpec {
  type: string;
  agentId?: string;
  agentName?: string;
  message?: string;
  interrupt?: boolean;
  plain?: boolean;
  wake?: boolean;
  /** 'skip' | 'queue' | 'start' */
  offline?: string;
  queueTtlSeconds?: number;
  history?: MessageHistorySpec;
  /** 'suffix' | 'skip' */
  nameConflict?: string;
  template?: string;
  task?: string;
  branch?: string;
  labels?: Record<string, string>;
  ephemeral?: boolean;
  githubToken?: string;
  agentRole?: string;
  agentRoleSource?: string;
  effectiveAgentRole?: string;
  reuseMessage?: string;
  untrustedVars?: string[];
  noAuth?: boolean;
  body?: string;
  target?: string;
  replyInThread?: boolean;
  // Exec action fields — command argv must NEVER be displayed unredacted in the UI.
  command?: string[];
  timeoutSeconds?: number;
  contextAttributes?: string[];
  commandRedacted?: boolean;
  argc?: number;
  commandSha256?: string;
}

/**
 * Action fields that apply only when a message action uses `offline: 'start'`
 * (starting an agent from a template when stopped/absent).
 */
export const OFFLINE_START_ACTION_FIELDS = Object.freeze([
  'template',
  'githubToken',
  'agentRole',
  'agentRoleSource',
  'noAuth',
] as const) satisfies readonly (keyof TriggerActionSpec)[];

/**
 * Returns a shallow copy of `action` with all `offline: 'start'`-only fields
 * deleted. Other fields (including `queueTtlSeconds`) are preserved unchanged.
 */
export function stripOfflineStartFields(action: TriggerActionSpec): TriggerActionSpec {
  const copy: TriggerActionSpec = { ...action };
  for (const field of OFFLINE_START_ACTION_FIELDS) {
    delete copy[field];
  }
  return copy;
}

export interface TriggerSubjectSpec {
  dialect?: string;
  expr?: string;
  /** 'new' | 'skip' | 'reuse' */
  mode?: string;
  coalesce_window?: string;
}

export interface TriggerNotifySpec {
  onOutcomes?: string[];
  userNotice?: boolean;
  agentId?: string;
  agentName?: string;
}

export interface TriggerLintWarning {
  slot: string;
  element?: number;
  code: string;
  line?: number;
  column?: number;
  message: string;
}

/**
 * Extracts non-empty advisory warning messages from a trigger create/update
 * response body. Returns an empty list when no warnings are present.
 */
export function extractTriggerWarningMessages(body: unknown): string[] {
  if (!body || typeof body !== 'object') return [];
  const raw = (body as { warnings?: unknown }).warnings;
  if (!Array.isArray(raw)) return [];
  const out: string[] = [];
  for (const item of raw) {
    if (typeof item === 'string' && item.trim() !== '') {
      out.push(item.trim());
    } else if (
      item &&
      typeof item === 'object' &&
      typeof (item as { message?: unknown }).message === 'string'
    ) {
      const msg = (item as { message: string }).message.trim();
      if (msg !== '') {
        out.push(msg);
      }
    }
  }
  return out;
}

export interface TriggerDefinition {
  id: string;
  projectId: string;
  name: string;
  description?: string;
  source: TriggerSourceSpec;
  match: TriggerMatchSpec;
  /** Scalar action (Stage 1/2). Mirrored when actions has 1 element under P9. */
  action?: TriggerActionSpec;
  /** Ordered actions[] list (P9, ptone/scion#9065). */
  actions?: TriggerActionSpec[];
  subject: TriggerSubjectSpec;
  maxFiresPerMinute?: number;
  maxConcurrentDispatches?: number;
  notify?: TriggerNotifySpec;
  /** 'active' | 'paused' */
  status: string;
  statusReason?: string;
  revision: number;
  authorizationRevision: number;
  lastFireAt?: string;
  lastFireStatus?: string;
  lastFireError?: string;
  fireCount: number;
  errorCount: number;
  warnings?: TriggerLintWarning[];
  createdBy?: string;
  createdAt: string;
  updatedAt: string;
}

export interface ListTriggersResponse {
  scope?: string;
  triggers: TriggerDefinition[];
  nextCursor?: string;
  totalCount: number;
  serverTime?: string;
  _capabilities?: Capabilities;
}

export interface TriggerEventSummary {
  id: string;
  projectId: string;
  source: TriggerSourceSpec;
  type: string;
  subject: string;
  dedupKey: string;
  occurredAt: string;
  receivedAt: string;
  attributes?: Record<string, string>;
  lists?: Record<string, string[]>;
  payloadBytes: number;
  /** 'pending' | 'processed' | 'failed' */
  status: string;
  matchCount: number;
  fireCount: number;
  error?: string;
  processedAt?: string;
  createdAt: string;
}

export interface TriggerEventNoMatchRejectedBy {
  i: number;
  class: string;
  reason?: string;
}

export interface TriggerEventNoMatchCandidate {
  trigger_id: string;
  revision: number;
  outcome: string;
  reason?: string;
  types: CandidateTypesResult;
  rejected_by?: TriggerEventNoMatchRejectedBy;
}

export interface TriggerEventNoMatch {
  v: number;
  evaluated: number;
  truncated?: boolean;
  sampled?: boolean;
  candidates?: TriggerEventNoMatchCandidate[];
  hiddenCount?: number;
}

export interface TriggerEventDetail extends TriggerEventSummary {
  headers?: Record<string, string>;
  payload?: unknown;
  payloadTruncated?: boolean;
  payloadRef?: string;
  noMatch?: TriggerEventNoMatch;
}

export interface ListTriggerEventsResponse {
  scope?: string;
  events: TriggerEventSummary[];
  nextCursor?: string;
  totalCount: number;
  serverTime?: string;
}

export interface TriggerRuleTraceElement {
  i: number;
  dialect: string;
  class: string;
  reason?: string;
  duration_ms: number;
  provenance?: string;
}

export interface TriggerRuleTrace {
  elements: TriggerRuleTraceElement[];
  unexecuted?: number[];
  budget_remaining_ms?: number;
}

export interface TriggerExecSummary {
  outcome: string;
  exitCode?: number;
  durationMs: number;
  outputBytes: number;
  startedAt?: string;
  finishedAt?: string;
}

export interface TriggerFire {
  id: string;
  triggerId: string;
  eventId: string;
  projectId: string;
  subject?: string;
  actionType?: string;
  actionIndex?: number;
  /** 'coalescing' | 'deferred' | 'firing' | 'waiting' | 'fired' | 'failed' | 'refused' | 'skipped' | 'expired' */
  status: string;
  resultRef?: string;
  deliveredVia?: string;
  targetAgentId?: string;
  waitUntil?: string;
  attempts?: number;
  error?: string;
  matchedThrough?: string;
  decidedDialect?: string;
  ruleTrace?: TriggerRuleTrace;
  notBefore?: string;
  deferredAt?: string;
  execSummary?: TriggerExecSummary;
  historyIncluded?: number;
  historyBytes?: number;
  historyTruncated?: boolean;
  test?: boolean;
  startedAt: string;
  finishedAt?: string;
}

export interface ListTriggerFiresResponse {
  scope?: string;
  fires: TriggerFire[];
  nextCursor?: string;
  totalCount: number;
  serverTime?: string;
}

export interface TriggerRenderUsedVar {
  path: string;
  class: string;
}

export interface TriggerRenderSlotResult {
  rendered: string;
  used: TriggerRenderUsedVar[];
}

export interface TriggerRenderSlots {
  task?: TriggerRenderSlotResult;
  name?: TriggerRenderSlotResult;
  branch?: TriggerRenderSlotResult;
  labels?: Record<string, TriggerRenderSlotResult>;
  reuseMessage?: TriggerRenderSlotResult;
  message?: TriggerRenderSlotResult;
  body?: TriggerRenderSlotResult;
}

export interface TriggerRenderError {
  slot: string;
  path?: string;
  kind: string;
  message?: string;
}

export interface TriggerRenderResponse {
  slots: TriggerRenderSlots;
  errors: TriggerRenderError[];
  notes?: string[];
}

export interface SimulateTriggersRequest {
  eventId?: string;
  source?: TriggerSourceSpec;
  sample?: string;
  type?: string;
  subject?: string;
  attributes?: Record<string, string>;
  payload?: Record<string, unknown>;
  triggerIds?: string[];
  includeValues?: boolean;
}

export interface SimulateEventSummary {
  id?: string;
  type: string;
  subject?: string;
  attributes?: Record<string, string>;
  source: TriggerSourceSpec;
  synthetic: boolean;
  receivedAt?: string;
}

export interface CandidateTriggerRef {
  id: string;
  name: string;
  revision: number;
  status: string;
}

export interface CandidateTypesResult {
  match: boolean;
}

export interface CandidateRuleElement {
  i: number;
  dialect: string;
  class: string;
  reason?: string;
  duration_ms: number;
  provenance?: string;
}

export interface CandidateSubjectTrace {
  value?: string;
  mode?: string;
  preview?: string;
  agent_id?: string;
}

export interface CandidateActionTrace {
  index: number;
  type: string;
  validate: string;
  authority?: string;
  note?: string;
}

export interface CandidateLimitsTrace {
  rate?: string;
  concurrency?: string;
}

export interface CandidateTrace {
  trigger: CandidateTriggerRef;
  types: CandidateTypesResult;
  elements?: CandidateRuleElement[];
  unexecuted?: number[];
  matched_through: string;
  decided_dialect?: string;
  outcome: string;
  reason?: string;
  subject?: CandidateSubjectTrace;
  actions?: CandidateActionTrace[];
  limits?: CandidateLimitsTrace;
}

export interface SimulateTriggersResponse {
  event: SimulateEventSummary;
  candidates: CandidateTrace[];
  notes?: string[];
  budgetUsedMs: number;
}

export type TriggerDialectReason = 'not_granted' | 'experiment_off' | 'no_usable_instance';

export interface TriggerDialectCapability {
  dialect: string;
  admitted: boolean;
  reason?: TriggerDialectReason;
}

/**
 * Fallback admitted-dialect capability list used when GET .../triggers/dialects
 * has not yet loaded or fails. Never used to rewrite or drop existing rows.
 */
export const FALLBACK_TRIGGER_DIALECTS: readonly TriggerDialectCapability[] = [
  { dialect: 'cel', admitted: true },
];

const KNOWN_TRIGGER_DIALECT_REASONS = new Set<string>([
  'not_granted',
  'experiment_off',
  'no_usable_instance',
]);

const TRIGGER_DIALECT_REASON_LABELS: Record<TriggerDialectReason, string> = {
  not_granted: 'not granted for this project',
  experiment_off: 'experiment off',
  no_usable_instance: 'no usable instance',
};

const TRIGGER_DIALECT_LABELS: Record<string, string> = {
  cel: 'CEL',
  system_one: 'System One',
};

/**
 * Formats a human-readable label for a trigger match-rule dialect from a closed map.
 * Returns undefined for unknown dialects so raw dialect names are never offered as option text.
 */
export function lookupTriggerDialectLabel(dialect: string): string | undefined {
  return Object.prototype.hasOwnProperty.call(TRIGGER_DIALECT_LABELS, dialect)
    ? TRIGGER_DIALECT_LABELS[dialect]
    : undefined;
}

/**
 * Formats a human-readable label for a trigger match-rule dialect.
 */
export function formatTriggerDialectLabel(dialect: string): string {
  return lookupTriggerDialectLabel(dialect) ?? dialect;
}

/**
 * Formats a closed trigger dialect non-admission reason token into
 * human-readable copy. Unknown or absent tokens return undefined so raw
 * strings are never rendered in the UI.
 */
export function formatTriggerDialectReason(reason: string | undefined): string | undefined {
  if (!reason) return undefined;
  return Object.prototype.hasOwnProperty.call(TRIGGER_DIALECT_REASON_LABELS, reason)
    ? TRIGGER_DIALECT_REASON_LABELS[reason as TriggerDialectReason]
    : undefined;
}

/**
 * Validates and normalizes the JSON response from GET .../triggers/dialects.
 * Returns null if the payload is not a valid capability array so callers can
 * safely fall back to FALLBACK_TRIGGER_DIALECTS.
 */
export function parseTriggerDialectCapabilities(raw: unknown): TriggerDialectCapability[] | null {
  if (!Array.isArray(raw)) return null;
  const out: TriggerDialectCapability[] = [];
  for (const item of raw) {
    if (!item || typeof item !== 'object') return null;
    const obj = item as Record<string, unknown>;
    if (typeof obj['dialect'] !== 'string' || !obj['dialect']) return null;
    if (typeof obj['admitted'] !== 'boolean') return null;
    const entry: TriggerDialectCapability = {
      dialect: obj['dialect'],
      admitted: obj['admitted'],
    };
    if (typeof obj['reason'] === 'string' && KNOWN_TRIGGER_DIALECT_REASONS.has(obj['reason'])) {
      entry.reason = obj['reason'] as TriggerDialectReason;
    }
    out.push(entry);
  }
  return out;
}

/**
 * Returns true if any match rule has a non-empty dialect other than `'cel'`.
 * Form-authoring panes only represent CEL rules (mixed-rule-arrays §11.3).
 */
export function hasNonCelTriggerRules(rules: readonly TriggerMatchRuleSpec[] | undefined): boolean {
  if (!rules || rules.length === 0) return false;
  return rules.some((r) => Boolean(r.dialect) && r.dialect !== 'cel');
}

export interface TriggerRuleRowError {
  category?: string;
  message: string;
  path?: string;
  line?: number;
  column?: number;
  dialect?: string;
  reason?: string;
}

export interface ProjectAgentOption {
  id: string;
  name: string;
  status?: string;
}

/**
 * Normalises a trigger's action(s) into a list for P9 readiness:
 * returns `actions` when non-empty, otherwise `[action]` if present.
 */
export function getTriggerActions(
  trigger: Pick<TriggerDefinition, 'action' | 'actions'>
): TriggerActionSpec[] {
  if (trigger.actions && trigger.actions.length > 0) {
    return trigger.actions;
  }
  if (trigger.action) {
    return [trigger.action];
  }
  return [];
}

/**
 * Extracts per-row (0-based) compile errors from a Hub 400 `invalid_rule` JSON body.
 * The Hub returns 1-based `element` indices in `error.details.elements[]`.
 */
export function parseTriggerRuleRowErrors(body: unknown): Record<number, TriggerRuleRowError> {
  const out: Record<number, TriggerRuleRowError> = {};
  if (!body || typeof body !== 'object') return out;
  const errObj = (body as { error?: { code?: string; details?: Record<string, unknown> } }).error;
  if (!errObj || errObj.code !== 'invalid_rule') return out;
  const details = errObj.details;
  if (!details || typeof details !== 'object') return out;

  const elements = details['elements'];
  if (Array.isArray(elements)) {
    for (const raw of elements) {
      if (!raw || typeof raw !== 'object') continue;
      const entry = raw as Record<string, unknown>;
      const elNum = typeof entry['element'] === 'number' ? entry['element'] : undefined;
      if (elNum === undefined || elNum < 1) continue;
      const idx = elNum - 1;
      const message =
        typeof entry['message'] === 'string' && entry['message']
          ? entry['message']
          : typeof entry['reason'] === 'string' && entry['reason']
            ? entry['reason']
            : 'Invalid match rule';
      const rowErr: TriggerRuleRowError = { message };
      if (typeof entry['category'] === 'string') rowErr.category = entry['category'];
      if (typeof entry['path'] === 'string') rowErr.path = entry['path'];
      if (typeof entry['line'] === 'number') rowErr.line = entry['line'];
      if (typeof entry['column'] === 'number') rowErr.column = entry['column'];
      if (typeof entry['dialect'] === 'string') rowErr.dialect = entry['dialect'];
      if (typeof entry['reason'] === 'string') rowErr.reason = entry['reason'];
      out[idx] = rowErr;
    }
  } else if (details['field'] !== 'subject' && typeof details['message'] === 'string') {
    const rowErr: TriggerRuleRowError = { message: details['message'] };
    if (typeof details['category'] === 'string') rowErr.category = details['category'];
    if (typeof details['path'] === 'string') rowErr.path = details['path'];
    if (typeof details['line'] === 'number') rowErr.line = details['line'];
    if (typeof details['column'] === 'number') rowErr.column = details['column'];
    out[0] = rowErr;
  }
  return out;
}

/**
 * Extracts a subject CEL compile error from a Hub 400 `invalid_rule` JSON body
 * when `error.details.field === "subject"`.
 */
export function parseTriggerSubjectError(body: unknown): TriggerRuleRowError | null {
  if (!body || typeof body !== 'object') return null;
  const errObj = (body as { error?: { code?: string; details?: Record<string, unknown> } }).error;
  if (!errObj || errObj.code !== 'invalid_rule') return null;
  const details = errObj.details;
  if (!details || typeof details !== 'object' || details['field'] !== 'subject') return null;
  if (typeof details['message'] !== 'string' || !details['message']) return null;
  const subjErr: TriggerRuleRowError = { message: details['message'] };
  if (typeof details['category'] === 'string') subjErr.category = details['category'];
  if (typeof details['path'] === 'string') subjErr.path = details['path'];
  if (typeof details['line'] === 'number') subjErr.line = details['line'];
  if (typeof details['column'] === 'number') subjErr.column = details['column'];
  if (typeof details['dialect'] === 'string') subjErr.dialect = details['dialect'];
  if (typeof details['reason'] === 'string') subjErr.reason = details['reason'];
  return subjErr;
}

/**
 * Formats an exec action summary without ever revealing unredacted argv.
 */
export function formatRedactedExecSummary(action: TriggerActionSpec): string {
  const argc =
    typeof action.argc === 'number'
      ? action.argc
      : Array.isArray(action.command)
        ? action.command.length
        : 0;
  const sha = action.commandSha256 ? action.commandSha256.slice(0, 12) : '';
  if (sha) {
    return `exec (${argc} arg${argc === 1 ? '' : 's'}, sha256:${sha}…, redacted)`;
  }
  return `exec (${argc} arg${argc === 1 ? '' : 's'}, redacted)`;
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/**
 * Splits a free-text agent reference into `{ agentId, agentName }`:
 * UUID-shaped values map to `agentId` (resolved via GetAgent); any other
 * non-empty string maps to `agentName` (resolved by slug/name on the Hub).
 */
export function splitAgentRef(raw: string): { agentId: string; agentName: string } {
  const val = raw.trim();
  if (!val) return { agentId: '', agentName: '' };
  return UUID_RE.test(val) ? { agentId: val, agentName: '' } : { agentId: '', agentName: val };
}

/**
 * Returns the Shoelace badge variant for a trigger fire status.
 */
export function fireStatusBadgeVariant(
  status: string
): 'success' | 'danger' | 'warning' | 'primary' | 'neutral' {
  switch (status) {
    case 'fired':
      return 'success';
    case 'failed':
    case 'refused':
    case 'expired':
      return 'danger';
    case 'waiting':
    case 'coalescing':
    case 'deferred':
      return 'warning';
    case 'firing':
      return 'primary';
    case 'skipped':
    default:
      return 'neutral';
  }
}

export const RULE_PROPOSAL_STATUSES = [
  'pending',
  'approved',
  'rejected',
  'withdrawn',
  'stale',
  'expired',
] as const;

export type RuleProposalStatus = (typeof RULE_PROPOSAL_STATUSES)[number];

export interface RuleProposalDiffView {
  targetName?: string;
  targetStatus?: string;
  before?: Record<string, unknown>;
  after?: Record<string, unknown>;
}

export interface RuleProposalView {
  id: string;
  projectId: string;
  consumer: string;
  targetId?: string;
  baseRevision?: number;
  baseTargetDigest?: string;
  verb: string;
  content: string;
  contentDigest: string;
  proposerPrincipalKind: string;
  proposerPrincipalId: string;
  proposerLabel: string;
  proposerDeleted: boolean;
  status: string;
  approverPrincipalKind?: string;
  approverPrincipalId?: string;
  decisionRef?: string;
  decidedAt?: string;
  createdAt: string;
  updatedAt: string;
  expiresAt: string;
  summary: string;
  diff?: RuleProposalDiffView;
  governsProposer?: boolean;
  governsProposerReason?: string;
}

export interface ListRuleProposalsResponse {
  scope?: string;
  proposals: RuleProposalView[];
  nextCursor?: string;
  totalCount: number;
  serverTime?: string;
}

export interface GetRuleProposalResponse {
  proposal: RuleProposalView;
}

/**
 * Returns the Shoelace badge variant for a rule proposal status.
 */
export function proposalStatusBadgeVariant(
  status: string
): 'success' | 'danger' | 'warning' | 'neutral' {
  switch (status) {
    case 'approved':
      return 'success';
    case 'pending':
      return 'warning';
    case 'rejected':
    case 'expired':
      return 'danger';
    case 'withdrawn':
    case 'stale':
    default:
      return 'neutral';
  }
}

export interface TestSendWebhookEndpointRequest {
  sample?: string;
  type?: string;
  subject?: string;
  payload?: Record<string, unknown>;
  confirm: boolean;
}

export interface TestSendWebhookEndpointResponse {
  eventId: string;
  status: string;
}
