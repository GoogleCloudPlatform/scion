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
 * Offline, synthetic mapping fixtures for the Voice updates status badge.
 * Pins that a pending update with an unknown, missing or stale reason stays a
 * neutral "Pending" and is never mapped to a sent/completed/failed state, and
 * that no waiting wording is produced without verified foreground activity.
 */

import { describe, expect, it } from 'vitest';
import type { VoiceProactiveDeliveryStatus } from '../../client/voice-proactive.js';
import {
  formatMuteSourceCopy,
  getUpdateStatusBadge,
  pendingReasonLabel,
  type PendingReasonEvidence,
} from './voice-updates-panel.js';

const KNOWN_STATUSES: Array<[VoiceProactiveDeliveryStatus, string, string]> = [
  ['pending', 'Pending', 'info'],
  ['claiming', 'Playing', 'info'],
  ['spoken', 'Played', 'success'],
  ['interrupted', 'Interrupted', 'warning'],
  ['snoozed', 'Snoozed', 'neutral'],
  ['resolved', 'Resolved', 'success'],
  ['dismissed', 'Dismissed', 'neutral'],
  ['superseded', 'Superseded', 'neutral'],
  ['expired', 'Expired', 'neutral'],
  ['card_only', 'No auto-announcement', 'neutral'],
  ['catch_up', 'Catch-up', 'neutral'],
];

const TERMINAL_OR_SENT_LABELS = ['Played', 'Resolved', 'Playing', 'Interrupted', 'Expired'];

describe('status badge mapping fixtures', () => {
  it.each(KNOWN_STATUSES)('%s maps to "%s" (%s tone)', (status, label, tone) => {
    const badge = getUpdateStatusBadge(status);
    expect(badge.label).toBe(label);
    expect(badge.tone).toBe(tone);
    expect(badge.icon).not.toBe('');
  });

  it('only pending carries a clock icon with info tone and no success tone', () => {
    const pending = getUpdateStatusBadge('pending');
    expect(pending.icon).toBe('clock');
    expect(pending.tone).toBe('info');
  });

  it('distinguishes card_only, catch_up, and unrecognized statuses with distinct labels and icons', () => {
    const cardOnly = getUpdateStatusBadge('card_only');
    const catchUp = getUpdateStatusBadge('catch_up');
    const unknown = getUpdateStatusBadge('bogus' as VoiceProactiveDeliveryStatus);

    expect(cardOnly).toEqual({ label: 'No auto-announcement', icon: 'inbox', tone: 'neutral' });
    expect(catchUp).toEqual({ label: 'Catch-up', icon: 'collection', tone: 'neutral' });
    expect(unknown).toEqual({ label: 'Status unknown', icon: 'question-circle', tone: 'neutral' });
    expect(new Set([cardOnly.label, catchUp.label, unknown.label]).size).toBe(3);
    expect(new Set([cardOnly.icon, catchUp.icon, unknown.icon]).size).toBe(3);
  });
});

describe('pending with unknown, missing or stale reason stays Pending', () => {
  const unknownEvidence: Array<[string, unknown]> = [
    ['undefined', undefined],
    ['null', null],
    ['empty object', {}],
    ['all fields undefined', { deliveryMode: undefined, deviceMuted: undefined }],
    ['all flags false', { deviceMuted: false, announcementsOff: false, quietHoursActive: false }],
    ['spoken_when_eligible mode', { deliveryMode: 'spoken_when_eligible' }],
    ['unrecognized delivery mode', { deliveryMode: 'something_new' }],
    ['unrelated fields only', { liveDisconnected: true, timedOut: true, foregroundActive: true }],
    ['truthy non-boolean strings', { deviceMuted: 'true', announcementsOff: 'yes' }],
    ['truthy non-boolean numbers', { deviceMuted: 1, quietHoursActive: 1 }],
    ['null flags', { deviceMuted: null, announcementsOff: null, quietHoursActive: null }],
  ];

  it.each(unknownEvidence)('evidence %s -> neutral Pending', (_name, evidence) => {
    const badge = getUpdateStatusBadge('pending', evidence as PendingReasonEvidence | undefined);
    expect(badge).toEqual({ label: 'Pending', icon: 'clock', tone: 'info' });
    expect(pendingReasonLabel(evidence as PendingReasonEvidence | undefined)).toBeNull();
  });

  it.each(unknownEvidence)('evidence %s is never a sent/completed/failed label', (_n, evidence) => {
    const { label, tone } = getUpdateStatusBadge(
      'pending',
      evidence as PendingReasonEvidence | undefined
    );
    for (const bad of TERMINAL_OR_SENT_LABELS) expect(label).not.toContain(bad);
    expect(tone).not.toBe('success');
    expect(tone).not.toBe('warning');
  });

  it('does not mutate evidence and is stable across repeated calls', () => {
    const ev: PendingReasonEvidence = { deviceMuted: false };
    const snapshot = JSON.stringify(ev);
    const a = getUpdateStatusBadge('pending', ev);
    const b = getUpdateStatusBadge('pending', ev);
    expect(a).toEqual(b);
    expect(JSON.stringify(ev)).toBe(snapshot);
  });

  it('a reason that goes stale (evidence cleared) reverts to Pending', () => {
    const live: PendingReasonEvidence = { deviceMuted: true };
    expect(getUpdateStatusBadge('pending', live).label).toBe('Pending · Muted on this device');
    expect(getUpdateStatusBadge('pending', { ...live, deviceMuted: undefined }).label).toBe(
      'Pending'
    );
    expect(getUpdateStatusBadge('pending', undefined).label).toBe('Pending');
  });
});

