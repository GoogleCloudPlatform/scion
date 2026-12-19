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
 * Full-screen in-app artifact viewer for installed PWA / standalone mode
 * (ptone/scion#11723).
 *
 * In `display-mode: standalone` (or iOS `navigator.standalone`), opening a
 * `target="_blank"` artifact view or raw file link navigates the same
 * chrome-less window with no browser Back button or tab switcher. This
 * component renders HTML bundle views (in the shared sandboxed untrusted
 * frame) and inline raw files (images and text) in-app with a fixed
 * "Back to Scion" and close bar so the user can always return.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { renderUntrustedViewFrame, untrustedViewFrameStyles } from './untrusted-view-frame.js';

export type StandaloneArtifactViewTarget =
  | {
      kind: 'html';
      title: string;
      path: string;
      url: string;
      owner: string;
    }
  | {
      kind: 'raw';
      title: string;
      path: string;
      /** Raw file URL (e.g. /api/v1/artifacts/{id}/versions/{seq}/files/{path}). */
      rawUrl: string;
      /** Streaming URL for fetch() of text content (same URL with ?stream=1). */
      streamUrl: string;
      /** Media type (e.g. 'image/png', 'text/markdown', 'text/plain'). */
      mediaType: string;
    };

@customElement('scion-artifact-standalone-view')
export class ScionArtifactStandaloneView extends LitElement {
  @property({ attribute: false }) target: StandaloneArtifactViewTarget | null = null;

  @state() private loading = false;
  @state() private rawText: string | null = null;
  @state() private loadError: string | null = null;

  private abortController: AbortController | null = null;
  private loadGen = 0;

  static override styles = [
    untrustedViewFrameStyles,
    css`
      :host {
        display: block;
      }

      .standalone-shell {
        position: fixed;
        inset: 0;
        z-index: 1000;
        display: flex;
        flex-direction: column;
        height: var(--scion-app-height, 100dvh);
        overflow: hidden;
        background: var(--scion-bg, var(--sl-color-neutral-50));
        color: var(--scion-text, var(--sl-color-neutral-900));
      }

      .standalone-bar {
        position: relative;
        z-index: 2;
        flex-shrink: 0;
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: max(0.5rem, env(safe-area-inset-top)) max(0.75rem, env(safe-area-inset-right))
          0.5rem max(0.75rem, env(safe-area-inset-left));
        background: var(--scion-surface, var(--sl-color-neutral-0));
        border-bottom: 1px solid var(--scion-border, var(--sl-color-neutral-200));
      }

      .back-to-scion-btn {
        flex-shrink: 0;
      }

      .standalone-title {
        flex: 1;
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text-muted, var(--sl-color-neutral-600));
      }

      .close-btn {
        flex-shrink: 0;
      }

      .standalone-body {
        flex: 1;
        min-height: 0;
        overflow: auto;
        display: flex;
        flex-direction: column;
        padding-bottom: env(safe-area-inset-bottom);
      }

      .standalone-body .untrusted {
        flex: 1;
        min-height: 0;
        border: none;
        border-radius: 0;
        --untrusted-frame-height: 100%;
      }

      .standalone-body .untrusted-frame-wrap {
        flex: 1;
        min-height: 0;
        display: flex;
        flex-direction: column;
      }

      .standalone-body .untrusted iframe {
        flex: 1;
        height: 100%;
      }

      .raw-image-wrap {
        flex: 1;
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 1rem;
        overflow: auto;
      }

      .raw-image-wrap img {
        max-width: 100%;
        height: auto;
        display: block;
      }

      .raw-text {
        margin: 0;
        padding: 1rem max(1rem, env(safe-area-inset-right)) max(1rem, env(safe-area-inset-bottom))
          max(1rem, env(safe-area-inset-left));
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.875rem;
        line-height: 1.5;
        white-space: pre-wrap;
        word-break: break-word;
        color: var(--scion-text, var(--sl-color-neutral-900));
      }

      .state-box {
        flex: 1;
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 0.75rem;
        padding: 2rem 1rem;
        color: var(--scion-text-muted, var(--sl-color-neutral-600));
        text-align: center;
      }

      .state-box p {
        margin: 0;
      }
    `,
  ];

  private onKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape' && this.target) {
      e.preventDefault();
      this.close();
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener('keydown', this.onKeyDown);
  }

  override disconnectedCallback(): void {
    window.removeEventListener('keydown', this.onKeyDown);
    this.abortController?.abort();
    this.abortController = null;
    super.disconnectedCallback();
  }

  protected override willUpdate(changed: PropertyValues): void {
    if (changed.has('target')) {
      this.syncTarget();
    }
  }

  private syncTarget(): void {
    this.abortController?.abort();
    this.abortController = null;
    this.loadGen++;
    this.loading = false;
    this.rawText = null;
    this.loadError = null;

    const t = this.target;
    if (!t || t.kind !== 'raw') return;
    if (t.mediaType.toLowerCase().startsWith('image/')) return;
    void this.fetchRawText(t.streamUrl);
  }

  private async fetchRawText(url: string): Promise<void> {
    const gen = ++this.loadGen;
    const ctrl = new AbortController();
    this.abortController = ctrl;
    this.loading = true;
    this.loadError = null;
    this.rawText = null;

    try {
      const resp = await apiFetch(url, { signal: ctrl.signal, authErrors: 'caller' });
      if (!resp.ok) {
        throw new Error(`Could not load file (${resp.status}).`);
      }
      const text = await resp.text();
      if (gen !== this.loadGen) return;
      this.rawText = text;
    } catch (err) {
      if (ctrl.signal.aborted || gen !== this.loadGen) return;
      this.loadError = err instanceof Error ? err.message : 'Could not load file.';
    } finally {
      if (gen === this.loadGen) {
        this.loading = false;
        this.abortController = null;
      }
    }
  }

  private close = (): void => {
    this.dispatchEvent(new CustomEvent('standalone-view-close', { bubbles: true, composed: true }));
  };

  private renderBody(target: StandaloneArtifactViewTarget): TemplateResult {
    if (target.kind === 'html') {
      return renderUntrustedViewFrame({
        url: target.url,
        title: target.title,
        owner: target.owner,
      });
    }
    if (target.mediaType.toLowerCase().startsWith('image/')) {
      return html`
        <div class="raw-image-wrap">
          <img src=${target.rawUrl} alt=${target.title} />
        </div>
      `;
    }
    if (this.loading) {
      return html`
        <div class="state-box">
          <sl-spinner></sl-spinner>
          <p>Loading ${target.path}…</p>
        </div>
      `;
    }
    if (this.loadError) {
      return html`
        <div class="state-box">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <p>${this.loadError}</p>
          <sl-button size="small" @click=${(): void => void this.fetchRawText(target.streamUrl)}>
            Retry
          </sl-button>
        </div>
      `;
    }
    return html`<pre class="raw-text"><code>${this.rawText ?? ''}</code></pre>`;
  }

  override render(): TemplateResult | typeof nothing {
    const t = this.target;
    if (!t) return nothing;
    return html`
      <div
        class="standalone-shell"
        role="dialog"
        aria-modal="true"
        aria-label=${t.title}
        data-testid="standalone-artifact-view"
      >
        <div class="standalone-bar">
          <sl-button
            size="small"
            class="back-to-scion-btn"
            data-testid="standalone-back-to-scion"
            @click=${this.close}
          >
            <sl-icon slot="prefix" name="arrow-left"></sl-icon>
            Back to Scion
          </sl-button>
          <span class="standalone-title" title=${t.path}>${t.path}</span>
          <sl-icon-button
            class="close-btn"
            name="x-lg"
            label="Close"
            @click=${this.close}
          ></sl-icon-button>
        </div>
        <div class="standalone-body">${this.renderBody(t)}</div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-standalone-view': ScionArtifactStandaloneView;
  }
}
