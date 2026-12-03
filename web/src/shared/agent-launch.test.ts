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
 * The web's copies of the hub's launch predicates (ptone/scion#4664):
 * isAgentLaunching mirrors store.Agent.IsInFlight and isIncompleteCreate
 * mirrors store.Agent.IsIncompleteCreate (pkg/store/models.go).
 *
 * Every launch here has a shape the hub can send. `active` is the hub's
 * in-flight predicate, so it is true only in the pre-running phases; a create
 * that winds down after a failure or stop keeps `state: 'active'` with
 * `active: false` (store.ComputeAgentLaunch, pkg/store/launch_view.go).
 */

import { describe, it, expect } from 'vitest';

import type { AgentLaunch, AgentPhase } from './types.js';
import {
  effectiveRestingPhase,
  isAgentLaunching,
  isFailedStartLaunch,
  isIncompleteCreate,
} from './types.js';

const base = { id: 'l-1', kind: 'create' };

/** A create launch in flight: only in created, provisioning, cloning, starting. */
const inFlight: AgentLaunch = { ...base, state: 'active', active: true, step: 'launching' };

/** A create launch winding down after a failure or stop, before its error is recorded. */
const windingDown: AgentLaunch = { ...base, state: 'active', active: false, step: 'launching' };

/** A create launch that failed. */
const failed: AgentLaunch = {
  ...base,
  state: 'ended',
  active: false,
  error: 'runtime_error',
  endReason: 'failed',
};

/** A create launch that succeeded. */
const succeeded: AgentLaunch = { ...base, state: 'ended', active: false, endReason: 'succeeded' };

const inFlightPhases: AgentPhase[] = ['created', 'provisioning', 'cloning', 'starting'];
const incompletePhases: AgentPhase[] = ['suspended', 'stopping', 'stopped', 'error'];

describe('isAgentLaunching', () => {
  it.each(inFlightPhases)('is true for a launch in flight in phase %s', (phase) => {
    expect(isAgentLaunching({ phase, launch: inFlight })).toBe(true);
  });

  it.each(incompletePhases)('is false for a create winding down in phase %s', (phase) => {
    expect(isAgentLaunching({ phase, launch: windingDown })).toBe(false);
  });

  it('is false for a launch that succeeded', () => {
    expect(isAgentLaunching({ phase: 'running', launch: succeeded })).toBe(false);
  });

  it('is false for a launch that failed', () => {
    expect(isAgentLaunching({ phase: 'error', launch: failed })).toBe(false);
  });

  it('is false without a launch', () => {
    expect(isAgentLaunching({ phase: 'provisioning' })).toBe(false);
  });
});

describe('isIncompleteCreate', () => {
  it.each(incompletePhases)('is true for a failed create in phase %s', (phase) => {
    expect(isIncompleteCreate({ phase, launch: failed })).toBe(true);
  });

  it.each(incompletePhases)('is true for a create winding down in phase %s', (phase) => {
    expect(isIncompleteCreate({ phase, launch: windingDown })).toBe(true);
  });

  it('is false for an agent stopped after its create succeeded', () => {
    expect(isIncompleteCreate({ phase: 'stopped', launch: succeeded })).toBe(false);
  });

  it('is false for an agent that runs or is still launching', () => {
    expect(isIncompleteCreate({ phase: 'running', launch: succeeded })).toBe(false);
    expect(isIncompleteCreate({ phase: 'provisioning', launch: inFlight })).toBe(false);
  });

  it('is false for a launch that is not a create', () => {
    const start: AgentLaunch = { ...failed, kind: 'start' };
    expect(isIncompleteCreate({ phase: 'error', launch: start })).toBe(false);
  });

  it('is false without a launch', () => {
    expect(isIncompleteCreate({ phase: 'error' })).toBe(false);
  });
});

/**
 * A start or restart launch that failed (design wave 3 D-c): the hub ends
 * it stopped, error, or error with a resume memory, and still accepts a
 * start or resume.
 */
describe('isFailedStartLaunch', () => {
  const failedStart: AgentLaunch = { ...failed, kind: 'start', step: 'container_create' };
  const failedRestart: AgentLaunch = { ...failed, kind: 'restart' };

  it.each<[string, AgentPhase, AgentLaunch]>([
    ['start', 'stopped', failedStart],
    ['start', 'error', failedStart],
    ['start', 'suspended', failedStart],
    ['restart', 'stopped', failedRestart],
  ])('is true for a failed %s in phase %s', (_kind, phase, launch) => {
    expect(isFailedStartLaunch({ phase, launch })).toBe(true);
  });

  it('is true for a failed start in phase error with a resume memory', () => {
    const launch: AgentLaunch = { ...failedStart, resumePhase: 'suspended' };
    expect(isFailedStartLaunch({ phase: 'error', launch })).toBe(true);
  });

  it('is false for a create that failed', () => {
    expect(isFailedStartLaunch({ phase: 'error', launch: failed })).toBe(false);
  });

  it('is false for a start the user stopped', () => {
    const stopped: AgentLaunch = { ...failedStart, error: 'launch_stopped' };
    expect(isFailedStartLaunch({ phase: 'stopped', launch: stopped })).toBe(false);
  });

  it('is false once the agent runs', () => {
    expect(isFailedStartLaunch({ phase: 'running', launch: failedStart })).toBe(false);
  });

  // A later synchronous start (the web Start button, a wake) leaves the
  // ended launch and its error in place while the agent starts.
  it.each<AgentPhase>(['created', 'provisioning', 'cloning', 'starting', 'stopping'])(
    'is false while a later start or stop moves the agent through phase %s',
    (phase) => {
      expect(isFailedStartLaunch({ phase, launch: failedStart })).toBe(false);
    }
  );

  it('is false for a start in flight or one that succeeded', () => {
    const active: AgentLaunch = { ...inFlight, kind: 'start' };
    expect(isFailedStartLaunch({ phase: 'starting', launch: active })).toBe(false);
    const ok: AgentLaunch = { ...succeeded, kind: 'start' };
    expect(isFailedStartLaunch({ phase: 'stopped', launch: ok })).toBe(false);
  });

  it('is false for a start winding down before its error is recorded', () => {
    const windingStart: AgentLaunch = { ...windingDown, kind: 'start' };
    expect(isFailedStartLaunch({ phase: 'stopped', launch: windingStart })).toBe(false);
  });

  it('is false without a launch', () => {
    expect(isFailedStartLaunch({ phase: 'error' })).toBe(false);
  });
});

describe('effectiveRestingPhase', () => {
  const failedStart: AgentLaunch = { ...failed, kind: 'start', step: 'container_create' };

  it('returns resumePhase for an error-phase agent with an ended launch memory', () => {
    expect(
      effectiveRestingPhase({
        phase: 'error',
        launch: { ...failedStart, resumePhase: 'suspended' },
      })
    ).toBe('suspended');
    expect(
      effectiveRestingPhase({
        phase: 'error',
        launch: { ...failedStart, resumePhase: 'created' },
      })
    ).toBe('created');
  });

  it('ignores resumePhase while the launch is active', () => {
    expect(
      effectiveRestingPhase({
        phase: 'error',
        launch: { ...windingDown, kind: 'start', resumePhase: 'suspended' },
      })
    ).toBe('error');
  });

  it('returns phase when there is no resume memory or phase is not error', () => {
    expect(effectiveRestingPhase({ phase: 'error', launch: failedStart })).toBe('error');
    expect(effectiveRestingPhase({ phase: 'error' })).toBe('error');
    expect(
      effectiveRestingPhase({
        phase: 'stopped',
        launch: { ...failedStart, resumePhase: 'suspended' },
      })
    ).toBe('stopped');
    expect(effectiveRestingPhase({ phase: 'suspended' })).toBe('suspended');
  });
});
