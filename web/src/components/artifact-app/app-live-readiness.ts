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
 * Interactive-app Live readiness and authorized owner-resume state machine
 * (ptone/scion#13270).
 *
 * Invariants:
 * - Live stays OFF and unpersisted while checking, prompting, waking, or resuming.
 * - Saved Live preference on load runs the same readiness check but NEVER opens
 *   the Resume prompt or wakes the owning agent automatically.
 * - Already-waking owners are rechecked without sending another /start call.
 * - Resume dispatch uses a server-enforced resume-only precondition
 *   ({ resumeOnly: true, expectedAgentId }) so a suspended -> stopped race never
 *   starts a stopped agent.
 * - Stale responses after navigation, cancel, version change, or owner change
 *   are dropped.
 */

import { apiFetch } from '../../client/api.js';
import { lifecycleActionErrorMessage } from '../../client/agent-delete.js';
import {
  AppApiError,
  loadArtifactApp,
  type AppLoadResponse,
  type AppOwnerAvailability,
} from '../../client/artifacts-app.js';

export type AppLiveReadinessPhase =
  | 'idle'
  | 'checking'
  | 'asleep_prompt'
  | 'waking'
  | 'resuming'
  | 'unavailable_notice'
  | 'error_notice';

export interface AppLiveReadinessTarget {
  artifactId: string;
  seq: number;
  ownerRef: string;
  ownerDisplayName?: string | undefined;
}

export interface AppLiveReadinessState {
  phase: AppLiveReadinessPhase;
  dialogOpen: boolean;
  target: AppLiveReadinessTarget | null;
  ownerDisplayName: string;
  ownerAvailability: AppOwnerAvailability | '';
  ownerWaking: boolean;
  canResumeOwner: boolean;
  errorMessage: string;
  explicitTrigger: boolean;
}

export interface AppLiveReadinessDeps {
  loadApp?: typeof loadArtifactApp;
  resumeOwner?: (
    ownerAgentId: string,
    body: { resumeOnly: true; expectedAgentId: string },
    signal: AbortSignal
  ) => Promise<Response>;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
  now?: () => number;
  pollDelaysMs?: readonly number[];
  maxPollDurationMs?: number;
}

export interface AppLiveReadinessCallbacks {
  onStateChange: (state: AppLiveReadinessState) => void;
  onLoadObserved?: (res: AppLoadResponse, target: AppLiveReadinessTarget) => void;
  onReadyLive: (target: AppLiveReadinessTarget, persist: boolean) => void;
}

const DEFAULT_POLL_DELAYS_MS: readonly number[] = [1000, 2000, 3000];
const DEFAULT_MAX_POLL_DURATION_MS = 60_000;

function defaultResumeOwner(
  ownerAgentId: string,
  body: { resumeOnly: true; expectedAgentId: string },
  signal: AbortSignal
): Promise<Response> {
  return apiFetch(`/api/v1/agents/${encodeURIComponent(ownerAgentId)}/start`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
    signal,
  });
}

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) {
    return Promise.reject(new DOMException('Aborted', 'AbortError'));
  }
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = (): void => {
      clearTimeout(timer);
      signal.removeEventListener('abort', onAbort);
      reject(new DOMException('Aborted', 'AbortError'));
    };
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

function isAbortError(err: unknown): boolean {
  return (
    (err instanceof DOMException && err.name === 'AbortError') ||
    (err instanceof Error && err.name === 'AbortError')
  );
}

function makeReadinessMountId(): string {
  const rand =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
  return `live-check-${rand}`;
}

export function createInitialLiveReadinessState(): AppLiveReadinessState {
  return {
    phase: 'idle',
    dialogOpen: false,
    target: null,
    ownerDisplayName: '',
    ownerAvailability: '',
    ownerWaking: false,
    canResumeOwner: false,
    errorMessage: '',
    explicitTrigger: false,
  };
}

export function isLiveReadinessBusy(state: AppLiveReadinessState | null | undefined): boolean {
  if (!state) return false;
  return state.phase === 'checking' || state.phase === 'resuming' || state.phase === 'waking';
}

