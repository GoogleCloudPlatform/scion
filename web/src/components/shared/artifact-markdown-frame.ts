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
 * Artifact markdown preview.
 *
 * Renders an artifact's markdown entry with the shared marked + DOMPurify
 * renderer, points its images at the version's files (see
 * client/artifact-preview.ts) and shows the result in a srcdoc frame that
 * is sandboxed without allow-scripts and whose document carries a
 * Content-Security-Policy allowing images from the hub only.
 *
 * critic selects how CriticMarkup is shown: "off" (as written, the
 * default), "marks" (rendered as insertions, deletions, highlights and
 * numbered notes), "clean" (every mark rejected) or "accept" (every mark
 * accepted), the projections the hub serves with ?resolve=.
 */

import { LitElement, html, css } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, query, state } from 'lit/decorators.js';

import { getMarkdownRenderer } from '../../utils/markdown.js';
import { PREVIEW_SANDBOX, previewDocument, rewriteImages } from '../../client/artifact-preview.js';
import type { ArtifactPreviewOpenDetail, PreviewTheme } from '../../client/artifact-preview.js';
import { baseName, parseAttachmentRef, parseContainerPath } from '../../client/artifacts.js';
import type { ArtifactFile } from '../../client/artifacts.js';
import { projectCritic } from '../../utils/critic.js';

export type CriticView = 'off' | 'marks' | 'clean' | 'accept';

@customElement('scion-artifact-markdown-frame')
export class ScionArtifactMarkdownFrame extends LitElement {
  /** Raw markdown of the entry. */
  @property({ type: String }) content = '';
  @property({ type: String }) artifactId = '';
  /** Version whose files the images load from. */
  @property({ type: Number }) seq = 0;
  @property({ type: String }) entryPath = '';
  @property({ attribute: false }) files: ArtifactFile[] = [];
  @property({ type: String }) critic: CriticView = 'off';
  /** Lay comment notes out in a margin (the page decides from its width). */
  @property({ type: Boolean }) marginNotes = false;
  /** Author shown in each comment's note header. */
  @property({ type: String }) noteAuthor = '';
  /** A short note shown first in the margin. */
  @property({ type: String }) sideNote = '';
  /** Style the side note as an empty-state placeholder. */
  @property({ type: Boolean }) sideNoteEmpty = false;
  /** Optional comment anchor fragment (e.g. "comment-2") to scroll into view. */
  @property({ type: String }) targetFragment = '';
  /** Home project ID; enables container file-path auto-linking when non-empty. */
  @property({ type: String }) projectId = '';

  @state() private srcdoc = '';
  @state() private error: string | null = null;
  @query('iframe') private frame?: HTMLIFrameElement;

  private resizeObserver: ResizeObserver | null = null;
  private themeObserver: MutationObserver | null = null;
  private colorSchemeMedia: MediaQueryList | null = null;
  private desktopScaleMedia: MediaQueryList | null = null;
  private clickDoc: Document | null = null;
  private lastThemeKey = '';
  private buildGen = 0;

  static override styles = css`
    :host {
      display: block;
    }
    iframe {
      display: block;
      width: 100%;
      min-height: 200px;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-surface, #ffffff);
    }
    .error-state {
      padding: 1rem;
      color: var(--sl-color-danger-600, #dc2626);
      font-size: 0.875rem;
    }
  `;

