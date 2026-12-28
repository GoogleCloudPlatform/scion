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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type VoiceProactivePreferences,
} from '../../client/voice-proactive.js';
import './profile-voice-proactive.js';
import {
  AGENT_SUGGESTION_LIMIT,
  type ScionProfileVoiceProactive,
} from './profile-voice-proactive.js';

type Agent = { id: string; name: string; projectId?: string };

function makePrefs(over: Partial<VoiceProactivePreferences> = {}): VoiceProactivePreferences {
  return {
    owner_user_id: 'user-1',
    enabled: true,
    delivery_mode: 'cards_only',
    allowed_project_ids: [],
    project_scope: 'all',
    allowed_agent_ids: [],
    agent_scope: 'selected',
    muted_agent_ids: [],
    allowed_categories: ['blocker'],
    quiet_hours_enabled: false,
    quiet_start_minute: null,
    quiet_end_minute: null,
    quiet_timezone: '',
    revision: 1,
    timezone_verified: false,
    ...over,
  };
}

function jsonRes(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-profile-voice-proactive selected agents picker', () => {
  let el: ScionProfileVoiceProactive;
  let store: VoiceProactiveStore;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;
  let agentUrls: string[];
  let agentsOverride: ((url: string) => Promise<Response>) | null;

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
    store = new VoiceProactiveStore({ channel: null, setSinkIdSupported: false });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
    agentUrls = [];
    agentsOverride = null;
  });

  afterEach(() => {
    el?.remove();
    store.dispose();
    resetVoiceProactiveStoreForTests();
    vi.unstubAllGlobals();
  });

  /** Serves agents in pages of `pageSize` via nextCursor. */
  async function mount(prefs: VoiceProactivePreferences, agents: Agent[], pageSize = 200) {
    fetchMock.mockImplementation((input: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET';
      if (input === '/api/v1/voice/proactive/preferences' && method === 'GET') {
        return Promise.resolve(jsonRes(prefs));
      }
      if (input.startsWith('/api/v1/voice/proactive/devices/')) {
        return Promise.resolve(
          jsonRes({
            owner_user_id: 'user-1',
            installation_id: store.getState().installationId,
            device_label: 'This device',
            allow_announcements: false,
            muted: false,
            revision: 0,
          })
        );
      }
      if (input === '/api/v1/projects') {
        return Promise.resolve(
          jsonRes({
            projects: [
              { id: 'proj-a', name: 'Atlas' },
              { id: 'proj-b', name: 'Borealis' },
            ],
          })
        );
      }
      if (input.startsWith('/api/v1/agents')) {
        agentUrls.push(input);
        if (agentsOverride) return agentsOverride(input);
        const qs = new URL(input, 'http://x').searchParams;
        const start = Number(qs.get('cursor') ?? 0);
        const slice = agents.slice(start, start + pageSize);
        const next = start + pageSize < agents.length ? String(start + pageSize) : undefined;
        return Promise.resolve(jsonRes({ agents: slice, nextCursor: next }));
      }
      return Promise.resolve(jsonRes({}, 404));
    });
    el = document.createElement('scion-profile-voice-proactive') as ScionProfileVoiceProactive;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-proactive-enabled]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-agent-add]')).toBeTruthy();
    });
    await vi.waitFor(() => {
      expect(agentUrls.length).toBeGreaterThan(0);
    });
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }

  const q = <T extends HTMLElement>(sel: string): T | null => el.shadowRoot!.querySelector<T>(sel);
  const qa = (sel: string): HTMLElement[] => Array.from(el.shadowRoot!.querySelectorAll(sel));
  const active = (): Element | null => el.shadowRoot!.activeElement;

  async function openPicker(): Promise<HTMLInputElement> {
    q('[data-agent-add]')!.click();
    await vi.waitFor(() => expect(q('[data-agent-picker-input]')).toBeTruthy());
    await el.updateComplete;
    return q<HTMLInputElement>('[data-agent-picker-input]')!;
  }

  async function type(input: HTMLInputElement, value: string): Promise<void> {
    input.value = value;
    input.dispatchEvent(new Event('input'));
    await el.updateComplete;
  }

  async function key(input: HTMLElement, k: string): Promise<void> {
    input.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true }));
    await el.updateComplete;
  }

  it('renders selected rows only, not a checkbox list of all agents', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), [
      { id: 'a1', name: 'Build', projectId: 'proj-a' },
      { id: 'a2', name: 'Deploy', projectId: 'proj-a' },
    ]);
    expect(qa('[data-agent-id]').map((r) => r.dataset.agentId)).toEqual(['a1']);
    expect(q('[data-proactive-agent-picker] input[type="checkbox"]')).toBeNull();
    expect(q('[data-agent-picker-input]')).toBeNull();
  });

  it('shows empty-scope guidance and does not select anything implicitly', async () => {
    await mount(makePrefs(), [{ id: 'a1', name: 'Build' }]);
    expect(q('[data-agent-empty]')).toBeTruthy();
    expect(qa('[data-agent-id]')).toHaveLength(0);
  });

  it('+ Add agent opens and focuses the autocomplete; selecting by click stores the agent ID', async () => {
    await mount(makePrefs(), [
      { id: 'a1', name: 'Build' },
      { id: 'a2', name: 'Deploy' },
    ]);
    const input = await openPicker();
    expect(active()).toBe(input);
    await type(input, 'dep');
    const opts = qa('[data-agent-option]');
    expect(opts.map((o) => o.dataset.agentOption)).toEqual(['a2']);
    opts[0].click();
    await el.updateComplete;
    expect(qa('[data-agent-id]').map((r) => r.dataset.agentId)).toEqual(['a2']);

    fetchMock.mockResolvedValueOnce(jsonRes(makePrefs({ allowed_agent_ids: ['a2'], revision: 2 })));
    q('[data-proactive-save]')!.click();
    await vi.waitFor(() => expect(q('[data-proactive-account-saved]')).toBeTruthy());
    const put = fetchMock.mock.calls.find((c) => c[1]?.method === 'PUT')!;
    expect(JSON.parse(put[1]!.body as string).allowed_agent_ids).toEqual(['a2']);
  });

  it('disambiguates duplicate names by project and selects by ID', async () => {
    await mount(makePrefs(), [
      { id: 'a1', name: 'Build', projectId: 'proj-a' },
      { id: 'a2', name: 'Build', projectId: 'proj-b' },
    ]);
    const input = await openPicker();
    await type(input, 'build');
    const opts = qa('[data-agent-option]');
    expect(opts).toHaveLength(2);
    expect(opts[0].textContent).toContain('Atlas');
    expect(opts[1].textContent).toContain('Borealis');
    opts[1].click();
    await el.updateComplete;
    const row = q('[data-agent-id="a2"]')!;
    expect(row.textContent).toContain('Build (Borealis)');
    expect(q('[data-agent-remove]')!.getAttribute('aria-label')).toBe('Remove Build (Borealis)');
  });

  it('prevents duplicate selections', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), [
      { id: 'a1', name: 'Build' },
      { id: 'a2', name: 'Bundle' },
    ]);
    const input = await openPicker();
    await type(input, 'bu');
    expect(qa('[data-agent-option]').map((o) => o.dataset.agentOption)).toEqual(['a2']);
  });

  it('loads beyond the first page and bounds suggestions', async () => {
    const agents: Agent[] = Array.from({ length: 450 }, (_, i) => ({
      id: `id-${i}`,
      name: `worker-${i}`,
    }));
    await mount(makePrefs(), agents, 200);
    expect(agentUrls).toHaveLength(3);
    const input = await openPicker();
    expect(qa('[data-agent-option]')).toHaveLength(AGENT_SUGGESTION_LIMIT);
    await type(input, 'worker-449');
    expect(qa('[data-agent-option]').map((o) => o.dataset.agentOption)).toEqual(['id-449']);
  });

  it('keeps saved unavailable entries visible and saved', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['gone-1', 'a1'] }), [{ id: 'a1', name: 'Build' }]);
    const gone = q('[data-agent-id="gone-1"]')!;
    expect(gone.textContent).toContain('Unavailable agent (gone-1)');
    expect(gone.querySelector('[data-agent-remove]')!.getAttribute('aria-label')).toContain(
      'gone-1'
    );
    fetchMock.mockResolvedValueOnce(
      jsonRes(makePrefs({ allowed_agent_ids: ['gone-1', 'a1'], revision: 2 }))
    );
    const toggle = q<HTMLInputElement>('[data-proactive-enabled]')!;
    toggle.checked = false;
    toggle.dispatchEvent(new Event('change'));
    await el.updateComplete;
    q('[data-proactive-save]')!.click();
    await vi.waitFor(() =>
      expect(fetchMock.mock.calls.some((c) => c[1]?.method === 'PUT')).toBe(true)
    );
    const put = fetchMock.mock.calls.find((c) => c[1]?.method === 'PUT')!;
    expect(JSON.parse(put[1]!.body as string).allowed_agent_ids).toEqual(['gone-1', 'a1']);
  });

  it('supports ArrowDown/ArrowUp/Enter and Escape from the keyboard', async () => {
    await mount(makePrefs(), [
      { id: 'a1', name: 'Alpha' },
      { id: 'a2', name: 'Alpine' },
      { id: 'a3', name: 'Alto' },
    ]);
    const input = await openPicker();
    await type(input, 'al');
    await key(input, 'ArrowDown');
    await key(input, 'ArrowDown');
    expect(input.getAttribute('aria-activedescendant')).toBe('agent-opt-2');
    await key(input, 'ArrowUp');
    expect(input.getAttribute('aria-activedescendant')).toBe('agent-opt-1');
    await key(input, 'Enter');
    expect(qa('[data-agent-id]').map((r) => r.dataset.agentId)).toEqual(['a2']);
    await vi.waitFor(() => expect(active()).toBe(q('[data-agent-add]')));
    expect(q('[data-agent-picker-input]')).toBeNull();
    const again = await openPicker();
    await key(again, 'Escape');
    await vi.waitFor(() => expect(active()).toBe(q('[data-agent-add]')));
    expect(q('[data-agent-picker-input]')).toBeNull();
  });

  it('restores focus predictably after removing a row', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1', 'a2', 'a3'] }), [
      { id: 'a1', name: 'One' },
      { id: 'a2', name: 'Two' },
      { id: 'a3', name: 'Three' },
    ]);
    q('[data-agent-id="a2"] [data-agent-remove]')!.click();
    await vi.waitFor(() => expect(qa('[data-agent-id]')).toHaveLength(2));
    expect(active()).toBe(q('[data-agent-id="a3"] [data-agent-remove]'));
    q('[data-agent-id="a3"] [data-agent-remove]')!.click();
    await vi.waitFor(() => expect(qa('[data-agent-id]')).toHaveLength(1));
    expect(active()).toBe(q('[data-agent-id="a1"] [data-agent-remove]'));
    q('[data-agent-id="a1"] [data-agent-remove]')!.click();
    await vi.waitFor(() => expect(q('[data-agent-empty]')).toBeTruthy());
    expect(active()).toBe(q('[data-agent-add]'));
  });

  it('Cancel discards picker edits and leaves muted agents unchanged', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'], muted_agent_ids: ['a9'] }), [
      { id: 'a1', name: 'Build' },
      { id: 'a2', name: 'Deploy' },
    ]);
    const input = await openPicker();
    await type(input, 'dep');
    qa('[data-agent-option]')[0].click();
    await el.updateComplete;
    expect(qa('[data-agent-id]')).toHaveLength(2);
    q('[data-proactive-cancel]')!.click();
    await el.updateComplete;
    expect(qa('[data-agent-id]').map((r) => r.dataset.agentId)).toEqual(['a1']);
    expect(el.shadowRoot!.textContent).toContain('Muted source: a9');
  });

  it('closes the picker and restores + Add agent on selection', async () => {
    await mount(makePrefs(), [{ id: 'a1', name: 'Build' }]);
    await openPicker();
    qa('[data-agent-option]')[0].click();
    await el.updateComplete;
    expect(q('[data-agent-picker-input]')).toBeNull();
    await vi.waitFor(() => expect(active()).toBe(q('[data-agent-add]')));
    expect(q('[data-agent-add]')!.hasAttribute('hidden')).toBe(false);
  });

  it('offers a touch-accessible Cancel for an unfinished row', async () => {
    await mount(makePrefs(), [{ id: 'a1', name: 'Build' }]);
    const input = await openPicker();
    await type(input, 'bu');
    q('[data-agent-picker-cancel]')!.click();
    await el.updateComplete;
    expect(q('[data-agent-picker-input]')).toBeNull();
    expect(qa('[data-agent-id]')).toHaveLength(0);
    await vi.waitFor(() => expect(active()).toBe(q('[data-agent-add]')));
  });

  it('clears picker state on account Cancel, Save and scope exit', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), [{ id: 'a1', name: 'Build' }]);
    const dirty = async (): Promise<void> => {
      const t = q<HTMLInputElement>('[data-proactive-enabled]')!;
      t.checked = !t.checked;
      t.dispatchEvent(new Event('change'));
      await el.updateComplete;
    };
    await dirty();
    await openPicker();
    q('[data-proactive-cancel]')!.click();
    await el.updateComplete;
    expect(q('[data-agent-picker-input]')).toBeNull();

    await dirty();
    await openPicker();
    fetchMock.mockResolvedValueOnce(jsonRes(makePrefs({ allowed_agent_ids: ['a1'], revision: 2 })));
    q('[data-proactive-save]')!.click();
    await el.updateComplete;
    expect(q('[data-agent-picker-input]')).toBeNull();
    await vi.waitFor(() => expect(q('[data-proactive-account-saved]')).toBeTruthy());

    await openPicker();
    const all = q<HTMLInputElement>(
      'input[name="proactive-agent-scope"][value="all_in_projects"]'
    )!;
    all.dispatchEvent(new Event('change'));
    await el.updateComplete;
    expect(q('[data-proactive-agent-picker]')).toBeNull();
    q<HTMLInputElement>('input[name="proactive-agent-scope"][value="selected"]')!.dispatchEvent(
      new Event('change')
    );
    await el.updateComplete;
    expect(q('[data-agent-picker-input]')).toBeNull();
  });

  it('announces removals in a live region', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), [{ id: 'a1', name: 'Build' }]);
    const live = q('[data-agent-announce]')!;
    expect(live.getAttribute('aria-live')).toBe('polite');
    q('[data-agent-remove]')!.click();
    await vi.waitFor(() => expect(live.textContent).toContain('Removed Build'));
  });

  it('shows loading, not "No matching agents", while the directory loads', async () => {
    agentsOverride = () => new Promise<Response>(() => undefined);
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), []);
    await openPicker();
    expect(q('[data-agent-loading]')).toBeTruthy();
    expect(q('[data-agent-no-match]')).toBeNull();
    expect(q('[data-agent-id="a1"]')!.textContent).toContain('Unavailable agent (a1)');
  });

  it('shows an error with Retry, keeps saved rows, and still loads project options', async () => {
    agentsOverride = () => Promise.resolve(jsonRes({}, 500));
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), []);
    await openPicker();
    await vi.waitFor(() => expect(q('[data-agent-error]')).toBeTruthy());
    expect(q('[data-agent-no-match]')).toBeNull();
    expect(q('[data-agent-id="a1"]')).toBeTruthy();
    expect(fetchMock.mock.calls.some((c) => c[0] === '/api/v1/projects')).toBe(true);

    agentsOverride = null;
    // Serve a real directory on retry.
    const agents = [{ id: 'a1', name: 'Build', projectId: 'proj-a' }];
    agentsOverride = () => Promise.resolve(jsonRes({ agents }));
    q('[data-agent-retry]')!.click();
    await vi.waitFor(() => expect(q('[data-agent-error]')).toBeNull());
    expect(q('[data-agent-id="a1"]')!.textContent).toContain('Build');
  });

  it('keeps loaded agents and flags an error when a later page throws', async () => {
    agentsOverride = (url) =>
      url.includes('cursor=')
        ? Promise.reject(new Error('network'))
        : Promise.resolve(jsonRes({ agents: [{ id: 'a1', name: 'Build' }], nextCursor: 'c2' }));
    await mount(makePrefs(), []);
    await openPicker();
    await vi.waitFor(() => expect(q('[data-agent-error]')).toBeTruthy());
    expect(qa('[data-agent-option]').map((o) => o.dataset.agentOption)).toEqual(['a1']);
    expect(el.shadowRoot!.querySelector('[data-agent-picker-input]')).toBeTruthy();
  });

  it('continues past the page cap with Load more and says results are partial', async () => {
    const agents: Agent[] = Array.from({ length: 25 * 200 + 5 }, (_, i) => ({
      id: `id-${i}`,
      name: `w${i}`,
    }));
    await mount(makePrefs(), agents, 200);
    expect(agentUrls).toHaveLength(25);
    const input = await openPicker();
    await type(input, 'w5004');
    expect(qa('[data-agent-option]')).toHaveLength(0);
    expect(q('[data-agent-truncated]')!.textContent).toContain('5000');
    expect(q('[data-agent-no-match]')).toBeTruthy();
    q('[data-agent-load-more]')!.click();
    await vi.waitFor(() => expect(qa('[data-agent-option]')).toHaveLength(1));
    expect(qa('[data-agent-option]')[0].dataset.agentOption).toBe('id-5004');
    expect(q('[data-agent-truncated]')).toBeNull();
  });

  it('falls back to a short ID when duplicate names lack project metadata', async () => {
    await mount(makePrefs(), [
      { id: 'abcdef12-0000', name: 'Build' },
      { id: '99887766-1111', name: 'Build' },
    ]);
    const input = await openPicker();
    await type(input, 'build');
    const opts = qa('[data-agent-option]');
    expect(opts[0].textContent).toContain('ID abcdef12');
    expect(opts[1].textContent).toContain('ID 99887766');
    opts[1].click();
    await el.updateComplete;
    expect(q('[data-agent-id="99887766-1111"]')!.textContent).toContain('Build (ID 99887766)');
  });

  it('does not select on Enter while an IME composition is active', async () => {
    await mount(makePrefs(), [{ id: 'a1', name: 'Build' }]);
    const input = await openPicker();
    input.dispatchEvent(
      new KeyboardEvent('keydown', {
        key: 'Enter',
        isComposing: true,
        bubbles: true,
        cancelable: true,
      })
    );
    await el.updateComplete;
    expect(qa('[data-agent-id]')).toHaveLength(0);
  });

  it('focuses the open search field, keeping its query, when the last row is removed', async () => {
    await mount(makePrefs({ allowed_agent_ids: ['a1'] }), [
      { id: 'a1', name: 'Build' },
      { id: 'a2', name: 'Deploy' },
    ]);
    const input = await openPicker();
    await type(input, 'dep');
    q('[data-agent-remove]')!.click();
    await vi.waitFor(() => expect(qa('[data-agent-id]')).toHaveLength(0));
    expect(active()).toBe(input);
    expect(input.value).toBe('dep');
    expect(q('[data-agent-add]')!.hasAttribute('hidden')).toBe(true);
  });

  type Loader = { loadAgents(more: boolean): Promise<void> };
  const deferred = (): {
    promise: Promise<Response>;
    resolve: (r: Response) => void;
    reject: (e: unknown) => void;
  } => {
    let resolve!: (r: Response) => void;
    let reject!: (e: unknown) => void;
    const promise = new Promise<Response>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    return { promise, resolve, reject };
  };

  it('keeps the newest results when two fresh loads overlap and the first resolves last', async () => {
    const first = deferred();
    const second = deferred();
    const queue = [first, second];
    agentsOverride = () => queue.shift()!.promise;
    await mount(makePrefs(), []);
    const run = (el as unknown as Loader).loadAgents(false);
    second.resolve(jsonRes({ agents: [{ id: 'new', name: 'Fresh' }] }));
    await run;
    first.resolve(jsonRes({ agents: [{ id: 'old', name: 'Stale' }] }));
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
    const input = await openPicker();
    expect(input).toBeTruthy();
    expect(qa('[data-agent-option]').map((o) => o.dataset.agentOption)).toEqual(['new']);
    expect(q('[data-agent-loading]')).toBeNull();
  });

  it('leaves no error or stuck Load more when an in-flight loop is aborted by a fresh load', async () => {
    agentsOverride = () =>
      Promise.resolve(jsonRes({ agents: [{ id: 'a1', name: 'Build' }], nextCursor: 'c2' }));
    await mount(makePrefs(), []);
    await openPicker();
    await vi.waitFor(() => expect(q('[data-agent-load-more]')).toBeTruthy());
    const pending = deferred();
    agentsOverride = () => pending.promise;
    q('[data-agent-load-more]')!.click();
    await el.updateComplete;
    agentsOverride = () => Promise.resolve(jsonRes({ agents: [{ id: 'a9', name: 'Other' }] }));
    await (el as unknown as Loader).loadAgents(false);
    pending.reject(new DOMException('aborted', 'AbortError'));
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
    expect(q('[data-agent-error]')).toBeNull();
    expect(q('[data-agent-load-more]')).toBeNull();
    expect(qa('[data-agent-option]').map((o) => o.dataset.agentOption)).toEqual(['a9']);
  });

  it('Enter selects the clamped highlighted item after the suggestion list shrinks', async () => {
    await mount(makePrefs(), [
      { id: 'a1', name: 'Alpha', projectId: 'proj-a' },
      { id: 'a2', name: 'Alpine' },
      { id: 'a3', name: 'Alto' },
    ]);
    const input = await openPicker();
    await type(input, 'al');
    await key(input, 'ArrowDown');
    await key(input, 'ArrowDown');
    expect(input.getAttribute('aria-activedescendant')).toBe('agent-opt-2');
    // Shrink the list without an input event: a selected agent leaves suggestions.
    el['draft'] = { ...el['draft'], allowedAgentIds: ['a2', 'a3'] };
    await el.updateComplete;
    expect(qa('[data-agent-option]')).toHaveLength(1);
    expect(input.getAttribute('aria-activedescendant')).toBe('agent-opt-0');
    await key(input, 'Enter');
    expect(qa('[data-agent-id]').map((r) => r.dataset.agentId)).toEqual(['a2', 'a3', 'a1']);
  });
});
