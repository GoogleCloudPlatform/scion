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
 * Post-import setup checklist banner (<scion-project-import-checklist-banner>).
 *
 * Driven by GET /api/v1/projects/{id}/import-checklist. Renders on the project
 * detail page when an imported project still has unsatisfied setup steps
 * (required secrets, declaration-only env vars, or unmet requirements).
 * Dismissible per user in localStorage and auto-hides when all items are satisfied.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  BUNDLE_PROVENANCE_ANNOTATIONS,
  fetchImportChecklist,
  shortDigest,
  type ChecklistItem,
} from '../../client/project-bundle.js';
import type { Project } from '../../shared/types.js';

export function checklistDismissStorageKey(projectId: string, bundleDigest: string): string {
  return `scion:import-checklist-dismissed:${projectId}:${bundleDigest || 'v1'}`;
}

export function buildChecklistItemHref(projectId: string, item: ChecklistItem): string {
  const base = `/projects/${encodeURIComponent(projectId)}/settings`;
  if (item.kind === 'secret') {
    const params = new URLSearchParams({ tab: 'secrets', addSecret: item.key });
    if (item.secretType) params.set('secretType', item.secretType);
    if (item.target) params.set('secretTarget', item.target);
    if (item.description) params.set('secretDesc', item.description);
    return `${base}?${params.toString()}`;
  }
  if (item.kind === 'env') {
    const params = new URLSearchParams({ tab: 'env-vars', addEnvVar: item.key });
    if (item.description) params.set('envDesc', item.description);
    return `${base}?${params.toString()}`;
  }
  return `${base}?tab=templates`;
}

@customElement('scion-project-import-checklist-banner')
export class ScionProjectImportChecklistBanner extends LitElement {
  @property({ type: String }) projectId = '';
  @property({ attribute: false }) project: Project | null = null;

  @state() private items: ChecklistItem[] = [];
  @state() private loaded = false;
  @state() private dismissed = false;

  private loadGeneration = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .banner {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-left: 4px solid var(--scion-primary);
      border-radius: var(--scion-radius-lg);
      box-shadow: var(--scion-shadow);
      margin-bottom: 1.5rem;
      overflow: hidden;
    }

