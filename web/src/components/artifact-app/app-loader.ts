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

export type {
  ArtifactAppController,
  ArtifactAppMountOptions,
  ArtifactAppStateSnapshot,
} from './app-controller.js';
export type { AppPendingProposal } from './app-confirm-dialog.js';

const controllerModule = import.meta.glob('./app-controller.ts');
const dialogModule = import.meta.glob('./app-confirm-dialog.ts');
const panelModule = import.meta.glob('./app-panel.ts');

export interface LoadedArtifactApp {
  createController(
    onStateChange: (snapshot: ArtifactAppStateSnapshot) => void
  ): ArtifactAppController;
}

let pending: Promise<LoadedArtifactApp> | null = null;

export function loadArtifactAppModule(): Promise<LoadedArtifactApp> {
  if (!pending) {
    const loadCtrl = controllerModule['./app-controller.ts'];
    const loadDialog = dialogModule['./app-confirm-dialog.ts'];
    const loadPanel = panelModule['./app-panel.ts'];
    const p =
      typeof loadCtrl === 'function' &&
      typeof loadDialog === 'function' &&
      typeof loadPanel === 'function'
        ? Promise.all([loadCtrl(), loadDialog(), loadPanel()]).then(([ctrlMod]) => {
            const m = ctrlMod as {
              ArtifactAppController: new (
                onStateChange: (snapshot: ArtifactAppStateSnapshot) => void
              ) => ArtifactAppController;
            };
            return {
              createController: (onStateChange: (snapshot: ArtifactAppStateSnapshot) => void) =>
                new m.ArtifactAppController(onStateChange),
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
