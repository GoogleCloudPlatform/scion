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
 * App-shell singleton Voice Mode capture controller.
 *
 * Survives <scion-app> <-> <scion-chat-shell> DOM teardown so pending reply
 * cards, dispatch receipts, captions, and active playback persist across views,
 * while immediately releasing all MediaStreamTracks on every stop/cancel/blur/
 * visibility/pointer-loss/disconnect trigger.
 */

import {
  VOICE_REQUEST_MIC_OFF_EVENT,
  publishVoiceChromeSnapshot,
  type VoiceMicState,
} from './voice-events.js';
import {
  registerVoiceTeardownHandler,
  type VoiceTeardownReason,
} from './voice-controller-loader.js';
import {
  BrowserVoiceAudioEngine,
  VoiceAudioError,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
} from './voice-audio.js';
import {
  VoiceWSClient,
  type VoiceCloseInfo,
  type VoiceConnectionState,
  type VoiceWSClientOptions,
} from './voice-ws-client.js';
import type {
  AudioFrame,
  CaptionUpdateMessage,
  InputDisposition,
  InputEndReason,
  PlaybackCursor,
  PlaybackEndMessage,
  PlaybackStartMessage,
  ReplyCardMessage,
  ServerVoiceMessage,
  ToolResultMessage,
} from './voice-protocol.js';

export type VoiceErrorKind =
  | 'permission_denied'
  | 'unsupported_hardware'
  | 'transport'
  | 'protocol';

export interface VoiceErrorBanner {
  readonly kind: VoiceErrorKind;
  readonly message: string;
  readonly recoverable: boolean;
}

export interface VoiceCaptionEntry {
  readonly spanId: string;
  readonly speaker: 'user' | 'assistant';
  readonly text: string;
  readonly final: boolean;
  readonly interrupted: boolean;
  readonly seq: number;
}

export interface VoiceControllerState {
  readonly micState: VoiceMicState;
  readonly connectionState: VoiceConnectionState;
  readonly sessionId: string | null;
  readonly epoch: number;
  readonly playbackActive: boolean;
  readonly error: VoiceErrorBanner | null;
  readonly replyCards: readonly ReplyCardMessage[];
  readonly receipts: readonly ToolResultMessage[];
  readonly captions: readonly VoiceCaptionEntry[];
}

export type VoiceControllerListener = (state: VoiceControllerState) => void;

export interface VoiceControllerOptions {
  readonly audioEngine?: VoiceAudioEngine;
  readonly wsOptions?: VoiceWSClientOptions;
}

const MAX_CAPTIONS = 30;
const MAX_RECEIPTS = 30;

export class VoiceController {
  private readonly audioEngine: VoiceAudioEngine;
  private readonly wsClient: VoiceWSClient;
  private readonly listeners = new Set<VoiceControllerListener>();

  private micState: VoiceMicState = 'mic_off';
  private connectionState: VoiceConnectionState = 'disconnected';
  private playbackActive = false;
  private error: VoiceErrorBanner | null = null;

  private replyCards: ReplyCardMessage[] = [];
  private displayedCardIds = new Set<string>();
  private receipts: ToolResultMessage[] = [];
  private captions: VoiceCaptionEntry[] = [];

  // Capture tracking
  private captureToken = 0;
  private acquiringMic = false;
  private activeStream: MediaStream | null = null;
  private detachTrackEndedListeners: Array<() => void> = [];
  private activeCaptureSession: VoiceAudioCaptureSession | null = null;
  private activeUtteranceId: string | null = null;
  private activeInputStreamId = 0;
  private nextStreamId = 1;
  private nextUtteranceCounter = 1;
  private inputSequence = 0;
  private inputStartSent = false;

  // Playback cursor tracking
  private activePlaybackId: string | null = null;
  private activePlaybackGeneration = 0;
  private lastAckedSeq = -1;
  private committedSeq = -1;
  private bufferedSeq = -1;
  private playbackEndReceived = false;
  private playbackLastSentSeq = -1;
  private completedPlaybackIds: string[] = [];
  private supersededPlaybackIds: string[] = [];

