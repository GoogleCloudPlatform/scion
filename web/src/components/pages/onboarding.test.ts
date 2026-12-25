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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { apiFetch } from '../../client/api.js';
import {
  BROKER_RESTART_HINT,
  matchHarnessForPullImage,
  registryPrefill,
  registryPreviewImage,
  resolveImageStatusPill,
  welcomeProjectLabel,
  welcomeResultNote,
  type WelcomePhase,
  type WelcomePreview,
  type WelcomeResult,
} from './onboarding.js';
import { WELCOME_PROJECT_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import {
  MEMBERSHIP_CHANGED_EVENT,
  type MembershipChangedDetail,
} from '../../utils/membership-events.js';

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return { ...actual, apiFetch: vi.fn() };
});

/** The workspace step's state and handlers, reached past their private modifiers. */
interface OnboardingPage extends HTMLElement {
  loading: boolean;
  currentStep: number;
  error: string | null;
  wsProjectName: string;
  wsEmbeddedBrokerID: string;
  wsPathValidation: { resolved: string; exists: boolean; isDir: boolean } | null;
  handleWsHubCreate(): Promise<void>;
  handleWsLinkedCreate(): Promise<void>;
  gcloudADCAvailable: boolean;
  autoInjectGcloudADC: boolean;
  selectedHarnesses: Set<string>;
  harnessConfigs: Array<{ slug: string }>;
  harnessLoadFailed: boolean;
  loadHarnessConfigs(): Promise<void>;
  handleSaveRegistryAndNext(): Promise<void>;
  handleHarnessesNext(): Promise<void>;
  registryInput: string;
  imageTag: string;
  brokerRestartNeeded: boolean;
  handleSaveRegistry(): Promise<void>;
  welcomePhase: WelcomePhase;
  welcomePreview: WelcomePreview | null;
  welcomeError: string | null;
  welcomeResult: WelcomeResult | null;
  handleWelcomeContinue(): Promise<void>;
  handleWelcomeSkip(): Promise<void>;
  updateComplete: Promise<boolean>;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function respond(...responses: Response[]): void {
  const queue = [...responses];
  vi.mocked(apiFetch).mockImplementation(() => Promise.resolve(queue.shift()!));
}

let heard: MembershipChangedDetail[] = [];
const onMembership = (e: Event): void => {
  heard.push((e as CustomEvent<MembershipChangedDetail>).detail);
};

beforeAll(async () => {
  await import('./onboarding.js');
}, 60_000);

afterEach(() => {
  window.removeEventListener(MEMBERSHIP_CHANGED_EVENT, onMembership);
  vi.mocked(apiFetch).mockReset();
});

function createPage(): OnboardingPage {
  heard = [];
  window.addEventListener(MEMBERSHIP_CHANGED_EVENT, onMembership);
  const el = document.createElement('scion-page-onboarding') as unknown as OnboardingPage;
  el.wsProjectName = 'Notes';
  el.wsEmbeddedBrokerID = 'broker-1';
  el.wsPathValidation = { resolved: '/home/u/notes', exists: true, isDir: true };
  return el;
}

describe('onboarding workspace step: membership-changed after project creation', () => {
  it('creating a hub project announces a membership change for it', async () => {
    const el = createPage();
    respond(jsonResponse({ project: { id: 'p-new' } }, 201));

    await el.handleWsHubCreate();

    expect(heard).toEqual([{ kind: 'project', id: 'p-new' }]);
    expect(el.currentStep).toBe(6);
  });

  it('a hub project create that finds an existing project announces nothing', async () => {
    const el = createPage();
    respond(jsonResponse({ project: { id: 'p-old' } }, 200));

    await el.handleWsHubCreate();

    expect(heard).toEqual([]);
    expect(el.currentStep).toBe(6);
  });

  it('a failed hub project create announces nothing', async () => {
    const el = createPage();
    respond(jsonResponse({ error: { message: 'nope' } }, 500));

    await el.handleWsHubCreate();

    expect(heard).toEqual([]);
    expect(el.currentStep).toBe(0);
  });

  it('creating a linked project announces a membership change, even when linking fails', async () => {
    const el = createPage();
    respond(
      jsonResponse({ project: { id: 'p-linked' } }, 201),
      jsonResponse({ error: { message: 'link failed' } }, 500)
    );

    await el.handleWsLinkedCreate();

    expect(heard).toEqual([{ kind: 'project', id: 'p-linked' }]);
    expect(el.error).toBeTruthy();
  });

  it('a linked project create that finds an existing project announces nothing', async () => {
    const el = createPage();
    respond(
      jsonResponse({ project: { id: 'p-old' } }, 200),
      jsonResponse({ error: { message: 'link failed' } }, 500)
    );

    await el.handleWsLinkedCreate();

    expect(heard).toEqual([]);
  });

  it('a failed linked project create announces nothing', async () => {
    const el = createPage();
    respond(jsonResponse({ error: { message: 'nope' } }, 500));

    await el.handleWsLinkedCreate();

    expect(heard).toEqual([]);
  });
});

describe('onboarding harness step: gcloud ADC preference', () => {
  function createHarnessPage(): OnboardingPage {
    const el = createPage();
    el.currentStep = 4;
    el.selectedHarnesses = new Set(['claude']);
    el.gcloudADCAvailable = true;
    el.autoInjectGcloudADC = true;
    return el;
  }

  it('saves the preference through the workstation-settings PATCH, not server-config', async () => {
    const el = createHarnessPage();
    respond(jsonResponse({}), jsonResponse({ auto_inject_gcloud_adc: true }));

    await el.handleHarnessesNext();

    const calls = vi.mocked(apiFetch).mock.calls;
    expect(calls).toHaveLength(2);
    expect(calls[1][0]).toBe('/api/v1/system/workstation-settings');
    expect(calls[1][1]?.method).toBe('PATCH');
    expect(JSON.parse(calls[1][1]?.body as string)).toEqual({ auto_inject_gcloud_adc: true });
    expect(calls.some((c) => c[0] === '/api/v1/admin/server-config')).toBe(false);
    expect(el.error).toBeNull();
    expect(el.currentStep).toBe(5);
  });

  it('a failed save surfaces an error and stays on the step', async () => {
    const el = createHarnessPage();
    respond(jsonResponse({}), jsonResponse({ error: { message: 'write failed' } }, 500));

    await el.handleHarnessesNext();

    expect(el.error).toBeTruthy();
    expect(el.currentStep).toBe(4);
  });
});

describe('onboarding registry step: broker restart hint', () => {
  /**
   * Connects the page, lets its own initialize() finish (its status and
   * identity reads answer 404), and returns the text of the rendered
   * warning banners.
   */
  async function renderedWarnings(el: OnboardingPage): Promise<string[]> {
    vi.mocked(apiFetch).mockResolvedValue(jsonResponse({}, 404));
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('.loading-state')).toBeNull();
        expect(el.shadowRoot?.querySelector('.wizard')).not.toBeNull();
      });
      await el.updateComplete;
      return Array.from(el.shadowRoot?.querySelectorAll('.warning-banner') ?? []).map(
        (b) => b.textContent ?? ''
      );
    } finally {
      el.remove();
    }
  }

  function createRegistryPage(): OnboardingPage {
    const el = createPage();
    el.currentStep = 3;
    el.wsEmbeddedBrokerID = '';
    el.registryInput = 'ghcr.io/example';
    return el;
  }

  it('shows the restart hint when the server reports no embedded broker after the save', async () => {
    const el = createRegistryPage();
    respond(jsonResponse({ ok: true }), jsonResponse({ complete: false, embeddedBrokerID: '' }));

    await el.handleSaveRegistry();

    const calls = vi.mocked(apiFetch).mock.calls;
    expect(calls[0][0]).toBe('/api/v1/system/registry');
    expect(calls[1][0]).toBe('/api/v1/system/status');
    expect(el.brokerRestartNeeded).toBe(true);
    expect(el.error).toBeNull();

    expect(await renderedWarnings(el)).toContainEqual(expect.stringContaining(BROKER_RESTART_HINT));
  });

  it('no hint when the embedded broker is running', async () => {
    const el = createRegistryPage();
    respond(jsonResponse({ ok: true }), jsonResponse({ complete: false, embeddedBrokerID: 'b-1' }));

    await el.handleSaveRegistry();

    expect(el.brokerRestartNeeded).toBe(false);
    expect(el.wsEmbeddedBrokerID).toBe('b-1');

    expect(await renderedWarnings(el)).not.toContainEqual(
      expect.stringContaining(BROKER_RESTART_HINT)
    );
  });

  it('a failed save does not check the broker', async () => {
    const el = createRegistryPage();
    respond(jsonResponse({ error: { message: 'nope' } }, 500));

    await el.handleSaveRegistry();

    expect(vi.mocked(apiFetch).mock.calls).toHaveLength(1);
    expect(el.brokerRestartNeeded).toBe(false);
    expect(el.error).toBeTruthy();
  });

  it('the workspace step names the restart when no embedded broker is known', async () => {
    const el = createPage();
    el.wsEmbeddedBrokerID = '';

    await el.handleWsLinkedCreate();

    expect(el.error).toBe(`No embedded broker available. ${BROKER_RESTART_HINT}`);
    expect(vi.mocked(apiFetch)).not.toHaveBeenCalled();
  });
});

