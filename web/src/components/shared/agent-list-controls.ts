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

import {
  css,
  html,
  nothing,
  type LitElement,
  type ReactiveController,
  type TemplateResult,
} from 'lit';
import { repeat } from 'lit/directives/repeat.js';
import {
  can,
  canLifecycle,
  canMessageAgent,
  isAgentRunning,
  isTerminalAvailable,
  type Agent,
  type AgentLifecycleAction,
} from '../../shared/types.js';
import type { ColumnDef } from '../../shared/agent-columns.js';
import { isNeverSuspendActive, showSuspendAction } from '../../shared/never-suspend.js';
import { getDenialMessage } from '../../shared/message-mode.js';
import { terminalHref } from '../../client/open-terminal.js';
import './quick-message-dialog.js';
import { showToast } from '../../utils/toast.js';

export type AgentActionsLayout = 'list' | 'card';

export interface AgentDisplayColumnOptions<T extends string = string> {
  readonly columns: readonly ColumnDef<T>[];
  readonly visible: ReadonlySet<T>;
  readonly onToggle: (id: T) => void;
  readonly onReset: () => void;
}

export interface AgentDisplayExpandOptions {
  readonly expanded: boolean;
  readonly onToggle: () => void;
  readonly onReset: () => void;
}

export interface AgentDisplayMenuOptions<T extends string = string> {
  readonly list: boolean;
  readonly columns?: AgentDisplayColumnOptions<T> | undefined;
  readonly expand?: AgentDisplayExpandOptions | undefined;
}

interface Action {
  id: AgentLifecycleAction;
  label: string;
  icon: string;
}

function secondaryActions(agent: Agent, lifecycle: boolean): Action[] {
  const items: Action[] = [];
  if (lifecycle && isAgentRunning(agent)) {
    if (showSuspendAction(agent)) {
      items.push({
        id: 'suspend',
        label: isNeverSuspendActive(agent) ? 'Force suspend' : 'Suspend',
        icon: 'pause-circle',
      });
    }
    items.push({ id: 'stop', label: 'Stop', icon: 'stop-circle' });
  } else if (lifecycle && agent.phase === 'error') {
    items.push({ id: 'force-resume', label: 'Resume (best effort)', icon: 'arrow-clockwise' });
  }
  if (can(agent._capabilities, 'delete'))
    items.push({ id: 'delete', label: 'Delete', icon: 'trash' });
  return items;
}

type DisplayOption = 'compact' | 'colors';

function readDisplayOption(option: DisplayOption): boolean {
  try {
    return localStorage.getItem(`scion-agent-${option}`) !== 'false';
  } catch {
    return true;
  }
}

// One transient menu per page. Keep the trigger identity as well as the id:
// project rows can be reused for another agent when a live sort changes.
export class AgentListControls implements ReactiveController {
  private actionSignature = '';
  private selectedId?: string | undefined;
  private trigger?: HTMLButtonElement | undefined;
  private menu?: HTMLElement | undefined;
  private listeners?: AbortController;
  private messageTarget?: { id: string; name: string; opener: HTMLButtonElement } | undefined;
  private compact = readDisplayOption('compact');
  private colored = readDisplayOption('colors');
  private optionsOpen = false;

  constructor(
    private host: LitElement,
    private run: (id: string, action: AgentLifecycleAction, event: MouseEvent) => void
  ) {
    host.addController(this);
  }

  hostDisconnected(): void {
    this.dismiss();
    this.messageTarget = undefined;
    this.optionsOpen = false;
  }

  hostUpdated(): void {
    if (!this.trigger) return;
    const popup = this.trigger.nextElementSibling;
    if (
      !this.trigger.isConnected ||
      this.trigger.dataset.agentId !== this.selectedId ||
      !(popup instanceof HTMLElement) ||
      !popup.classList.contains('agent-menu')
    ) {
      this.dismiss();
      return;
    }
    if (this.menu === popup) {
      this.position();
      return;
    }
    this.menu = popup;
    popup.showPopover?.();
    this.position();
    popup.querySelector('button')?.focus({ preventScroll: true });
    this.listeners = new AbortController();
    const options = { capture: true, signal: this.listeners.signal };
    // Scroll events do not cross a shadow boundary. Include the shell's main scroller.
    let root: Node = this.host.renderRoot;
    while (root instanceof ShadowRoot) {
      root.addEventListener('scroll', this.onScroll, options);
      root = root.host.getRootNode();
    }
    window.addEventListener('scroll', this.onScroll, options);
    window.addEventListener('resize', this.dismiss, options);
    window.addEventListener('pointerdown', this.onOutside, options);
    window.addEventListener('focusin', this.onOutside, options);
  }