export class AppLiveReadinessController {
  private readonly callbacks: AppLiveReadinessCallbacks;
  private readonly loadApp: typeof loadArtifactApp;
  private readonly resumeOwner: NonNullable<AppLiveReadinessDeps['resumeOwner']>;
  private readonly sleep: NonNullable<AppLiveReadinessDeps['sleep']>;
  private readonly now: () => number;
  private readonly pollDelaysMs: readonly number[];
  private readonly maxPollDurationMs: number;

  private state: AppLiveReadinessState = createInitialLiveReadinessState();
  private generation = 0;
  private activeAbort: AbortController | null = null;
  private activeKey = '';

  constructor(callbacks: AppLiveReadinessCallbacks, deps: AppLiveReadinessDeps = {}) {
    this.callbacks = callbacks;
    this.loadApp = deps.loadApp ?? loadArtifactApp;
    this.resumeOwner = deps.resumeOwner ?? defaultResumeOwner;
    this.sleep = deps.sleep ?? defaultSleep;
    this.now = deps.now ?? (() => Date.now());
    this.pollDelaysMs = deps.pollDelaysMs ?? DEFAULT_POLL_DELAYS_MS;
    this.maxPollDurationMs = deps.maxPollDurationMs ?? DEFAULT_MAX_POLL_DURATION_MS;
  }

  getState(): AppLiveReadinessState {
    return { ...this.state };
  }

  private targetKey(target: AppLiveReadinessTarget): string {
    return `${target.artifactId}:${target.seq}:${target.ownerRef}`;
  }

  private emit(): void {
    this.callbacks.onStateChange(this.getState());
  }

  private isCurrent(gen: number, key: string): boolean {
    return this.generation === gen && this.activeKey === key;
  }

  private abortActive(): void {
    if (this.activeAbort) {
      this.activeAbort.abort();
      this.activeAbort = null;
    }
  }

  /**
   * Cancels any in-flight readiness check or wake poll and closes the dialog.
   * Leaves Live off, sends zero app actions and zero /start calls.
   */
  cancel(): void {
    this.generation++;
    this.activeKey = '';
    this.abortActive();
    if (this.state.phase === 'idle' && !this.state.dialogOpen && !this.state.errorMessage) {
      return;
    }
    this.state = createInitialLiveReadinessState();
    this.emit();
  }

  /**
   * Resets state on artifact/version navigation or unmount.
   */
  reset(): void {
    this.cancel();
  }

  /**
   * Evaluates a saved Live preference on load. Never opens the resume dialog
   * and never sends /start.
   */
  async restoreSavedPreference(target: AppLiveReadinessTarget): Promise<void> {
    const key = this.targetKey(target);
    this.abortActive();
    const gen = ++this.generation;
    this.activeKey = key;
    const ctrl = new AbortController();
    this.activeAbort = ctrl;

    this.state = {
      phase: 'checking',
      dialogOpen: false,
      target: { ...target },
      ownerDisplayName: target.ownerDisplayName ?? '',
      ownerAvailability: '',
      ownerWaking: false,
      canResumeOwner: false,
      errorMessage: '',
      explicitTrigger: false,
    };
    this.emit();

    try {
      const res = await this.loadApp(
        target.artifactId,
        { seq: target.seq, mountId: makeReadinessMountId(), surface: 'web' },
        ctrl.signal
      );
      if (!this.isCurrent(gen, key)) return;
      this.applyCheckResult(res, target, gen, key, false);
    } catch (err) {
      if (isAbortError(err) || !this.isCurrent(gen, key)) return;
      this.state = {
        ...createInitialLiveReadinessState(),
        target: { ...target },
        ownerDisplayName: target.ownerDisplayName ?? '',
        errorMessage: '',
      };
      this.emit();
    } finally {
      if (this.activeAbort === ctrl) {
        this.activeAbort = null;
      }
    }
  }

  /**
   * Starts an explicit readiness check triggered by clicking any Live control.
   * Ignores duplicate taps while already checking, waking, or resuming.
   */
  async requestLive(target: AppLiveReadinessTarget): Promise<void> {
    const key = this.targetKey(target);
    if (
      this.activeKey === key &&
      (this.state.phase === 'checking' ||
        this.state.phase === 'resuming' ||
        this.state.phase === 'waking')
    ) {
      return;
    }
    if (this.activeKey === key && this.state.dialogOpen) {
      return;
    }
    await this.runExplicitCheck(target, false);
  }

