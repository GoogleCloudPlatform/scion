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
 * ptone/scion#2483 phase 1b: `agent.deletion` in the StateManager — SSE
 * merge (an explicit `null` clears), DELETE 202 acceptance
 * (`applyDeleteAccepted`), the tombstone, and a two-browser simulation.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { StateManager } from './state.js';
import type { Agent, DeletionInfo } from '../shared/types.js';
import { isDeletionActive } from '../shared/agent-deletion.js';

function emit(sm: StateManager, subject: string, data: unknown): void {
  (sm as unknown as { handleUpdate(u: { subject: string; data: unknown }): void }).handleUpdate({
    subject,
    data,
  });
}

class FakeEventSource extends EventTarget {
  readyState = 0;
  close(): void {
    this.readyState = 2;
  }
}

const T0 = Date.parse('2026-10-04T12:00:00Z');
const iso = (ms: number): string => new Date(ms).toISOString();

function deleting(claim = 1, leaseMs = T0 + 60_000): DeletionInfo {
  return {
    state: 'deleting',
    soft: false,
    claim,
    startedAt: iso(T0),
    leaseExpiresAt: iso(leaseMs),
  };
}

function failed(claim = 1): DeletionInfo {
  return { ...deleting(claim), state: 'failed', code: 'runtime_error', error: 'broker refused' };
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('requestAnimationFrame', () => 0);
  vi.stubGlobal('cancelAnimationFrame', () => {});
  vi.stubGlobal('EventSource', FakeEventSource);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function freshManager(): StateManager {
  const sm = new StateManager();
  sm.setScope({ type: 'dashboard' });
  emit(sm, 'agent.a1.created', { phase: 'running', name: 'A1' });
  vi.advanceTimersByTime(100);
  return sm;
}

describe('agent.deletion SSE merge', () => {
  it('stores a deleting view and clears it on an explicit deletion:null', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: deleting() });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion?.state).toBe('deleting');

    const updated = vi.fn();
    sm.addEventListener('agents-updated', updated);
    emit(sm, 'agent.a1.status', { deletion: null });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toBeNull();
    expect(updated).toHaveBeenCalledTimes(1);
  });

  it('a delta without a deletion key leaves the view in place', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: deleting() });
    emit(sm, 'agent.a1.status', { activity: 'working' });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion?.state).toBe('deleting');
  });

  it('an identical deletion republish is a no-op (value compare, not identity)', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: deleting() });
    vi.advanceTimersByTime(100);
    const before = sm.getAgent('a1');

    const updated = vi.fn();
    sm.addEventListener('agents-updated', updated);
    emit(sm, 'agent.a1.status', { deletion: deleting() });
    vi.advanceTimersByTime(1000);
    expect(updated).not.toHaveBeenCalled();
    expect(sm.getAgent('a1')).toBe(before);
  });

  it('a lease renewal is applied', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: deleting(1, T0 + 20_000) });
    emit(sm, 'agent.a1.status', { deletion: deleting(1, T0 + 40_000) });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion?.leaseExpiresAt).toBe(iso(T0 + 40_000));
  });

  it('a failed delta replaces deleting', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: deleting() });
    emit(sm, 'agent.a1.status', { deletion: failed() });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'failed', error: 'broker refused' });
  });

  it('preserves deletion.canForceDelete across SSE held republishes and held -> deleting -> held retry ticks', () => {
    const sm = freshManager();
    const heldRest: DeletionInfo = {
      state: 'held',
      soft: false,
      claim: 1,
      startedAt: iso(T0),
      code: 'capture_pending',
      error: 'transcript capture still running',
      canForceDelete: true,
    };
    sm.seedAgents([{ id: 'a1', name: 'A1', phase: 'running', deletion: heldRest } as Agent], {
      partial: true,
    });
    expect(sm.getAgent('a1')?.deletion?.canForceDelete).toBe(true);

    // SSE held republish omits canForceDelete.
    emit(sm, 'agent.a1.status', {
      deletion: {
        state: 'held',
        soft: false,
        claim: 1,
        startedAt: iso(T0),
        code: 'capture_pending',
        error: 'still capturing',
      },
    });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toMatchObject({
      state: 'held',
      error: 'still capturing',
      canForceDelete: true,
    });

    // Retry tick claims the held row (deleting) then returns it to held, both without canForceDelete.
    emit(sm, 'agent.a1.status', { deletion: deleting(2) });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toMatchObject({
      state: 'deleting',
      claim: 2,
      canForceDelete: true,
    });

    emit(sm, 'agent.a1.status', {
      deletion: {
        state: 'held',
        soft: false,
        claim: 2,
        startedAt: iso(T0),
        code: 'capture_pending',
        error: 'retry 2 still capturing',
      },
    });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toMatchObject({
      state: 'held',
      claim: 2,
      error: 'retry 2 still capturing',
      canForceDelete: true,
    });

    // Explicit deletion: null clears canForceDelete so a future held delta does not inherit it.
    emit(sm, 'agent.a1.status', { deletion: null });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion).toBeNull();

    emit(sm, 'agent.a1.status', {
      deletion: {
        state: 'held',
        soft: false,
        claim: 3,
        startedAt: iso(T0),
        code: 'capture_pending',
      },
    });
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion?.canForceDelete).toBeUndefined();
  });

  it('seed epoch compaction preserves deletion.canForceDelete across held -> deleting -> held and respects deletion:null', () => {
    const sm = freshManager();
    const heldRest: DeletionInfo = {
      state: 'held',
      soft: false,
      claim: 1,
      startedAt: iso(T0),
      code: 'capture_pending',
      canForceDelete: true,
    };

    const token1 = sm.beginSeedEpoch();
    emit(sm, 'agent.a1.status', { deletion: deleting(2) });
    emit(sm, 'agent.a1.status', {
      deletion: {
        state: 'held',
        soft: false,
        claim: 2,
        startedAt: iso(T0),
        code: 'capture_pending',
      },
    });
    sm.seedAgents([{ id: 'a1', name: 'A1', phase: 'running', deletion: heldRest } as Agent], {
      token: token1,
      partial: true,
    });
    expect(sm.getAgent('a1')?.deletion).toMatchObject({
      state: 'held',
      claim: 2,
      canForceDelete: true,
    });

    // When a compacted epoch contains deletion: null followed by held without canForceDelete,
    // it must not inherit canForceDelete from the seeded row.
    const token2 = sm.beginSeedEpoch();
    emit(sm, 'agent.a1.status', { deletion: null });
    emit(sm, 'agent.a1.status', {
      deletion: {
        state: 'held',
        soft: false,
        claim: 3,
        startedAt: iso(T0),
        code: 'capture_pending',
      },
    });
    sm.seedAgents([{ id: 'a1', name: 'A1', phase: 'running', deletion: heldRest } as Agent], {
      token: token2,
      partial: true,
    });
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'held', claim: 3 });
    expect(sm.getAgent('a1')?.deletion?.canForceDelete).toBeUndefined();
  });
});

