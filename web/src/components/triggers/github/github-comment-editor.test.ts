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
 * M5.3a tests for:
 * - `scion-github-comment-editor` round-trip (body, target, replyInThread, unknown-key preservation)
 * - `scion-github-action-options` (`ackComment` toggle + body, `githubToken` select, `github.comment` switching)
 * - `sanitizeCommandActionForSave` & `buildGitHubPresetPatchRequest` serialization and minimal diffing
 */

import { describe, it, expect, beforeAll, afterEach } from 'vitest';
import { clearSourceExtensionsForTests, getActionEditor } from '../source-extensions.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { ScionTriggerActionEditor } from '../action-editor.js';
import type { TriggerActionSpec, TriggerDefinition } from '../types.js';
import type { ScionGithubCommentEditor } from './github-comment-editor.js';
import type { ScionGithubActionOptions } from './github-action-options.js';
import { registerGitHubExtensions } from './register.js';
import {
  GITHUB_COMMENT_ACTION_TYPE,
  buildGitHubPresetPatchRequest,
  createDefaultGitHubCommentAction,
  sanitizeCommandActionForSave,
  type CompiledTriggerPreset,
} from './types.js';

function setSlInputValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
}

function setSlSelectValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function setSlCheckboxChecked(el: Element, checked: boolean): void {
  (el as unknown as { checked: boolean }).checked = checked;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function makeBaseTrigger(actions: TriggerActionSpec[]): TriggerDefinition {
  return {
    id: 'tr-1',
    projectId: 'proj-1',
    name: 'github-review',
    source: { kind: 'github', id: '' },
    match: {
      types: ['github.issue_comment.created'],
      rules: [{ dialect: 'cel', expr: "event.attributes.command == 'review'" }],
      form: { preset: 'github.command', version: 1, fields: { command: 'review' } },
    },
    actions,
    subject: { mode: 'new' },
    status: 'active',
    authorizationRevision: 1,
    fireCount: 0,
    errorCount: 0,
    createdAt: '2026-11-28T00:00:00Z',
    updatedAt: '2026-11-28T00:00:00Z',
  };
}

const BASE_COMPILED: CompiledTriggerPreset = {
  match: {
    types: ['github.issue_comment.created'],
    rules: [{ dialect: 'cel', expr: "event.attributes.command == 'review'" }],
  },
  subject: { mode: 'new' },
  form: { preset: 'github.command', version: 1, fields: { command: 'review' } },
};

describe('ScionGithubCommentEditor (M5.3a)', () => {
  beforeAll(async () => {
    await import('./github-comment-editor.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('round-trips body, target, and replyInThread while preserving unknown keys', async () => {
    const initial = {
      ...createDefaultGitHubCommentAction(),
      body: 'Initial body',
      target: 'event',
      replyInThread: false,
      futureKey: 'preserve-me',
    } as unknown as TriggerActionSpec;

    const emitted: TriggerActionSpec[] = [];
    const el = document.createElement('scion-github-comment-editor') as ScionGithubCommentEditor;
    el.action = initial;
    el.addEventListener('action-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ action: TriggerActionSpec }>).detail.action);
    });
    document.body.appendChild(el);
    await el.updateComplete;

    const bodyInput = el.shadowRoot!.querySelector('[data-testid="github-comment-body"]')!;
    const replyCheckbox = el.shadowRoot!.querySelector(
      '[data-testid="github-comment-reply-in-thread"]'
    )!;
    const targetSelect = el.shadowRoot!.querySelector('[data-testid="github-comment-target"]')!;

    expect((bodyInput as unknown as { value: string }).value).toBe('Initial body');
    expect((targetSelect as unknown as { value: string }).value).toBe('event');

    setSlInputValue(bodyInput, 'Thanks @${event.attributes.sender}!');
    await el.updateComplete;
    setSlCheckboxChecked(replyCheckbox, true);
    await el.updateComplete;

    const latest = emitted[emitted.length - 1] as unknown as Record<string, unknown>;
    expect(latest['type']).toBe(GITHUB_COMMENT_ACTION_TYPE);
    expect(latest['body']).toBe('Thanks @${event.attributes.sender}!');
    expect(latest['target']).toBe('event');
    expect(latest['replyInThread']).toBe(true);
    expect(latest['futureKey']).toBe('preserve-me');

    const serialized = sanitizeCommandActionForSave(emitted[emitted.length - 1]);
    expect(serialized).toEqual({
      type: 'github.comment',
      body: 'Thanks @${event.attributes.sender}!',
      target: 'event',
      replyInThread: true,
      futureKey: 'preserve-me',
    });

    // Unchecking replyInThread omits it on serialization
    setSlCheckboxChecked(replyCheckbox, false);
    await el.updateComplete;
    const serializedNoThread = sanitizeCommandActionForSave(emitted[emitted.length - 1]);
    expect(serializedNoThread).toEqual({
      type: 'github.comment',
      body: 'Thanks @${event.attributes.sender}!',
      target: 'event',
      futureKey: 'preserve-me',
    });
  });

  it('ignores edits when readonly is true', async () => {
    const emitted: TriggerActionSpec[] = [];
    const el = document.createElement('scion-github-comment-editor') as ScionGithubCommentEditor;
    el.action = { type: 'github.comment', body: 'Locked', target: 'event' };
    el.readonly = true;
    el.addEventListener('action-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ action: TriggerActionSpec }>).detail.action);
    });
    document.body.appendChild(el);
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="github-comment-body"]')!, 'Edited');
    expect(emitted).toHaveLength(0);
  });

  it('exports a registerActionEditor-compatible descriptor with ownedKeys and sourceKinds (M5.7)', async () => {
    const { render } = await import('lit');
    const { createGitHubCommentActionEditorRegistration } =
      await import('./github-comment-editor.js');
    const reg = createGitHubCommentActionEditorRegistration();
    expect(reg.label).toBe('Comment');
    expect(reg.ownedKeys).toEqual(['body', 'target', 'replyInThread']);
    expect(reg.sourceKinds).toEqual(['github']);
    expect(reg.createDefault()).toEqual({
      type: 'github.comment',
      body: '',
      target: 'event',
      replyInThread: false,
    });

    const host = document.createElement('div');
    document.body.appendChild(host);
    const changes: TriggerActionSpec[] = [];
    render(
      reg.render({
        action: { type: 'github.comment', body: 'Hi', target: 'event' },
        onChange: (next) => changes.push(next),
        readonly: false,
      }),
      host
    );

    const editor = host.querySelector('scion-github-comment-editor') as ScionGithubCommentEditor;
    expect(editor).not.toBeNull();
    await editor.updateComplete;
    setSlInputValue(
      editor.shadowRoot!.querySelector('[data-testid="github-comment-body"]')!,
      'Updated via hook'
    );
    expect(changes).toHaveLength(1);
    expect(changes[0].body).toBe('Updated via hook');
  });
});

