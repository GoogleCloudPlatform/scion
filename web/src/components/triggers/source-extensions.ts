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
 * Generic source-extension registry for the Project Triggers page
 * (Stage 2 P6 / GAR G7 interface contract).
 *
 * Source providers register source kinds, cards, form-authoring panes, event
 * table columns, and event detail sections keyed by `sourceKind`. Each provider
 * owns its own experiment check via `isEnabled` and may lazy-load its module
 * via `load`. Note: `render` may be invoked before `load()` resolves, so
 * providers that lazy-load a custom element should render safely while loading.
 */

import { nothing, type TemplateResult } from 'lit';
import { isSafeSameOriginPath } from '../../client/navigation.js';
import type {
  TriggerActionSpec,
  TriggerDefinition,
  TriggerEventDetail,
  TriggerEventSummary,
  TriggerMatchRuleSpec,
} from './types.js';

export type SourceIdMode = 'endpoint' | 'none' | 'free';

export interface ManagedRuleDetachConfig {
  /** Button label shown on the managed rule row (e.g. "Detach form"). */
  label: string;
  /** Confirmation text shown before sending the one-way detach PATCH. */
  confirmText: string;
}

export interface ManagedRuleLink {
  /** Same-origin app path (relative, starts with `/`, not `//`, no scheme). */
  href: string;
  /** Link text shown in place of Edit. */
  label: string;
  /** Optional badge label shown on the rule row (defaults to "Managed externally"). */
  badge?: string;
  /**
   * Optional provider-signalled one-way detach action. When present with
   * non-empty `label` and `confirmText`, the Rules list offers a detach button
   * that confirms and sends a form-only trigger PATCH (`{ match: { form: null },
   * expectedRevision }`) — recorded as a normal trigger update (no mutation
   * audit yet; ptone/scion#10243); recorded authority unchanged.
   */
  detach?: ManagedRuleDetachConfig;
}

export interface SourceFieldDescriptor {
  /** Full CEL path (e.g. 'event.attributes.status_to' or 'event.lists.labels_added'). */
  path: string;
  /** Optional brief description shown as tooltip/hint. */
  description?: string;
}

/**
 * Interim stop-gap field palette for Advanced (CEL) authoring until a
 * server-side trigger field declarations endpoint exists.
 */
export interface SourceFieldPalette {
  eventTypes?: readonly string[];
  facts?: readonly SourceFieldDescriptor[];
  attributes?: readonly SourceFieldDescriptor[];
  lists?: readonly SourceFieldDescriptor[];
}

export interface SourceKindRegistration {
  /** Human-readable label shown in the source kind selector. */
  label: string;
  /**
   * Controls how `source.id` is authored in the Rules dialog:
   * - `'endpoint'`: pick a webhook endpoint (required)
   * - `'none'`: hide the source ID field and send `""`
   * - `'free'`: free-text source ID input
   */
  sourceIdMode: SourceIdMode;
  /** Default event types applied when selecting this source kind on create. */
  defaultTypes?: string[];
  /** Provider-owned experiment/feature gate. */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /**
   * Optional presentation-only hook marking rules of this source kind as
   * managed on a dedicated provider page. When it returns a valid same-origin
   * link, the Rules list renders a badge and link instead of Edit while
   * keeping pause/resume/delete available.
   */
  manage?: (rule: TriggerDefinition) => ManagedRuleLink | null;
  /**
   * Optional closed vocabulary of preset IDs recognized by `createRedirect`.
   * Deep-link `?preset=` values are forwarded to `createRedirect` only when
   * listed here; unlisted values are dropped (passed as `undefined`).
   */
  presetIds?: readonly string[];
  /**
   * Optional hook returning a same-origin app path where new rules of this
   * source kind are authored. When non-null, deep links redirect there and
   * the Create dialog shows a redirect notice with a CEL escape.
   */
  createRedirect?: (projectId: string, presetId?: string) => string | null;
  /**
   * Interim stop-gap field palette for Advanced (CEL) authoring until a
   * server-side trigger field declarations endpoint exists. Pure data only;
   * chips insert text into the event types or CEL expression without
   * validation, completion, or dialect logic.
   */
  fieldPalette?: SourceFieldPalette;
  /**
   * Optional capability flag indicating that `message` actions for this source
   * kind support the `history` window (`{ messages, since }`).
   */
  supportsMessageHistory?: boolean;
  /**
   * Optional hub-availability probe invoked once per component connect for
   * hub-gated source kinds. Implementations should be idempotent, silent on
   * failure, and call `notifySourceExtensionsChanged()` when availability changes.
   */
  probe?: () => Promise<void>;
  /**
   * Optional formatter for the source label displayed on rule rows in the
   * Rules list (defaults to `${source.kind}: ${source.id}`).
   */
  formatSourceLabel?: (source: { kind: string; id: string }) => string;
}