describe('onboarding registry step: pre-fill', () => {
  it('never pre-fills the server node env, and needs no save for it', () => {
    const p = registryPrefill({
      imageRegistry: 'node.example/scion',
      imageRegistrySource: 'node_env',
      imageRegistrySaveable: 'file.example/scion',
    });
    expect(p.effective).toBe('node.example/scion');
    expect(p.input).toBe('file.example/scion');
    expect(p.fromNodeEnv).toBe(true);
  });

  it('pre-fills the saveable value for a saved or file registry', () => {
    const p = registryPrefill({
      imageRegistry: 'db.example/scion',
      imageRegistrySource: 'hub_db',
      imageRegistrySaveable: 'db.example/scion',
    });
    expect(p.input).toBe('db.example/scion');
    expect(p.fromNodeEnv).toBe(false);
  });

  it('suggests the default when nothing is saveable', () => {
    const p = registryPrefill({
      imageRegistry: 'node.example/scion',
      imageRegistrySource: 'node_env',
    });
    expect(p.input).toBe('ghcr.io/homebrew-scion');
    expect(registryPrefill(null).input).toBe('ghcr.io/homebrew-scion');
  });

  it('falls back to imageRegistry for a hub that does not report the source', () => {
    const p = registryPrefill({ imageRegistry: 'old.example/scion' });
    expect(p.input).toBe('old.example/scion');
    expect(p.fromNodeEnv).toBe(false);
  });

  it('uses hub imageRegistrySuggestion when provided, including empty for nightly', () => {
    expect(
      registryPrefill({
        imageRegistrySource: 'default',
        imageRegistrySaveable: '',
        imageRegistrySuggestion: 'registry.example/stable',
      }).input
    ).toBe('registry.example/stable');

    expect(
      registryPrefill({
        imageRegistrySource: 'default',
        imageRegistrySaveable: '',
        imageRegistrySuggestion: '',
      }).input
    ).toBe('');

    // Saveable configured value still takes precedence over suggestion.
    expect(
      registryPrefill({
        imageRegistry: 'saved.example/scion',
        imageRegistrySource: 'hub_db',
        imageRegistrySaveable: 'saved.example/scion',
        imageRegistrySuggestion: 'registry.example/stable',
      }).input
    ).toBe('saved.example/scion');
  });
});

describe('onboarding registry step: preview image tag', () => {
  afterEach(() => {
    sessionStorage.clear();
  });

  it('uses the hub imageTag when reported and falls back to latest otherwise', () => {
    expect(registryPreviewImage('ghcr.io/homebrew-scion', 'v0.4.0-preview.3')).toBe(
      'ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.3'
    );
    expect(registryPreviewImage('ghcr.io/homebrew-scion', '')).toBe(
      'ghcr.io/homebrew-scion/scion-claude:latest'
    );
    expect(registryPreviewImage('ghcr.io/homebrew-scion')).toBe(
      'ghcr.io/homebrew-scion/scion-claude:latest'
    );
    expect(registryPreviewImage('  ', 'v0.4.0')).toBe('your-registry/scion-claude:v0.4.0');
  });

  it('renders the release tag from /api/v1/system/status in the registry step preview', async () => {
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === '/api/v1/system/status') {
        return Promise.resolve(
          jsonResponse({
            initialized: true,
            identitySet: true,
            runtimeOK: true,
            harnessesSeeded: false,
            hasWorkspace: false,
            complete: false,
            imageTag: 'v0.4.0-preview.3',
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });
    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
      });
      el.currentStep = 3;
      await el.updateComplete;
      const text = el.shadowRoot?.textContent ?? '';
      expect(text).toContain('ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.3');
      expect(text).not.toContain('scion-claude:latest');
    } finally {
      el.remove();
    }
  });
});

