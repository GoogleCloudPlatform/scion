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
 * Lightweight, event-driven client cache for contextual project sidebar
 * navigation (`scion-nav`).
 *
 * Keyed by `projectId`, it stores the project's display name, `_capabilities`
 * (gating Message Policies and Settings), and live `waitingOnYouDecisionsCount`
 * (refreshed on SSE decision events). Deep links into `/projects/:id/*` work
 * when `project-detail.ts` is not mounted, while `project-detail.ts` seeds the
 * cache on load to avoid duplicate API requests.
 */

import { canAny, type Capabilities, type Project } from '../shared/types.js';
import { decisionsEnabled } from '../utils/feature-flags.js';
import { apiFetch } from './api.js';
import {
  fetchProjectGitHub,
  getProjectGitHubVisibility,
  setProjectGitHubVisibility,
} from './project-github.js';
import { stateManager } from './state.js';

export const PROJECT_NAV_CONTEXT_EVENT = 'scion:project-nav-context-changed';

export interface ProjectNavContext {
  projectId: string;
  name: string;
  capabilities?: Capabilities | undefined;
  hasGitRemote?: boolean | undefined;
  waitingOnYouDecisionsCount: number;
  loaded: boolean;
  decisionsLoaded: boolean;
}

const contextCache = new Map<string, ProjectNavContext>();
const inflightProjectFetches = new Map<string, Promise<ProjectNavContext>>();
const inflightDecisionFetches = new Map<string, Promise<number>>();
let activeNavPath = '';
let activeNavProjectId: string | null = null;