export interface SourceCardContext {
  projectId: string;
  triggers?: readonly TriggerDefinition[];
  canCreateTrigger?: boolean;
  onNavigateToCreate?: (opts: { sourceKind: string; presetId?: string }) => void;
}

export interface SourceCardRegistration {
  /** Provider-owned experiment/feature gate (e.g. checking a source-specific flag). */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /** Renders the source card inside the Sources header above the tabs. */
  render: (ctx: SourceCardContext) => TemplateResult | typeof nothing;
}

export interface SourceEntryPointsContext {
  projectId: string;
  triggers?: readonly TriggerDefinition[];
}

/**
 * Registration for a source provider's entry-point section in the Triggers
 * page Endpoints tab.
 *
 * Built-in webhook endpoints always render in the Endpoints tab. Non-webhook
 * source providers (for example an app-shaped integration) plug
 * in without modifying `project-triggers.ts` by:
 * 1. Calling `registerSourceEntryPoints(sourceKind, { isEnabled, load, render })`
 *    from their provider registration module (imported by `source-providers.ts`).
 * 2. Gating the registration on their experiment flag via `isEnabled` so
 *    flag-off renders no wrapper and makes zero API requests.
 * 3. Rendering a self-hiding element (setting `hidden` and returning `nothing`)
 *    when the project has no applicable entry points for that source kind, or
 *    returning `nothing` synchronously.
 */
export interface SourceEntryPointsRegistration {
  /** Provider-owned experiment/feature gate (e.g. checking a source-specific flag). */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /** Renders the source's entry points inside the Endpoints tab. */
  render: (ctx: SourceEntryPointsContext) => TemplateResult | typeof nothing;
}

export interface FormAuthoringSubject {
  mode: string;
  expr?: string;
  coalesceWindow?: string;
}

export interface FormAuthoringOutput {
  types: string[];
  rules: TriggerMatchRuleSpec[];
  form: unknown;
  suggestedActions?: TriggerActionSpec[];
  /** Subject policy compiled by the form (applied on both create and edit). */
  subject?: FormAuthoringSubject;
  /** Whether the form state is valid; while false, the dialog disables Save. */
  valid: boolean;
  /** Optional validation errors displayed when `valid` is false. */
  errors?: string[];
}

export interface FormAuthoringContext {
  projectId: string;
  sourceId: string;
  presetId?: string;
  initialForm?: unknown;
  initialTypes?: string[];
  initialRules?: TriggerMatchRuleSpec[];
  /**
   * Callback to report updated form output to the dialog.
   * Must ONLY be called on genuine user/form changes — never unconditionally
   * from `render()` (even via a microtask), which would loop updates infinitely.
   */
  onChange: (output: FormAuthoringOutput) => void;
}

export interface FormAuthoringRegistration {
  /** Display label for the form-authoring pane (defaults to "Form"). */
  label?: string;
  /** Provider-owned experiment/feature gate. */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /**
   * Renders the form-authoring pane inside the rule create/edit dialog.
   * Called on every dialog update: implementations must NOT invoke `ctx.onChange`
   * unconditionally from `render()` (even via a microtask), only on real changes.
   */
  render: (ctx: FormAuthoringContext) => TemplateResult | typeof nothing;
}

export interface EventColumnDef {
  id: string;
  header: string;
  /** Renders plain text from hub-assigned event attributes (never raw HTML or payload bodies). */
  render: (event: TriggerEventSummary) => string;
}

export interface EventColumnsRegistration {
  /** Provider-owned experiment/feature gate. */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before reading columns. */
  load?: () => Promise<unknown>;
  /** Returns extra table columns for events of `sourceKind`. */
  columns: (sourceKind: string) => EventColumnDef[];
}

