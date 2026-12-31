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

import { describe, expect, it } from 'vitest';
import type { VoiceFeedReplyEntry, VoiceReplyMeta } from './voice-feed.js';
import {
  buildUnifiedInteractions,
  isProactiveUpdatePending,
  isProactiveUpdateUnread,
  isSpokenTextMateriallyDifferent,
  resolveAuthorizedParentHref,
} from './voice-interactions.js';
import type { VoiceProactiveUpdate } from './voice-proactive.js';

function makeReply(
  id: string,
  overrides: Partial<{
    sender: string;
    project: string;
    summary: string;
    createdAt: string;
    firstCompletedAt: string;
    playbackState: 'pending' | 'completed' | 'interrupted';
    arrivalSeq: number;
  }> = {}
): VoiceFeedReplyEntry {
  return {
    card: {
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: id,
      sender: overrides.sender ?? 'Aspen',
      project: overrides.project ?? 'Orchard',
      summary: overrides.summary ?? 'The review notes are ready.',
      arrival_seq: overrides.arrivalSeq ?? 1,
      playback_state: overrides.playbackState ?? 'completed',
    },
    createdAt: overrides.createdAt ?? '2026-12-31T07:44:00Z',
    ...(overrides.firstCompletedAt ? { firstCompletedAt: overrides.firstCompletedAt } : {}),
    captions: [],
  };
}

function makeProactive(
  id: string,
  overrides: Partial<VoiceProactiveUpdate> = {}
): VoiceProactiveUpdate {
  return {
    id,
    owner_user_id: 'user-synth-1',
    source_key: `src:${id}`,
    source_message_id: overrides.source_message_id ?? `pmsg-${id}`,
    source_conversation_id: 'conv-synth-1',
    project_id: 'proj-orchard',
    sender_agent_id: 'agent-birch',
    sender_agent_slug: overrides.sender_agent_slug ?? 'Birch',
    project_slug: overrides.project_slug ?? 'Orchard',
    category: overrides.category ?? 'completion',
    topic: 'build',
    topic_revision: 1,
    topic_state: overrides.topic_state ?? 'open',
    summary: overrides.summary ?? 'The build finished.',
    delivery_status: overrides.delivery_status ?? 'spoken',
    seen_at: overrides.seen_at !== undefined ? overrides.seen_at : '2026-12-31T07:45:05Z',
    snooze_until: null,
    snooze_next_session: false,
    dismissed_at: null,
    acted_on_at: null,
    claimed_lease_gen: 1,
    attempt_state: 'completed',
    cursor_seq: overrides.cursor_seq ?? 10,
    revision: overrides.revision ?? 2,
    created_at: overrides.created_at ?? '2026-12-31T07:45:00Z',
    updated_at: overrides.updated_at ?? '2026-12-31T07:45:05Z',
    expires_at: '2027-01-07T07:45:00Z',
    ...overrides,
  };
}