describe('applyDeleteAccepted (DELETE 202)', () => {
  it('keeps the agent with the returned deletion; a later SSE deleted removes it', () => {
    const sm = freshManager();
    expect(sm.applyDeleteAccepted('a1', deleting())).toBe(true);
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')?.deletion?.state).toBe('deleting');

    emit(sm, 'agent.a1.deleted', {});
    vi.advanceTimersByTime(100);
    expect(sm.getAgent('a1')).toBeUndefined();
    expect(sm.getDeletedAgentIds().has('a1')).toBe(true);
  });

  it('does not overwrite an SSE view for the same claim (a failure that beat the 202)', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: failed(2) });
    vi.advanceTimersByTime(100);
    expect(sm.applyDeleteAccepted('a1', deleting(2))).toBe(false);
    expect(sm.getAgent('a1')?.deletion?.state).toBe('failed');
  });

  it('replaces an older claim (retry after a failure)', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: failed(1) });
    vi.advanceTimersByTime(100);
    expect(sm.applyDeleteAccepted('a1', deleting(2))).toBe(true);
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'deleting', claim: 2 });
  });

  it('ignores unknown, tombstoned, and missing deletions', () => {
    const sm = freshManager();
    expect(sm.applyDeleteAccepted('nope', deleting())).toBe(false);
    expect(sm.getAgent('nope')).toBeUndefined();
    expect(sm.applyDeleteAccepted('a1', null)).toBe(false);
    expect(sm.applyDeleteAccepted('a1', undefined)).toBe(false);

    emit(sm, 'agent.a1.deleted', {});
    vi.advanceTimersByTime(100);
    expect(sm.applyDeleteAccepted('a1', deleting())).toBe(false);
    expect(sm.getAgent('a1')).toBeUndefined();
  });
});

