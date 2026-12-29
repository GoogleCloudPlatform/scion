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
 * Tests for interactive-app Live readiness and authorized owner-resume state
 * machine and trusted-chrome dialog (ptone/scion#13270).
 */

import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppApiError, type AppLoadResponse } from '../../client/artifacts-app.js';
import {
  AppLiveReadinessController,
  type AppLiveReadinessState,
  type AppLiveReadinessTarget,
} from './app-live-readiness.js';
import './app-resume-dialog.js';
import type { ScionAppResumeDialog } from './app-resume-dialog.js';

const TARGET: AppLiveReadinessTarget = {
  artifactId: 'art-app-1',
  seq: 3,
  ownerRef: 'agent-owner-1',
  ownerDisplayName: 'Analyst Agent',
};

function makeLoadResponse(overrides: Partial<AppLoadResponse> = {}): AppLoadResponse {
  return {
    seq: 3,
    currentSeq: 3,
    ownerAgentId: 'agent-owner-1',
    ownerDisplayName: 'Analyst Agent',
    ownerAvailability: 'available',
    ownerWaking: false,
    canResumeOwner: true,
    actions: [],
    enabled: true,
    binding: 'bind-1',
    ...overrides,
  };
}

function fastSleep(_ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) {
    return Promise.reject(new DOMException('Aborted', 'AbortError'));
  }
  return Promise.resolve();
}

