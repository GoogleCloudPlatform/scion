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
 * Single-flight lazy loader for the interactive artifact app controller,
 * confirmation dialog, and trusted result panel. Keeps artifact-app/* out of
 * artifact-detail.ts's static closure so bundle budgets remain unchanged.
 */

import type { ArtifactAppController, ArtifactAppStateSnapshot } from './app-controller.js';
import type {
  AppLiveReadinessCallbacks,
  AppLiveReadinessController,
  AppLiveReadinessDeps,
  AppLiveReadinessPhase,
} from './app-live-readiness.js';

export type {
  ArtifactAppController,
  ArtifactAppMountOptions,
  ArtifactAppStateSnapshot,
} from './app-controller.js';
export type { AppPendingProposal } from './app-confirm-dialog.js';
export type {
  AppLiveReadinessCallbacks,
  AppLiveReadinessController,
  AppLiveReadinessDeps,
  AppLiveReadinessPhase,
  AppLiveReadinessState,
  AppLiveReadinessTarget,
} from './app-live-readiness.js';

export type CompactAppFeedbackVariant = 'progress' | 'success' | 'error';

export interface CompactAppFeedback {
  variant: CompactAppFeedbackVariant;
  icon: 'arrow-repeat' | 'check-circle' | 'exclamation-triangle';
  label: string;
  detail: string;
  actionLabel?: string;
  actionKind?: 'reconnect';
}

/**
 * Computes a compact toolbar status indicator when the Scion app panel is
 * closed, keeping action progress, completion, and failures visible without
 * forcing the panel open.
 */
export function describeCompactAppFeedback(
  app: ArtifactAppStateSnapshot | null | undefined,
  readinessPhase?: AppLiveReadinessPhase
): CompactAppFeedback | null {
  if (!app || app.panelOpen) return null;
  if (readinessPhase === 'resuming') {
    const label = app.ownerDisplayName ? `Resuming ${app.ownerDisplayName}…` : 'Resuming agent…';
    return {
      variant: 'progress',
      icon: 'arrow-repeat',
      label,
      detail: label,
    };
  }
  if (readinessPhase === 'waking' || app.ownerWaking) {
    const label = app.ownerDisplayName ? `Waking ${app.ownerDisplayName}…` : 'Waking agent…';
    return {
      variant: 'progress',
      icon: 'arrow-repeat',
      label,
      detail: label,
    };
  }
  if (readinessPhase === 'checking') {
    return {
      variant: 'progress',
      icon: 'arrow-repeat',
      label: 'Checking Live…',
      detail: 'Checking owning agent readiness…',
    };
  }
  if (app.submitting) {
    return {
      variant: 'progress',
      icon: 'arrow-repeat',
      label: 'Sending…',
      detail: 'Sending action…',
    };
  }
  if (app.sessionRecovering) {
    return {
      variant: 'progress',
      icon: 'arrow-repeat',
      label: 'Reconnecting…',
      detail: 'Refreshing app session and saved state…',
    };
  }
  if (app.bindingExpired) {
    const detail =
      app.sessionRecoveryError ||
      'App session expired — no action was sent. Reconnect to refresh saved state before trying again.';
    return {
      variant: 'error',
      icon: 'exclamation-triangle',
      label: detail.toLowerCase().includes('disconnected')
        ? 'Session disconnected'
        : 'Session expired',
      detail,
      actionLabel: 'Reconnect',
      actionKind: 'reconnect',
    };
  }
  if (app.statusError) {
    return {
      variant: 'error',
      icon: 'exclamation-triangle',
      label: app.statusError,
      detail: app.statusError,
    };
  }
  const req = app.activeRequest;
  if (req) {
    const match = app.actions.find((a) => a.name === req.action);
    const actionLabel = req.action === 'modify_app' ? 'Edit app' : match?.label || req.action;
    if (req.state === 'queued' || req.state === 'claimed' || req.state === 'sent') {
      if (!app.polling) {
        return null;
      }
      const label =
        app.ownerAvailability === 'auto_wake' && req.state === 'queued'
          ? 'Waking agent…'
          : `${actionLabel}…`;
      return {
        variant: 'progress',
        icon: 'arrow-repeat',
        label,
        detail: `${actionLabel}: ${req.state}`,
      };
    }
    if (req.state === 'completed') {
      if (!app.completedFeedbackVisible) {
        return null;
      }
      return {
        variant: 'success',
        icon: 'check-circle',
        label: `${actionLabel} · Done`,
        detail: `${actionLabel} completed`,
      };
    }
    if (req.state === 'failed' || req.state === 'expired' || req.state === 'canceled') {
      const suffix =
        req.state === 'failed' ? 'Failed' : req.state === 'expired' ? 'Expired' : 'Canceled';
      return {
        variant: 'error',
        icon: 'exclamation-triangle',
        label: `${actionLabel} · ${suffix}`,
        detail: req.error ? `${actionLabel}: ${req.error}` : `${actionLabel}: ${suffix}`,
      };
    }
  }
  if (!app.autoConfirm && app.autoConfirmPausedReason) {
    return {
      variant: 'error',
      icon: 'exclamation-triangle',
      label: app.autoConfirmPausedReason,
      detail: app.autoConfirmPausedReason,
    };
  }
  return null;
}

