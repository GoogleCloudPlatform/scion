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
 * Reusable grouped checkbox tree for project template bundle items.
 *
 * Used in both:
 * - Export wizard Step 2 (`mode="export"`): shows selectable items,
 *   declaration-only `key` badges ("Value not exported"), disabled/greyed
 *   excluded items with tooltip reasons, and inline dependency warnings.
 * - Import inspection panel (`mode="import"`): allows selective import of
 *   bundle items with tri-state group checkboxes.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

export interface BundleTreeItem {
  id: string;
  kind: string;
  slug: string;
  name?: string;
  description?: string;
  mode?: string;
  defaultSelected?: boolean;
  reason?: string;
  warnings?: string[];
  dependsOn?: string[];
  fileCount?: number;
}

interface ItemGroup {
  key: string;
  label: string;
  excluded?: boolean;
  items: BundleTreeItem[];
}

const GROUP_ORDER: ReadonlyArray<{ key: string; label: string; kinds: readonly string[] }> = [
  { key: 'templates', label: 'Agent Templates', kinds: ['template'] },
  { key: 'harness-configs', label: 'Harness Configs', kinds: ['harness-config', 'harnessConfig'] },
  { key: 'skills', label: 'Skills', kinds: ['skill'] },
  {
    key: 'skill-injections',
    label: 'Skill Injections',
    kinds: ['skill-injection', 'skillInjection'],
  },
  { key: 'settings', label: 'Project Settings', kinds: ['setting'] },
  { key: 'env-vars', label: 'Environment Variables', kinds: ['env', 'envVar'] },
  {
    key: 'required-secrets',
    label: 'Required Secrets',
    kinds: ['secret', 'required-secret', 'requiredSecret'],
  },
  { key: 'pre-start-hook', label: 'Pre-start Hook', kinds: ['hook', 'pre-start-hook'] },
  {
    key: 'project',
    label: 'Project Metadata',
    kinds: ['project', 'workspace', 'label', 'shared-dir', 'sharedDir', 'git-remote'],
  },
];

function groupKeyForItem(item: BundleTreeItem): { key: string; label: string } {
  for (const def of GROUP_ORDER) {
    if (def.kinds.includes(item.kind)) {
      return { key: def.key, label: def.label };
    }
  }
  return { key: `other-${item.kind}`, label: item.kind };
}

@customElement('scion-bundle-item-tree')
export class ScionBundleItemTree extends LitElement {
  @property({ type: String }) mode: 'export' | 'import' = 'export';
  @property({ attribute: false }) items: BundleTreeItem[] = [];
  @property({ attribute: false }) excludedIds: string[] = [];
  @property({ attribute: false }) warnings: string[] = [];

  @state() private collapsedGroups = new Set<string>();

  static override styles = css`
    :host {
      display: block;
    }

    .tree {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      overflow: hidden;
      background: var(--scion-surface);
    }

    .tree-group {
      border-bottom: 1px solid var(--scion-border);
    }

    .tree-group:last-child {
      border-bottom: none;
    }

    .tree-group-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.5rem 0.75rem;
      background: var(--scion-bg-subtle);
      font-size: var(--scion-font-size-sm);
      font-weight: 600;
      color: var(--scion-text);
    }

    .tree-group-header.excluded-header {
      color: var(--scion-text-muted);
    }

    .collapse-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 1.25rem;
      height: 1.25rem;
      padding: 0;
      border: none;
      background: transparent;
      color: var(--scion-text-muted);
      cursor: pointer;
      border-radius: var(--scion-radius-sm);
    }

    .collapse-btn:hover {
      background: var(--scion-border);
      color: var(--scion-text);
    }

    .group-count {
      margin-left: auto;
      font-size: var(--scion-font-size-xs);
      font-weight: 500;
      color: var(--scion-text-muted);
    }

    .tree-items {
      padding: 0.375rem 0.75rem 0.625rem 2.25rem;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .tree-item {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: var(--scion-font-size-sm);
      color: var(--scion-text);
      min-height: 1.625rem;
      flex-wrap: wrap;
    }

    .tree-item.excluded {
      color: var(--scion-text-disabled);
    }

    .item-slug {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      font-weight: 500;
    }

    .item-desc {
      font-size: var(--scion-font-size-xs);
      color: var(--scion-text-muted);
    }

    .item-right {
      margin-left: auto;
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .decl-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
      border: 1px solid var(--scion-warning-border);
      font-size: 0.6875rem;
      font-weight: 600;
      white-space: nowrap;
    }

    .excluded-reason-icon {
      display: inline-flex;
      align-items: center;
      color: var(--scion-text-muted);
      cursor: help;
    }

    .dep-warning {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      margin: 0.125rem 0 0.25rem 1.5rem;
      padding: 0.4375rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--scion-warning-bg);
      border: 1px solid var(--scion-warning-border);
      color: var(--scion-warning-text);
      font-size: var(--scion-font-size-xs);
      line-height: 1.4;
    }

    .dep-warning sl-icon {
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .empty-tree {
      padding: 1.25rem;
      text-align: center;
      color: var(--scion-text-muted);
      font-size: var(--scion-font-size-sm);
    }
  `;

