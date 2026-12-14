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
 * Hub-authoritative availability probe and shared preset cache for the
 * `agent_lifecycle` trigger source.
 *
 * Visibility is strictly driven by `GET /api/v1/trigger-presets?source=agent_lifecycle`:
 * `200` with a non-empty array marks the source available and populates the shared
 * preset cache; `200 []`, `404`, any other non-OK status, or a network error marks
 * the source unavailable (default `false`).
 */

import { apiFetch } from '../../../client/api.js';
import { notifySourceExtensionsChanged } from '../source-extensions.js';
import { AGENT_LIFECYCLE_SOURCE_KIND, type AgentLifecycleTriggerPresetSchema } from './types.js';

let available = false;
let cachedPresets: AgentLifecycleTriggerPresetSchema[] | null = null;
let inflightProbe: Promise<AgentLifecycleTriggerPresetSchema[]> | null = null;

/** Returns true only when the Hub reported `agent_lifecycle` presets available. */
export function isAgentLifecycleAvailable(): boolean {
  return available;
}

/** Returns cached presets from the last successful Hub probe, if any. */
export function getCachedAgentLifecyclePresets(): AgentLifecycleTriggerPresetSchema[] | null {
  return cachedPresets ? [...cachedPresets] : null;
}

/**
 * Probes `GET /api/v1/trigger-presets?source=agent_lifecycle` once per
 * concurrent caller set, updates availability and shared preset cache, and
 * notifies mounted trigger views whenever availability transitions.
 */
export function probeAgentLifecycleAvailability(): Promise<AgentLifecycleTriggerPresetSchema[]> {
  if (inflightProbe) {
    return inflightProbe;
  }

  const p = (async (): Promise<AgentLifecycleTriggerPresetSchema[]> => {
    let nextAvailable = false;
    let nextPresets: AgentLifecycleTriggerPresetSchema[] = [];

    try {
      const res = await apiFetch(
        `/api/v1/trigger-presets?source=${encodeURIComponent(AGENT_LIFECYCLE_SOURCE_KIND)}`,
        { suppressAccessDeniedToast: true }
      );
      if (res.ok) {
        const data = (await res.json()) as unknown;
        if (Array.isArray(data) && data.length > 0) {
          nextPresets = data as AgentLifecycleTriggerPresetSchema[];
          nextAvailable = true;
        }
      }
    } catch {
      nextAvailable = false;
      nextPresets = [];
    }

    const changed = nextAvailable !== available;
    available = nextAvailable;
    cachedPresets = nextAvailable ? nextPresets : [];
    if (changed) {
      notifySourceExtensionsChanged();
    }
    return [...nextPresets];
  })();

  const tracked: Promise<AgentLifecycleTriggerPresetSchema[]> = p.finally(() => {
    if (inflightProbe === tracked) {
      inflightProbe = null;
    }
  });
  inflightProbe = tracked;

  return tracked;
}

/**
 * @internal test-only: resets module-level availability and preset cache state.
 */
export function resetAgentLifecycleAvailabilityForTests(opts?: {
  available?: boolean;
  presets?: AgentLifecycleTriggerPresetSchema[] | null;
}): void {
  available = opts?.available ?? false;
  cachedPresets = opts?.presets !== undefined ? opts.presets : null;
  inflightProbe = null;
}
