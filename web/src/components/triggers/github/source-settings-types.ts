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
import { GITHUB_SOURCE_KIND } from './constants.js';

/** Matches `MaxGitHubTriggersUnmatchedTextBytes` in `pkg/hub/handlers_github_trigger_settings.go`. */
export const MAX_UNMATCHED_COMMAND_TEXT_BYTES = 1024;

/** Matches `WarningGitHubTriggersMultiProjectRepo` in `pkg/hub/handlers_github_trigger_settings.go`. */
export const WARNING_MULTI_PROJECT_REPO = 'multi_project_repo';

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

export interface GitHubRoutingSummary {
  text: string;
  isWarning: boolean;
  primaryName?: string;
  otherProjects: string[];
}

/**
 * Returns true if the trigger is a `github` trigger without a preset `Match.Form`
 * (hand-written CEL advanced rule).
 */
export function isAdvancedGitHubRule(tr: TriggerDefinition): boolean {
  if (tr.source?.kind !== GITHUB_SOURCE_KIND) return false;
  const form = tr.match?.form;
  if (!form || typeof form !== 'object') return true;
  const preset = (form as Record<string, unknown>)['preset'];
  return typeof preset !== 'string' || preset.trim() === '';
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

/**
 * Formats the project-scoped repository routing view for the Project GitHub
 * page header (`GET /api/v1/projects/{id}/trigger-sources/github`).
 */
export function formatGitHubRoutingSummary(
  repo: string,
  routing: ProjectGitHubTriggerRoutingView | null | undefined,
  warnings?: string[]
): GitHubRoutingSummary | null {
  if (!routing) return null;
  const otherProjects = Array.isArray(routing.other_projects) ? routing.other_projects : [];
  const repoLabel = repo || 'this repository';

  if (routing.primary_project?.name) {
    const primaryName = routing.primary_project.name;
    const suffix = routing.is_primary ? ' (primary project)' : '';
    return {
      text: `Events for ${repoLabel} go to ${primaryName}${suffix}`,
      isWarning: false,
      primaryName,
      otherProjects,
    };
  }

  const hasMultiProjectWarning =
    (Array.isArray(warnings) && warnings.includes(WARNING_MULTI_PROJECT_REPO)) ||
    otherProjects.length > 0;
  if (hasMultiProjectWarning) {
    return {
      text: `Multiple projects share ${repoLabel} — events fan out to all`,
      isWarning: true,
      otherProjects,
    };
  }

  return null;
}