  private globalListenersAttached = false;

  constructor(options: VoiceControllerOptions = {}) {
    this.audioEngine = options.audioEngine ?? new BrowserVoiceAudioEngine();
    this.wsClient = new VoiceWSClient(
      {
        onStateChange: (state) => {
          this.connectionState = state;
          this.notify();
        },
        onReady: () => {
          this.error = null;
          this.notify();
        },
        onControlMessage: (msg) => this.handleControlMessage(msg),
        onPlaybackFrame: (frame) => this.handlePlaybackFrame(frame),
        onClose: (info) => this.handleTransportClose(info),
        onProtocolError: (err) => {
          this.error = {
            kind: 'protocol',
            message: err.message,
            recoverable: true,
          };
          this.notify();
        },
      },
      options.wsOptions
    );
    this.attachGlobalListeners();
  }

  getState(): VoiceControllerState {
    return {
      micState: this.micState,
      connectionState: this.connectionState,
      sessionId: this.wsClient.currentSessionId,
      epoch: this.wsClient.currentEpoch,
      playbackActive: this.playbackActive,
      error: this.error,
      replyCards: this.replyCards,
      receipts: this.receipts,
      captions: this.captions,
    };
  }

  subscribe(listener: VoiceControllerListener): () => void {
    this.listeners.add(listener);
    listener(this.getState());
    return () => {
      this.listeners.delete(listener);
    };
  }

  /** Connects (or reconnects) the WebSocket without starting microphone capture. */
  async connect(): Promise<void> {
    this.error = null;
    this.notify();
    try {
      await this.wsClient.connect(this.buildPlaybackCursor());
    } catch (err) {
      if (!this.error) {
        this.error = {
          kind: 'transport',
          message: err instanceof Error ? err.message : 'Unable to connect to Voice Mode.',
          recoverable: true,
        };
        this.notify();
      }
    }
  }

  /**
   * Starts push-to-talk capture after explicit user activation (pointer hold
   * or focused button Space/Enter). Transitions Mic off -> On device -> Sending.
   */
  async beginPushToTalk(): Promise<void> {
    if (this.micState !== 'mic_off' || this.acquiringMic) return;

    const token = ++this.captureToken;
    this.error = null;
    this.acquiringMic = true;

    // Barge-in: flush active playback immediately when the user presses PTT.
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback('user_ptt_barge_in');
    }

    // 1. Acquire microphone locally first -> On device (no outbound frames yet).
    let stream: MediaStream;
    try {
      stream = await this.audioEngine.acquireMicrophone();
    } catch (err) {
      this.acquiringMic = false;
      if (token !== this.captureToken) return;
      const audioErr =
        err instanceof VoiceAudioError
          ? err
          : new VoiceAudioError('unsupported_hardware', String(err));
      this.error = {
        kind: audioErr.code === 'permission_denied' ? 'permission_denied' : 'unsupported_hardware',
        message: audioErr.message,
        recoverable: true,
      };
      this.micState = 'mic_off';
      this.notify();
      return;
    }

    this.acquiringMic = false;

    // Guard against cancellation/release/blur while getUserMedia was pending.
    if (token !== this.captureToken) {
      this.audioEngine.stopMediaStream(stream);
      return;
    }

    this.activeStream = stream;
    this.attachTrackEndedListeners(stream, token);
    this.micState = 'on_device';
    this.notify();

    // 2. Ensure WebSocket session is connected and ready.
    try {
      await this.wsClient.connect(this.buildPlaybackCursor());
    } catch (err) {
      if (token !== this.captureToken) {
        this.audioEngine.stopMediaStream(stream);
        return;
      }
      this.stopCapture('transport_lost', 'discard');
      if (!this.error) {
        this.error = {
          kind: 'transport',
          message: err instanceof Error ? err.message : 'Voice connection unavailable.',
          recoverable: true,
        };
        this.notify();
      }
      return;
    }

    if (token !== this.captureToken) {
      this.audioEngine.stopMediaStream(stream);
      return;
    }