  /**
   * Re-runs the readiness check from a Recheck / Retry button inside the dialog.
   */
  async recheck(): Promise<void> {
    const target = this.state.target;
    if (!target) return;
    if (
      this.state.phase === 'checking' ||
      this.state.phase === 'resuming' ||
      this.state.phase === 'waking'
    ) {
      return;
    }
    await this.runExplicitCheck(target, true);
  }

  private async runExplicitCheck(
    target: AppLiveReadinessTarget,
    keepDialogOpen: boolean
  ): Promise<void> {
    const key = this.targetKey(target);
    this.abortActive();
    const gen = ++this.generation;
    this.activeKey = key;
    const ctrl = new AbortController();
    this.activeAbort = ctrl;

    this.state = {
      phase: 'checking',
      dialogOpen: keepDialogOpen,
      target: { ...target },
      ownerDisplayName: target.ownerDisplayName ?? this.state.ownerDisplayName,
      ownerAvailability: this.state.ownerAvailability,
      ownerWaking: false,
      canResumeOwner: false,
      errorMessage: '',
      explicitTrigger: true,
    };
    this.emit();

    try {
      const res = await this.loadApp(
        target.artifactId,
        { seq: target.seq, mountId: makeReadinessMountId(), surface: 'web' },
        ctrl.signal
      );
      if (!this.isCurrent(gen, key)) return;
      this.applyCheckResult(res, target, gen, key, true);
    } catch (err) {
      if (isAbortError(err) || !this.isCurrent(gen, key)) return;
      this.state = {
        phase: 'error_notice',
        dialogOpen: true,
        target: { ...target },
        ownerDisplayName: target.ownerDisplayName ?? this.state.ownerDisplayName,
        ownerAvailability: this.state.ownerAvailability,
        ownerWaking: false,
        canResumeOwner: false,
        errorMessage: this.formatLoadError(err),
        explicitTrigger: true,
      };
      this.emit();
    } finally {
      if (this.activeAbort === ctrl) {
        this.activeAbort = null;
      }
    }
  }