describe('ScionGithubActionOptions — ackComment and githubToken (M5.3a)', () => {
  beforeAll(async () => {
    await import('./github-action-options.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('serializes githubToken values (installation, user_preferred, empty) and emits PATCH diffs on change', async () => {
    const { createDefaultGitHubDispatchAction } = await import('./github-action-options.js');
    const emitted: TriggerActionSpec[][] = [];
    const el = document.createElement('scion-github-action-options') as ScionGithubActionOptions;
    el.actions = [
      {
        ...createDefaultGitHubDispatchAction(),
        template: 'code-reviewer',
        task: 'Review PR',
      },
    ];
    el.addEventListener('actions-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ actions: TriggerActionSpec[] }>).detail.actions);
    });
    document.body.appendChild(el);
    await el.updateComplete;

    const tokenSelect = el.shadowRoot!.querySelector('[data-testid="dispatch-github-token"]')!;
    expect((tokenSelect as unknown as { value: string }).value).toBe('installation');

    // Switch to user_preferred
    setSlSelectValue(tokenSelect, 'user_preferred');
    await el.updateComplete;
    const withUserPref = emitted[emitted.length - 1];
    expect(sanitizeCommandActionForSave(withUserPref[0])).toEqual({
      type: 'dispatch_agent',
      template: 'code-reviewer',
      task: 'Review PR',
      githubToken: 'user_preferred',
    });

    // PATCH diff from installation -> user_preferred MUST send actions (authority-relevant)
    const orig = makeBaseTrigger([
      {
        type: 'dispatch_agent',
        template: 'code-reviewer',
        task: 'Review PR',
        ...({ githubToken: 'installation' } as Record<string, unknown>),
      },
    ]);
    const patch = buildGitHubPresetPatchRequest({
      original: orig,
      name: orig.name,
      compiled: BASE_COMPILED,
      actions: withUserPref,
      subjectMode: 'new',
    });
    expect(patch['actions']).toEqual([
      {
        type: 'dispatch_agent',
        template: 'code-reviewer',
        task: 'Review PR',
        githubToken: 'user_preferred',
      },
    ]);

    // Switch to '' (Hub default) -> omits githubToken, still triggers PATCH diff
    setSlSelectValue(tokenSelect, '');
    await el.updateComplete;
    const withEmpty = emitted[emitted.length - 1];
    expect(sanitizeCommandActionForSave(withEmpty[0])).toEqual({
      type: 'dispatch_agent',
      template: 'code-reviewer',
      task: 'Review PR',
    });
    const patchEmpty = buildGitHubPresetPatchRequest({
      original: orig,
      name: orig.name,
      compiled: BASE_COMPILED,
      actions: withEmpty,
      subjectMode: 'new',
    });
    expect(patchEmpty['actions']).toEqual([
      {
        type: 'dispatch_agent',
        template: 'code-reviewer',
        task: 'Review PR',
      },
    ]);

    // No-op (same installation token) sends no actions
    const patchNoOp = buildGitHubPresetPatchRequest({
      original: orig,
      name: orig.name,
      compiled: BASE_COMPILED,
      actions: orig.actions!,
      subjectMode: 'new',
    });
    expect(patchNoOp).toEqual({});
  });

  it('toggles ackComment on/off using suggestedAckBody and serializes ackComment.body', async () => {
    const { createDefaultGitHubDispatchAction } = await import('./github-action-options.js');
    const emitted: TriggerActionSpec[][] = [];
    const el = document.createElement('scion-github-action-options') as ScionGithubActionOptions;
    el.actions = [
      {
        ...createDefaultGitHubDispatchAction(),
        template: 'code-reviewer',
        task: 'Review PR',
      },
    ];
    el.suggestedAckBody = 'Started **${result.agent_name}** for PR.';
    el.addEventListener('actions-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ actions: TriggerActionSpec[] }>).detail.actions);
    });
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')).toBeNull();

    // Enable ack comment -> populates from suggestedAckBody
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      true
    );
    await el.updateComplete;

    const ackTextarea = el.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!;
    expect(ackTextarea).not.toBeNull();
    expect((ackTextarea as unknown as { value: string }).value).toBe(
      'Started **${result.agent_name}** for PR.'
    );

    // Edit ack body
    setSlInputValue(ackTextarea, 'On it! Agent: ${result.agent_name}');
    await el.updateComplete;
    expect(sanitizeCommandActionForSave(emitted[emitted.length - 1][0])).toEqual({
      type: 'dispatch_agent',
      template: 'code-reviewer',
      task: 'Review PR',
      githubToken: 'installation',
      ackComment: { body: 'On it! Agent: ${result.agent_name}' },
    });

    // Disable ack comment -> removes ackComment
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      false
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')).toBeNull();
    expect(sanitizeCommandActionForSave(emitted[emitted.length - 1][0])).toEqual({
      type: 'dispatch_agent',
      template: 'code-reviewer',
      task: 'Review PR',
      githubToken: 'installation',
    });
  });

  it('shows an inline error when ack comment is enabled with a blank body', async () => {
    const { createDefaultGitHubDispatchAction } = await import('./github-action-options.js');
    const { hasBlankAckComment } = await import('./types.js');
    const emitted: TriggerActionSpec[][] = [];
    const el = document.createElement('scion-github-action-options') as ScionGithubActionOptions;
    el.actions = [createDefaultGitHubDispatchAction()];
    el.addEventListener('actions-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ actions: TriggerActionSpec[] }>).detail.actions);
    });
    document.body.appendChild(el);
    await el.updateComplete;

    // Enable ack, then clear the body to whitespace
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      true
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-error"]')).toBeNull();

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!, '   ');
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-error"]')).not.toBeNull();
    expect(hasBlankAckComment(emitted[emitted.length - 1])).toBe(true);

    // Restoring non-blank text clears the error
    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!, 'Started!');
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="dispatch-ack-error"]')).toBeNull();
    expect(hasBlankAckComment(emitted[emitted.length - 1])).toBe(false);
  });

  it('renders only dispatch options in mixed action lists with no duplicate comment surface (M5.7)', async () => {
    const { createDefaultGitHubDispatchAction } = await import('./github-action-options.js');
    const el = document.createElement('scion-github-action-options') as ScionGithubActionOptions;
    el.actions = [
      createDefaultGitHubDispatchAction(),
      { type: 'github.comment', body: 'Hello', target: 'event' },
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    const dispatchCard = el.shadowRoot!.querySelector('[data-testid="dispatch-github-options"]')!;
    expect(dispatchCard.textContent).toContain('Action #1');
    expect(el.shadowRoot!.querySelector('[data-testid="github-comment-row"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="github-comment-mixed-hint"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-github-comment-editor')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="switch-to-github-comment-btn"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="add-github-comment-btn"]')).toBeNull();

    // All-comment action list renders nothing from github-action-options.
    el.actions = [{ type: 'github.comment', body: 'Only comment', target: 'event' }];
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="github-action-options"]')).toBeNull();
  });
});