    // 3. Start same-origin AudioWorklet capture and send input.start -> Sending.
    const utteranceId = `utt_${Date.now().toString(36)}_${this.nextUtteranceCounter++}`;
    const streamId = this.nextStreamId++;
    this.activeUtteranceId = utteranceId;
    this.activeInputStreamId = streamId;
    this.inputSequence = 0;
    this.inputStartSent = false;

    try {
      const captureSession = await this.audioEngine.startCaptureWorklet(
        stream,
        this.wsClient.audioFormat,
        (pcm) => {
          // Drop any frame if capture was cancelled or transport closed.
          if (token !== this.captureToken || this.micState !== 'sending') return;
          const sent = this.wsClient.sendInputFrame(streamId, this.inputSequence++, pcm, false);
          if (!sent) {
            this.stopCapture('transport_lost', 'discard');
          }
        }
      );

      if (token !== this.captureToken) {
        captureSession.stop();
        return;
      }

      this.activeCaptureSession = captureSession;
    } catch (err) {
      if (token !== this.captureToken) {
        this.audioEngine.stopMediaStream(stream);
        return;
      }
      this.stopCapture('cancel', 'discard');
      this.error = {
        kind: 'unsupported_hardware',
        message: err instanceof Error ? err.message : 'Failed to initialize audio capture.',
        recoverable: true,
      };
      this.notify();
      return;
    }

