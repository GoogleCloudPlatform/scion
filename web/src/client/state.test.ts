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
 * Tests for StateManager SSE subject routing.
 *
 * Human-to-human DMs have no project, so the hub fans their typing events out
 * on `user.{userId}.chat.typing`. Routing that subject to
 * `chat-message-received` (as every user-scoped chat subject once was) makes
 * the thread refetch history and never show a typing indicator.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { StateManager } from './state.js';

/** Feed a subject/data pair through the SSE update path. */
function emit(sm: StateManager, subject: string, data: unknown): void {
  (sm as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }).handleUpdate({
    subject,
    data,
  });
}

describe('StateManager project chat subjects', () => {
  it('routes project.{id}.chat.thread_group to chat-thread-group-updated (ptone/scion#4424)', () => {
    const sm = new StateManager();
    const groups = vi.fn();
    const topic = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-thread-group-updated', groups);
    sm.addEventListener('chat-topic-updated', topic);
    sm.addEventListener('chat-message-received', message);

    const group = { id: 'g1', projectId: 'p1', name: 'Release', threads: [] };
    emit(sm, 'project.p1.chat.thread_group', { action: 'created', group });

    expect(topic).not.toHaveBeenCalled();
    expect(message).not.toHaveBeenCalled();
    expect(groups).toHaveBeenCalledTimes(1);
    const detail = (groups.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual({ projectId: 'p1', action: 'created', group });
  });

  it('routes project.{id}.chat.participant to chat-participant-updated', () => {
    const sm = new StateManager();
    const participants = vi.fn();
    const topic = vi.fn();
    sm.addEventListener('chat-participant-updated', participants);
    sm.addEventListener('chat-topic-updated', topic);

    const payload = {
      conversationId: 'conv-1',
      projectId: 'p1',
      topicKey: 'topic-1',
      principalKind: 'agent',
      principalId: 'agent-1',
      action: 'removed',
    };
    emit(sm, 'project.p1.chat.participant', payload);

    expect(topic).not.toHaveBeenCalled();
    expect(participants).toHaveBeenCalledTimes(1);
    const detail = (participants.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(payload);
  });
});

describe('StateManager user-scoped chat subjects', () => {
  it('routes user.{id}.chat.typing to chat-typing-received', () => {
    const sm = new StateManager();
    const typing = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-typing-received', typing);
    sm.addEventListener('chat-message-received', message);

    const data = { threadId: 'dm:user:a:user:b', userId: 'a', displayName: 'Ada' };
    emit(sm, 'user.b.chat.typing', data);

    expect(message).not.toHaveBeenCalled();
    expect(typing).toHaveBeenCalledTimes(1);
    const detail = (typing.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(data);
  });

  it('still routes user.{id}.chat.dm to chat-message-received', () => {
    const sm = new StateManager();
    const typing = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-typing-received', typing);
    sm.addEventListener('chat-message-received', message);

    emit(sm, 'user.b.chat.dm', { threadId: 'dm:user:a:user:b', id: 'm1' });

    expect(typing).not.toHaveBeenCalled();
    expect(message).toHaveBeenCalledTimes(1);
  });

  it('routes user.{id}.chat.scheduled to chat-scheduled-updated, never as a message', () => {
    const sm = new StateManager();
    const scheduled = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-scheduled-updated', scheduled);
    sm.addEventListener('chat-message-received', message);

    const data = { action: 'created', scheduledMessage: { id: 's1', conversationKey: 't1' } };
    emit(sm, 'user.b.chat.scheduled', data);

    expect(message).not.toHaveBeenCalled();
    expect(scheduled).toHaveBeenCalledTimes(1);
    const detail = (scheduled.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(data);
  });

  it('routes user.{id}.chat.stars to chat-stars-updated, never as a message', () => {
    const sm = new StateManager();
    const stars = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-stars-updated', stars);
    sm.addEventListener('chat-message-received', message);

    emit(sm, 'user.b.chat.stars', { action: 'changed' });

    expect(message).not.toHaveBeenCalled();
    expect(stars).toHaveBeenCalledTimes(1);
    const detail = (stars.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual({ action: 'changed' });
  });

  it('routes user.{id}.send-progress to chat-send-progress, never as a message', () => {
    const sm = new StateManager();
    const progress = vi.fn();
    const message = vi.fn();
    sm.addEventListener('chat-send-progress', progress);
    sm.addEventListener('chat-message-received', message);

    const payload = {
      conversationKey: 'topic-1',
      idempotencyKey: 'idem-1',
      stage: 'resuming',
    };
    emit(sm, 'user.b.send-progress', payload);

    expect(message).not.toHaveBeenCalled();
    expect(progress).toHaveBeenCalledTimes(1);
    const detail = (progress.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(payload);
  });

  it('routes user.{id}.voice.memory to voice-memory-updated, never as a message', () => {
    const sm = new StateManager();
    const memory = vi.fn();
    const message = vi.fn();
    sm.addEventListener('voice-memory-updated', memory);
    sm.addEventListener('chat-message-received', message);

    const payload = { user_id: 'b', memory_version: 4, reason: 'updated' };
    emit(sm, 'user.b.voice.memory', payload);

    expect(message).not.toHaveBeenCalled();
    expect(memory).toHaveBeenCalledTimes(1);
    const detail = (memory.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(payload);
  });

  it('routes user.{id}.chat.decision.updated to decision-updated, never as a message', () => {
    const sm = new StateManager();
    const choice = vi.fn();
    const message = vi.fn();
    sm.addEventListener('decision-updated', choice);
    sm.addEventListener('chat-message-received', message);

    const data = { messageId: 'm1', threadId: 'dm:agent:a:user:b', decision: { rowId: 'r1' } };
    emit(sm, 'user.b.chat.decision.updated', data);

    expect(message).not.toHaveBeenCalled();
    expect(choice).toHaveBeenCalledTimes(1);
    const detail = (choice.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(data);
  });

  it('routes project.{id}.chat.decision.updated to decision-updated with the project id', () => {
    const sm = new StateManager();
    const choice = vi.fn();
    const message = vi.fn();
    sm.addEventListener('decision-updated', choice);
    sm.addEventListener('chat-message-received', message);

    const data = { messageId: 'm1', threadId: 'topic-1', decision: { rowId: 'r1' } };
    emit(sm, 'project.p1.chat.decision.updated', data);

    expect(message).not.toHaveBeenCalled();
    expect(choice).toHaveBeenCalledTimes(1);
    const detail = (choice.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual({ projectId: 'p1', ...data });
  });
});

/**
 * DM messages and read-state changes are published on the caller's own
 * `user.{id}.chat.*` subjects. They must be subscribed in every scope, so a
 * DM raises a popup and moves the unread badge on any page.
 */
describe('StateManager own chat subject', () => {
  const subjectsFor = (
    sm: StateManager,
    scope: Parameters<StateManager['setScope']>[0]
  ): string[] =>
    (sm as unknown as { subjectsForScope(s: unknown): string[] }).subjectsForScope(scope);

  it('marks a message on the own subject as delivered to the user', () => {
    const sm = new StateManager();
    const message = vi.fn();
    sm.addEventListener('chat-message-received', message);

    emit(sm, 'user.b.chat.dm', { threadId: 'dm:user:a:user:b', id: 'm1' });

    const detail = (message.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual({
      threadId: 'dm:user:a:user:b',
      id: 'm1',
      deliveredToUser: true,
    });
  });

  it('routes the per-user notification subject to notification-created only', () => {
    const sm = new StateManager();
    const created = vi.fn();
    const message = vi.fn();
    sm.addEventListener('notification-created', created);
    sm.addEventListener('chat-message-received', message);

    const data = { id: 'n1', status: 'SCHEDULE_BLOCKED' };
    emit(sm, 'user.b.notification', data);

    expect(created).toHaveBeenCalledTimes(1);
    const detail = (created.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(data);
    expect(message).not.toHaveBeenCalled();
  });

  it('routes the per-user inbox subject to inbox-changed only', () => {
    const sm = new StateManager();
    const inboxChanged = vi.fn();
    const created = vi.fn();
    sm.addEventListener('inbox-changed', inboxChanged);
    sm.addEventListener('notification-created', created);

    const data = { category: 'pending_secrets' };
    emit(sm, 'user.b.inbox', data);

    expect(inboxChanged).toHaveBeenCalledTimes(1);
    const detail = (inboxChanged.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual(data);
    expect(created).not.toHaveBeenCalled();
  });

  it('ignores removed unscoped notification subjects', () => {
    const sm = new StateManager();
    const created = vi.fn();
    sm.addEventListener('notification-created', created);

    emit(sm, 'notification.created', { id: 'notif-2', status: 'COMPLETED' });

    expect(created).not.toHaveBeenCalled();
  });

  it('raises no legacy user-message-created event for user-message subjects', () => {
    const sm = new StateManager();
    const legacy = vi.fn();
    const message = vi.fn();
    sm.addEventListener('user-message-created', legacy);
    sm.addEventListener('chat-message-received', message);

    emit(sm, 'project.p1.user.message', { id: 'm1' });
    emit(sm, 'project.p1.chat.message', { id: 'm2', threadId: 't1' });

    expect(legacy).not.toHaveBeenCalled();
    expect(message).toHaveBeenCalledTimes(1);
  });

  it('subscribes to the own chat and notification subjects in every view scope', () => {
    const sm = new StateManager();
    expect(subjectsFor(sm, { type: 'dashboard' })).not.toContain('user.me.chat.>');

    sm.setCurrentUserId('me');

    const scopes: Parameters<StateManager['setScope']>[0][] = [
      { type: 'dashboard' },
      { type: 'profile' },
      { type: 'project', projectId: 'p1' },
      { type: 'agent-detail', projectId: 'p1', agentId: 'a1' },
      { type: 'brokers-list' },
      { type: 'broker-detail', brokerId: 'b1' },
      { type: 'chat', spaceIds: ['p1'], userId: 'me' },
    ];
    for (const scope of scopes) {
      const subjects = subjectsFor(sm, scope);
      expect(subjects).toContain('user.me.chat.>');
      expect(subjects).toContain('user.me.notification');
      expect(subjects).toContain('user.me.inbox');
      expect(subjects).toContain('user.me.send-progress');
      expect(subjects).not.toContain('notification.>');
    }
  });

  it('lists the own chat subject once in chat scope', () => {
    const sm = new StateManager();
    sm.setCurrentUserId('me');
    const subjects = subjectsFor(sm, { type: 'chat', spaceIds: ['p1'], userId: 'me' });
    expect(subjects.filter((s) => s === 'user.me.chat.>')).toHaveLength(1);
    expect(subjects).toContain('project.p1.presence');
  });

  it('dispatches user-presence-updated for project.<projectId>.presence SSE updates', () => {
    const sm = new StateManager();
    const onPresence = vi.fn();
    sm.addEventListener('user-presence-updated', onPresence);
    (sm as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }).handleUpdate({
      subject: 'project.proj-42.presence',
      data: { userId: 'user-a', state: 'active' },
    });
    expect(onPresence).toHaveBeenCalledTimes(1);
    const detail = (onPresence.mock.calls[0]?.[0] as CustomEvent).detail as {
      data: { projectId: string; userId: string; state: string };
    };
    expect(detail.data).toEqual({ projectId: 'proj-42', userId: 'user-a', state: 'active' });
  });
});

describe('StateManager profile scope', () => {
  const subjectsFor = (
    sm: StateManager,
    scope: Parameters<StateManager['setScope']>[0]
  ): string[] =>
    (sm as unknown as { subjectsForScope(s: unknown): string[] }).subjectsForScope(scope);

  it('subscribes to project.>, user.<id>.chat.>, user.<id>.notification, and user.<id>.send-progress for profile scope', () => {
    const sm = new StateManager();
    expect(subjectsFor(sm, { type: 'profile', userId: 'u-1' })).toEqual([
      'project.>',
      'user.u-1.chat.>',
      'user.u-1.notification',
      'user.u-1.inbox',
      'user.u-1.send-progress',
      'user.u-1.voice.memory',
      'user.u-1.voice.proactive',
    ]);

    sm.setCurrentUserId('u-1');
    const deduped = subjectsFor(sm, { type: 'profile', userId: 'u-1' });
    expect(deduped.filter((s) => s === 'user.u-1.chat.>')).toHaveLength(1);
  });

  it('adds user.<id>.chat.>, user.<id>.notification, and user.<id>.send-progress when setCurrentUserId arrives after setScope and dedupes identical scopes', () => {
    const sm = new StateManager();
    const connect = vi.fn();
    (sm as unknown as { sseClient: { connect: (s: string[]) => void } }).sseClient.connect =
      connect;

    sm.setScope({ type: 'profile' });
    expect(connect).toHaveBeenCalledTimes(1);
    expect(connect).toHaveBeenLastCalledWith(['project.>']);

    sm.setCurrentUserId('u-2');
    expect(connect).toHaveBeenCalledTimes(2);
    expect(connect).toHaveBeenLastCalledWith([
      'project.>',
      'user.u-2.chat.>',
      'user.u-2.notification',
      'user.u-2.inbox',
      'user.u-2.send-progress',
      'user.u-2.voice.memory',
      'user.u-2.voice.proactive',
    ]);

    sm.setScope({ type: 'profile', userId: 'u-2' });
    const gen = sm.scopeGeneration;
    sm.setScope({ type: 'profile', userId: 'u-2' });
    expect(sm.scopeGeneration).toBe(gen);
  });

  it('reconnects broker scopes with user.<id>.notification and user.<id>.send-progress once currentUserId is set', () => {
    const sm = new StateManager();
    const connect = vi.fn();
    (sm as unknown as { sseClient: { connect: (s: string[]) => void } }).sseClient.connect =
      connect;

    sm.setScope({ type: 'brokers-list' });
    expect(connect).toHaveBeenLastCalledWith(['broker.>']);

    sm.setCurrentUserId('u-3');
    expect(connect).toHaveBeenLastCalledWith([
      'broker.>',
      'user.u-3.chat.>',
      'user.u-3.notification',
      'user.u-3.inbox',
      'user.u-3.send-progress',
      'user.u-3.voice.memory',
      'user.u-3.voice.proactive',
    ]);
  });

  it('dispatches voice-proactive-wake for user.<id>.voice.proactive SSE updates', () => {
    const sm = new StateManager();
    const wake = vi.fn();
    sm.addEventListener('voice-proactive-wake', wake);
    (sm as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }).handleUpdate({
      subject: 'user.u-1.voice.proactive',
      data: { kind: 'update_changed', cursor_seq: 42 },
    });
    expect(wake).toHaveBeenCalledTimes(1);
    const detail = (wake.mock.calls[0]?.[0] as CustomEvent).detail as { data: unknown };
    expect(detail.data).toEqual({ kind: 'update_changed', cursor_seq: 42 });
  });
});

describe('StateManager agent-feed scope', () => {
  const subjectsFor = (
    sm: StateManager,
    scope: Parameters<StateManager['setScope']>[0]
  ): string[] =>
    (sm as unknown as { subjectsForScope(s: unknown): string[] }).subjectsForScope(scope);

  it('subscribes the agent-feed scope to exactly the cross-project agent subject', () => {
    const sm = new StateManager();
    expect(subjectsFor(sm, { type: 'agent-feed' })).toEqual(['project.*.agent.>']);

    sm.setCurrentUserId('me');

    // No own chat subject: the view connection already holds it.
    expect(subjectsFor(sm, { type: 'agent-feed' })).toEqual(['project.*.agent.>']);
  });

  it('treats a repeated agent-feed scope as unchanged', () => {
    const sm = new StateManager();
    const connect = vi.fn();
    (sm as unknown as { sseClient: { connect: (s: string[]) => void } }).sseClient.connect =
      connect;

    sm.setScope({ type: 'agent-feed' });
    const generation = sm.scopeGeneration;
    sm.setScope({ type: 'agent-feed' });

    expect(sm.scopeGeneration).toBe(generation);
    expect(connect).toHaveBeenCalledTimes(1);
    expect(connect).toHaveBeenCalledWith(['project.*.agent.>']);
  });
});

describe('StateManager resync on a stale SSE reconnect', () => {
  /** Minimal EventSource stand-in; happy-dom does not implement it. */
  class FakeEventSource extends EventTarget {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    static readonly CLOSED = 2;
    static instances: FakeEventSource[] = [];
    readyState = FakeEventSource.CONNECTING;
    onopen: ((ev: Event) => void) | null = null;
    onerror: ((ev: Event) => void) | null = null;
    constructor(readonly url: string) {
      super();
      FakeEventSource.instances.push(this);
    }
    close(): void {
      this.readyState = FakeEventSource.CLOSED;
    }
    open(): void {
      this.readyState = FakeEventSource.OPEN;
      this.onopen?.(new Event('open'));
    }
  }

  const latest = (): FakeEventSource =>
    FakeEventSource.instances[FakeEventSource.instances.length - 1];

  let visibility: DocumentVisibilityState = 'visible';
  const setVisibility = (state: DocumentVisibilityState): void => {
    visibility = state;
    document.dispatchEvent(new Event('visibilitychange'));
  };

  beforeEach(() => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
    visibility = 'visible';
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibility,
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    // Drop the own property so document falls back to its real getter.
    Reflect.deleteProperty(document, 'visibilityState');
  });

  it('raises one agents-resync per stale reconnect and none on first connect', () => {
    const sm = new StateManager();
    const resync = vi.fn();
    sm.addEventListener('agents-resync', resync);

    sm.setScope({ type: 'dashboard' });
    latest().open();
    expect(resync).not.toHaveBeenCalled();

    // Back from a long absence on a silent stream that still reports OPEN.
    setVisibility('hidden');
    vi.advanceTimersByTime(120_000);
    setVisibility('visible');
    expect(FakeEventSource.instances).toHaveLength(2);
    latest().open();
    expect(resync).toHaveBeenCalledTimes(1);

    // The server's own connected event on the same connection adds none.
    latest().dispatchEvent(
      new MessageEvent('connected', { data: JSON.stringify({ connectionId: 'c', subjects: [] }) })
    );
    expect(resync).toHaveBeenCalledTimes(1);

    // A second stale reconnect raises exactly one more.
    setVisibility('hidden');
    vi.advanceTimersByTime(120_000);
    setVisibility('visible');
    latest().open();
    expect(resync).toHaveBeenCalledTimes(2);

    // StateManager has no public teardown; close its client directly so its
    // listeners and timers do not outlive the test.
    (sm as unknown as { sseClient: { disconnect(): void } }).sseClient.disconnect();
  });

  it('resets connectedGeneration when setCurrentUserId reopens SSE so sseConnected waits for the new stream', async () => {
    const sm = new StateManager();
    sm.setScope({ type: 'dashboard' });
    expect(FakeEventSource.instances).toHaveLength(1);
    latest().open();
    await expect(sm.sseConnected(sm.scopeGeneration)).resolves.toBeUndefined();

    sm.setCurrentUserId('user-42');
    expect(FakeEventSource.instances).toHaveLength(2);
    const secondStream = latest();
    expect(secondStream.readyState).toBe(FakeEventSource.CONNECTING);

    let resolved = false;
    const waitPromise = sm.sseConnected(sm.scopeGeneration).then(() => {
      resolved = true;
    });
    await Promise.resolve();
    expect(resolved).toBe(false);

    secondStream.open();
    await waitPromise;
    expect(resolved).toBe(true);

    sm.disconnect();
  });

  it('skips SSE reconnect when setCurrentUserId leaves subjects unchanged (agent-feed)', async () => {
    const sm = new StateManager();
    const resync = vi.fn();
    sm.addEventListener('agents-resync', resync);
    sm.setScope({ type: 'agent-feed' });
    expect(FakeEventSource.instances).toHaveLength(1);
    latest().open();
    await expect(sm.sseConnected(sm.scopeGeneration)).resolves.toBeUndefined();

    sm.setCurrentUserId('user-42');
    expect(FakeEventSource.instances).toHaveLength(1);
    await expect(sm.sseConnected(sm.scopeGeneration)).resolves.toBeUndefined();
    expect(resync).not.toHaveBeenCalled();

    sm.disconnect();
  });

  it('emits agents-resync once when setCurrentUserId reopens a live stream so missed events are caught up', () => {
    const sm = new StateManager();
    sm.setScope({ type: 'dashboard' });
    latest().open();

    // Seed an agent while the first stream is live.
    const token = sm.beginSeedEpoch();
    sm.seedAgents(
      [
        {
          id: 'agent-1',
          name: 'alpha',
          projectId: 'proj-1',
          phase: 'running',
        } as unknown as Parameters<StateManager['seedAgents']>[0][number],
      ],
      { token }
    );
    sm.endSeedEpoch(token);
    expect(sm.getAgent('agent-1')?.phase).toBe('running');

    // Consumer listens for agents-resync to refetch latest server state.
    let serverPhase: 'running' | 'stopped' = 'running';
    const resync = vi.fn(() => {
      sm.seedAgents([
        {
          id: 'agent-1',
          name: 'alpha',
          projectId: 'proj-1',
          phase: serverPhase,
        } as unknown as Parameters<StateManager['seedAgents']>[0][number],
      ]);
    });
    sm.addEventListener('agents-resync', resync);

    // Switch user: closes stream 1 and opens stream 2 with the new user subjects.
    const firstStream = latest();
    sm.setCurrentUserId('user-42');
    expect(firstStream.readyState).toBe(FakeEventSource.CLOSED);
    expect(FakeEventSource.instances).toHaveLength(2);
    const secondStream = latest();
    expect(secondStream.readyState).toBe(FakeEventSource.CONNECTING);

    // Server publishes a state change during the reconnect gap (never delivered over SSE).
    serverPhase = 'stopped';
    expect(resync).not.toHaveBeenCalled();
    expect(sm.getAgent('agent-1')?.phase).toBe('running');

    // Replacement stream connects: agents-resync fires once and catches up the missed state.
    secondStream.open();
    expect(resync).toHaveBeenCalledTimes(1);
    expect(sm.getAgent('agent-1')?.phase).toBe('stopped');

    // Server's own connected acknowledgement on the same stream does not re-trigger resync.
    secondStream.dispatchEvent(
      new MessageEvent('connected', { data: JSON.stringify({ connectionId: 'c2', subjects: [] }) })
    );
    expect(resync).toHaveBeenCalledTimes(1);

    // Switching to another user reopens again and fires one more agents-resync on connect.
    sm.setCurrentUserId('user-99');
    expect(FakeEventSource.instances).toHaveLength(3);
    latest().open();
    expect(resync).toHaveBeenCalledTimes(2);

    sm.disconnect();
  });

  it('does not emit agents-resync when setCurrentUserId reopens before the first stream ever connected', () => {
    const sm = new StateManager();
    const resync = vi.fn();
    sm.addEventListener('agents-resync', resync);

    // Scope starts connecting, but has not opened yet when bootstrap sets the user ID.
    sm.setScope({ type: 'dashboard' });
    expect(FakeEventSource.instances).toHaveLength(1);
    expect(latest().readyState).toBe(FakeEventSource.CONNECTING);

    sm.setCurrentUserId('user-42');
    expect(FakeEventSource.instances).toHaveLength(2);

    // First actual connect in this scope generation is not a reconnect resync.
    latest().open();
    expect(resync).not.toHaveBeenCalled();

    sm.disconnect();
  });

  it('preserves pending resync across a second setCurrentUserId before the replacement stream opens', () => {
    const sm = new StateManager();
    const resync = vi.fn();
    sm.addEventListener('agents-resync', resync);

    sm.setScope({ type: 'dashboard' });
    latest().open();

    // First switch tears down the live stream; second switch fires before stream 2 opens.
    sm.setCurrentUserId('user-42');
    sm.setCurrentUserId('user-99');
    expect(FakeEventSource.instances).toHaveLength(3);
    expect(resync).not.toHaveBeenCalled();

    latest().open();
    expect(resync).toHaveBeenCalledTimes(1);

    sm.disconnect();
  });
});

describe('StateManager chat.message.reactions routing & reaction-row defense in depth', () => {
  const dispatchUpdate = (sm: StateManager, subject: string, data: unknown): void => {
    (sm as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }).handleUpdate({
      subject,
      data,
    });
  };

  it('routes user.<id>.chat.message.reactions to chat-message-reactions and never chat-message-received', () => {
    const sm = new StateManager();
    const reactionsEvents: unknown[] = [];
    const messageEvents: unknown[] = [];
    sm.addEventListener('chat-message-reactions', (e) => {
      reactionsEvents.push((e as CustomEvent<{ data: unknown }>).detail.data);
    });
    sm.addEventListener('chat-message-received', (e) => {
      messageEvents.push((e as CustomEvent<{ data: unknown }>).detail.data);
    });

    const payload = {
      conversationKey: 'dm:u1:u2',
      conversationId: 'conv-1',
      messageId: 'msg-1',
      rev: 3,
      op: 'add',
      emoji: '👍',
      actor: { kind: 'user', id: 'u2', name: 'Bob' },
      reactions: { rev: 3, items: [] },
    };
    dispatchUpdate(sm, 'user.u1.chat.message.reactions', payload);

    expect(reactionsEvents).toEqual([payload]);
    expect(messageEvents).toHaveLength(0);
  });

  it('routes project.<id>.chat.message.reactions to chat-message-reactions with projectId and never chat-message-received', () => {
    const sm = new StateManager();
    const reactionsEvents: unknown[] = [];
    const messageEvents: unknown[] = [];
    sm.addEventListener('chat-message-reactions', (e) => {
      reactionsEvents.push((e as CustomEvent<{ data: unknown }>).detail.data);
    });
    sm.addEventListener('chat-message-received', (e) => {
      messageEvents.push((e as CustomEvent<{ data: unknown }>).detail.data);
    });

    const payload = {
      conversationKey: 'topic-1',
      conversationId: 'conv-2',
      messageId: 'msg-2',
      rev: 5,
      op: 'clear',
      reactions: { rev: 5, items: [] },
    };
    dispatchUpdate(sm, 'project.proj-1.chat.message.reactions', payload);

    expect(reactionsEvents).toEqual([{ projectId: 'proj-1', ...payload }]);
    expect(messageEvents).toHaveLength(0);
  });

  it('drops reaction and reaction-notice rows on both user and project message events', () => {
    const sm = new StateManager();
    const messageEvents: unknown[] = [];
    sm.addEventListener('chat-message-received', (e) => {
      messageEvents.push((e as CustomEvent<{ data: unknown }>).detail.data);
    });

    dispatchUpdate(sm, 'user.u1.chat.dm', { id: 'r1', type: 'reaction', msg: 'Alice reacted 👍' });
    dispatchUpdate(sm, 'user.u1.chat.message', {
      id: 'r2',
      type: 'reaction-notice',
      msg: 'Alice reacted 👍',
    });
    dispatchUpdate(sm, 'project.proj-1.chat.message', {
      id: 'r3',
      type: 'reaction',
      msg: 'Alice reacted 👍',
    });
    dispatchUpdate(sm, 'project.proj-1.chat.message', {
      id: 'r4',
      type: 'reaction-notice',
      msg: 'Alice reacted 👍',
    });
    expect(messageEvents).toHaveLength(0);

    // Ordinary chat messages still pass through.
    dispatchUpdate(sm, 'project.proj-1.chat.message', {
      id: 'm1',
      type: 'chat',
      msg: 'hello',
    });
    expect(messageEvents).toHaveLength(1);
  });
});
