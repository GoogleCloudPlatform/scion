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
 * Tests for the split alert preferences: chat messages and agent events.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';

import {
  canShowPushNotification,
  enablePushWithPermission,
  isIOSPlatform,
  isPushOptedIn,
  LEGACY_PUSH_STORAGE_KEY,
  migrateLegacyPushPreference,
  needsHomeScreenForNotifications,
  PUSH_PREFERENCE_EVENT,
  PUSH_STORAGE_KEYS,
  setPushOptIn,
} from './push-preference.js';

class FakeNotification {
  static permission: NotificationPermission = 'granted';
  static requestPermission = vi.fn(() => Promise.resolve(FakeNotification.permission));
}

beforeEach(() => {
  localStorage.clear();
  FakeNotification.permission = 'granted';
  FakeNotification.requestPermission.mockClear();
  (window as unknown as { Notification: unknown }).Notification = FakeNotification;
});

afterEach(() => {
  localStorage.clear();
});

describe('legacy migration', () => {
  it('copies an old opt-in into both categories and drops the old key', () => {
    localStorage.setItem(LEGACY_PUSH_STORAGE_KEY, 'true');
    expect(isPushOptedIn('chat')).toBe(true);
    expect(isPushOptedIn('agent')).toBe(true);
    expect(localStorage.getItem(LEGACY_PUSH_STORAGE_KEY)).toBeNull();
  });

  it('copies an old opt-out too', () => {
    localStorage.setItem(LEGACY_PUSH_STORAGE_KEY, 'false');
    migrateLegacyPushPreference();
    expect(localStorage.getItem(PUSH_STORAGE_KEYS.chat)).toBe('false');
    expect(localStorage.getItem(PUSH_STORAGE_KEYS.agent)).toBe('false');
  });

  it('never overwrites a value a category already has', () => {
    localStorage.setItem(PUSH_STORAGE_KEYS.chat, 'false');
    localStorage.setItem(LEGACY_PUSH_STORAGE_KEY, 'true');
    migrateLegacyPushPreference();
    expect(isPushOptedIn('chat')).toBe(false);
    expect(isPushOptedIn('agent')).toBe(true);
  });

  it('is a no-op without the old key', () => {
    migrateLegacyPushPreference();
    expect(localStorage.length).toBe(0);
    expect(isPushOptedIn('chat')).toBe(false);
  });
});

describe('per-category opt-in', () => {
  it('stores each category on its own', () => {
    setPushOptIn('chat', true);
    expect(isPushOptedIn('chat')).toBe(true);
    expect(isPushOptedIn('agent')).toBe(false);
    setPushOptIn('agent', true);
    setPushOptIn('chat', false);
    expect(isPushOptedIn('chat')).toBe(false);
    expect(isPushOptedIn('agent')).toBe(true);
  });

  it('announces the category that changed', () => {
    const seen: unknown[] = [];
    const listener = (e: Event): void => {
      seen.push((e as CustomEvent).detail);
    };
    window.addEventListener(PUSH_PREFERENCE_EVENT, listener);
    try {
      setPushOptIn('agent', true);
    } finally {
      window.removeEventListener(PUSH_PREFERENCE_EVENT, listener);
    }
    expect(seen).toEqual([{ category: 'agent', enabled: true }]);
  });

  it('needs browser permission as well as the opt-in', () => {
    setPushOptIn('chat', true);
    expect(canShowPushNotification('chat')).toBe(true);
    FakeNotification.permission = 'denied';
    expect(canShowPushNotification('chat')).toBe(false);
  });

  it('enables only the requested category after permission is granted', async () => {
    FakeNotification.permission = 'default';
    FakeNotification.requestPermission.mockImplementation(() => {
      FakeNotification.permission = 'granted';
      return Promise.resolve<NotificationPermission>('granted');
    });
    expect(await enablePushWithPermission('chat')).toBe('granted');
    expect(isPushOptedIn('chat')).toBe(true);
    expect(isPushOptedIn('agent')).toBe(false);
  });

  it('stores an opt-out when permission is refused', async () => {
    FakeNotification.permission = 'denied';
    expect(await enablePushWithPermission('agent')).toBe('denied');
    expect(isPushOptedIn('agent')).toBe(false);
  });
});

