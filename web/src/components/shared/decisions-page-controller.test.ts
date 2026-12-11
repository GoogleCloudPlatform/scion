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

import { describe, it, expect, vi, beforeEach } from 'vitest';
import type { LitElement } from 'lit';
import type { DecisionView } from '../../shared/types.js';
import type { ProjectDecisionPromptView } from '../../client/project-decisions.js';
import { DecisionsPageController, type DecisionsPageAdapter } from './decisions-page-controller.js';

const { mockDismissDecisionPrompt, mockFetchAskerAnswerability } = vi.hoisted(() => ({
  mockDismissDecisionPrompt: vi.fn(),
  mockFetchAskerAnswerability: vi.fn(),
}));

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

vi.mock('../../client/decision-prompts.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/decision-prompts.js')>();
  return {
    ...actual,
    dismissDecisionPrompt: mockDismissDecisionPrompt,
    fetchAskerAnswerability: mockFetchAskerAnswerability,
  };
});

function makeDecision(over: Partial<DecisionView> = {}): DecisionView {
  return {
    rowId: 'r-1',
    messageId: 'm-1',
    key: 'D1',
    ref: 'D1',
    version: 1,
    status: 'pending',
    askerAgentId: 'a-1',
    askerAgentName: 'release-bot',
    question: 'Approve action?',
    choices: [
      { id: 'approve', label: 'Approve' },
      { id: 'reject', label: 'Reject' },
    ],
    ...over,
  };
}

function makePrompt(over: Partial<ProjectDecisionPromptView> = {}): ProjectDecisionPromptView {
  return {
    promptMessageId: 'm-normal',
    promptAvailable: true,
    chatKey: 'topic-1',
    conversationLabel: '#release',
    conversationAvailable: true,
    askerAgentId: 'a-1',
    askerAgentName: 'release-bot',
    createdAt: '2026-11-16T09:00:00Z',
    answerMode: 'single',
    waitingOnYou: true,
    canAnswer: true,
    decisions: [makeDecision()],
    ...over,
  };
}

function makeController(): DecisionsPageController {
  const host = {
    isConnected: true,
    addController: vi.fn(),
    removeController: vi.fn(),
    requestUpdate: vi.fn(),
    updateComplete: Promise.resolve(true),
  } as unknown as LitElement;

  const adapter: DecisionsPageAdapter = {
    scope: 'project',
    getPageData: () => null,
    canOperate: () => true,
    configureStateScope: () => undefined,
    resolvePromptProjectId: () => 'proj-1',
    fetchPending: vi.fn(),
    fetchMade: vi.fn(),
  };

  const ctrl = new DecisionsPageController(host, adapter);
  ctrl.currentUserId = 'u-me';
  ctrl.clockNow = () => Date.parse('2026-12-10T12:00:00Z');
  return ctrl;
}

describe('DecisionsPageController rule-proposal bulk selection & dismiss exclusion', () => {
  beforeEach(() => {
    mockDismissDecisionPrompt.mockReset();
    mockFetchAskerAnswerability.mockReset();
    mockFetchAskerAnswerability.mockResolvedValue({ state: 'ok' });
  });

  it('excludes rule-proposal prompts from selection, select-all, and bulk dismiss', async () => {
    const rpPrompt = makePrompt({
      promptMessageId: 'm-rp',
      chatKey: 'rule-proposals:proj-1',
      conversationLabel: 'Rule proposals',
      conversationAvailable: false,
      decisions: [
        makeDecision({
          rowId: 'r-rp',
          messageId: 'm-rp',
          key: 'rp-1',
          ref: 'rp-1',
          question: 'Approve create proposal for trigger?',
        }),
      ],
    });
    const normalPrompt = makePrompt({
      promptMessageId: 'm-normal',
      chatKey: 'topic-1',
      conversationLabel: '#release',
      decisions: [
        makeDecision({
          rowId: 'r-normal',
          messageId: 'm-normal',
          key: 'D1',
          ref: 'D1',
          question: 'Ship today?',
        }),
      ],
    });

    const ctrl = makeController();
    ctrl.pendingPrompts = [rpPrompt, normalPrompt];

    expect(ctrl.isPromptSelectable(rpPrompt)).toBe(false);
    expect(ctrl.isPromptSelectable(normalPrompt)).toBe(true);

    ctrl.setPromptSelected(rpPrompt, true);
    expect(ctrl.selectedPromptIds.has(rpPrompt.promptMessageId)).toBe(false);

    ctrl.toggleSelectAllPrompts(true);
    expect([...ctrl.selectedPromptIds]).toEqual([normalPrompt.promptMessageId]);

    ctrl.openBulkDismissDialog();
    expect(ctrl.bulkDismissPrompts.map((p) => p.promptMessageId)).toEqual([
      normalPrompt.promptMessageId,
    ]);

    mockDismissDecisionPrompt.mockResolvedValue({
      ok: true,
      dismissed: [
        {
          ...normalPrompt.decisions[0]!,
          status: 'decided',
        },
      ],
      alreadyDismissed: [],
      notFound: [],
      responseMessageId: 'resp-1',
    });

    await ctrl.confirmBulkDismiss();
    ctrl.hostDisconnected();

    expect(mockDismissDecisionPrompt).toHaveBeenCalledTimes(1);
    expect(mockDismissDecisionPrompt).toHaveBeenCalledWith(
      normalPrompt.promptMessageId,
      expect.objectContaining({
        decisionIds: ['r-normal'],
      })
    );
  });
});