describe('buildUnifiedInteractions', () => {
  it('merges pending replies, played replies, and proactive updates newest-first by original event time', () => {
    const pendingReply = makeReply('msg-pending-1', {
      sender: 'Aspen',
      summary: 'Can we move the review to Friday?',
      createdAt: '2026-12-31T07:46:00Z',
      playbackState: 'pending',
      arrivalSeq: 3,
    });
    const playedProactive = makeProactive('upd-build-1', {
      source_message_id: 'pmsg-upd-build-1',
      sender_agent_slug: 'Birch',
      summary: 'The build finished.',
      created_at: '2026-12-31T07:45:00Z',
      delivery_status: 'spoken',
      cursor_seq: 20,
    });
    const playedReply = makeReply('msg-played-1', {
      sender: 'Aspen',
      summary: 'The review notes are ready.',
      createdAt: '2026-12-31T07:44:00Z',
      // Replayed later at 07:50: must still sort by original event time 07:44!
      firstCompletedAt: '2026-12-31T07:50:00Z',
      playbackState: 'completed',
      arrivalSeq: 1,
    });

    const meta: Record<string, VoiceReplyMeta> = {
      'msg-pending-1': { receivedAtMs: Date.parse('2026-12-31T07:46:00Z'), orderSeq: 3 },
      'msg-played-1': {
        receivedAtMs: Date.parse('2026-12-31T07:44:00Z'),
        firstCompletedAt: '2026-12-31T07:50:00Z',
        orderSeq: 1,
      },
    };

    const proj = buildUnifiedInteractions({
      pendingReplies: [pendingReply],
      playedReplies: [playedReply],
      replyMeta: meta,
      proactiveUpdates: [playedProactive],
    });

    expect(proj.items.map((i) => i.key)).toEqual([
      'msg:msg-pending-1',
      'msg:pmsg-upd-build-1',
      'msg:msg-played-1',
    ]);
    expect(proj.pendingCount).toBe(1);
    expect(proj.pendingKeys).toEqual(['msg:msg-pending-1']);
  });

  it('preserves reverse chronological order when the reply is newer than the proactive completion', () => {
    const newerReply = makeReply('msg-newer', {
      createdAt: '2026-12-31T08:05:00Z',
      playbackState: 'completed',
    });
    const olderProactive = makeProactive('upd-older', {
      source_message_id: 'pmsg-upd-older',
      created_at: '2026-12-31T08:02:00Z',
      delivery_status: 'spoken',
    });

    const proj = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [newerReply],
      replyMeta: {},
      proactiveUpdates: [olderProactive],
    });

    expect(proj.items.map((i) => i.key)).toEqual(['msg:msg-newer', 'msg:pmsg-upd-older']);
  });

  it('never merges distinct IDs that share identical text, sender, project, and timestamp', () => {
    const reply = makeReply('msg-same-1', {
      sender: 'Aspen',
      project: 'Orchard',
      summary: 'All checks passed.',
      createdAt: '2026-12-31T09:00:00Z',
      arrivalSeq: 5,
    });
    const proactive = makeProactive('upd-same-2', {
      source_message_id: 'msg-different-id',
      sender_agent_slug: 'Aspen',
      project_slug: 'Orchard',
      summary: 'All checks passed.',
      created_at: '2026-12-31T09:00:00Z',
      cursor_seq: 5,
    });

    const proj = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [reply],
      replyMeta: {
        'msg-same-1': { receivedAtMs: Date.parse('2026-12-31T09:00:00Z'), orderSeq: 5 },
      },
      proactiveUpdates: [proactive],
    });

    expect(proj.items).toHaveLength(2);
    expect(proj.items.map((i) => i.key)).toEqual(['msg:msg-different-id', 'msg:msg-same-1']);
  });

  it('coalesces cross-source entries on one stable canonical key: verified full completion survives stale pending preview, while spoken legacy preview never marks a pending original reply as Played', () => {
    const sharedCompletedId = 'msg-shared-completed';
    const stalePendingPreview = makeProactive('upd-shared-1', {
      source_message_id: sharedCompletedId,
      decision_id: 'dec-synth-42',
      created_at: '2026-12-31T09:10:00Z',
      delivery_status: 'pending',
      seen_at: null,
    });
    const verifiedCompletedReply = makeReply(sharedCompletedId, {
      createdAt: '2026-12-31T09:10:00Z',
      playbackState: 'completed',
    });

    // Case B: update-first then verified full original completion -> same canonical key,
    // verified full completion survives (isPending: false) while preserving decision link + Unread!
    const updateFirst = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [stalePendingPreview],
    });
    expect(updateFirst.items).toHaveLength(1);
    expect(updateFirst.items[0].key).toBe(`msg:${sharedCompletedId}`);

    const coalescedCompleted = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [verifiedCompletedReply],
      replyMeta: {},
      proactiveUpdates: [stalePendingPreview],
    });
    expect(coalescedCompleted.items).toHaveLength(1);
    expect(coalescedCompleted.items[0].key).toBe(`msg:${sharedCompletedId}`);
    expect(coalescedCompleted.items[0].isPending).toBe(false);
    expect(coalescedCompleted.items[0].isUnread).toBe(true);
    if (coalescedCompleted.items[0].kind === 'reply') {
      expect(coalescedCompleted.items[0].section).toBe('played');
      expect(coalescedCompleted.items[0].coalescedUpdate?.decision_id).toBe('dec-synth-42');
    }

    // Case A: spoken legacy summary/preview + pending original reply -> Pending wins!
    // A legacy summary/preview alone does NOT prove full original playback.
    const sharedPendingId = 'msg-shared-pending';
    const spokenLegacyPreview = makeProactive('upd-shared-2', {
      source_message_id: sharedPendingId,
      created_at: '2026-12-31T09:12:00Z',
      delivery_status: 'spoken',
      seen_at: '2026-12-31T09:12:05Z',
    });
    const pendingOriginalReply = makeReply(sharedPendingId, {
      createdAt: '2026-12-31T09:12:00Z',
      playbackState: 'pending',
    });
    const coalescedPending = buildUnifiedInteractions({
      pendingReplies: [pendingOriginalReply],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [spokenLegacyPreview],
    });
    expect(coalescedPending.items).toHaveLength(1);
    expect(coalescedPending.items[0].key).toBe(`msg:${sharedPendingId}`);
    expect(coalescedPending.items[0].isPending).toBe(true);
    expect(coalescedPending.pendingCount).toBe(1);
    if (coalescedPending.items[0].kind === 'reply') {
      expect(coalescedPending.items[0].section).toBe('pending');
    }
  });

  it('gives Pending precedence over Played when simultaneous pending and completed snapshots include the same message ID', () => {
    const samePending = makeReply('msg-race-1', {
      createdAt: '2026-12-31T09:20:00Z',
      playbackState: 'pending',
    });
    const sameCompleted = makeReply('msg-race-1', {
      createdAt: '2026-12-31T09:20:00Z',
      firstCompletedAt: '2026-12-31T09:21:00Z',
      playbackState: 'completed',
    });

    const proj = buildUnifiedInteractions({
      pendingReplies: [samePending],
      playedReplies: [sameCompleted],
      replyMeta: {},
      proactiveUpdates: [],
    });

    expect(proj.items).toHaveLength(1);
    expect(proj.items[0].isPending).toBe(true);
    expect(proj.pendingCount).toBe(1);
    if (proj.items[0].kind === 'reply') {
      expect(proj.items[0].section).toBe('pending');
    }
  });

  it('omits dismissed proactive updates and keeps unread status distinct from pending playback', () => {
    const pendingUnread = makeProactive('upd-pending-unread', {
      source_message_id: 'pmsg-pending-unread',
      delivery_status: 'pending',
      seen_at: null,
      created_at: '2026-12-31T10:02:00Z',
    });
    const pendingSeen = makeProactive('upd-pending-seen', {
      source_message_id: 'pmsg-pending-seen',
      delivery_status: 'pending',
      seen_at: '2026-12-31T10:01:30Z',
      created_at: '2026-12-31T10:01:00Z',
    });
    const dismissed = makeProactive('upd-dismissed', {
      source_message_id: 'pmsg-dismissed',
      delivery_status: 'dismissed',
      created_at: '2026-12-31T10:00:00Z',
    });

    const proj = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [pendingUnread, pendingSeen, dismissed],
    });

    expect(proj.items.map((i) => i.key)).toEqual([
      'msg:pmsg-pending-unread',
      'msg:pmsg-pending-seen',
    ]);
    expect(proj.pendingCount).toBe(2);
    expect(isProactiveUpdatePending(pendingUnread)).toBe(true);
    expect(isProactiveUpdateUnread(pendingUnread)).toBe(true);
    expect(isProactiveUpdatePending(pendingSeen)).toBe(true);
    expect(isProactiveUpdateUnread(pendingSeen)).toBe(false);
  });

  it('keeps archived resolved updates non-pending without dropping them when returned by delta/archived API responses', () => {
    const resolvedArchived = makeProactive('upd-resolved-1', {
      source_message_id: 'pmsg-resolved-1',
      delivery_status: 'resolved',
      topic_state: 'resolved',
      seen_at: null,
      created_at: '2026-12-31T07:30:00Z',
    });
    const proj = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [resolvedArchived],
    });
    expect(proj.items).toHaveLength(1);
    expect(proj.items[0].isPending).toBe(false);
    expect(proj.items[0].isUnread).toBe(false);
    expect(proj.pendingCount).toBe(0);
  });

  it('interleaves sent-via-delegate rows chronologically with received replies and proactive updates', () => {
    const received = makeReply('msg-recv-1', {
      sender: 'Aspen',
      summary: 'Notes are ready.',
      createdAt: '2026-12-31T08:05:00Z',
      playbackState: 'completed',
    });
    const sentEntry = {
      key: 'req-sent-1',
      requestId: 'req-sent-1',
      item: {
        kind: 'dispatch' as const,
        id: 'disp-sent-1',
        source: 'live' as const,
        outcome: 'accepted' as const,
        requestId: 'req-sent-1',
        recipient: 'Aspen',
        project: 'Orchard',
        dispatchedAt: '2026-12-31T08:03:00Z',
        captions: [],
        replies: [],
        sortTimestampMs: Date.parse('2026-12-31T08:03:00Z'),
        sortOrderSeq: 2,
      },
    };
    const olderProactive = makeProactive('upd-old-1', {
      source_message_id: 'pmsg-old-1',
      created_at: '2026-12-31T08:01:00Z',
      delivery_status: 'spoken',
    });

    const proj = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [received],
      replyMeta: {},
      proactiveUpdates: [olderProactive],
      sentDispatches: [sentEntry],
    });

    expect(proj.items.map((i) => i.key)).toEqual([
      'msg:msg-recv-1',
      'sent:req-sent-1',
      'msg:pmsg-old-1',
    ]);
    expect(proj.items[1].kind).toBe('sent');
    expect(proj.pendingCount).toBe(0);
  });

  it('resolves "In reply to" ONLY for an authorized parent differing from own ID and suppresses unlinked/removed/self cases', () => {
    expect(
      resolveAuthorizedParentHref({
        ownMessageId: 'msg-reply-2',
        parentMessageId: 'msg-parent-1',
        safeLink: '/chat/conv-orchard',
      })
    ).toBe('/chat/conv-orchard?messageId=msg-parent-1&returnTo=%2Fvoice#msg-msg-parent-1');

    // No parent -> suppressed.
    expect(
      resolveAuthorizedParentHref({
        ownMessageId: 'msg-reply-2',
        parentMessageId: null,
        safeLink: '/chat/conv-orchard',
      })
    ).toBeNull();

    // Parent equals own ID -> suppressed (not a parent).
    expect(
      resolveAuthorizedParentHref({
        ownMessageId: 'msg-same',
        parentMessageId: 'msg-same',
        safeLink: '/chat/conv-orchard',
      })
    ).toBeNull();

    // Removed/revoked parent -> suppressed.
    expect(
      resolveAuthorizedParentHref({
        ownMessageId: 'msg-reply-2',
        parentMessageId: 'msg-parent-1',
        parentRemovedOrRevoked: true,
        safeLink: '/chat/conv-orchard',
      })
    ).toBeNull();

    // Non-chat link -> suppressed.
    expect(
      resolveAuthorizedParentHref({
        ownMessageId: 'msg-reply-2',
        parentMessageId: 'msg-parent-1',
        safeLink: '/projects/123',
      })
    ).toBeNull();
  });

  it('detects materially different spoken text vs punctuation/case-only differences', () => {
    expect(isSpokenTextMateriallyDifferent('The build finished.', '  the build finished  ')).toBe(
      false
    );
    expect(
      isSpokenTextMateriallyDifferent(
        'The build finished with 0 warnings across 14 packages.',
        'Birch reports the build finished cleanly.'
      )
    ).toBe(true);
    expect(isSpokenTextMateriallyDifferent('The build finished.', '')).toBe(false);
  });
});