  private onOutside = (event: Event): void => {
    const path = event.composedPath();
    if (this.menu && this.trigger && !path.includes(this.menu) && !path.includes(this.trigger))
      this.dismiss();
  };

  private onScroll = (event: Event): void => {
    if (event.target !== this.menu) this.dismiss();
  };

  private position(): void {
    if (!this.trigger || !this.menu) return;
    const rect = this.trigger.getBoundingClientRect();
    const menu = this.menu;
    const top =
      rect.bottom + menu.offsetHeight + 8 > window.innerHeight
        ? rect.top - menu.offsetHeight - 4
        : rect.bottom + 4;
    menu.style.top = Math.max(4, Math.min(top, window.innerHeight - menu.offsetHeight - 4)) + 'px';
    menu.style.left =
      Math.max(
        4,
        Math.min(rect.right - menu.offsetWidth, window.innerWidth - menu.offsetWidth - 4)
      ) + 'px';
  }

  private dismiss = (): void => {
    if (!this.trigger) return;
    this.listeners?.abort();
    const menu = this.menu;
    this.menu = undefined;
    this.trigger = undefined;
    this.selectedId = undefined;
    if (menu?.isConnected) menu.hidePopover?.();
    this.host.requestUpdate();
  };

  private closeAndFocus(): void {
    const trigger = this.trigger;
    this.dismiss();
    trigger?.focus({ preventScroll: true });
  }

