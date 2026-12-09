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

import { describe, it, expect, afterEach, vi } from 'vitest';
import {
  addLeaveGuard,
  browserPath,
  consumeVetoRestore,
  fullPageUrl,
  isSafeSameOriginPath,
  loadPage,
  mayLeave,
  navigateTo,
  noteShownEntry,
  openInNewTab,
  pushInPageFragment,
  pushUrl,
  replaceSearch,
  safeSameOriginPath,
  stripBasePath,
  vetoPopState,
} from './navigation.js';
import { IN_PAGE_STATE_KEY, isInPagePop, type RouteShell } from './route-history.js';

afterEach(() => {
  vi.unstubAllEnvs();
  window.history.replaceState({}, '', '/');
});

describe('browserPath', () => {
  it('returns the path unchanged when served at the root', () => {
    vi.stubEnv('BASE_URL', '/');
    expect(browserPath('/projects/p1')).toBe('/projects/p1');
  });

  it('prefixes the base path, without doubling the slash', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    expect(browserPath('/projects/p1')).toBe('/scion/projects/p1');
  });
});

describe('fullPageUrl', () => {
  it('returns app paths unchanged when served at the root', () => {
    vi.stubEnv('BASE_URL', '/');
    expect(fullPageUrl('/brokers')).toBe('/brokers');
    expect(fullPageUrl('/login?error=session_expired')).toBe('/login?error=session_expired');
  });

  it('prefixes app paths, query included, under a non-root base path', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    expect(fullPageUrl('/')).toBe('/scion/');
    expect(fullPageUrl('/settings?tab=service-accounts')).toBe(
      '/scion/settings?tab=service-accounts'
    );
    expect(fullPageUrl('/auth/login/github?returnTo=%2Fscion%2Finvite')).toBe(
      '/scion/auth/login/github?returnTo=%2Fscion%2Finvite'
    );
  });

  it('leaves absolute, protocol-relative and relative URLs alone', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    expect(fullPageUrl('https://example.com/x')).toBe('https://example.com/x');
    expect(fullPageUrl('//example.com/x')).toBe('//example.com/x');
    expect(fullPageUrl('brokers')).toBe('brokers');
  });
});

describe('loadPage', () => {
  it('assigns the base-prefixed URL to window.location.href', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    const original = window.location;
    let written = '';
    Object.defineProperty(window, 'location', {
      value: {
        set href(v: string) {
          written = v;
        },
      },
      configurable: true,
      writable: true,
    });
    try {
      loadPage('/projects/new');
    } finally {
      Object.defineProperty(window, 'location', {
        value: original,
        configurable: true,
        writable: true,
      });
    }
    expect(written).toBe('/scion/projects/new');
  });
});

describe('openInNewTab', () => {
  it('opens an app path with the base path prefix and noopener by default', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    const fakeWin = {} as Window;
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(fakeWin);
    try {
      const result = openInNewTab('/api/v1/agents/a1/ports/3000/proxy/');
      expect(result).toBe(fakeWin);
      expect(openSpy).toHaveBeenCalledWith(
        '/scion/api/v1/agents/a1/ports/3000/proxy/',
        '_blank',
        'noopener'
      );
    } finally {
      openSpy.mockRestore();
    }
  });

  it('leaves external URLs unchanged and forwards custom window features', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);
    try {
      openInNewTab('https://example.com/docs', 'noopener,noreferrer');
      expect(openSpy).toHaveBeenCalledWith(
        'https://example.com/docs',
        '_blank',
        'noopener,noreferrer'
      );
    } finally {
      openSpy.mockRestore();
    }
  });
});

describe('stripBasePath', () => {
  it('is a no-op when served at the root', () => {
    vi.stubEnv('BASE_URL', '/');
    expect(stripBasePath('/projects/p1')).toBe('/projects/p1');
  });

  it('strips the base path, mapping the bare base to /', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    expect(stripBasePath('/scion/projects/p1')).toBe('/projects/p1');
    expect(stripBasePath('/scion')).toBe('/');
    expect(stripBasePath('/scion/')).toBe('/');
    expect(stripBasePath('/other/x')).toBe('/other/x');
  });

  it('round-trips with browserPath', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    expect(stripBasePath(browserPath('/skills/s1'))).toBe('/skills/s1');
  });
});

