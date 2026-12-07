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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  CHAT_TRIGGERS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../../utils/feature-flags.js';
import {
  clearSourceExtensionsForTests,
  getFormAuthoring,
  getRegisteredSourceCards,
  getRegisteredSourceEntryPoints,
  getRegisteredSourceKinds,
  getSourceKind,
} from '../source-extensions.js';
import '../trigger-list.js';
import type { ScionTriggerList } from '../trigger-list.js';
import chatFieldPalette from './field-palette.json';
import { CHAT_PRESET_IDS, CHAT_SOURCE_KIND, registerChatExtensions } from './register.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('chat trigger source registration (R4-3)', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    registerChatExtensions();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    clearSourceExtensionsForTests();
  });

  it('is hidden when hub.chat_triggers is off', () => {
    setServerFlags({ [CHAT_TRIGGERS_FLAG]: false });
    expect(getSourceKind(CHAT_SOURCE_KIND)).toBeUndefined();
    expect(getRegisteredSourceKinds().find((k) => k.kind === CHAT_SOURCE_KIND)).toBeUndefined();
  });

  it('registers the chat source kind with label Chat, sourceIdMode none, presetIds, form authoring, and generated fieldPalette when hub.chat_triggers is on', () => {
    setServerFlags({ [CHAT_TRIGGERS_FLAG]: true });

    const kind = getSourceKind(CHAT_SOURCE_KIND);
    expect(kind).toBeDefined();
    expect(kind?.label).toBe('Chat');
    expect(kind?.sourceIdMode).toBe('none');
    expect(kind?.defaultTypes).toEqual(['chat.message.text']);
    expect(kind?.presetIds).toEqual(CHAT_PRESET_IDS);
    expect(kind?.fieldPalette).toEqual(chatFieldPalette);
    expect(kind?.createRedirect).toBeUndefined();
    expect(kind?.manage).toBeUndefined();

    // Form authoring preset pane is registered for chat.
    const formAuth = getFormAuthoring(CHAT_SOURCE_KIND);
    expect(formAuth).toBeDefined();
    expect(formAuth?.label).toBe('Preset');

    // No card or entry points registered for chat.
    expect(getRegisteredSourceCards()).toEqual([]);
    expect(getRegisteredSourceEntryPoints()).toEqual([]);
  });

  it('renders generated typed facts help in scion-trigger-list for chat source and inserts paths on click', async () => {
    setServerFlags({ [CHAT_TRIGGERS_FLAG]: true });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      if (url.includes('/trigger-presets')) {
        return Promise.resolve(jsonResponse([]));
      }
      return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
    });

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-chat';
    el.pendingCreateSource = CHAT_SOURCE_KIND;
    document.body.appendChild(el);
    await el.updateComplete;

    // Authoring mode toggle renders with Preset pane registered for chat.
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-authoring-mode]')).not.toBeNull();
    });

    // Switch to CEL mode so the typed facts field palette renders alongside the where editor.
    const internal = el as unknown as {
      formAuthoringPane: string;
      formRules: Array<{ dialect: string; expr: string }>;
      formTypes: string[];
    };
    internal.formAuthoringPane = 'cel';
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-field-palette]')).not.toBeNull();
    });

    const palette = el.shadowRoot?.querySelector('[data-field-palette]');
    expect(palette).not.toBeNull();
    expect(palette?.querySelector('[data-field-palette-group="event-types"]')).not.toBeNull();
    expect(palette?.querySelector('[data-field-palette-group="facts"]')).not.toBeNull();

    // Verify representative event.actor, event.target, and event.message.* chips exist.
    const actorChip = palette?.querySelector(
      '[data-palette-field-path="event.actor.kind"]'
    ) as HTMLButtonElement | null;
    const targetChip = palette?.querySelector(
      '[data-palette-field-path="event.target.id"]'
    ) as HTMLButtonElement | null;
    const msgChip = palette?.querySelector(
      '[data-palette-field-path="event.message.kind"]'
    ) as HTMLButtonElement | null;
    expect(actorChip).not.toBeNull();
    expect(targetChip).not.toBeNull();
    expect(msgChip).not.toBeNull();

    // Clicking a fact chip inserts the path into the CEL match rule.
    msgChip?.click();
    await el.updateComplete;
    expect(internal.formRules).toEqual([{ dialect: 'cel', expr: 'event.message.kind' }]);

    el.remove();
  });
});
