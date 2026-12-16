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
 * Overview tab of the Brokers area detail page: the runtime target card of a
 * Runtime Broker, a read view of its capacity, and its capabilities.
 */

import { LitElement, html, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';

import type {
  BrokerCapabilities,
  BrokerSettingsResponse,
  RuntimeBroker,
} from '../../shared/types.js';
import { effectiveLimitText, limitSourceLabel } from '../../shared/broker-capacity.js';
import { brokerAreaStyles } from '../shared/broker-area-styles.js';
import '../shared/broker-runtime-target-card.js';

@customElement('scion-broker-area-overview')
export class ScionBrokerAreaOverview extends LitElement {
  @property({ type: Object })
  broker: RuntimeBroker | null = null;

  @property({ type: Object })
  settings: BrokerSettingsResponse | null = null;

  static override styles = brokerAreaStyles;

  private renderCapacity() {
    const effective = this.settings?.effective?.maxAgents;
    if (!effective) return nothing;
    return html`
      <div class="section capacity-section">
        <div class="section-header">
          <h2>Capacity</h2>
        </div>
        <p class="tab-note">
          Max concurrent agents: ${effectiveLimitText(effective.value)} (from
          ${limitSourceLabel(effective.source)})
          ${effective.count === undefined || effective.count === null
            ? nothing
            : html`· ${effective.count} counted now`}
        </p>
      </div>
    `;
  }

  private renderCapabilities(capabilities: BrokerCapabilities) {
    return html`
      <div class="section">
        <div class="section-header">
          <h2>Capabilities</h2>
        </div>
        <div class="capabilities-row">
          <span class="capability-tag ${capabilities.webPty ? 'enabled' : ''}">WebPTY</span>
          <span class="capability-tag ${capabilities.sync ? 'enabled' : ''}">Sync</span>
          <span class="capability-tag ${capabilities.attach ? 'enabled' : ''}">Attach</span>
        </div>
      </div>
    `;
  }

  override render() {
    const broker = this.broker;
    if (!broker) return nothing;
    return html`
      <scion-broker-runtime-target-card .broker=${broker}></scion-broker-runtime-target-card>
      ${this.renderCapacity()}
      ${broker.capabilities ? this.renderCapabilities(broker.capabilities) : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-broker-area-overview': ScionBrokerAreaOverview;
  }
}