    .banner-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      padding: 1rem 1.25rem;
      background: var(--scion-primary-tint);
      border-bottom: 1px solid var(--scion-border);
    }

    .header-left {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      min-width: 0;
    }

    .header-icon {
      width: 2.25rem;
      height: 2.25rem;
      border-radius: var(--scion-radius);
      background: var(--scion-primary);
      color: var(--scion-primary-text);
      display: inline-flex;
      align-items: center;
      justify-content: center;
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .header-title-row {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .header-title-row h2 {
      margin: 0;
      font-size: var(--scion-font-size-base);
      font-weight: 700;
      color: var(--scion-text);
    }

    .header-sub {
      margin-top: 0.25rem;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-secondary);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .rows {
      display: flex;
      flex-direction: column;
    }

    .row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.875rem 1.25rem;
      border-bottom: 1px solid var(--scion-border);
    }

    .row:last-child {
      border-bottom: none;
    }

    .row-left {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      min-width: 0;
    }

    .row-icon {
      width: 1.875rem;
      height: 1.875rem;
      border-radius: var(--scion-radius);
      display: inline-flex;
      align-items: center;
      justify-content: center;
      font-size: 0.9375rem;
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .row-icon.secret {
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
    }

    .row-icon.env {
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
    }

    .row-icon.requirement {
      background: var(--scion-bg-subtle);
      color: var(--scion-text-secondary);
    }

    .row-title {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
      font-size: var(--scion-font-size-sm);
      font-weight: 600;
      color: var(--scion-text);
    }

    .row-title code {
      font-family: var(--scion-font-mono);
      font-size: var(--scion-font-size-xs);
      background: var(--scion-bg-subtle);
      padding: 0.0625rem 0.375rem;
      border-radius: var(--scion-radius-sm);
    }

    .row-desc {
      margin-top: 0.125rem;
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
    }

    .row-link {
      text-decoration: none;
      flex-shrink: 0;
    }

    @media (max-width: 640px) {
      .row {
        flex-direction: column;
        align-items: flex-start;
      }
    }
  `;

  private get projectAnnotations(): Record<string, string> | undefined {
    const raw = (this.project as { annotations?: unknown } | null)?.annotations;
    if (raw && typeof raw === 'object') {
      return raw as Record<string, string>;
    }
    return undefined;
  }

  private get bundleDigest(): string {
    return this.projectAnnotations?.[BUNDLE_PROVENANCE_ANNOTATIONS.digest] ?? '';
  }

  private get bundleName(): string {
    return this.projectAnnotations?.[BUNDLE_PROVENANCE_ANNOTATIONS.name] ?? '';
  }

  private get bundleVersion(): string {
    return this.projectAnnotations?.[BUNDLE_PROVENANCE_ANNOTATIONS.version] ?? '';
  }

  private get hasBundleProvenance(): boolean {
    const ann = this.projectAnnotations;
    if (!ann) return false;
    return Boolean(
      ann[BUNDLE_PROVENANCE_ANNOTATIONS.requirements] || ann[BUNDLE_PROVENANCE_ANNOTATIONS.digest]
    );
  }

  override updated(changed: PropertyValues): void {
    super.updated(changed);
    if (changed.has('projectId') || changed.has('project')) {
      this.syncDismissed();
      if (this.projectId && this.hasBundleProvenance && !this.dismissed) {
        void this.loadChecklist();
      } else {
        this.items = [];
        this.loaded = true;
      }
    }
  }

  private syncDismissed(): void {
    if (!this.projectId) {
      this.dismissed = false;
      return;
    }
    try {
      const key = checklistDismissStorageKey(this.projectId, this.bundleDigest);
      this.dismissed = typeof localStorage !== 'undefined' && localStorage.getItem(key) === 'true';
    } catch {
      this.dismissed = false;
    }
  }

  private handleDismiss(): void {
    this.dismissed = true;
    try {
      if (typeof localStorage !== 'undefined' && this.projectId) {
        const key = checklistDismissStorageKey(this.projectId, this.bundleDigest);
        localStorage.setItem(key, 'true');
      }
    } catch {
      // Ignore storage errors in restricted environments
    }
  }

  public async loadChecklist(): Promise<void> {
    const gen = ++this.loadGeneration;
    try {
      const items = await fetchImportChecklist(this.projectId);
      if (gen !== this.loadGeneration) return;
      this.items = items;
      this.loaded = true;
    } catch {
      if (gen !== this.loadGeneration) return;
      // Non-fatal: hide banner if checklist endpoint is unavailable or experiment disabled
      this.items = [];
      this.loaded = true;
    }
  }

  private renderRow(item: ChecklistItem): TemplateResult {
    const href = buildChecklistItemHref(this.projectId, item);
    if (item.kind === 'secret') {
      const secretType = item.secretType || 'environment';
      return html`
        <div class="row" data-checklist-item=${`secret:${item.key}`}>
          <div class="row-left">
            <span class="row-icon secret"><sl-icon name="shield-lock"></sl-icon></span>
            <div>
              <div class="row-title">
                <span>Create secret</span>
                <code>${item.key}</code>
                <sl-badge variant="warning" pill>Required secret · ${secretType}</sl-badge>
              </div>
              <div class="row-desc">
                ${item.description || 'Required by the imported template.'}
                ${item.target ? html` · Target: <span class="mono">${item.target}</span>` : nothing}
              </div>
            </div>
          </div>
          <a class="row-link" href=${href}>
            <sl-button variant="primary" size="small">
              Add Secret
              <sl-icon slot="suffix" name="arrow-right"></sl-icon>
            </sl-button>
          </a>
        </div>
      `;
    }

    if (item.kind === 'env') {
      return html`
        <div class="row" data-checklist-item=${`env:${item.key}`}>
          <div class="row-left">
            <span class="row-icon env"><sl-icon name="terminal"></sl-icon></span>
            <div>
              <div class="row-title">
                <span>Set environment variable</span>
                <code>${item.key}</code>
                <sl-badge variant="warning" pill>
                  <sl-icon name="key" style="margin-right: 0.25rem;"></sl-icon>
                  Sensitive · value not exported
                </sl-badge>
              </div>
              <div class="row-desc">
                ${item.description || 'Declaration-only sensitive environment variable.'}
              </div>
            </div>
          </div>
          <a class="row-link" href=${href}>
            <sl-button size="small">
              Set Env Var
              <sl-icon slot="suffix" name="arrow-right"></sl-icon>
            </sl-button>
          </a>
        </div>
      `;
    }

    return html`
      <div class="row" data-checklist-item=${`requirement:${item.key}`}>
        <div class="row-left">
          <span class="row-icon requirement"><sl-icon name="layers"></sl-icon></span>
          <div>
            <div class="row-title">
              <span>Unmet requirement</span>
              <code>${item.key}</code>
              <sl-badge variant="neutral" pill>Advisory</sl-badge>
            </div>
            <div class="row-desc">
              ${item.description || 'Referenced by the imported template on this Hub.'}
            </div>
          </div>
        </div>
        <a class="row-link" href=${href}>
          <sl-button size="small">
            View Settings
            <sl-icon slot="suffix" name="arrow-right"></sl-icon>
          </sl-button>
        </a>
      </div>
    `;
  }

  override render(): TemplateResult | typeof nothing {
    if (!this.loaded || this.dismissed || this.items.length === 0) {
      return nothing;
    }

    const count = this.items.length;
    const stepLabel = count === 1 ? '1 setup step remaining' : `${count} setup steps remaining`;
    const digestText = shortDigest(this.bundleDigest);

    return html`
      <section class="banner" aria-label="Post-import setup checklist" data-import-checklist-banner>
        <div class="banner-header">
          <div class="header-left">
            <span class="header-icon"><sl-icon name="list-check"></sl-icon></span>
            <div>
              <div class="header-title-row">
                <h2>${stepLabel}</h2>
                <sl-badge variant="primary" pill>Imported template</sl-badge>
              </div>
              <div class="header-sub">
                ${this.bundleName
                  ? html`Imported from <strong>${this.bundleName}</strong>
                      ${this.bundleVersion
                        ? html` <span class="mono">v${this.bundleVersion}</span>`
                        : nothing}
                      ${digestText ? html` (<span class="mono">${digestText}</span>)` : nothing} · `
                  : nothing}
                Banner hides automatically once all steps are satisfied.
              </div>
            </div>
          </div>
          <sl-button
            size="small"
            variant="text"
            data-checklist-dismiss
            @click=${() => this.handleDismiss()}
          >
            <sl-icon slot="prefix" name="x-lg"></sl-icon>
            Dismiss
          </sl-button>
        </div>
        <div class="rows">${this.items.map((item) => this.renderRow(item))}</div>
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-import-checklist-banner': ScionProjectImportChecklistBanner;
  }
}