export function normalizeNavPathname(path: string): string {
  return path.split(/[?#]/, 1)[0].replace(/\/+$/, '') || '/';
}

/**
 * Bind a non-`/projects/:id` route (such as `/agents/:id`) to a project's
 * contextual sidebar. Passing a null/empty `projectId` clears the binding when
 * `path` matches the current owner (or when `path` is empty).
 */
export function setActiveNavProject(path: string, projectId: string | null): void {
  const normalizedPath = path ? normalizeNavPathname(path) : '';
  if (!projectId) {
    if (activeNavProjectId && (!normalizedPath || activeNavPath === normalizedPath)) {
      activeNavPath = '';
      activeNavProjectId = null;
      emitContextChanged(null);
    }
    return;
  }
  if (!normalizedPath || (activeNavPath === normalizedPath && activeNavProjectId === projectId)) {
    return;
  }
  activeNavPath = normalizedPath;
  activeNavProjectId = projectId;
  emitContextChanged(null);
}

/**
 * Return the active contextual project ID for `currentPath`, or `null` when
 * no binding matches `currentPath`.
 */
export function getActiveNavProject(currentPath: string): string | null {
  return activeNavProjectId && normalizeNavPathname(currentPath) === activeNavPath
    ? activeNavProjectId
    : null;
}

// Reference-counted SSE watchers per projectId (desktop + mobile drawer navs share one listener).
const decisionWatchers = new Map<string, number>();
const decisionRefreshTimers = new Map<string, ReturnType<typeof setTimeout>>();
let sseListening = false;

function displayNameFromProject(project: Pick<Project, 'name' | 'slug'>): string {
  return (
    (typeof project.name === 'string' && project.name.trim()) ||
    (typeof project.slug === 'string' && project.slug.trim()) ||
    ''
  );
}

function capabilitiesEqual(a?: Capabilities, b?: Capabilities): boolean {
  const actionsA = a?.actions ?? [];
  const actionsB = b?.actions ?? [];
  return actionsA.length === actionsB.length && actionsA.every((v, i) => v === actionsB[i]);
}

function emitContextChanged(ctx: ProjectNavContext | null): void {
  if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
    window.dispatchEvent(
      new CustomEvent<ProjectNavContext | null>(PROJECT_NAV_CONTEXT_EVENT, {
        detail: ctx ? { ...ctx } : null,
      })
    );
  }
}

function getOrCreateEntry(projectId: string): ProjectNavContext {
  let entry = contextCache.get(projectId);
  if (!entry) {
    entry = {
      projectId,
      name: '',
      waitingOnYouDecisionsCount: 0,
      loaded: false,
      decisionsLoaded: false,
    };
    contextCache.set(projectId, entry);
  }
  return entry;
}

/**
 * Synchronously read the cached navigation context for `projectId`.
 * Falls back to `stateManager.getProject(projectId)` when available so the
 * sidebar can display the project name immediately on navigation.
 */
export function getProjectNavContext(projectId: string): ProjectNavContext | undefined {
  if (!projectId) return undefined;
  const cached = contextCache.get(projectId);
  if (cached) return cached;

  const fromState = stateManager.getProject(projectId);
  if (fromState) {
    return {
      projectId,
      name: displayNameFromProject(fromState),
      capabilities: fromState._capabilities,
      hasGitRemote: Boolean(fromState.gitRemote),
      waitingOnYouDecisionsCount: 0,
      loaded: false,
      decisionsLoaded: false,
    };
  }
  return undefined;
}

/**
 * Seed the project nav context cache from an already-loaded `Project` object
 * (e.g. from `project-detail.ts` or SSR hydration) so the sidebar does not
 * issue a duplicate `GET /api/v1/projects/:id` request.
 */
export function seedProjectNavContext(project: Project): ProjectNavContext {
  const projectId = project.id;
  const entry = getOrCreateEntry(projectId);
  const nextName = displayNameFromProject(project);
  const nextCaps = project._capabilities;
  const nextHasRemote = Boolean(project.gitRemote);

  const changed =
    entry.name !== nextName ||
    !capabilitiesEqual(entry.capabilities, nextCaps) ||
    entry.hasGitRemote !== nextHasRemote ||
    !entry.loaded;

  entry.name = nextName;
  entry.capabilities = nextCaps;
  entry.hasGitRemote = nextHasRemote;
  entry.loaded = true;

  if (changed) {
    emitContextChanged(entry);
  }
  return entry;
}

/**
 * Update the cached `waitingOnYouDecisionsCount` for `projectId` and notify
 * listeners if the count changed.
 */
export function setProjectNavDecisionsCount(projectId: string, count: number): void {
  if (!projectId) return;
  const normalized = Number.isFinite(count) && count > 0 ? Math.floor(count) : 0;
  const entry = getOrCreateEntry(projectId);
  const changed = entry.waitingOnYouDecisionsCount !== normalized || !entry.decisionsLoaded;
  entry.waitingOnYouDecisionsCount = normalized;
  entry.decisionsLoaded = true;
  if (changed) {
    emitContextChanged(entry);
  }
}

/**
 * Ensure project metadata (`name`, `_capabilities`, and GitHub visibility) is
 * loaded for `projectId`. Concurrent calls share a single in-flight request.
 */
export function ensureProjectNavContext(projectId: string): Promise<ProjectNavContext> {
  if (!projectId) {
    return Promise.resolve({
      projectId: '',
      name: '',
      waitingOnYouDecisionsCount: 0,
      loaded: true,
      decisionsLoaded: false,
    });
  }

  const cached = contextCache.get(projectId);
  if (cached?.loaded) {
    return Promise.resolve(cached);
  }

  const inflight = inflightProjectFetches.get(projectId);
  if (inflight) return inflight;

  const req = (async (): Promise<ProjectNavContext> => {
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}`, {
        authErrors: 'caller',
        suppressAccessDeniedToast: true,
      });
      if (res.ok) {
        const raw = (await res.json()) as Project | { project?: Project };
        const project =
          raw && typeof raw === 'object' && 'project' in raw && raw.project
            ? raw.project
            : (raw as Project);
        if (project && typeof project.id === 'string' && project.id) {
          stateManager.seedProjects([project]);
          const entry = seedProjectNavContext(project);
          // Resolve GitHub visibility when deep-linking directly to a sub-page
          // for project owners/admins (Integrations is owner/admin-only).
          if (
            canAny(project._capabilities, 'update', 'delete', 'manage') &&
            getProjectGitHubVisibility(projectId) === undefined
          ) {
            if (project.gitRemote) {
              void fetchProjectGitHub(projectId);
            } else {
              setProjectGitHubVisibility(projectId, false);
            }
          }
          return entry;
        }
      }
      const entry = getOrCreateEntry(projectId);
      entry.loaded = true;
      return entry;
    } catch {
      return getOrCreateEntry(projectId);
    } finally {
      inflightProjectFetches.delete(projectId);
    }
  })();

  inflightProjectFetches.set(projectId, req);
  return req;
}

/**
 * Fetch live `waitingOnYou` decision count (`tab=pending&limit=0`) for the
 * sidebar badge. No-ops when `web.decisions` is disabled.
 */
export function ensureProjectNavDecisionsCount(projectId: string, force = false): Promise<number> {
  if (!projectId || !decisionsEnabled()) {
    return Promise.resolve(0);
  }

  const cached = contextCache.get(projectId);
  if (cached?.decisionsLoaded && !force) {
    return Promise.resolve(cached.waitingOnYouDecisionsCount);
  }

  const inflight = inflightDecisionFetches.get(projectId);
  if (inflight) return inflight;

  const req = (async (): Promise<number> => {
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(projectId)}/decisions?tab=pending&limit=0`,
        { suppressAccessDeniedToast: true }
      );
      if (!res.ok) throw new Error();
      const data = (await res.json()) as { counts?: { waitingOnYou?: number } } | null;
      const count = typeof data?.counts?.waitingOnYou === 'number' ? data.counts.waitingOnYou : 0;
      setProjectNavDecisionsCount(projectId, count);
      return count;
    } catch {
      const entry = contextCache.get(projectId);
      if (entry && (entry.waitingOnYouDecisionsCount !== 0 || entry.decisionsLoaded)) {
        entry.waitingOnYouDecisionsCount = 0;
        entry.decisionsLoaded = false;
        emitContextChanged(entry);
      }
      return 0;
    } finally {
      inflightDecisionFetches.delete(projectId);
    }
  })();

  inflightDecisionFetches.set(projectId, req);
  return req;
}