export interface EventDetailRegistration {
  /** Provider-owned experiment/feature gate. */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /** Renders an extra detail section inside the event detail dialog. */
  render: (event: TriggerEventDetail) => TemplateResult | typeof nothing;
}

/**
 * Core/security action keys that a custom action editor may never own, overwrite,
 * or delete (`type`, redacted `command`, `noAuth`, and hub-derived `untrustedVars`).
 */
export const FORBIDDEN_ACTION_EDITOR_OWNED_KEYS: ReadonlySet<string> = new Set([
  'type',
  'command',
  'noAuth',
  'untrustedVars',
]);

const UNSAFE_OBJECT_KEYS: ReadonlySet<string> = new Set(['__proto__', 'constructor', 'prototype']);

export interface ActionEditorContext {
  action: TriggerActionSpec;
  onChange: (next: TriggerActionSpec) => void;
  readonly: boolean;
}

export interface ActionEditorRegistration {
  /** Human-readable label shown in the action type selector. */
  label: string;
  /**
   * Explicit allow-list of action payload keys this editor owns. Only keys in
   * `ownedKeys` (excluding `FORBIDDEN_ACTION_EDITOR_OWNED_KEYS`) are applied
   * from editor output; emitting `undefined` for an owned key deletes it, while
   * all foreign or unknown keys on the action are preserved byte-identically.
   */
  ownedKeys: readonly string[];
  /**
   * Optional list of source kinds for which this action type should be offered
   * in the action type selector. When omitted or empty, the action type is
   * offered for all source kinds. Existing actions always render their editor
   * regardless of `sourceKinds`.
   */
  sourceKinds?: string[];
  /** Optional factory returning a default action payload when switching to this type. */
  createDefault?: () => TriggerActionSpec;
  /** Provider-owned experiment/feature gate. */
  isEnabled?: () => boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /**
   * Renders the per-row editor for a single action.
   *
   * Note: a synchronous throw in `render` (including before `load()` settles)
   * disables this registration for the session and falls back to the read-only
   * renderer. Providers using `load()` should render a custom-element tag or
   * lightweight placeholder until `load()` resolves.
   */
  render: (ctx: ActionEditorContext) => TemplateResult | typeof nothing;
}

/**
 * Merges a custom action editor's emitted `updated` spec into `current`:
 * - Always pins `type` to `current.type`.
 * - Applies ONLY keys in `ownedKeys` (ignoring any key in
 *   `FORBIDDEN_ACTION_EDITOR_OWNED_KEYS`).
 * - Deletes an owned key when present in `updated` as `undefined`.
 * - Preserves all foreign and unknown keys from `current` byte-identically.
 */
export function mergeCustomActionUpdate(
  current: TriggerActionSpec,
  updated: TriggerActionSpec,
  ownedKeys: readonly string[] | undefined
): TriggerActionSpec {
  const next: Record<string, unknown> = { ...(current as unknown as Record<string, unknown>) };
  if (ownedKeys && ownedKeys.length > 0 && updated && typeof updated === 'object') {
    const patch = updated as unknown as Record<string, unknown>;
    for (const key of ownedKeys) {
      if (!key || FORBIDDEN_ACTION_EDITOR_OWNED_KEYS.has(key) || UNSAFE_OBJECT_KEYS.has(key)) {
        continue;
      }
      if (!Object.prototype.hasOwnProperty.call(patch, key)) continue;
      const val = patch[key];
      if (val === undefined) {
        delete next[key];
      } else {
        next[key] = val;
      }
    }
  }
  next['type'] = current.type;
  return next as unknown as TriggerActionSpec;
}

/**
 * Builds the default action payload when switching a row to a registered custom
 * action type, always pinning `type` to `actionType` and copying only allowed
 * `ownedKeys` from `createDefault()`.
 */
export function buildCustomActionDefault(
  actionType: string,
  custom: ActionEditorRegistration | undefined
): TriggerActionSpec {
  const base: TriggerActionSpec = { type: actionType };
  if (!custom?.createDefault) return base;
  try {
    const raw = custom.createDefault();
    return mergeCustomActionUpdate(base, raw, custom.ownedKeys);
  } catch (err) {
    console.error(`[triggers] action editor createDefault failed for ${actionType}:`, err);
    return base;
  }
}

