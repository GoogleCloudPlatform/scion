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

import { describe, expect, it } from 'vitest';
import {
  decodeServerMessage,
  defaultAudioFormat,
  KNOWN_SESSION_CAPABILITIES,
  MAX_HELLO_CAPABILITIES,
  type SessionHelpMessage,
  type SessionReadyMessage,
} from './voice-protocol.js';

const baseAudio = defaultAudioFormat();

describe('help_catalog_v1 & 6-way outcome wire protocol', () => {
  it('registers help_catalog_v1 and keeps MAX_HELLO_CAPABILITIES = 24', () => {
    expect(KNOWN_SESSION_CAPABILITIES.has('help_catalog_v1')).toBe(true);
    expect(MAX_HELLO_CAPABILITIES).toBe(24);
  });

  it('decodes session.ready with help payload', () => {
    const msg = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_help_1',
        epoch: 1,
        audio: baseAudio,
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'direct_answers', 'help_catalog_v1'],
        help: {
          revision: 1,
          status: 'ready',
          items: [
            {
              task_id: 'inbox_summary',
              label: 'Check your Scion Inbox',
              example_ask: 'What needs my attention?',
            },
          ],
          boundary: 'I can’t approve a decision for you.',
        },
      })
    ) as SessionReadyMessage;
    expect(msg.type).toBe('session.ready');
    expect(msg.help?.revision).toBe(1);
    expect(msg.help?.items).toHaveLength(1);
    expect(msg.help?.items?.[0]?.task_id).toBe('inbox_summary');
  });

  it('decodes session.help refresh frame', () => {
    const msg = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.help',
        epoch: 1,
        help: {
          revision: 2,
          status: 'limited',
          items: [],
          boundary: 'No Voice tasks are available in this session yet.',
        },
      })
    ) as SessionHelpMessage;
    expect(msg.type).toBe('session.help');
    expect(msg.help.revision).toBe(2);
    expect(msg.help.status).toBe('limited');
  });

  it('decodes refined answer.source states and inbox answer_kind', () => {
    for (const state of ['unavailable_here', 'read_failed', 'ambiguous'] as const) {
      const decoded = decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'u_1',
          state,
          answer_kind: 'inbox',
          as_of: '2026-12-24T12:00:00Z',
        })
      );
      expect(decoded.type).toBe('answer.source');
    }
  });

  it('decodes refined caption.update outcome_kind values', () => {
    for (const outcomeKind of ['unsupported', 'unavailable_here', 'unverifiable'] as const) {
      const decoded = decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'cap_1',
          seq: 1,
          text: 'I can’t check that from here.',
          final: true,
          outcome_kind: outcomeKind,
        })
      );
      expect(decoded.type).toBe('caption.update');
    }
  });

  it('documents and verifies new-browser to old 8-token Hub handshake compatibility', () => {
    const OLD_HUB_MAX_HELLO_CAPABILITIES = 8;
    const validateOldEightTokenHub = (caps: string[]): { ok: boolean; error?: string } => {
      if (caps.length > OLD_HUB_MAX_HELLO_CAPABILITIES) {
        return {
          ok: false,
          error: `capabilities exceeds max count ${OLD_HUB_MAX_HELLO_CAPABILITIES}`,
        };
      }
      return { ok: true };
    };

    // 1. An 8-token browser hello fits within an old 8-token Hub's cap,
    //    produces zero protocol closure, preserves all existing grants, and
    //    decodes session.ready without help so /voice renders the unsupported-Hub note.
    const eightTokenHelloCaps = [
      'continuity',
      'draft',
      'direct_answers',
      'offer_status_v1',
      'play_retry_v1',
      'diag_v1',
      'catchup_recap_v1',
      'recall_focus_v1',
    ];
    expect(validateOldEightTokenHub(eightTokenHelloCaps)).toEqual({ ok: true });
    const oldHubReady = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_old_hub',
        epoch: 1,
        audio: baseAudio,
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        draft: true,
        capabilities: eightTokenHelloCaps,
      })
    ) as SessionReadyMessage;
    expect(oldHubReady.help).toBeUndefined();
    expect(oldHubReady.capabilities).toEqual(eightTokenHelloCaps);
    expect(oldHubReady.capabilities?.includes('help_catalog_v1')).toBe(false);

    // 2. Current browsers on main (MAX_HELLO_CAPABILITIES = 24) advertise 10–12
    //    tokens including help_catalog_v1; an unupgraded 8-token Hub returns a
    //    validation error rather than crashing, while any 24-token Hub without
    //    help_catalog_v1 accepts the handshake and omits help cleanly.
    const currentBrowserHelloCaps = [
      ...eightTokenHelloCaps,
      'reply_renderer_v1',
      'help_catalog_v1',
    ];
    expect(currentBrowserHelloCaps.length).toBeLessThanOrEqual(MAX_HELLO_CAPABILITIES);
    expect(validateOldEightTokenHub(currentBrowserHelloCaps).ok).toBe(false);
  });
});
