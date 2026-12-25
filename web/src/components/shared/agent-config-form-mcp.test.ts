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

import { describe, it, expect, beforeAll, afterEach } from 'vitest';
import type { AgentEditability } from '../../shared/types.js';
import type { ScionAgentConfigForm } from './agent-config-form.js';
import type { MCPServersChangeDetail } from './mcp-servers-editor.js';

function makeEditability(mcpDisposition: 'now' | 'held' | 'locked' = 'now'): AgentEditability {
  return {
    phase: mcpDisposition === 'held' ? 'running' : 'stopped',
    fields: {
      'config.mcp_servers': {
        tier: 'T1',
        disposition: mcpDisposition,
        reason: mcpDisposition === 'locked' ? 'Locked' : undefined,
      },
    },
  };
}

describe('scion-agent-config-form mcp_servers integration', () => {
  beforeAll(async () => {
    await import('./agent-config-form.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mountForm(props: Partial<ScionAgentConfigForm>): Promise<ScionAgentConfigForm> {
    const el = document.createElement('scion-agent-config-form') as ScionAgentConfigForm;
    Object.assign(el, props);
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('shows MCP Servers tab in create mode and hides it when hideMcp/hideSkills is set', async () => {
    const form = await mountForm({ mode: 'create' });
    const tabs = Array.from(form.shadowRoot?.querySelectorAll('sl-tab') ?? []).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toContain('mcp');

    form.hideMcp = true;
    await form.updateComplete;
    const tabsHidden = Array.from(form.shadowRoot?.querySelectorAll('sl-tab') ?? []).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabsHidden).not.toContain('mcp');
    expect(form.fields.some((f) => f.key === 'config.mcp_servers')).toBe(false);
  });

  it('emits config.mcp_servers in create mode and blocks invalid rows via validate()', async () => {
    const form = await mountForm({ mode: 'create' });
    expect(form.collectConfigPatch()).toEqual({});

    const editor = form.shadowRoot?.querySelector('scion-mcp-servers-editor') as HTMLElement;
    expect(editor).not.toBeNull();

    // Invalid state blocks validate().
    editor.dispatchEvent(
      new CustomEvent<MCPServersChangeDetail>('mcp-servers-change', {
        detail: {
          servers: {},
          valid: false,
          errors: ['MCP server #1: Server name is required.'],
        },
        bubbles: true,
        composed: true,
      })
    );
    await form.updateComplete;
    expect(form.validate()).toContain('MCP server #1: Server name is required.');

    // Valid server emits in collectConfigPatch().
    editor.dispatchEvent(
      new CustomEvent<MCPServersChangeDetail>('mcp-servers-change', {
        detail: {
          servers: {
            docs: { transport: 'stdio', command: 'npx', args: ['-y', 'docs-mcp'] },
          },
          valid: true,
          errors: [],
        },
        bubbles: true,
        composed: true,
      })
    );
    await form.updateComplete;
    expect(form.validate()).toEqual([]);
    expect(form.collectConfigPatch()).toEqual({
      mcp_servers: {
        docs: { transport: 'stdio', command: 'npx', args: ['-y', 'docs-mcp'] },
      },
    });
  });

  it('omits untouched mcp_servers in edit mode and emits null when all servers are removed', async () => {
    const form = await mountForm({
      mode: 'edit',
      values: {
        mcp_servers: {
          docs: { transport: 'stdio', command: 'npx' },
        },
      },
      editValues: { envVisible: true },
      editability: makeEditability('now'),
    });

    // Untouched -> omitted.
    expect(form.collectConfigPatch()).toEqual({});

    // Remove all -> explicit null clear in edit mode.
    const editor = form.shadowRoot?.querySelector('scion-mcp-servers-editor') as HTMLElement;
    editor.dispatchEvent(
      new CustomEvent<MCPServersChangeDetail>('mcp-servers-change', {
        detail: { servers: {}, valid: true, errors: [] },
        bubbles: true,
        composed: true,
      })
    );
    await form.updateComplete;
    expect(form.collectConfigPatch()).toEqual({ mcp_servers: null });
  });

  it('locks config.mcp_servers and never emits it when envVisible is false in edit mode', async () => {
    const form = await mountForm({
      mode: 'edit',
      values: {
        mcp_servers: {
          docs: { transport: 'stdio', command: 'npx' },
        },
      },
      editValues: { envVisible: false },
      editability: makeEditability('now'),
    });

    const field = form.fields.find((f) => f.key === 'config.mcp_servers')!;
    expect(form.fieldSaveable(field)).toBe(false);
    expect(form.fieldState(field).disposition).toBe('locked');

    const editor = form.shadowRoot?.querySelector('scion-mcp-servers-editor') as HTMLElement & {
      readOnly: boolean;
      envVisible: boolean;
    };
    expect(editor.readOnly).toBe(true);
    expect(editor.envVisible).toBe(false);

    // Even if an event fires, collectConfigPatch must never emit mcp_servers.
    editor.dispatchEvent(
      new CustomEvent<MCPServersChangeDetail>('mcp-servers-change', {
        detail: { servers: {}, valid: true, errors: [] },
        bubbles: true,
        composed: true,
      })
    );
    await form.updateComplete;
    expect(form.collectConfigPatch()).toEqual({});
  });

  it('respects held and locked editability dispositions for config.mcp_servers', async () => {
    const heldForm = await mountForm({
      mode: 'edit',
      values: { mcp_servers: {} },
      editValues: { envVisible: true },
      editability: makeEditability('held'),
    });
    const field = heldForm.fields.find((f) => f.key === 'config.mcp_servers')!;
    expect(heldForm.fieldSaveable(field)).toBe(true);
    expect(heldForm.fieldState(field).disposition).toBe('held');

    const lockedForm = await mountForm({
      mode: 'edit',
      values: { mcp_servers: {} },
      editValues: { envVisible: true },
      editability: makeEditability('locked'),
    });
    const lockedField = lockedForm.fields.find((f) => f.key === 'config.mcp_servers')!;
    expect(lockedForm.fieldSaveable(lockedField)).toBe(false);
    expect(lockedForm.fieldState(lockedField).disposition).toBe('locked');
  });
});
