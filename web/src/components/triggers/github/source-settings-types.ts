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
 * Types and pure helpers for M5.3b GitHub trigger source settings (unmatched
 * command replies, routing summary) and CEL-only advanced GitHub rules.
 */

import type { Capabilities } from '../../../shared/types.js';
import type { IntegrationReadiness } from '../../shared/integration-readiness.js';
import type { TriggerDefinition } from '../types.js';
import { GITHUB_SOURCE_KIND, isGitHubPageManagedTrigger } from './constants.js';

/** Matches `MaxGitHubTriggersUnmatchedTextBytes` in `pkg/hub/handlers_github_trigger_settings.go`. */
export const MAX_UNMATCHED_COMMAND_TEXT_BYTES = 1024;

export interface ProjectGitHubTriggerPrimaryRef {
  id: string;
  name: string;
}

export interface ProjectGitHubTriggerRoutingView {
  primary_project: ProjectGitHubTriggerPrimaryRef | null;
  is_primary: boolean;
  other_projects: string[];
  status?: string;
}

export interface ProjectGitHubTriggerSettings {
  unmatched_command_reply: boolean;
  unmatched_command_text: string;
  readiness: IntegrationReadiness;
  routing: ProjectGitHubTriggerRoutingView;
  warnings?: string[];
  _capabilities?: Capabilities;
}

/**
 * Returns true if the trigger is a `github` trigger that is not managed by the
 * Project GitHub page's preset forms (hand-written CEL, empty/whitespace preset,
 * or malformed preset form). Exact complement of `isGitHubPageManagedTrigger`
 * for `github` triggers.
 */
export function isAdvancedGitHubRule(tr: TriggerDefinition): boolean {
  if (tr.source?.kind !== GITHUB_SOURCE_KIND) return false;
  return !isGitHubPageManagedTrigger(tr);
}

/**
 * Computes UTF-8 byte length of a string (matches Go's `len(text)` validation).
 */
export function utf8ByteLength(text: string): number {
  return new TextEncoder().encode(text).length;
}

/**
 * Determines whether unmatched-command settings are editable based purely on
 * server signals (`_capabilities` on the settings payload and 403 responses).
 * Never makes client-side role or permission guesses.
 */
export function canConfigureGitHubTriggerSettings(
  settings: ProjectGitHubTriggerSettings | null,
  lockedBy403: boolean
): boolean {
  if (lockedBy403 || !settings) return false;
  if (settings._capabilities) {
    return settings._capabilities.actions.includes('configure');
  }
  return true;
}