describe('onboarding harness step: harness config list', () => {
  const listPath = '/api/v1/harness-configs?scope=global&status=active';
  const configs = [
    {
      id: 'hc-1',
      name: 'claude',
      slug: 'claude',
      harness: 'claude',
      status: 'active',
      scope: 'global',
    },
    {
      id: 'hc-2',
      name: 'codex',
      slug: 'codex',
      harness: 'codex',
      status: 'active',
      scope: 'global',
    },
  ];

  function listCalls(): number {
    return vi.mocked(apiFetch).mock.calls.filter((c) => c[0] === listPath).length;
  }

  afterEach(() => {
    sessionStorage.clear();
  });

  it('a resume that lands on the harness step lists the harness configs', async () => {
    // A reload after the restart the registry step asks for: onboarding was
    // started and the status reports harnesses seeded.
    sessionStorage.setItem('onboardingStarted', 'true');
    sessionStorage.setItem(
      'onboardingStatus',
      JSON.stringify({ identitySet: true, runtimeOK: true, harnessesSeeded: true })
    );
    vi.mocked(apiFetch).mockImplementation((path) =>
      Promise.resolve(
        path === listPath ? jsonResponse({ harnessConfigs: configs }) : jsonResponse({}, 404)
      )
    );
    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('.harness-list')).not.toBeNull();
      });
      await el.updateComplete;

      expect(el.currentStep).toBe(4);
      expect(listCalls()).toBe(1);
      expect(el.harnessConfigs.map((hc) => hc.slug)).toEqual(['claude', 'codex']);
      expect(el.error).toBeNull();
      const listed = el.shadowRoot?.querySelector('.harness-list')?.textContent ?? '';
      expect(listed).toContain('claude');
      expect(listed).toContain('codex');
    } finally {
      el.remove();
    }
  });

  it('a failed list request shows an actionable error and a retry, not an empty list', async () => {
    vi.mocked(apiFetch).mockImplementation((path) =>
      Promise.resolve(
        path === listPath
          ? jsonResponse({ error: { message: 'harness configs unavailable' } }, 500)
          : jsonResponse({}, 404)
      )
    );
    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('.loading-state')).toBeNull();
      });
      await el.loadHarnessConfigs();
      el.currentStep = 4;
      await el.updateComplete;

      expect(el.harnessConfigs).toEqual([]);
      expect(el.harnessLoadFailed).toBe(true);
      expect(el.error).toBe(
        'harness configs unavailable (HTTP 500). Retry, or check the server log.'
      );
      expect(el.shadowRoot?.querySelector('.error-banner')?.textContent).toContain(
        'harness configs unavailable'
      );
      const retry = el.shadowRoot?.querySelector<HTMLElement>('.harness-load-retry');
      expect(retry).not.toBeNull();

      // The retry loads the list again; a success clears the error.
      vi.mocked(apiFetch).mockImplementation((path) =>
        Promise.resolve(
          path === listPath ? jsonResponse({ harnessConfigs: configs }) : jsonResponse({}, 404)
        )
      );
      retry!.click();
      await vi.waitFor(() => {
        expect(el.harnessConfigs.map((hc) => hc.slug)).toEqual(['claude', 'codex']);
      });
      expect(el.error).toBeNull();
      expect(el.harnessLoadFailed).toBe(false);
    } finally {
      el.remove();
    }
  });

  it('a failed list request without a message shows the fallback error', async () => {
    const el = createPage();
    respond(new Response('bad gateway', { status: 502 }));

    await el.loadHarnessConfigs();

    expect(el.error).toBe(
      'Failed to load harness configurations (HTTP 502). Retry, or check the server log.'
    );
    expect(el.harnessLoadFailed).toBe(true);
  });

  it('saving the registry and going on loads the list once', async () => {
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) return Promise.resolve(jsonResponse({ harnessConfigs: configs }));
      if (path === '/api/v1/system/registry') return Promise.resolve(jsonResponse({ ok: true }));
      if (path === '/api/v1/system/status') {
        return Promise.resolve(jsonResponse({ complete: false, embeddedBrokerID: 'b-1' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });
    const el = createPage();
    el.currentStep = 3;
    el.registryInput = 'ghcr.io/example';

    await el.handleSaveRegistryAndNext();
    await vi.waitFor(() => {
      expect(el.harnessConfigs.map((hc) => hc.slug)).toEqual(['claude', 'codex']);
    });

    expect(el.currentStep).toBe(4);
    expect(listCalls()).toBe(1);
  });
});

describe('onboarding welcome project step', () => {
  const preview: WelcomePreview = {
    preview_id: 'p'.repeat(64),
    expires_at: '2026-11-08T12:30:00Z',
    source: { repo: 'scion-frontiers/agent-team', path: 'templates', sha: 'a'.repeat(40) },
    manifest: {
      agent_team_repo: 'scion-frontiers/agent-team',
      agent_team_sha: 'a'.repeat(40),
      skills: [{ repo: 'addyosmani/agent-skills', ref: 'v1', sha: 'b'.repeat(40) }],
      templates: ['coordinator', 'developer'],
      files_sha256: 'sha256:' + 'c'.repeat(64),
    },
    file_count: 9,
  };

  /** Answers each path with a fresh response from routes; anything else is 404. */
  function route(routes: Record<string, () => Response>): void {
    vi.mocked(apiFetch).mockImplementation((path) => {
      const make = routes[path];
      return Promise.resolve(make ? make() : jsonResponse({}, 404));
    });
  }

  function paths(): unknown[] {
    return vi.mocked(apiFetch).mock.calls.map((c) => c[0]);
  }

  function createWelcomePage(): OnboardingPage {
    const el = createPage();
    el.currentStep = 4;
    el.selectedHarnesses = new Set(['claude']);
    return el;
  }

  /**
   * Connects the page and waits for its own initialize() to finish: the
   * page's `loading` state, not a selector, because right after connect the
   * shadow root is still empty and a selector check would pass at once.
   */
  async function mount(el: OnboardingPage): Promise<string> {
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.loading).toBe(false);
    });
    await el.updateComplete;
    return el.shadowRoot?.textContent ?? '';
  }

  afterEach(() => {
    delete window.__SCION_FEATURES__?.[WELCOME_PROJECT_FLAG];
    document.querySelectorAll('scion-page-onboarding').forEach((n) => n.remove());
  });

  it('is not shown, and the hub is not asked, while the flag is off', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, false);
    const el = createWelcomePage();
    route({ '/api/v1/system/init': () => jsonResponse({}) });

    await el.handleHarnessesNext();

    expect(el.currentStep).toBe(5);
    expect(el.welcomePhase).toBe('off');
    expect(paths()).toEqual(['/api/v1/system/init']);
  });

  it('shows the pinned shas, then Continue installs that preview', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({
      '/api/v1/system/init': () => jsonResponse({}),
      '/api/v1/system/welcome/preview': () => jsonResponse(preview),
      '/api/v1/system/welcome/install': () =>
        jsonResponse({ state: 'started', project_id: 'p-welcome', agent_id: 'a-1' }),
    });

    await el.handleHarnessesNext();
    expect(el.currentStep).toBe(5);
    expect(el.welcomePhase).toBe('preview');

    const text = await mount(el);
    expect(text).toContain('a'.repeat(40));
    expect(text).toContain('b'.repeat(40));
    expect(text).toContain('addyosmani/agent-skills');

    await el.handleWelcomeContinue();
    const install = vi
      .mocked(apiFetch)
      .mock.calls.find((c) => c[0] === '/api/v1/system/welcome/install');
    expect(install?.[1]?.method).toBe('POST');
    expect(JSON.parse(install?.[1]?.body as string)).toEqual({ preview_id: preview.preview_id });
    expect(el.welcomePhase).toBe('done');
    expect(el.welcomeResult?.state).toBe('started');
    expect(heard).toEqual([{ kind: 'project', id: 'p-welcome' }]);
  });

  it('a failed preview shows the reason and offers only Next', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({
      '/api/v1/system/init': () => jsonResponse({}),
      '/api/v1/system/welcome/preview': () =>
        jsonResponse(
          { error: { message: 'skill repository evil/x is not on the allow-list' } },
          422
        ),
    });

    await el.handleHarnessesNext();

    expect(el.welcomePhase).toBe('failed');
    expect(el.welcomeError).toContain('allow-list');
    const text = await mount(el);
    expect(text).toContain('allow-list');
    const labels = [...(el.shadowRoot?.querySelectorAll('sl-button') ?? [])].map((b) =>
      b.textContent?.trim()
    );
    expect(labels).toEqual(['Next']);
  });

  it('a failed install shows the reason and offers only Next', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({
      '/api/v1/system/init': () => jsonResponse({}),
      '/api/v1/system/welcome/preview': () => jsonResponse(preview),
      '/api/v1/system/welcome/install': () =>
        jsonResponse({ error: { message: 'the staged templates changed after the preview' } }, 422),
    });

    await el.handleHarnessesNext();
    expect(el.welcomePhase).toBe('preview');
    await mount(el);

    await el.handleWelcomeContinue();

    expect(paths()).toContain('/api/v1/system/welcome/install');
    expect(el.welcomePhase).toBe('failed');
    expect(el.welcomeError).toContain('changed after the preview');
    expect(el.welcomeResult).toBeNull();
    expect(heard).toEqual([]);
    await el.updateComplete;
    const text = el.shadowRoot?.textContent ?? '';
    expect(text).toContain('changed after the preview');
    const labels = [...(el.shadowRoot?.querySelectorAll('sl-button') ?? [])].map((b) =>
      b.textContent?.trim()
    );
    expect(labels).toEqual(['Next']);
  });

  it('Skip records the skip and goes on to the workspace', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({
      '/api/v1/system/init': () => jsonResponse({}),
      '/api/v1/system/welcome/preview': () => jsonResponse(preview),
      '/api/v1/system/welcome/skip': () => jsonResponse({ state: 'skipped' }),
    });

    await el.handleHarnessesNext();
    await el.handleWelcomeSkip();

    expect(paths()).toContain('/api/v1/system/welcome/skip');
    expect(paths()).not.toContain('/api/v1/system/welcome/install');
    expect(el.welcomePhase).toBe('done');
    expect(el.welcomeResult).toBeNull();
  });

  it('an already-run step goes straight on to the workspace', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({
      '/api/v1/system/init': () => jsonResponse({}),
      '/api/v1/system/welcome/preview': () =>
        jsonResponse({ error: { code: 'welcome_project_done' } }, 409),
    });

    await el.handleHarnessesNext();

    expect(el.welcomePhase).toBe('done');
    expect(el.currentStep).toBe(5);
  });

  it('Skip is disabled while the preview is loading', async () => {
    setFeatureFlag(WELCOME_PROJECT_FLAG, true);
    const el = createWelcomePage();
    route({});
    await mount(el);
    el.currentStep = 5;
    el.welcomePhase = 'loading';
    await el.updateComplete;
    const skip = [...(el.shadowRoot?.querySelectorAll('sl-button') ?? [])].find(
      (b) => b.textContent?.trim() === 'Skip'
    );
    expect(skip?.hasAttribute('disabled')).toBe(true);
  });

  it('names the project as actually created', () => {
    expect(
      welcomeProjectLabel({
        state: 'started',
        project_slug: 'welcome-1',
        project_name: 'welcome (1)',
      })
    ).toBe('welcome (1)');
    expect(welcomeProjectLabel({ state: 'started', project_slug: 'welcome-1' })).toBe('welcome-1');
    expect(welcomeProjectLabel(null)).toBe('welcome');
  });

  it('explains a coordinator that was not started', () => {
    expect(welcomeResultNote({ state: 'pending_credentials' })).toContain('no credentials');
    expect(welcomeResultNote({ state: 'pending_broker' })).toContain('no runtime broker');
    expect(welcomeResultNote({ state: 'started' })).toBe('');
    expect(welcomeResultNote(null)).toBe('');
  });
});

