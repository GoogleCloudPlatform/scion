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
 * Ordered action-row list editor for Triggers (Stage 2 §9.1, P9 actions[] readiness).
 *
 * Designed as an ordered list of action rows so it works with one action today
 * and scales to 1..8 actions once P9 (ptone/scion#9065) lands on the Hub.
 *
 * P9 HOOK: Set `multiActionEnabled = true` (and send `actions` instead of scalar
 * `action` in `trigger-list.ts`) once the Hub accepts `actions[]`.
 *
 * Exported so source form-authoring panes can render or preview actions.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { autoResizeTextareaStyles } from '../shared/styles.js';
import {
  formatRedactedExecSummary,
  splitAgentRef,
  stripOfflineStartFields,
  type ProjectAgentOption,
  type TriggerActionSpec,
} from './types.js';
import {
  buildCustomActionDefault,
  ensureExtensionLoaded,
  getActionEditor,
  getRegisteredActionEditors,
  getSourceKind,
  isActionEditorFailed,
  markActionEditorFailed,
  mergeCustomActionUpdate,
  type ActionEditorRegistration,
} from './source-extensions.js';

const MAX_P9_ACTIONS = 8;

export function createDefaultMessageAction(): TriggerActionSpec {
  return {
    type: 'message',
    agentId: '',
    message: '',
    wake: false,
    interrupt: false,
    plain: false,
    offline: 'skip',
    queueTtlSeconds: 86400,
  };
}

export function createDefaultDispatchAction(): TriggerActionSpec {
  return {
    type: 'dispatch_agent',
    template: '',
    agentName: '',
    task: '',
    branch: '',
    labels: {},
    ephemeral: false,
    nameConflict: 'suffix',
    reuseMessage: '',
  };
}

/**
 * Shared read-only display of hub-derived untrusted event variable paths for
 * both message and dispatch_agent actions (ptone/scion#9776, untrusted_optin v1).
 */
@customElement('scion-trigger-untrusted-vars')
export class ScionTriggerUntrustedVars extends LitElement {
  @property({ type: Array })
  vars: string[] = [];

  @property({ type: Number })
  actionIndex = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .untrusted-readonly {
      padding: 0.5rem 0.625rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .untrusted-readonly-label {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .untrusted-readonly-list {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .untrusted-readonly-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .untrusted-var-chip {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      padding: 0.125rem 0.375rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      color: var(--scion-text);
    }
  `;

  override render() {
    if (!this.vars || this.vars.length === 0) {
      return nothing;
    }
    return html`
      <div class="untrusted-readonly" data-untrusted-vars-display=${this.actionIndex}>
        <div class="untrusted-readonly-label">Event values inserted as data, not instructions:</div>
        <div class="untrusted-readonly-list">
          ${this.vars.map((v) => html`<code class="untrusted-var-chip">${v}</code>`)}
        </div>
        <div class="untrusted-readonly-hint">Recomputed on save.</div>
      </div>
    `;
  }
}

@customElement('scion-trigger-action-editor')
export class ScionTriggerActionEditor extends LitElement {
  @property({ type: Array })
  actions: TriggerActionSpec[] = [createDefaultMessageAction()];

  @property({ type: Array })
  agents: ProjectAgentOption[] = [];

  @property({ type: String })
  subjectMode = 'new';

  /** Source kind of the owning rule, used to filter source-scoped custom action editors. */
  @property({ type: String })
  sourceKind = '';

  @property({ type: Boolean })
  readonly = false;

  /**
   * Multi-action support (P9, ptone/scion#9065 / ptone/scion#9785): enables
   * adding/removing/reordering up to 8 ordered actions per trigger.
   */
  @property({ type: Boolean })
  multiActionEnabled = true;

  private loadedActionEditors = new WeakSet<object>();
  private failedRenderNotified = new WeakSet<ActionEditorRegistration>();

  static override styles = [
    autoResizeTextareaStyles,
    css`
      :host {
        display: block;
      }

      .actions-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        margin-bottom: 0.5rem;
      }

      .actions-label {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .action-list {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .action-card {
        padding: 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .action-card-top {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .effective-role-row {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .effective-role-label {
        font-weight: 500;
        color: var(--scion-text);
      }

      .effective-role-value {
        font-family: var(--scion-font-mono);
      }

      .order-badge {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        min-width: 1.5rem;
        height: 1.5rem;
        padding: 0 0.375rem;
        font-size: 0.75rem;
        font-weight: 600;
        font-family: var(--scion-font-mono);
        color: var(--scion-text-muted);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
      }

      .row-actions {
        display: flex;
        align-items: center;
        gap: 0.25rem;
        margin-left: auto;
      }

      .field-grid {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.75rem;
      }

      .toggles-row {
        display: flex;
        flex-wrap: wrap;
        gap: 1rem;
        align-items: center;
      }

      .help-text {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .labels-editor {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .labels-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        font-size: 0.8125rem;
        font-weight: 500;
        color: var(--scion-text);
      }

      .label-pair {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .label-pair sl-input {
        flex: 1;
      }

      .redacted-box {
        padding: 0.625rem 0.75rem;
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }
    `,
  ];

  private emitActions(next: TriggerActionSpec[]): void {
    this.actions = next;
    this.dispatchEvent(
      new CustomEvent<{ actions: TriggerActionSpec[] }>('actions-changed', {
        detail: { actions: next },
        bubbles: true,
        composed: true,
      })
    );
  }

  private updateAction(index: number, patch: Partial<TriggerActionSpec>): void {
    if (this.readonly) return;
    const next = this.actions.map((a, i) => (i === index ? { ...a, ...patch } : a));
    this.emitActions(next);
  }

  private switchActionType(index: number, nextType: string): void {
    if (this.readonly) return;
    let replacement: TriggerActionSpec;
    if (nextType === 'dispatch_agent') {
      replacement = createDefaultDispatchAction();
    } else if (nextType === 'message') {
      replacement = createDefaultMessageAction();
    } else {
      const custom = nextType !== 'exec' ? getActionEditor(nextType) : undefined;
      replacement = buildCustomActionDefault(nextType, custom);
    }
    const next = this.actions.map((a, i) => (i === index ? replacement : a));
    this.emitActions(next);
  }

  private addAction(): void {
    if (this.readonly || !this.multiActionEnabled || this.actions.length >= MAX_P9_ACTIONS) {
      return;
    }
    this.emitActions([...this.actions, createDefaultMessageAction()]);
  }

  private removeAction(index: number): void {
    if (this.readonly || !this.multiActionEnabled || this.actions.length <= 1) return;
    this.emitActions(this.actions.filter((_, i) => i !== index));
  }

  private moveAction(index: number, delta: -1 | 1): void {
    if (this.readonly || !this.multiActionEnabled) return;
    const target = index + delta;
    if (target < 0 || target >= this.actions.length) return;
    const next = [...this.actions];
    const [item] = next.splice(index, 1);
    next.splice(target, 0, item);
    this.emitActions(next);
  }

  private renderMessageFields(action: TriggerActionSpec, index: number) {
    return html`
      <div class="field-grid">
        ${this.agents.length > 0
          ? html`
              <sl-select
                label="Target agent"
                size="small"
                hoist
                clearable
                ?disabled=${this.readonly}
                .value=${action.agentId || ''}
                data-action-agent=${index}
                @sl-change=${(e: Event) => {
                  const val = (e.target as HTMLSelectElement).value;
                  const chosen = this.agents.find((a) => a.id === val);
                  this.updateAction(index, {
                    agentId: val,
                    agentName: chosen?.name ?? '',
                  });
                }}
              >
                ${this.agents.map((ag) => html`<sl-option value=${ag.id}>${ag.name}</sl-option>`)}
              </sl-select>
            `
          : html`
              <sl-input
                label="Target agent ID or name"
                size="small"
                placeholder="agent-id or name"
                ?readonly=${this.readonly}
                .value=${action.agentId || action.agentName || ''}
                data-action-agent=${index}
                @sl-input=${(e: Event) => {
                  const val = (e.target as HTMLInputElement).value;
                  this.updateAction(index, splitAgentRef(val));
                }}
              ></sl-input>
            `}
        <sl-select
          label="Offline behavior"
          size="small"
          hoist
          ?disabled=${this.readonly}
          .value=${action.offline || 'skip'}
          data-action-offline=${index}
          @sl-change=${(e: Event) => {
            const val = (e.target as HTMLSelectElement).value;
            if (val === 'queue') {
              const next = this.actions.map((a, i) => {
                if (i !== index) return a;
                return stripOfflineStartFields({
                  ...a,
                  offline: val,
                  queueTtlSeconds: a.queueTtlSeconds || 86400,
                });
              });
              this.emitActions(next);
            } else if (val === 'start') {
              const next = this.actions.map((a, i) => {
                if (i !== index) return a;
                const copy = { ...a, offline: val };
                delete copy.queueTtlSeconds;
                return copy;
              });
              this.emitActions(next);
            } else {
              const next = this.actions.map((a, i) => {
                if (i !== index) return a;
                const copy = { ...a, offline: val };
                delete copy.queueTtlSeconds;
                return stripOfflineStartFields(copy);
              });
              this.emitActions(next);
            }
          }}
        >
          <sl-option value="skip">Skip if offline</sl-option>
          <sl-option value="queue">Queue while offline</sl-option>
          <sl-option value="start">Start from template if stopped/absent</sl-option>
        </sl-select>
      </div>

      ${action.offline === 'queue'
        ? html`
            <sl-input
              label="Queue TTL (seconds)"
              type="number"
              size="small"
              min="60"
              max="172800"
              help-text="60 to 172800 seconds (default 86400 = 24h, max 48h)"
              ?readonly=${this.readonly}
              .value=${String(action.queueTtlSeconds ?? 86400)}
              data-action-queue-ttl=${index}
              @sl-input=${(e: Event) => {
                const n = parseInt((e.target as HTMLInputElement).value, 10);
                this.updateAction(index, {
                  queueTtlSeconds: Number.isFinite(n) ? n : 86400,
                });
              }}
            ></sl-input>
          `
        : nothing}
      ${action.offline === 'start'
        ? html`
            <sl-input
              label="Fallback template"
              size="small"
              required
              placeholder="e.g. default"
              help-text="Required when offline is start. Used to start a new agent if the target is stopped or absent (suspended targets keep wake behavior)."
              ?readonly=${this.readonly}
              .value=${action.template || ''}
              data-action-offline-template=${index}
              @sl-input=${(e: Event) => {
                this.updateAction(index, {
                  template: (e.target as HTMLInputElement).value,
                });
              }}
            ></sl-input>
          `
        : nothing}
      ${getSourceKind(this.sourceKind)?.supportsMessageHistory || action.history
        ? html`
            <div class="field-row">
              <sl-input
                label="History messages"
                type="number"
                size="small"
                min="1"
                max="50"
                placeholder="e.g. 10"
                help-text="Up to 50 preceding messages (target agent must be a conversation participant)"
                ?readonly=${this.readonly}
                .value=${action.history?.messages ? String(action.history.messages) : ''}
                data-action-history-messages=${index}
                @sl-input=${(e: Event) => {
                  const raw = (e.target as HTMLInputElement).value.trim();
                  const n = raw === '' ? undefined : parseInt(raw, 10);
                  const since = action.history?.since || undefined;
                  if ((n === undefined || !Number.isFinite(n) || n <= 0) && !since) {
                    const next = this.actions.map((a, i) => {
                      if (i !== index) return a;
                      const copy = { ...a };
                      delete copy.history;
                      return copy;
                    });
                    this.emitActions(next);
                  } else {
                    const nextHistory: { messages?: number; since?: string } = {};
                    if (n !== undefined && Number.isFinite(n) && n > 0) {
                      nextHistory.messages = n;
                    }
                    if (since) {
                      nextHistory.since = since;
                    }
                    this.updateAction(index, { history: nextHistory });
                  }
                }}
              ></sl-input>

              <sl-input
                label="History since"
                size="small"
                placeholder="e.g. 30m, 2h"
                help-text="Duration lookback up to 24h"
                ?readonly=${this.readonly}
                .value=${action.history?.since || ''}
                data-action-history-since=${index}
                @sl-input=${(e: Event) => {
                  const since = (e.target as HTMLInputElement).value.trim();
                  const messages = action.history?.messages || undefined;
                  if (!since && !messages) {
                    const next = this.actions.map((a, i) => {
                      if (i !== index) return a;
                      const copy = { ...a };
                      delete copy.history;
                      return copy;
                    });
                    this.emitActions(next);
                  } else {
                    const nextHistory: { messages?: number; since?: string } = {};
                    if (messages) {
                      nextHistory.messages = messages;
                    }
                    if (since) {
                      nextHistory.since = since;
                    }
                    this.updateAction(index, { history: nextHistory });
                  }
                }}
              ></sl-input>
            </div>
          `
        : nothing}

      <sl-textarea
        label="Message text"
        size="small"
        rows="3"
        resize="auto"
        placeholder="Webhook received: \${event.type}"
        help-text="Supports \${event.*} placeholders (use \${path?} for optional values). Untrusted placeholders are derived by the hub on save and inserted as data, not instructions."
        ?readonly=${this.readonly}
        .value=${action.message || ''}
        data-action-message=${index}
        @sl-input=${(e: Event) => {
          this.updateAction(index, { message: (e.target as HTMLTextAreaElement).value });
        }}
      ></sl-textarea>

      <scion-trigger-untrusted-vars
        .vars=${action.untrustedVars ?? []}
        .actionIndex=${index}
      ></scion-trigger-untrusted-vars>

      <div class="toggles-row">
        <sl-checkbox
          ?checked=${Boolean(action.wake)}
          ?disabled=${this.readonly}
          data-action-wake=${index}
          @sl-change=${(e: Event) => {
            this.updateAction(index, {
              wake: (e.target as HTMLInputElement).checked,
            });
          }}
          >Wake stopped agent</sl-checkbox
        >
        <sl-checkbox
          ?checked=${Boolean(action.interrupt)}
          ?disabled=${this.readonly}
          data-action-interrupt=${index}
          @sl-change=${(e: Event) => {
            this.updateAction(index, {
              interrupt: (e.target as HTMLInputElement).checked,
            });
          }}
          >Interrupt active turn</sl-checkbox
        >
        <sl-checkbox
          ?checked=${Boolean(action.plain)}
          ?disabled=${this.readonly}
          data-action-plain=${index}
          @sl-change=${(e: Event) => {
            this.updateAction(index, {
              plain: (e.target as HTMLInputElement).checked,
            });
          }}
          >Plain text (no framing)</sl-checkbox
        >
      </div>
    `;
  }

  private renderDispatchFields(action: TriggerActionSpec, index: number) {
    const labelEntries = Object.entries(action.labels ?? {});

    const updateLabelEntry = (oldKey: string, newKey: string, newVal: string) => {
      const next: Record<string, string> = {};
      for (const [k, v] of labelEntries) {
        if (k === oldKey) {
          if (newKey) next[newKey] = newVal;
        } else {
          next[k] = v;
        }
      }
      this.updateAction(index, { labels: next });
    };

    const addLabel = () => {
      const next = { ...(action.labels ?? {}) };
      let candidate = 'label';
      let n = 1;
      while (Object.prototype.hasOwnProperty.call(next, candidate)) {
        candidate = `label_${n++}`;
      }
      next[candidate] = '';
      this.updateAction(index, { labels: next });
    };

    const removeLabel = (key: string) => {
      const next = { ...(action.labels ?? {}) };
      delete next[key];
      this.updateAction(index, { labels: next });
    };

    return html`
      <div class="field-grid">
        <sl-input
          label="Template"
          size="small"
          placeholder="developer"
          required
          ?readonly=${this.readonly}
          .value=${action.template || ''}
          data-action-template=${index}
          @sl-input=${(e: Event) => {
            this.updateAction(index, { template: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>
        <sl-input
          label="Agent name template"
          size="small"
          placeholder="fix-\${event.attributes.number}"
          ?readonly=${this.readonly}
          .value=${action.agentName || ''}
          data-action-agent-name=${index}
          @sl-input=${(e: Event) => {
            this.updateAction(index, { agentName: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>
      </div>

      <sl-textarea
        label="Task prompt"
        size="small"
        rows="3"
        resize="auto"
        placeholder="Investigate event \${event.id}"
        help-text="Untrusted placeholders are derived by the hub on save and inserted as data, not instructions."
        ?readonly=${this.readonly}
        .value=${action.task || ''}
        data-action-task=${index}
        @sl-input=${(e: Event) => {
          this.updateAction(index, { task: (e.target as HTMLTextAreaElement).value });
        }}
      ></sl-textarea>

      <div class="field-grid">
        <sl-input
          label="Branch template"
          size="small"
          placeholder="main"
          ?readonly=${this.readonly}
          .value=${action.branch || ''}
          data-action-branch=${index}
          @sl-input=${(e: Event) => {
            this.updateAction(index, { branch: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>
        <sl-select
          label="Name conflict"
          size="small"
          hoist
          ?disabled=${this.readonly}
          .value=${action.nameConflict || 'suffix'}
          data-action-name-conflict=${index}
          @sl-change=${(e: Event) => {
            this.updateAction(index, {
              nameConflict: (e.target as HTMLSelectElement).value,
            });
          }}
        >
          <sl-option value="suffix">Append random suffix</sl-option>
          <sl-option value="skip">Skip fire on conflict</sl-option>
        </sl-select>
      </div>

      ${this.subjectMode === 'reuse'
        ? html`
            <sl-textarea
              label="Reuse message"
              size="small"
              rows="2"
              placeholder="Follow-up event received for \${event.subject}"
              ?readonly=${this.readonly}
              .value=${action.reuseMessage || ''}
              data-action-reuse-message=${index}
              @sl-input=${(e: Event) => {
                this.updateAction(index, {
                  reuseMessage: (e.target as HTMLTextAreaElement).value,
                });
              }}
            ></sl-textarea>
          `
        : nothing}
      ${action.effectiveAgentRole || action.agentRole
        ? html`
            <div class="effective-role-row" data-action-effective-role=${index}>
              <span class="effective-role-label">Effective role:</span>
              <span class="effective-role-value"
                >${action.effectiveAgentRole || action.agentRole}${action.agentRole &&
                (!action.effectiveAgentRole || action.effectiveAgentRole === action.agentRole) &&
                action.agentRoleSource
                  ? ` (${action.agentRoleSource})`
                  : ''}</span
              >
              ${!action.agentRole && action.effectiveAgentRole
                ? html`
                    <span class="stored-role-label" data-action-stored-role=${index}>
                      · Stored role: default (resolved at fire)
                    </span>
                  `
                : action.effectiveAgentRole &&
                    action.agentRole &&
                    action.effectiveAgentRole !== action.agentRole
                  ? html`
                      <span class="stored-role-label" data-action-stored-role=${index}>
                        · Stored role:
                        ${action.agentRole}${action.agentRoleSource
                          ? ` (${action.agentRoleSource})`
                          : ''}
                      </span>
                    `
                  : nothing}
            </div>
          `
        : nothing}

      <scion-trigger-untrusted-vars
        .vars=${action.untrustedVars ?? []}
        .actionIndex=${index}
      ></scion-trigger-untrusted-vars>

      <div class="labels-editor">
        <div class="labels-header">
          <span>Labels</span>
          ${this.readonly
            ? nothing
            : html`
                <sl-button size="small" variant="text" @click=${() => addLabel()}>
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  Add label
                </sl-button>
              `}
        </div>
        ${labelEntries.map(
          ([k, v]) => html`
            <div class="label-pair">
              <sl-input
                size="small"
                placeholder="key"
                ?readonly=${this.readonly}
                .value=${k}
                @sl-change=${(e: Event) =>
                  updateLabelEntry(k, (e.target as HTMLInputElement).value.trim(), v)}
              ></sl-input>
              <sl-input
                size="small"
                placeholder="value"
                ?readonly=${this.readonly}
                .value=${v}
                @sl-change=${(e: Event) =>
                  updateLabelEntry(k, k, (e.target as HTMLInputElement).value)}
              ></sl-input>
              ${this.readonly
                ? nothing
                : html`
                    <sl-icon-button
                      name="trash"
                      label="Remove label"
                      @click=${() => removeLabel(k)}
                    ></sl-icon-button>
                  `}
            </div>
          `
        )}
      </div>

      <div class="toggles-row">
        <sl-checkbox
          ?checked=${Boolean(action.ephemeral)}
          ?disabled=${this.readonly}
          data-action-ephemeral=${index}
          @sl-change=${(e: Event) => {
            this.updateAction(index, {
              ephemeral: (e.target as HTMLInputElement).checked,
            });
          }}
          >Ephemeral agent (when supported by hub)</sl-checkbox
        >
      </div>
    `;
  }

  private renderExecReadOnly(action: TriggerActionSpec, index: number) {
    // Never render unredacted command argv in the web UI (Stage 2 P8).
    return html`
      <div class="redacted-box" data-action-exec-redacted=${index}>
        ${formatRedactedExecSummary(action)}
        ${action.target || action.agentName || action.agentId
          ? html` — target: ${action.agentName || action.agentId || action.target}`
          : nothing}
        ${action.timeoutSeconds ? html` — timeout: ${action.timeoutSeconds}s` : nothing}
      </div>
      <div class="help-text">
        Exec command arguments are redacted in the web UI and must be managed via CLI.
      </div>
    `;
  }

  private renderCustomActionEditor(
    action: TriggerActionSpec,
    index: number,
    customEditor: ActionEditorRegistration
  ) {
    if (customEditor.load && !this.loadedActionEditors.has(customEditor)) {
      this.loadedActionEditors.add(customEditor);
      void ensureExtensionLoaded(customEditor)
        .then(() => this.requestUpdate())
        .catch((err) => {
          console.error(`[triggers] action editor load failed for ${action.type}:`, err);
          this.loadedActionEditors.delete(customEditor);
        });
    }
    try {
      const rendered = customEditor.render({
        action,
        readonly: this.readonly,
        onChange: (updated) => {
          if (this.readonly) return;
          if (isActionEditorFailed(customEditor)) return;
          if (this.actions[index] !== action) return;
          const merged = mergeCustomActionUpdate(action, updated, customEditor.ownedKeys);
          const next = this.actions.map((a, i) => (i === index ? merged : a));
          this.emitActions(next);
        },
      });
      return html`
        <div data-action-custom-editor=${index} data-action-custom-type=${action.type}>
          ${rendered}
        </div>
      `;
    } catch (err) {
      console.error(`[triggers] action editor render failed for ${action.type}:`, err);
      markActionEditorFailed(customEditor);
      if (!this.failedRenderNotified.has(customEditor)) {
        this.failedRenderNotified.add(customEditor);
        queueMicrotask(() => this.requestUpdate());
      }
      return this.renderReadOnlyOtherAction(action, index);
    }
  }

  private renderReadOnlyOtherAction(action: TriggerActionSpec, index: number) {
    return html`
      <div
        class="redacted-box"
        data-action-readonly=${index}
        data-action-readonly-type=${action.type}
      >
        <strong>${action.type}</strong>
        ${action.target ? html` — target: ${action.target}` : nothing}
        ${action.replyInThread ? html` (reply in thread)` : nothing}
        ${action.body ? html`<div style="margin-top: 0.375rem;">${action.body}</div>` : nothing}
      </div>
      <div class="help-text">
        This action type is displayed read-only here and preserved unchanged on edit.
      </div>
    `;
  }

  override render() {
    const rows = this.actions.length > 0 ? this.actions : [createDefaultMessageAction()];
    const registeredEditors = getRegisteredActionEditors(this.sourceKind || undefined).filter(
      ({ actionType }) =>
        actionType !== 'message' && actionType !== 'dispatch_agent' && actionType !== 'exec'
    );
    return html`
      <div class="actions-header">
        <span class="actions-label">${this.multiActionEnabled ? 'Actions' : 'Action'}</span>
        ${!this.readonly && this.multiActionEnabled && rows.length < MAX_P9_ACTIONS
          ? html`
              <sl-button
                size="small"
                variant="default"
                data-add-action-row
                @click=${() => this.addAction()}
              >
                <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                Add action
              </sl-button>
            `
          : nothing}
      </div>
      <div class="action-list">
        ${rows.map((action, index) => {
          const customEditor =
            action.type !== 'message' && action.type !== 'dispatch_agent' && action.type !== 'exec'
              ? getActionEditor(action.type)
              : undefined;
          const isEditableType =
            action.type === 'message' || action.type === 'dispatch_agent' || Boolean(customEditor);
          const rowRegisteredEditors =
            customEditor && !registeredEditors.some((e) => e.actionType === action.type)
              ? [...registeredEditors, { actionType: action.type, entry: customEditor }]
              : registeredEditors;
          return html`
            <div class="action-card" data-action-row=${index}>
              <div class="action-card-top">
                ${this.multiActionEnabled || rows.length > 1
                  ? html`<span class="order-badge">${index + 1}</span>`
                  : nothing}
                ${!isEditableType
                  ? html`<sl-badge variant="neutral">${action.type}</sl-badge>`
                  : html`
                      <sl-radio-group
                        label="Action type"
                        size="small"
                        .value=${action.type || 'message'}
                        data-action-type=${index}
                        @sl-change=${(e: Event) => {
                          const val = (e.target as HTMLInputElement).value;
                          this.switchActionType(index, val);
                        }}
                      >
                        <sl-radio-button value="message" ?disabled=${this.readonly}
                          >Message</sl-radio-button
                        >
                        <sl-radio-button value="dispatch_agent" ?disabled=${this.readonly}
                          >Dispatch agent</sl-radio-button
                        >
                        ${rowRegisteredEditors.map(
                          ({ actionType, entry }) => html`
                            <sl-radio-button value=${actionType} ?disabled=${this.readonly}
                              >${entry.label}</sl-radio-button
                            >
                          `
                        )}
                      </sl-radio-group>
                    `}
                ${!this.readonly && this.multiActionEnabled && rows.length > 1
                  ? html`
                      <div class="row-actions">
                        <sl-icon-button
                          name="arrow-up"
                          label="Move action up"
                          data-move-action-up=${index}
                          ?disabled=${index === 0}
                          @click=${() => this.moveAction(index, -1)}
                        ></sl-icon-button>
                        <sl-icon-button
                          name="arrow-down"
                          label="Move action down"
                          data-move-action-down=${index}
                          ?disabled=${index === rows.length - 1}
                          @click=${() => this.moveAction(index, 1)}
                        ></sl-icon-button>
                        <sl-icon-button
                          name="trash"
                          label="Remove action"
                          data-remove-action=${index}
                          @click=${() => this.removeAction(index)}
                        ></sl-icon-button>
                      </div>
                    `
                  : nothing}
              </div>

              ${action.type === 'dispatch_agent'
                ? this.renderDispatchFields(action, index)
                : action.type === 'exec'
                  ? this.renderExecReadOnly(action, index)
                  : action.type === 'message'
                    ? this.renderMessageFields(action, index)
                    : customEditor
                      ? this.renderCustomActionEditor(action, index, customEditor)
                      : this.renderReadOnlyOtherAction(action, index)}
            </div>
          `;
        })}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-action-editor': ScionTriggerActionEditor;
  }
}