  /**
   * Handles the authorized user clicking "Resume agent".
   * Rechecks readiness first to avoid duplicate /start calls if the owner
   * transitioned suspended -> waking while the dialog was open, then sends
   * POST /api/v1/agents/{ownerRef}/start with { resumeOnly: true, expectedAgentId }.
   */
  async confirmResume(): Promise<void> {
    if (this.state.phase !== 'asleep_prompt' || !this.state.canResumeOwner) {
      return;
    }
    const target = this.state.target;
    if (!target || !target.ownerRef) {
      return;
    }

    const key = this.targetKey(target);
    this.abortActive();
    const gen = ++this.generation;
    this.activeKey = key;
    const ctrl = new AbortController();
    this.activeAbort = ctrl;

    this.state = {
      ...this.state,
      phase: 'resuming',
      dialogOpen: true,
      errorMessage: '',
    };
    this.emit();

    // Step 1: Fresh pre-dispatch readiness check to catch suspended -> waking,
    // suspended -> available, owner transfer, or revoked permission before
    // issuing /start.
    try {
      const preCheck = await this.loadApp(
        target.artifactId,
        { seq: target.seq, mountId: makeReadinessMountId(), surface: 'web' },
        ctrl.signal
      );
      if (!this.isCurrent(gen, key)) return;
      this.callbacks.onLoadObserved?.(preCheck, target);

      const ownerName = preCheck.ownerDisplayName || this.state.ownerDisplayName;
      if (this.ownerChanged(target, preCheck)) {
        this.enterUnavailableNotice(
          target,
          ownerName,
          preCheck.ownerAvailability ?? 'unavailable',
          'The owning agent for this app changed. Recheck before turning on Live.'
        );
        return;
      }
      if (preCheck.enabled && preCheck.ownerAvailability === 'available' && !preCheck.ownerWaking) {
        this.completeReadyLive(target, true);
        return;
      }
      if (preCheck.ownerWaking) {
        // Owner already transitioned suspended -> waking: do NOT send another /start.
        this.state = {
          phase: 'waking',
          dialogOpen: true,
          target: { ...target },
          ownerDisplayName: ownerName,
          ownerAvailability: preCheck.ownerAvailability ?? '',
          ownerWaking: true,
          canResumeOwner: Boolean(preCheck.canResumeOwner),
          errorMessage: '',
          explicitTrigger: true,
        };
        this.emit();
        await this.pollUntilReady(target, gen, key, ctrl.signal, 'waking');
        return;
      }
      if (
        preCheck.ownerAvailability !== 'suspended' &&
        preCheck.ownerAvailability !== 'auto_wake'
      ) {
        this.enterUnavailableNotice(
          target,
          ownerName,
          preCheck.ownerAvailability ?? 'unavailable',
          this.unavailableReason(ownerName, preCheck)
        );
        return;
      }
      if (!preCheck.canResumeOwner) {
        this.state = {
          phase: 'asleep_prompt',
          dialogOpen: true,
          target: { ...target },
          ownerDisplayName: ownerName,
          ownerAvailability: preCheck.ownerAvailability,
          ownerWaking: false,
          canResumeOwner: false,
          errorMessage: 'You no longer have permission to resume this agent.',
          explicitTrigger: true,
        };
        this.emit();
        return;
      }
    } catch (err) {
      if (isAbortError(err) || !this.isCurrent(gen, key)) return;
      this.state = {
        ...this.state,
        phase: 'error_notice',
        dialogOpen: true,
        errorMessage: this.formatLoadError(err),
      };
      this.emit();
      return;
    }

    // Step 2: Server-enforced resume-only dispatch.
    try {
      const res = await this.resumeOwner(
        target.ownerRef,
        { resumeOnly: true, expectedAgentId: target.ownerRef },
        ctrl.signal
      );
      if (!this.isCurrent(gen, key)) return;

      if (!res.ok) {
        const msg = await lifecycleActionErrorMessage(res, 'Failed to resume agent');
        if (!this.isCurrent(gen, key)) return;

        if (res.status === 409) {
          // Server rejected resume-only precondition (e.g. suspended -> stopped
          // race, owner mismatch, or already running). Recheck /app/load to
          // reflect the authoritative state.
          await this.reconcileAfterConflict(target, gen, key, ctrl.signal, msg);
          return;
        }

        this.state = {
          ...this.state,
          phase: 'asleep_prompt',
          dialogOpen: true,
          canResumeOwner: res.status === 403 ? false : this.state.canResumeOwner,
          errorMessage: msg,
        };
        this.emit();
        return;
      }
    } catch (err) {
      if (isAbortError(err) || !this.isCurrent(gen, key)) return;
      const msg = err instanceof Error && err.message ? err.message : 'Failed to resume agent';
      this.state = {
        ...this.state,
        phase: 'asleep_prompt',
        dialogOpen: true,
        errorMessage: msg,
      };
      this.emit();
      return;
    }

    // Step 3: Poll /app/load until the exact artifact/version/owner is available.
    try {
      await this.pollUntilReady(target, gen, key, ctrl.signal, 'resuming');
    } finally {
      if (this.activeAbort === ctrl) {
        this.activeAbort = null;
      }
    }
  }