describe('onboarding system check step: runtime daemon reachability', () => {
  async function mountStep1(el: OnboardingPage): Promise<void> {
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.wizard')).not.toBeNull();
    });
    el.loading = false;
    el.currentStep = 1;
    await el.updateComplete;
  }

  it('shows fail pill and disables Next when daemon is unreachable, then passes on Re-check', async () => {
    const el = createPage();
    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path: string): Promise<Response> => {
      if (path === '/api/v1/system/check') {
        checkCalls++;
        if (checkCalls === 1) {
          return Promise.resolve(
            jsonResponse({
              ready: false,
              results: [
                { name: 'git', status: 'pass', message: 'git version 2.48.0' },
                {
                  name: 'runtime',
                  status: 'fail',
                  message:
                    'docker daemon is not running or not accessible — start the docker daemon and click Re-check',
                },
              ],
            })
          );
        }
        return Promise.resolve(
          jsonResponse({
            ready: true,
            results: [
              { name: 'git', status: 'pass', message: 'git version 2.48.0' },
              { name: 'runtime', status: 'pass', message: 'detected runtime: docker' },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    try {
      await mountStep1(el);
      await (el as unknown as { loadSystemCheck: () => Promise<void> }).loadSystemCheck();
      await el.updateComplete;

      const pills = Array.from(el.shadowRoot?.querySelectorAll('.check-item .pill') ?? []).map(
        (p) => p.textContent?.trim()
      );
      expect(pills).toEqual(['pass', 'fail']);
      const messages = Array.from(
        el.shadowRoot?.querySelectorAll('.check-item .message') ?? []
      ).map((m) => m.textContent?.trim());
      expect(messages[1]).toContain('docker daemon is not running');

      const findBtn = (label: string): Element | undefined =>
        Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find(
          (b) => b.textContent?.trim() === label
        );
      expect(findBtn('Next')?.hasAttribute('disabled')).toBe(true);

      // Click Re-check and verify live state update
      findBtn('Re-check')?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(findBtn('Next')?.hasAttribute('disabled')).toBe(false);
      });

      const updatedPills = Array.from(
        el.shadowRoot?.querySelectorAll('.check-item .pill') ?? []
      ).map((p) => p.textContent?.trim());
      expect(updatedPills).toEqual(['pass', 'pass']);
      expect(checkCalls).toBe(2);
    } finally {
      el.remove();
    }
  });

  it('clears the Git version warning and refreshes cached onboarding status on Re-check after upgrading git', async () => {
    sessionStorage.setItem(
      'onboardingStatus',
      JSON.stringify({
        initialized: true,
        identitySet: true,
        runtimeOK: true,
        harnessesSeeded: true,
        hasWorkspace: false,
        complete: false,
        gitVersion: '2.39.5',
        gitVersionOK: false,
      })
    );

    const el = createPage();
    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path: string): Promise<Response> => {
      if (path === '/api/v1/system/check') {
        checkCalls++;
        if (checkCalls === 1) {
          return Promise.resolve(
            jsonResponse({
              ready: true,
              gitVersion: '2.39.5',
              gitVersionOK: false,
              results: [
                { name: 'git', status: 'pass', message: 'git version 2.39.5' },
                { name: 'runtime', status: 'pass', message: 'detected runtime: docker' },
              ],
            })
          );
        }
        return Promise.resolve(
          jsonResponse({
            ready: true,
            gitVersion: '2.56.0',
            gitVersionOK: true,
            results: [
              { name: 'git', status: 'pass', message: 'git version 2.56.0' },
              { name: 'runtime', status: 'pass', message: 'detected runtime: docker' },
            ],
          })
        );
      }
      if (path === '/api/v1/auth/me') {
        return Promise.resolve(jsonResponse({ displayName: 'Test', email: 'test@example.com' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    try {
      await mountStep1(el);
      await (el as unknown as { loadSystemCheck: () => Promise<void> }).loadSystemCheck();
      await el.updateComplete;

      const initialNames = Array.from(
        el.shadowRoot?.querySelectorAll('.check-item .name') ?? []
      ).map((n) => n.textContent?.trim());
      expect(initialNames).toEqual(['git', 'runtime', 'Git version']);
      const initialMessages = Array.from(
        el.shadowRoot?.querySelectorAll('.check-item .message') ?? []
      ).map((m) => m.textContent?.trim());
      expect(initialMessages[2]).toContain('Detected: 2.39.5');

      const findBtn = (label: string): Element | undefined =>
        Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find(
          (b) => b.textContent?.trim() === label
        );

      // Click Re-check after `brew install git` installs 2.56.0.
      findBtn('Re-check')?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
      await vi.waitFor(async () => {
        await el.updateComplete;
        const names = Array.from(el.shadowRoot?.querySelectorAll('.check-item .name') ?? []).map(
          (n) => n.textContent?.trim()
        );
        expect(names).toEqual(['git', 'runtime']);
      });

      const updatedMessages = Array.from(
        el.shadowRoot?.querySelectorAll('.check-item .message') ?? []
      ).map((m) => m.textContent?.trim());
      expect(updatedMessages[0]).toBe('git version 2.56.0');
      expect(checkCalls).toBe(2);

      // Cached sessionStorage status is updated so a reload does not regress to 2.39.5.
      const cached = JSON.parse(sessionStorage.getItem('onboardingStatus') ?? '{}') as {
        gitVersion?: string;
        gitVersionOK?: boolean;
      };
      expect(cached.gitVersion).toBe('2.56.0');
      expect(cached.gitVersionOK).toBe(true);
    } finally {
      el.remove();
    }
  });
});

describe('onboarding harness step: image status pill and local images', () => {
  const listPath = '/api/v1/harness-configs?scope=global&status=active';

  it('resolveImageStatusPill maps every status/source combination explicitly', () => {
    expect(resolveImageStatusPill('valid', 'local')).toEqual({
      cssClass: 'done',
      label: '✓ ready',
      needsPull: false,
    });
    expect(resolveImageStatusPill('valid', 'registry')).toEqual({
      cssClass: 'pulling',
      label: '↓ available',
      needsPull: true,
    });
    expect(resolveImageStatusPill('valid')).toEqual({
      cssClass: 'pulling',
      label: '↓ available',
      needsPull: true,
    });
    expect(resolveImageStatusPill('valid', 'broker_check')).toEqual({
      cssClass: 'pulling',
      label: '↓ available',
      needsPull: true,
    });
    expect(resolveImageStatusPill('invalid')).toEqual({
      cssClass: 'error',
      label: '✗ not found',
      needsPull: true,
    });
    expect(resolveImageStatusPill('missing')).toEqual({
      cssClass: 'error',
      label: '✗ not found',
      needsPull: true,
    });
    expect(resolveImageStatusPill('error')).toEqual({
      cssClass: 'error',
      label: '⚠ error',
      needsPull: true,
    });
    expect(resolveImageStatusPill('unknown', 'broker_check')).toEqual({
      cssClass: 'queued',
      label: '? unknown',
      needsPull: true,
    });
    expect(resolveImageStatusPill(undefined)).toEqual({
      cssClass: 'queued',
      label: '? unknown',
      needsPull: true,
    });
  });

  it('re-checks freshly persisted valid harness configs lacking source and shows local images as ready without pull', async () => {
    const recent = new Date().toISOString();
    const configs = [
      {
        id: 'hc-antigravity',
        name: 'antigravity',
        slug: 'antigravity',
        harness: 'antigravity',
        status: 'active',
        scope: 'global',
        imageStatus: 'valid',
        imageStatusCheckedAt: recent,
        config: { image: 'scion-antigravity:latest' },
      },
      {
        id: 'hc-claude',
        name: 'claude',
        slug: 'claude',
        harness: 'claude',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-claude:latest' },
      },
    ];

    const checkCalls: string[] = [];
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: configs }));
      }
      if (path === '/api/v1/harness-configs/hc-antigravity/check-image') {
        checkCalls.push('hc-antigravity');
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'local' }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        checkCalls.push('hc-claude');
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
      });
      el.currentStep = 4;
      await el.loadHarnessConfigs();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(checkCalls).toContain('hc-antigravity');
        expect(checkCalls).toContain('hc-claude');
        const texts = Array.from(
          el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
        ).map((p) => p.textContent?.trim());
        expect(texts).not.toContain('checking');
      });

      const pills = Array.from(
        el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
      ).map((p) => ({ text: p.textContent?.trim(), classes: p.className }));
      expect(pills).toEqual([
        { text: '✓ ready', classes: 'image-status done' },
        { text: '↓ available', classes: 'image-status pulling' },
      ]);

      // Only antigravity was preselected (imageStatus === 'valid'), and it is
      // local so no Pull selected button should be offered.
      const buttonTexts = Array.from(
        el.shadowRoot?.querySelectorAll('.image-actions sl-button') ?? []
      ).map((b) => b.textContent?.trim());
      expect(buttonTexts.some((t) => t?.includes('Pull selected'))).toBe(false);
    } finally {
      el.remove();
    }
  });

  it('renders every hub image_status/source combination without silently falling through to unknown', async () => {
    const configs = [
      {
        id: 'hc-local',
        name: 'local-img',
        slug: 'local-img',
        harness: 'antigravity',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-antigravity:latest' },
      },
      {
        id: 'hc-registry',
        name: 'registry-img',
        slug: 'registry-img',
        harness: 'claude',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-claude:latest' },
      },
      {
        id: 'hc-valid-nosource',
        name: 'valid-nosource',
        slug: 'valid-nosource',
        harness: 'codex',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-codex:latest' },
      },
      {
        id: 'hc-invalid',
        name: 'invalid-img',
        slug: 'invalid-img',
        harness: 'gemini',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-gemini:latest' },
      },
      {
        id: 'hc-missing',
        name: 'missing-img',
        slug: 'missing-img',
        harness: 'opencode',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-opencode:latest' },
      },
      {
        id: 'hc-error',
        name: 'error-img',
        slug: 'error-img',
        harness: 'amp',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-amp:latest' },
      },
      {
        id: 'hc-unknown',
        name: 'unknown-img',
        slug: 'unknown-img',
        harness: 'cursor',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-cursor:latest' },
      },
    ];

    const responses: Record<string, { image_status: string; source?: string }> = {
      'hc-local': { image_status: 'valid', source: 'local' },
      'hc-registry': { image_status: 'valid', source: 'registry' },
      'hc-valid-nosource': { image_status: 'valid' },
      'hc-invalid': { image_status: 'invalid' },
      'hc-missing': { image_status: 'missing' },
      'hc-error': { image_status: 'error' },
      'hc-unknown': { image_status: 'unknown', source: 'broker_check' },
    };

    let checked = 0;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: configs }));
      }
      const match = /^\/api\/v1\/harness-configs\/([^/]+)\/check-image$/.exec(String(path));
      if (match && responses[match[1]]) {
        checked++;
        return Promise.resolve(jsonResponse(responses[match[1]]));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
      });
      el.currentStep = 4;
      await el.loadHarnessConfigs();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(checked).toBe(configs.length);
        const texts = Array.from(
          el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
        ).map((p) => p.textContent?.trim());
        expect(texts).not.toContain('checking');
      });

      const pills = Array.from(
        el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
      ).map((p) => p.textContent?.trim());
      expect(pills).toEqual([
        '✓ ready',
        '↓ available',
        '↓ available',
        '✗ not found',
        '✗ not found',
        '⚠ error',
        '? unknown',
      ]);
    } finally {
      el.remove();
    }
  });

  it('clears cached local image check statuses on handleSaveRegistry and re-checks them', async () => {
    sessionStorage.clear();
    const recent = new Date().toISOString();
    const configs = [
      {
        id: 'hc-antigravity',
        name: 'antigravity',
        slug: 'antigravity',
        harness: 'antigravity',
        status: 'active',
        scope: 'global',
        imageStatus: 'valid',
        imageStatusCheckedAt: recent,
        config: { image: 'scion-antigravity:latest' },
      },
    ];

    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path, init) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: configs }));
      }
      if (path === '/api/v1/harness-configs/hc-antigravity/check-image') {
        checkCalls++;
        if (checkCalls === 1) {
          return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'local' }));
        }
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === '/api/v1/system/registry' && init?.method === 'PUT') {
        return Promise.resolve(jsonResponse({ image_registry: 'ghcr.io/new-org' }));
      }
      if (path === '/api/v1/system/status') {
        return Promise.resolve(jsonResponse({ complete: false, embeddedBrokerID: 'broker-1' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
      });
      el.currentStep = 4;
      await el.loadHarnessConfigs();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(checkCalls).toBe(1);
        const text = el.shadowRoot
          ?.querySelector('.harness-item .image-status')
          ?.textContent?.trim();
        expect(text).toBe('✓ ready');
      });

      // Reloading without changing the registry keeps the cached local status
      // and does not re-check the image.
      await el.loadHarnessConfigs();
      await el.updateComplete;
      expect(checkCalls).toBe(1);

      // Saving a new registry must clear cached imageCheckStatuses so the
      // harness is re-checked instead of keeping the stale local status.
      el.registryInput = 'ghcr.io/new-org';
      await el.handleSaveRegistry();

      await el.loadHarnessConfigs();
      await vi.waitFor(async () => {
        await el.updateComplete;
        expect(checkCalls).toBe(2);
        const text = el.shadowRoot
          ?.querySelector('.harness-item .image-status')
          ?.textContent?.trim();
        expect(text).toBe('↓ available');
      });
    } finally {
      el.remove();
      sessionStorage.clear();
    }
  });

  it('skips in-flight image checks when checkStaleImageStatuses runs concurrently', async () => {
    sessionStorage.clear();
    const recent = new Date().toISOString();
    const configs = [
      {
        id: 'hc-antigravity',
        name: 'antigravity',
        slug: 'antigravity',
        harness: 'antigravity',
        status: 'active',
        scope: 'global',
        imageStatus: 'valid',
        imageStatusCheckedAt: recent,
        config: { image: 'scion-antigravity:latest' },
      },
      {
        id: 'hc-claude',
        name: 'claude',
        slug: 'claude',
        harness: 'claude',
        status: 'active',
        scope: 'global',
        imageStatus: 'unknown',
        config: { image: 'scion-claude:latest' },
      },
    ];

    const pending = new Map<string, (res: Response) => void>();
    const checkCalls: Record<string, number> = { 'hc-antigravity': 0, 'hc-claude': 0 };

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: configs }));
      }
      const match = /^\/api\/v1\/harness-configs\/([^/]+)\/check-image$/.exec(String(path));
      if (match) {
        const id = match[1];
        checkCalls[id] = (checkCalls[id] ?? 0) + 1;
        return new Promise<Response>((resolve) => {
          pending.set(id, resolve);
        });
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    document.body.appendChild(el);
    try {
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
      });
      el.currentStep = 4;
      await el.loadHarnessConfigs();
      await vi.waitFor(() => {
        expect(checkCalls['hc-antigravity']).toBe(1);
        expect(checkCalls['hc-claude']).toBe(1);
      });

      // Re-entering Step 4 (or reloading harness configs) while checks are
      // still in flight must not send duplicate concurrent check-image POSTs.
      await el.loadHarnessConfigs();
      await el.updateComplete;
      expect(checkCalls['hc-antigravity']).toBe(1);
      expect(checkCalls['hc-claude']).toBe(1);

      // Resolve the original in-flight checks and verify pills settle cleanly.
      pending.get('hc-antigravity')?.(jsonResponse({ image_status: 'valid', source: 'local' }));
      pending.get('hc-claude')?.(jsonResponse({ image_status: 'valid', source: 'registry' }));

      await vi.waitFor(async () => {
        await el.updateComplete;
        const pills = Array.from(
          el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
        ).map((p) => p.textContent?.trim());
        expect(pills).toEqual(['✓ ready', '↓ available']);
      });
      expect(checkCalls['hc-antigravity']).toBe(1);
      expect(checkCalls['hc-claude']).toBe(1);
    } finally {
      pending.get('hc-antigravity')?.(jsonResponse({ image_status: 'valid', source: 'local' }));
      pending.get('hc-claude')?.(jsonResponse({ image_status: 'valid', source: 'registry' }));
      el.remove();
      sessionStorage.clear();
    }
  });
});

