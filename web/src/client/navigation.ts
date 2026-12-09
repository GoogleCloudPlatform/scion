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
 * Base-path-aware navigation helpers for components.
 *
 * Components must not import `client/main.ts` (its module load boots the
 * app) or call `window.history.pushState` / `replaceState` themselves (raw
 * calls skip the base-path prefix the UI needs when served under a proxy
 * path). They use these helpers instead; an ESLint rule enforces this.
 *
 * `navigateTo` dispatches the `nav-click` event that the router in `main.ts`
 * listens for, so this module has no dependency on the router.
 */

import { hasInPageState, IN_PAGE_STATE_KEY } from './route-history.js';

function hasAsciiControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

function hasRelativeDotSegment(pathname: string): boolean {
  for (const seg of pathname.split('/')) {
    if (seg === '.' || seg === '..') return true;
  }
  return false;
}

/**
 * Report whether `target` is a same-origin relative path: starts with a single
 * `/`, no `//` or backslash forms (raw or percent-encoded in the path), no
 * dot-segments (`.` or `..`, raw or percent-encoded in the path), no scheme or
 * host, no ASCII control characters (raw or percent-encoded in the path), and
 * unchanged under URL pathname normalization. Query strings and fragments are
 * allowed.
 */
export function isSafeSameOriginPath(target: string | null | undefined): target is string {
  if (typeof target !== 'string' || target.length === 0) return false;
  if (!target.startsWith('/') || target.startsWith('//')) return false;
  if (target.includes('\\') || hasAsciiControlChar(target)) return false;

  const rawPathname = target.split(/[?#]/, 1)[0];
  const lowerRawPathname = rawPathname.toLowerCase();
  if (lowerRawPathname.includes('%2f%2f') || lowerRawPathname.includes('%5c')) {
    return false;
  }

  let decodedPathname: string;
  try {
    decodedPathname = decodeURIComponent(rawPathname);
  } catch {
    return false;
  }
  if (
    !decodedPathname.startsWith('/') ||
    decodedPathname.startsWith('//') ||
    decodedPathname.includes('\\') ||
    hasAsciiControlChar(decodedPathname) ||
    hasRelativeDotSegment(decodedPathname)
  ) {
    return false;
  }

  try {
    const parsed = new URL(target, 'https://scion.invalid');
    if (parsed.origin !== 'https://scion.invalid') return false;
    if (parsed.pathname.startsWith('//')) return false;
    if (parsed.pathname !== rawPathname) return false;
    return true;
  } catch {
    return false;
  }
}

/**
 * Return `target` when it is a same-origin relative path (see
 * {@link isSafeSameOriginPath}), or `fallback` (default `'/'`) otherwise.
 * If `fallback` itself is not a safe same-origin path, returns `'/'`.
 */
export function safeSameOriginPath(target: string | null | undefined, fallback = '/'): string {
  if (isSafeSameOriginPath(target)) return target;
  return isSafeSameOriginPath(fallback) ? fallback : '/';
}

/**
 * Prefix an app path (e.g. `/projects/abc`) with the configured base path
 * for use as a browser URL. Returns the path unchanged when the app is
 * served at `/`. The inverse of {@link stripBasePath}.
 */
export function browserPath(path: string): string {
  const base = import.meta.env.BASE_URL;
  return base && base !== '/' ? base.replace(/\/$/, '') + path : path;
}

/**
 * The browser URL for a full-page load of `target`. An app path (starting
 * with a single `/`, query allowed) gets the base path through
 * {@link browserPath}; anything else (an absolute or protocol-relative URL)
 * is returned unchanged. Pass app paths, not paths already under the base.
 */
export function fullPageUrl(target: string): string {
  return target.startsWith('/') && !target.startsWith('//') ? browserPath(target) : target;
}

/**
 * Leave the app with a full page load of `target` (see {@link fullPageUrl}),
 * for a target outside the client router (a server route such as
 * `/auth/...` or `/login` after the session expired) or where the app must
 * boot afresh (access or onboarding state changed). For an app route that
 * needs no reload, use {@link navigateTo}. Assigning an absolute path to
 * `window.location.href` directly drops the base path; an ESLint rule
 * flags it (ptone/scion#5535).
 */
export function loadPage(target: string): void {
  window.location.href = fullPageUrl(target);
}

/**
 * Open `target` in a new browser tab, applying the configured base path via
 * {@link fullPageUrl} so app paths keep their proxy prefix (ptone/scion#5885).
 * External URLs (e.g. `https://...`) pass through unchanged. Defaults to
 * `noopener` so the opened page cannot reach `window.opener`.
 */
export function openInNewTab(target: string, features = 'noopener'): Window | null {
  return window.open(fullPageUrl(target), '_blank', features);
}

/**
 * Strip the Vite base path prefix from a URL pathname so the client-side
 * router can match application routes when served behind a reverse proxy.
 * Uses import.meta.env.BASE_URL which Vite injects at build/dev time.
 * When base is '/' (no proxy), this is a no-op.
 */
export function stripBasePath(pathname: string): string {
  const base = import.meta.env.BASE_URL;
  if (!base || base === '/') return pathname;

  // Normalize: strip trailing slash from base for comparison
  const baseNoSlash = base.replace(/\/$/, '');

  // Exact match (base path without trailing slash, e.g. /foo)
  if (pathname === baseNoSlash) return '/';

  // Prefix match (e.g. /foo/bar → /bar)
  if (pathname.startsWith(base)) {
    const stripped = pathname.slice(base.length - 1); // keep leading /
    return stripped || '/';
  }

  return pathname;
}

/**
 * Navigate to an app path (may include a query string) through the
 * client-side router. The router applies the base path, pushes a history
 * entry and renders the route.
 */
export function navigateTo(path: string): void {
  document.dispatchEvent(
    new CustomEvent('nav-click', { detail: { path }, bubbles: true, composed: true })
  );
}

/**
 * Push a history entry for an app path without rendering anything, e.g. for
 * in-page tab switches whose URL should be reachable via Back/Forward.
 */
export function pushUrl(path: string): void {
  const index = nextHistoryIndex();
  const state = withHistoryIndex({}, index);
  const url = browserPath(path);
  window.history.pushState(state, '', url);
  recordShownEntry(index, state, url);
}

/**
 * Replace the current history entry with an app path without rendering
 * anything or adding a Back entry, e.g. for legacy redirects or fallback
 * tab normalization.
 */
export function replaceUrl(path: string): void {
  const index = currentHistoryIndex();
  const state = withHistoryIndex({}, index);
  const url = browserPath(path);
  window.history.replaceState(state, '', url);
  recordShownEntry(index, state, url);
}

/**
 * Asked before the router leaves the page on screen; returns true to let it
 * leave (e.g. once the user has confirmed), false to stay.
 */
export type LeaveGuard = () => boolean;

const leaveGuards = new Set<LeaveGuard>();

/**
 * Key in `history.state` holding a monotonic session-history index for each
 * entry the app shows or writes, so a vetoed `popstate` can compute the exact
 * `history.go(delta)` back to the guarded entry without dropping forward
 * entries (vetoed Back) or pushing a duplicate entry (vetoed Forward).
 */
const HISTORY_INDEX_KEY = 'scionHistoryIndex';

function readHistoryIndex(state: unknown): number | null {
  if (typeof state !== 'object' || state === null) return null;
  const idx = (state as Record<string, unknown>)[HISTORY_INDEX_KEY];
  return typeof idx === 'number' && Number.isInteger(idx) ? idx : null;
}

function withHistoryIndex(state: unknown, index: number): Record<string, unknown> {
  const base =
    typeof state === 'object' && state !== null ? (state as Record<string, unknown>) : {};
  return { ...base, [HISTORY_INDEX_KEY]: index };
}

function nextHistoryIndex(): number {
  return shownEntry !== null ? shownEntry.index + 1 : 0;
}

function currentHistoryIndex(): number {
  return readHistoryIndex(window.history.state) ?? (shownEntry !== null ? shownEntry.index : 0);
}

/** The browser URL, history state, and history index of the entry on screen (see noteShownEntry). */
let shownEntry: { url: string; state: unknown; index: number } | null = null;

/**
 * Target history index of an in-flight `history.go(delta)` triggered by
 * `vetoPopState()`. The resulting `popstate` is absorbed by `consumeVetoRestore()`
 * so the router neither re-asks leave guards nor re-renders the guarded page.
 */
let pendingRestoreIndex: number | null = null;

function recordShownEntry(index: number, state: unknown, url?: string): void {
  pendingRestoreIndex = null;
  shownEntry = {
    url: url ?? `${window.location.pathname}${window.location.search}${window.location.hash}`,
    state,
    index,
  };
}

/**
 * Record the current browser URL, history state, and history index as the entry
 * on screen, for a vetoed Back/Forward to restore via `history.go(delta)`.
 * Pass `pushed = true` after `history.pushState` so the new entry always gets
 * the next index even if the caller copied the previous entry's state.
 * The router calls it after each URL it writes or renders, and so do the URL
 * helpers here, the terminal workspace, and the chat panel history.
 */
export function noteShownEntry(pushed = false): void {
  const existing = readHistoryIndex(window.history.state);
  const index = pushed
    ? nextHistoryIndex()
    : (existing ?? (shownEntry !== null ? shownEntry.index : 0));
  let state: unknown = window.history.state;
  if (existing !== index) {
    state = withHistoryIndex(state, index);
    window.history.replaceState(state, '');
  }
  recordShownEntry(index, state);
}

/**
 * Let a page veto leaving it through the router: a link, `navigateTo`, or
 * browser Back/Forward. The router asks before it renders anything, and
 * only for a navigation that would remove the page (not for the terminal
 * workspace, which keeps it), so a veto leaves the page, and its unsaved
 * state, as it is. A full unload is not covered; use `beforeunload` for
 * that. Add the guard on connect and remove it, with the returned
 * function, on disconnect.
 */
export function addLeaveGuard(guard: LeaveGuard): () => void {
  leaveGuards.add(guard);
  return () => {
    leaveGuards.delete(guard);
  };
}

/** For the router: whether every leave guard lets the page go, asking each in turn. */
export function mayLeave(): boolean {
  for (const guard of Array.from(leaveGuards)) {
    if (!guard()) return false;
  }
  return true;
}

/**
 * For the router's `popstate` handler: returns true and absorbs the event when
 * it is the arrival of a `history.go(delta)` issued by `vetoPopState()`.
 */
export function consumeVetoRestore(): boolean {
  if (pendingRestoreIndex === null) return false;
  if (readHistoryIndex(window.history.state) !== pendingRestoreIndex) return false;
  pendingRestoreIndex = null;
  return true;
}

/**
 * For the router, on a popstate that would remove the guarded page: the
 * browser has already moved to the other entry. When a guard vetoes, move back
 * to the guarded entry with `history.go(delta)` using the tracked history
 * indices so Back preserves forward entries and Forward pushes no duplicate;
 * fall back to `pushState` only when the popped entry has no tracked index.
 * The router must then not render (and must call `consumeVetoRestore()` on the
 * restoring `popstate`).
 */
export function vetoPopState(): boolean {
  if (!shownEntry || mayLeave()) return false;
  const poppedIndex = readHistoryIndex(window.history.state);
  if (poppedIndex !== null && poppedIndex !== shownEntry.index) {
    const delta = shownEntry.index - poppedIndex;
    pendingRestoreIndex = shownEntry.index;
    window.history.go(delta);
    return true;
  }
  pendingRestoreIndex = null;
  window.history.pushState(shownEntry.state, '', shownEntry.url);
  return true;
}

/**
 * Replace the query string of the current URL without rendering or adding a
 * history entry, keeping the path (already base-prefixed) and the hash. Used
 * by pages that mirror filter state into the URL. An empty value clears the
 * query.
 */
export function replaceSearch(search: URLSearchParams | string): void {
  const qs = (typeof search === 'string' ? search : search.toString()).replace(/^\?/, '');
  const url = `${window.location.pathname}${qs ? `?${qs}` : ''}${window.location.hash}`;
  const index = currentHistoryIndex();
  const state = withHistoryIndex(window.history.state, index);
  window.history.replaceState(state, '', url);
  recordShownEntry(index, state, url);
}

/**
 * Move to a fragment of the page on screen as an in-page history entry,
 * without rendering. The entry being left is marked in-page first (its
 * other state kept, `leaving` as its marker) unless it already is, and the
 * new entry carries `state` as its marker (IN_PAGE_STATE_KEY, see
 * route-history.ts). The router leaves Back and Forward between such
 * entries of one path to the page; a plain fragment navigation would
 * instead render the route again. The path (already base-prefixed) and the
 * query are kept. `fragment` starts with "#".
 */
export function pushInPageFragment(
  fragment: string,
  state: Record<string, unknown>,
  leaving: Record<string, unknown>
): void {
  const h = window.history;
  const current: unknown = h.state;
  if (!hasInPageState(current)) {
    const kept: Record<string, unknown> =
      typeof current === 'object' && current !== null ? (current as Record<string, unknown>) : {};
    h.replaceState({ ...kept, [IN_PAGE_STATE_KEY]: leaving }, '');
  }
  const index = nextHistoryIndex();
  const nextState = withHistoryIndex({ [IN_PAGE_STATE_KEY]: state }, index);
  const url = `${window.location.pathname}${window.location.search}${fragment}`;
  h.pushState(nextState, '', url);
  recordShownEntry(index, nextState, url);
}
