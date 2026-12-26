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
 * Single-flight dynamic loader for the local hotword detection engine.
 *
 * Imported only from voice-controller.ts (already lazy-loaded) and invoked ONLY
 * when the user explicitly arms hotword mode on this device.
 */

export type VoiceHotwordEngineModule = typeof import('./voice-hotword-engine.js');

let loadedModule: VoiceHotwordEngineModule | null = null;
let inflightLoad: Promise<VoiceHotwordEngineModule> | null = null;

export function loadVoiceHotwordEngine(): Promise<VoiceHotwordEngineModule> {
  if (loadedModule) return Promise.resolve(loadedModule);
  if (!inflightLoad) {
    inflightLoad = import('./voice-hotword-engine.js')
      .then((mod) => {
        loadedModule = mod;
        return mod;
      })
      .finally(() => {
        inflightLoad = null;
      });
  }
  return inflightLoad;
}

export function getLoadedVoiceHotwordEngineModule(): VoiceHotwordEngineModule | null {
  return loadedModule;
}
