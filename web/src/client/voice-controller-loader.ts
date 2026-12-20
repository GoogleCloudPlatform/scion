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
 * beforeunload that:
 * - is a no-op if Voice was never loaded in this tab;
 * - tears down controllers imported directly by <scion-page-voice> via
 *   registerVoiceTeardownHandler();
 * - tears down an in-flight lazy load immediately when its promise resolves.
 */

export type VoiceControllerModule = typeof import('./voice-controller.js');
export type VoiceTeardownReason = 'account_teardown' | 'unload';
export type VoiceTeardownHandler = (reason: VoiceTeardownReason) => void;

let pendingLoad: Promise<VoiceControllerModule> | null = null;
let loadedModule: VoiceControllerModule | null = null;
let registeredTeardown: VoiceTeardownHandler | null = null;
let pendingTeardownReason: VoiceTeardownReason | null = null;

/** Registers the active voice controller teardown handler on module load. */
export function registerVoiceTeardownHandler(handler: VoiceTeardownHandler): void {
  registeredTeardown = handler;
}

/** Returns the already-loaded controller module synchronously, or null if not yet loaded. */
export function getLoadedVoiceControllerModule(): VoiceControllerModule | null {
  return loadedModule;
}

/** Loads the Voice controller module once; retries on a subsequent call if loading failed. */
export function loadVoiceController(
  importer: () => Promise<VoiceControllerModule> = () => import('./voice-controller.js')
): Promise<VoiceControllerModule> {
  if (!pendingLoad) {
    pendingTeardownReason = null;
    const load = importer().then((mod) => {
      loadedModule = mod;
      registeredTeardown = mod.teardownVoiceController;
      if (pendingTeardownReason !== null) {
        const reason = pendingTeardownReason;
        pendingTeardownReason = null;
        try {
          mod.teardownVoiceController(reason);
        } catch (err) {
          console.error('[Voice] deferred teardown error:', err);
        }
      }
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
 * Synchronously tears down the Voice controller if it was loaded in this tab,
 * or schedules immediate teardown when an in-flight lazy load settles.
 * Never triggers a dynamic import when Voice has not been used.
 */
export function teardownVoiceControllerIfLoaded(reason: VoiceTeardownReason): void {
  const handler = registeredTeardown ?? loadedModule?.teardownVoiceController ?? null;
  if (handler) {
    pendingTeardownReason = null;
    try {
      handler(reason);
    } catch (err) {
      console.error('[Voice] teardown error:', err);
    }
    return;
  }
  if (pendingLoad) {
    pendingTeardownReason = reason;
  }
}

/** @internal test-only: resets loader state between unit tests. */
export function resetVoiceLoaderForTests(): void {
  pendingLoad = null;
  loadedModule = null;
  registeredTeardown = null;
  pendingTeardownReason = null;
}
