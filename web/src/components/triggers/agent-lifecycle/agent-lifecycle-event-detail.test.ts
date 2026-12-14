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

import { afterEach, describe, expect, it } from 'vitest';
import type { TriggerEventDetail } from '../types.js';
import './agent-lifecycle-event-detail.js';
import type { ScionAgentLifecycleEventDetail } from './agent-lifecycle-event-detail.js';

describe('<scion-agent-lifecycle-event-detail>', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders lifecycle attributes and causal attribution as plain text', async () => {
    const ev: TriggerEventDetail = {
      id: 'ev-lc-1',
      projectId: 'proj-1',
      source: { kind: 'agent_lifecycle', id: 'proj-1' },
      type: 'agent.stalled',
      subject: 'agent:ag-123',
      dedupKey: 'outbox-42',
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      receivedAt: '2026-12-14T05:00:00Z',
      payloadBytes: 0,
      payloadTruncated: false,
      attributes: {
        agent_id: 'ag-123',
        agent_slug: 'dev-worker',
        stage: 'stalled',
        transition: 'activity_changed',
        activity: 'stalled',
        previous_activity: 'working',
        template: 'developer',
        cause_trigger_id: 'tr-9',
        cause_fire_id: 'fire-7',
        cause_depth: '1',
      },
    };

    const el = document.createElement(
      'scion-agent-lifecycle-event-detail'
    ) as ScionAgentLifecycleEventDetail;
    el.event = ev;
    document.body.appendChild(el);
    await el.updateComplete;

    const container = el.shadowRoot?.querySelector('[data-testid="agent-lifecycle-event-detail"]');
    expect(container).not.toBeNull();
    const text = container?.textContent ?? '';
    expect(text).toContain('dev-worker (ag-123)');
    expect(text).toContain('stalled');
    expect(text).toContain('activity_changed');
    expect(text).toContain('working -> stalled');
    expect(text).toContain('developer');
    expect(text).toContain('trigger=tr-9');
    expect(text).toContain('fire=fire-7');
    expect(text).toContain('depth=1');
    expect(text.toLowerCase()).not.toContain('lifecycle' + '_triggers');
  });

  it('renders nothing when event has no lifecycle attributes', async () => {
    const ev: TriggerEventDetail = {
      id: 'ev-lc-empty',
      projectId: 'proj-1',
      source: { kind: 'agent_lifecycle', id: 'proj-1' },
      type: 'agent.stopped',
      subject: 'agent:ag-0',
      dedupKey: 'outbox-0',
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      receivedAt: '2026-12-14T05:00:00Z',
      payloadBytes: 0,
      payloadTruncated: false,
      attributes: {},
    };

    const el = document.createElement(
      'scion-agent-lifecycle-event-detail'
    ) as ScionAgentLifecycleEventDetail;
    el.event = ev;
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="agent-lifecycle-event-detail"]')).toBeNull();
  });
});