describe('partial compact seed carrying the server deletion value', () => {
  // Compact list rows always carry `deletion` (null when there is none), so a
  // partial seed replaces the store's view with the server's. A DELETE 202 or
  // an SSE delta that lands while the request is in flight is recorded by the
  // seed epoch and replayed over the seeded row.
  function compactRow(deletion: DeletionInfo | null): Agent {
    return { id: 'a1', name: 'A1', phase: 'running', deletion } as unknown as Agent;
  }

  beforeEach(() => {
    vi.setSystemTime(T0);
  });

  it('a 202 accepted during the request survives a page read before the claim (null)', () => {
    const sm = freshManager();
    const token = sm.beginSeedEpoch();
    expect(sm.applyDeleteAccepted('a1', deleting(1))).toBe(true);
    sm.seedAgents([compactRow(null)], { token, partial: true });
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'deleting', claim: 1 });
  });

  it('a retry 202 accepted during the request survives a page still carrying the older failure', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: failed(1) });
    vi.advanceTimersByTime(100);
    const token = sm.beginSeedEpoch();
    expect(sm.applyDeleteAccepted('a1', deleting(2))).toBe(true);
    sm.seedAgents([compactRow(failed(1))], { token, partial: true });
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'deleting', claim: 2 });
  });

  it('an SSE failure that beat the 202 during the request survives a null page; the 202 is skipped', () => {
    const sm = freshManager();
    const token = sm.beginSeedEpoch();
    emit(sm, 'agent.a1.status', { deletion: failed(2) });
    expect(sm.applyDeleteAccepted('a1', deleting(2))).toBe(false);
    sm.seedAgents([compactRow(null)], { token, partial: true });
    expect(sm.getAgent('a1')?.deletion).toMatchObject({ state: 'failed', claim: 2 });
  });

  it('a failed view the server no longer reports is cleared by a null page, as a full seed does', () => {
    const sm = freshManager();
    emit(sm, 'agent.a1.status', { deletion: failed(1) });
    vi.advanceTimersByTime(100);
    const token = sm.beginSeedEpoch();
    sm.seedAgents([compactRow(null)], { token, partial: true });
    expect(sm.getAgent('a1')?.deletion).toBeNull();
  });
});

describe('two browsers, one delete (state-level simulation)', () => {
  it('both see Deleting…, then both drop the agent on deleted; the initiator never removes locally first', () => {
    // Browser A issues the DELETE; browser B is only watching. The hub's
    // claim delta fans out to both, the 202 reaches only A, and the final
    // `deleted` reaches both.
    const a = freshManager();
    const b = freshManager();
    const now = T0 + 1_000;

    const claim = deleting(1, T0 + 20_000);
    emit(a, 'agent.a1.status', { deletion: claim });
    emit(b, 'agent.a1.status', { deletion: claim });
    vi.advanceTimersByTime(100);
    a.applyDeleteAccepted('a1', claim); // same claim: no-op
    expect(isDeletionActive(a.getAgent('a1')!, now)).toBe(true);
    expect(isDeletionActive(b.getAgent('a1')!, now)).toBe(true);

    // Renewal reaches both.
    const renewed = deleting(1, T0 + 40_000);
    emit(a, 'agent.a1.status', { deletion: renewed });
    emit(b, 'agent.a1.status', { deletion: renewed });
    vi.advanceTimersByTime(100);
    expect(isDeletionActive(b.getAgent('a1')!, T0 + 30_000)).toBe(true);

    emit(a, 'agent.a1.deleted', {});
    emit(b, 'agent.a1.deleted', {});
    // A replayed created must not resurrect the row in either browser.
    emit(b, 'agent.a1.created', { phase: 'running', name: 'A1' });
    vi.advanceTimersByTime(100);
    expect(a.getAgent('a1')).toBeUndefined();
    expect(b.getAgent('a1')).toBeUndefined();
  });

  it('a failure reaches the watcher too, and a clear (null) restores both', () => {
    const a = freshManager();
    const b = freshManager();
    for (const sm of [a, b]) emit(sm, 'agent.a1.status', { deletion: failed() });
    vi.advanceTimersByTime(100);
    expect(b.getAgent('a1')?.deletion?.state).toBe('failed');
    for (const sm of [a, b]) emit(sm, 'agent.a1.status', { deletion: null });
    vi.advanceTimersByTime(100);
    expect(a.getAgent('a1')?.deletion).toBeNull();
    expect(b.getAgent('a1')?.deletion).toBeNull();
  });
});