  private navigate = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      this.closeAndFocus();
    }
    if (!this.menu || !['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(e.key)) return;
    e.preventDefault();
    const buttons = Array.from(this.menu.querySelectorAll('button'));
    const index = buttons.indexOf(e.target as HTMLButtonElement);
    const next =
      e.key === 'Home'
        ? 0
        : e.key === 'End'
          ? buttons.length - 1
          : (index + (e.key === 'ArrowDown' ? 1 : -1) + buttons.length) % buttons.length;
    buttons[next]?.focus();
  };

  private more(agent: Agent, items: Action[], busy: boolean): TemplateResult | typeof nothing {
    if (!items.length) return nothing;
    // An SSE change must never turn the focused Suspend button into Delete.
    const signature = items.map((item) => item.label).join('|');
    const open = this.selectedId === agent.id && !busy && this.actionSignature === signature;
    return html`<button
        type="button"
        class="agent-more"
        aria-label=${'More actions for ' + agent.name}
        title="More actions"
        data-agent-id=${agent.id}
        aria-haspopup="dialog"
        aria-expanded=${String(open)}
        ?disabled=${busy}
        @click=${(e: MouseEvent): void => {
          if (open) {
            this.dismiss();
            return;
          }
          this.dismiss();
          this.selectedId = agent.id;
          this.actionSignature = signature;
          this.trigger = e.currentTarget as HTMLButtonElement;
          this.host.requestUpdate();
        }}
      >
        <sl-icon name="three-dots"></sl-icon>
      </button>
      ${open
        ? html`<div
            class="agent-menu"
            role="dialog"
            aria-label=${'Actions for ' + agent.name}
            popover="manual"
            @keydown=${this.navigate}
          >
            ${items.map(
              ({ id, label, icon }) =>
                html`<button
                  type="button"
                  data-action=${id}
                  @click=${(event: MouseEvent): void => {
                    this.closeAndFocus();
                    this.run(agent.id, id, event);
                  }}
                >
                  <sl-icon name=${icon}></sl-icon>${label}
                </button>`
            )}
          </div>`
        : nothing}`;
  }

  private inlineActions(
    agent: Agent,
    items: Action[],
    busy: boolean
  ): TemplateResult | typeof nothing {
    if (!items.length) return nothing;
    // Key by action id and label so a live update removes a disappeared or
    // relabeled button instead of reusing the focused node for another action
    // (for example turning focused Suspend into Delete).
    return html`${repeat(
      items,
      (item) => `${item.id}:${item.label}`,
      ({ id, label, icon }) =>
        html`<button
          type="button"
          class="agent-action"
          data-action=${id}
          title=${label}
          aria-label=${label + ' ' + agent.name}
          ?disabled=${busy}
          @click=${(event: MouseEvent): void => this.run(agent.id, id, event)}
        >
          <sl-icon name=${icon}></sl-icon>
        </button>`
    )}`;
  }

  renderActions(
    agent: Agent,
    busy: boolean,
    deleting: boolean,
    layout: AgentActionsLayout = 'list'
  ): TemplateResult | typeof nothing {
    if (deleting) return nothing;
    const lifecycle = canLifecycle(agent._capabilities);
    const denied = agent._messageability?.canMessage === false;
    const message =
      agent.messageMode !== 'none' && (denied || canMessageAgent(agent._capabilities));
    const start = agent.phase === 'suspended' ? 'resume' : 'start';
    const label = start === 'start' ? 'Start' : 'Resume';
    const secondary = secondaryActions(agent, lifecycle);
    return html`
      ${message
        ? html`<sl-tooltip
            content=${denied
              ? getDenialMessage(agent._messageability!.reason, agent.name)
              : 'Message'}
          >
            <button
              type="button"
              class="agent-message"
              data-agent-id=${agent.id}
              aria-label=${'Message ' + agent.name}
              aria-disabled=${String(denied)}
              @click=${(event: MouseEvent): void => {
                if (denied) return;
                this.messageTarget = {
                  id: agent.id,
                  name: agent.name,
                  opener: event.currentTarget as HTMLButtonElement,
                };
                this.host.requestUpdate();
              }}
            >
              <sl-icon name="chat-dots"></sl-icon></button
          ></sl-tooltip>`
        : nothing}
      ${can(agent._capabilities, 'attach')
        ? html` <sl-button
            class="agent-terminal"
            size="small"
            variant="text"
            href=${terminalHref(agent.id)}
            ?disabled=${!isTerminalAvailable(agent)}
            aria-label="Terminal"
            title="Terminal"
          >
            <sl-icon name="terminal"></sl-icon
            ><span class="action-label">Terminal for ${agent.name}</span>
          </sl-button>`
        : nothing}
      ${lifecycle && !isAgentRunning(agent)
        ? html`<button
            type="button"
            class="agent-play"
            title=${label}
            aria-label=${label + ' ' + agent.name}
            ?disabled=${busy}
            @click=${(e: MouseEvent): void => this.run(agent.id, start, e)}
          >
            <sl-icon name="play-circle"></sl-icon>
          </button>`
        : nothing}
      ${layout === 'card'
        ? this.inlineActions(agent, secondary, busy)
        : this.compact
          ? this.more(agent, secondary, busy)
          : html`${this.inlineActions(agent, secondary, busy)}${this.more(agent, secondary, busy)}`}
    `;
  }

  renderDialog(): TemplateResult | typeof nothing {
    const target = this.messageTarget;
    return target
      ? html`<scion-quick-message-dialog
          open
          .agentId=${target.id}
          .agentName=${target.name}
          @message-accepted=${({ detail }: CustomEvent<string | undefined>): void => {
            if (detail === 'delivered' || detail === 'dispatched') {
              showToast(`Message sent to ${target.name}`, 'success');
            } else if (detail === 'held' || detail === 'deferred') {
              showToast(`Message for ${target.name} ${detail}`, 'neutral');
            } else if (detail === 'delivered_not_persisted') {
              showToast(`Message sent to ${target.name} but not saved`, 'warning');
            } else {
              showToast(`Delivery to ${target.name} unconfirmed`, 'warning');
            }
          }}
          @sl-request-close=${(): void => {
            // A send can complete after Escape and opening another draft.
            if (this.messageTarget !== target) return;
            this.messageTarget = undefined;
            this.host.requestUpdate();
            void this.host.updateComplete.then(() => {
              if (target.opener.isConnected && target.opener.dataset.agentId === target.id)
                target.opener.focus({ preventScroll: true });
            });
          }}
        ></scion-quick-message-dialog>`
      : nothing;
  }

  renderOptions<T extends string = string>(
    options: boolean | AgentDisplayMenuOptions<T>
  ): TemplateResult {
    const opts: AgentDisplayMenuOptions<T> =
      typeof options === 'boolean' ? { list: options } : options;
    const { list, columns, expand } = opts;
    const toggleableColumns = columns ? columns.columns.filter((col) => !col.pinned) : [];
    const columnsDefault =
      !columns ||
      toggleableColumns.every((col) => columns.visible.has(col.id) === col.defaultVisible);
    const isDefault =
      this.compact && this.colored && (!expand || !expand.expanded) && columnsDefault;

    return html`<sl-dropdown
      class="agent-options"
      placement="bottom-end"
      stay-open-on-select
      hoist
      @sl-show=${(e: Event): void => {
        if (e.target !== e.currentTarget) return;
        this.optionsOpen = true;
        this.host.requestUpdate();
      }}
      @sl-after-hide=${(e: Event): void => {
        if (e.target !== e.currentTarget) return;
        this.optionsOpen = false;
        this.host.requestUpdate();
      }}
    >
      <sl-button
        slot="trigger"
        size="small"
        title="Display options"
        data-testid="display-options-trigger"
      >
        <sl-icon name="sliders"></sl-icon><span class="display-label">Display</span>
      </sl-button>
      ${this.optionsOpen
        ? html`<sl-menu
            aria-label="Display options"
            @sl-select=${(event: CustomEvent<{ item: { value: string } }>): void => {
              const option = event.detail?.item?.value;
              if (!option) return;
              if (option === 'compact' || option === 'colors') {
                const key = option === 'compact' ? 'compact' : 'colored';
                this[key] = !this[key];
                if (option === 'compact') this.dismiss();
                try {
                  localStorage.setItem(`scion-agent-${option}`, String(this[key]));
                } catch {
                  // Keep the in-memory choice when storage is blocked or full.
                }
                this.host.requestUpdate();
                return;
              }
              if (option === 'expanded') {
                expand?.onToggle();
                return;
              }
              if (option.startsWith('column:')) {
                columns?.onToggle(option.slice('column:'.length) as T);
                return;
              }
              if (option === '__reset__') {
                this.compact = true;
                this.colored = true;
                this.dismiss();
                try {
                  localStorage.removeItem('scion-agent-compact');
                  localStorage.removeItem('scion-agent-colors');
                } catch {
                  // Keep the in-memory reset when storage is blocked or full.
                }
                expand?.onReset();
                columns?.onReset();
                this.host.requestUpdate();
              }
            }}
          >
            ${list
              ? html`<sl-menu-item
                  type="checkbox"
                  value="compact"
                  ?checked=${this.compact}
                  data-testid="display-toggle-compact"
                  >Compact rows</sl-menu-item
                >`
              : nothing}
            <sl-menu-item
              type="checkbox"
              value="colors"
              ?checked=${this.colored}
              data-testid="display-toggle-colors"
              >Colored icons</sl-menu-item
            >
            ${expand
              ? html`<sl-menu-item
                  type="checkbox"
                  value="expanded"
                  ?checked=${expand.expanded}
                  data-testid="display-toggle-expanded"
                  >Expand agents</sl-menu-item
                >`
              : nothing}
            ${list && columns
              ? html`
                  <sl-divider></sl-divider>
                  <sl-menu-label>Columns</sl-menu-label>
                  ${columns.columns.map(
                    (col) => html`
                      <sl-menu-item
                        type="checkbox"
                        value=${`column:${col.id}`}
                        ?checked=${Boolean(col.pinned) || columns.visible.has(col.id)}
                        ?disabled=${Boolean(col.pinned)}
                        data-testid="column-toggle-${col.id}"
                      >
                        ${col.label}
                      </sl-menu-item>
                    `
                  )}
                `
              : nothing}
            <sl-divider></sl-divider>
            <sl-menu-item
              value="__reset__"
              ?disabled=${isDefault}
              data-testid="display-reset-defaults"
            >
              Reset defaults
            </sl-menu-item>
          </sl-menu>`
        : nothing}
    </sl-dropdown>`;
  }

  get isCompact(): boolean {
    return this.compact;
  }
  get tableClass(): string {
    return this.compact ? 'agent-list compact' : 'agent-list';
  }
  get actionClass(): string {
    return this.colored ? 'row-tools colored' : 'row-tools';
  }
}

