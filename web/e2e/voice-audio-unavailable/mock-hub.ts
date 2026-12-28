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
 * Reuses the direct-answers offline Hub (mocked HTTP and voice WebSocket) and
 * adds synthetic binary cue playback. Synthetic fixtures only.
 */

import { FrameFlags, FrameKind, encodeAudioFrame } from '../../src/client/voice-protocol.js';
import type { MockDirectAnswersHub } from '../voice-direct-answers/mock-hub.js';

export {
  NOW,
  PRIOR_ANSWER_TIME,
  connectVoice,
  installMockHub,
  openVoice,
  type MockDirectAnswersHub,
} from '../voice-direct-answers/mock-hub.js';

export const UNAVAILABLE = 'Audio unavailable.';

/** Sends a synthetic nonverbal cue (two flagged frames) on the latest voice socket. */
export function sendCue(hub: MockDirectAnswersHub, playbackId = 'pb_cue'): void {
  sendPlayback(hub, 'cue', playbackId, FrameFlags.Cue, 0x11);
}

/** Sends a synthetic provider reply (two unflagged frames): the positive control. */
export function sendReply(hub: MockDirectAnswersHub, playbackId = 'pb_reply'): void {
  sendPlayback(hub, 'reply', playbackId, FrameFlags.None, 0x22);
}

function sendPlayback(
  hub: MockDirectAnswersHub,
  kind: 'cue' | 'reply',
  playbackId: string,
  flags: number,
  fill: number
): void {
  const sock = hub.sockets[hub.sockets.length - 1];
  if (!sock) throw new Error('no voice socket');
  hub.send({
    type: 'playback.start',
    playback_id: playbackId,
    stream_id: 1,
    generation: 1,
    kind,
    audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
    total_frames: 2,
    start_seq: 0,
  });
  for (let sequence = 0; sequence < 2; sequence++) {
    const frame = encodeAudioFrame({
      version: 1,
      kind: FrameKind.Playback,
      flags,
      streamId: 1,
      epoch: 1,
      generation: 1,
      sequence,
      payload: new Uint8Array(960).fill(fill),
    });
    sock.send(Buffer.from(frame));
  }
  hub.send({
    type: 'playback.end',
    playback_id: playbackId,
    generation: 1,
    reason: 'generated',
    last_sent_seq: 1,
  });
}