describe('navigateTo', () => {
  it('dispatches a composed nav-click event on document with the app path', () => {
    const seen: CustomEvent<{ path: string }>[] = [];
    const onNav = (e: Event) => seen.push(e as CustomEvent<{ path: string }>);
    document.addEventListener('nav-click', onNav);
    try {
      navigateTo('/skills/s1?tab=versions');
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
    expect(seen).toHaveLength(1);
    expect(seen[0].detail.path).toBe('/skills/s1?tab=versions');
    expect(seen[0].bubbles).toBe(true);
    expect(seen[0].composed).toBe(true);
  });

  it('does not touch history itself (the router does)', () => {
    const push = vi.spyOn(window.history, 'pushState');
    navigateTo('/projects');
    expect(push).not.toHaveBeenCalled();
    push.mockRestore();
  });
});

describe('pushUrl', () => {
  it('pushes the base-prefixed URL', () => {
    vi.stubEnv('BASE_URL', '/scion/');
    const before = window.history.length;
    pushUrl('/admin/access-boundaries/new');
    expect(window.location.pathname).toBe('/scion/admin/access-boundaries/new');
    expect(window.history.length).toBe(before + 1);
  });
});

describe('replaceSearch', () => {
  it('replaces the query, keeping path and hash, without a new entry', () => {
    window.history.replaceState({ keep: 1 }, '', '/scion/admin/groups?q=old#top');
    const before = window.history.length;
    replaceSearch(new URLSearchParams({ q: 'new', tab: 'mine' }));
    expect(window.location.pathname).toBe('/scion/admin/groups');
    expect(window.location.search).toBe('?q=new&tab=mine');
    expect(window.location.hash).toBe('#top');
    expect(window.history.length).toBe(before);
    expect(window.history.state).toMatchObject({ keep: 1 });
  });

  it('accepts a string with or without a leading ? and clears on empty', () => {
    window.history.replaceState({}, '', '/agents/graph?project=a');
    replaceSearch('?project=b');
    expect(window.location.search).toBe('?project=b');
    replaceSearch('');
    expect(window.location.search).toBe('');
    expect(window.location.pathname).toBe('/agents/graph');
  });
});

describe('pushInPageFragment', () => {
  it('pushes the fragment as an in-page entry and marks the entry it leaves', () => {
    window.history.replaceState({ keep: 1 }, '', '/scion/health?x=1');
    const before = window.history.length;
    const replace = vi.spyOn(window.history, 'replaceState');
    pushInPageFragment('#row-a', { row: 'a' }, { row: null });
    expect(window.location.pathname).toBe('/scion/health');
    expect(window.location.search).toBe('?x=1');
    expect(window.location.hash).toBe('#row-a');
    expect(window.history.length).toBe(before + 1);
    expect(window.history.state).toMatchObject({ [IN_PAGE_STATE_KEY]: { row: 'a' } });
    expect(replace).toHaveBeenCalledWith({ keep: 1, [IN_PAGE_STATE_KEY]: { row: null } }, '');
    const shell = { currentPath: '/health?x=1' } as RouteShell;
    expect(isInPagePop(window.history.state, '/health?x=1', shell, false)).toBe(true);
    // The marker is only honoured for the path the shell shows: a pop to
    // another route still renders.
    expect(isInPagePop(window.history.state, '/agents', shell, false)).toBe(false);
    expect(
      isInPagePop(
        window.history.state,
        '/health?x=1',
        { currentPath: '/agents' } as RouteShell,
        false
      )
    ).toBe(false);
    replace.mockRestore();
  });

  it('does not re-mark an entry that is already in-page', () => {
    window.history.replaceState({ [IN_PAGE_STATE_KEY]: { row: 'a' } }, '', '/health#row-a');
    const replace = vi.spyOn(window.history, 'replaceState');
    pushInPageFragment('#row-b', { row: 'b' }, { row: null });
    expect(replace).not.toHaveBeenCalled();
    expect(window.location.hash).toBe('#row-b');
    expect(window.history.state).toMatchObject({ [IN_PAGE_STATE_KEY]: { row: 'b' } });
    replace.mockRestore();
  });

  it('marks a null-state entry with the marker only', () => {
    window.history.replaceState(null, '', '/health');
    const replace = vi.spyOn(window.history, 'replaceState');
    pushInPageFragment('#row-a', { row: 'a' }, { row: null });
    expect(replace).toHaveBeenCalledWith({ [IN_PAGE_STATE_KEY]: { row: null } }, '');
    replace.mockRestore();
  });
});

describe('leave guards (ptone/scion#3460)', () => {
  it('allows leaving with no guard, or when every guard allows it', () => {
    expect(mayLeave()).toBe(true);
    const remove = addLeaveGuard(() => true);
    expect(mayLeave()).toBe(true);
    expect(vetoPopState()).toBe(false);
    remove();
  });

  it('vetoes leaving while a guard says stay, and not once it is removed', () => {
    const guard = vi.fn(() => false);
    const remove = addLeaveGuard(guard);
    expect(mayLeave()).toBe(false);
    expect(guard).toHaveBeenCalledTimes(1);
    remove();
    expect(mayLeave()).toBe(true);
    expect(guard).toHaveBeenCalledTimes(1);
  });

  it('on a vetoed popstate, puts back the URL and state last noted as on screen', () => {
    window.history.replaceState({ page: 'editor' }, '', '/admin/access-boundaries/new#rules');
    const remove = addLeaveGuard(() => false);
    try {
      // The page changes its own query after the guard was added.
      replaceSearch('step=2');
      // Back has already moved the browser to the previous entry.
      window.history.pushState({}, '', '/admin/access-boundaries');
      const before = window.history.length;

      expect(vetoPopState()).toBe(true);
      expect(window.location.pathname).toBe('/admin/access-boundaries/new');
      expect(window.location.search).toBe('?step=2');
      expect(window.location.hash).toBe('#rules');
      expect(window.history.state).toMatchObject({ page: 'editor' });
      expect(window.history.length).toBe(before + 1);
    } finally {
      remove();
    }
  });

  it('leaves the URL alone on a popstate every guard allows', () => {
    window.history.replaceState({}, '', '/admin/access-boundaries/new');
    noteShownEntry();
    const remove = addLeaveGuard(() => true);
    window.history.pushState({}, '', '/admin/access-boundaries');

    expect(vetoPopState()).toBe(false);
    expect(window.location.pathname).toBe('/admin/access-boundaries');
    remove();
  });

  it('on a vetoed Back, restores via history.go(+1) and preserves the forward stack', async () => {
    window.history.replaceState({}, '', '/projects');
    noteShownEntry();
    pushUrl('/admin/access-boundaries/new');
    pushUrl('/admin/users');

    // Move back to the middle entry and note it as shown.
    window.history.back();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
    noteShownEntry();

    const lengthBefore = window.history.length;
    const goSpy = vi.spyOn(window.history, 'go');
    const pushSpy = vi.spyOn(window.history, 'pushState');
    const remove = addLeaveGuard(() => false);
    try {
      // Simulate browser Back from the guarded middle entry to /projects.
      window.history.back();
      await vi.waitFor(() => expect(window.location.pathname).toBe('/projects'));

      expect(vetoPopState()).toBe(true);
      expect(goSpy).toHaveBeenCalledWith(1);
      expect(pushSpy).not.toHaveBeenCalled();

      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
      expect(consumeVetoRestore()).toBe(true);
      expect(consumeVetoRestore()).toBe(false);
      expect(window.history.length).toBe(lengthBefore);
    } finally {
      remove();
      goSpy.mockRestore();
      pushSpy.mockRestore();
    }

    // Forward stack must still be intact after the vetoed Back.
    window.history.forward();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/users'));
  });

  it('on a vetoed Forward, restores via history.go(-1) without pushing a duplicate entry', async () => {
    window.history.replaceState({}, '', '/projects');
    noteShownEntry();
    pushUrl('/admin/access-boundaries/new');
    pushUrl('/admin/users');

    // Move back to the middle entry and note it as shown.
    window.history.back();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
    noteShownEntry();

    const lengthBefore = window.history.length;
    const goSpy = vi.spyOn(window.history, 'go');
    const pushSpy = vi.spyOn(window.history, 'pushState');
    const remove = addLeaveGuard(() => false);
    try {
      // Simulate browser Forward from the guarded middle entry to /admin/users.
      window.history.forward();
      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/users'));

      expect(vetoPopState()).toBe(true);
      expect(goSpy).toHaveBeenCalledWith(-1);
      expect(pushSpy).not.toHaveBeenCalled();

      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
      expect(consumeVetoRestore()).toBe(true);
      expect(consumeVetoRestore()).toBe(false);
      expect(window.history.length).toBe(lengthBefore);
    } finally {
      remove();
      goSpy.mockRestore();
      pushSpy.mockRestore();
    }

    // Back must still go directly to /projects (no duplicate /admin/users below).
    window.history.back();
    await vi.waitFor(() => expect(window.location.pathname).toBe('/projects'));
  });

  it('on a multi-step vetoed Back, restores via history.go(+delta)', async () => {
    window.history.replaceState({}, '', '/projects');
    noteShownEntry();
    pushUrl('/admin/users');
    pushUrl('/admin/access-boundaries/new');

    const goSpy = vi.spyOn(window.history, 'go');
    const remove = addLeaveGuard(() => false);
    try {
      window.history.go(-2);
      await vi.waitFor(() => expect(window.location.pathname).toBe('/projects'));

      expect(vetoPopState()).toBe(true);
      expect(goSpy).toHaveBeenCalledWith(2);

      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
      expect(consumeVetoRestore()).toBe(true);
    } finally {
      remove();
      goSpy.mockRestore();
    }
  });

  it('consumeVetoRestore preserves pendingRestoreIndex across a non-matching popstate until the restore arrives', async () => {
    window.history.replaceState({}, '', '/projects');
    noteShownEntry();
    pushUrl('/admin/users');
    pushUrl('/admin/access-boundaries/new');

    const origGo = window.history.go.bind(window.history);
    let deferredDelta: number | null = null;
    const goSpy = vi.spyOn(window.history, 'go').mockImplementation((delta?: number) => {
      deferredDelta = delta ?? 0;
    });
    const remove = addLeaveGuard(() => false);
    try {
      window.history.back();
      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/users'));

      expect(vetoPopState()).toBe(true);
      expect(deferredDelta).toBe(1);

      // Before history.go(+1) executes, an intermediate popstate at a different
      // history index must return false without clearing pendingRestoreIndex.
      expect(consumeVetoRestore()).toBe(false);

      // Now let the queued history.go(+1) arrive at the guarded entry.
      origGo(deferredDelta!);
      await vi.waitFor(() => expect(window.location.pathname).toBe('/admin/access-boundaries/new'));
      expect(consumeVetoRestore()).toBe(true);
      expect(consumeVetoRestore()).toBe(false);
    } finally {
      remove();
      goSpy.mockRestore();
    }
  });

  it('vetoPopState pushState fallback clears any stale pendingRestoreIndex', async () => {
    window.history.replaceState({}, '', '/projects');
    noteShownEntry();
    pushUrl('/admin/access-boundaries/new');

    const goSpy = vi.spyOn(window.history, 'go').mockImplementation(() => {});
    const remove = addLeaveGuard(() => false);
    try {
      window.history.back();
      await vi.waitFor(() => expect(window.location.pathname).toBe('/projects'));

      // First veto sets pendingRestoreIndex via history.go(+1) (stubbed not to arrive).
      expect(vetoPopState()).toBe(true);
      expect(goSpy).toHaveBeenCalledWith(1);

      // An untracked entry falls back to pushState(shownEntry.state, ...) and must
      // clear pendingRestoreIndex so the restored index is not left stale.
      window.history.replaceState({}, '', '/untracked');
      expect(vetoPopState()).toBe(true);
      expect(consumeVetoRestore()).toBe(false);
    } finally {
      remove();
      goSpy.mockRestore();
    }
  });
});

describe('isSafeSameOriginPath / safeSameOriginPath', () => {
  // Mirrored in pkg/hub/web_devsignin_test.go (TestLocalRedirectPath_SameOriginParityVectors):
  // client and server must make the same accept/reject decision for every entry.
  const parityVectors: Array<[string, string, boolean]> = [
    ['root path', '/', true],
    ['simple app path', '/projects/p1', true],
    ['path with trailing slash', '/api/v1/agents/a1/ports/8080/proxy/', true],
    ['path with query', '/projects/p1?tab=agents', true],
    ['path with query and fragment', '/projects/p1?tab=agents#logs', true],
    ['path with encoded slash in query', '/projects/p1/agents/a1?tab=logs&q=a%2Fb#sec', true],
    ['path with encoded space', '/projects/my%20project?next=%2Fagents#top', true],
    ['path with dots in segment names', '/projects/.hidden/v1.2/a..b/...', true],
    ['path with dot-segments only in query and fragment', '/projects/p1?path=../foo#..', true],
    ['base-prefixed path', '/scion/projects/p1?tab=agents#logs', true],
    ['empty string', '', false],
    ['relative without leading slash', 'projects/p1', false],
    ['leading space', ' /projects/p1', false],
    ['https absolute URL', 'https://evil.example/path', false],
    ['http absolute URL', 'http://evil.example/path', false],
    ['scheme with single slash', 'https:/evil.example', false],
    ['scheme-relative //host', '//evil.example/path', false],
    ['scheme-relative with userinfo', '//user@evil.example/', false],
    ['backslash after slash', '/\\evil.example', false],
    ['leading backslash', '\\evil.example', false],
    ['encoded double slash lowercase', '/%2f%2fevil.example/x', false],
    ['encoded double slash uppercase', '/%2F%2Fevil.example/x', false],
    ['encoded single slash after leading slash', '/%2fevil.example', false],
    ['encoded double slash mid-path', '/projects/%2F%2Fevil.example?tab=a', false],
    ['encoded double slash without leading slash', '%2f%2fevil.example', false],
    ['encoded backslash lowercase', '/%5cevil.example', false],
    ['encoded backslash uppercase', '/%5Cevil.example', false],
    ['encoded backslash mid-path', '/projects/%5Cevil.example?tab=a', false],
    ['javascript scheme', 'javascript:alert(1)', false],
    ['data scheme', 'data:text/html,<script>alert(1)</script>', false],
    ['CRLF control chars', '/ok\r\nSet-Cookie: x=1', false],
    ['LF control char', '/projects/p1\n/bad', false],
    ['tab control char', '/\t/evil.example', false],
    ['NUL control char', '/ok\x00', false],
    ['DEL control char', '/\x7f/evil.example', false],
    ['encoded CRLF in path', '/ok%0d%0aSet-Cookie:%20x=1', false],
    ['encoded NUL in path', '/%00', false],
    ['malformed percent encoding', '/%ZZ', false],
    ['single dot segment root', '/.', false],
    ['double dot segment root', '/..', false],
    ['single dot segment leading', '/./projects', false],
    ['single dot segment middle', '/a/./b', false],
    ['single dot segment trailing', '/a/.', false],
    ['double dot segment leading', '/../projects', false],
    ['double dot segment middle', '/a/../b', false],
    ['double dot segment trailing', '/a/..', false],
    ['double dot segment with query and fragment', '/a/../b?tab=1#top', false],
    ['double dot segment scheme-relative', '/..//evil.example', false],
    ['double dot segment mid-path scheme-relative', '/a/..//evil.example', false],
    ['encoded single dot lowercase', '/a/%2e/b', false],
    ['encoded single dot uppercase', '/a/%2E/b', false],
    ['encoded single dot trailing', '/a/%2e', false],
    ['encoded double dot lowercase', '/a/%2e%2e/b', false],
    ['encoded double dot uppercase', '/a/%2E%2E/b', false],
    ['mixed encoded double dot leading', '/a/%2e./b', false],
    ['mixed encoded double dot trailing', '/a/.%2e/b', false],
    ['encoded double dot root', '/%2e%2e', false],
    ['encoded double dot with encoded slash', '/a/%2e%2e%2fb', false],
    ['encoded double dot scheme-relative', '/%2e%2e//evil.example', false],
  ];

  const clientOnlyInvalidCases: Array<[string, string | null | undefined]> = [
    ['null', null],
    ['undefined', undefined],
    ['line separator normalized by URL', '/\u2028x'],
  ];

  it.each(parityVectors)('parity vector %s: %j -> accept=%s', (_label, target, accept) => {
    expect(isSafeSameOriginPath(target)).toBe(accept);
    if (accept) {
      expect(safeSameOriginPath(target)).toBe(target);
      expect(safeSameOriginPath(target, '/home')).toBe(target);
    } else {
      expect(safeSameOriginPath(target)).toBe('/');
      expect(safeSameOriginPath(target, '/home')).toBe('/home');
    }
  });

  it.each(clientOnlyInvalidCases)('rejects %s and returns fallback', (_label, target) => {
    expect(isSafeSameOriginPath(target)).toBe(false);
    expect(safeSameOriginPath(target)).toBe('/');
    expect(safeSameOriginPath(target, '/home')).toBe('/home');
  });

  it.each([
    ['empty fallback', ''],
    ['absolute URL fallback', 'https://evil.example/'],
    ['scheme-relative fallback', '//evil.example/path'],
    ['javascript fallback', 'javascript:alert(1)'],
    ['dot-segment fallback', '/a/../b'],
    ['encoded dot-segment fallback', '/a/%2e%2e/b'],
  ])('falls back to / when fallback itself is unsafe (%s)', (_label, unsafeFallback) => {
    expect(safeSameOriginPath('https://evil.example/target', unsafeFallback)).toBe('/');
    expect(safeSameOriginPath(null, unsafeFallback)).toBe('/');
  });
});