    const started = this.wsClient.sendInputStart(utteranceId, streamId);
    if (!started) {
      this.stopCapture('transport_lost', 'discard');
      return;
    }
    this.inputStartSent = true;
    this.micState = 'sending';
    this.wsClient.sendActivityUpdate('talking', 'sending', '/voice');
    this.notify();
  }

  /** Ends an active push-to-talk hold with an explicit commit or discard disposition. */
  endPushToTalk(reason: InputEndReason, disposition: InputDisposition): void {
    this.stopCapture(reason, disposition);
  }

  /** Cancels any active capture (e.g. view unmount, blur, visibility loss). */
  cancelActiveInput(reason: InputEndReason = 'focus_lost'): void {
    this.stopCapture(reason, 'discard');
  }

  /** Explicit Mic off action: stops capture immediately while preserving pending replies/cards. */
  micOff(): void {
    this.stopCapture('stop', 'discard');
    if (this.playbackActive) {
      this.interruptPlayback('mic_off');
    }
  }

  /**
   * Single idempotent teardown path for all 12 stop/cancel/interrupt triggers.
   * Synchronously transitions micState -> mic_off and releases all MediaStreamTracks.
   */
  stopCapture(reason: InputEndReason, disposition: InputDisposition): void {
    const hadActivity =
      this.micState !== 'mic_off' ||
      this.activeCaptureSession !== null ||
      this.activeStream !== null;

    // Advance token first so any in-flight getUserMedia/worklet promise discards its stream.
    this.captureToken++;
    this.acquiringMic = false;
    this.clearTrackEndedListeners();

    const captureSession = this.activeCaptureSession;
    const stream = this.activeStream;
    const utteranceId = this.activeUtteranceId;
    const streamId = this.activeInputStreamId;
    const inputStarted = this.inputStartSent;

    this.activeCaptureSession = null;
    this.activeStream = null;
    this.activeUtteranceId = null;
    this.activeInputStreamId = 0;
    this.inputSequence = 0;
    this.inputStartSent = false;
    this.micState = 'mic_off';

    // Immediately stop every MediaStreamTrack and disconnect worklet nodes.
    if (captureSession) {
      captureSession.stop();
    } else if (stream) {
      this.audioEngine.stopMediaStream(stream);
    }

    // Send input.end + activity.update when the transport is still open.
    if (inputStarted && utteranceId && streamId >= 1 && reason !== 'transport_lost') {
      const effectiveDisposition: InputDisposition = reason === 'cancel' ? 'discard' : disposition;
      this.wsClient.sendInputEnd(utteranceId, streamId, effectiveDisposition, reason);
      this.wsClient.sendActivityUpdate('active', 'mic_off');
    }

    if (hadActivity) {
      this.notify();
    }
  }

  /** Marks a reply card as displayed once when rendered by <scion-page-voice>. */
  markCardDisplayed(messageId: string): void {
    if (this.displayedCardIds.has(messageId)) return;
    this.displayedCardIds.add(messageId);
    this.wsClient.sendCardAction(messageId, 'displayed');
  }

  /**
   * Selects a reply card: flushes local playback immediately so stale audio
   * stops within one render quantum before sending card.action("selected").
   */
  selectCard(messageId: string): void {
    if (this.playbackActive && this.activePlaybackGeneration >= 1) {
      this.interruptPlayback('card_selected');
    }
    this.wsClient.sendCardAction(messageId, 'selected');
  }

  /** Dismisses a reply card locally and notifies the Hub. */
  dismissCard(messageId: string): void {
    this.replyCards = this.replyCards.filter((c) => c.message_id !== messageId);
    this.wsClient.sendCardAction(messageId, 'dismissed');
    this.notify();
  }

  /** Tears down controller on logout/auth-expiry or tab unload. */
  teardown(reason: VoiceTeardownReason): void {
    this.stopCapture('stop', 'discard');
    this.audioEngine.flushPlayback(this.activePlaybackGeneration + 1);
    this.playbackActive = false;

    if (reason === 'account_teardown') {
      this.wsClient.resetSession();
      this.audioEngine.dispose();
      this.replyCards = [];
      this.displayedCardIds.clear();
      this.receipts = [];
      this.captions = [];
      this.error = null;
      this.activePlaybackId = null;
      this.activePlaybackGeneration = 0;
      this.lastAckedSeq = -1;
      this.committedSeq = -1;
      this.bufferedSeq = -1;
      this.completedPlaybackIds = [];
      this.supersededPlaybackIds = [];
      this.notify();
    } else {
      this.wsClient.close('client_exit', 'unload');
      this.audioEngine.dispose();
    }
  }

  /** Removes global window/document listeners (used in unit tests). */
  destroyForTests(): void {
    this.teardown('account_teardown');
    this.detachGlobalListeners();
  }

  private interruptPlayback(reason: string): void {
    const gen = this.activePlaybackGeneration;
    const playbackId = this.activePlaybackId;
    const nextMinGen = gen + 1;

    this.audioEngine.flushPlayback(nextMinGen);
    this.wsClient.fencePlaybackGeneration(nextMinGen);
    this.playbackActive = false;

    if (playbackId && gen >= 1) {
      this.wsClient.ackPlayback(playbackId, gen, this.lastAckedSeq, 'interrupted', 0);
      this.wsClient.sendSessionCancel(gen, reason, playbackId);
      if (!this.supersededPlaybackIds.includes(playbackId)) {
        this.supersededPlaybackIds.push(playbackId);
      }
    }
    this.notify();
  }

  private handleControlMessage(msg: ServerVoiceMessage): void {
    switch (msg.type) {
      case 'tool.result':
        this.receipts = [msg, ...this.receipts].slice(0, MAX_RECEIPTS);
        this.notify();
        break;

      case 'reply.card': {
        const existingIdx = this.replyCards.findIndex((c) => c.message_id === msg.message_id);
        const next = [...this.replyCards];
        if (existingIdx >= 0) {
          next[existingIdx] = msg;
        } else {
          next.push(msg);
        }
        next.sort((a, b) => a.arrival_seq - b.arrival_seq);
        this.replyCards = next;
        this.notify();
        break;
      }

      case 'playback.start':
        this.handlePlaybackStart(msg);
        break;

      case 'playback.end':
        this.handlePlaybackEnd(msg);
        break;

      case 'caption.update':
        this.handleCaptionUpdate(msg);
        break;

      case 'session.error':
        this.error = {
          kind: 'protocol',
          message: msg.message,
          recoverable: msg.recoverable,
        };
        this.notify();
        break;

      default:
        break;
    }
  }

  private handlePlaybackStart(msg: PlaybackStartMessage): void {
    if (msg.generation < this.activePlaybackGeneration) return;
    if (msg.generation > this.activePlaybackGeneration) {
      this.audioEngine.flushPlayback(msg.generation);
    }
    this.activePlaybackId = msg.playback_id;
    this.activePlaybackGeneration = msg.generation;
    this.lastAckedSeq = msg.start_seq - 1;
    this.committedSeq = msg.start_seq - 1;
    this.bufferedSeq = msg.start_seq - 1;
    this.playbackEndReceived = false;
    this.playbackLastSentSeq = -1;
    this.playbackActive = true;
    this.notify();
  }

  private handlePlaybackFrame(frame: AudioFrame): void {
    if (frame.generation < this.activePlaybackGeneration) return;
    if (frame.sequence > this.bufferedSeq) {
      this.bufferedSeq = frame.sequence;
    }
    const playbackId = this.activePlaybackId;
    if (!playbackId) return;

    void this.audioEngine.enqueuePlaybackFrame(
      frame.generation,
      frame.sequence,
      frame.payload,
      this.wsClient.audioFormat,
      (renderedGen, renderedSeq) => this.handleFrameRendered(playbackId, renderedGen, renderedSeq)
    );
  }

  private handlePlaybackEnd(msg: PlaybackEndMessage): void {
    if (msg.generation < this.activePlaybackGeneration) return;
    this.playbackEndReceived = true;
    this.playbackLastSentSeq = msg.last_sent_seq;

    if (msg.reason !== 'generated') {
      this.audioEngine.flushPlayback(msg.generation + 1);
      this.playbackActive = false;
      this.notify();
      return;
    }

    // If all frames were already rendered (or 0 frames), emit completed ack now.
    if (this.lastAckedSeq >= msg.last_sent_seq) {
      this.completePlayback(msg.playback_id, msg.generation, msg.last_sent_seq);
    }
  }

  private handleFrameRendered(playbackId: string, generation: number, seq: number): void {
    if (playbackId !== this.activePlaybackId || generation < this.activePlaybackGeneration) {
      return;
    }
    if (seq > this.committedSeq) this.committedSeq = seq;
    if (seq > this.lastAckedSeq) this.lastAckedSeq = seq;

    if (this.playbackEndReceived && seq >= this.playbackLastSentSeq) {
      this.completePlayback(playbackId, generation, seq);
      return;
    }

    this.wsClient.ackPlayback(playbackId, generation, seq, 'progress', 1);
  }

  private completePlayback(playbackId: string, generation: number, seq: number): void {
    this.wsClient.ackPlayback(playbackId, generation, seq, 'completed', 1);
    if (!this.completedPlaybackIds.includes(playbackId)) {
      this.completedPlaybackIds.push(playbackId);
    }
    this.playbackActive = false;
    this.notify();
  }

  private handleCaptionUpdate(msg: CaptionUpdateMessage): void {
    const idx = this.captions.findIndex((c) => c.spanId === msg.span_id);
    const entry: VoiceCaptionEntry = {
      spanId: msg.span_id,
      speaker: msg.speaker,
      text: msg.text,
      final: msg.final,
      interrupted: Boolean(msg.interrupted),
      seq: msg.seq,
    };
    const next = [...this.captions];
    if (idx >= 0) {
      next[idx] = entry;
    } else {
      next.push(entry);
    }
    this.captions = next.slice(-MAX_CAPTIONS);
    this.notify();
  }

  private handleTransportClose(info: VoiceCloseInfo): void {
    // Transport loss stops capture immediately, discards outbound audio,
    // preserves pending replies/cards, and requires explicit reactivation.
    this.stopCapture('transport_lost', 'discard');
    if (this.playbackActive) {
      this.audioEngine.flushPlayback(this.activePlaybackGeneration + 1);
      this.playbackActive = false;
    }
    if (info.protocolCode !== 'client_exit') {
      this.error = {
        kind: 'transport',
        message: info.userMessage,
        recoverable: !info.terminal,
      };
    }
    this.notify();
  }

  private buildPlaybackCursor(): PlaybackCursor | undefined {
    if (!this.wsClient.currentSessionId) return undefined;
    return {
      ...(this.activePlaybackId ? { playback_id: this.activePlaybackId } : {}),
      ...(this.activePlaybackGeneration >= 1 ? { generation: this.activePlaybackGeneration } : {}),
      last_acked_seq: this.lastAckedSeq,
      committed_seq: Math.max(this.lastAckedSeq, this.committedSeq),
      buffered_seq: Math.max(this.lastAckedSeq, this.committedSeq, this.bufferedSeq),
      ...(this.completedPlaybackIds.length > 0
        ? { completed_ids: [...this.completedPlaybackIds] }
        : {}),
      ...(this.supersededPlaybackIds.length > 0
        ? { superseded_ids: [...this.supersededPlaybackIds] }
        : {}),
    };
  }

  private notify(): void {
    const snapshot = this.getState();
    publishVoiceChromeSnapshot({
      micState: snapshot.micState,
      pendingReplyCount: snapshot.replyCards.length,
      playbackActive: snapshot.playbackActive,
    });
    for (const listener of this.listeners) {
      listener(snapshot);
    }
  }

  private readonly handleWindowBlur = (): void => {
    if (this.micState !== 'mic_off') {
      this.stopCapture('focus_lost', 'discard');
    }
  };

  private readonly handleVisibilityChange = (): void => {
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
      if (this.micState !== 'mic_off') {
        this.stopCapture('focus_lost', 'discard');
      }
    }
  };

  private readonly handleRequestMicOff = (): void => {
    this.micOff();
  };

  private readonly handleWindowKeyDown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape' && this.micState !== 'mic_off') {
      this.stopCapture('cancel', 'discard');
    }
  };

  private attachTrackEndedListeners(stream: MediaStream, token: number): void {
    this.clearTrackEndedListeners();
    const tracks =
      typeof stream.getAudioTracks === 'function'
        ? stream.getAudioTracks()
        : typeof stream.getTracks === 'function'
          ? stream.getTracks()
          : [];
    for (const track of tracks) {
      if (typeof track.addEventListener !== 'function') continue;
      const onEnded = (): void => {
        if (token === this.captureToken && this.micState !== 'mic_off') {
          this.cancelActiveInput('focus_lost');
        }
      };
      track.addEventListener('ended', onEnded);
      this.detachTrackEndedListeners.push(() => {
        track.removeEventListener?.('ended', onEnded);
      });
    }
  }

  private clearTrackEndedListeners(): void {
    for (const detach of this.detachTrackEndedListeners) {
      detach();
    }
    this.detachTrackEndedListeners = [];
  }

  private attachGlobalListeners(): void {
    if (this.globalListenersAttached || typeof window === 'undefined') return;
    this.globalListenersAttached = true;
    window.addEventListener('blur', this.handleWindowBlur);
    window.addEventListener('keydown', this.handleWindowKeyDown);
    window.addEventListener(VOICE_REQUEST_MIC_OFF_EVENT, this.handleRequestMicOff);
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.handleVisibilityChange);
    }
  }

  private detachGlobalListeners(): void {
    if (!this.globalListenersAttached || typeof window === 'undefined') return;
    this.globalListenersAttached = false;
    window.removeEventListener('blur', this.handleWindowBlur);
    window.removeEventListener('keydown', this.handleWindowKeyDown);
    window.removeEventListener(VOICE_REQUEST_MIC_OFF_EVENT, this.handleRequestMicOff);
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.handleVisibilityChange);
    }
  }
}

let singletonController: VoiceController | null = null;

/** Returns the app-shell singleton VoiceController (created lazily on first access). */
export function getVoiceController(options?: VoiceControllerOptions): VoiceController {
  if (!singletonController) {
    singletonController = new VoiceController(options);
  }
  registerVoiceTeardownHandler(teardownVoiceController);
  return singletonController;
}

/** Synchronously tears down the singleton controller (called via voice-controller-loader.ts). */
export function teardownVoiceController(reason: VoiceTeardownReason): void {
  if (!singletonController) return;
  singletonController.teardown(reason);
  if (reason === 'account_teardown') {
    singletonController.destroyForTests();
    singletonController = null;
  }
}

registerVoiceTeardownHandler(teardownVoiceController);
