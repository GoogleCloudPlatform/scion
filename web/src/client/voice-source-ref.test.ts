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

import { describe, it, expect } from 'vitest';
import {
  canonicalSourceRefPermalink,
  decodeServerMessage,
  isValidAuthorizedSourceRefPermalink,
  normalizeSourceRef,
  type AuthorizedSourceRef,
  type ReplyCardMessage,
  type SourceRefWire,
} from './voice-protocol.js';
import { buildUnifiedInteractions } from './voice-interactions.js';
import type { VoiceProactiveUpdate } from './voice-proactive.js';

const THREAD_REF_WIRE: SourceRefWire = {
  conversation_id: '7f8b1c2d-0000-0000-0000-000000000001',
  message_id: '9a0e3f4b-0000-0000-0000-000000000002',
  conversation_kind: 'thread',
  conversation_key: 'topic-release',
  project_id: 'proj-alpha',
  project_slug: 'alpha',
  conversation_name: 'release-triage',
  sender_name: 'Alice',
  created_at: '2026-12-01T10:00:00Z',
  permalink: '/chat/space/proj-alpha/thread/topic-release#msg-9a0e3f4b-0000-0000-0000-000000000002',
  excerpt: 'Original thread question',
};

describe('voice-protocol source_ref normalization & validation', () => {
  it('validates canonical thread and DM permalinks and rejects tampered routes/fragments', () => {
    const threadRef = normalizeSourceRef(THREAD_REF_WIRE)!;
    expect(threadRef).toBeDefined();
    expect(canonicalSourceRefPermalink(threadRef)).toBe(THREAD_REF_WIRE.permalink);
    expect(isValidAuthorizedSourceRefPermalink(threadRef)).toBe(true);

    // Tampered fragment must fail validation
    expect(
      isValidAuthorizedSourceRefPermalink({
        ...threadRef,
        permalink: '/chat/space/proj-alpha/thread/topic-release#msg-other',
      })
    ).toBe(false);

    // DM permalink encodes ':' as '%3A'
    const dmRef: AuthorizedSourceRef = {
      conversationId: 'conv-dm',
      messageId: 'msg-dm-1',
      conversationKind: 'dm',
      conversationKey: 'dm:agent:a1:user:u1',
      conversationName: 'Worker A',
      senderName: 'Alice',
      createdAt: '2026-12-01T10:00:00Z',
      permalink: '/chat/dm/dm%3Aagent%3Aa1%3Auser%3Au1#msg-msg-dm-1',
    };
    expect(isValidAuthorizedSourceRefPermalink(dmRef)).toBe(true);
    expect(
      isValidAuthorizedSourceRefPermalink({
        ...dmRef,
        permalink: '/chat/dm/dm:agent:a1:user:u1#msg-msg-dm-1',
      })
    ).toBe(false);
  });

  it('parses reply.card and proactive.card with source_ref and source_message_id', () => {
    const reply = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'live-msg-1',
        sender: 'worker-a',
        project: 'alpha',
        summary: 'Done',
        arrival_seq: 1,
        playback_state: 'pending',
        source_ref: THREAD_REF_WIRE,
      })
    );
    expect(reply.type).toBe('reply.card');
    expect((reply as ReplyCardMessage).source_ref?.message_id).toBe(THREAD_REF_WIRE.message_id);

    const proactive = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'proactive.card',
        epoch: 1,
        update_id: 'upd-1',
        source_message_id: 'live-msg-2',
        cursor_seq: 1,
        revision: 1,
        sender: 'worker-a',
        project: 'alpha',
        category: 'completion',
        topic_state: 'resolved',
        delivery_status: 'pending',
        summary: 'All done',
        created_at: '2026-12-31T18:00:00Z',
        source_ref: THREAD_REF_WIRE,
      })
    );
    expect(proactive.type).toBe('proactive.card');
  });
});

