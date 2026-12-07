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

import { LitElement, html, css } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { AdminStatus } from '../../lib/admin-permissions.js';
import type { PageData } from '../../shared/types.js';
import type { SCIMConfig } from '../admin/admin-scim-types.js';
import '../admin/admin-scim-config.js';
import '../admin/admin-scim-tokens.js';

@customElement('scion-admin-integrations-scim')
export class ScionAdminIntegrationsSCIM extends LitElement {
  @property({ type: Object }) adminStatus: AdminStatus | null = null;
  @property({ type: Object }) pageData?: PageData;

  @state() private tokenMaxExpiryDays = 365;

  static override styles = css`
    :host {
      display: block;
    }

    .sections-stack {
      display: flex;
      flex-direction: column;
      gap: 1.5rem;
    }
  `;

  private handleSCIMConfigChanged(e: CustomEvent<{ config?: SCIMConfig }>): void {
    const maxDays = e.detail?.config?.token_max_expiry_days;
    if (typeof maxDays === 'number' && maxDays > 0) {
      this.tokenMaxExpiryDays = maxDays;
    }
  }

  override render() {
    return html`
      <div
        class="sections-stack"
        @scim-config-changed=${(e: CustomEvent<{ config?: SCIMConfig }>) =>
          this.handleSCIMConfigChanged(e)}
      >
        <scion-admin-scim-config
          .adminStatus=${this.adminStatus}
          .pageData=${this.pageData}
        ></scion-admin-scim-config>
        <scion-admin-scim-tokens
          .adminStatus=${this.adminStatus}
          .pageData=${this.pageData}
          .tokenMaxExpiryDays=${this.tokenMaxExpiryDays}
        ></scion-admin-scim-tokens>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-integrations-scim': ScionAdminIntegrationsSCIM;
  }
}
