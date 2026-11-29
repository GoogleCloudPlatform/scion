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
 * Reactive tab extension registry for `/projects/:id/github`.
 *
 * Kept in a standalone leaf module so tab providers (such as M5.1 Automation)
 * can register without creating a circular import with `project-github.ts`.
 */

import type { TemplateResult } from 'lit';
import type { ProjectGitHubInfo } from '../../shared/types.js';

export interface ProjectGitHubSummary {
  id: string;
  name: string;
  slug?: string;
}

export interface ProjectGitHubTabContext {
  projectId: string;
  project: ProjectGitHubSummary | null;
  info: ProjectGitHubInfo;
  onInfoChanged: (info: ProjectGitHubInfo) => void;
}

export interface ProjectGitHubTabExtension {
  id: string;
  label: string;
  /** Lower numbers appear first. Built-in tabs use 20 (agent-access) and 30 (connection). */
  order: number;
  /** Whether the tab requires an active GitHub App connection. Defaults to true. */
  requiresConnection?: boolean;
  /** Optional visibility gate (e.g. experiment flag for Automation in M5.1). */
  isEnabled?: () => boolean;
  /** Render the tab panel body. */
  render: (ctx: ProjectGitHubTabContext) => TemplateResult;
}

const registeredTabExtensions: ProjectGitHubTabExtension[] = [];
const tabChangeListeners = new Set<() => void>();

function notifyTabChangeListeners(): void {
  for (const listener of tabChangeListeners) {
    listener();
  }
}

/**
 * Register an additional tab on `/projects/{id}/github` (extension point for M5.1 Automation).
 * Notifies mounted `<scion-page-project-github>` instances so registrations that arrive
 * after initial render take effect immediately.
 */
export function registerProjectGitHubTab(ext: ProjectGitHubTabExtension): void {
  const idx = registeredTabExtensions.findIndex((t) => t.id === ext.id);
  if (idx >= 0) {
    registeredTabExtensions[idx] = ext;
  } else {
    registeredTabExtensions.push(ext);
  }
  notifyTabChangeListeners();
}

/** Return all currently enabled registered tab extensions. */
export function getRegisteredProjectGitHubTabs(): ProjectGitHubTabExtension[] {
  return registeredTabExtensions.filter((t) => !t.isEnabled || t.isEnabled());
}

/** Subscribe to tab registration changes. Returns an unsubscribe callback. */
export function subscribeProjectGitHubTabs(listener: () => void): () => void {
  tabChangeListeners.add(listener);
  return () => {
    tabChangeListeners.delete(listener);
  };
}

/** Remove all registered tab extensions (for unit tests). */
export function clearProjectGitHubTabsForTests(): void {
  registeredTabExtensions.length = 0;
  notifyTabChangeListeners();
}
