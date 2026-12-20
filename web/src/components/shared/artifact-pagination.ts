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
 * Shared page controls (Previous, page indicator, Next, page-size selector)
 * for the global Artifacts page and project artifact list.
 */

import { html, css } from 'lit';
import type { TemplateResult } from 'lit';

/** Supported page sizes, within the list endpoint's 1–100 limit. */
export const ARTIFACT_PAGE_SIZES = [25, 50, 100] as const;
export type ArtifactPageSize = (typeof ARTIFACT_PAGE_SIZES)[number];

/** Default page size, matching pkg/artifacts DefaultListLimit (50). */
export const DEFAULT_ARTIFACT_PAGE_SIZE: ArtifactPageSize = 50;

/** Parses a URL `limit` value into a supported page size, defaulting to 50. */
export function parseArtifactPageSize(raw: string | null): ArtifactPageSize {
  if (!raw) return DEFAULT_ARTIFACT_PAGE_SIZE;
  const parsed = Number(raw);
  if ((ARTIFACT_PAGE_SIZES as readonly number[]).includes(parsed)) {
    return parsed as ArtifactPageSize;
  }
  return DEFAULT_ARTIFACT_PAGE_SIZE;
}

export interface ArtifactPaginationOptions {
  pageNumber: number;
  pageSize: ArtifactPageSize;
  hasPrevious: boolean;
  hasNext: boolean;
  loading: boolean;
  onPrevious: () => void;
  onNext: () => void;
  onPageSizeChange: (size: ArtifactPageSize) => void;
}

export function renderArtifactPagination(opts: ArtifactPaginationOptions): TemplateResult {
  const {
    pageNumber,
    pageSize,
    hasPrevious,
    hasNext,
    loading,
    onPrevious,
    onNext,
    onPageSizeChange,
  } = opts;
  return html`
    <nav class="pagination" aria-label="Pagination">
      <div class="pagination-nav">
        <sl-button
          class="pagination-prev"
          variant="default"
          size="small"
          ?disabled=${!hasPrevious || loading}
          @click=${onPrevious}
        >
          <sl-icon slot="prefix" name="chevron-left" aria-hidden="true"></sl-icon>
          Previous
        </sl-button>
        <span class="pagination-info">Page ${pageNumber}</span>
        <sl-button
          class="pagination-next"
          variant="default"
          size="small"
          ?disabled=${!hasNext || loading}
          @click=${onNext}
        >
          Next
          <sl-icon slot="suffix" name="chevron-right" aria-hidden="true"></sl-icon>
        </sl-button>
      </div>
      <div class="pagination-size">
        <sl-select
          class="pagination-size-select"
          size="small"
          label="Items per page"
          .value=${String(pageSize)}
          ?disabled=${loading}
          @sl-change=${(e: Event): void => {
            const raw = (e.target as HTMLElement & { value?: string }).value ?? '';
            const next = parseArtifactPageSize(raw);
            if (next !== pageSize) onPageSizeChange(next);
          }}
        >
          ${ARTIFACT_PAGE_SIZES.map(
            (size) => html`<sl-option value=${String(size)}>${size} / page</sl-option>`
          )}
        </sl-select>
      </div>
    </nav>
  `;
}

export const artifactPaginationStyles = css`
  .pagination {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    margin-top: 1rem;
  }
  .pagination-nav {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
  }
  .pagination-info {
    font-size: 0.8125rem;
    color: var(--scion-text-muted);
    min-width: 3.5rem;
    text-align: center;
  }
  .pagination-size-select {
    width: 7rem;
  }
  .pagination-size-select::part(form-control-label) {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }
`;