describe('github.comment via registerActionEditor in ScionTriggerActionEditor (M5.7)', () => {
  beforeAll(async () => {
    await import('../action-editor.js');
    await import('./github-comment-editor.js');
    await import('./github-action-options.js');
  }, 30_000);

  afterEach(() => {
    clearSourceExtensionsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    document.body.innerHTML = '';
  });

  it('edits github.comment through the registry with one surface per row, owned-key isolation, and sourceKinds scoping', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    clearSourceExtensionsForTests();
    registerGitHubExtensions();

    expect(getActionEditor(GITHUB_COMMENT_ACTION_TYPE)).toBeDefined();

    // Mixed [dispatch_agent, github.comment] list on sourceKind='github'
    // Note: owned keys `target` and `replyInThread` are intentionally omitted on row 1,
    // while `foreignKey` is an unknown/foreign key that must be preserved byte-identically.
    const foreignPayload = { nested: ['keep', 42] };
    const initialActions: TriggerActionSpec[] = [
      { type: 'dispatch_agent', template: 'code-reviewer', task: 'Review PR' },
      {
        type: GITHUB_COMMENT_ACTION_TYPE,
        body: 'Initial comment',
        ...({ foreignKey: foreignPayload } as Record<string, unknown>),
      },
    ];

    const emitted: TriggerActionSpec[][] = [];
    const editorEl = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    editorEl.sourceKind = 'github';
    editorEl.actions = initialActions;
    editorEl.addEventListener('actions-changed', (e: Event) => {
      emitted.push((e as CustomEvent<{ actions: TriggerActionSpec[] }>).detail.actions);
    });
    document.body.appendChild(editorEl);
    await editorEl.updateComplete;

    // Exactly one editable surface per row: row 0 is dispatch_agent, row 1 is registered comment editor
    expect(editorEl.shadowRoot!.querySelectorAll('[data-action-row]')).toHaveLength(2);
    expect(
      editorEl.shadowRoot!.querySelector(
        '[data-action-custom-editor="1"][data-action-custom-type="github.comment"]'
      )
    ).not.toBeNull();
    expect(editorEl.shadowRoot!.querySelectorAll('scion-github-comment-editor')).toHaveLength(1);
    expect(
      editorEl.shadowRoot!.querySelector(
        '[data-action-type="0"] sl-radio-button[value="github.comment"]'
      )
    ).not.toBeNull();

    // Paired <scion-github-action-options> renders no duplicate comment surface
    const extrasEl = document.createElement(
      'scion-github-action-options'
    ) as ScionGithubActionOptions;
    extrasEl.actions = initialActions;
    document.body.appendChild(extrasEl);
    await extrasEl.updateComplete;
    expect(extrasEl.shadowRoot!.querySelector('scion-github-comment-editor')).toBeNull();
    expect(extrasEl.shadowRoot!.querySelector('[data-testid="github-comment-row"]')).toBeNull();

    // Editing `body` updates only `body`, leaves omitted owned keys omitted, and preserves foreignKey
    const commentEditor = editorEl.shadowRoot!.querySelector(
      'scion-github-comment-editor'
    ) as ScionGithubCommentEditor;
    await commentEditor.updateComplete;
    setSlInputValue(
      commentEditor.shadowRoot!.querySelector('[data-testid="github-comment-body"]')!,
      'Updated via registry'
    );
    await editorEl.updateComplete;

    expect(emitted.length).toBeGreaterThan(0);
    const updatedComment = emitted[emitted.length - 1][1] as unknown as Record<string, unknown>;
    expect(updatedComment['type']).toBe(GITHUB_COMMENT_ACTION_TYPE);
    expect(updatedComment['body']).toBe('Updated via registry');
    expect(Object.prototype.hasOwnProperty.call(updatedComment, 'target')).toBe(false);
    expect(Object.prototype.hasOwnProperty.call(updatedComment, 'replyInThread')).toBe(false);
    expect(updatedComment['foreignKey']).toBe(foreignPayload);

    // Not offered in the action type selector on webhook rules
    const webhookEditor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    webhookEditor.sourceKind = 'webhook';
    webhookEditor.actions = [{ type: 'message', agentId: 'a1', message: 'hi' }];
    document.body.appendChild(webhookEditor);
    await webhookEditor.updateComplete;
    expect(
      webhookEditor.shadowRoot!.querySelector('sl-radio-button[value="github.comment"]')
    ).toBeNull();

    // Flag off hides the registered action editor
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    expect(getActionEditor(GITHUB_COMMENT_ACTION_TYPE)).toBeUndefined();
  });
});

