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
  ACCOUNT_TEARDOWN_EVENT,
  PRESENCE_CLIENT_HEADER,
  performLogout,
  setActivePresenceClientId,
  type AccountTeardownDetail,
} from './auth.js';

describe('utils/auth performLogout', () => {
  beforeEach(() => {
    setActivePresenceClientId(null);
    localStorage.clear();
    sessionStorage.clear();
  });

  afterEach(() => {
    setActivePresenceClientId(null);
    localStorage.clear();
    sessionStorage.clear();
    vi.restoreAllMocks();
  });

  it('attaches X-Scion-Presence-Client from active presence clientId even if teardown clears it synchronously', () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response('{}', { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);

    setActivePresenceClientId('browser-active-123');

    const teardownReasons: string[] = [];
    const onTeardown = (e: Event): void => {
      teardownReasons.push((e as CustomEvent<AccountTeardownDetail>).detail.reason);
      // Simulate PresenceController clearing active clientId synchronously on teardown.
      setActivePresenceClientId(null);
    };
    window.addEventListener(ACCOUNT_TEARDOWN_EVENT, onTeardown);

    try {
      performLogout();
      expect(teardownReasons).toEqual(['logout']);
      expect(fetchMock).toHaveBeenCalledWith(
        '/auth/logout',
        expect.objectContaining({
          method: 'POST',
          credentials: 'include',
          headers: { [PRESENCE_CLIENT_HEADER]: 'browser-active-123' },
        })
      );
    } finally {
      window.removeEventListener(ACCOUNT_TEARDOWN_EVENT, onTeardown);
    }
  });

  it('falls back to stored scion:sse:browser-id when no active controller registered a clientId', () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response('{}', { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);

    localStorage.setItem('scion:sse:browser-id', 'stored-browser-uuid-42');

    performLogout();
    expect(fetchMock).toHaveBeenCalledWith(
      '/auth/logout',
      expect.objectContaining({
        method: 'POST',
        credentials: 'include',
        headers: { [PRESENCE_CLIENT_HEADER]: 'stored-browser-uuid-42' },
      })
    );
  });

  it('omits X-Scion-Presence-Client when no valid presence clientId exists', () => {
    const fetchMock = vi.fn(() => Promise.resolve(new Response('{}', { status: 200 })));
    vi.stubGlobal('fetch', fetchMock);

    // Invalid token containing spaces must not be sent.
    localStorage.setItem('scion:sse:browser-id', 'invalid client id!');

    performLogout();
    expect(fetchMock).toHaveBeenCalledWith('/auth/logout', {
      method: 'POST',
      credentials: 'include',
    });
  });
});