describe('unrecognized or missing delivery status is never success or failed', () => {
  const bad: unknown[] = ['bogus', '', 'PENDING', 'sent', 'completed', 'failed', undefined, null];

  it.each(bad.map((v) => [String(v), v]))('status %s', (_name, value) => {
    const badge = getUpdateStatusBadge(value as VoiceProactiveDeliveryStatus);
    // Unrecognized or missing statuses render a neutral "Status unknown" badge.
    expect(badge).toEqual({ label: 'Status unknown', icon: 'question-circle', tone: 'neutral' });
    expect(badge.tone).not.toBe('success');
    expect(badge.tone).not.toBe('warning');
    for (const l of TERMINAL_OR_SENT_LABELS) expect(badge.label).not.toBe(l);
  });
});

describe('no waiting wording without verified foreground activity', () => {
  const evidences: Array<PendingReasonEvidence | undefined> = [
    undefined,
    {},
    { deliveryMode: 'cards_only' },
    { deliveryMode: 'spoken_when_eligible' },
    { deviceMuted: true },
    { announcementsOff: true },
    { quietHoursActive: true },
    { deviceMuted: true, announcementsOff: true, quietHoursActive: true },
  ];

  it('never emits waiting / until-you-finish / pause wording for any status', () => {
    for (const [status] of KNOWN_STATUSES) {
      for (const ev of evidences) {
        const { label } = getUpdateStatusBadge(status, ev);
        expect(label).not.toMatch(/waiting|until you finish|pause/i);
      }
    }
  });
});

describe('reason priority and non-pending isolation', () => {
  it('applies reasons in a fixed priority order', () => {
    expect(
      pendingReasonLabel({
        deliveryMode: 'cards_only',
        deviceMuted: true,
        announcementsOff: true,
        quietHoursActive: true,
      })
    ).toBe('No auto-announcement');
    expect(
      pendingReasonLabel({ deviceMuted: true, announcementsOff: true, quietHoursActive: true })
    ).toBe('Muted on this device');
    expect(pendingReasonLabel({ announcementsOff: true, quietHoursActive: true })).toBe(
      'Announcements off on this device'
    );
    expect(pendingReasonLabel({ quietHoursActive: true })).toBe('Quiet hours active');
  });

  it('non-pending statuses ignore pending-reason evidence', () => {
    const ev: PendingReasonEvidence = {
      deliveryMode: 'cards_only',
      deviceMuted: true,
      announcementsOff: true,
      quietHoursActive: true,
    };
    for (const [status] of KNOWN_STATUSES) {
      if (status === 'pending') continue;
      expect(getUpdateStatusBadge(status, ev)).toEqual(getUpdateStatusBadge(status));
    }
  });
});

describe('formatMuteSourceCopy', () => {
  const expectedHint =
    'Dismiss hides just this update. Mute stops future cards and announcements from this agent on all your devices.';

  it('includes agent and project context when both are provided', () => {
    expect(formatMuteSourceCopy('Build', 'Atlas')).toEqual({
      buttonLabel: 'Mute updates from Build',
      buttonAriaLabel: 'Mute updates from Build (Atlas)',
      scopeHint: expectedHint,
      successNotice: 'Updates from Build (Atlas) muted on all your devices.',
    });
  });

  it('omits empty project parens when project is missing or whitespace', () => {
    for (const project of ['', '   ', undefined, null]) {
      expect(formatMuteSourceCopy('Build', project)).toEqual({
        buttonLabel: 'Mute updates from Build',
        buttonAriaLabel: 'Mute updates from Build',
        scopeHint: expectedHint,
        successNotice: 'Updates from Build muted on all your devices.',
      });
    }
  });

  it('falls back to "this agent" while keeping project context when agent is missing', () => {
    for (const agent of ['', '   ', undefined, null]) {
      expect(formatMuteSourceCopy(agent, 'Atlas')).toEqual({
        buttonLabel: 'Mute updates from this agent',
        buttonAriaLabel: 'Mute updates from this agent (Atlas)',
        scopeHint: expectedHint,
        successNotice: 'Updates from this agent (Atlas) muted on all your devices.',
      });
    }
  });

  it('falls back cleanly when both agent and project are missing', () => {
    expect(formatMuteSourceCopy(undefined, undefined)).toEqual({
      buttonLabel: 'Mute updates from this agent',
      buttonAriaLabel: 'Mute updates from this agent',
      scopeHint: expectedHint,
      successNotice: 'Updates from this agent muted on all your devices.',
    });
  });
});
