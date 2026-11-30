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
 * Shared consumer-neutral System One instance picker (`<scion-system-one-instance-picker>`).
 *
 * Contract (J16-1 / `j16-system-one-rows-brief.md` §2 & §2a):
 * - **Props:**
 *   - `.projectId: string` — project ID whose System One instances are inspected.
 *   - `.value?: string` — currently selected instance reference (empty/undefined = unbound).
 *   - `.readonly: boolean` — read-only display mode.
 * - **Events:**
 *   - `value-changed` (`CustomEvent<{ value: string | undefined }>`, `bubbles: true, composed: true`)
 *   - `instances-loaded` (`CustomEvent<{ total: number; usable: number }>`, `bubbles: true, composed: true`)
 * - **Network & Permissions:**
 *   - Reads **ONLY**:
 *     1. `GET /api/v1/projects/{id}/system-one/available-instances` (requires `ActionManageSystemOneInstances`)
 *     2. `GET /api/v1/projects/{id}/system-one/instances` (project allowlist)
 *   - No admin-route workaround, no new grant, and no provider/test/probe calls.
 *   - On `403`, `404`, or an empty list, renders a neutral hint ("No usable instance / not
 *     authorized to view instances") and **never blocks the host from saving**.
 *   - Distinguishes `discovered`, `enabled`, `allowlisted`, and `usable` states.
 *   - **Preserves** a current or custom `.value` that is not in the visible list as
 *     `"<name> — current (not visible to you)"` and never silently drops it.
 *   - **`usable` is a hint only, never an admission signal.** Admission comes from DIAL
 *     (or the host's server-authoritative capability signal).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../../client/api.js';

/** Summary entry returned by `GET /api/v1/projects/{id}/system-one/available-instances`. */
export interface SystemOneAvailableInstance {
  name: string;
  adapter: string;
  model?: string;
  enabled: boolean;
}

/** Classified project instance item combining discovery and allowlist reads. */
export interface ClassifiedSystemOneInstance {
  readonly name: string;
  readonly adapter?: string | undefined;
  readonly model?: string | undefined;
  /** Present in `GET .../system-one/available-instances`. */
  readonly discovered: boolean;
  /** Enabled flag from discovery (`undefined` if only known via allowlist). */
  readonly enabled?: boolean | undefined;
  /** Present in `GET .../system-one/instances` (project allowlist). */
  readonly allowlisted: boolean;
  /** Hint only (never admission): discovered, enabled, and allowlisted for this project. */
  readonly usable: boolean;
}

export interface InstancesLoadedDetail {
  total: number;
  usable: number;
}

/**
 * Pure helper combining `available-instances` and `instances` (allowlist) responses
 * into classified records distinguishing discovered / enabled / allowlisted / usable.
 */
export function classifyProjectInstances(
  available: readonly SystemOneAvailableInstance[] | null,
  allowlistedNames: readonly string[] | null
): ClassifiedSystemOneInstance[] {
  const allowSet = new Set<string>(allowlistedNames ?? []);
  const byName = new Map<string, ClassifiedSystemOneInstance>();

  for (const inst of available ?? []) {
    if (!inst?.name) continue;
    const allowlisted = allowSet.has(inst.name);
    const enabled = Boolean(inst.enabled);
    byName.set(inst.name, {
      name: inst.name,
      adapter: inst.adapter || undefined,
      model: inst.model || undefined,
      discovered: true,
      enabled,
      allowlisted,
      usable: enabled && allowlisted,
    });
  }

  for (const name of allowSet) {
    if (!name || byName.has(name)) continue;
    byName.set(name, {
      name,
      discovered: false,
      enabled: undefined,
      allowlisted: true,
      usable: false,
    });
  }

  return Array.from(byName.values()).sort((a, b) => {
    if (a.usable !== b.usable) return a.usable ? -1 : 1;
    if (a.allowlisted !== b.allowlisted) return a.allowlisted ? -1 : 1;
    return a.name.localeCompare(b.name);
  });
}

export function formatInstanceStateLabel(item: ClassifiedSystemOneInstance): string {
  const tags: string[] = [];
  if (item.adapter) {
    tags.push(item.model ? `${item.adapter}/${item.model}` : item.adapter);
  }
  if (item.discovered) {
    tags.push(item.enabled ? 'enabled' : 'disabled');
  }
  tags.push(item.allowlisted ? 'allowlisted' : 'not allowlisted');
  if (item.usable) {
    tags.push('usable');
  }
  return `${item.name} (${tags.join(' · ')})`;
}

@customElement('scion-system-one-instance-picker')
export class ScionSystemOneInstancePicker extends LitElement {
  /** Project ID used to query project-scoped System One instance endpoints. */
  @property({ type: String })
  projectId = '';

  /** Selected instance ref (`undefined` or `''` = unbound, resolved from allowlist). */
  @property({ type: String })
  value?: string | undefined;

  /** Read-only display mode. */
  @property({ type: Boolean })
  readonly = false;

  /**
   * Optional override for the unbound-instance copy (`#10122`):
   * - `undefined` (default): renders the standard "Unbound — resolved at evaluation..." copy.
   * - `string`: replaces the unbound copy with the supplied text.
   * - `false`: hides the unbound hint line and uses a terse "Unbound" option label.
   */
  @property({ attribute: false })
  unboundHint?: string | false | undefined;

  @state() private loading = false;
  @state() private instances: ClassifiedSystemOneInstance[] = [];
  @state() private accessHint: string | null = null;
  @state() private loadDone = false;

  private loadSeq = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .picker-wrap {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .hint-line {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .readonly-box {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      font-size: 0.8125rem;
      color: var(--scion-text);
      padding: 0.375rem 0.5rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .state-badges {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    // Recover if detached while reads were in flight or never completed; skip refetch on
    // ordinary reconnect after a completed load.
    if (this.hasUpdated && this.projectId && (this.loading || !this.loadDone)) {
      void this.loadInstances();
    }
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.projectId) {
      this.loadDone = false;
    }
  }

  override updated(changed: Map<string, unknown>): void {
    // O1: load whenever projectId is set or changed at any time (initial or late).
    if (changed.has('projectId') && this.projectId) {
      void this.loadInstances();
    }
  }

  public async loadInstances(): Promise<void> {
    if (!this.projectId) return;

    const seq = ++this.loadSeq;
    this.loading = true;
    this.accessHint = null;

    const base = `/api/v1/projects/${encodeURIComponent(this.projectId)}/system-one`;
    const fetchOpts = { authErrors: 'caller' as const, suppressAccessDeniedToast: true };

    try {
      const [availRes, allowRes] = await Promise.all([
        apiFetch(`${base}/available-instances`, fetchOpts),
        apiFetch(`${base}/instances`, fetchOpts),
      ]);
      if (!this.isConnected || seq !== this.loadSeq) return;

      let available: SystemOneAvailableInstance[] | null = null;
      let allowlisted: string[] | null = null;

      if (availRes.ok) {
        const data = (await availRes.json()) as { instances?: SystemOneAvailableInstance[] };
        available = Array.isArray(data.instances) ? data.instances : [];
      }
      if (allowRes.ok) {
        const data = (await allowRes.json()) as { instances?: string[] };
        allowlisted = Array.isArray(data.instances) ? data.instances : [];
      }

      if (!this.isConnected || seq !== this.loadSeq) return;

      const classified = classifyProjectInstances(available, allowlisted);
      this.instances = classified;
      const total = classified.length;
      const usable = classified.filter((i) => i.usable).length;

      const availBlocked = availRes.status === 403 || availRes.status === 404;
      const allowBlocked = allowRes.status === 403 || allowRes.status === 404;

      if (availBlocked && allowBlocked) {
        this.accessHint = 'No usable instance / not authorized to view instances.';
      } else if (availBlocked && total === 0) {
        this.accessHint = 'No usable instance / not authorized to view instances.';
      } else if (!availRes.ok && !allowRes.ok) {
        this.accessHint = 'No usable instance / not authorized to view instances.';
      } else if (total === 0) {
        this.accessHint = 'No usable instance configured for this project.';
      } else if (usable === 0) {
        this.accessHint = availBlocked
          ? 'Not authorized to inspect instance availability; allowlist shown for reference.'
          : 'No usable instance (none are both enabled and allowlisted for this project).';
      }

      this.loadDone = true;
      this.dispatchEvent(
        new CustomEvent<InstancesLoadedDetail>('instances-loaded', {
          detail: { total, usable },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      if (!this.isConnected || seq !== this.loadSeq) return;
      this.instances = [];
      this.accessHint = 'No usable instance / not authorized to view instances.';
      this.loadDone = true;
      this.dispatchEvent(
        new CustomEvent<InstancesLoadedDetail>('instances-loaded', {
          detail: { total: 0, usable: 0 },
          bubbles: true,
          composed: true,
        })
      );
    } finally {
      if (this.isConnected && seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private get normalizedValue(): string {
    return typeof this.value === 'string' ? this.value.trim() : '';
  }

  private get hasInaccessibleCurrentValue(): boolean {
    const cur = this.normalizedValue;
    if (!cur) return false;
    return !this.instances.some((i) => i.name === cur);
  }

  private handleSelectChange(e: Event): void {
    if (this.readonly) return;
    const raw = (e.target as HTMLSelectElement).value;
    const next = raw ? raw : undefined;
    this.value = next;
    this.dispatchEvent(
      new CustomEvent<{ value: string | undefined }>('value-changed', {
        detail: { value: next },
        bubbles: true,
        composed: true,
      })
    );
  }

  override render(): TemplateResult {
    const cur = this.normalizedValue;
    const isLoading = this.loading || (Boolean(this.projectId) && !this.loadDone);
    const notVisible = this.loadDone && !this.loading && this.hasInaccessibleCurrentValue;
    const preservedDuringLoad =
      isLoading && Boolean(cur) && !this.instances.some((i) => i.name === cur);
    const selectedItem = cur ? this.instances.find((i) => i.name === cur) : undefined;

    if (this.readonly) {
      return html`
        <div class="picker-wrap" data-system-one-instance-picker data-readonly="true">
          <div class="readonly-box" data-instance-readonly>
            <span>Instance:</span>
            ${cur
              ? html`
                  <span class="mono" data-instance-current-value>${cur}</span>
                  ${isLoading
                    ? html`<sl-badge variant="neutral" data-instance-loading>loading…</sl-badge>`
                    : notVisible
                      ? html`<sl-badge variant="neutral" data-instance-not-visible
                          >current (not visible to you)</sl-badge
                        >`
                      : selectedItem
                        ? html`<sl-badge variant=${selectedItem.usable ? 'success' : 'neutral'}
                            >${selectedItem.usable ? 'usable' : 'not usable'}</sl-badge
                          >`
                        : nothing}
                `
              : isLoading
                ? html`<span data-instance-loading>Loading instances…</span>`
                : this.unboundHint === false
                  ? nothing
                  : html`<span data-instance-unbound
                      >${typeof this.unboundHint === 'string'
                        ? this.unboundHint
                        : 'Unbound (resolved at evaluation from project allowlist)'}</span
                    >`}
          </div>
          ${this.loadDone && !this.loading && this.accessHint
            ? html`
                <div class="hint-line" data-instance-hint>
                  <sl-icon name="info-circle"></sl-icon>
                  <span>${this.accessHint}</span>
                </div>
              `
            : nothing}
        </div>
      `;
    }

    return html`
      <div class="picker-wrap" data-system-one-instance-picker>
        <sl-select
          size="small"
          label="System One instance (optional)"
          hoist
          ?disabled=${isLoading}
          .value=${cur}
          data-instance-select
          @sl-change=${(e: Event): void => this.handleSelectChange(e)}
        >
          <sl-option value="" data-instance-option-unbound>
            ${this.unboundHint === false
              ? 'Unbound'
              : typeof this.unboundHint === 'string'
                ? this.unboundHint
                : 'Unbound — resolved at evaluation from project allowlist'}
          </sl-option>
          ${preservedDuringLoad
            ? html` <sl-option value=${cur} data-instance-option-loading>${cur}</sl-option> `
            : notVisible
              ? html`
                  <sl-option value=${cur} data-instance-option-preserved>
                    ${cur} — current (not visible to you)
                  </sl-option>
                `
              : nothing}
          ${this.instances.map(
            (item) => html`
              <sl-option
                value=${item.name}
                data-instance-option=${item.name}
                data-discovered=${String(item.discovered)}
                data-enabled=${item.enabled === undefined ? 'unknown' : String(item.enabled)}
                data-allowlisted=${String(item.allowlisted)}
                data-usable=${String(item.usable)}
              >
                ${formatInstanceStateLabel(item)}
              </sl-option>
            `
          )}
        </sl-select>

        ${isLoading
          ? html`
              <div class="hint-line" data-instance-loading>
                <sl-icon name="info-circle"></sl-icon>
                <span>Loading project instances…</span>
              </div>
            `
          : nothing}
        ${!isLoading && !cur && this.unboundHint !== false
          ? html`
              <div class="hint-line" data-instance-unbound-hint>
                <sl-icon name="info-circle"></sl-icon>
                <span
                  >${typeof this.unboundHint === 'string'
                    ? this.unboundHint
                    : 'Resolved at evaluation from the project allowlist.'}</span
                >
              </div>
            `
          : nothing}
        ${this.loadDone && !this.loading && this.accessHint
          ? html`
              <div class="hint-line" data-instance-hint>
                <sl-icon name="info-circle"></sl-icon>
                <span>${this.accessHint}</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-system-one-instance-picker': ScionSystemOneInstancePicker;
  }
}