  private async reconcileAfterConflict(
    target: AppLiveReadinessTarget,
    gen: number,
    key: string,
    signal: AbortSignal,
    conflictMessage: string
  ): Promise<void> {
    try {
      const check = await this.loadApp(
        target.artifactId,
        { seq: target.seq, mountId: makeReadinessMountId(), surface: 'web' },
        signal
      );
      if (!this.isCurrent(gen, key)) return;
      this.callbacks.onLoadObserved?.(check, target);

      const ownerName = check.ownerDisplayName || this.state.ownerDisplayName;
      if (this.ownerChanged(target, check)) {
        this.enterUnavailableNotice(
          target,
          ownerName,
          check.ownerAvailability ?? 'unavailable',
          'The owning agent for this app changed. Recheck before turning on Live.'
        );
        return;
      }
      if (check.enabled && check.ownerAvailability === 'available' && !check.ownerWaking) {
        this.completeReadyLive(target, true);
        return;
      }
      if (check.ownerWaking) {
        this.state = {
          phase: 'waking',
          dialogOpen: true,
          target: { ...target },
          ownerDisplayName: ownerName,
          ownerAvailability: check.ownerAvailability ?? '',
          ownerWaking: true,
          canResumeOwner: Boolean(check.canResumeOwner),
          errorMessage: '',
          explicitTrigger: true,
        };
        this.emit();
        await this.pollUntilReady(target, gen, key, signal, 'waking');
        return;
      }
      if (check.ownerAvailability === 'suspended' || check.ownerAvailability === 'auto_wake') {
        this.state = {
          phase: 'asleep_prompt',
          dialogOpen: true,
          target: { ...target },
          ownerDisplayName: ownerName,
          ownerAvailability: check.ownerAvailability,
          ownerWaking: false,
          canResumeOwner: Boolean(check.canResumeOwner),
          errorMessage: conflictMessage,
          explicitTrigger: true,
        };
        this.emit();
        return;
      }
      this.enterUnavailableNotice(
        target,
        ownerName,
        check.ownerAvailability ?? 'unavailable',
        this.unavailableReason(ownerName, check)
      );
    } catch (err) {
      if (isAbortError(err) || !this.isCurrent(gen, key)) return;
      this.enterUnavailableNotice(
        target,
        this.state.ownerDisplayName,
        'unavailable',
        conflictMessage
      );
    }
  }

  private applyCheckResult(
    res: AppLoadResponse,
    target: AppLiveReadinessTarget,
    gen: number,
    key: string,
    explicit: boolean
  ): void {
    this.callbacks.onLoadObserved?.(res, target);

    const resolvedTarget: AppLiveReadinessTarget = {
      ...target,
      ownerRef: target.ownerRef || res.ownerAgentId || '',
      ownerDisplayName: res.ownerDisplayName || target.ownerDisplayName,
    };
    const ownerName = res.ownerDisplayName || target.ownerDisplayName || '';
    const availability = res.ownerAvailability ?? '';
    const waking = Boolean(res.ownerWaking);
    const canResume = Boolean(res.canResumeOwner);

    if (this.ownerChanged(target, res)) {
      if (!explicit) {
        this.state = createInitialLiveReadinessState();
        this.emit();
        return;
      }
      this.enterUnavailableNotice(
        resolvedTarget,
        ownerName,
        availability || 'unavailable',
        'The owning agent for this app changed. Recheck before turning on Live.'
      );
      return;
    }

    if (res.enabled && availability === 'available' && !waking) {
      this.completeReadyLive(resolvedTarget, explicit);
      return;
    }

    // Saved Live preference on load must NEVER open the Resume dialog or wake
    // the owning agent automatically.
    if (!explicit) {
      this.state = {
        phase: 'idle',
        dialogOpen: false,
        target: resolvedTarget,
        ownerDisplayName: ownerName,
        ownerAvailability: availability,
        ownerWaking: waking,
        canResumeOwner: canResume,
        errorMessage: '',
        explicitTrigger: false,
      };
      this.emit();
      return;
    }

    if (waking) {
      this.state = {
        phase: 'waking',
        dialogOpen: true,
        target: resolvedTarget,
        ownerDisplayName: ownerName,
        ownerAvailability: availability,
        ownerWaking: true,
        canResumeOwner: canResume,
        errorMessage: '',
        explicitTrigger: true,
      };
      this.emit();
      const ctrl = this.activeAbort;
      if (ctrl) {
        void this.pollUntilReady(resolvedTarget, gen, key, ctrl.signal, 'waking');
      }
      return;
    }

    if (availability === 'suspended' || availability === 'auto_wake') {
      this.state = {
        phase: 'asleep_prompt',
        dialogOpen: true,
        target: resolvedTarget,
        ownerDisplayName: ownerName,
        ownerAvailability: availability,
        ownerWaking: false,
        canResumeOwner: canResume,
        errorMessage: '',
        explicitTrigger: true,
      };
      this.emit();
      return;
    }

    this.enterUnavailableNotice(
      resolvedTarget,
      ownerName,
      availability || 'unavailable',
      this.unavailableReason(ownerName, res)
    );
  }

