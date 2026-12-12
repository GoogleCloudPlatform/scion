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
 * ptone/scion#7880: Create Agent inherited placeholders resolve per-template
 * overrides above project-wide defaults, template defaults, and hub defaults,
 * and leave untouched fields out of the POST payload.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  PROJECT_TEMPLATE_OVERRIDES_FLAG,
} from '../../utils/feature-flags.js';
import {
  FROM_PROJECT,
  FROM_PROJECT_TEMPLATE_OVERRIDE,
  type AgentConfigPlaceholder,
} from '../../shared/agent-config-inherited.js';
import type { ScionPageAgentCreate } from './agent-create.js';

function setTemplateOverridesFlag(on: boolean): void {
  window.__SCION_FEATURES__ = {
    ...(window.__SCION_FEATURES__ ?? {}),
    [PROJECT_TEMPLATE_OVERRIDES_FLAG]: on,
  };
  window.dispatchEvent(new Event(FEATURE_FLAGS_CHANGED_EVENT));
}

describe('agent-create: templateOverrides placeholders (ptone/scion#7880)', () => {
  beforeAll(async () => {
    await import('./agent-create.js');
  });

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/agents/new?projectId=proj-1');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/');
  });

  it('surfaces (from project template override) placeholders when selecting a template and omits untouched fields on submit', async () => {
    setTemplateOverridesFlag(true);
    const posts: Array<Record<string, unknown>> = [];

    const json = (body: unknown, status = 200): Promise<Response> =>
      Promise.resolve(
        new Response(JSON.stringify(body), {
          status,
          headers: { 'Content-Type': 'application/json' },
        })
      );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.example.com');
        const path = url.pathname;
        if (init?.method === 'POST' && path === '/api/v1/agents' && typeof init.body === 'string') {
          const body = JSON.parse(init.body) as Record<string, unknown>;
          posts.push(body);
          return json({ agent: { id: 'agent-1', name: body.name, phase: 'created' } }, 201);
        }
        if (path === '/api/v1/projects') {
          return json({ projects: [{ id: 'proj-1', name: 'Demo', slug: 'demo' }] });
        }
        if (path === '/api/v1/projects/proj-1/settings/resolved') {
          return json({
            projectId: 'proj-1',
            project: {
              defaultHarnessConfig: 'claude',
              defaultModel: 'medium',
              defaultThinkingLevel: 30,
              templateOverrides: {
                developer: {
                  harnessConfig: 'antigravity',
                  model: 'large',
                  thinkingLevel: 75,
                },
              },
            },
            settings: {},
          });
        }
        if (path === '/api/v1/projects/proj-1/settings') {
          return json({
            defaultHarnessConfig: 'claude',
            defaultModel: 'medium',
            defaultThinkingLevel: 30,
            templateOverrides: {
              developer: {
                harnessConfig: 'antigravity',
                model: 'large',
                thinkingLevel: 75,
              },
            },
          });
        }
        if (path === '/api/v1/settings/public') {
          return json({ defaultHarnessConfig: 'gemini', defaultModel: 'small' });
        }
        if (path === '/api/v1/templates') {
          return json({
            templates: [
              {
                id: 'tmpl-dev',
                name: 'developer',
                slug: 'developer',
                harness: 'claude',
                defaultHarnessConfig: 'claude',
                status: 'active',
                scope: 'global',
                agentConfig: { model: 'small' },
              },
              {
                id: 'tmpl-other',
                name: 'other',
                slug: 'other',
                harness: 'claude',
                status: 'active',
                scope: 'global',
              },
            ],
          });
        }
        if (path === '/api/v1/harness-configs') {
          return json({ harnessConfigs: [] });
        }
        if (path.includes('/runtime-brokers')) {
          return json({ brokers: [] });
        }
        return json({});
      })
    );

    const el = document.createElement('scion-page-agent-create') as ScionPageAgentCreate & {
      projectId: string;
      templateId: string;
      name: string;
      placeholders: Record<string, AgentConfigPlaceholder>;
      harnessPlaceholder: string;
      handleSubmit: (e: Event) => Promise<void>;
    };
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.placeholders.harnessConfig).toEqual({
        value: 'antigravity',
        source: FROM_PROJECT_TEMPLATE_OVERRIDE,
      });
    });

    // Switching to 'other' (no per-template override) falls back to project-wide default.
    el.templateId = 'tmpl-other';
    await el.updateComplete;
    expect(el.placeholders.harnessConfig).toEqual({
      value: 'claude',
      source: FROM_PROJECT,
    });

    // Selecting 'developer' again surfaces per-template override placeholders.
    el.templateId = 'tmpl-dev';
    await el.updateComplete;
    expect(el.placeholders.harnessConfig).toEqual({
      value: 'antigravity',
      source: FROM_PROJECT_TEMPLATE_OVERRIDE,
    });
    expect(el.harnessPlaceholder).toBe('antigravity (from project template override)');
    expect(el.placeholders['config.model']).toEqual({
      value: 'large',
      source: FROM_PROJECT_TEMPLATE_OVERRIDE,
    });
    expect(el.placeholders['config.thinking_level']).toEqual({
      value: '75',
      source: FROM_PROJECT_TEMPLATE_OVERRIDE,
    });

    // Submitting without modifying harness/model/thinkingLevel leaves them out of POST payload.
    el.name = 'dev-agent';
    await el.handleSubmit(new Event('submit'));
    expect(posts).toHaveLength(1);
    expect(posts[0].template).toBe('tmpl-dev');
    expect(posts[0]).not.toHaveProperty('harnessConfig');
    const cfg = (posts[0].config ?? {}) as Record<string, unknown>;
    expect(cfg).not.toHaveProperty('model');
    expect(cfg).not.toHaveProperty('thinking_level');
  });
});
