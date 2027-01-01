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

// @vitest-environment happy-dom

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import type { ScionPageVoice } from './voice.js';
import type { VoiceController, VoiceControllerState } from '../../client/voice-controller.js';
import type { SourceRefWire } from '../../client/voice-protocol.js';

const { navigateToMock, apiFetchMock } = vi.hoisted(() => ({
  navigateToMock: vi.fn(),
  apiFetchMock: vi.fn(),
}));

vi.mock('../../client/navigation.js', () => ({
  navigateTo: navigateToMock,
}));

vi.mock('../../client/api.js', () => ({
  apiFetch: apiFetchMock,
  extractApiError: vi.fn(() => Promise.resolve('error')),
}));

const LIVE_MSG_ID = '11111111-1111-4111-8111-111111111111';
const SOURCE_REF_WIRE: SourceRefWire = {
  conversation_id: '22222222-2222-4222-8222-222222222222',
  message_id: '33333333-3333-4333-8333-333333333333',
  conversation_kind: 'thread',
  conversation_key: 'topic-triage',
  project_id: 'proj-alpha',
  project_slug: 'alpha',
  conversation_name: 'release-triage',
  sender_name: 'Alice',
  created_at: '2026-11-01T12:00:00Z',
  permalink: '/chat/space/proj-alpha/thread/topic-triage#msg-33333333-3333-4333-8333-333333333333',
  excerpt: 'Original message from 60 days ago',
};

function makeFakeController(connectionState: 'disconnected' | 'connected'): {
  ctrl: VoiceController;
  disconnect: ReturnType<typeof vi.fn>;
  connect: ReturnType<typeof vi.fn>;
  clearSourceRef: ReturnType<typeof vi.fn>;
  listeners: Set<(s: VoiceControllerState) => void>;
  state: VoiceControllerState;
} {
  const listeners = new Set<(s: VoiceControllerState) => void>();
  const disconnect = vi.fn();
  const connect = vi.fn();
  const state: VoiceControllerState = {
    connectionState,
    micState: 'mic_off',
    localListening: false,
    hotwordState: 'idle',
    turnPhase: 'idle',
    playbackActive: false,
    hydration: 'ready',
    historyHydration: 'ready',
    pendingCount: 1,
    pendingCountKnown: true,
    activeReplayOnly: false,
    pendingItems: [
      {
        card: {
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: LIVE_MSG_ID,
          sender: 'worker-a',
          project: 'alpha',
          summary: 'Replying in Live to an older chat message',
          arrival_seq: 1,
          playback_state: 'pending',
          source_ref: SOURCE_REF_WIRE,
        },
        captions: [],
      },
    ],
    previouslyPlayedItems: [],
    activityItems: [],
    feedItems: [],
    replyCards: [],
    cardPlayStates: {},
    dismissingMessageIds: [],
    cardDismissErrors: {},
    replayOfferedReplyIds: [],
    receipts: [],
    captions: [],
    receiptWarnings: {},
    playbackMessageIds: {},
    catchupNotice: null,
    remainderNotices: {},
    catchupRecap: null,
    midSpeechUnderruns: 0,
    inputMeter: null,
    pendingTurns: 0,
    micOffReason: null,
    longMessageWarning: false,
    cardPlayAnnouncement: null,
    spokenConfirmGranted: true,
    spokenUnsupportedNotice: null,
    memoryStatus: null,
    memoryProposals: [],
    memoryAnnouncement: '',
    bulkDismissState: {
      inFlight: false,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: null,
    },
    clearPlayedState: {
      inFlight: false,
      statusMessage: null,
      unconfirmedCount: 0,
      canRetry: false,
      retryScope: null,
    },
  } as unknown as VoiceControllerState;

  const clearSourceRef = vi.fn((id: string) => {
    state.pendingItems = state.pendingItems.map((entry) => {
      if (entry.card.message_id !== id || !entry.card.source_ref) return entry;
      const { source_ref: _dropped, ...restCard } = entry.card;
      return { ...entry, card: restCard };
    });
    for (const l of listeners) l({ ...state });
  });

  const ctrl = {
    getState: () => state,
    subscribe: (fn: (s: VoiceControllerState) => void) => {
      listeners.add(fn);
      fn(state);
      return () => listeners.delete(fn);
    },
    disconnect,
    connect,
    clearSourceRef,
    hydratePendingReplies: vi.fn(async () => {}),
    hydrateInteractionHistory: vi.fn(async () => {}),
    hydrateInteractionsHistory: vi.fn(async () => {}),
    markCardDisplayed: vi.fn(),
    refreshContinuityStatus: vi.fn(async () => {}),
    loadVoiceCatalog: vi.fn(async () => {}),
    midSpeechUnderrunCount: 0,
    inputDiagnostics: null,
  } as unknown as VoiceController;

  return { ctrl, disconnect, connect, clearSourceRef, listeners, state };
}