describe('AppLiveReadinessController', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  it('keeps Live off during checking and activates only after available is confirmed', async () => {
    let resolveLoad!: (res: AppLoadResponse) => void;
    const loadApp = vi.fn(
      () =>
        new Promise<AppLoadResponse>((resolve) => {
          resolveLoad = resolve;
        })
    );
    const states: AppLiveReadinessState[] = [];
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      {
        onStateChange: (s) => states.push(s),
        onReadyLive,
      },
      { loadApp, sleep: fastSleep }
    );

    const p = ctrl.requestLive(TARGET);
    expect(ctrl.getState().phase).toBe('checking');
    expect(onReadyLive).not.toHaveBeenCalled();

    // Duplicate tap while checking is ignored.
    await ctrl.requestLive(TARGET);
    expect(loadApp).toHaveBeenCalledTimes(1);

    resolveLoad(makeLoadResponse({ ownerAvailability: 'available' }));
    await p;

    expect(ctrl.getState().phase).toBe('idle');
    expect(ctrl.getState().dialogOpen).toBe(false);
    expect(onReadyLive).toHaveBeenCalledTimes(1);
    expect(onReadyLive).toHaveBeenCalledWith(
      expect.objectContaining({ artifactId: TARGET.artifactId, seq: TARGET.seq }),
      true
    );
  });

  it('prompts authorized user to resume suspended owner, sends resumeOnly + expectedAgentId, and polls until available', async () => {
    const loadApp = vi
      .fn()
      // 1. Initial Live click -> suspended
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true })
      )
      // 2. Pre-dispatch check on confirmResume -> still suspended
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true })
      )
      // 3. First poll -> waking
      .mockResolvedValueOnce(
        makeLoadResponse({
          ownerAvailability: 'auto_wake',
          ownerWaking: true,
          canResumeOwner: true,
        })
      )
      // 4. Second poll -> available
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'available', ownerWaking: false })
      );

    const resumeOwner = vi.fn(() =>
      Promise.resolve(new Response(JSON.stringify({}), { status: 200 }))
    );
    const onReadyLive = vi.fn();
    const onLoadObserved = vi.fn();

    const ctrl = new AppLiveReadinessController(
      {
        onStateChange: () => {},
        onLoadObserved,
        onReadyLive,
      },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    expect(ctrl.getState().phase).toBe('asleep_prompt');
    expect(ctrl.getState().dialogOpen).toBe(true);
    expect(ctrl.getState().canResumeOwner).toBe(true);
    expect(onReadyLive).not.toHaveBeenCalled();

    // Confirm resume + duplicate tap while resuming.
    const resumePromise = ctrl.confirmResume();
    await ctrl.confirmResume();
    await resumePromise;

    expect(resumeOwner).toHaveBeenCalledTimes(1);
    expect(resumeOwner).toHaveBeenCalledWith(
      'agent-owner-1',
      { resumeOnly: true, expectedAgentId: 'agent-owner-1' },
      expect.any(AbortSignal)
    );
    expect(onReadyLive).toHaveBeenCalledTimes(1);
    expect(onLoadObserved).toHaveBeenCalledTimes(4);
    expect(ctrl.getState().phase).toBe('idle');
    expect(ctrl.getState().dialogOpen).toBe(false);
  });

  it('handles suspended -> waking race while dialog is open without sending another /start', async () => {
    const loadApp = vi
      .fn()
      // 1. Initial Live click -> suspended
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true })
      )
      // 2. Pre-dispatch check when user clicks Resume agent -> already waking!
      .mockResolvedValueOnce(
        makeLoadResponse({
          ownerAvailability: 'auto_wake',
          ownerWaking: true,
          canResumeOwner: true,
        })
      )
      // 3. Poll -> available
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'available', ownerWaking: false })
      );

    const resumeOwner = vi.fn();
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      {
        onStateChange: () => {},
        onReadyLive,
      },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    expect(ctrl.getState().phase).toBe('asleep_prompt');

    await ctrl.confirmResume();

    expect(resumeOwner).not.toHaveBeenCalled();
    expect(onReadyLive).toHaveBeenCalledTimes(1);
    expect(ctrl.getState().phase).toBe('idle');
  });

  it('handles suspended -> stopped race when server rejects resumeOnly with 409', async () => {
    const loadApp = vi
      .fn()
      // 1. Initial Live click -> suspended
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true })
      )
      // 2. Pre-dispatch check -> still appears suspended right before server transition
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true })
      )
      // 3. Recheck after 409 -> unavailable (stopped)
      .mockResolvedValueOnce(
        makeLoadResponse({
          ownerAvailability: 'unavailable',
          ownerWaking: false,
          canResumeOwner: true,
        })
      );

    const resumeOwner = vi.fn(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            error: { code: 'conflict', message: 'agent is not suspended and cannot be resumed' },
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        )
      )
    );
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      {
        onStateChange: () => {},
        onReadyLive,
      },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    await ctrl.confirmResume();

    expect(resumeOwner).toHaveBeenCalledTimes(1);
    expect(onReadyLive).not.toHaveBeenCalled();
    expect(ctrl.getState().phase).toBe('unavailable_notice');
    expect(ctrl.getState().dialogOpen).toBe(true);
  });

  it('already-waking owner on initial Live click rechecks without sending /start', async () => {
    const loadApp = vi
      .fn()
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'auto_wake', ownerWaking: true })
      )
      .mockResolvedValueOnce(
        makeLoadResponse({ ownerAvailability: 'available', ownerWaking: false })
      );
    const resumeOwner = vi.fn();
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    await vi.waitFor(() => {
      expect(onReadyLive).toHaveBeenCalledTimes(1);
    });
    expect(resumeOwner).not.toHaveBeenCalled();
  });

  it('saved Live preference on load never prompts or wakes an asleep owner', async () => {
    const loadApp = vi.fn(() =>
      Promise.resolve(makeLoadResponse({ ownerAvailability: 'suspended', canResumeOwner: true }))
    );
    const resumeOwner = vi.fn();
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    await ctrl.restoreSavedPreference(TARGET);

    expect(onReadyLive).not.toHaveBeenCalled();
    expect(resumeOwner).not.toHaveBeenCalled();
    expect(ctrl.getState().dialogOpen).toBe(false);
    expect(ctrl.getState().phase).toBe('idle');
  });

  it('saved Live preference on load activates Live when owner is already available', async () => {
    const loadApp = vi.fn(() =>
      Promise.resolve(makeLoadResponse({ ownerAvailability: 'available' }))
    );
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, sleep: fastSleep }
    );

    await ctrl.restoreSavedPreference(TARGET);

    expect(onReadyLive).toHaveBeenCalledWith(
      expect.objectContaining({ artifactId: TARGET.artifactId }),
      false
    );
    expect(ctrl.getState().dialogOpen).toBe(false);
  });

  it('Cancel aborts in-flight check, keeps Live off, and sends zero /start calls', async () => {
    let resolveLoad!: (res: AppLoadResponse) => void;
    const loadApp = vi.fn(
      () =>
        new Promise<AppLoadResponse>((resolve) => {
          resolveLoad = resolve;
        })
    );
    const resumeOwner = vi.fn();
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, resumeOwner, sleep: fastSleep }
    );

    const p = ctrl.requestLive(TARGET);
    ctrl.cancel();
    // Stale response resolves after cancel: must be dropped.
    resolveLoad(makeLoadResponse({ ownerAvailability: 'available' }));
    await p;

    expect(onReadyLive).not.toHaveBeenCalled();
    expect(resumeOwner).not.toHaveBeenCalled();
    expect(ctrl.getState().phase).toBe('idle');
    expect(ctrl.getState().dialogOpen).toBe(false);
  });

  it('shows error_notice with Retry on load error and recovers on recheck', async () => {
    const loadApp = vi
      .fn()
      .mockRejectedValueOnce(new AppApiError(500, 'internal', 'Hub temporarily unavailable'))
      .mockResolvedValueOnce(makeLoadResponse({ ownerAvailability: 'available' }));
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    expect(ctrl.getState().phase).toBe('error_notice');
    expect(ctrl.getState().dialogOpen).toBe(true);
    expect(ctrl.getState().errorMessage).toContain('Hub temporarily unavailable');
    expect(onReadyLive).not.toHaveBeenCalled();

    await ctrl.recheck();
    expect(onReadyLive).toHaveBeenCalledTimes(1);
    expect(ctrl.getState().phase).toBe('idle');
  });

  it('drops Live activation when ownerAgentId changes unexpectedly', async () => {
    const loadApp = vi.fn(() =>
      Promise.resolve(
        makeLoadResponse({ ownerAgentId: 'different-agent', ownerAvailability: 'available' })
      )
    );
    const onReadyLive = vi.fn();

    const ctrl = new AppLiveReadinessController(
      { onStateChange: () => {}, onReadyLive },
      { loadApp, sleep: fastSleep }
    );

    await ctrl.requestLive(TARGET);
    expect(onReadyLive).not.toHaveBeenCalled();
    expect(ctrl.getState().phase).toBe('unavailable_notice');
    expect(ctrl.getState().errorMessage).toContain('owning agent');
  });

  it('hides Resume agent for unpermitted viewer in <scion-app-resume-dialog>', async () => {
    const dialog = document.createElement('scion-app-resume-dialog') as ScionAppResumeDialog;
    dialog.open = true;
    dialog.readiness = {
      phase: 'asleep_prompt',
      dialogOpen: true,
      target: TARGET,
      ownerDisplayName: 'Analyst Agent',
      ownerAvailability: 'suspended',
      ownerWaking: false,
      canResumeOwner: false,
      errorMessage: '',
      explicitTrigger: true,
    };
    document.body.appendChild(dialog);
    await dialog.updateComplete;

    expect(dialog.shadowRoot!.querySelector('[data-testid="app-resume-confirm"]')).toBeNull();
    expect(
      dialog.shadowRoot!.querySelector('[data-testid="app-resume-cancel"]')?.textContent
    ).toContain('Close');
    expect(
      dialog.shadowRoot!.querySelector('[data-testid="app-resume-message"]')?.textContent
    ).toContain('do not have permission');
  });

  it('renders Resume agent for permitted viewer, Recheck for unavailable, and Retry for error', async () => {
    const dialog = document.createElement('scion-app-resume-dialog') as ScionAppResumeDialog;
    dialog.open = true;
    dialog.readiness = {
      phase: 'asleep_prompt',
      dialogOpen: true,
      target: TARGET,
      ownerDisplayName: 'Analyst Agent',
      ownerAvailability: 'suspended',
      ownerWaking: false,
      canResumeOwner: true,
      errorMessage: '',
      explicitTrigger: true,
    };
    document.body.appendChild(dialog);
    await dialog.updateComplete;

    const confirmBtn = dialog.shadowRoot!.querySelector(
      '[data-testid="app-resume-confirm"]'
    ) as HTMLElement;
    expect(confirmBtn).not.toBeNull();
    expect(confirmBtn.textContent).toContain('Resume agent');

    const onConfirm = vi.fn();
    dialog.addEventListener('app-resume-confirm', onConfirm);
    confirmBtn.click();
    expect(onConfirm).toHaveBeenCalledTimes(1);

    dialog.readiness = {
      ...dialog.readiness,
      phase: 'unavailable_notice',
      errorMessage: 'Agent is stopped.',
    };
    await dialog.updateComplete;
    expect(dialog.shadowRoot!.querySelector('[data-testid="app-resume-recheck"]')).not.toBeNull();
    expect(dialog.shadowRoot!.querySelector('[data-testid="app-resume-confirm"]')).toBeNull();

    dialog.readiness = {
      ...dialog.readiness,
      phase: 'error_notice',
      errorMessage: 'Network failure.',
    };
    await dialog.updateComplete;
    expect(dialog.shadowRoot!.querySelector('[data-testid="app-resume-retry"]')).not.toBeNull();
  });
});
