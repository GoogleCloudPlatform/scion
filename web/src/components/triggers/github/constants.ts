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
 * Leaf constants for GitHub trigger extensions.
 *
 * Kept separate from `./types.ts` so `register.ts` can load without pulling
 * `trigger-list.ts` into the `project-github` route bundle.
 */

export const GITHUB_SOURCE_KIND = 'github';
export const GITHUB_COMMAND_PRESET_ID = 'github.command';
export const GITHUB_PR_OPENED_PRESET_ID = 'github.pr_opened';
export const GITHUB_PR_UPDATED_PRESET_ID = 'github.pr_updated';
export const GITHUB_ISSUE_OPENED_PRESET_ID = 'github.issue_opened';
export const GITHUB_LABEL_ADDED_PRESET_ID = 'github.label_added';
export const GITHUB_REVIEW_SUBMITTED_PRESET_ID = 'github.review_submitted';

export const GITHUB_EVENT_PRESET_IDS = [
  GITHUB_PR_OPENED_PRESET_ID,
  GITHUB_PR_UPDATED_PRESET_ID,
  GITHUB_ISSUE_OPENED_PRESET_ID,
  GITHUB_LABEL_ADDED_PRESET_ID,
  GITHUB_REVIEW_SUBMITTED_PRESET_ID,
] as const;

export type GitHubEventPresetId = (typeof GITHUB_EVENT_PRESET_IDS)[number];

export const GITHUB_COMMENT_ACTION_TYPE = 'github.comment';
export const GITHUB_COMMENT_DEFAULT_TARGET = 'event';

export type GitHubTokenPolicy = 'installation' | 'user_preferred' | '';

const EVENT_PRESET_SET = new Set<string>(GITHUB_EVENT_PRESET_IDS);

/** Returns true if `id` is one of the GitHub event automation preset IDs. */
export function isGitHubEventPresetId(id: unknown): id is GitHubEventPresetId {
  return typeof id === 'string' && EVENT_PRESET_SET.has(id);
}

/**
 * Closed vocabulary of GitHub trigger preset IDs authored and edited on the
 * Project GitHub page (`github.command` plus M5.3a event automation presets).
 */
export const GITHUB_PRESET_IDS: readonly string[] = [
  GITHUB_COMMAND_PRESET_ID,
  ...GITHUB_EVENT_PRESET_IDS,
] as const;

/**
 * Extracts the non-empty preset ID from a trigger's `match.form`, or returns
 * `null` if the trigger is not form-managed by a preset.
 */
export function getGitHubFormPreset(form: unknown): string | null {
  if (!form || typeof form !== 'object' || Array.isArray(form)) return null;
  const preset = (form as Record<string, unknown>)['preset'];
  return typeof preset === 'string' && preset.trim().length > 0 ? preset : null;
}

/**
 * Returns true if `form` is a well-formed `github.command` preset form
 * (plain object with `preset === 'github.command'`, an object `fields`, and a
 * non-empty `fields.command` string).
 */
export function isWellFormedGitHubCommandForm(form: unknown): boolean {
  if (!form || typeof form !== 'object' || Array.isArray(form)) return false;
  const rec = form as Record<string, unknown>;
  if (rec['preset'] !== GITHUB_COMMAND_PRESET_ID) return false;
  const rawFields = rec['fields'];
  if (!rawFields || typeof rawFields !== 'object' || Array.isArray(rawFields)) return false;
  const cmd = (rawFields as Record<string, unknown>)['command'];
  return typeof cmd === 'string' && cmd.trim().length > 0;
}

/**
 * Returns true if `form` is a well-formed GitHub event automation preset form
 * (plain object whose `preset` is in `GITHUB_EVENT_PRESET_IDS`).
 */
export function isWellFormedGitHubEventForm(form: unknown): boolean {
  if (!form || typeof form !== 'object' || Array.isArray(form)) return false;
  const rec = form as Record<string, unknown>;
  return isGitHubEventPresetId(rec['preset']);
}

/**
 * Returns true if the Project GitHub page can list and edit `rule`.
 * Shared between `register.ts` (`manage`), `github-automation-tab.ts` (via
 * `isGitHubCommandTrigger` / `isGitHubEventAutomationTrigger`),
 * `source-settings-types.ts` (`isAdvancedGitHubRule`, exact complement on
 * GitHub rules), and `github-source-card.ts` (automation counts).
 */
export function isGitHubPageManagedTrigger(rule: {
  source?: { kind?: string };
  match?: { form?: unknown };
}): boolean {
  if (rule.source?.kind !== GITHUB_SOURCE_KIND) return false;
  return (
    isWellFormedGitHubCommandForm(rule.match?.form) || isWellFormedGitHubEventForm(rule.match?.form)
  );
}

/**
 * Tracks resolved GitHub page availability per projectId inside the lazy
 * Triggers/GitHub chunk (kept out of `client/project-github.ts` exports so
 * `assets/main.js` does not grow).
 */
const githubPageAvailable = new Map<string, boolean>();

export function setGitHubPageAvailable(projectId: string, available: boolean): void {
  if (!projectId) return;
  githubPageAvailable.set(projectId, available);
}

export function getGitHubPageAvailable(projectId: string): boolean | undefined {
  return githubPageAvailable.get(projectId);
}
