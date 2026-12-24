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
 * feature-flags — unit tests.
 *
 * Validates the feature-flag module after the access boundary
 * hard cutover: access boundary flags are removed; native_chat
 * flags are retained and default-on.
 */

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect, beforeEach, vi } from 'vitest';
import * as featureFlags from './feature-flags.js';
import * as chatScheduled from '../client/chat-scheduled.js';
import * as chatStars from '../client/chat-stars.js';
import * as filterQuery from '../shared/filter-query/index.js';
import {
  DECISIONS_FLAG,
  JIRA_INTEGRATION_FLAG,
  JIRA_TRIGGERS_FLAG,
  TRIGGERS_FLAG,
  decisionsEnabled,
  isFeatureEnabled,
  jiraTriggersEnabled,
  setFeatureFlag,
  setServerFlags,
  resetServerFlagStateForTests,
} from './feature-flags.js';

const featureFlagExports: Record<string, unknown> = featureFlags;

// ---------------------------------------------------------------------------
// Setup
// ---------------------------------------------------------------------------

beforeEach(() => {
  // Clear server-injected features
  delete window.__SCION_FEATURES__;
  // Clear any localStorage overrides
  try {
    localStorage.removeItem('scion:feature:web.native_chat');
    localStorage.removeItem('scion:feature:web.access_boundaries_read');
    localStorage.removeItem('scion:feature:web.access_boundaries_authoring');
    localStorage.removeItem('scion:feature:web.fixture_flag');
    localStorage.removeItem('scion:feature:test.flag');
  } catch {
    // ignore in environments without localStorage
  }
  resetServerFlagStateForTests();
});

// ---------------------------------------------------------------------------
// Removed access boundary flags
// ---------------------------------------------------------------------------

describe('feature-flags: web.agent_edit', () => {
  it('defaults ON (in DEFAULT_ON_FLAGS) with no server value or override', () => {
    expect(isFeatureEnabled('web.agent_edit')).toBe(true);
  });

  it('the server can still turn it off', () => {
    setServerFlags({ 'web.agent_edit': false });
    expect(isFeatureEnabled('web.agent_edit')).toBe(false);
  });
});