const sourceKinds = new Map<string, SourceKindRegistration>();
const sourceCards = new Map<string, SourceCardRegistration>();
const sourceEntryPoints = new Map<string, SourceEntryPointsRegistration>();
const formAuthorings = new Map<string, FormAuthoringRegistration>();
const eventColumns = new Map<string, EventColumnsRegistration>();
const eventDetails = new Map<string, EventDetailRegistration>();
const actionEditors = new Map<string, ActionEditorRegistration>();
const loadedEntries = new WeakMap<object, Promise<void>>();
const failedActionEditors = new WeakSet<ActionEditorRegistration>();

/**
 * Marks a custom action editor registration as failed after a runtime error in
 * its `render` hook so subsequent lookups treat the action type as read-only
 * and omit it from the add menu.
 */
export function markActionEditorFailed(entry: ActionEditorRegistration): void {
  failedActionEditors.add(entry);
}

/** Returns true if a custom action editor registration has failed at runtime. */
export function isActionEditorFailed(entry: ActionEditorRegistration): boolean {
  return failedActionEditors.has(entry);
}

/**
 * Registers a selectable source kind in the Rules create/edit dialog.
 * Returns an unregister function.
 */
export function registerSourceKind(sourceKind: string, entry: SourceKindRegistration): () => void {
  sourceKinds.set(sourceKind, entry);
  return () => {
    if (sourceKinds.get(sourceKind) === entry) {
      sourceKinds.delete(sourceKind);
    }
  };
}

/**
 * Registers a source card in the Triggers page Sources header.
 * Returns an unregister function.
 */
export function registerSourceCard(sourceKind: string, entry: SourceCardRegistration): () => void {
  sourceCards.set(sourceKind, entry);
  return () => {
    if (sourceCards.get(sourceKind) === entry) {
      sourceCards.delete(sourceKind);
    }
  };
}

/**
 * Registers a source's entry-point section in the Triggers page Endpoints tab.
 * Non-webhook sources call this from their provider
 * registration module (bootstrapped by `source-providers.ts`) so they appear
 * alongside webhook endpoints without modifying `project-triggers.ts`.
 * Returns an unregister function.
 */
export function registerSourceEntryPoints(
  sourceKind: string,
  entry: SourceEntryPointsRegistration
): () => void {
  sourceEntryPoints.set(sourceKind, entry);
  return () => {
    if (sourceEntryPoints.get(sourceKind) === entry) {
      sourceEntryPoints.delete(sourceKind);
    }
  };
}

/**
 * Registers a form-authoring pane for a source kind in the Rules create/edit dialog.
 * Returns an unregister function.
 */
export function registerFormAuthoring(
  sourceKind: string,
  entry: FormAuthoringRegistration
): () => void {
  formAuthorings.set(sourceKind, entry);
  return () => {
    if (formAuthorings.get(sourceKind) === entry) {
      formAuthorings.delete(sourceKind);
    }
  };
}

/**
 * Registers per-source table columns for the Events and History tabs.
 * Returns an unregister function.
 */
export function registerEventColumns(
  sourceKind: string,
  entry: EventColumnsRegistration
): () => void {
  eventColumns.set(sourceKind, entry);
  return () => {
    if (eventColumns.get(sourceKind) === entry) {
      eventColumns.delete(sourceKind);
    }
  };
}

/**
 * Registers a per-source detail section for the Event detail dialog.
 * Returns an unregister function.
 */
export function registerEventDetail(
  sourceKind: string,
  entry: EventDetailRegistration
): () => void {
  eventDetails.set(sourceKind, entry);
  return () => {
    if (eventDetails.get(sourceKind) === entry) {
      eventDetails.delete(sourceKind);
    }
  };
}

/**
 * Registers a per-row editor for a custom action type (types other than
 * built-in `message`, `dispatch_agent`, and redacted `exec`).
 * Returns an unregister function.
 */
export function registerActionEditor(
  actionType: string,
  entry: ActionEditorRegistration
): () => void {
  const badKeys = (entry.ownedKeys ?? []).filter(
    (k) => FORBIDDEN_ACTION_EDITOR_OWNED_KEYS.has(k) || UNSAFE_OBJECT_KEYS.has(k)
  );
  if (badKeys.length > 0) {
    console.warn(
      `[triggers] action editor ${actionType} declared forbidden ownedKeys (${badKeys.join(', ')}); they will be ignored.`
    );
  }
  actionEditors.set(actionType, entry);
  return () => {
    if (actionEditors.get(actionType) === entry) {
      actionEditors.delete(actionType);
    }
  };
}