describe('buildUnifiedInteractions sourceRef lifecycle normalization', () => {
  const makeUpdate = (sourceMessageId: string): VoiceProactiveUpdate => ({
    id: 'upd-1',
    owner_user_id: 'u1',
    source_key: `msg:${sourceMessageId}`,
    source_message_id: sourceMessageId,
    source_conversation_id: 'conv-live',
    project_id: 'proj-alpha',
    sender_agent_id: 'a1',
    sender_agent_slug: 'worker-a',
    project_slug: 'alpha',
    category: 'completion',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'Update summary',
    delivery_status: 'pending',
    snooze_next_session: false,
    claimed_lease_gen: 0,
    attempt_state: 'none',
    cursor_seq: 1,
    revision: 1,
    created_at: '2026-12-31T18:00:00Z',
    updated_at: '2026-12-31T18:00:00Z',
    expires_at: '2027-01-07T18:00:00Z',
    source_ref: THREAD_REF_WIRE,
  });

  const makeReplyCard = (msgId: string, withRef: boolean): ReplyCardMessage => ({
    v: 1,
    type: 'reply.card',
    epoch: 1,
    message_id: msgId,
    sender: 'worker-a',
    project: 'alpha',
    summary: 'Reply body',
    arrival_seq: 1,
    playback_state: 'pending',
    ...(withRef ? { source_ref: THREAD_REF_WIRE } : {}),
  });

  it('normalizes sourceRef consistently across update-only -> merged -> completed history', () => {
    const liveId = 'live-msg-100';

    // 1. Update-only
    const updateOnly = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [makeUpdate(liveId)],
    });
    expect(updateOnly.items).toHaveLength(1);
    const uItem = updateOnly.items[0];
    expect(uItem.kind).toBe('proactive');
    if (uItem.kind === 'proactive') {
      expect(uItem.liveMessageId).toBe(liveId);
      expect(uItem.sourceRef?.permalink).toBe(THREAD_REF_WIRE.permalink);
    }

    // 2. Merged row (reply + coalesced update)
    const merged = buildUnifiedInteractions({
      pendingReplies: [{ card: makeReplyCard(liveId, false), captions: [] }],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [makeUpdate(liveId)],
    });
    expect(merged.items).toHaveLength(1);
    const mItem = merged.items[0];
    expect(mItem.kind).toBe('reply');
    if (mItem.kind === 'reply') {
      expect(mItem.liveMessageId).toBe(liveId);
      expect(mItem.sourceRef?.permalink).toBe(THREAD_REF_WIRE.permalink);
    }

    // 3. Completed history
    const completed = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [{ card: makeReplyCard(liveId, true), captions: [], historyOnly: true }],
      replyMeta: {},
      proactiveUpdates: [],
    });
    expect(completed.items).toHaveLength(1);
    const cItem = completed.items[0];
    expect(cItem.kind).toBe('reply');
    if (cItem.kind === 'reply') {
      expect(cItem.liveMessageId).toBe(liveId);
      expect(cItem.sourceRef?.permalink).toBe(THREAD_REF_WIRE.permalink);
    }

    // 4. Cleared sourceRef suppresses link across all copies
    const cleared = buildUnifiedInteractions({
      pendingReplies: [{ card: makeReplyCard(liveId, true), captions: [] }],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [makeUpdate(liveId)],
      clearedSourceRefIds: new Set([liveId]),
    });
    const clearedItem = cleared.items[0];
    expect(clearedItem.kind).toBe('reply');
    if (clearedItem.kind === 'reply') {
      expect(clearedItem.sourceRef).toBeUndefined();
    }
  });

  it('suppresses sourceRef on proactive update when liveMessageId (source_message_id) is absent', () => {
    const missingId = buildUnifiedInteractions({
      pendingReplies: [],
      playedReplies: [],
      replyMeta: {},
      proactiveUpdates: [makeUpdate('')],
    });
    const item = missingId.items[0];
    expect(item.kind).toBe('proactive');
    if (item.kind === 'proactive') {
      expect(item.liveMessageId).toBeUndefined();
      expect(item.sourceRef).toBeUndefined();
    }
  });
});