  private async pollUntilReady(
    target: AppLiveReadinessTarget,
    gen: number,
    key: string,
    signal: AbortSignal,
    mode: 'resuming' | 'waking'
  ): Promise<void> {
    const startedAt = this.now();
    let attempt = 0;

    while (this.isCurrent(gen, key) && !signal.aborted) {
      const delay = this.pollDelaysMs[Math.min(attempt, this.pollDelaysMs.length - 1)] ?? 3000;
      attempt++;
      try {
        await this.sleep(delay, signal);
      } catch (err) {
        if (isAbortError(err) || !this.isCurrent(gen, key)) return;
        throw err;
      }
      if (!this.isCurrent(gen, key) || signal.aborted) return;

      try {
        const res = await this.loadApp(
          target.artifactId,
          { seq: target.seq, mountId: makeReadinessMountId(), surface: 'web' },
          signal
        );
        if (!this.isCurrent(gen, key)) return;
        this.callbacks.onLoadObserved?.(res, target);

        const ownerName = res.ownerDisplayName || this.state.ownerDisplayName;
        if (this.ownerChanged(target, res)) {
          this.enterUnavailableNotice(
            target,
            ownerName,
            res.ownerAvailability ?? 'unavailable',
            'The owning agent for this app changed. Recheck before turning on Live.'
          );
          return;
        }
        if (res.enabled && res.ownerAvailability === 'available' && !res.ownerWaking) {
          this.completeReadyLive(target, true);
          return;
        }
        if (res.ownerAvailability === 'unavailable' && !res.ownerWaking) {
          this.enterUnavailableNotice(
            target,
            ownerName,
            'unavailable',
            this.unavailableReason(ownerName, res)
          );
          return;
        }
        this.state = {
          ...this.state,
          phase: mode,
          ownerDisplayName: ownerName,
          ownerAvailability: res.ownerAvailability ?? this.state.ownerAvailability,
          ownerWaking: Boolean(res.ownerWaking),
          canResumeOwner: Boolean(res.canResumeOwner),
        };
        this.emit();
      } catch (err) {
        if (isAbortError(err) || !this.isCurrent(gen, key)) return;
        this.state = {
          ...this.state,
          phase: 'error_notice',
          dialogOpen: true,
          errorMessage: this.formatLoadError(err),
        };
        this.emit();
        return;
      }

      if (this.now() - startedAt >= this.maxPollDurationMs) {
        const label = this.state.ownerDisplayName || 'The owning agent';
        this.state = {
          ...this.state,
          phase: 'error_notice',
          dialogOpen: true,
          errorMessage: `${label} did not finish waking in time. Retry to check its status.`,
        };
        this.emit();
        return;
      }
    }
  }

  private ownerChanged(target: AppLiveReadinessTarget, res: AppLoadResponse): boolean {
    return Boolean(target.ownerRef && res.ownerAgentId && res.ownerAgentId !== target.ownerRef);
  }

  private completeReadyLive(target: AppLiveReadinessTarget, persist: boolean): void {
    this.activeKey = '';
    this.abortActive();
    this.state = createInitialLiveReadinessState();
    this.emit();
    this.callbacks.onReadyLive(target, persist);
  }

  private enterUnavailableNotice(
    target: AppLiveReadinessTarget,
    ownerDisplayName: string,
    ownerAvailability: AppOwnerAvailability | '',
    reason: string
  ): void {
    this.state = {
      phase: 'unavailable_notice',
      dialogOpen: true,
      target: { ...target },
      ownerDisplayName,
      ownerAvailability,
      ownerWaking: false,
      canResumeOwner: false,
      errorMessage: reason,
      explicitTrigger: true,
    };
    this.emit();
  }

  private unavailableReason(ownerDisplayName: string, res: AppLoadResponse): string {
    const name = ownerDisplayName || 'The owning agent';
    if (!res.enabled && res.ownerAvailability === 'available') {
      return 'Live mode is unavailable for this app version.';
    }
    return `${name} is currently unavailable (stopped, deleted, or in error) and cannot be resumed from here.`;
  }

  private formatLoadError(err: unknown): string {
    if (err instanceof AppApiError) {
      if (err.status === 403) {
        return 'You do not have permission to check Live readiness for this app.';
      }
      if (err.status === 404) {
        return 'This app version is no longer available.';
      }
      return err.message || 'Could not check owning agent status.';
    }
    if (err instanceof Error && err.message) {
      return err.message;
    }
    return 'Could not check owning agent status.';
  }
}