/**
 * Validates that a link or redirect target is a same-origin app path.
 * Delegates to the shared {@link isSafeSameOriginPath} helper.
 */
export function isSafeAppPath(target: string | null | undefined): target is string {
  return isSafeSameOriginPath(target);
}

function isRegistrationEnabled(entry: { isEnabled?: () => boolean }): boolean {
  if (!entry.isEnabled) return true;
  try {
    return Boolean(entry.isEnabled());
  } catch (err) {
    console.error('[triggers] extension isEnabled hook failed:', err);
    return false;
  }
}

/**
 * Lazily invokes a registration's `load()` hook at most once on success.
 * If `load()` rejects, the failed promise is evicted so subsequent attempts
 * can retry cleanly.
 */
export function ensureExtensionLoaded(
  entry: { load?: () => Promise<unknown> } | undefined
): Promise<void> {
  if (!entry?.load) return Promise.resolve();
  const existing = loadedEntries.get(entry);
  if (existing) return existing;
  const loader = entry.load;
  const p = Promise.resolve()
    .then(() => loader())
    .then(
      () => undefined,
      (err) => {
        if (loadedEntries.get(entry) === p) {
          loadedEntries.delete(entry);
        }
        throw err;
      }
    );
  loadedEntries.set(entry, p);
  return p;
}

/** Returns all currently enabled source kinds in registration order. */
export function getRegisteredSourceKinds(): Array<{
  sourceKind: string;
  entry: SourceKindRegistration;
}> {
  const out: Array<{ sourceKind: string; entry: SourceKindRegistration }> = [];
  for (const [sourceKind, entry] of sourceKinds.entries()) {
    if (isRegistrationEnabled(entry)) {
      out.push({ sourceKind, entry });
    }
  }
  return out;
}

/** Returns the enabled source-kind registration for `sourceKind`, if any. */
export function getSourceKind(sourceKind: string): SourceKindRegistration | undefined {
  const entry = sourceKinds.get(sourceKind);
  if (!entry || !isRegistrationEnabled(entry)) return undefined;
  return entry;
}

/** Returns all currently enabled source cards in registration order. */
export function getRegisteredSourceCards(): Array<{
  sourceKind: string;
  entry: SourceCardRegistration;
}> {
  const out: Array<{ sourceKind: string; entry: SourceCardRegistration }> = [];
  for (const [sourceKind, entry] of sourceCards.entries()) {
    if (isRegistrationEnabled(entry)) {
      out.push({ sourceKind, entry });
    }
  }
  return out;
}

/**
 * Safely renders a source card, logging any synchronous exception and falling
 * back to `nothing` so a faulty provider cannot break the Triggers page or
 * sibling source cards.
 */
export function renderSourceCard(
  sourceKind: string,
  entry: SourceCardRegistration,
  ctx: SourceCardContext
): TemplateResult | typeof nothing {
  try {
    return entry.render(ctx);
  } catch (err) {
    console.error(`[triggers] source card render failed for ${sourceKind}:`, err);
    return nothing;
  }
}

/** Returns all currently enabled source entry-point registrations in registration order. */
export function getRegisteredSourceEntryPoints(): Array<{
  sourceKind: string;
  entry: SourceEntryPointsRegistration;
}> {
  const out: Array<{ sourceKind: string; entry: SourceEntryPointsRegistration }> = [];
  for (const [sourceKind, entry] of sourceEntryPoints.entries()) {
    if (isRegistrationEnabled(entry)) {
      out.push({ sourceKind, entry });
    }
  }
  return out;
}

/**
 * Safely renders a source's entry-point section, logging any synchronous
 * exception and falling back to `nothing` so a faulty provider cannot break
 * the Endpoints tab, webhook list, or sibling source entry points.
 */
export function renderSourceEntryPoints(
  sourceKind: string,
  entry: SourceEntryPointsRegistration,
  ctx: SourceEntryPointsContext
): TemplateResult | typeof nothing {
  try {
    return entry.render(ctx);
  } catch (err) {
    console.error(`[triggers] source entry points render failed for ${sourceKind}:`, err);
    return nothing;
  }
}

