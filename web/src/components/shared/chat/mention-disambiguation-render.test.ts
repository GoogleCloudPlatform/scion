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

import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import {
  publishCurrentUserUpdated,
  resetCurrentUserChannelForTests,
} from '../../../client/current-user.js';
import type { ScionChatMessage } from './chat-message.js';
import type { ScionChatThread } from './chat-thread.js';
import type { ScionPageChat } from '../../pages/chat.js';

describe('chat-message prose mention gating for ambiguous and stale handles', () => {
  beforeAll(async () => {
    await import('./chat-message.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders ambiguous and stale slugs as plain text while keeping unique slugs and @email as .mention spans', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.members = [
      { id: 'u1', name: 'Alex Kim', email: 'alex.kim1@example.com', kind: 'user' },
      { id: 'u2', name: 'Alex Kim', email: 'alex.kim2@example.com', kind: 'user' },
      { id: 'u3', name: 'Grace Hopper', email: 'grace@example.com', kind: 'user' },
    ];
    el.body = 'Hi @alex-kim, @grace-old, @grace-hopper, and @alex.kim1@example.com';
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(() => {
      const md = el.shadowRoot?.querySelector('.md-content');
      expect(md).not.toBeNull();
      const mentions = [...(md?.querySelectorAll('.mention') ?? [])].map((n) =>
        n.textContent?.trim()
      );
      expect(mentions).toEqual(['@grace-hopper', '@alex.kim1@example.com']);
      expect(md?.textContent).toContain('@alex-kim');
      expect(md?.textContent).toContain('@grace-old');
    });
  });
});

describe('chat-thread recomputes knownUsersByEmail when agentMembers changes', () => {
  beforeAll(async () => {
    await import('./chat-thread.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('updates _knownUsersByEmail when agentMembers introduces a slug collision without changing members', async () => {
    const thread = document.createElement('scion-chat-thread') as ScionChatThread;
    thread.members = [
      { id: 'u1', name: 'Builder', email: 'builder.human@example.com', kind: 'user' },
    ];
    document.body.appendChild(thread);
    await thread.updateComplete;

    const beforeMap = (thread as unknown as { _knownUsersByEmail: ReadonlyMap<string, string> })
      ._knownUsersByEmail;
    expect(beforeMap.get('builder.human@example.com')).toBe('builder');

    // Update only agentMembers (same members reference): human slug now collides with agent.
    thread.agentMembers = [{ id: 'a1', slug: 'builder', displayName: 'Builder' }];
    await thread.updateComplete;

    const afterMap = (thread as unknown as { _knownUsersByEmail: ReadonlyMap<string, string> })
      ._knownUsersByEmail;
    expect(afterMap.get('builder.human@example.com')).toBe('builder.human@example.com');
  });
});

describe('chat page live current-user updates patch v2Members', () => {
  beforeAll(async () => {
    await import('../../pages/chat.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    resetCurrentUserChannelForTests();
  });

  it('patches v2Members with a new array reference on publishCurrentUserUpdated', async () => {
    vi.stubGlobal(
      'EventSource',
      class {
        addEventListener(): void {}
        removeEventListener(): void {}
        close(): void {}
      }
    );
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({}), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      )
    );
    const page = document.createElement('scion-page-chat') as ScionPageChat;
    document.body.appendChild(page);
    await page.updateComplete;

    const internals = page as unknown as {
      v2Members: Array<{ id: string; name: string; email: string; kind: 'user' | 'agent' }>;
      v2HumanMembers: Array<{ id: string; displayName: string; email: string }>;
    };
    const initialMembers = [
      { id: 'u-self', name: 'Alice Old', email: 'alice@example.com', kind: 'user' as const },
      { id: 'a-1', name: 'Builder', email: '', kind: 'agent' as const },
    ];
    internals.v2Members = initialMembers;
    internals.v2HumanMembers = [
      { id: 'u-self', displayName: 'Alice Old', email: 'alice@example.com' },
    ];

    publishCurrentUserUpdated({ id: 'u-self', displayName: 'Alice Renamed' });
    await page.updateComplete;

    expect(internals.v2Members).not.toBe(initialMembers);
    expect(internals.v2Members[0].name).toBe('Alice Renamed');
    expect(internals.v2Members[1].name).toBe('Builder');
    expect(internals.v2HumanMembers[0].displayName).toBe('Alice Renamed');
  });
});
