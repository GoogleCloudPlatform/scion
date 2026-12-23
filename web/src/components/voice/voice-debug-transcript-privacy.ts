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
 * Read-only Debug Transcript Privacy Statement section for `/profile/voice`
 * (`ptone/scion#12597`).
 *
 * Rendered only when `hub.voice_debug_transcript` is enabled. Never opens the
 * microphone, never mutates preferences, and keeps policy-pending retention,
 * sharing, and access-guarantee wording parameterized (not settled ahead of
 * design §7.2 sign-off).
 */

import { LitElement, html, css, type TemplateResult } from 'lit';
import { customElement } from 'lit/decorators.js';

@customElement('scion-voice-debug-transcript-privacy')
export class ScionVoiceDebugTranscriptPrivacy extends LitElement {
  static override styles = css`
    :host {
      display: block;
    }

    .section-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      margin-bottom: 1.25rem;
      color: var(--scion-text);
    }

    h2 {
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.375rem 0;
    }

    .section-desc {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 0.875rem 0;
      line-height: 1.5;
    }

    .privacy-list {
      margin: 0 0 1rem 0;
      padding-left: 1.25rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      font-size: 0.875rem;
      line-height: 1.5;
      color: var(--scion-text);
    }

    .privacy-list li {
      overflow-wrap: anywhere;
    }

    .policy-note {
      padding: 0.625rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
      line-height: 1.5;
    }

    .voice-link {
      display: inline-flex;
      align-items: center;
      min-height: 44px;
      color: var(--scion-primary);
      text-decoration: underline;
      font-size: 0.875rem;
      font-weight: 500;
    }
  `;

  override render(): TemplateResult {
    return html`
      <section
        class="section-card"
        data-section="debug-transcript-privacy"
        aria-label="Debug transcript privacy"
      >
        <h2>Debug transcript privacy</h2>
        <p class="section-desc">
          The Voice debug transcript log is an optional, per-user troubleshooting tool that starts
          <strong>OFF</strong> by default and is managed from the Voice page. Reading this statement
          never opens your microphone.
        </p>

        <ul class="privacy-list">
          <li>
            <strong>What is and is not captured:</strong> Records intended wording, provider output
            transcripts, and browser playback status for turns captured while active. User input
            transcription is <em>unavailable in v1 (not recorded)</em> and translation is
            <em>unavailable (not supported)</em>. No raw audio is recorded. If input transcription
            is enabled in the future, possible bystander speech picked up by your microphone may
            also be transcribed.
          </li>
          <li>
            <strong>Voice page scope:</strong> Logging is scoped to the Voice page where you start
            it. Navigating away from Voice requests a stop without changing your global microphone,
            fences subsequent off-page turns, and never restarts automatically when you return.
          </li>
          <li>
            <strong>Private review &amp; local export:</strong> Captured entries are kept in browser
            memory only while you review them (never stored in browser storage). Support references
            alone grant no access. If you use <strong>Export selected</strong>, exported copies do
            not expire and leave Scion's retention and deletion control.
          </li>
          <li>
            <strong>Stopping &amp; deletion:</strong> You can stop capture or request deletion from
            Voice Diagnostics at any time. Deleting a log does not affect original conversation
            messages or copies you already exported outside Scion.
          </li>
        </ul>

        <p class="policy-note" data-policy-pending-note>
          <strong>Policy notice:</strong> Exact capture-window limits, storage retention durations,
          and final deletion/access guarantee wording are configured by server policy once privacy
          policy review is finalized.
        </p>

        <a class="voice-link" href="/voice" data-profile-voice-diagnostics-link>
          Open Voice page Diagnostics
        </a>
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-debug-transcript-privacy': ScionVoiceDebugTranscriptPrivacy;
  }
}
