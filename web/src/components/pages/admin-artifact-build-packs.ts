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
 * Hub Admin HTML Artifact Build-Pack Catalog Page (/admin/artifact-build-packs).
 */

import { LitElement, html, css } from 'lit';
import { customElement } from 'lit/decorators.js';
import '../shared/artifact-build-pack-catalog.js';

@customElement('scion-page-admin-artifact-build-packs')
export class ScionPageAdminArtifactBuildPacks extends LitElement {
  static override styles = css`
    :host {
      display: block;
      padding: 1.5rem;
      max-width: 72rem;
    }

    .page-intro {
      margin: 0 0 1.25rem;
      font-size: 0.9375rem;
      color: var(--scion-text-muted);
      line-height: 1.5;
    }
  `;

  override render() {
    return html`
      <p class="page-intro">
        Manage versioned HTML artifact build packs installed in the Hub-wide shared catalog.
      </p>
      <scion-artifact-build-pack-catalog scope="hub"></scion-artifact-build-pack-catalog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-artifact-build-packs': ScionPageAdminArtifactBuildPacks;
  }
}