describe('feature-flags: starred messages flag removed', () => {
  it('does not export CHAT_STARRED_MESSAGES_EXPERIMENT or starredMessagesEnabled from chat-stars', () => {
    // Type-level check: neither symbol is exported from client/chat-stars.ts.
    type HasFlag = 'CHAT_STARRED_MESSAGES_EXPERIMENT' extends keyof typeof chatStars ? true : false;
    type HasHelper = 'starredMessagesEnabled' extends keyof typeof chatStars ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect((chatStars as Record<string, unknown>).CHAT_STARRED_MESSAGES_EXPERIMENT).toBeUndefined();
    expect((chatStars as Record<string, unknown>).starredMessagesEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.chat_starred_messages')).toBe(false);
  });
});

describe('feature-flags: batch-1 default-on experiments', () => {
  const defaultOnBatch = ['hub.user_delete_force_cascade', 'web.artifact_manage_access'] as const;

  for (const name of defaultOnBatch) {
    it(`${name} defaults ON (in DEFAULT_ON_FLAGS) and can be disabled by the server`, () => {
      expect(isFeatureEnabled(name)).toBe(true);
      setServerFlags({ [name]: false });
      expect(isFeatureEnabled(name)).toBe(false);
    });
  }
});

describe('feature-flags: agents_column_picker flag removed', () => {
  it('does not export AGENTS_COLUMN_PICKER_FLAG or agentsColumnPickerEnabled', () => {
    type HasFlag = 'AGENTS_COLUMN_PICKER_FLAG' extends keyof typeof featureFlags ? true : false;
    type HasHelper = 'agentsColumnPickerEnabled' extends keyof typeof featureFlags ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect(featureFlagExports.AGENTS_COLUMN_PICKER_FLAG).toBeUndefined();
    expect(featureFlagExports.agentsColumnPickerEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.agents_column_picker')).toBe(false);
  });
});

describe('feature-flags: artifact_review_editor flag removed', () => {
  it('does not export ARTIFACT_REVIEW_EDITOR_FLAG', () => {
    type HasFlag = 'ARTIFACT_REVIEW_EDITOR_FLAG' extends keyof typeof featureFlagExports
      ? true
      : false;
    const hasFlag: HasFlag = false;
    expect(hasFlag).toBe(false);
    expect(
      (featureFlagExports as Record<string, unknown>).ARTIFACT_REVIEW_EDITOR_FLAG
    ).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.artifact_review_editor')).toBe(false);
  });
});

describe('feature-flags: voice_auto_turn_detection flag retired into hub.voice_mode', () => {
  it('does not export VOICE_AUTO_TURN_DETECTION_FLAG or voiceAutoTurnDetectionEnabled', () => {
    type HasFlag = 'VOICE_AUTO_TURN_DETECTION_FLAG' extends keyof typeof featureFlags
      ? true
      : false;
    type HasHelper = 'voiceAutoTurnDetectionEnabled' extends keyof typeof featureFlags
      ? true
      : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect(featureFlagExports.VOICE_AUTO_TURN_DETECTION_FLAG).toBeUndefined();
    expect(featureFlagExports.voiceAutoTurnDetectionEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('hub.voice_auto_turn_detection')).toBe(false);
  });
});

describe('feature-flags: voice_reply_renderer flag retired into hub.voice_mode', () => {
  it('does not export VOICE_REPLY_RENDERER_FLAG or voiceReplyRendererEnabled', () => {
    type HasFlag = 'VOICE_REPLY_RENDERER_FLAG' extends keyof typeof featureFlags ? true : false;
    type HasHelper = 'voiceReplyRendererEnabled' extends keyof typeof featureFlags ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect(featureFlagExports.VOICE_REPLY_RENDERER_FLAG).toBeUndefined();
    expect(featureFlagExports.voiceReplyRendererEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('hub.voice_reply_renderer')).toBe(false);
  });
});

describe('feature-flags: voice_memory flag retired into hub.voice_mode', () => {
  it('does not export VOICE_MEMORY_FLAG or voiceMemoryEnabled', () => {
    type HasFlag = 'VOICE_MEMORY_FLAG' extends keyof typeof featureFlags ? true : false;
    type HasHelper = 'voiceMemoryEnabled' extends keyof typeof featureFlags ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect(featureFlagExports.VOICE_MEMORY_FLAG).toBeUndefined();
    expect(featureFlagExports.voiceMemoryEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('hub.voice_memory')).toBe(false);
  });
});

describe('feature-flags: sse_hidden_tab_close flag removed', () => {
  it('does not export SSE_HIDDEN_TAB_CLOSE_FLAG', () => {
    type HasFlag = 'SSE_HIDDEN_TAB_CLOSE_FLAG' extends keyof typeof featureFlagExports
      ? true
      : false;
    const hasFlag: HasFlag = false;
    expect(hasFlag).toBe(false);
    expect(
      (featureFlagExports as Record<string, unknown>).SSE_HIDDEN_TAB_CLOSE_FLAG
    ).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.sse_hidden_tab_close')).toBe(false);
  });
});

describe('feature-flags: access boundary flags removed', () => {
  it('does not export ACCESS_BOUNDARIES_READ_FLAG', () => {
    expect(featureFlagExports.ACCESS_BOUNDARIES_READ_FLAG).toBeUndefined();
  });

  it('does not export ACCESS_BOUNDARIES_AUTHORING_FLAG', () => {
    expect(featureFlagExports.ACCESS_BOUNDARIES_AUTHORING_FLAG).toBeUndefined();
  });

  it('access_boundaries_read defaults to OFF (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.access_boundaries_read')).toBe(false);
  });

  it('access_boundaries_authoring defaults to OFF', () => {
    expect(isFeatureEnabled('web.access_boundaries_authoring')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed palette flag
// ---------------------------------------------------------------------------

describe('feature-flags: palette flag removed', () => {
  it('does not export NATIVE_CHAT_PALETTE_FLAG', () => {
    expect(featureFlagExports.NATIVE_CHAT_PALETTE_FLAG).toBeUndefined();
  });
});

// ---------------------------------------------------------------------------
// Removed v2 flag
// ---------------------------------------------------------------------------

describe('feature-flags: v2 flag removed', () => {
  it('does not export NATIVE_CHAT_V2_FLAG', () => {
    expect(featureFlagExports.NATIVE_CHAT_V2_FLAG).toBeUndefined();
  });
});

// ---------------------------------------------------------------------------
// Retained native_chat flags
// ---------------------------------------------------------------------------

describe('feature-flags: native_chat flags retained', () => {
  it('web.native_chat defaults to ON', () => {
    expect(isFeatureEnabled('web.native_chat')).toBe(true);
  });
});

// ---------------------------------------------------------------------------
// Removed terminal workspace flag (graduated, ptone/scion#4917)
// ---------------------------------------------------------------------------

describe('feature-flags: terminal workspace flag removed', () => {
  it('does not export TERMINAL_WORKSPACE_FLAG', () => {
    expect(featureFlagExports.TERMINAL_WORKSPACE_FLAG).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.terminal_workspace')).toBe(false);
  });

  it('unrelated flags not in DEFAULT_ON_FLAGS still default to false', () => {
    expect(isFeatureEnabled('test.flag')).toBe(false);
    expect(isFeatureEnabled('web.access_boundaries_read')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed project thread groups flag (graduated, ptone/scion#5546)
// ---------------------------------------------------------------------------

describe('feature-flags: project thread groups flag removed', () => {
  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('hub.chat_thread_groups')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Consolidated Decisions flag (ptone/scion#8223)
// ---------------------------------------------------------------------------

describe('feature-flags: web.decisions consolidation', () => {
  it('does not export CHAT_CHOICES_FLAG or PROJECT_DECISIONS_FLAG', () => {
    expect((featureFlags as Record<string, unknown>).CHAT_CHOICES_FLAG).toBeUndefined();
    expect((featureFlags as Record<string, unknown>).PROJECT_DECISIONS_FLAG).toBeUndefined();
    expect((featureFlags as Record<string, unknown>).chatChoicesEnabled).toBeUndefined();
    expect((featureFlags as Record<string, unknown>).projectDecisionsEnabled).toBeUndefined();
  });

  // The one allowed reference to each retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('retired names resolve OFF by default and do not affect web.decisions', () => {
    expect(isFeatureEnabled('web.chat_choices')).toBe(false);
    expect(isFeatureEnabled('web.project_decisions')).toBe(false);
    expect(decisionsEnabled()).toBe(true);
  });

  it('DECISIONS_FLAG is web.decisions, defaults ON, and toggles decisionsEnabled()', () => {
    expect(DECISIONS_FLAG).toBe('web.decisions');
    expect(decisionsEnabled()).toBe(true);
    setFeatureFlag(DECISIONS_FLAG, false);
    expect(decisionsEnabled()).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed unified filter query dialect flag (graduated, ptone/scion#9034)
// ---------------------------------------------------------------------------

describe('feature-flags: unified filter query dialect flag removed', () => {
  it('does not export FILTERS_QUERY_DIALECT_FLAG or filtersQueryDialectEnabled from filter-query', () => {
    // Type-level check: neither symbol is exported from shared/filter-query/index.ts.
    type HasFlag = 'FILTERS_QUERY_DIALECT_FLAG' extends keyof typeof filterQuery ? true : false;
    type HasHelper = 'filtersQueryDialectEnabled' extends keyof typeof filterQuery ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect((filterQuery as Record<string, unknown>).FILTERS_QUERY_DIALECT_FLAG).toBeUndefined();
    expect((filterQuery as Record<string, unknown>).filtersQueryDialectEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('filters.query_dialect')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed authorization decision audit v2 flag (graduated, ptone/scion#9483)
// ---------------------------------------------------------------------------

describe('feature-flags: authorization decision audit v2 flag removed', () => {
  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('hub.authorization_decision_audit_v2')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed gs:// links flag (graduated, ptone/scion#9482)
// ---------------------------------------------------------------------------

describe('feature-flags: gs:// links flag removed', () => {
  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.gcs_links')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Removed scheduled send flag (graduated, ptone/scion#9484)
// ---------------------------------------------------------------------------

describe('feature-flags: scheduled send flag removed', () => {
  it('does not export CHAT_SCHEDULED_SEND_EXPERIMENT or scheduledSendEnabled from chat-scheduled', () => {
    // Type-level check: neither symbol is exported from client/chat-scheduled.ts.
    type HasFlag = 'CHAT_SCHEDULED_SEND_EXPERIMENT' extends keyof typeof chatScheduled
      ? true
      : false;
    type HasHelper = 'scheduledSendEnabled' extends keyof typeof chatScheduled ? true : false;
    const hasFlag: HasFlag = false;
    const hasHelper: HasHelper = false;
    expect(hasFlag).toBe(false);
    expect(hasHelper).toBe(false);
    expect(
      (chatScheduled as Record<string, unknown>).CHAT_SCHEDULED_SEND_EXPERIMENT
    ).toBeUndefined();
    expect((chatScheduled as Record<string, unknown>).scheduledSendEnabled).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.chat_scheduled_send')).toBe(false);
  });
});

describe('agent badges experiment retired (ptone/scion#12252)', () => {
  it('no longer exports AGENT_BADGES_FLAG', async () => {
    const flags = await import('./feature-flags.js');
    type HasFlag = 'AGENT_BADGES_FLAG' extends keyof typeof flags ? true : false;
    const hasFlag: HasFlag = false;
    expect(hasFlag).toBe(false);
    expect((flags as Record<string, unknown>).AGENT_BADGES_FLAG).toBeUndefined();
  });

  // The one allowed reference to the retired name outside compiledRetired
  // (see the experiment-removal checklist).
  it('the retired name resolves OFF by default (not in DEFAULT_ON_FLAGS)', () => {
    expect(isFeatureEnabled('web.agent_badges')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// isFeatureEnabled: resolution order
// ---------------------------------------------------------------------------

describe('isFeatureEnabled: resolution order', () => {
  it('returns false for unknown flags', () => {
    expect(isFeatureEnabled('test.flag')).toBe(false);
  });

  it('server-injected true overrides default-off', () => {
    window.__SCION_FEATURES__ = { 'test.flag': true };
    expect(isFeatureEnabled('test.flag')).toBe(true);
  });

  it('server-injected false overrides default-on', () => {
    window.__SCION_FEATURES__ = { 'web.native_chat': false };
    expect(isFeatureEnabled('web.native_chat')).toBe(false);
  });

  it('localStorage true overrides default-off', () => {
    localStorage.setItem('scion:feature:test.flag', 'true');
    expect(isFeatureEnabled('test.flag')).toBe(true);
  });

  it('localStorage false overrides default-on', () => {
    localStorage.setItem('scion:feature:web.native_chat', 'false');
    expect(isFeatureEnabled('web.native_chat')).toBe(false);
  });

  it('server-injected takes precedence over localStorage', () => {
    window.__SCION_FEATURES__ = { 'test.flag': false };
    localStorage.setItem('scion:feature:test.flag', 'true');
    expect(isFeatureEnabled('test.flag')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// setFeatureFlag
// ---------------------------------------------------------------------------

describe('setFeatureFlag', () => {
  it('writes into window.__SCION_FEATURES__', () => {
    setFeatureFlag('test.flag', true);
    expect(window.__SCION_FEATURES__?.['test.flag']).toBe(true);
  });

  it('value set via setFeatureFlag is returned by isFeatureEnabled', () => {
    setFeatureFlag('test.flag', true);
    expect(isFeatureEnabled('test.flag')).toBe(true);
  });

  it('can disable a default-on flag', () => {
    setFeatureFlag('web.native_chat', false);
    expect(isFeatureEnabled('web.native_chat')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// setServerFlags / resetServerFlagStateForTests — precedence matrix
// (ptone/scion#2217)
// ---------------------------------------------------------------------------

describe('setServerFlags: precedence', () => {
  it('a server value beats localStorage for a registered experiment', () => {
    localStorage.setItem('scion:feature:web.fixture_flag', 'true');
    setServerFlags({ 'web.fixture_flag': false });
    expect(isFeatureEnabled('web.fixture_flag')).toBe(false);
  });

  it('localStorage applies to names the server did not send', () => {
    localStorage.setItem('scion:feature:test.flag', 'true');
    setServerFlags({ 'web.fixture_flag': false });
    expect(isFeatureEnabled('test.flag')).toBe(true);
  });

  it('values in the bag before the first setServerFlags() call beat server values ("pinned")', () => {
    window.__SCION_FEATURES__ = { 'web.fixture_flag': true };
    setServerFlags({ 'web.fixture_flag': false });
    expect(isFeatureEnabled('web.fixture_flag')).toBe(true);
  });

  it('pinning only protects keys present at the first call, not later ones', () => {
    window.__SCION_FEATURES__ = { 'a.flag': true };
    setServerFlags({ 'a.flag': false });
    expect(isFeatureEnabled('a.flag')).toBe(true);
    // A second setServerFlags call still cannot override the pinned key...
    setServerFlags({ 'a.flag': false, 'b.flag': true });
    expect(isFeatureEnabled('a.flag')).toBe(true);
    // ...but a name that wasn't pinned is applied normally.
    expect(isFeatureEnabled('b.flag')).toBe(true);
  });

  it('resetServerFlagStateForTests() clears the pin so the next call re-pins from the current bag', () => {
    window.__SCION_FEATURES__ = { 'web.fixture_flag': true };
    setServerFlags({ 'web.fixture_flag': false });
    expect(isFeatureEnabled('web.fixture_flag')).toBe(true);

    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'web.fixture_flag': false });
    expect(isFeatureEnabled('web.fixture_flag')).toBe(false);
  });

  it('a server value applies to an unregistered/dev name the same way', () => {
    setServerFlags({ 'hub.future_thing': true });
    expect(isFeatureEnabled('hub.future_thing')).toBe(true);
  });

  it('is a no-op (does not throw) when window is undefined, e.g. a non-browser context', () => {
    vi.stubGlobal('window', undefined);
    try {
      expect(() => setServerFlags({ 'test.flag': true })).not.toThrow();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('ignores a null or non-object flags argument', () => {
    // @ts-expect-error exercising a malformed runtime value
    expect(() => setServerFlags(null)).not.toThrow();
    // @ts-expect-error exercising a malformed runtime value
    expect(() => setServerFlags('not an object')).not.toThrow();
    // Without the guard, Object.entries() on a string iterates its
    // characters as numeric-index entries, polluting the bag — check the
    // bag directly, since `isFeatureEnabled` would hide that either way.
    expect(window.__SCION_FEATURES__ ?? {}).not.toHaveProperty('0');
  });

  it('ignores an array flags argument instead of writing its indices into the bag', () => {
    // typeof [] === 'object', so this needs its own Array.isArray check.
    // @ts-expect-error exercising a malformed runtime value
    setServerFlags(['web.fixture_flag']);
    expect(window.__SCION_FEATURES__ ?? {}).not.toHaveProperty('0');
  });
});

// ---------------------------------------------------------------------------
// Shadowed-override logging — one console.info per flag per page load
// ---------------------------------------------------------------------------

describe('isFeatureEnabled: shadowed-override logging', () => {
  it('logs once when a localStorage override is shadowed by a server value, not once per call', () => {
    const infoSpy = vi.spyOn(console, 'info').mockImplementation(() => {});
    localStorage.setItem('scion:feature:web.fixture_flag', 'false');
    setServerFlags({ 'web.fixture_flag': true });

    isFeatureEnabled('web.fixture_flag');
    isFeatureEnabled('web.fixture_flag');
    isFeatureEnabled('web.fixture_flag');

    expect(infoSpy).toHaveBeenCalledTimes(1);
    infoSpy.mockRestore();
  });

  it('does not log when there is no localStorage override to shadow', () => {
    const infoSpy = vi.spyOn(console, 'info').mockImplementation(() => {});
    setServerFlags({ 'web.fixture_flag': true });

    isFeatureEnabled('web.fixture_flag');

    expect(infoSpy).not.toHaveBeenCalled();
    infoSpy.mockRestore();
  });

  it('logs independently per flag name', () => {
    const infoSpy = vi.spyOn(console, 'info').mockImplementation(() => {});
    localStorage.setItem('scion:feature:web.fixture_flag', 'false');
    localStorage.setItem('scion:feature:web.native_chat', 'false');
    setServerFlags({ 'web.fixture_flag': true, 'web.native_chat': true });

    isFeatureEnabled('web.fixture_flag');
    isFeatureEnabled('web.native_chat');

    expect(infoSpy).toHaveBeenCalledTimes(2);
    infoSpy.mockRestore();
  });
});

describe('feature-flags: change event', () => {
  it('announces server flags and a set flag on the window', async () => {
    const { FEATURE_FLAGS_CHANGED_EVENT } = await import('./feature-flags.js');
    const seen = vi.fn();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, seen);
    try {
      setServerFlags({ 'test.flag': true });
      setFeatureFlag('test.flag', false);
      expect(seen).toHaveBeenCalledTimes(2);
      expect(isFeatureEnabled('test.flag')).toBe(false);
    } finally {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, seen);
    }
  });
});

describe('execSchedulesEnabled (hub.exec_schedules)', () => {
  it('defaults to true and follows server/explicit flags', async () => {
    const { EXEC_SCHEDULES_FLAG, execSchedulesEnabled } = await import('./feature-flags.js');
    expect(EXEC_SCHEDULES_FLAG).toBe('hub.exec_schedules');
    expect(execSchedulesEnabled()).toBe(true);

    setServerFlags({ 'hub.exec_schedules': false });
    expect(execSchedulesEnabled()).toBe(false);

    setFeatureFlag('hub.exec_schedules', true);
    expect(execSchedulesEnabled()).toBe(true);
  });
});

describe('k8sWorkloadIdentitySetupEnabled (hub.k8s_workload_identity_setup)', () => {
  it('defaults to false and follows server/explicit flags', async () => {
    const { K8S_WORKLOAD_IDENTITY_SETUP_FLAG, k8sWorkloadIdentitySetupEnabled } =
      await import('./feature-flags.js');
    expect(K8S_WORKLOAD_IDENTITY_SETUP_FLAG).toBe('hub.k8s_workload_identity_setup');
    expect(k8sWorkloadIdentitySetupEnabled()).toBe(false);

    setServerFlags({ 'hub.k8s_workload_identity_setup': true });
    expect(k8sWorkloadIdentitySetupEnabled()).toBe(true);

    setFeatureFlag('hub.k8s_workload_identity_setup', false);
    expect(k8sWorkloadIdentitySetupEnabled()).toBe(false);
  });
});

describe('idleSuspendEnabled (lifecycle.idle_suspend)', () => {
  it('defaults to true and follows server/explicit flags', async () => {
    const { IDLE_SUSPEND_FLAG, idleSuspendEnabled } = await import('./feature-flags.js');
    expect(IDLE_SUSPEND_FLAG).toBe('lifecycle.idle_suspend');
    expect(idleSuspendEnabled()).toBe(true);

    setServerFlags({ 'lifecycle.idle_suspend': false });
    expect(idleSuspendEnabled()).toBe(false);

    setServerFlags({ 'lifecycle.idle_suspend': true });
    expect(idleSuspendEnabled()).toBe(true);

    setFeatureFlag('lifecycle.idle_suspend', false);
    expect(idleSuspendEnabled()).toBe(false);
  });
});

describe('messagePoliciesEnabled (hub.message_policies)', () => {
  it('defaults to false and follows server/explicit flags', async () => {
    const { MESSAGE_POLICIES_FLAG, messagePoliciesEnabled } = await import('./feature-flags.js');
    expect(MESSAGE_POLICIES_FLAG).toBe('hub.message_policies');
    expect(messagePoliciesEnabled()).toBe(false);

    setServerFlags({ 'hub.message_policies': true });
    expect(messagePoliciesEnabled()).toBe(true);

    setFeatureFlag('hub.message_policies', false);
    expect(messagePoliciesEnabled()).toBe(false);
  });
});

describe('ATTACHMENT_ARTIFACTS_FLAG (ptone/scion#7407)', () => {
  it('exports ATTACHMENT_ARTIFACTS_FLAG (default ON)', async () => {
    const { ATTACHMENT_ARTIFACTS_FLAG } = await import('./feature-flags.js');
    expect(ATTACHMENT_ARTIFACTS_FLAG).toBe('hub.attachment_artifacts');
    expect(isFeatureEnabled(ATTACHMENT_ARTIFACTS_FLAG)).toBe(true);
  });
});

// ---------------------------------------------------------------------------
// Registry structure guard (ptone/scion#9774)
// ---------------------------------------------------------------------------

/** Core runtime exports that are not per-flag `*Enabled()` helpers. */
const CORE_FEATURE_FLAG_EXPORTS = new Set([
  'FEATURE_FLAGS_CHANGED_EVENT',
  'isFeatureEnabled',
  'resetServerFlagStateForTests',
  'setFeatureFlag',
  'setServerFlags',
]);

function compareCodePoint(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

/**
 * Describes the exact alphabetical insertion slot for `item` within `others`
 * (which need not be pre-sorted) so guard failures tell contributors exactly
 * where to place a new entry.
 */
function describeInsertionSlot(item: string, others: readonly string[]): string {
  const sorted = [...new Set(others)].filter((x) => x !== item).sort(compareCodePoint);
  if (sorted.length === 0) return 'at the start of the list';
  const nextIdx = sorted.findIndex((x) => compareCodePoint(item, x) < 0);
  if (nextIdx === 0) return `before \`${sorted[0]}\``;
  if (nextIdx === -1) return `after \`${sorted[sorted.length - 1]}\``;
  return `between \`${sorted[nextIdx - 1]}\` and \`${sorted[nextIdx]}\``;
}

/**
 * Validates the merge-friendly structure of `web/src/utils/feature-flags.ts`:
 * 1. `DEFAULT_ON_FLAGS` exists, has no duplicates, and is sorted alphabetically.
 * 2. Exported `*_FLAG` constants have unique names, unique string values, and
 *    are sorted alphabetically by constant name.
 * 3. Every exported `*Enabled()` helper has a unique name, calls
 *    `isFeatureEnabled(<FLAG_CONST>)` for an existing `*_FLAG` constant, and
 *    appears directly below that constant.
 */
function validateFeatureFlagsSource(rawSrc: string): string[] {
  const src = rawSrc.replace(/\r\n/g, '\n');
  const errors: string[] = [];

  // 1. DEFAULT_ON_FLAGS
  const defaultOnMatch = src.match(/DEFAULT_ON_FLAGS\s*=\s*new Set\(\[([^\]]*)\]\)/);
  if (!defaultOnMatch) {
    errors.push(
      'DEFAULT_ON_FLAGS literal not found (expected `const DEFAULT_ON_FLAGS = new Set([...])` with string literals).'
    );
  } else {
    const entries = Array.from(defaultOnMatch[1].matchAll(/'([^']+)'/g), (m) => m[1]);
    const seenDefaultOn = new Set<string>();
    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i];
      if (seenDefaultOn.has(entry)) {
        errors.push(`Duplicate DEFAULT_ON_FLAGS entry \`${entry}\`. Remove the duplicate entry.`);
      }
      seenDefaultOn.add(entry);
      if (i > 0 && compareCodePoint(entries[i - 1], entry) > 0) {
        const slot = describeInsertionSlot(entry, entries);
        errors.push(
          `DEFAULT_ON_FLAGS entry \`${entry}\` is out of alphabetical order (found after \`${entries[i - 1]}\`). ` +
            `Insert \`${entry}\` ${slot} — keeping DEFAULT_ON_FLAGS sorted avoids EOF merge/rebase conflicts between concurrent PRs.`
        );
      }
    }
  }

  // 2 & 3. Exported *_FLAG constants and *Enabled() helpers in declaration order
  type Decl =
    | { kind: 'flag'; name: string; value: string }
    | { kind: 'helper'; name: string; body: string };

  const decls: Decl[] = [];
  const declRe =
    /^export\s+(?:const\s+([A-Z0-9_]+_FLAG)\s*=\s*['"]([^'"]+)['"]\s*;|function\s+([A-Za-z0-9_]+Enabled)\s*\([^)]*\)(?:\s*:\s*boolean)?\s*\{([\s\S]*?)^\})/gm;

  for (const m of src.matchAll(declRe)) {
    if (m[1]) {
      decls.push({ kind: 'flag', name: m[1], value: m[2] });
    } else if (m[3] && !CORE_FEATURE_FLAG_EXPORTS.has(m[3])) {
      decls.push({ kind: 'helper', name: m[3], body: m[4] });
    }
  }

  const allFlagNames = decls.filter((d) => d.kind === 'flag').map((d) => d.name);
  const allFlagNameSet = new Set(allFlagNames);
  const seenFlagNames = new Set<string>();
  const seenFlagValues = new Map<string, string>();
  const seenHelperNames = new Set<string>();
  let prevFlagName: string | null = null;
  let lastFlagForHelper: string | null = null;

  for (const decl of decls) {
    if (decl.kind === 'flag') {
      if (seenFlagNames.has(decl.name)) {
        errors.push(
          `Duplicate feature flag constant \`${decl.name}\`. Remove the duplicate export.`
        );
      }
      seenFlagNames.add(decl.name);

      const existingConst = seenFlagValues.get(decl.value);
      if (existingConst && existingConst !== decl.name) {
        errors.push(
          `Duplicate feature flag value '${decl.value}' on \`${decl.name}\` (already declared on \`${existingConst}\`). Each experiment name may only be exported once.`
        );
      } else {
        seenFlagValues.set(decl.value, decl.name);
      }

      if (prevFlagName !== null && compareCodePoint(prevFlagName, decl.name) > 0) {
        const slot = describeInsertionSlot(decl.name, allFlagNames);
        errors.push(
          `Feature flag constant \`${decl.name}\` is out of alphabetical order (found after \`${prevFlagName}\`). ` +
            `Insert \`${decl.name}\` (with its \`*Enabled()\` helper directly below it, if any) ${slot} — ` +
            'keeping declarations sorted alphabetically avoids EOF rebase conflicts between concurrent PRs.'
        );
      }
      prevFlagName = decl.name;
      lastFlagForHelper = decl.name;
    } else {
      if (seenHelperNames.has(decl.name)) {
        errors.push(
          `Duplicate feature flag helper \`${decl.name}()\`. Remove the duplicate export.`
        );
      }
      seenHelperNames.add(decl.name);

      const refMatch = decl.body.match(/isFeatureEnabled\(\s*([A-Z0-9_]+_FLAG)\s*\)/);
      if (!refMatch) {
        errors.push(
          `Helper \`${decl.name}()\` does not call \`isFeatureEnabled(<FLAG_CONST>)\` with a \`*_FLAG\` constant. ` +
            'Define its `*_FLAG` constant in alphabetical order and place the helper directly below it.'
        );
        continue;
      }
      const targetFlag = refMatch[1];
      if (!allFlagNameSet.has(targetFlag)) {
        errors.push(
          `Helper \`${decl.name}()\` references missing flag constant \`${targetFlag}\`. ` +
            `Declare \`export const ${targetFlag} = '...';\` in alphabetical order directly above \`${decl.name}()\`.`
        );
        continue;
      }
      if (lastFlagForHelper !== targetFlag) {
        errors.push(
          `Helper \`${decl.name}()\` is detached from \`${targetFlag}\` (found after ${lastFlagForHelper ? `\`${lastFlagForHelper}\`` : 'no flag constant'}). ` +
            `Move \`${decl.name}()\` directly below \`${targetFlag}\` so each flag and its helper stay together as one sorted block.`
        );
      }
    }
  }

  return errors;
}

describe('feature-flags: registry structure guard (ptone/scion#9774)', () => {
  const realSource = readFileSync(resolve(__dirname, './feature-flags.ts'), 'utf8');

  it('keeps DEFAULT_ON_FLAGS, *_FLAG constants, and *Enabled() helpers sorted and consistent', () => {
    expect(validateFeatureFlagsSource(realSource)).toEqual([]);
  });

  const validFixture = [
    'const DEFAULT_ON_FLAGS = new Set([',
    "  'hub.alpha',",
    "  'web.beta',",
    ']);',
    '',
    "export const ALPHA_FLAG = 'hub.alpha';",
    '',
    'export function alphaEnabled(): boolean {',
    '  return isFeatureEnabled(ALPHA_FLAG);',
    '}',
    '',
    "export const BETA_FLAG = 'web.beta';",
    '',
    "export const GAMMA_FLAG = 'web.gamma';",
    '',
    'export function gammaEnabled(): boolean {',
    '  return isFeatureEnabled(GAMMA_FLAG);',
    '}',
  ].join('\n');

  it('accepts a valid sorted fixture', () => {
    expect(validateFeatureFlagsSource(validFixture)).toEqual([]);
  });

  it('fails with exact insertion guidance when DEFAULT_ON_FLAGS is unsorted', () => {
    const broken = validFixture.replace(
      "  'hub.alpha',\n  'web.beta',",
      "  'web.beta',\n  'hub.alpha',"
    );
    const errs = validateFeatureFlagsSource(broken);
    expect(errs).toHaveLength(1);
    expect(errs[0]).toContain('DEFAULT_ON_FLAGS entry `hub.alpha` is out of alphabetical order');
    expect(errs[0]).toContain('before `web.beta`');
    expect(errs[0]).toContain('avoids EOF merge/rebase conflicts');
  });

  it('fails when DEFAULT_ON_FLAGS contains a duplicate entry', () => {
    const broken = validFixture.replace("  'web.beta',", "  'hub.alpha',\n  'web.beta',");
    const errs = validateFeatureFlagsSource(broken);
    expect(errs.some((e) => e.includes('Duplicate DEFAULT_ON_FLAGS entry `hub.alpha`'))).toBe(true);
  });

  it('fails with exact insertion guidance when a *_FLAG constant is appended out of order', () => {
    const broken = `${validFixture}\n\nexport const DELTA_FLAG = 'web.delta';\n`;
    const errs = validateFeatureFlagsSource(broken);
    expect(errs).toHaveLength(1);
    expect(errs[0]).toContain('Feature flag constant `DELTA_FLAG` is out of alphabetical order');
    expect(errs[0]).toContain('between `BETA_FLAG` and `GAMMA_FLAG`');
    expect(errs[0]).toContain('avoids EOF rebase conflicts');
  });

  it('fails on duplicate *_FLAG constant names', () => {
    const broken = validFixture.replace(
      "export const BETA_FLAG = 'web.beta';",
      "export const ALPHA_FLAG = 'web.alpha_dup';"
    );
    const errs = validateFeatureFlagsSource(broken);
    expect(errs.some((e) => e.includes('Duplicate feature flag constant `ALPHA_FLAG`'))).toBe(true);
  });

  it('fails on duplicate flag string values across different constants', () => {
    const broken = validFixture.replace(
      "export const BETA_FLAG = 'web.beta';",
      "export const BETA_FLAG = 'hub.alpha';"
    );
    const errs = validateFeatureFlagsSource(broken);
    expect(
      errs.some(
        (e) =>
          e.includes("Duplicate feature flag value 'hub.alpha'") &&
          e.includes('`BETA_FLAG`') &&
          e.includes('`ALPHA_FLAG`')
      )
    ).toBe(true);
  });

  it('fails when a *Enabled() helper is detached from its *_FLAG constant', () => {
    const broken = validFixture
      .replace(
        '\nexport function alphaEnabled(): boolean {\n  return isFeatureEnabled(ALPHA_FLAG);\n}\n',
        '\n'
      )
      .concat(
        '\n\nexport function alphaEnabled(): boolean {\n  return isFeatureEnabled(ALPHA_FLAG);\n}\n'
      );
    const errs = validateFeatureFlagsSource(broken);
    expect(errs).toHaveLength(1);
    expect(errs[0]).toContain('Helper `alphaEnabled()` is detached from `ALPHA_FLAG`');
    expect(errs[0]).toContain('Move `alphaEnabled()` directly below `ALPHA_FLAG`');
  });

  it('fails when a *Enabled() helper references a missing *_FLAG constant', () => {
    const broken = `${validFixture}\n\nexport function orphanEnabled(): boolean {\n  return isFeatureEnabled(ORPHAN_FLAG);\n}\n`;
    const errs = validateFeatureFlagsSource(broken);
    expect(errs).toHaveLength(1);
    expect(errs[0]).toContain(
      'Helper `orphanEnabled()` references missing flag constant `ORPHAN_FLAG`'
    );
  });

  it('fails when a *Enabled() helper omits a *_FLAG constant reference', () => {
    const broken = `${validFixture}\n\nexport function literalEnabled(): boolean {\n  return isFeatureEnabled('web.literal');\n}\n`;
    const errs = validateFeatureFlagsSource(broken);
    expect(errs).toHaveLength(1);
    expect(errs[0]).toContain(
      'Helper `literalEnabled()` does not call `isFeatureEnabled(<FLAG_CONST>)`'
    );
  });
});

describe('jiraTriggersEnabled()', () => {
  it('requires hub.triggers, hub.jira_integration, and hub.jira_triggers all to be enabled', () => {
    window.__SCION_FEATURES__ = {
      [TRIGGERS_FLAG]: true,
      [JIRA_INTEGRATION_FLAG]: true,
      [JIRA_TRIGGERS_FLAG]: true,
    };
    expect(jiraTriggersEnabled()).toBe(true);

    window.__SCION_FEATURES__ = {
      [TRIGGERS_FLAG]: false,
      [JIRA_INTEGRATION_FLAG]: true,
      [JIRA_TRIGGERS_FLAG]: true,
    };
    expect(jiraTriggersEnabled()).toBe(false);

    window.__SCION_FEATURES__ = {
      [TRIGGERS_FLAG]: true,
      [JIRA_INTEGRATION_FLAG]: false,
      [JIRA_TRIGGERS_FLAG]: true,
    };
    expect(jiraTriggersEnabled()).toBe(false);

    window.__SCION_FEATURES__ = {
      [TRIGGERS_FLAG]: true,
      [JIRA_INTEGRATION_FLAG]: true,
      [JIRA_TRIGGERS_FLAG]: false,
    };
    expect(jiraTriggersEnabled()).toBe(false);
  });
});
