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
  CURRENT_USER_UPDATED_EVENT,
  onCurrentUserUpdated,
  publishCurrentUserUpdated,
  resetCurrentUserChannelForTests,
  type CurrentUserUpdate,
} from './current-user.js';

describe('current-user propagation', () => {
  beforeEach(() => {
    resetCurrentUserChannelForTests();
    window.__SCION_DATA__ = {
      user: { id: 'u-1', name: 'Old Name', email: 'alice@example.com' },
    };
  });

  afterEach(() => {
    resetCurrentUserChannelForTests();
    delete window.__SCION_DATA__;
    vi.unstubAllGlobals();
  });

  it('mutates window.__SCION_DATA__.user.name and notifies subscribers', () => {
    const received: CurrentUserUpdate[] = [];
    const unsub = onCurrentUserUpdated((u) => received.push(u));
    const windowListener = vi.fn();
    window.addEventListener(CURRENT_USER_UPDATED_EVENT, windowListener);

    try {
      publishCurrentUserUpdated({ id: 'u-1', displayName: 'Alice Smith' });

      expect(window.__SCION_DATA__?.user?.name).toBe('Alice Smith');
      expect(received).toEqual([{ id: 'u-1', displayName: 'Alice Smith' }]);
      expect(windowListener).toHaveBeenCalledTimes(1);
    } finally {
      unsub();
      window.removeEventListener(CURRENT_USER_UPDATED_EVENT, windowListener);
    }
  });

  it('stops notifying after unsubscribe', () => {
    const cb = vi.fn();
    const unsub = onCurrentUserUpdated(cb);
    unsub();

    publishCurrentUserUpdated({ id: 'u-1', displayName: 'After Unsub' });
    expect(cb).not.toHaveBeenCalled();
  });

  it('does not overwrite __SCION_DATA__.user.name when IDs do not match', () => {
    publishCurrentUserUpdated({ id: 'u-other', displayName: 'Other User' });
    expect(window.__SCION_DATA__?.user?.name).toBe('Old Name');
  });

  it('posts to and receives from BroadcastChannel("scion:user")', () => {
    const channels: MockBroadcastChannel[] = [];

    class MockBroadcastChannel {
      readonly name: string;
      private listeners: Array<(e: MessageEvent) => void> = [];
      posted: unknown[] = [];

      constructor(name: string) {
        this.name = name;
        channels.push(this);
      }

      addEventListener(type: string, fn: (e: MessageEvent) => void): void {
        if (type === 'message') this.listeners.push(fn);
      }

      postMessage(data: unknown): void {
        this.posted.push(data);
      }

      emitFromOtherTab(data: unknown): void {
        for (const fn of this.listeners) {
          fn({ data } as MessageEvent);
        }
      }

      close(): void {
        this.listeners = [];
      }
    }

    vi.stubGlobal('BroadcastChannel', MockBroadcastChannel);

    const received: CurrentUserUpdate[] = [];
    const unsub = onCurrentUserUpdated((u) => received.push(u));

    try {
      publishCurrentUserUpdated({ id: 'u-1', displayName: 'Tab One Name' });
      expect(channels).toHaveLength(1);
      expect(channels[0].name).toBe('scion:user');
      expect(channels[0].posted).toEqual([
        { type: 'user-updated', id: 'u-1', displayName: 'Tab One Name' },
      ]);

      channels[0].emitFromOtherTab({
        type: 'user-updated',
        id: 'u-1',
        displayName: 'Tab Two Name',
      });
      expect(window.__SCION_DATA__?.user?.name).toBe('Tab Two Name');
      expect(received).toEqual([
        { id: 'u-1', displayName: 'Tab One Name' },
        { id: 'u-1', displayName: 'Tab Two Name' },
      ]);
    } finally {
      unsub();
    }
  });
});
