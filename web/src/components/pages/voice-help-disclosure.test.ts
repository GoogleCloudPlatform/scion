// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import { afterEach, describe, expect, it, vi } from 'vitest';
import type { SessionHelpPayload } from '../../client/voice-protocol.js';
import type { VoiceControllerState } from '../../client/voice-controller.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

function patchVoiceState(el: ScionPageVoice, overrides: Partial<VoiceControllerState>): void {
  const holder = el as unknown as { voiceState: VoiceControllerState };
  holder.voiceState = {
    ...holder.voiceState,
    ...overrides,
  };
}

describe('/voice "What can I ask?" disclosure', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('shows disconnected guidance with zero HTTP lookups or connect calls', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    document.body.appendChild(el);
    await el.updateComplete;

    patchVoiceState(el, { connectionState: 'disconnected' });
    await el.updateComplete;

    const details = el.shadowRoot?.querySelector<HTMLDetailsElement>('[data-voice-help]');
    expect(details).toBeTruthy();
    const toggle = details?.querySelector('[data-voice-help-toggle]');
    expect(toggle?.textContent?.trim()).toBe('What can I ask?');

    const fetchesBeforeOpen = fetchSpy.mock.calls.length;
    if (details) details.open = true;
    await el.updateComplete;

    const note = el.shadowRoot?.querySelector('[data-voice-help-state="disconnected"]');
    expect(note?.textContent?.trim()).toBe('Connect to see what’s available.');
    expect(fetchSpy.mock.calls.length).toBe(fetchesBeforeOpen);
  });

  it('shows unsupported-Hub message when connected without help_catalog_v1 and keeps mic off', async () => {
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    document.body.appendChild(el);
    await el.updateComplete;

    patchVoiceState(el, {
      connectionState: 'connected',
      micState: 'mic_off',
      helpCatalogGranted: false,
      sessionHelp: null,
    });
    await el.updateComplete;

    const note = el.shadowRoot?.querySelector('[data-voice-help-state="unsupported_hub"]');
    expect(note?.textContent?.trim()).toBe('This Hub doesn’t provide a list of voice commands.');
  });

  it('renders text-only items and boundary when help_catalog_v1 is granted, with zero clickable actions', async () => {
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    document.body.appendChild(el);
    await el.updateComplete;

    const help: SessionHelpPayload = {
      revision: 1,
      status: 'ready',
      items: [
        {
          task_id: 'inbox_summary',
          label: 'Check your Scion Inbox',
          example_ask: 'What needs my attention?',
        },
        {
          task_id: 'contact_agent',
          label: 'Send a message to an agent',
          example_ask: 'Ask the designer for a status update.',
        },
      ],
      boundary: 'I can’t approve a decision for you.',
    };
    patchVoiceState(el, {
      connectionState: 'connected',
      helpCatalogGranted: true,
      sessionHelp: help,
    });
    await el.updateComplete;

    const list = el.shadowRoot?.querySelector('[data-voice-help-list]');
    expect(list).toBeTruthy();
    expect(list?.querySelectorAll('li')).toHaveLength(2);
    // Examples must be text-only (no clickable auto-execute buttons or links).
    expect(list?.querySelectorAll('button, a, sl-button')).toHaveLength(0);
    expect(list?.textContent).toContain('Check your Scion Inbox');
    expect(list?.textContent).toContain('What needs my attention?');

    const boundary = el.shadowRoot?.querySelector('[data-voice-help-boundary]');
    expect(boundary?.textContent?.trim()).toBe('I can’t approve a decision for you.');
  });
});