describe('scion-page-voice cross-conversation "In reply to" source reference', () => {
  beforeAll(async () => {
    await import('./voice.js');
  });

  beforeEach(() => {
    navigateToMock.mockReset();
    apiFetchMock.mockReset();
    window.sessionStorage.removeItem('scion:voice:source-ref-return-id');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('re-authorizes on click when disconnected, persists return ID, and navigates on 200 OK', async () => {
    apiFetchMock.mockResolvedValue({
      ok: true,
      status: 200,
      json: () =>
        Promise.resolve({
          conversationId: SOURCE_REF_WIRE.conversation_id,
          messageId: SOURCE_REF_WIRE.message_id,
          conversationKind: SOURCE_REF_WIRE.conversation_kind,
          conversationKey: SOURCE_REF_WIRE.conversation_key,
          projectId: SOURCE_REF_WIRE.project_id,
          projectSlug: SOURCE_REF_WIRE.project_slug,
          conversationName: SOURCE_REF_WIRE.conversation_name,
          senderName: SOURCE_REF_WIRE.sender_name,
          createdAt: SOURCE_REF_WIRE.created_at,
          permalink: SOURCE_REF_WIRE.permalink,
          excerpt: SOURCE_REF_WIRE.excerpt,
        }),
    });

    const fake = makeFakeController('disconnected');
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fake.ctrl;
    document.body.appendChild(el);
    await el.updateComplete;

    const link = el.renderRoot.querySelector<HTMLAnchorElement>(
      `[data-source-ref-link="${LIVE_MSG_ID}"]`
    );
    expect(link).not.toBeNull();
    expect(link!.textContent?.trim()).toBe('In reply to');

    link!.click();
    await vi.waitFor(() => {
      expect(navigateToMock).toHaveBeenCalledWith(SOURCE_REF_WIRE.permalink);
    });
    expect(apiFetchMock).toHaveBeenCalledWith(
      `/api/v1/voice/source-ref/${encodeURIComponent(LIVE_MSG_ID)}`,
      expect.objectContaining({ method: 'GET', cache: 'no-store' })
    );
    expect(window.sessionStorage.getItem('scion:voice:source-ref-return-id')).toBe(LIVE_MSG_ID);
    expect(fake.disconnect).not.toHaveBeenCalled();
  });

  it('opens Stay in Live guard when connected, and on 404 after Continue stays in Live, clears stale link, announces unavailability, and recovers focus', async () => {
    // Source revoked while the active-session leave guard is open.
    apiFetchMock.mockResolvedValue({
      ok: false,
      status: 404,
      json: () =>
        Promise.resolve({
          error: { code: 'source_unavailable', message: 'Source is not available' },
        }),
    });

    const fake = makeFakeController('connected');
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fake.ctrl;
    document.body.appendChild(el);
    await el.updateComplete;

    const link = el.renderRoot.querySelector<HTMLAnchorElement>(
      `[data-source-ref-link="${LIVE_MSG_ID}"]`
    );
    expect(link).not.toBeNull();
    link!.click();
    await el.updateComplete;

    // Guard is visible; has not called re-authz or disconnected yet.
    const continueBtn = el.renderRoot.querySelector<HTMLButtonElement>('[data-chat-nav-continue]');
    expect(continueBtn).not.toBeNull();
    expect(apiFetchMock).not.toHaveBeenCalled();

    continueBtn!.click();
    await vi.waitFor(() => {
      expect(el.renderRoot.querySelector('[data-source-ref-unavailable-notice]')).not.toBeNull();
    });

    expect(fake.disconnect).not.toHaveBeenCalled();
    expect(navigateToMock).not.toHaveBeenCalled();
    expect(fake.clearSourceRef).toHaveBeenCalledWith(LIVE_MSG_ID);
    expect(el.renderRoot.querySelector(`[data-source-ref-link="${LIVE_MSG_ID}"]`)).toBeNull();
  });

  it('restores focus to originating Live row on Back without reconnecting', async () => {
    window.sessionStorage.setItem('scion:voice:source-ref-return-id', LIVE_MSG_ID);

    const fake = makeFakeController('disconnected');
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = fake.ctrl;
    document.body.appendChild(el);
    await el.updateComplete;
    await el.updateComplete;

    const heading = el.renderRoot.querySelector<HTMLElement>(
      `[data-interaction-heading="msg:${LIVE_MSG_ID}"]`
    );
    expect(heading).not.toBeNull();
    expect(el.renderRoot.activeElement).toBe(heading);
    expect(fake.connect).not.toHaveBeenCalled();
  });
});