  private handleThemeChange = (): void => {
    if (!this.hasUpdated) return;
    const nextKey = JSON.stringify(this.theme());
    if (nextKey === this.lastThemeKey) return;
    void this.build();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof MutationObserver !== 'undefined' && document.documentElement) {
      this.themeObserver = new MutationObserver(this.handleThemeChange);
      this.themeObserver.observe(document.documentElement, {
        attributes: true,
        attributeFilter: ['data-theme', 'class'],
      });
    }
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      this.colorSchemeMedia = window.matchMedia('(prefers-color-scheme: dark)');
      this.colorSchemeMedia.addEventListener?.('change', this.handleThemeChange);
      this.desktopScaleMedia = window.matchMedia('(min-width: 769px) and (pointer: fine)');
      this.desktopScaleMedia.addEventListener?.('change', this.handleThemeChange);
    }
    if (this.hasUpdated) {
      const nextKey = JSON.stringify(this.theme());
      if (nextKey !== this.lastThemeKey) {
        void this.build();
      }
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clickDoc?.removeEventListener('click', this.onFrameClick);
    this.clickDoc = null;
    this.resizeObserver?.disconnect();
    this.resizeObserver = null;
    this.themeObserver?.disconnect();
    this.themeObserver = null;
    this.colorSchemeMedia?.removeEventListener?.('change', this.handleThemeChange);
    this.colorSchemeMedia = null;
    this.desktopScaleMedia?.removeEventListener?.('change', this.handleThemeChange);
    this.desktopScaleMedia = null;
  }

  override updated(changed: Map<string, unknown>): void {
    if (
      changed.has('content') ||
      changed.has('files') ||
      changed.has('seq') ||
      changed.has('entryPath') ||
      changed.has('artifactId') ||
      changed.has('critic') ||
      changed.has('marginNotes') ||
      changed.has('noteAuthor') ||
      changed.has('sideNote') ||
      changed.has('sideNoteEmpty') ||
      changed.has('projectId')
    ) {
      void this.build();
    } else if (changed.has('targetFragment')) {
      this.scrollToTargetFragment();
    }
  }

  private theme(): Partial<PreviewTheme> {
    const cs = getComputedStyle(this);
    const v = (name: string): string => cs.getPropertyValue(name);
    const rawScheme = cs.getPropertyValue('color-scheme').trim().toLowerCase();
    const colorScheme =
      rawScheme === 'dark' || rawScheme === 'light'
        ? rawScheme
        : document.documentElement.getAttribute('data-theme') === 'dark' ||
            document.documentElement.classList.contains('sl-theme-dark')
          ? 'dark'
          : 'light';
    const rootFontSize =
      typeof document !== 'undefined' && document.documentElement
        ? getComputedStyle(document.documentElement).fontSize.trim() || '100%'
        : '100%';
    return {
      colorScheme,
      rootFontSize,
      text: v('--scion-text'),
      muted: v('--scion-text-muted'),
      border: v('--scion-border'),
      borderHover: v('--scion-border-hover'),
      subtle: v('--scion-bg-subtle'),
      surface: v('--scion-surface'),
      link: v('--sl-color-primary-600'),
      errorBg: v('--scion-error-bg'),
      errorBorder: v('--scion-error-border'),
      errorText: v('--scion-error-text'),
      reviewInsText: v('--scion-review-ins-text'),
      reviewInsBg: v('--scion-review-ins-bg'),
      reviewDelText: v('--scion-review-del-text'),
      reviewDelBg: v('--scion-review-del-bg'),
      reviewHlBg: v('--scion-review-hl-bg'),
      reviewNoteText: v('--scion-review-note-text'),
      reviewNoteBg: v('--scion-review-note-bg'),
      reviewNoteBlockText: v('--sl-color-violet-900'),
      reviewNoteBlockBg: v('--sl-color-violet-50'),
      reviewNoteLine: v('--scion-review-note-line'),
      fontMono: v('--scion-font-mono'),
      radiusSm: v('--scion-radius-sm'),
      radius: v('--scion-radius'),
    };
  }

  private async build(): Promise<void> {
    const gen = ++this.buildGen;
    try {
      const renderer = await getMarkdownRenderer();
      if (gen !== this.buildGen) return;
      const source =
        this.critic === 'clean' || this.critic === 'accept'
          ? projectCritic(this.content, this.critic)
          : this.content;
      const fragment = renderer.renderInertFragment(source, {
        criticMarks: this.critic === 'marks',
        criticAuthor: this.noteAuthor,
        allowScionAttachmentLinks: true,
      });
      const body = rewriteImages(fragment, {
        id: this.artifactId,
        seq: this.seq,
        entryPath: this.entryPath,
        files: this.files,
        projectId: this.projectId,
      });
      const theme = this.theme();
      this.lastThemeKey = JSON.stringify(theme);
      this.srcdoc = previewDocument(body, theme, {
        marginNotes: this.marginNotes && this.critic !== 'off',
        sideNote: this.critic === 'off' ? '' : this.sideNote,
        sideNoteEmpty: this.sideNoteEmpty,
      });
      this.error = null;
    } catch (err) {
      if (gen !== this.buildGen) return;
      console.error('Failed to render markdown:', err);
      this.error = 'Failed to render markdown preview';
    }
  }

  private onFrameClick = (e: Event): void => {
    const rawTarget = e.target as (Node & { closest?: Element['closest'] }) | null;
    const el = rawTarget?.closest ? (rawTarget as unknown as Element) : rawTarget?.parentElement;
    const link = el?.closest?.('a[data-scion-attachment-id], a[data-scion-file-path]');
    if (!link) return;

    if (link.hasAttribute('data-scion-attachment-id')) {
      e.preventDefault();
      const rawId = link.getAttribute('data-scion-attachment-id') ?? '';
      const id = parseAttachmentRef(`scion://attachment/${rawId}`);
      if (!id) return;
      this.dispatchEvent(
        new CustomEvent<ArtifactPreviewOpenDetail>('artifact-open-preview', {
          detail: { kind: 'attachment', id },
          bubbles: true,
          composed: true,
        })
      );
      return;
    }

    if (link.hasAttribute('data-scion-file-path')) {
      e.preventDefault();
      const containerPath = link.getAttribute('data-scion-file-path') ?? '';
      const location = parseContainerPath(containerPath);
      if (!location) return;
      this.dispatchEvent(
        new CustomEvent<ArtifactPreviewOpenDetail>('artifact-open-preview', {
          detail: {
            kind: 'path',
            containerPath,
            location,
            name: baseName(location.filePath),
          },
          bubbles: true,
          composed: true,
        })
      );
    }
  };

  /** Sizes the frame to its document so the page, not the frame, scrolls. */
  private onLoad = (): void => {
    const doc = this.frame?.contentDocument;
    if (!doc?.documentElement) return;
    this.clickDoc?.removeEventListener('click', this.onFrameClick);
    doc.addEventListener('click', this.onFrameClick);
    this.clickDoc = doc;
    const fit = (): void => {
      if (this.frame) this.frame.style.height = `${doc.documentElement.scrollHeight}px`;
    };
    fit();
    this.resizeObserver?.disconnect();
    if (typeof ResizeObserver !== 'undefined') {
      this.resizeObserver = new ResizeObserver(fit);
      this.resizeObserver.observe(doc.documentElement);
    }
    this.scrollToTargetFragment();
  };

  private scrollToTargetFragment(): void {
    const frag = this.targetFragment.replace(/^#/, '');
    if (!/^comment-[1-9]\d*$/.test(frag)) return;
    const doc = this.frame?.contentDocument;
    if (!doc) return;
    const el = doc.getElementById(frag);
    if (!el) return;
    if (typeof el.scrollIntoView === 'function') {
      el.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }
  }

  override render(): TemplateResult {
    if (this.error) {
      return html`<div class="error-state">${this.error}</div>`;
    }
    return html`<iframe
      title="Markdown preview"
      sandbox=${PREVIEW_SANDBOX}
      referrerpolicy="no-referrer"
      .srcdoc=${this.srcdoc}
      @load=${this.onLoad}
    ></iframe>`;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-markdown-frame': ScionArtifactMarkdownFrame;
  }
}
