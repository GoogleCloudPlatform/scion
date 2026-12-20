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
 * SCHEDULE_BLOCKED rows: a scheduled dispatch blocked by an agent row in
 * phase error (ptone/scion#3701). The row carries the errored agent's id, so
 * the tray links to it, and it pops a browser notification like any other
 * non-chat status.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render } from 'lit';

import { apiFetch } from '../../client/api.js';
import { PUSH_STORAGE_KEYS } from '../../client/push-preference.js';
import { stateManager } from '../../client/state.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

vi.mock('../../client/api.js', () => ({
  apiFetch: vi.fn(() => Promise.resolve(new Response('[]', { status: 200 }))),
}));

let popups: Array<{ title: string; options: NotificationOptions }> = [];

class FakeNotification {
  static permission: NotificationPermission = 'granted';
  constructor(title: string, options: NotificationOptions = {}) {
    popups.push({ title, options });
  }
}

const blocked = {
  id: 'notif-blocked',
  status: 'SCHEDULE_BLOCKED',
  message:
    'Schedule "nightly" is blocked: agent "worker-1" is in phase error. Delete the agent to resume this schedule.',
  agentId: 'agent-errored',
  createdAt: new Date().toISOString(),
};

describe('notification tray: SCHEDULE_BLOCKED', () => {
  let SCHEDULE_BLOCKED_STATUS = '';

  beforeAll(async () => {
    ({ SCHEDULE_BLOCKED_STATUS } = await import('./notification-tray.js'));
  });

  beforeEach(() => {
    popups = [];
    (window as unknown as { Notification: unknown }).Notification = FakeNotification;
    localStorage.setItem(PUSH_STORAGE_KEYS.agent, 'true');
  });

  afterEach(() => {
    localStorage.clear();
  });

  it('matches the hub status', () => {
    expect(SCHEDULE_BLOCKED_STATUS).toBe('SCHEDULE_BLOCKED');
  });

  it('renders the message, a danger calendar icon and a link to the errored agent', () => {
    const host = document.createElement('div');
    const tray: any = document.createElement('scion-notification-tray');

    render(tray.renderItem(blocked), host);

    expect(host.textContent).toContain('Delete the agent to resume this schedule.');
    const icon = host.querySelector('.notif-icon');
    expect(icon?.classList.contains('status-danger')).toBe(true);
    expect(icon?.querySelector('sl-icon')?.getAttribute('name')).toBe('calendar-x');
    const links = host.querySelectorAll('a[href^="/agents/"]');
    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('/agents/agent-errored');
  });

  it('fires a browser notification titled for the schedule', () => {
    const tray: any = document.createElement('scion-notification-tray');
    tray.dispatchBrowserNotification(blocked);
    expect(popups.map((p) => p.title)).toEqual(['Schedule Blocked']);
    expect(popups[0].options.body).toBe(blocked.message);
  });

  it('fetches and pops when the user notification subject reports a block', async () => {
    const tray: any = document.createElement('scion-notification-tray');
    tray.user = { id: 'me', email: 'me@example.com', name: 'me' };
    document.body.appendChild(tray);
    try {
      const settle = async (): Promise<void> => {
        for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0));
      };
      await settle();

      vi.mocked(apiFetch).mockClear();
      vi.mocked(apiFetch).mockImplementation(() =>
        Promise.resolve(new Response(JSON.stringify([blocked]), { status: 200 }))
      );
      // Published only on the subscriber-scoped subject, never notification.*.
      (
        stateManager as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }
      ).handleUpdate({
        subject: 'user.me.notification',
        data: { id: blocked.id, status: 'SCHEDULE_BLOCKED' },
      });
      await settle();

      expect(apiFetch).toHaveBeenCalledWith('/api/v1/notifications?acknowledged=false');
      expect(popups.map((p) => p.title)).toEqual(['Schedule Blocked']);
    } finally {
      tray.remove();
      vi.mocked(apiFetch).mockImplementation(() =>
        Promise.resolve(new Response('[]', { status: 200 }))
      );
    }
  });

  it('ships its icon in production builds', async () => {
    const fs = await import('node:fs');
    const path = await import('node:path');
    const script = fs.readFileSync(
      path.resolve(__dirname, '../../../scripts/copy-shoelace-icons.mjs'),
      'utf8'
    );
    expect(script).toContain("'calendar-x'");
  });
});

const wakeFailed = {
  id: 'notif-wake-failed',
  kind: 'schedule_wake_failed',
  status: 'SCHEDULE_WAKE_FAILED',
  resourceType: 'scheduled_event',
  resourceId: 'evt-wake-1',
  projectId: 'proj-42',
  agentId: 'agent-target-1',
  message:
    'Schedule "nightly" could not wake agent "worker-1" after 6 retries (broker at max_agents_per_broker capacity).',
  createdAt: new Date().toISOString(),
};

describe('notification tray: SCHEDULE_WAKE_FAILED', () => {
  let SCHEDULE_WAKE_FAILED_KIND = '';
  let SCHEDULE_WAKE_FAILED_STATUS = '';
  let scheduleWakeFailedLink: (n: any) => string | null;

  beforeAll(async () => {
    ({ SCHEDULE_WAKE_FAILED_KIND, SCHEDULE_WAKE_FAILED_STATUS, scheduleWakeFailedLink } =
      await import('./notification-tray.js'));
  });

  beforeEach(() => {
    popups = [];
    (window as unknown as { Notification: unknown }).Notification = FakeNotification;
    localStorage.setItem(PUSH_STORAGE_KEYS.agent, 'true');
  });

  afterEach(() => {
    localStorage.clear();
  });

  it('matches the hub kind and status constants', () => {
    expect(SCHEDULE_WAKE_FAILED_KIND).toBe('schedule_wake_failed');
    expect(SCHEDULE_WAKE_FAILED_STATUS).toBe('SCHEDULE_WAKE_FAILED');
  });

  it('renders danger calendar-x icon and links to project schedules and target agent', () => {
    const host = document.createElement('div');
    const tray: any = document.createElement('scion-notification-tray');

    render(tray.renderItem(wakeFailed), host);

    expect(host.textContent).toContain('max_agents_per_broker');
    const icon = host.querySelector('.notif-icon');
    expect(icon?.classList.contains('status-danger')).toBe(true);
    expect(icon?.querySelector('sl-icon')?.getAttribute('name')).toBe('calendar-x');

    const schedulesLink = host.querySelector('a[href="/projects/proj-42/schedules"]');
    expect(schedulesLink?.textContent?.trim()).toBe('View schedules');

    const agentLink = host.querySelector('a[href="/agents/agent-target-1"]');
    expect(agentLink?.textContent?.trim()).toBe('View agent');
  });

  it('omits View agent link when agentId is empty while keeping View schedules link', () => {
    const host = document.createElement('div');
    const tray: any = document.createElement('scion-notification-tray');

    render(tray.renderItem({ ...wakeFailed, agentId: '' }), host);

    expect(host.querySelector('a[href="/projects/proj-42/schedules"]')).not.toBeNull();
    expect(host.querySelector('a[href^="/agents/"]')).toBeNull();
    expect(scheduleWakeFailedLink({ ...wakeFailed, projectId: '' })).toBeNull();
  });

  it('fires a browser notification titled Scheduled Wake Failed', () => {
    const tray: any = document.createElement('scion-notification-tray');
    tray.dispatchBrowserNotification(wakeFailed);
    expect(popups.map((p) => p.title)).toEqual(['Scheduled Wake Failed']);
    expect(popups[0].options.body).toBe(wakeFailed.message);
  });
});