const controllerModule = import.meta.glob('./app-controller.ts');
const dialogModule = import.meta.glob('./app-confirm-dialog.ts');
const panelModule = import.meta.glob('./app-panel.ts');
const readinessModule = import.meta.glob('./app-live-readiness.ts');
const resumeDialogModule = import.meta.glob('./app-resume-dialog.ts');

export interface LoadedArtifactApp {
  createController(
    onStateChange: (snapshot: ArtifactAppStateSnapshot) => void
  ): ArtifactAppController;
  createLiveReadinessController(
    callbacks: AppLiveReadinessCallbacks,
    deps?: AppLiveReadinessDeps
  ): AppLiveReadinessController;
}

let pending: Promise<LoadedArtifactApp> | null = null;

export function loadArtifactAppModule(): Promise<LoadedArtifactApp> {
  if (!pending) {
    const loadCtrl = controllerModule['./app-controller.ts'];
    const loadDialog = dialogModule['./app-confirm-dialog.ts'];
    const loadPanel = panelModule['./app-panel.ts'];
    const loadReadiness = readinessModule['./app-live-readiness.ts'];
    const loadResumeDialog = resumeDialogModule['./app-resume-dialog.ts'];
    const p =
      typeof loadCtrl === 'function' &&
      typeof loadDialog === 'function' &&
      typeof loadPanel === 'function' &&
      typeof loadReadiness === 'function' &&
      typeof loadResumeDialog === 'function'
        ? Promise.all([
            loadCtrl(),
            loadDialog(),
            loadPanel(),
            loadReadiness(),
            loadResumeDialog(),
          ]).then(([ctrlMod, , , readinessMod]) => {
            const m = ctrlMod as {
              ArtifactAppController: new (
                onStateChange: (snapshot: ArtifactAppStateSnapshot) => void
              ) => ArtifactAppController;
            };
            const rm = readinessMod as {
              AppLiveReadinessController: new (
                callbacks: AppLiveReadinessCallbacks,
                deps?: AppLiveReadinessDeps
              ) => AppLiveReadinessController;
            };
            return {
              createController: (onStateChange: (snapshot: ArtifactAppStateSnapshot) => void) =>
                new m.ArtifactAppController(onStateChange),
              createLiveReadinessController: (
                callbacks: AppLiveReadinessCallbacks,
                deps?: AppLiveReadinessDeps
              ) => new rm.AppLiveReadinessController(callbacks, deps),
            };
          })
        : Promise.reject(new Error('Interactive app module missing'));
    pending = p;
    p.catch(() => {
      if (pending === p) pending = null;
    });
  }
  return pending;
}