  private get excludedSet(): Set<string> {
    return new Set(this.excludedIds);
  }

  private isItemSelected(item: BundleTreeItem): boolean {
    if (item.mode === 'excluded') return false;
    return !this.excludedSet.has(item.id);
  }

  private buildGroups(): ItemGroup[] {
    const selectableByKey = new Map<string, ItemGroup>();
    const excludedItems: BundleTreeItem[] = [];

    for (const item of this.items) {
      if (item.mode === 'excluded') {
        excludedItems.push(item);
        continue;
      }
      const { key, label } = groupKeyForItem(item);
      let group = selectableByKey.get(key);
      if (!group) {
        group = { key, label, items: [] };
        selectableByKey.set(key, group);
      }
      group.items.push(item);
    }

    const ordered: ItemGroup[] = [];
    for (const def of GROUP_ORDER) {
      const g = selectableByKey.get(def.key);
      if (g && g.items.length > 0) {
        ordered.push(g);
        selectableByKey.delete(def.key);
      }
    }
    for (const g of selectableByKey.values()) {
      if (g.items.length > 0) ordered.push(g);
    }
    if (excludedItems.length > 0) {
      ordered.push({
        key: 'excluded',
        label: 'Excluded (not portable)',
        excluded: true,
        items: excludedItems,
      });
    }
    return ordered;
  }

  private emitSelection(nextExcluded: Set<string>): void {
    this.dispatchEvent(
      new CustomEvent<{ excludedIds: string[] }>('selection-change', {
        detail: { excludedIds: [...nextExcluded].sort() },
        bubbles: true,
        composed: true,
      })
    );
  }

  private toggleGroup(group: ItemGroup, checked: boolean): void {
    if (group.excluded) return;
    const next = new Set(this.excludedIds);
    for (const item of group.items) {
      if (checked) {
        next.delete(item.id);
      } else {
        next.add(item.id);
      }
    }
    this.emitSelection(next);
  }

  private toggleItem(item: BundleTreeItem, checked: boolean): void {
    if (item.mode === 'excluded') return;
    const next = new Set(this.excludedIds);
    if (checked) {
      next.delete(item.id);
    } else {
      next.add(item.id);
    }
    this.emitSelection(next);
  }

  private toggleCollapse(key: string): void {
    const next = new Set(this.collapsedGroups);
    if (next.has(key)) {
      next.delete(key);
    } else {
      next.add(key);
    }
    this.collapsedGroups = next;
  }

  /**
   * Computes inline dependency warnings for an unchecked item:
   * - any other selected item whose `dependsOn` references this item's ID
   * - any server warning mentioning this item's ID
   */
  private getInlineWarningsForUnchecked(item: BundleTreeItem): string[] {
    if (this.isItemSelected(item)) return [];
    const msgs: string[] = [];
    const seen = new Set<string>();

    for (const other of this.items) {
      if (other.mode === 'excluded' || !this.isItemSelected(other)) continue;
      if (other.dependsOn?.includes(item.id)) {
        const msg = `Unchecking ${item.id} affects ${other.id}.`;
        if (!seen.has(msg)) {
          seen.add(msg);
          msgs.push(msg);
        }
      }
    }
    const escaped = item.id.replace(/[-/\\^$*+?.()|[\]{}]/g, '\\$&');
    const idBoundaryRe = new RegExp(`(^|[^a-zA-Z0-9_\\-/])${escaped}([^a-zA-Z0-9_\\-/]|$)`);
    for (const w of this.warnings) {
      if (idBoundaryRe.test(w) && !seen.has(w)) {
        seen.add(w);
        msgs.push(w);
      }
    }
    return msgs;
  }

