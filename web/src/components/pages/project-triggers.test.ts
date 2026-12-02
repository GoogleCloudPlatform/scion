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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import { clearSourceExtensionsForTests } from '../triggers/source-extensions.js';
import './project-triggers.js';
import type { ScionPageProjectTriggers } from './project-triggers.js';
import './project-detail.js';
import type { ScionPageProjectDetail } from './project-detail.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-project-triggers', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/projects/proj-1/triggers');
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders 404 and makes zero API requests when hub.triggers flag is off', async () => {
    setServerFlags({ 'hub.triggers': false });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('sl-tab-group')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders all four tabs when hub.triggers flag is on and honors deep-link params', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState(
      {},
      '',
      '/projects/proj-1/triggers?tab=rules&new=1&source=custom-src&preset=p-1'
    );

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 30));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-fire-list')).toBeTruthy();

    const triggerList = el.shadowRoot?.querySelector('scion-trigger-list') as HTMLElement & {
      pendingCreateSource: string;
      pendingCreatePreset: string;
    };
    expect(triggerList.pendingCreateSource).toBe('custom-src');
    expect(triggerList.pendingCreatePreset).toBe('p-1');

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      initialSourceKind: string;
    };
    expect(eventList.initialSourceKind).toBe('');
  });

  it('passes source query param to scion-trigger-event-list when deep-linking to Events tab', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=events&source=github');

    const eventUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          eventUrls.push(url);
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await el.updateComplete;

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      initialSourceKind: string;
    };
    expect(eventList.initialSourceKind).toBe('github');
    expect(
      eventUrls.every((u) => new URL(u, 'http://localhost').searchParams.get('source') === 'github')
    ).toBe(true);
  });

  it('shows the Triggers header button on project-detail only when hub.triggers is on (O5)', async () => {
    window.history.replaceState({}, '', '/projects/proj-1');
    class MockEventSource {
      addEventListener(): void {}
      removeEventListener(): void {}
      close(): void {}
    }
    vi.stubGlobal('EventSource', MockEventSource);
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    setServerFlags({ 'hub.triggers': false });
    const detail = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    document.body.appendChild(detail);
    await new Promise((r) => setTimeout(r, 40));
    await detail.updateComplete;

    expect(detail.shadowRoot?.querySelector('[data-triggers-button]')).toBeNull();

    // Flip flag ON -> header button appears.
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.triggers': true });
    await detail.updateComplete;

    const btn = detail.shadowRoot?.querySelector('[data-triggers-button]');
    expect(btn).toBeTruthy();
    const link = detail.shadowRoot?.querySelector('[data-triggers-link]') as HTMLAnchorElement;
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/triggers');
  });
});
