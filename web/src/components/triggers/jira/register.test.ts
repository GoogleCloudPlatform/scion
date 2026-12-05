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

import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import {
  JIRA_INTEGRATION_FLAG,
  JIRA_TRIGGERS_FLAG,
  TRIGGERS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../../utils/feature-flags.js';
import {
  clearSourceExtensionsForTests,
  getEventColumns,
  getEventDetail,
  getFormAuthoring,
  getRegisteredSourceCards,
  getSourceKind,
} from '../source-extensions.js';
import type { TriggerEventSummary } from '../types.js';
import jiraFieldPalette from './field-palette.json';
import { getJiraEventColumns, registerJiraExtensions } from './register.js';

describe('Jira trigger source provider registration', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    registerJiraExtensions();
  });

  afterEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  it('hides all Jira trigger registrations when any required flag is off (AC1)', () => {
    const combinations = [
      { [TRIGGERS_FLAG]: false, [JIRA_INTEGRATION_FLAG]: false, [JIRA_TRIGGERS_FLAG]: false },
      { [TRIGGERS_FLAG]: true, [JIRA_INTEGRATION_FLAG]: false, [JIRA_TRIGGERS_FLAG]: true },
      { [TRIGGERS_FLAG]: true, [JIRA_INTEGRATION_FLAG]: true, [JIRA_TRIGGERS_FLAG]: false },
      { [TRIGGERS_FLAG]: false, [JIRA_INTEGRATION_FLAG]: true, [JIRA_TRIGGERS_FLAG]: true },
    ];

    for (const flags of combinations) {
      delete window.__SCION_FEATURES__;
      resetServerFlagStateForTests();
      setServerFlags(flags);

      expect(getSourceKind('jira')).toBeUndefined();
      expect(getRegisteredSourceCards().find((c) => c.sourceKind === 'jira')).toBeUndefined();
      expect(getFormAuthoring('jira')).toBeUndefined();
      expect(getEventColumns('jira')).toEqual([]);
      expect(getEventDetail('jira')).toBeUndefined();
    }
  });

  it('exposes all Jira registrations when hub.triggers, hub.jira_integration, and hub.jira_triggers are on', () => {
    setServerFlags({
      [TRIGGERS_FLAG]: true,
      [JIRA_INTEGRATION_FLAG]: true,
      [JIRA_TRIGGERS_FLAG]: true,
    });

    const kind = getSourceKind('jira');
    expect(kind).toBeDefined();
    expect(kind?.label).toBe('Jira');
    expect(kind?.sourceIdMode).toBe('none');
    expect(kind?.defaultTypes).toEqual(['jira.issue.created']);
    expect(kind?.presetIds).toEqual([
      'jira.asa_mentioned',
      'jira.status_changed',
      'jira.label_added',
      'jira.issue_created',
    ]);
    expect(kind?.fieldPalette).toEqual(jiraFieldPalette);

    expect(getRegisteredSourceCards().find((c) => c.sourceKind === 'jira')).toBeDefined();
    expect(getFormAuthoring('jira')).toBeDefined();
    expect(getEventDetail('jira')).toBeDefined();
    expect(getEventColumns('jira').map((c) => c.header)).toEqual([
      'Issue',
      'Project',
      'Status',
      'Actor',
    ]);
  });

  it('renders plain-text event columns from event attributes with fallback dash', () => {
    const cols = getJiraEventColumns();
    const populated: TriggerEventSummary = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'jira', id: 'cloud-1' },
      type: 'jira.issue.updated',
      subject: 'issue/10001',
      dedupKey: 'jira:deliv-1',
      occurredAt: '2026-12-05T15:00:00Z',
      receivedAt: '2026-12-05T15:00:01Z',
      attributes: {
        issue_key: 'ENG-42',
        project_key: 'ENG',
        status: 'In Progress',
        actor_account_id: '5b10a2844c20165700ede21g',
      },
      payloadBytes: 512,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-12-05T15:00:01Z',
    };

    expect(cols.map((c) => c.render(populated))).toEqual([
      'ENG-42',
      'ENG',
      'In Progress',
      '5b10a2844c20165700ede21g',
    ]);

    const empty: TriggerEventSummary = { ...populated, attributes: {} };
    expect(cols.map((c) => c.render(empty))).toEqual(['—', '—', '—', '—']);
  });
});