/** Returns the enabled form-authoring registration for `sourceKind`, if any. */
export function getFormAuthoring(sourceKind: string): FormAuthoringRegistration | undefined {
  const entry = formAuthorings.get(sourceKind);
  if (!entry || !isRegistrationEnabled(entry)) return undefined;
  return entry;
}

/**
 * Safely renders a form-authoring pane, logging any synchronous exception and
 * returning `null` so the caller can fall back to the CEL editor instead of
 * breaking the Rules dialog.
 */
export function renderFormAuthoring(
  sourceKind: string,
  entry: FormAuthoringRegistration,
  ctx: FormAuthoringContext
): TemplateResult | typeof nothing | null {
  try {
    return entry.render(ctx);
  } catch (err) {
    console.error(`[triggers] form authoring render failed for ${sourceKind}:`, err);
    return null;
  }
}

/** Returns the enabled event-columns registration for `sourceKind`, if any. */
export function getEventColumnsRegistration(
  sourceKind: string
): EventColumnsRegistration | undefined {
  const entry = eventColumns.get(sourceKind);
  if (!entry || !isRegistrationEnabled(entry)) return undefined;
  return entry;
}

/** Returns extra columns for `sourceKind` from its enabled registration, or []. */
export function getEventColumns(sourceKind: string): EventColumnDef[] {
  const entry = getEventColumnsRegistration(sourceKind);
  if (!entry) return [];
  try {
    const cols = entry.columns(sourceKind);
    return Array.isArray(cols) ? cols : [];
  } catch (err) {
    console.error(`[triggers] event columns hook failed for ${sourceKind}:`, err);
    return [];
  }
}

/**
 * Safely renders a single event column cell as plain text, catching any
 * extension error so a faulty provider cannot break the Events or History table.
 */
export function renderEventColumnCell(col: EventColumnDef, event: TriggerEventSummary): string {
  try {
    const value = col.render(event);
    return typeof value === 'string' ? value : String(value ?? '—');
  } catch (err) {
    console.error(`[triggers] event column render failed for ${col.id}:`, err);
    return '—';
  }
}

/** Returns the enabled event-detail registration for `sourceKind`, if any. */
export function getEventDetail(sourceKind: string): EventDetailRegistration | undefined {
  const entry = eventDetails.get(sourceKind);
  if (!entry || !isRegistrationEnabled(entry)) return undefined;
  return entry;
}

/**
 * Safely renders a per-source event detail section, logging any synchronous
 * exception and falling back to `nothing` so a faulty provider cannot break
 * the Event detail dialog.
 */
export function renderEventDetail(
  sourceKind: string,
  entry: EventDetailRegistration,
  event: TriggerEventDetail
): TemplateResult | typeof nothing {
  try {
    return entry.render(event);
  } catch (err) {
    console.error(`[triggers] event detail render failed for ${sourceKind}:`, err);
    return nothing;
  }
}

/** Returns the enabled action-editor registration for `actionType`, if any. */
export function getActionEditor(actionType: string): ActionEditorRegistration | undefined {
  const entry = actionEditors.get(actionType);
  if (!entry || failedActionEditors.has(entry) || !isRegistrationEnabled(entry)) return undefined;
  return entry;
}

/**
 * Returns all currently enabled custom action editors in registration order.
 * When `sourceKind` is provided, entries with a non-empty `sourceKinds` filter
 * are included only when they match `sourceKind`.
 */
export function getRegisteredActionEditors(sourceKind?: string): Array<{
  actionType: string;
  entry: ActionEditorRegistration;
}> {
  const out: Array<{ actionType: string; entry: ActionEditorRegistration }> = [];
  for (const [actionType, entry] of actionEditors.entries()) {
    if (failedActionEditors.has(entry) || !isRegistrationEnabled(entry)) continue;
    if (
      sourceKind &&
      entry.sourceKinds &&
      entry.sourceKinds.length > 0 &&
      !entry.sourceKinds.includes(sourceKind)
    ) {
      continue;
    }
    out.push({ actionType, entry });
  }
  return out;
}