export const agentListStyles = css`
  .agent-options sl-icon {
    vertical-align: middle;
  }
  .display-label {
    margin-inline-start: 0.4rem;
  }
  .row-tools {
    display: flex;
    gap: 0.2rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .row-tools button,
  .agent-terminal::part(base) {
    box-sizing: border-box;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--scion-text);
    background: transparent;
    font: inherit;
    font-size: 0.875rem;
    border: none;
    border-radius: var(--scion-radius);
    cursor: pointer;
    min-height: 2rem;
    min-width: 2rem;
    padding: 0.4rem;
  }
  .agent-terminal::part(label) {
    display: flex;
    padding: 0;
    align-items: center;
  }
  .row-tools sl-icon {
    font-size: 1rem;
  }
  .row-tools.colored .agent-terminal:not([disabled]) sl-icon {
    color: light-dark(var(--scion-primary-700), var(--scion-primary-300));
  }
  .row-tools.colored .agent-play sl-icon {
    color: light-dark(var(--scion-success-700), var(--scion-success-400));
  }
  .row-tools.colored [data-action='suspend'] sl-icon {
    color: light-dark(var(--scion-warning-700), var(--scion-warning-400));
  }
  .row-tools button:hover,
  .agent-terminal:hover::part(base) {
    background: var(--scion-action-hover-primary-bg);
  }
  .row-tools button:focus-visible,
  .agent-terminal:focus-within::part(base) {
    outline: 2px solid var(--scion-primary);
    outline-offset: -2px;
  }
  .row-tools button:is(:disabled, [aria-disabled='true']) {
    opacity: 0.55;
    cursor: not-allowed;
  }
  .action-label {
    position: absolute;
    width: 1px;
    height: 1px;
    clip-path: inset(50%);
    overflow: hidden;
  }
  .agent-menu {
    position: fixed;
    z-index: 10;
    inset: auto;
    margin: 0;
    padding: 0.375rem;
    background: var(--scion-surface-raised);
    color: var(--scion-text);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-lg);
    box-shadow: var(--scion-shadow-md);
    max-height: calc(100dvh - 1rem);
  }
  .agent-menu button {
    display: flex;
    justify-content: flex-start;
    gap: 0.6rem;
    width: 100%;
    padding: 0.5rem 0.75rem;
  }
  .row-tools [data-action='delete'] {
    color: light-dark(var(--scion-danger-700), var(--scion-danger-400));
  }
  .agent-menu button + [data-action='delete'] {
    border-top: 1px solid var(--scion-border);
    margin-top: 0.25rem;
  }
  .row-tools [data-action='delete']:hover {
    background: var(--scion-action-hover-danger-bg);
  }
  .agent-list table tbody td {
    padding: 0.75rem;
  }
  .agent-list.compact table tbody td {
    padding: 0.45rem 0.7rem;
  }
  .agent-list .name-cell a,
  .agent-list .project-link {
    overflow-wrap: anywhere;
  }
  .agent-list .table-actions {
    justify-content: flex-end;
    min-width: max-content;
  }
  .agent-list {
    container: agent-list / inline-size;
  }
  /* In non-compact list mode, show secondary actions inline when the list
     container has enough width, and fall back to the overflow menu below the
     breakpoint so rows never wrap or trigger horizontal overflow. Compact mode
     always uses the overflow menu. */
  .agent-list:not(.compact) .agent-more {
    display: none;
  }
  @container agent-list (max-width: 960px) {
    .agent-list:not(.compact) .agent-action {
      display: none;
    }
    .agent-list:not(.compact) .agent-more {
      display: inline-flex;
    }
  }
  @media (max-width: 768px) {
    .display-label {
      position: absolute;
      width: 1px;
      height: 1px;
      clip-path: inset(50%);
      overflow: hidden;
    }
    .agent-list .hide-mobile {
      display: none;
    }
    .agent-list thead th.sortable::before {
      content: 'Sort by ';
      text-transform: none;
      font-weight: 400;
    }

    .row-tools button,
    .agent-terminal::part(base) {
      min-height: 44px;
      min-width: 44px;
    }

    .filter-bar .scope-toggle:first-of-type {
      display: grid;
      grid-template-columns: repeat(4, minmax(0, 1fr));
      width: 100%;
    }
    .filter-bar .scope-toggle:first-of-type button {
      justify-content: center;
      padding-inline: 0.25rem;
    }
    .filter-bar scion-filter-box {
      min-width: 0;
      flex: 1 1 12rem;
    }
  }
  @media (max-width: 420px) {
    .filter-bar .scope-toggle:first-of-type {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
    .filter-bar .scope-toggle:first-of-type button:nth-child(-n + 2) {
      border-bottom: 1px solid var(--scion-border);
    }
    .filter-bar .scope-toggle:first-of-type button:nth-child(2n) {
      border-right: 0;
    }
  }
  @container agent-list (max-width: 480px) {
    /* Reserve a single line for the controls. Long status text can use
       the height already occupied by the 44px touch targets. */
    .agent-list td:has(> scion-status-badge) {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      flex: 1 1 0;
    }
    .agent-list td > scion-status-badge {
      max-width: 100%;
    }
    .agent-list td > scion-status-badge::part(badge) {
      min-width: 0;
      white-space: normal;
      overflow-wrap: anywhere;
      text-wrap: balance;
      border-radius: var(--scion-radius-lg);
    }
    .agent-list .actions-cell .table-actions {
      flex-wrap: nowrap;
      gap: 0;
      margin-inline-end: -0.375rem;
    }
    /* Keep the 44px height and center each 16px icon in its own column. */
    .agent-list .table-actions button.agent-message,
    .agent-list .table-actions > button,
    .agent-list .table-actions > .agent-terminal::part(base) {
      min-width: 36px;
    }
  }
  @container agent-list (max-width: 880px) {
    .agent-task-column[data-empty] {
      display: none;
    }
    .agent-list table,
    .agent-list tbody,
    .agent-list thead {
      display: block;
    }
    .agent-list thead th.sortable {
      min-width: 0;
      flex: 1;
      padding: 0.65rem;
    }
    .agent-list thead tr {
      display: flex;
      flex-wrap: wrap;
    }
    .agent-list thead th:not(.sortable) {
      display: none;
    }
    .agent-list table tbody tr {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.25rem;
      padding: 0.85rem 0.65rem;
      border-bottom: 1px solid var(--scion-border);
    }
    .agent-list.compact table tbody tr {
      padding: 0.65rem;
    }
    .agent-list table tbody tr td,
    .agent-list.compact table tbody tr td {
      border: 0;
      padding: 0;
      min-width: 0;
      max-width: 100%;
    }
    .agent-list tbody td:first-child,
    .agent-list .agent-project {
      flex: 1 0 100%;
    }
    .agent-list td[data-label] {
      order: 2;
      font-size: 0.8125rem;
      margin-inline-end: 0.7rem;
      overflow-wrap: anywhere;
    }
    .agent-list td[data-label]::before {
      content: attr(data-label) ' ';
      color: var(--scion-text-muted);
    }
    .agent-list .agent-project,
    .agent-list .agent-task-column {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
    .agent-list .agent-task-column {
      order: -1;
      flex: 1 0 100%;
    }
    .agent-list tbody td:first-child {
      order: -2;
    }
    .agent-list .agent-task-column .task-cell {
      max-width: 100%;
      display: -webkit-box;
      -webkit-line-clamp: 2;
      -webkit-box-orient: vertical;
      overflow: hidden;
      overflow-wrap: anywhere;
    }
    .agent-list tbody .actions-cell {
      margin-left: auto;
      order: 3;
    }
    .agent-list .table-actions {
      min-width: 0;
    }
    .agent-list .name-cell a {
      padding-block: 0.4rem;
    }
  }
`;