  private renderGroup(group: ItemGroup): TemplateResult {
    const collapsed = this.collapsedGroups.has(group.key);
    const total = group.items.length;
    const selectedCount = group.excluded
      ? 0
      : group.items.filter((i) => this.isItemSelected(i)).length;
    const allChecked = !group.excluded && selectedCount === total && total > 0;
    const indeterminate = !group.excluded && selectedCount > 0 && selectedCount < total;

    return html`
      <div class="tree-group" data-group=${group.key}>
        <div class="tree-group-header ${group.excluded ? 'excluded-header' : ''}">
          <button
            type="button"
            class="collapse-btn"
            aria-expanded=${collapsed ? 'false' : 'true'}
            aria-label="${collapsed ? 'Expand' : 'Collapse'} ${group.label}"
            @click=${() => this.toggleCollapse(group.key)}
          >
            <sl-icon name=${collapsed ? 'chevron-right' : 'chevron-down'}></sl-icon>
          </button>
          <sl-checkbox
            size="small"
            data-group-checkbox=${group.key}
            ?checked=${allChecked}
            ?indeterminate=${indeterminate}
            ?disabled=${Boolean(group.excluded)}
            @sl-change=${(e: Event) => {
              const cb = e.target as HTMLElement & { checked: boolean };
              this.toggleGroup(group, cb.checked);
            }}
          >
            ${group.label}
          </sl-checkbox>
          <span class="group-count">
            ${group.excluded ? `${total} excluded` : `${selectedCount} of ${total} selected`}
          </span>
        </div>
        ${collapsed
          ? nothing
          : html`
              <div class="tree-items">${group.items.map((item) => this.renderItem(item))}</div>
            `}
      </div>
    `;
  }

  private renderItem(item: BundleTreeItem): TemplateResult {
    const isExcluded = item.mode === 'excluded';
    const isDecl = item.mode === 'declaration';
    const checked = this.isItemSelected(item);
    const inlineWarnings = this.getInlineWarningsForUnchecked(item);
    const displayLabel =
      item.name && item.name !== item.slug ? `${item.slug} (${item.name})` : item.slug;

    return html`
      <div class="tree-item ${isExcluded ? 'excluded' : ''}" data-item-id=${item.id}>
        <sl-checkbox
          size="small"
          data-item-checkbox=${item.id}
          ?checked=${checked}
          ?disabled=${isExcluded}
          @sl-change=${(e: Event) => {
            const cb = e.target as HTMLElement & { checked: boolean };
            this.toggleItem(item, cb.checked);
          }}
        >
          <span class="item-slug">${displayLabel}</span>
        </sl-checkbox>
        ${item.description ? html`<span class="item-desc">— ${item.description}</span>` : nothing}
        ${item.fileCount && item.fileCount > 0
          ? html`<span class="item-desc"
              >(${item.fileCount} ${item.fileCount === 1 ? 'file' : 'files'})</span
            >`
          : nothing}
        ${isExcluded && item.reason
          ? html`
              <sl-tooltip content=${item.reason}>
                <span class="excluded-reason-icon" data-excluded-reason=${item.reason}>
                  <sl-icon name="info-circle"></sl-icon>
                </span>
              </sl-tooltip>
            `
          : nothing}
        <span class="item-right">
          ${isDecl
            ? html`
                <span class="decl-badge" data-declaration-badge>
                  <sl-icon name="key"></sl-icon>
                  Value not exported
                </span>
              `
            : nothing}
          ${isExcluded ? html`<sl-badge variant="neutral" pill>Excluded</sl-badge>` : nothing}
        </span>
      </div>
      ${inlineWarnings.map(
        (msg) => html`
          <div class="dep-warning" role="status" data-dep-warning=${item.id}>
            <sl-icon name="exclamation-triangle"></sl-icon>
            <span><strong>Dependency warning:</strong> ${msg}</span>
          </div>
        `
      )}
    `;
  }

  override render(): TemplateResult {
    const groups = this.buildGroups();
    if (groups.length === 0) {
      return html`<div class="tree"><div class="empty-tree">No items found.</div></div>`;
    }
    return html`<div class="tree">${groups.map((g) => this.renderGroup(g))}</div>`;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-bundle-item-tree': ScionBundleItemTree;
  }
}