function scheduleDecisionsRefresh(projectId: string): void {
  if (!decisionsEnabled()) return;
  const existing = decisionRefreshTimers.get(projectId);
  if (existing !== undefined) {
    clearTimeout(existing);
  }
  const timer = setTimeout(() => {
    decisionRefreshTimers.delete(projectId);
    if ((decisionWatchers.get(projectId) ?? 0) > 0 && decisionsEnabled()) {
      void ensureProjectNavDecisionsCount(projectId, true);
    }
  }, 100);
  decisionRefreshTimers.set(projectId, timer);
}

function handleDecisionEvent(eventProjectId?: string): void {
  if (!decisionsEnabled()) return;
  for (const [watchedProjectId, count] of decisionWatchers.entries()) {
    if (count <= 0) continue;
    if (eventProjectId && eventProjectId !== watchedProjectId) continue;
    scheduleDecisionsRefresh(watchedProjectId);
  }
}

const onDecisionUpdated = (e: Event): void => {
  const raw = (e as CustomEvent).detail as {
    data?: { projectId?: string };
    projectId?: string;
  } | null;
  const data = raw?.data ?? raw;
  handleDecisionEvent(data?.projectId);
};

const onChatMessageReceived = (e: Event): void => {
  const raw = (e as CustomEvent).detail as {
    data?: { projectId?: string; type?: string; decisions?: unknown };
    projectId?: string;
    type?: string;
    decisions?: unknown;
  } | null;
  const data = raw?.data ?? raw;
  if (data?.type !== 'decision-prompt' && !Array.isArray(data?.decisions)) return;
  handleDecisionEvent(data?.projectId);
};

const onSseResync = (): void => {
  handleDecisionEvent();
};

const SSE_LISTENERS: ReadonlyArray<
  readonly [Parameters<typeof stateManager.addEventListener>[0], EventListener]
> = [
  ['decision-updated', onDecisionUpdated],
  ['chat-message-received', onChatMessageReceived],
  ['connected', onSseResync],
  ['agents-resync', onSseResync],
];

function syncSseListeners(): void {
  const hasAny = decisionWatchers.size > 0;
  if (hasAny === sseListening) return;
  const op = hasAny ? 'addEventListener' : 'removeEventListener';
  for (const [ev, fn] of SSE_LISTENERS) {
    stateManager[op](ev, fn);
  }
  sseListening = hasAny;
}

/**
 * Subscribe to SSE decision count updates for `projectId`. Returns an
 * unsubscribe function to call when leaving the project or disconnecting.
 */
export function subscribeProjectNavDecisions(projectId: string): () => void {
  if (!projectId) return () => {};
  decisionWatchers.set(projectId, (decisionWatchers.get(projectId) ?? 0) + 1);
  syncSseListeners();

  let active = true;
  return () => {
    if (!active) return;
    active = false;
    const next = (decisionWatchers.get(projectId) ?? 1) - 1;
    if (next <= 0) {
      decisionWatchers.delete(projectId);
      const timer = decisionRefreshTimers.get(projectId);
      if (timer !== undefined) {
        clearTimeout(timer);
        decisionRefreshTimers.delete(projectId);
      }
    } else {
      decisionWatchers.set(projectId, next);
    }
    syncSseListeners();
  };
}

/** Clear all cached context, in-flight requests, and SSE subscriptions (for unit tests). */
export function resetProjectNavContextForTests(): void {
  contextCache.clear();
  inflightProjectFetches.clear();
  inflightDecisionFetches.clear();
  activeNavPath = '';
  activeNavProjectId = null;
  for (const timer of decisionRefreshTimers.values()) {
    clearTimeout(timer);
  }
  decisionRefreshTimers.clear();
  decisionWatchers.clear();
  syncSseListeners();
}