describe('setActionGitHubToken — agentRoleSource preservation (ptone/scion#9837)', () => {
  it('preserves legacy explicit agentRole with empty agentRoleSource on token switch', async () => {
    const { setActionGitHubToken } = await import('./types.js');
    const action: TriggerActionSpec = {
      type: 'dispatch_agent',
      template: 'developer',
      task: 'review',
      githubToken: 'installation',
      agentRole: 'readonly',
    };
    const next = setActionGitHubToken(action, 'user_preferred');
    expect(next.githubToken).toBe('user_preferred');
    expect(next.agentRole).toBe('readonly');
  });

  it('preserves explicit agentRole on token switch', async () => {
    const { setActionGitHubToken } = await import('./types.js');
    const action: TriggerActionSpec = {
      type: 'dispatch_agent',
      template: 'developer',
      task: 'review',
      githubToken: 'installation',
      agentRole: 'readonly',
      agentRoleSource: 'explicit',
    };
    const next = setActionGitHubToken(action, 'user_preferred');
    expect(next.githubToken).toBe('user_preferred');
    expect(next.agentRole).toBe('readonly');
    expect(next.agentRoleSource).toBe('explicit');
  });

  it('clears installation_default and ladder agentRole on token switch', async () => {
    const { setActionGitHubToken } = await import('./types.js');
    const instAction: TriggerActionSpec = {
      type: 'dispatch_agent',
      template: 'developer',
      task: 'review',
      githubToken: 'installation',
      agentRole: 'baseline',
      agentRoleSource: 'installation_default',
    };
    const nextFromInst = setActionGitHubToken(instAction, 'user_preferred');
    expect(nextFromInst.githubToken).toBe('user_preferred');
    expect(nextFromInst.agentRole).toBeUndefined();
    expect(nextFromInst.agentRoleSource).toBeUndefined();

    const ladderAction: TriggerActionSpec = {
      type: 'dispatch_agent',
      template: 'developer',
      task: 'review',
      githubToken: 'user_preferred',
      agentRole: 'full',
      agentRoleSource: 'ladder',
    };
    const nextFromLadder = setActionGitHubToken(ladderAction, 'installation');
    expect(nextFromLadder.githubToken).toBe('installation');
    expect(nextFromLadder.agentRole).toBeUndefined();
    expect(nextFromLadder.agentRoleSource).toBeUndefined();
  });

  it('keeps installation_default role when token value is unchanged', async () => {
    const { setActionGitHubToken } = await import('./types.js');
    const action: TriggerActionSpec = {
      type: 'dispatch_agent',
      template: 'developer',
      task: 'review',
      githubToken: 'installation',
      agentRole: 'baseline',
      agentRoleSource: 'installation_default',
    };
    const same = setActionGitHubToken(action, 'installation');
    expect(same.agentRole).toBe('baseline');
    expect(same.agentRoleSource).toBe('installation_default');
  });
});
