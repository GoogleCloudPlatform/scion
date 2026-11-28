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
 * Tests for `triggers/github/register.ts` (M5.1):
 * - Source kind + event columns + event detail + Automation tab registration
 * - Flag-off hides all registrations
 */

import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { render } from 'lit';
import {
  clearSourceExtensionsForTests,
  getEventColumns,
  getEventDetail,
  getSourceKind,
} from '../source-extensions.js';
import {
  clearProjectGitHubTabsForTests,
  getRegisteredProjectGitHubTabs,
} from '../../pages/project-github-tabs.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import { registerGitHubExtensions } from './register.js';
import type { TriggerEventDetail } from '../types.js';

describe('GitHub trigger extension registration (M5.1)', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    clearProjectGitHubTabsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    registerGitHubExtensions();
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    clearProjectGitHubTabsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  it('hides all GitHub registrations when hub.github_triggers is off', () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    expect(getSourceKind('github')).toBeUndefined();
    expect(getEventColumns('github')).toEqual([]);
    expect(getEventDetail('github')).toBeUndefined();
    expect(getRegisteredProjectGitHubTabs()).toEqual([]);
  });

  it('exposes github source kind, event columns, event detail, and Automation tab when enabled', () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const kind = getSourceKind('github');
    expect(kind).toBeDefined();
    expect(kind!.label).toBe('GitHub');
    expect(kind!.sourceIdMode).toBe('none');

    const cols = getEventColumns('github');
    expect(cols.map((c) => c.id)).toEqual(['repo_number', 'action', 'sender', 'command']);

    const sampleEvent: TriggerEventDetail = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'github', id: '' },
      type: 'github.issue_comment.created',
      subject: 'github:acme/api#42',
      dedupKey: 'd1',
      occurredAt: '2026-11-28T10:00:00Z',
      receivedAt: '2026-11-28T10:00:01Z',
      payloadBytes: 120,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-11-28T10:00:01Z',
      attributes: {
        repo: 'acme/api',
        number: '42',
        action: 'created',
        sender: 'alice',
        command: 'review',
      },
      lists: {
        labels: ['bug', 'priority'],
      },
    };

    expect(cols[0].render(sampleEvent)).toBe('acme/api#42');
    expect(cols[1].render(sampleEvent)).toBe('created');
    expect(cols[2].render(sampleEvent)).toBe('@alice');
    expect(cols[3].render(sampleEvent)).toBe('/review');

    const detailExt = getEventDetail('github');
    expect(detailExt).toBeDefined();

    // Verify enriched badge reads the hub's `enriched` attribute ("true" | "failed")
    const container = document.createElement('div');
    render(
      detailExt!.render({
        ...sampleEvent,
        attributes: { ...sampleEvent.attributes, enriched: 'failed' },
      }),
      container
    );
    const badge = container.querySelector('[data-testid="github-event-enriched-badge"]');
    expect(badge).not.toBeNull();
    expect(badge!.textContent).toContain('enriched: failed');
    expect(badge!.getAttribute('variant')).toBe('danger');

    const tabs = getRegisteredProjectGitHubTabs();
    expect(tabs.map((t) => t.id)).toEqual(['automation']);
    expect(tabs[0].order).toBe(10);
    expect(tabs[0].requiresConnection).toBe(true);
  });
});