describe('onboarding harness step: image pull watching, states, drop recovery, and attach', () => {
  const listPath = '/api/v1/harness-configs?scope=global&status=active';
  const pullPath = '/api/v1/system/images/pull';

  class FakeEventSource extends EventTarget {
    static instances: FakeEventSource[] = [];
    url: string;
    closed = false;
    onerror: ((this: EventSource, ev: Event) => unknown) | null = null;

    constructor(url: string) {
      super();
      this.url = url;
      FakeEventSource.instances.push(this);
    }

    emitUpdate(subject: string, data: Record<string, unknown>): void {
      const ev = new MessageEvent('update', {
        data: JSON.stringify({ subject, data }),
      });
      this.dispatchEvent(ev);
    }

    emitHeartbeat(): void {
      this.dispatchEvent(new MessageEvent('heartbeat', { data: String(Date.now()) }));
    }

    triggerError(): void {
      const ev = new Event('error');
      this.onerror?.call(this as unknown as EventSource, ev);
      this.dispatchEvent(ev);
    }

    close(): void {
      this.closed = true;
    }
  }

  const twoHarnesses = [
    {
      id: 'hc-claude',
      name: 'claude',
      slug: 'claude',
      harness: 'claude',
      status: 'active',
      scope: 'global',
      imageStatus: 'valid',
      config: { image: 'scion-claude:latest' },
    },
    {
      id: 'hc-codex',
      name: 'codex',
      slug: 'codex',
      harness: 'codex',
      status: 'active',
      scope: 'global',
      imageStatus: 'valid',
      config: { image: 'scion-codex:latest' },
    },
  ];

  async function flushMicrotasks(): Promise<void> {
    for (let i = 0; i < 6; i++) {
      await Promise.resolve();
    }
  }

  async function mountStep4WithHarnesses(el: OnboardingPage): Promise<void> {
    document.body.appendChild(el);
    await flushMicrotasks();
    el.loading = false;
    el.currentStep = 4;
    await el.loadHarnessConfigs();
    await flushMicrotasks();
    await el.updateComplete;
  }

  function findButton(el: OnboardingPage, label: string): HTMLElement | undefined {
    return Array.from(el.shadowRoot?.querySelectorAll<HTMLElement>('sl-button') ?? []).find(
      (b) => b.textContent?.trim() === label
    );
  }

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    FakeEventSource.instances = [];
    sessionStorage.clear();
    document.querySelectorAll('scion-page-onboarding').forEach((n) => n.remove());
  });

  it('keeps watching past 60s of silence, renders pulling, and switches to ready when done', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-long' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    const pullBtn = findButton(el, 'Pull selected');
    expect(pullBtn).toBeDefined();
    pullBtn!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(FakeEventSource.instances).toHaveLength(1);
    const es = FakeEventSource.instances[0];
    expect(es.url).toContain('system.images.job-long');

    es.emitUpdate('system.images.job-long', {
      image: 'ghcr.io/homebrew-scion/scion-claude:latest',
      status: 'pulling',
      index: 1,
      total: 1,
    });
    await flushMicrotasks();
    await el.updateComplete;

    const pillWhilePulling = el.shadowRoot
      ?.querySelector('.harness-item .image-status')
      ?.textContent?.trim();
    expect(pillWhilePulling).toContain('pulling');

    // Advance 90 seconds with no update events — must NOT give up at 60s.
    await vi.advanceTimersByTimeAsync(90_000);
    await el.updateComplete;

    expect(es.closed).toBe(false);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(true);
    expect(
      el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).toContain('pulling');

    // Finish the pull after 2+ minutes of silence.
    claudeLocal = true;
    es.emitUpdate('system.images.job-long', {
      image: 'ghcr.io/homebrew-scion/scion-claude:latest',
      status: 'done',
      index: 1,
      total: 1,
    });
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    const pillAfterDone = el.shadowRoot?.querySelector('.harness-item .image-status');
    expect(pillAfterDone?.textContent?.trim()).toBe('✓ ready');
    expect(pillAfterDone?.className).toContain('done');
    expect(findButton(el, 'Pull selected')).toBeUndefined();
  });

  it('renders pulling, ready, and per-image error states with the error message', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: twoHarnesses }));
      }
      if (String(path).endsWith('/check-image')) {
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-mixed' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    const es = FakeEventSource.instances[0];
    es.emitUpdate('system.images.job-mixed', {
      image: 'ghcr.io/homebrew-scion/scion-claude:latest',
      status: 'done',
      index: 1,
      total: 2,
    });
    es.emitUpdate('system.images.job-mixed', {
      image: 'ghcr.io/homebrew-scion/scion-codex:latest',
      status: 'pulling',
      index: 2,
      total: 2,
    });
    await flushMicrotasks();
    await el.updateComplete;

    const midPills = Array.from(
      el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
    ).map((p) => p.textContent?.trim());
    expect(midPills[0]).toBe('✓ ready');
    expect(midPills[1]).toContain('pulling');

    es.emitUpdate('system.images.job-mixed', {
      image: 'ghcr.io/homebrew-scion/scion-codex:latest',
      status: 'error',
      error: 'pull access denied for scion-codex',
      index: 2,
      total: 2,
    });
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    const finalPills = Array.from(
      el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
    ).map((p) => ({ text: p.textContent?.trim(), classes: p.className }));
    expect(finalPills).toEqual([
      { text: '✓ ready', classes: 'image-status done' },
      { text: '⚠ error', classes: 'image-status error' },
    ]);
    expect(el.shadowRoot?.textContent).toContain('pull access denied for scion-codex');
  });

  it('re-checks image status when the stream drops and reflects the real ready state', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        checkCalls++;
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-drop' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    const checksBeforeDrop = checkCalls;
    claudeLocal = true;
    FakeEventSource.instances[0].triggerError();
    await flushMicrotasks();
    await el.updateComplete;

    expect(checkCalls).toBeGreaterThan(checksBeforeDrop);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()).toBe(
      '✓ ready'
    );
  });

  it('handles events that completed before the stream opened via post-subscribe re-check', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        // Pull completes immediately on the server before EventSource opens.
        claudeLocal = true;
        return Promise.resolve(jsonResponse({ jobId: 'job-fast' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()).toBe(
      '✓ ready'
    );
  });

  it('attaches to an already-in-progress pull on 409 instead of showing a bare 409 error', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        return Promise.resolve(
          jsonResponse(
            { error: { code: 'conflict', message: 'a pull is already in progress' } },
            409
          )
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(el.error).toBeNull();
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(true);
    expect(
      el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).toContain('pulling');

    // Poll detects the image has finished pulling.
    claudeLocal = true;
    await vi.advanceTimersByTimeAsync(15_000);
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()).toBe(
      '✓ ready'
    );
  });

  it('re-attaches to an in-progress pull after a reload', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-reload' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    // First page starts the pull, then unmounts (simulating a reload).
    const first = createPage();
    (first as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(first);
    findButton(first, 'Pull selected')!.click();
    await flushMicrotasks();
    await first.updateComplete;
    first.remove();

    // Second page mounts on Step 4 and re-attaches to the saved pull job.
    const second = createPage();
    (second as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(second);

    expect((second as unknown as { imagePulling: boolean }).imagePulling).toBe(true);
    expect(FakeEventSource.instances.length).toBeGreaterThanOrEqual(2);
    const reattachedEs = FakeEventSource.instances[FakeEventSource.instances.length - 1];
    expect(reattachedEs.url).toContain('system.images.job-reload');
    expect(
      second.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).toContain('pulling');

    claudeLocal = true;
    reattachedEs.emitUpdate('system.images.job-reload', {
      image: 'ghcr.io/homebrew-scion/scion-claude:latest',
      status: 'done',
      index: 1,
      total: 1,
    });
    await flushMicrotasks();
    await second.updateComplete;

    expect((second as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(
      second.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).toBe('✓ ready');
  });

  it('surfaces a top-level pull error event and clears the pulling state', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-err' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    FakeEventSource.instances[0].emitUpdate('system.images.job-err', {
      status: 'error',
      error: 'no valid harness images to pull',
    });
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.error).toBe('no valid harness images to pull');
    expect(el.shadowRoot?.querySelector('.error-banner')?.textContent).toContain(
      'no valid harness images to pull'
    );
    expect(
      el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).not.toContain('pulling');
  });

  it('continues polling after a dropped stream while download is still in progress, then finishes when local', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let claudeLocal = false;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(
          jsonResponse({ image_status: 'valid', source: claudeLocal ? 'local' : 'registry' })
        );
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-drop-continue' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    // Stream drops while image is still downloading (source === 'registry').
    FakeEventSource.instances[0].triggerError();
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(true);
    expect(
      el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).toContain('pulling');

    // Download completes 75s later; polling picks it up and switches to ready.
    await vi.advanceTimersByTimeAsync(70_000);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(true);
    claudeLocal = true;
    await vi.advanceTimersByTimeAsync(10_000);
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()).toBe(
      '✓ ready'
    );
  });

  it('resolveImageStatusPill and matchHarnessForPullImage cover pull states and image ref shapes', () => {
    expect(resolveImageStatusPill('valid', 'registry', { status: 'pulling' })).toEqual({
      cssClass: 'pulling',
      label: 'pulling',
      needsPull: true,
    });
    expect(resolveImageStatusPill('valid', 'registry', { status: 'queued' })).toEqual({
      cssClass: 'queued',
      label: 'queued',
      needsPull: true,
    });
    expect(resolveImageStatusPill('valid', 'registry', { status: 'done' })).toEqual({
      cssClass: 'done',
      label: '✓ ready',
      needsPull: false,
    });
    expect(resolveImageStatusPill('valid', 'registry', { status: 'exists' })).toEqual({
      cssClass: 'done',
      label: '✓ ready',
      needsPull: false,
    });
    expect(
      resolveImageStatusPill('valid', 'registry', { status: 'error', error: 'denied' })
    ).toEqual({
      cssClass: 'error',
      label: '⚠ error',
      needsPull: true,
    });

    const configs = twoHarnesses as unknown as Parameters<typeof matchHarnessForPullImage>[1];
    expect(
      matchHarnessForPullImage('ghcr.io/homebrew-scion/scion-claude:v0.4.0', configs)?.id
    ).toBe('hc-claude');
    expect(
      matchHarnessForPullImage('localhost:5000/org/scion-codex@sha256:abc123', configs)?.id
    ).toBe('hc-codex');
  });

  it('cleans up EventSource and poll timer on Step 4 Back and resets pull state on handleSaveRegistry', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path, init) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        checkCalls++;
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-back' }));
      }
      if (path === '/api/v1/system/registry' && init?.method === 'PUT') {
        return Promise.resolve(jsonResponse({ image_registry: 'ghcr.io/new-org' }));
      }
      if (path === '/api/v1/system/status') {
        return Promise.resolve(jsonResponse({ complete: false, embeddedBrokerID: 'broker-1' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    const es = FakeEventSource.instances[0];
    expect(es.closed).toBe(false);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(true);

    // Click Back on Step 4 — must close EventSource, stop polling, and clear in-memory watch state.
    const backBtn = findButton(el, 'Back');
    expect(backBtn).toBeDefined();
    backBtn!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(el.currentStep).toBe(3);
    expect(es.closed).toBe(true);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);

    const checksAfterBack = checkCalls;
    await vi.advanceTimersByTimeAsync(30_000);
    expect(checkCalls).toBe(checksAfterBack);

    // Save a new registry on Step 3 and return to Step 4: must clear persisted pull,
    // re-check images, and not leave Pull selected / Re-check stuck disabled.
    el.registryInput = 'ghcr.io/new-org';
    await el.handleSaveRegistry();
    el.currentStep = 4;
    await el.loadHarnessConfigs();
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(checkCalls).toBeGreaterThan(checksAfterBack);
    const pullBtnAfter = findButton(el, 'Pull selected');
    const recheckBtnAfter = findButton(el, 'Re-check');
    expect(pullBtnAfter).toBeDefined();
    expect(pullBtnAfter?.hasAttribute('disabled')).toBe(false);
    expect(recheckBtnAfter?.hasAttribute('disabled')).toBe(false);
  });

  it('cleans up EventSource and stops polling on disconnectedCallback', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let checkCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        checkCalls++;
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-unmount' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    const es = FakeEventSource.instances[0];
    expect(es.closed).toBe(false);
    const checksBeforeRemove = checkCalls;

    el.remove();
    expect(es.closed).toBe(true);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(checkCalls).toBe(checksBeforeRemove);
  });

  it('ignores stale in-flight check-image responses that resolve after SSE done or error', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let pullStarted = false;
    const deferredChecks = new Map<string, (res: Response) => void>();

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: twoHarnesses }));
      }
      const match = /^\/api\/v1\/harness-configs\/([^/]+)\/check-image$/.exec(String(path));
      if (match) {
        if (!pullStarted) {
          return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
        }
        return new Promise<Response>((resolve) => {
          deferredChecks.set(match[1], resolve);
        });
      }
      if (path === pullPath) {
        pullStarted = true;
        return Promise.resolve(jsonResponse({ jobId: 'job-race' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(deferredChecks.has('hc-claude')).toBe(true);
    expect(deferredChecks.has('hc-codex')).toBe(true);

    // SSE delivers terminal done for claude and a specific error for codex
    // BEFORE the initial check-image poll responses resolve.
    const es = FakeEventSource.instances[0];
    es.emitUpdate('system.images.job-race', {
      image: 'ghcr.io/homebrew-scion/scion-claude:latest',
      status: 'done',
      index: 1,
      total: 2,
    });
    es.emitUpdate('system.images.job-race', {
      image: 'ghcr.io/homebrew-scion/scion-codex:latest',
      status: 'error',
      error: 'pull access denied for scion-codex',
      index: 2,
      total: 2,
    });
    await flushMicrotasks();
    await el.updateComplete;

    // Now resolve the stale in-flight poll responses.
    deferredChecks.get('hc-claude')!(jsonResponse({ image_status: 'valid', source: 'registry' }));
    deferredChecks.get('hc-codex')!(jsonResponse({ image_status: 'error' }));
    await flushMicrotasks();
    await el.updateComplete;

    // Stale responses must not overwrite local -> registry or clobber the SSE error message.
    const checkStatuses = (
      el as unknown as {
        imageCheckStatuses: Map<string, { imageStatus: string; source?: string }>;
      }
    ).imageCheckStatuses;
    expect(checkStatuses.get('hc-claude')).toEqual({
      imageStatus: 'valid',
      source: 'local',
      checking: false,
    });
    const pills = Array.from(
      el.shadowRoot?.querySelectorAll('.harness-item .image-status') ?? []
    ).map((p) => p.textContent?.trim());
    expect(pills).toEqual(['✓ ready', '⚠ error']);
    expect(el.shadowRoot?.textContent).toContain('pull access denied for scion-codex');
    expect(el.shadowRoot?.textContent).not.toContain('Image pull failed or image not found.');
  });

  it('runs a stopOnError re-check when es.onerror fires while a poll is already in flight', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let pullStarted = false;
    let postPullChecks = 0;
    let resolveInitialPoll: ((res: Response) => void) | null = null;

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        if (!pullStarted) {
          return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
        }
        postPullChecks++;
        if (postPullChecks === 1) {
          return new Promise<Response>((resolve) => {
            resolveInitialPoll = resolve;
          });
        }
        return Promise.resolve(jsonResponse({ error: { message: 'server unreachable' } }, 500));
      }
      if (path === pullPath) {
        pullStarted = true;
        return Promise.resolve(jsonResponse({ jobId: 'job-inflight-drop' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(postPullChecks).toBe(1);
    expect(resolveInitialPoll).not.toBeNull();

    // Stream drops while the initial stopOnError:false poll is still in flight.
    FakeEventSource.instances[0].triggerError();
    await flushMicrotasks();

    // Initial poll resolves with a 500 (stopOnError:false swallows it),
    // which must trigger the pending stopOnError:true re-check instead of hanging.
    resolveInitialPoll!(jsonResponse({ error: { message: 'server unreachable' } }, 500));
    await flushMicrotasks();
    await el.updateComplete;

    expect(postPullChecks).toBe(2);
    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()).toBe(
      '⚠ error'
    );
  });

  it('stops watching and shows a timeout error after 30 minutes', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        return Promise.resolve(jsonResponse({ jobId: 'job-timeout' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    findButton(el, 'Pull selected')!.click();
    await flushMicrotasks();
    await el.updateComplete;

    await vi.advanceTimersByTimeAsync(30 * 60_000);
    await flushMicrotasks();
    await el.updateComplete;

    expect((el as unknown as { imagePulling: boolean }).imagePulling).toBe(false);
    expect(FakeEventSource.instances[0].closed).toBe(true);
    expect(el.error).toContain('timed out');
    expect(
      el.shadowRoot?.querySelector('.harness-item .image-status')?.textContent?.trim()
    ).not.toContain('pulling');
  });

  it('ignores a duplicate Pull selected click while a pull is already starting', async () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);

    let pullCalls = 0;
    vi.mocked(apiFetch).mockImplementation((path) => {
      if (path === listPath) {
        return Promise.resolve(jsonResponse({ harnessConfigs: [twoHarnesses[0]] }));
      }
      if (path === '/api/v1/harness-configs/hc-claude/check-image') {
        return Promise.resolve(jsonResponse({ image_status: 'valid', source: 'registry' }));
      }
      if (path === pullPath) {
        pullCalls++;
        return Promise.resolve(jsonResponse({ jobId: 'job-once' }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = createPage();
    (el as unknown as { imageRegistry: string }).imageRegistry = 'ghcr.io/homebrew-scion';
    await mountStep4WithHarnesses(el);

    const pullBtn = findButton(el, 'Pull selected')!;
    pullBtn.click();
    pullBtn.click();
    await flushMicrotasks();
    await el.updateComplete;

    expect(pullCalls).toBe(1);
  });
});