describe('isIOSPlatform', () => {
  function fakeNav(props: {
    platform?: string;
    userAgent?: string;
    maxTouchPoints?: number;
    standalone?: boolean;
  }): Navigator {
    const nav: Record<string, unknown> = {
      platform: props.platform ?? '',
      userAgent: props.userAgent ?? '',
      maxTouchPoints: props.maxTouchPoints ?? 0,
    };
    if (props.standalone !== undefined) {
      nav.standalone = props.standalone;
    }
    return nav as unknown as Navigator;
  }

  it('detects iOS Safari via boolean navigator.standalone capability', () => {
    expect(isIOSPlatform(fakeNav({ platform: '', userAgent: '', standalone: false }))).toBe(true);
    expect(isIOSPlatform(fakeNav({ platform: '', userAgent: '', standalone: true }))).toBe(true);
  });

  it('detects Chrome and other WKWebView browsers on iOS where navigator.standalone is absent', () => {
    expect(
      isIOSPlatform(
        fakeNav({
          platform: 'iPhone',
          userAgent:
            'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/123.0.0.0 Mobile/15E148 Safari/604.1',
          maxTouchPoints: 5,
        })
      )
    ).toBe(true);
  });

  it('detects iPadOS reporting a desktop macOS user agent via Mac platform + maxTouchPoints > 1', () => {
    expect(
      isIOSPlatform(
        fakeNav({
          platform: 'MacIntel',
          userAgent:
            'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15',
          maxTouchPoints: 5,
        })
      )
    ).toBe(true);
  });

  it('returns false for desktop macOS, Linux, and Windows (including touch laptops)', () => {
    expect(
      isIOSPlatform(
        fakeNav({
          platform: 'MacIntel',
          userAgent:
            'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15',
          maxTouchPoints: 0,
        })
      )
    ).toBe(false);
    expect(
      isIOSPlatform(
        fakeNav({
          platform: 'Win32',
          userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36',
          maxTouchPoints: 10,
        })
      )
    ).toBe(false);
    expect(
      isIOSPlatform(
        fakeNav({
          platform: 'Linux x86_64',
          userAgent: 'Mozilla/5.0 (X11; Linux x86_64) Gecko/20100101 Firefox/120.0',
          maxTouchPoints: 5,
        })
      )
    ).toBe(false);
  });

  it('returns false without throwing when navigator is unavailable, without falling back to global navigator', () => {
    const originalPlatform = Object.getOwnPropertyDescriptor(window.navigator, 'platform');
    Object.defineProperty(window.navigator, 'platform', {
      value: 'iPhone',
      configurable: true,
    });
    try {
      expect(isIOSPlatform(undefined)).toBe(false);
    } finally {
      if (originalPlatform) {
        Object.defineProperty(window.navigator, 'platform', originalPlatform);
      }
    }
  });
});

describe('needsHomeScreenForNotifications', () => {
  function fakeWindow(opts: {
    hasNotification?: boolean;
    displayModeStandalone?: boolean;
    standalone?: boolean;
    platform?: string;
    userAgent?: string;
    maxTouchPoints?: number;
  }): Window {
    const nav: Record<string, unknown> = {
      platform: opts.platform ?? '',
      userAgent: opts.userAgent ?? '',
      maxTouchPoints: opts.maxTouchPoints ?? 0,
    };
    if (opts.standalone !== undefined) {
      nav.standalone = opts.standalone;
    }
    const win: Record<string, unknown> = {
      navigator: nav,
      matchMedia: (query: string) => ({
        matches: query === '(display-mode: standalone)' && opts.displayModeStandalone === true,
      }),
    };
    if (opts.hasNotification) {
      win.Notification = FakeNotification;
    }
    return win as unknown as Window;
  }

  it('is true for iOS Safari in a regular browser tab', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          standalone: false,
          platform: 'iPhone',
          maxTouchPoints: 5,
        })
      )
    ).toBe(true);
  });

  it('is true for Chrome on iOS in a regular tab without navigator.standalone', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          platform: 'iPhone',
          userAgent:
            'Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 CriOS/123.0.0.0 Mobile/15E148 Safari/604.1',
          maxTouchPoints: 5,
        })
      )
    ).toBe(true);
  });

  it('is true for iPadOS desktop-UA in a regular tab', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          platform: 'MacIntel',
          userAgent:
            'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15',
          maxTouchPoints: 5,
        })
      )
    ).toBe(true);
  });

  it('is false when Notification is supported (including iOS 16.4+ standalone)', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: true,
          standalone: true,
          displayModeStandalone: true,
          platform: 'iPhone',
          maxTouchPoints: 5,
        })
      )
    ).toBe(false);
  });

  it('is false when already running in standalone mode even if Notification is absent', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          standalone: true,
          platform: 'iPhone',
          maxTouchPoints: 5,
        })
      )
    ).toBe(false);
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          displayModeStandalone: true,
          platform: 'iPhone',
          maxTouchPoints: 5,
        })
      )
    ).toBe(false);
  });

  it('is false for unsupported desktop browsers', () => {
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          platform: 'Linux x86_64',
          userAgent: 'Mozilla/5.0 (X11; Linux x86_64) Gecko/20100101 Firefox/120.0',
          maxTouchPoints: 0,
        })
      )
    ).toBe(false);
    expect(
      needsHomeScreenForNotifications(
        fakeWindow({
          hasNotification: false,
          platform: 'MacIntel',
          userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15',
          maxTouchPoints: 0,
        })
      )
    ).toBe(false);
  });
});
