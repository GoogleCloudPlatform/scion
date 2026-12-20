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
 * Single-flight lazy loader for the Voice Mode capture controller.
 *
 * Keeps all voice protocol, WebSocket, and Web Audio code out of assets/main.js.
 * Provides a synchronous teardown hook for ACCOUNT_TEARDOWN_EVENT and
 * beforeunload that is a no-op if Voice was never loaded in this tab.
 */

export type VoiceControllerModule = typeof import('./voice-controller.js');
export type VoiceTeardownReason = 'account_teardown' | 'unload';

let pendingLoad: Promise<VoiceControllerModule> | null = null;
let loadedModule: VoiceControllerModule | null = null;

/** Loads the Voice controller module once; retries on a subsequent call if loading failed. */
export function loadVoiceController(): Promise<VoiceControllerModule> {
  if (!pendingLoad) {
    const load = import('./voice-controller.js').then((mod) => {
      loadedModule = mod;
      return mod;
    });
    pendingLoad = load;
    load.catch(() => {
      if (pendingLoad === load) pendingLoad = null;
    });
  }
  return pendingLoad;
}

/**
 * Synchronously tears down the Voice controller if it was loaded in this tab.
 * Never triggers a dynamic import when Voice has not been used.
 */
export function teardownVoiceControllerIfLoaded(reason: VoiceTeardownReason): void {
  if (!loadedModule) return;
  try {
    loadedModule.teardownVoiceController(reason);
  } catch (err) {
    console.error('[Voice] teardown error:', err);
  }
}