/**
 * Evaluates a source kind's `manage` hook for `rule`, refusing any result
 * whose `href` is not a safe same-origin app path. Exceptions are logged and
 * fall back to `null` so a faulty extension cannot break the Rules table.
 */
export function getManagedRuleLink(rule: TriggerDefinition): ManagedRuleLink | null {
  const kind = rule.source?.kind;
  if (!kind) return null;
  const reg = getSourceKind(kind);
  if (!reg?.manage) return null;
  try {
    const res = reg.manage(rule);
    if (!res || !isSafeAppPath(res.href)) return null;
    if (res.detach !== undefined) {
      const hasValidDetach =
        typeof res.detach.label === 'string' &&
        res.detach.label.trim() !== '' &&
        typeof res.detach.confirmText === 'string' &&
        res.detach.confirmText.trim() !== '';
      if (!hasValidDetach) {
        const { detach: _ignored, ...rest } = res;
        return rest;
      }
    }
    return res;
  } catch (err) {
    console.error(`[triggers] manage hook failed for ${kind}:`, err);
    return null;
  }
}

/**
 * Evaluates a source kind's `createRedirect` hook, forwarding `presetId` only
 * when it appears in the registration's declared `presetIds` vocabulary, and
 * refusing any target that is not a safe same-origin app path. Exceptions are
 * logged and fall back to `null` so a faulty extension cannot break page boot.
 */
export function getCreateRedirectUrl(
  sourceKind: string,
  projectId: string,
  presetId?: string
): string | null {
  if (!sourceKind || !projectId) return null;
  const reg = getSourceKind(sourceKind);
  if (!reg?.createRedirect) return null;
  const validPresetId =
    presetId && reg.presetIds && reg.presetIds.includes(presetId) ? presetId : undefined;
  try {
    const target = reg.createRedirect(projectId, validPresetId);
    return isSafeAppPath(target) ? target : null;
  } catch (err) {
    console.error(`[triggers] createRedirect hook failed for ${sourceKind}:`, err);
    return null;
  }
}

export const SOURCE_EXTENSIONS_CHANGED_EVENT = 'scion-trigger-source-extensions-changed';

/**
 * Notifies mounted trigger views that a hub-gated source extension's
 * availability changed and pickers/filters should re-render.
 */
export function notifySourceExtensionsChanged(): void {
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(new CustomEvent(SOURCE_EXTENSIONS_CHANGED_EVENT));
  }
}

/**
 * Invokes the optional `probe()` hook on every registered source kind so
 * hub-gated providers can refresh their availability on component connect.
 * Probe rejections are caught and logged so one failing provider cannot break
 * the Triggers page.
 */
export function probeRegisteredSourceKinds(): void {
  for (const [sourceKind, entry] of sourceKinds.entries()) {
    if (!entry.probe) continue;
    void Promise.resolve()
      .then(() => entry.probe?.())
      .catch((err) => {
        console.error(`[triggers] source kind probe failed for ${sourceKind}:`, err);
      });
  }
}

export interface SourceTestContext {
  projectId: string;
  sourceKind: string;
  sourceId: string;
  sourceName?: string;
  triggerIds?: readonly string[];
}

export interface SourceTestRegistration {
  /** Provider-owned availability gate. */
  isEnabled?: () => boolean;
  /** Whether live test sends are supported for this source kind. */
  live: boolean;
  /** Optional lazy loader invoked once before rendering. */
  load?: () => Promise<unknown>;
  /** Renders the source's test/preview panel. */
  render: (ctx: SourceTestContext) => TemplateResult | typeof nothing;
}

const sourceTests = new Map<string, SourceTestRegistration>();

export function registerSourceTest(sourceKind: string, reg: SourceTestRegistration): void {
  sourceTests.set(sourceKind, reg);
}

export function getSourceTest(sourceKind: string): SourceTestRegistration | undefined {
  const reg = sourceTests.get(sourceKind);
  if (!reg) return undefined;
  if (reg.isEnabled && !reg.isEnabled()) return undefined;
  return reg;
}

/**
 * @internal test-only: clears all registered source extensions.
 */
export function clearSourceExtensionsForTests(): void {
  sourceKinds.clear();
  sourceCards.clear();
  sourceEntryPoints.clear();
  formAuthorings.clear();
  eventColumns.clear();
  eventDetails.clear();
  actionEditors.clear();
  sourceTests.clear();
}
