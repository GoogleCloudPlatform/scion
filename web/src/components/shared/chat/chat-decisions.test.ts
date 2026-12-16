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
 * `<scion-chat-decisions>` in single mode (ptone/scion#7673, design §4.2,
 * §4.3, §4.7): pending with the recommended choice outlined, submitting,
 * answered, the 409 and error toasts, and Enter on the focused card.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import type { DecisionView } from '../../../shared/types.js';
import type { DecisionAnsweredDetail } from '../../../client/decision-prompts.js';
import { TOUCH_PRIMARY_QUERY } from '../../../utils/input-modality.js';
import { getMarkdownRenderer } from '../../../utils/markdown.js';
import { elementStyleRules } from '../../pages/__fixtures__/css-rules.js';

const apiFetch = vi.hoisted(() => vi.fn<(path: string, init?: RequestInit) => Promise<Response>>());
const showToast = vi.hoisted(() => vi.fn());

vi.mock('../../../client/api.js', async (orig) => ({
  ...(await orig<typeof import('../../../client/api.js')>()),
  apiFetch,
}));
vi.mock('../../../utils/toast.js', () => ({ showToast }));

await import('./chat-decisions.js');
type ScionChatDecisions = import('./chat-decisions.js').ScionChatDecisions;

function view(over: Partial<DecisionView> = {}): DecisionView {
  return {
    rowId: 'r1',
    messageId: 'm1',
    key: 'D234',
    ref: 'D234',
    version: 1,
    status: 'pending',
    askerAgentId: 'a1',
    askerAgentName: 'release-bot',
    question: 'Ship `v0.9` today?',
    defaultChoiceId: 'yes',
    choices: [
      { id: 'yes', label: 'Yes' },
      { id: 'no', label: 'No' },
      { id: 'wait', label: 'Wait for #812' },
    ],
    ...over,
  };
}

function noDefault(): DecisionView {
  const { defaultChoiceId: _unused, ...rest } = view();
  return rest;
}

function answered(choiceId: string, by: { id: string; name: string }): DecisionView {
  return view({
    status: 'decided',
    decision: {
      choiceId,
      label: choiceId,
      answeredByUserId: by.id,
      answeredByName: by.name,
      provenance: 'direct',
      surface: 'web',
      responseMessageId: 'resp-1',
      at: '2026-11-12T15:42:00Z',
    },
  });
}

function res(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

async function mount(decisions: DecisionView[]): Promise<ScionChatDecisions> {
  const el = document.createElement('scion-chat-decisions');
  el.messageId = 'm1';
  el.currentUserId = 'u-me';
  el.decisions = decisions;
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

const root = (el: ScionChatDecisions): ShadowRoot => el.shadowRoot!;
const button = (el: ScionChatDecisions, id: string): HTMLElement =>
  root(el).querySelector<HTMLElement>(`[data-choice="${id}"]`)!;
const foot = (el: ScionChatDecisions): string =>
  root(el).querySelector('.row-foot')?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
const card = (el: ScionChatDecisions): HTMLElement => root(el).querySelector<HTMLElement>('.card')!;

async function settle(el: ScionChatDecisions): Promise<void> {
  await getMarkdownRenderer();
  for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0));
  await el.updateComplete;
}

beforeEach(() => {
  apiFetch.mockReset();
  showToast.mockReset();
});

afterEach(() => {
  document.body.innerHTML = '';
  vi.unstubAllGlobals();
});

describe('pending', () => {
  it('shows the key, the question and the choices with the recommended one outlined', async () => {
    const el = await mount([view()]);
    await settle(el);

    expect(root(el).querySelector('.key')?.textContent).toBe('D234');
    // Question markdown is rendered (inline code), not shown raw.
    expect(root(el).querySelector('.q code')?.textContent).toBe('v0.9');
    const yes = button(el, 'yes');
    expect(yes.tagName).toBe('BUTTON');
    expect(yes.getAttribute('data-look')).toBe('outline');
    expect(yes.textContent).toContain('(recommended)');
    const no = button(el, 'no');
    expect(no.getAttribute('data-look')).toBe('default');
    expect(no.hasAttribute('disabled')).toBe(false);
    expect(foot(el)).toBe('Awaiting your answer');
  });

  it('labels the card group and describes the Enter shortcut', async () => {
    const el = await mount([view()]);
    const c = card(el);
    expect(c.getAttribute('role')).toBe('group');
    expect(c.getAttribute('tabindex')).toBe('0');
    expect(c.getAttribute('aria-label')).toBe('Ship v0.9 today?');
    const hintId = c.getAttribute('aria-describedby');
    expect(hintId).toBeTruthy();
    expect(root(el).getElementById(hintId!)?.textContent).toContain(
      'Press Enter to choose the recommended answer (outlined).'
    );
  });

  it('has no Enter hint without a recommended choice', async () => {
    const el = await mount([noDefault()]);
    expect(card(el).hasAttribute('aria-describedby')).toBe(false);
    expect(root(el).querySelector('.hint')).toBeNull();
  });

  it('omits the Enter hint and aria-describedby on touch-primary devices', async () => {
    vi.stubGlobal(
      'matchMedia',
      vi.fn((query: string) => ({
        matches: query === TOUCH_PRIMARY_QUERY,
        media: query,
        addEventListener: () => {},
        removeEventListener: () => {},
      }))
    );
    const el = await mount([view()]);
    expect(card(el).hasAttribute('aria-describedby')).toBe(false);
    expect(root(el).querySelector('.hint')).toBeNull();
  });

  it('hides the Enter hint via CSS on small viewports and touch-primary devices', () => {
    const rules = elementStyleRules('scion-chat-decisions');
    expect(
      rules.get('@media (max-width: 768px), (hover: none) and (pointer: coarse) .hint')
    ).toContain('display: none');
  });

  it('styles selected Other option (.opt.sel) with a theme-aware tint instead of fixed --scion-primary-50', () => {
    const rules = elementStyleRules('scion-chat-decisions');
    const selRule = rules.get('.opt.sel') ?? '';
    expect(selRule).toContain('var(--scion-primary-tint');
    expect(selRule).not.toContain('--scion-primary-50');
    for (const [selector, body] of rules) {
      expect(body, `${selector} must not use fixed light-theme --scion-primary-50`).not.toContain(
        '--scion-primary-50'
      );
    }
  });

  it('stacks choices as rows with descriptions when any choice has one', async () => {
    const el = await mount([
      view({
        defaultChoiceId: 'a',
        choices: [
          { id: 'a', label: 'Extend input-needed', description: 'Add a `timeout` field.' },
          { id: 'b', label: 'New waiting state' },
        ],
      }),
    ]);
    await settle(el);
    expect(root(el).querySelector('.choices.stack')).not.toBeNull();
    const a = button(el, 'a');
    expect(a.tagName).toBe('BUTTON');
    expect(a.classList.contains('recd')).toBe(true);
    expect(a.querySelector('.desc code')?.textContent).toBe('timeout');
    expect(button(el, 'b').classList.contains('recd')).toBe(false);
  });
});

describe('answering', () => {
  it('shows submitting, then the 200 view, and emits decision-answered', async () => {
    let resolve!: (r: Response) => void;
    apiFetch.mockImplementation(() => new Promise<Response>((r) => (resolve = r)));
    const el = await mount([view()]);
    const events: DecisionAnsweredDetail[] = [];
    el.addEventListener('decision-answered', (e) =>
      events.push((e as CustomEvent<DecisionAnsweredDetail>).detail)
    );

    button(el, 'no').click();
    await el.updateComplete;

    // Submitting: the clicked button spins, the others are disabled.
    expect(button(el, 'no').hasAttribute('data-loading')).toBe(true);
    expect(button(el, 'no').getAttribute('aria-busy')).toBe('true');
    expect(button(el, 'yes').hasAttribute('disabled')).toBe(true);
    expect(button(el, 'wait').hasAttribute('disabled')).toBe(true);
    expect(foot(el)).toBe('Sending…');
    const [path, init] = apiFetch.mock.calls[0]!;
    expect(path).toBe('/api/v1/decisions/r1/answer');
    const body = JSON.parse(init?.body as string) as { choice_id: string; idempotency_key: string };
    expect(body.choice_id).toBe('no');
    expect(body.idempotency_key).toBeTruthy();

    resolve(
      res(200, {
        decision: answered('no', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-1',
      })
    );
    await settle(el);

    const no = button(el, 'no');
    expect(no.getAttribute('data-look')).toBe('filled');
    expect(no.querySelector('sl-icon[name="check-circle-fill"]')).not.toBeNull();
    expect(button(el, 'yes').hasAttribute('disabled')).toBe(true);
    // The recommended outline is a pending-only treatment.
    expect(button(el, 'yes').getAttribute('data-look')).not.toBe('outline');
    expect(foot(el)).toMatch(/^Answered by you · \d{2}:\d{2}$/);
    expect(events).toEqual([
      {
        messageId: 'm1',
        decisions: [answered('no', { id: 'u-me', name: 'Me' })],
        responseMessageId: 'resp-1',
      },
    ]);
    expect(showToast).not.toHaveBeenCalled();
  });

  it('names another answerer', async () => {
    const el = await mount([answered('yes', { id: 'u-bob', name: 'Bob' })]);
    expect(foot(el)).toMatch(/^Answered by Bob · /);
    expect(button(el, 'no').hasAttribute('disabled')).toBe(true);
  });

  it('applies the winner and toasts on 409 already_answered', async () => {
    const winner = answered('yes', { id: 'u-bob', name: 'Bob' });
    apiFetch.mockResolvedValue(
      res(409, {
        error: {
          code: 'already_answered',
          message: 'already answered',
          details: { decision: winner },
        },
      })
    );
    const el = await mount([view()]);
    button(el, 'no').click();
    await settle(el);

    expect(showToast).toHaveBeenCalledWith('Already answered by Bob.', 'warning');
    expect(foot(el)).toMatch(/^Answered by Bob · /);
    expect(button(el, 'yes').getAttribute('data-look')).toBe('filled');
  });

  it('toasts the replacement on 409 replaced', async () => {
    apiFetch.mockResolvedValue(
      res(409, {
        error: {
          code: 'replaced',
          message: 'replaced',
          details: {
            decision: view({ status: 'replaced' }),
            replacedBy: view({ rowId: 'r2', version: 2 }),
          },
        },
      })
    );
    const el = await mount([view()]);
    button(el, 'yes').click();
    await settle(el);

    expect(showToast).toHaveBeenCalledWith('Replaced by v2.', 'warning');
    expect(button(el, 'yes').hasAttribute('disabled')).toBe(true);
  });

  it('re-enables the card and toasts on an error', async () => {
    apiFetch.mockResolvedValue(
      res(500, { error: { code: 'internal', message: 'something broke' } })
    );
    const el = await mount([view()]);
    const events: unknown[] = [];
    el.addEventListener('decision-answered', (e) => events.push(e));
    button(el, 'no').click();
    await settle(el);

    expect(showToast).toHaveBeenCalledWith('something broke', 'danger');
    expect(button(el, 'no').hasAttribute('data-loading')).toBe(false);
    expect(button(el, 'no').hasAttribute('disabled')).toBe(false);
    expect(foot(el)).toBe('Awaiting your answer');
    expect(events).toHaveLength(0);
  });

  it('ignores a pending view that arrives after the answer (out of order)', async () => {
    apiFetch.mockResolvedValue(
      res(200, { decision: answered('no', { id: 'u-me', name: 'Me' }), responseMessageId: 'r' })
    );
    const el = await mount([view()]);
    button(el, 'no').click();
    await settle(el);
    el.decisions = [view()];
    await el.updateComplete;
    expect(foot(el)).toMatch(/^Answered by you/);
  });
});

describe('Enter on the focused card', () => {
  it('answers with the recommended choice', async () => {
    apiFetch.mockResolvedValue(
      res(200, { decision: answered('yes', { id: 'u-me', name: 'Me' }), responseMessageId: 'r' })
    );
    const el = await mount([view()]);
    const c = card(el);
    c.focus();
    c.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, composed: true }));
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body = JSON.parse(apiFetch.mock.calls[0]![1]?.body as string) as { choice_id: string };
    expect(body.choice_id).toBe('yes');
  });

  it('does nothing without a recommended choice', async () => {
    const el = await mount([noDefault()]);
    card(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('leaves Enter on a button to the button', async () => {
    const el = await mount([view()]);
    button(el, 'no').dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, composed: true })
    );
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('does nothing once answered', async () => {
    const el = await mount([answered('yes', { id: 'u-me', name: 'Me' })]);
    card(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
  });
});

describe('agent-written markdown in the card', () => {
  async function rendered(el: ScionChatDecisions): Promise<void> {
    await vi.waitFor(
      () => {
        if (!root(el).querySelector('.desc strong')) throw new Error('markdown not rendered yet');
      },
      { timeout: 2000, interval: 10 }
    );
  }

  it('renders no link or image inside a choice button, so its text cannot open anything', async () => {
    const el = await mount([
      view({
        question: 'Ship it? See [the plan](https://example.com/plan).',
        choices: [
          {
            id: 'yes',
            label: 'Yes',
            description:
              '**Now.** See [the runbook](https://example.com/runbook) ![diagram](https://example.com/d.png)',
          },
          { id: 'no', label: 'No', description: 'Wait.' },
        ],
      }),
    ]);
    await rendered(el);

    const opt = button(el, 'yes');
    expect(opt.tagName).toBe('BUTTON');
    expect(opt.querySelector('a, img')).toBeNull();
    const desc = opt.querySelector('.desc')!;
    expect(desc.textContent).toContain('See the runbook diagram');
    // The question is not inside a control: its link stays.
    expect(root(el).querySelector('.q a')?.getAttribute('href')).toBe('https://example.com/plan');
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('drops images from elsewhere in the question', async () => {
    const el = await mount([
      view({
        question: 'Ship it? ![pixel](https://tracker.example/p.gif)',
        choices: [
          { id: 'yes', label: 'Yes', description: '**Now.**' },
          { id: 'no', label: 'No' },
        ],
      }),
    ]);
    await rendered(el);

    expect(root(el).querySelector('.q')?.textContent).toContain('Ship it?');
    expect(root(el).querySelector('img[src^="https://tracker.example"]')).toBeNull();
  });
});

describe('own answer racing a replacement', () => {
  it('keeps replaced when the own POST returns decided after the replaced event', async () => {
    let release: (r: Response) => void = () => {};
    apiFetch.mockReturnValue(new Promise<Response>((resolve) => (release = resolve)));
    const el = await mount([view()]);
    button(el, 'yes').click();
    await settle(el);

    // The --update lands first (SSE through the thread)...
    el.decisions = [
      view({
        status: 'replaced',
        replacedBy: { rowId: 'r1-v2', messageId: 'm2', version: 2, at: '2026-11-12T15:43:00Z' },
      }),
    ];
    await el.updateComplete;
    // ...then the POST that was answered just before it returns decided.
    release(
      res(200, {
        decision: answered('yes', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-1',
      })
    );
    await settle(el);

    expect(foot(el)).toMatch(/^Replaced by v2/);
    expect(root(el).querySelector('.row')?.getAttribute('data-status')).toBe('replaced');
  });
});

describe('Phase 2: single card interpreted, confirm, and change (Mocks P2-1, P2-2, P2-3, P2-6)', () => {
  function interpretedSingle(
    by: { id: string; name: string },
    over: Partial<DecisionView> = {}
  ): DecisionView {
    return view({
      status: 'decided',
      defaultChoiceId: 'no',
      decision: {
        choiceId: 'yes',
        label: 'Yes',
        answeredByUserId: by.id,
        answeredByName: by.name,
        provenance: 'agent_interpreted',
        outcome: 'answer',
        interpretedByAgentId: 'a1',
        sourceMessageId: 'msg-reply-1',
        surface: 'web',
        responseMessageId: 'resp-interp',
        at: '2026-11-12T15:44:00Z',
      },
      ...over,
    });
  }

  it('P2-1: recorded answerer sees interpreted badge, View reply, Confirm button, and Enter is a no-op', async () => {
    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    await settle(el);

    expect(root(el).querySelector('.card-head .badge.interp')?.textContent?.trim()).toBe(
      'interpreted'
    );
    const yes = button(el, 'yes');
    expect(yes.getAttribute('data-look')).toBe('filled');
    expect(yes.hasAttribute('disabled')).toBe(false);
    expect(yes.querySelector('.sb-prefix sl-icon')?.getAttribute('name')).toBe('robot');

    // defaultChoiceId ("no") is NOT outlined on an interpreted card; all buttons stay enabled.
    const no = button(el, 'no');
    expect(no.getAttribute('data-look')).toBe('default');
    expect(no.hasAttribute('disabled')).toBe(false);

    expect(foot(el)).toMatch(
      /^Interpreted by release-bot from your reply · \d\d:\d\d · View reply$/
    );
    const viewReply = root(el).querySelector<HTMLAnchorElement>('[data-action="view-reply"]')!;
    const scrolled: string[] = [];
    document.body.addEventListener('scroll-to-message', (e) =>
      scrolled.push((e as CustomEvent<{ messageId: string }>).detail.messageId)
    );
    const clickEvt = new MouseEvent('click', { bubbles: true, cancelable: true, composed: true });
    viewReply.dispatchEvent(clickEvt);
    expect(clickEvt.defaultPrevented).toBe(true);
    expect(scrolled).toEqual(['msg-reply-1']);

    const confirmBtn = root(el).querySelector<HTMLElement>('.confirm-row [data-action="confirm"]')!;
    expect(confirmBtn.textContent?.replace(/\s+/g, ' ').trim()).toBe('Confirm “Yes”');
    expect(root(el).querySelector('.hint')).toBeNull();

    // Enter on the focused card group is a no-op when status !== 'pending'.
    card(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('P2-1 -> P2-3: clicking Confirm posts choice_id and transitions to confirmed badge & footer', async () => {
    const confirmedView: DecisionView = view({
      status: 'decided',
      decision: {
        choiceId: 'yes',
        label: 'Yes',
        answeredByUserId: 'u-me',
        answeredByName: 'Me',
        provenance: 'direct',
        outcome: 'confirm',
        surface: 'web',
        responseMessageId: 'resp-conf',
        at: '2026-11-12T15:52:00Z',
      },
    });
    apiFetch.mockResolvedValueOnce(
      res(200, { decision: confirmedView, responseMessageId: 'resp-conf' })
    );

    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    const confirmBtn = root(el).querySelector<HTMLElement>('[data-action="confirm"]')!;
    confirmBtn.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]!.body as string).choice_id).toBe('yes');
    expect(root(el).querySelector('.card-head .badge.conf')?.textContent?.trim()).toBe('confirmed');
    expect(root(el).querySelector('.confirm-row')).toBeNull();
    expect(foot(el)).toMatch(
      /^Answered by you \(confirmed\) · \d\d:\d\d · first interpreted by release-bot from your reply$/
    );
  });

  it('P2-6 -> P2-3: picking a different choice opens inline change bar; Cancel restores; Change answer posts override (and survives reload)', async () => {
    const overriddenView: DecisionView = view({
      status: 'decided',
      decision: {
        choiceId: 'no',
        label: 'No',
        previousChoiceLabel: 'Yes',
        answeredByUserId: 'u-me',
        answeredByName: 'Me',
        provenance: 'direct',
        outcome: 'override',
        surface: 'web',
        responseMessageId: 'resp-over',
        at: '2026-11-12T15:53:00Z',
      },
    });
    apiFetch.mockResolvedValueOnce(
      res(200, { decision: overriddenView, responseMessageId: 'resp-over' })
    );

    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    button(el, 'no').click();
    await settle(el);

    // Did not POST yet; inline change bar is open.
    expect(apiFetch).not.toHaveBeenCalled();
    expect(root(el).querySelector('.confirm-row')).toBeNull();
    const bar = root(el).querySelector('.confirmbar')!;
    expect(bar.textContent?.replace(/\s+/g, ' ').trim()).toContain(
      'Change your answer from Yes to No? release-bot will be told.'
    );
    expect(button(el, 'yes').getAttribute('data-look')).toBe('subtle');
    expect(button(el, 'yes').querySelector('sl-icon')?.getAttribute('name')).toBe('robot');
    expect(button(el, 'no').tagName).toBe('BUTTON');
    expect((button(el, 'no') as HTMLButtonElement).type).toBe('button');
    expect(button(el, 'no').getAttribute('data-look')).toBe('filled');
    expect(button(el, 'no').getAttribute('aria-pressed')).toBe('true');
    expect(root(el).querySelector('sl-button[aria-pressed]')).toBeNull();
    expect(button(el, 'no').querySelector('sl-icon')?.getAttribute('name')).toBe('check-lg');

    // Cancel restores P2-1 without sending.
    bar.querySelector<HTMLElement>('[data-action="cancel-change"]')!.click();
    await settle(el);
    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(root(el).querySelector('.confirm-row')).not.toBeNull();
    expect(apiFetch).not.toHaveBeenCalled();

    // Open again and click Change answer.
    button(el, 'no').click();
    await settle(el);
    root(el).querySelector<HTMLElement>('[data-action="confirm-change"]')!.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]!.body as string).choice_id).toBe('no');
    expect(root(el).querySelector('.card-head .badge.over')?.textContent?.trim()).toBe('changed');
    expect(foot(el)).toMatch(
      /^Answered by you · \d\d:\d\d · changed from the interpreted answer Yes$/
    );

    // Reload parity: mounting fresh from history view with previousChoiceLabel renders identically;
    // mounting without previousChoiceLabel omits the trailing label cleanly.
    const reloaded = await mount([overriddenView]);
    expect(foot(reloaded)).toMatch(
      /^Answered by you · \d\d:\d\d · changed from the interpreted answer Yes$/
    );
    const { previousChoiceLabel: _drop, ...withoutPrev } = overriddenView.decision!;
    const fallback = await mount([{ ...overriddenView, decision: withoutPrev }]);
    expect(foot(fallback)).toMatch(
      /^Answered by you · \d\d:\d\d · changed from the interpreted answer$/
    );
  });

  it('P2-2: another viewer sees disabled choices with owner tooltip and no confirm controls', async () => {
    const el = await mount([interpretedSingle({ id: 'u-bob', name: 'Bob' })]);
    await settle(el);

    expect(root(el).querySelector('.card-head .badge.interp')?.textContent?.trim()).toBe(
      'interpreted'
    );
    for (const id of ['yes', 'no', 'wait']) {
      expect(button(el, id).hasAttribute('disabled')).toBe(true);
    }
    const tip = root(el).querySelector('sl-tooltip');
    expect(tip?.getAttribute('content')).toBe('Only Bob can confirm or change this answer');
    expect(root(el).querySelector('.confirm-row')).toBeNull();
    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(foot(el)).toMatch(
      /^Interpreted by release-bot from Bob's reply · \d\d:\d\d · View reply$/
    );
  });

  it('clicking the already-chosen interpreted choice is a no-op when confirmbar is closed and cancels confirmbar when open', async () => {
    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    await settle(el);

    // Closed `.confirmbar`: clicking the filled robot-marked choice must NOT send confirm.
    button(el, 'yes').click();
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(root(el).querySelector('.confirm-row')).not.toBeNull();

    // Open `.confirmbar` by selecting 'no', verify polite status announcement, then click 'yes' to cancel.
    button(el, 'no').click();
    await settle(el);
    const bar = root(el).querySelector('.confirmbar');
    expect(bar).not.toBeNull();
    const statusSpan = bar?.querySelector('span[role="status"]');
    expect(statusSpan?.getAttribute('aria-live')).toBe('polite');

    button(el, 'yes').click();
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(root(el).querySelector('.confirm-row')).not.toBeNull();
  });

  it('Hub-shaped 403 not_recorded_answerer (with details.decision) toasts warning and refreshes card to read-only without blocking', async () => {
    const bobInterp = interpretedSingle({ id: 'u-bob', name: 'Bob' });
    apiFetch.mockResolvedValueOnce(
      res(403, {
        error: {
          code: 'not_recorded_answerer',
          message: 'only the recorded answerer may confirm or change an interpreted answer',
          details: { decision: bobInterp },
        },
      })
    );

    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    root(el).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(el);

    expect(showToast).toHaveBeenCalledWith(
      'only the recorded answerer may confirm or change an interpreted answer',
      'warning'
    );
    expect(root(el).querySelector('sl-tooltip')?.getAttribute('content')).toBe(
      'Only Bob can confirm or change this answer'
    );
    for (const id of ['yes', 'no', 'wait']) {
      expect(button(el, id).hasAttribute('disabled')).toBe(true);
    }
    expect(root(el).querySelector('.confirm-row')).toBeNull();
    expect(root(el).querySelector('[data-reason]')).toBeNull();
    expect(root(el).querySelector('[data-note]')).toBeNull();
  });

  it('stacked (described-choice) interpreted single cards disable non-owner buttons natively and open confirmbar with aria-pressed for owner', async () => {
    const stackedChoices = [
      { id: 'yes', label: 'Yes', description: 'Deploy right away.' },
      { id: 'no', label: 'No', description: 'Hold until Monday.' },
    ];

    const elBob = await mount([
      interpretedSingle({ id: 'u-bob', name: 'Bob' }, { choices: stackedChoices }),
    ]);
    await settle(elBob);
    for (const id of ['yes', 'no']) {
      const opt = button(elBob, id);
      expect(opt.tagName.toLowerCase()).toBe('button');
      expect(opt.hasAttribute('disabled')).toBe(true);
      expect(opt.getAttribute('title')).toBe('Only Bob can confirm or change this answer');
    }
    button(elBob, 'no').click();
    await settle(elBob);
    expect(apiFetch).not.toHaveBeenCalled();
    expect(root(elBob).querySelector('.confirmbar')).toBeNull();

    const elMe = await mount([
      interpretedSingle({ id: 'u-me', name: 'Me' }, { choices: stackedChoices }),
    ]);
    await settle(elMe);
    expect(button(elMe, 'yes').hasAttribute('disabled')).toBe(false);
    button(elMe, 'yes').click();
    await settle(elMe);
    expect(apiFetch).not.toHaveBeenCalled();

    button(elMe, 'no').click();
    await settle(elMe);
    expect(root(elMe).querySelector('.confirmbar')).not.toBeNull();
    expect(button(elMe, 'no').getAttribute('aria-pressed')).toBe('true');

    button(elMe, 'yes').click();
    await settle(elMe);
    expect(root(elMe).querySelector('.confirmbar')).toBeNull();
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('closes an open confirmbar when SSE updates the row to direct-confirmed', async () => {
    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    button(el, 'no').click();
    await settle(el);
    expect(root(el).querySelector('.confirmbar')).not.toBeNull();

    el.decisions = [
      view({
        status: 'decided',
        decision: {
          choiceId: 'yes',
          label: 'Yes',
          answeredByUserId: 'u-me',
          answeredByName: 'Me',
          provenance: 'direct',
          outcome: 'confirm',
          surface: 'web',
          responseMessageId: 'resp-sse',
          at: '2026-11-12T15:55:00Z',
        },
      }),
    ];
    await settle(el);

    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(root(el).querySelector('.confirm-row')).toBeNull();
    expect(root(el).querySelector('.card-head .badge.conf')?.textContent?.trim()).toBe('confirmed');
  });

  it('omits data-readonly on sl-button while an interpreted confirmation is loading', async () => {
    let resolvePost!: (r: Response) => void;
    apiFetch.mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          resolvePost = resolve;
        })
    );

    const el = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    await settle(el);

    // Before clicking Confirm, the already-interpreted choice button is non-clickable -> data-readonly.
    expect(button(el, 'yes').hasAttribute('data-readonly')).toBe(true);

    const confirmBtn = root(el).querySelector<HTMLElement>('.confirm-row [data-action="confirm"]')!;
    confirmBtn.click();
    await el.updateComplete;

    expect(button(el, 'yes').hasAttribute('data-loading')).toBe(true);
    expect(button(el, 'yes').hasAttribute('data-readonly')).toBe(false);

    resolvePost(
      res(200, {
        decision: {
          ...interpretedSingle({ id: 'u-me', name: 'Me' }),
          decision: {
            choiceId: 'yes',
            label: 'Yes',
            answeredByUserId: 'u-me',
            answeredByName: 'Me',
            provenance: 'direct',
            outcome: 'confirm',
            surface: 'web',
            responseMessageId: 'resp-ok',
            at: '2026-11-12T15:56:00Z',
          },
        },
        responseMessageId: 'resp-ok',
      })
    );
    await settle(el);
    expect(button(el, 'yes').hasAttribute('data-loading')).toBe(false);
    expect(button(el, 'yes').hasAttribute('data-readonly')).toBe(true);
  });

  it('handles contextmenu safely when window.matchMedia is undefined', async () => {
    const el = await mount([view()]);
    await settle(el);
    const origMatchMedia = window.matchMedia;
    Object.defineProperty(window, 'matchMedia', {
      value: undefined,
      configurable: true,
      writable: true,
    });
    try {
      expect(() => {
        button(el, 'yes').dispatchEvent(
          new MouseEvent('contextmenu', {
            bubbles: true,
            composed: true,
            cancelable: true,
            clientX: 40,
            clientY: 40,
          })
        );
      }).not.toThrow();
    } finally {
      Object.defineProperty(window, 'matchMedia', {
        value: origMatchMedia,
        configurable: true,
        writable: true,
      });
    }
  });

  it('forwards surface="decisions_page" on single answer, confirm, and override', async () => {
    const elPending = await mount([view()]);
    elPending.surface = 'decisions_page';
    await settle(elPending);
    apiFetch.mockResolvedValueOnce(
      res(200, { decision: answered('yes', { id: 'u-me', name: 'Me' }), responseMessageId: 'r-p' })
    );
    button(elPending, 'yes').click();
    await settle(elPending);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toMatchObject({
      choice_id: 'yes',
      surface: 'decisions_page',
    });

    const elConfirm = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    elConfirm.surface = 'decisions_page';
    await settle(elConfirm);
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: view({
          status: 'decided',
          decision: {
            choiceId: 'yes',
            label: 'Yes',
            answeredByUserId: 'u-me',
            answeredByName: 'Me',
            provenance: 'direct',
            outcome: 'confirm',
            surface: 'decisions_page',
            responseMessageId: 'r-c',
            at: '2026-11-12T15:56:00Z',
          },
        }),
        responseMessageId: 'r-c',
      })
    );
    root(elConfirm).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(elConfirm);
    expect(JSON.parse(apiFetch.mock.calls[1]![1]?.body as string)).toMatchObject({
      choice_id: 'yes',
      surface: 'decisions_page',
    });

    const elOverride = await mount([interpretedSingle({ id: 'u-me', name: 'Me' })]);
    elOverride.surface = 'decisions_page';
    await settle(elOverride);
    button(elOverride, 'no').click();
    await settle(elOverride);
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: view({
          status: 'decided',
          decision: {
            choiceId: 'no',
            label: 'No',
            previousChoiceLabel: 'Yes',
            answeredByUserId: 'u-me',
            answeredByName: 'Me',
            provenance: 'direct',
            outcome: 'override',
            surface: 'decisions_page',
            responseMessageId: 'r-o',
            at: '2026-11-12T15:57:00Z',
          },
        }),
        responseMessageId: 'r-o',
      })
    );
    root(elOverride).querySelector<HTMLElement>('[data-action="confirm-change"]')!.click();
    await settle(elOverride);
    expect(JSON.parse(apiFetch.mock.calls[2]![1]?.body as string)).toMatchObject({
      choice_id: 'no',
      surface: 'decisions_page',
    });
  });
});

describe('single Other free-form option (ptone/scion#8152)', () => {
  function viewWithOther(over: Partial<DecisionView> = {}): DecisionView {
    return view({
      key: 'region',
      ref: 'region',
      question: 'Which `region` for the canary?',
      defaultChoiceId: 'us-central1',
      choices: [
        { id: 'us-central1', label: 'us-central1' },
        { id: 'europe-west1', label: 'europe-west1' },
      ],
      other: {
        label: 'Another region',
        placeholder: 'e.g. europe-west4',
      },
      ...over,
    });
  }

  function typeIntoOther(el: ScionChatDecisions, val: string): HTMLElement {
    const input = root(el).querySelector<HTMLElement & { value: string }>('.editor sl-input')!;
    input.value = val;
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    return input;
  }

  it('renders Other last with pencil and ellipsis, opens the inline editor without posting, and moves focus', async () => {
    const focusMoves: Event[] = [];
    const onMove = (e: Event): void => {
      focusMoves.push(e);
    };
    window.addEventListener('scion-focus-moved', onMove);
    try {
      const el = await mount([viewWithOther()]);
      await settle(el);

      const allButtons = Array.from(root(el).querySelectorAll('.choices [data-choice]'));
      expect(allButtons.map((b) => b.getAttribute('data-choice'))).toEqual([
        'us-central1',
        'europe-west1',
        '$other',
      ]);
      const otherBtn = button(el, '$other');
      expect(otherBtn.classList.contains('other-btn')).toBe(true);
      expect(otherBtn.querySelector('sl-icon')?.getAttribute('name')).toBe('pencil');
      expect(otherBtn.textContent?.trim()).toBe('Another region…');
      expect(root(el).querySelector('.editor')).toBeNull();

      otherBtn.click();
      await settle(el);
      expect(apiFetch).not.toHaveBeenCalled();

      const editor = root(el).querySelector('.editor');
      expect(editor).not.toBeNull();
      expect(editor?.querySelector('.lab')?.textContent).toBe('Another region');
      const input = editor?.querySelector('sl-input');
      expect(input?.hasAttribute('maxlength')).toBe(false);
      expect(input?.getAttribute('placeholder')).toBe('e.g. europe-west4');
      expect(input?.getAttribute('label')).toBe('Which region for the canary?');
      expect(focusMoves.length).toBeGreaterThanOrEqual(1);

      // Send starts disabled while empty or whitespace-only.
      const sendBtn = editor!.querySelector<HTMLElement>('[data-action="send-other"]')!;
      expect(sendBtn.hasAttribute('disabled')).toBe(true);
      typeIntoOther(el, '   ');
      await el.updateComplete;
      expect(sendBtn.hasAttribute('disabled')).toBe(true);
    } finally {
      window.removeEventListener('scion-focus-moved', onMove);
    }
  });

  it('counts trimmed runes (including astral emoji), warns from 180, and disables Send above 200', async () => {
    const el = await mount([viewWithOther({ other: { label: 'Other' } })]);
    button(el, '$other').click();
    await settle(el);

    const input = root(el).querySelector('.editor sl-input')!;
    const sendBtn = root(el).querySelector<HTMLElement>('[data-action="send-other"]')!;
    expect(input.getAttribute('placeholder')).toBe('Type your answer');
    expect(input.hasAttribute('maxlength')).toBe(false);

    // Surrounding whitespace is excluded from the counter (158 trimmed runes < 160).
    typeIntoOther(el, `   ${'a'.repeat(158)}   `);
    await el.updateComplete;
    expect(root(el).querySelector('.editor .cnt')).toBeNull();

    // Astral emoji use 2 UTF-16 code units per rune: 160 emoji = 320 UTF-16 units, 160 runes.
    typeIntoOther(el, '🚀'.repeat(160));
    await el.updateComplete;
    const cnt160 = root(el).querySelector('.editor .cnt');
    expect(cnt160?.textContent).toBe('160 / 200');
    expect(cnt160?.classList.contains('warn')).toBe(false);
    expect(cnt160?.classList.contains('over')).toBe(false);
    expect(cnt160?.hasAttribute('aria-live')).toBe(false);
    expect(sendBtn.hasAttribute('disabled')).toBe(false);

    typeIntoOther(el, '🚀'.repeat(180));
    await el.updateComplete;
    const cnt180 = root(el).querySelector('.editor .cnt');
    expect(cnt180?.textContent).toBe('180 / 200');
    expect(cnt180?.classList.contains('warn')).toBe(true);
    expect(cnt180?.getAttribute('aria-live')).toBe('polite');
    expect(sendBtn.hasAttribute('disabled')).toBe(false);

    typeIntoOther(el, `  ${'🚀'.repeat(200)}  `);
    await el.updateComplete;
    expect(root(el).querySelector('.editor .cnt')?.textContent).toBe('200 / 200');
    expect(sendBtn.hasAttribute('disabled')).toBe(false);

    typeIntoOther(el, '🚀'.repeat(201));
    await el.updateComplete;
    const cnt201 = root(el).querySelector('.editor .cnt');
    expect(cnt201?.textContent).toBe('201 / 200');
    expect(cnt201?.classList.contains('over')).toBe(true);
    expect(cnt201?.getAttribute('aria-live')).toBe('polite');
    expect(sendBtn.hasAttribute('disabled')).toBe(true);
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('sends trimmed text on Enter, renders quoted literal plain text when answered, and ignores card Enter while open', async () => {
    const el = await mount([viewWithOther()]);
    const events: DecisionAnsweredDetail[] = [];
    el.addEventListener('decision-answered', (e) =>
      events.push((e as CustomEvent<DecisionAnsweredDetail>).detail)
    );

    button(el, '$other').click();
    await settle(el);

    // Card-level Enter does not pick defaultChoiceId while the Other editor is open.
    card(el).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    expect(apiFetch).not.toHaveBeenCalled();

    const rawText = '  europe-west4 **bold** <script>window.__pwned=1</script> @bot  ';
    const trimmed = rawText.trim();
    const decidedOther = viewWithOther({
      status: 'decided',
      decision: {
        choiceId: '$other',
        label: 'Another region',
        otherText: trimmed,
        answeredByUserId: 'u-me',
        answeredByName: 'Me',
        provenance: 'direct',
        surface: 'native',
        responseMessageId: 'resp-other',
        at: '2026-11-12T15:44:00Z',
      },
    });
    apiFetch.mockResolvedValueOnce(
      res(200, { decision: decidedOther, responseMessageId: 'resp-other' })
    );

    const input = typeIntoOther(el, rawText);
    await el.updateComplete;
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toMatchObject({
      choice_id: '$other',
      other_text: trimmed,
    });
    expect(events).toHaveLength(1);
    expect(root(el).querySelector('.editor')).toBeNull();

    // Answered state: Other button filled without ellipsis, quoted text plain (no HTML/Markdown).
    const chosenBtn = button(el, '$other');
    expect(chosenBtn.getAttribute('variant')).toBe('primary');
    expect(chosenBtn.textContent?.trim()).toBe('Another region');
    const otext = root(el).querySelector('.otext');
    expect(otext?.textContent).toBe(`“${trimmed}”`);
    expect(otext?.children.length).toBe(0);
    expect((window as unknown as { __pwned?: number }).__pwned).toBeUndefined();
    expect(foot(el)).toContain('Answered by you');
  });

  it('cancels on Escape or Cancel, restores focus to Other, and drops the draft when a fixed choice is clicked or the row changes', async () => {
    const el = await mount([viewWithOther()]);
    button(el, '$other').click();
    await settle(el);

    const input = typeIntoOther(el, 'draft-1');
    await el.updateComplete;

    let focusMoved = false;
    window.addEventListener(
      'scion-focus-moved',
      () => {
        focusMoved = true;
      },
      { once: true }
    );
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await settle(el);
    expect(root(el).querySelector('.editor')).toBeNull();
    expect(focusMoved).toBe(true);

    // Re-opening starts empty; clicking a fixed choice posts that choice and discards the draft.
    button(el, '$other').click();
    await settle(el);
    expect(root(el).querySelector<HTMLElement & { value: string }>('.editor sl-input')!.value).toBe(
      ''
    );
    typeIntoOther(el, 'draft-2');
    await el.updateComplete;

    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: viewWithOther({
          status: 'decided',
          decision: {
            choiceId: 'europe-west1',
            label: 'europe-west1',
            answeredByUserId: 'u-me',
            answeredByName: 'Me',
            provenance: 'direct',
            surface: 'native',
            responseMessageId: 'resp-fixed',
            at: '2026-11-12T15:45:00Z',
          },
        }),
        responseMessageId: 'resp-fixed',
      })
    );
    button(el, 'europe-west1').click();
    await settle(el);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toEqual({
      choice_id: 'europe-west1',
      idempotency_key: expect.any(String),
    });
    expect(root(el).querySelector('.editor')).toBeNull();

    // External update to replaced/withdrawn/dismissed/decided drops open editor & draft.
    const el2 = await mount([viewWithOther()]);
    button(el2, '$other').click();
    await settle(el2);
    typeIntoOther(el2, 'draft-3');
    el2.decisions = [viewWithOther({ status: 'withdrawn' })];
    await settle(el2);
    expect(root(el2).querySelector('.editor')).toBeNull();
    expect(button(el2, '$other').hasAttribute('disabled')).toBe(true);
    // Reopening on an open row proves the draft itself was cleared, not just hidden.
    el2.decisions = [viewWithOther({ status: 'pending' })];
    await settle(el2);
    button(el2, '$other').click();
    await settle(el2);
    expect(
      root(el2).querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe('');

    const el3 = await mount([viewWithOther()]);
    button(el3, '$other').click();
    await settle(el3);
    typeIntoOther(el3, 'draft-4');
    el3.decisions = [viewWithOther({ status: 'dismissed' })];
    await settle(el3);
    expect(root(el3).querySelector('.editor')).toBeNull();
    expect(button(el3, '$other').hasAttribute('disabled')).toBe(true);
    el3.decisions = [viewWithOther({ status: 'pending' })];
    await settle(el3);
    button(el3, '$other').click();
    await settle(el3);
    expect(
      root(el3).querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe('');
  });

  it('renders stacked layout (O4) with 1 fixed choice and Other inline description + inset editor', async () => {
    const el = await mount([
      view({
        key: 'proceed',
        ref: 'proceed',
        question: 'Tag `v0.9` now?',
        defaultChoiceId: '1',
        choices: [{ id: '1', label: 'Yes, tag now', description: 'Tags and drafts notes' }],
        other: {
          label: 'Something else',
          description: 'Tell me `what` to do instead',
        },
      }),
    ]);
    await settle(el);

    expect(root(el).querySelector('.choices')?.classList.contains('stack')).toBe(true);
    const otherRow = button(el, '$other');
    expect(otherRow.classList.contains('other-opt')).toBe(true);
    expect(otherRow.querySelector('.desc code')?.textContent).toBe('what');

    otherRow.click();
    await settle(el);
    const sel = root(el).querySelector('.opt.sel');
    expect(sel).not.toBeNull();
    expect(sel?.querySelector('.editor.inset')).not.toBeNull();
    expect(sel?.querySelector('.editor.inset .lab')).toBeNull();
  });

  it('keeps the draft open on 400 validation_error and closes to the winner on 409 already_answered', async () => {
    const el = await mount([viewWithOther()]);
    button(el, '$other').click();
    await settle(el);

    const input = typeIntoOther(el, 'keep-this-draft');
    await el.updateComplete;

    // 400 validation_error: danger toast, editor stays open with draft preserved.
    apiFetch.mockResolvedValueOnce(
      res(400, {
        error: {
          code: 'validation_error',
          message: 'other_text cannot contain control characters',
        },
      })
    );
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(el);
    expect(showToast).toHaveBeenCalledWith(
      'other_text cannot contain control characters',
      'danger'
    );
    expect(root(el).querySelector('.editor')).not.toBeNull();
    expect(root(el).querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value).toBe(
      'keep-this-draft'
    );

    // 409 already_answered while editor is open: warning toast, editor closes, winner applied.
    showToast.mockClear();
    const winner = viewWithOther({
      status: 'decided',
      decision: {
        choiceId: 'europe-west1',
        label: 'europe-west1',
        answeredByUserId: 'u-bob',
        answeredByName: 'Bob',
        provenance: 'direct',
        surface: 'native',
        responseMessageId: 'resp-bob',
        at: '2026-11-12T15:50:00Z',
      },
    });
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'already_answered',
          message: 'already answered',
          details: { decision: winner },
        },
      })
    );
    root(el).querySelector<HTMLElement>('[data-action="send-other"]')!.click();
    await settle(el);
    expect(showToast).toHaveBeenCalledWith('Already answered by Bob.', 'warning');
    expect(root(el).querySelector('.editor')).toBeNull();
    expect(button(el, 'europe-west1').getAttribute('data-look')).toBe('filled');
    expect(foot(el)).toMatch(/^Answered by Bob · /);
  });

  it('supports interpreted Other confirm bar, text edit override, fixed override, and non-owner read-only (O9)', async () => {
    const interpretedOther = viewWithOther({
      status: 'decided',
      decision: {
        choiceId: '$other',
        label: 'Another region',
        otherText: 'europe-west4',
        answeredByUserId: 'u-me',
        answeredByName: 'Alice',
        provenance: 'agent_interpreted',
        outcome: 'answer',
        sourceMessageId: 'src-1',
        surface: 'slack',
        responseMessageId: 'resp-interp-1',
        at: '2026-11-20T03:00:00Z',
      },
    });

    const el = await mount([interpretedOther]);
    const otherBtn = button(el, '$other');
    expect(otherBtn.getAttribute('variant')).toBe('primary');
    expect(otherBtn.hasAttribute('outline')).toBe(true);
    const input = root(el).querySelector<HTMLElement & { value: string }>('.editor sl-input')!;
    expect(input).not.toBeNull();
    expect(input.value).toBe('europe-west4');
    expect(
      root(el).querySelector('[data-action="confirm"]')?.textContent?.replace(/\s+/g, ' ').trim()
    ).toBe('Confirm “Another region”');

    // Editing the text switches from Confirm to Change answer bar.
    typeIntoOther(el, 'europe-west4 after freeze');
    await settle(el);
    const bar = root(el).querySelector('.confirmbar');
    expect(bar).not.toBeNull();
    expect(bar?.textContent).toContain(
      'Change your answer from Another region “europe-west4” to Another region “europe-west4 after freeze”?'
    );

    // Cancel reverts draft back to recorded text and restores Confirm.
    root(el).querySelector<HTMLElement>('[data-action="cancel-change"]')!.click();
    await settle(el);
    expect(input.value).toBe('europe-west4');
    expect(root(el).querySelector('.confirmbar')).toBeNull();
    expect(root(el).querySelector('[data-action="confirm"]')).not.toBeNull();

    // Clicking a fixed choice stages override from Other to fixed.
    button(el, 'europe-west1').click();
    await settle(el);
    expect(root(el).querySelector('.confirmbar')?.textContent).toContain(
      'Change your answer from Another region “europe-west4” to europe-west1?'
    );
    expect(root(el).querySelector('.editor')).toBeNull();
    expect(root(el).querySelector('.otext')?.textContent).toBe('“europe-west4”');

    // Clicking Other returns to editor; edit and submit override.
    button(el, '$other').click();
    await settle(el);
    typeIntoOther(el, 'asia-east1');
    await settle(el);
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: viewWithOther({
          status: 'decided',
          decision: {
            choiceId: '$other',
            label: 'Another region',
            otherText: 'asia-east1',
            previousChoiceLabel: 'Another region',
            previousOtherText: 'europe-west4',
            answeredByUserId: 'u-me',
            answeredByName: 'Alice',
            provenance: 'direct',
            outcome: 'override',
            surface: 'native',
            responseMessageId: 'resp-over-1',
            at: '2026-11-20T03:05:00Z',
          },
        }),
        responseMessageId: 'resp-over-1',
      })
    );
    root(el).querySelector<HTMLElement>('[data-action="confirm-change"]')!.click();
    await settle(el);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toEqual({
      choice_id: '$other',
      other_text: 'asia-east1',
      idempotency_key: expect.any(String),
    });
    expect(foot(el)).toContain('changed from the interpreted answer Another region “europe-west4”');

    // Non-owner sees disabled robot button and static .otext, no editor.
    const elOtherUser = await mount([interpretedOther]);
    elOtherUser.currentUserId = 'u-other';
    await settle(elOtherUser);
    expect(root(elOtherUser).querySelector('.editor')).toBeNull();
    expect(root(elOtherUser).querySelector('.otext')?.textContent).toBe('“europe-west4”');
    expect(button(elOtherUser, '$other').hasAttribute('disabled')).toBe(true);

    // Clicking Confirm on an unchanged interpreted Other posts choice_id=$other and recorded other_text.
    const elConfirm = await mount([interpretedOther]);
    apiFetch.mockClear();
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: viewWithOther({
          status: 'decided',
          decision: {
            choiceId: '$other',
            label: 'Another region',
            otherText: 'europe-west4',
            answeredByUserId: 'u-me',
            answeredByName: 'Alice',
            provenance: 'direct',
            outcome: 'confirm',
            surface: 'native',
            responseMessageId: 'resp-conf-1',
            at: '2026-11-20T03:04:00Z',
          },
        }),
        responseMessageId: 'resp-conf-1',
      })
    );
    root(elConfirm).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(elConfirm);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toEqual({
      choice_id: '$other',
      other_text: 'europe-west4',
      idempotency_key: expect.any(String),
    });

    // Leaving actionable interpreted-Other state resets the seeded draft so a subsequent
    // pending row opens with an empty editor (kills willUpdate interpretedOtherSeedKey mutant).
    const elSeedReset = await mount([interpretedOther]);
    typeIntoOther(elSeedReset, 'stale-interpreted-draft');
    await settle(elSeedReset);
    elSeedReset.decisions = [
      viewWithOther({ rowId: 'row-pending-after-interp', status: 'pending' }),
    ];
    await settle(elSeedReset);
    button(elSeedReset, '$other').click();
    await settle(elSeedReset);
    expect(
      root(elSeedReset).querySelector<HTMLElement & { value: string }>('.editor sl-input')!.value
    ).toBe('');
  });

  it('allows changing an interpreted fixed choice to Other from the single card', async () => {
    const interpretedFixed = viewWithOther({
      status: 'decided',
      decision: {
        choiceId: 'us-central1',
        label: 'us-central1',
        answeredByUserId: 'u-me',
        answeredByName: 'Alice',
        provenance: 'agent_interpreted',
        outcome: 'answer',
        sourceMessageId: 'src-2',
        surface: 'slack',
        responseMessageId: 'resp-interp-2',
        at: '2026-11-20T03:00:00Z',
      },
    });

    const el = await mount([interpretedFixed]);
    const otherBtn = button(el, '$other');
    expect(otherBtn.hasAttribute('disabled')).toBe(false);
    otherBtn.click();
    await settle(el);

    expect(root(el).querySelector('.editor')).not.toBeNull();
    const changeBtn = root(el).querySelector<HTMLElement>('[data-action="confirm-change"]')!;
    expect(changeBtn.hasAttribute('disabled')).toBe(true);

    // Typing a draft and then clicking a fixed choice drops the Other draft so re-opening
    // Other starts empty (kills onSingleChoiceClick interpreted-fixed draft-reset mutant).
    typeIntoOther(el, 'stale-fixed-draft');
    await settle(el);
    button(el, 'europe-west1').click();
    await settle(el);
    expect(root(el).querySelector('.editor')).toBeNull();
    button(el, '$other').click();
    await settle(el);
    expect(root(el).querySelector<HTMLElement & { value: string }>('.editor sl-input')!.value).toBe(
      ''
    );

    typeIntoOther(el, 'me-central2');
    await settle(el);
    expect(changeBtn.hasAttribute('disabled')).toBe(false);
    expect(root(el).querySelector('.confirmbar')?.textContent).toContain(
      'Change your answer from us-central1 to Another region “me-central2”?'
    );

    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: viewWithOther({
          status: 'decided',
          decision: {
            choiceId: '$other',
            label: 'Another region',
            otherText: 'me-central2',
            previousChoiceLabel: 'us-central1',
            answeredByUserId: 'u-me',
            answeredByName: 'Alice',
            provenance: 'direct',
            outcome: 'override',
            surface: 'native',
            responseMessageId: 'resp-over-2',
            at: '2026-11-20T03:06:00Z',
          },
        }),
        responseMessageId: 'resp-over-2',
      })
    );
    changeBtn.click();
    await settle(el);
    expect(JSON.parse(apiFetch.mock.calls[0]![1]?.body as string)).toEqual({
      choice_id: '$other',
      other_text: 'me-central2',
      idempotency_key: expect.any(String),
    });
    expect(root(el).querySelector('.otext')?.textContent).toBe('“me-central2”');
  });
});

describe('set card Other free-form answers (ptone/scion#8153, O5–O7)', () => {
  function setWithOther(): DecisionView[] {
    return [
      view({
        rowId: 'r1',
        key: 'region',
        ref: 'region',
        question: 'Which region for the canary?',
        defaultChoiceId: 'us-central1',
        choices: [
          { id: 'us-central1', label: 'us-central1' },
          { id: 'europe-west1', label: 'europe-west1' },
        ],
        other: { label: 'Another region', placeholder: 'e.g. europe-west4' },
      }),
      view({
        rowId: 'r2',
        key: 'notify',
        ref: 'notify',
        question: 'Notify the release channel?',
        choices: [
          { id: 'yes', label: 'Yes' },
          { id: 'no', label: 'No' },
        ],
      }),
      view({
        rowId: 'r3',
        key: 'proceed',
        ref: 'proceed',
        question: 'Tag `v0.9` now?',
        choices: [{ id: 'yes', label: 'Yes' }],
        other: { label: 'Something else' },
      }),
    ];
  }

  function rowEl(el: ScionChatDecisions, rowId: string): HTMLElement {
    const row = root(el).querySelector<HTMLElement>(`.row[data-row="${rowId}"]`);
    if (!row) throw new Error(`no row ${rowId}`);
    return row;
  }

  function rowChoice(el: ScionChatDecisions, rowId: string, choiceId: string): HTMLElement {
    const btn = rowEl(el, rowId).querySelector<HTMLElement>(`[data-choice="${choiceId}"]`);
    if (!btn) throw new Error(`no choice ${choiceId} in row ${rowId}`);
    return btn;
  }

  function typeIntoSetOther(el: ScionChatDecisions, rowId: string, value: string): HTMLElement {
    const input = rowEl(el, rowId).querySelector<HTMLElement & { value: string }>(
      '.editor sl-input'
    );
    if (!input) throw new Error(`no set other sl-input in row ${rowId}`);
    input.value = value;
    input.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    return input;
  }

  function submitBtn(el: ScionChatDecisions): HTMLElement {
    const btn = root(el).querySelector<HTMLElement>('.card-foot sl-button.submit');
    if (!btn) throw new Error('no submit button');
    return btn;
  }

  function submitHint(el: ScionChatDecisions): string {
    return root(el).querySelector('.card-foot sl-tooltip')?.getAttribute('content') ?? '';
  }

  it('O5–O7: per-row Other editor without Send/Cancel, remaining gating, draft preservation across choice switch, submit and literal display', async () => {
    const el = await mount(setWithOther());

    // Row r2 has no Other button; r1 and r3 do.
    expect(rowEl(el, 'r1').querySelector('[data-choice="$other"]')).not.toBeNull();
    expect(rowEl(el, 'r2').querySelector('[data-choice="$other"]')).toBeNull();
    expect(rowEl(el, 'r3').querySelector('[data-choice="$other"]')).not.toBeNull();

    // Pick fixed answers on r2 and r3, and Other on r1.
    rowChoice(el, 'r2', 'yes').click();
    rowChoice(el, 'r3', 'yes').click();
    rowChoice(el, 'r1', '$other').click();
    await settle(el);

    // Editor opens on r1 with no per-row Send/Cancel buttons.
    const r1Editor = rowEl(el, 'r1').querySelector('.editor');
    expect(r1Editor).not.toBeNull();
    expect(r1Editor?.querySelector('[data-action="send-other"]')).toBeNull();
    expect(r1Editor?.querySelector('[data-action="cancel-other"]')).toBeNull();
    expect(r1Editor?.querySelector('.set-other-help')?.textContent?.trim()).toBe(
      'Type your answer to include it in the submit.'
    );
    expect(rowChoice(el, 'r1', '$other').getAttribute('aria-pressed')).toBe('true');

    // Empty Other counts as 1 remaining, Submit disabled, hint names region.
    expect(root(el).querySelector('.counter')?.textContent?.trim()).toBe('1 remaining');
    expect(submitBtn(el).hasAttribute('disabled')).toBe(true);
    expect(submitHint(el)).toBe('Choose or type an answer for region first');
    const srHintId = submitBtn(el).getAttribute('aria-describedby');
    expect(srHintId).toBeTruthy();
    expect(root(el).querySelector(`#${srHintId}`)?.textContent?.trim()).toBe(
      'Choose or type an answer for region first'
    );

    // Whitespace-only still counts as remaining.
    typeIntoSetOther(el, 'r1', '   ');
    await el.updateComplete;
    expect(submitBtn(el).hasAttribute('disabled')).toBe(true);
    expect(root(el).querySelector('.counter')?.textContent?.trim()).toBe('1 remaining');

    // Typing text makes 0 remaining and enables Submit.
    const literal = 'eu-"west4" *bold* <b>hi</b> @release-bot';
    typeIntoSetOther(el, 'r1', `  ${literal}  `);
    await el.updateComplete;
    expect(root(el).querySelector('.counter')?.textContent?.trim()).toBe('0 remaining');
    expect(submitBtn(el).hasAttribute('disabled')).toBe(false);
    expect(rowEl(el, 'r1').querySelector('.set-other-help')).toBeNull();

    // Switching r1 to a fixed choice hides the editor but keeps the draft in memory.
    rowChoice(el, 'r1', 'europe-west1').click();
    await settle(el);
    expect(rowEl(el, 'r1').querySelector('.editor')).toBeNull();
    expect(rowChoice(el, 'r1', '$other').getAttribute('aria-pressed')).toBe('false');

    // Switching back to Other restores the draft.
    rowChoice(el, 'r1', '$other').click();
    await settle(el);
    expect(
      rowEl(el, 'r1').querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe(`  ${literal}  `);

    // Also test counter at 160, 180, and >200 runes (astral emoji = 1 rune) on r3.
    rowChoice(el, 'r3', '$other').click();
    await settle(el);
    typeIntoSetOther(el, 'r3', '🚀'.repeat(160));
    await el.updateComplete;
    expect(rowEl(el, 'r3').querySelector('.cnt')?.textContent?.trim()).toBe('160 / 200');
    expect(submitBtn(el).hasAttribute('disabled')).toBe(false);

    typeIntoSetOther(el, 'r3', '🚀'.repeat(201));
    await el.updateComplete;
    expect(rowEl(el, 'r3').querySelector('.cnt.over')?.textContent?.trim()).toBe('201 / 200');
    expect(submitBtn(el).hasAttribute('disabled')).toBe(true);
    expect(submitHint(el)).toBe('Shorten the answer for proceed');
    const overHintId = submitBtn(el).getAttribute('aria-describedby');
    expect(overHintId).toBeTruthy();
    expect(root(el).querySelector(`#${overHintId}`)?.textContent?.trim()).toBe(
      'Shorten the answer for proceed'
    );

    typeIntoSetOther(el, 'r3', 'Wait until Monday');
    await el.updateComplete;
    expect(submitBtn(el).hasAttribute('disabled')).toBe(false);

    // Submit posts trimmed other_text only on $other rows.
    const decided = setWithOther().map((d, idx) => ({
      ...d,
      status: 'decided',
      decision:
        idx === 0
          ? {
              choiceId: '$other',
              label: 'Another region',
              otherText: literal,
              answeredByUserId: 'u-alice',
              answeredByName: 'Alice',
              provenance: 'direct',
              surface: 'native',
              responseMessageId: 'resp-set-1',
              batchId: 'batch-1',
              at: '2026-11-20T01:00:00Z',
            }
          : idx === 1
            ? {
                choiceId: 'yes',
                label: 'Yes',
                answeredByUserId: 'u-alice',
                answeredByName: 'Alice',
                provenance: 'direct',
                surface: 'native',
                responseMessageId: 'resp-set-1',
                batchId: 'batch-1',
                at: '2026-11-20T01:00:00Z',
              }
            : {
                choiceId: '$other',
                label: 'Something else',
                otherText: 'Wait until Monday',
                answeredByUserId: 'u-alice',
                answeredByName: 'Alice',
                provenance: 'direct',
                surface: 'native',
                responseMessageId: 'resp-set-1',
                batchId: 'batch-1',
                at: '2026-11-20T01:00:00Z',
              },
    }));
    apiFetch.mockResolvedValueOnce(
      res(200, { decisions: decided, responseMessageId: 'resp-set-1', batchId: 'batch-1' })
    );
    submitBtn(el).click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const [url, init] = apiFetch.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/decision-prompts/m1/answers');
    expect(JSON.parse(init.body as string)).toMatchObject({
      answers: [
        { decision_row_id: 'r1', choice_id: '$other', other_text: literal },
        { decision_row_id: 'r2', choice_id: 'yes' },
        { decision_row_id: 'r3', choice_id: '$other', other_text: 'Wait until Monday' },
      ],
    });

    // O7: chosen Other button has no ellipsis, .otext renders literal text without HTML parsing, drafts cleared.
    expect(rowChoice(el, 'r1', '$other').textContent?.trim()).toBe('Another region');
    const otext = rowEl(el, 'r1').querySelector('.otext');
    expect(otext?.textContent).toBe(`“${literal}”`);
    expect(otext?.children.length).toBe(0);
    expect((el as unknown as { setOtherDrafts: Map<string, string> }).setOtherDrafts.size).toBe(0);
  });

  it('preselectRecommendedChoices never selects Other', async () => {
    const { setPreselectRecommendedChoices } =
      await import('../../../client/decision-preferences.js');
    setPreselectRecommendedChoices(true);
    try {
      const ds = setWithOther();
      // Even if a malformed payload carried defaultChoiceId: '$other', never pick Other.
      ds[2] = { ...ds[2]!, defaultChoiceId: '$other' };
      const el = await mount(ds);

      expect(rowChoice(el, 'r1', 'us-central1').getAttribute('aria-pressed')).toBe('true');
      expect(rowChoice(el, 'r1', '$other').getAttribute('aria-pressed')).toBe('false');
      expect(rowChoice(el, 'r3', '$other').getAttribute('aria-pressed')).toBe('false');
      expect(rowEl(el, 'r3').querySelector('.editor')).toBeNull();
    } finally {
      setPreselectRecommendedChoices(false);
    }
  });

  it('409 answer_set_changed keeps drafts of still-open rows and clears drafts of closed rows (not just hides)', async () => {
    const el = await mount(setWithOther());

    // Type drafts on both r1 and r3, and pick fixed choice on r2.
    rowChoice(el, 'r1', '$other').click();
    rowChoice(el, 'r2', 'yes').click();
    rowChoice(el, 'r3', '$other').click();
    await settle(el);
    typeIntoSetOther(el, 'r1', 'draft-for-r1');
    typeIntoSetOther(el, 'r3', 'draft-for-r3');
    await el.updateComplete;

    // 409 answer_set_changed: r3 was replaced (no longer open), r1 and r2 are still open.
    const fresh = setWithOther();
    fresh[2] = {
      ...fresh[2]!,
      status: 'replaced',
      replacedBy: { rowId: 'r3-v2', messageId: 'm2', version: 2, at: '2026-11-20T01:05:00Z' },
    };
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'answer_set_changed',
          message: 'the decisions to answer changed',
          details: { decisions: fresh, reasons: { r3: 'replaced' } },
        },
      })
    );

    submitBtn(el).click();
    await settle(el);

    // Real assertion on internal draft map: r1 kept, r3 deleted (cleared, not just hidden).
    const drafts = (el as unknown as { setOtherDrafts: Map<string, string> }).setOtherDrafts;
    expect(drafts.get('r1')).toBe('draft-for-r1');
    expect(drafts.has('r3')).toBe(false);
    expect(
      rowEl(el, 'r1').querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe('draft-for-r1');
    expect(rowEl(el, 'r3').querySelector('.editor')).toBeNull();

    // Also verify SSE/prop update withdrawing r1 clears r1's draft too.
    el.decisions = fresh.map((d) =>
      d.rowId === 'r1'
        ? { ...d, status: 'withdrawn', withdrawn: { at: '2026-11-20T01:06:00Z', byName: 'bot' } }
        : d
    );
    await settle(el);
    expect(
      (el as unknown as { setOtherDrafts: Map<string, string> }).setOtherDrafts.has('r1')
    ).toBe(false);
  });

  it('renders stacked layout with Other description and inset editor on a set row', async () => {
    const ds = setWithOther();
    ds[0] = {
      ...ds[0]!,
      other: {
        label: 'Another region',
        description: 'Any `GCP` region code',
        placeholder: 'e.g. europe-west4',
      },
    };
    const el = await mount(ds);
    await settle(el);

    expect(rowEl(el, 'r1').querySelector('.choices')?.classList.contains('stack')).toBe(true);
    const otherOpt = rowChoice(el, 'r1', '$other');
    expect(otherOpt.classList.contains('other-opt')).toBe(true);
    expect(otherOpt.querySelector('.desc code')?.textContent).toBe('GCP');

    otherOpt.click();
    await settle(el);
    expect(rowEl(el, 'r1').querySelector('.opt.sel .editor.inset sl-input')).not.toBeNull();
    expect(rowEl(el, 'r1').querySelector('[data-action="send-other"]')).toBeNull();
  });

  it('prefills interpreted Other row selection and draft on a set card and submits confirm/override', async () => {
    const base = setWithOther();
    const ds: DecisionView[] = [
      {
        ...base[0]!,
        status: 'decided',
        decision: {
          choiceId: '$other',
          label: 'Another region',
          otherText: 'europe-west4',
          answeredByUserId: 'u-me',
          answeredByName: 'Alice',
          provenance: 'agent_interpreted',
          outcome: 'answer',
          sourceMessageId: 'src-set-1',
          surface: 'slack',
          responseMessageId: 'resp-set-interp-1',
          at: '2026-11-20T03:00:00Z',
        },
      },
      {
        ...base[2]!,
        rowId: 'r2',
        key: 'window',
        status: 'decided',
        decision: {
          choiceId: '$other',
          label: 'Other',
          otherText: 'after 6 PM',
          answeredByUserId: 'u-me',
          answeredByName: 'Alice',
          provenance: 'agent_interpreted',
          outcome: 'answer',
          sourceMessageId: 'src-set-1',
          surface: 'slack',
          responseMessageId: 'resp-set-interp-1',
          at: '2026-11-20T03:00:00Z',
        },
      },
    ];

    const el = await mount(ds);
    await settle(el);

    // Both rows pre-select $other (selectionOf) and pre-fill their inline editors (setRowOtherDraft).
    expect(rowChoice(el, 'r1', '$other').getAttribute('aria-pressed')).toBe('true');
    expect(rowChoice(el, 'r2', '$other').getAttribute('aria-pressed')).toBe('true');
    expect(
      rowEl(el, 'r1').querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe('europe-west4');
    expect(
      rowEl(el, 'r2').querySelector<HTMLElement & { value: string }>('.editor sl-input')?.value
    ).toBe('after 6 PM');
    expect(submitBtn(el).hasAttribute('disabled')).toBe(false);

    // Edit r2 while keeping r1 unchanged, then submit the set.
    typeIntoSetOther(el, 'r2', 'after 8 PM');
    await settle(el);

    apiFetch.mockResolvedValueOnce(
      res(200, {
        decisions: ds.map((d) => ({
          ...d,
          decision: {
            ...d.decision!,
            otherText: d.rowId === 'r2' ? 'after 8 PM' : 'europe-west4',
            provenance: 'direct',
            outcome: d.rowId === 'r2' ? 'override' : 'confirm',
          },
        })),
        responseMessageId: 'resp-set-sub-1',
      })
    );

    submitBtn(el).click();
    await settle(el);

    const posted = JSON.parse(apiFetch.mock.calls[0]![1]?.body as string) as {
      answers: Array<{ decision_row_id: string; choice_id: string; other_text?: string }>;
      idempotency_key: string;
    };
    expect(posted.answers).toEqual([
      { decision_row_id: 'r1', choice_id: '$other', other_text: 'europe-west4' },
      { decision_row_id: 'r2', choice_id: '$other', other_text: 'after 8 PM' },
    ]);
    expect(posted.idempotency_key).toEqual(expect.any(String));
  });
});

describe('single-choice confirmation decisions (ptone/scion#8786)', () => {
  function singleChoiceView(over: Partial<DecisionView> = {}): DecisionView {
    const { defaultChoiceId: _unused, ...base } = view({
      key: 'confirm-deploy',
      ref: 'confirm-deploy',
      question: 'Approve production deploy?',
      choices: [{ id: 'approve', label: 'Approved' }],
    });
    return { ...base, ...over };
  }

  it('renders a pending single-choice decision as one filled primary button and submits on click', async () => {
    const d = singleChoiceView();
    const el = await mount([d]);
    await settle(el);

    const buttons = root(el).querySelectorAll('[data-choice]');
    expect(buttons.length).toBe(1);
    const btn = button(el, 'approve');
    expect(btn.getAttribute('data-look')).toBe('filled');
    expect(btn.hasAttribute('disabled')).toBe(false);
    expect(btn.textContent?.trim()).toBe('Approved');
    expect(foot(el)).toBe('Awaiting your answer');

    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: singleChoiceView({
          status: 'decided',
          decision: {
            choiceId: 'approve',
            label: 'Approved',
            answeredByUserId: 'u-me',
            answeredByName: 'Alice',
            provenance: 'direct',
            surface: 'web',
            responseMessageId: 'resp-confirm-1',
            at: '2026-11-21T19:00:00Z',
          },
        }),
        responseMessageId: 'resp-confirm-1',
      })
    );

    btn.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    expect(button(el, 'approve').getAttribute('data-look')).toBe('filled');
    expect(button(el, 'approve').hasAttribute('data-readonly')).toBe(true);
    expect(foot(el)).toContain('Answered by you');
  });

  it('keeps the button filled primary with default set and shows the concise Enter hint', async () => {
    const el = await mount([singleChoiceView({ defaultChoiceId: 'approve' })]);
    await settle(el);

    const btn = button(el, 'approve');
    expect(btn.getAttribute('data-look')).toBe('filled');
    const hintId = card(el).getAttribute('aria-describedby');
    expect(hintId).toBeTruthy();
    expect(root(el).getElementById(hintId!)?.textContent?.trim()).toBe('Press Enter to confirm.');
  });

  it('renders a pending single-choice option with description as outlined row rather than chosen', async () => {
    const el = await mount([
      singleChoiceView({
        choices: [{ id: 'approve', label: 'Approved', description: 'Deploy build abc1234' }],
      }),
    ]);
    await settle(el);

    const opt = button(el, 'approve');
    expect(opt.classList.contains('opt')).toBe(true);
    expect(opt.classList.contains('recd')).toBe(true);
    expect(opt.classList.contains('chosen')).toBe(false);
  });

  it('does not treat 1 fixed choice + allow_other as a single-choice confirmation', async () => {
    const el = await mount([singleChoiceView({ other: { label: 'Other' } })]);
    await settle(el);

    expect(button(el, 'approve').getAttribute('data-look')).toBe('default');
    expect(button(el, '$other')).toBeTruthy();
  });

  it('omits "or pick another answer" on an interpreted single-choice decision', async () => {
    const el = await mount([
      singleChoiceView({
        status: 'decided',
        decision: {
          choiceId: 'approve',
          label: 'Approved',
          answeredByUserId: 'u-me',
          answeredByName: 'Alice',
          provenance: 'agent_interpreted',
          outcome: 'answer',
          sourceMessageId: 'src-1',
          surface: 'slack',
          responseMessageId: 'resp-interp-1',
          at: '2026-11-21T19:00:00Z',
        },
      }),
    ]);
    await settle(el);

    const confirmRow = root(el).querySelector('.confirm-row');
    expect(confirmRow).toBeTruthy();
    expect(confirmRow?.textContent).toContain('Confirm');
    expect(confirmRow?.textContent).not.toContain('pick another answer');
  });

  it('renders a closed (dismissed/withdrawn) single-choice button as disabled default', async () => {
    const el = await mount([
      singleChoiceView({
        status: 'withdrawn',
        withdrawn: { at: '2026-11-21T19:05:00Z', byName: 'release-bot' },
      }),
    ]);
    await settle(el);

    const btn = button(el, 'approve');
    expect(btn.getAttribute('data-look')).toBe('default');
    expect(btn.hasAttribute('disabled')).toBe(true);
  });

  it('keeps a single-choice row unselected in a set card until clicked', async () => {
    const d1 = singleChoiceView({ rowId: 'r1', key: 'confirm-1' });
    const d2 = { ...noDefault(), rowId: 'r2', key: 'D2' };
    const el = await mount([d1, d2]);
    await settle(el);

    const r1Btn = root(el).querySelector<HTMLElement>('[data-row="r1"] [data-choice="approve"]')!;
    expect(r1Btn.getAttribute('data-look')).toBe('default');
    expect(r1Btn.getAttribute('aria-pressed')).toBe('false');

    r1Btn.click();
    await settle(el);

    expect(r1Btn.getAttribute('data-look')).toBe('filled');
    expect(r1Btn.getAttribute('aria-pressed')).toBe('true');
  });
});

describe('scion-chat-decisions single-card optional comment (ptone/scion#9834)', () => {
  it('opens a labelled comment input, submits choice + trimmed comment in one request, and clears on 200', async () => {
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }),
          decision: {
            ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
            comment: 'Skip the load test',
          },
        },
        responseMessageId: 'resp-1',
      })
    );
    const el = await mount([view()]);
    await settle(el);

    const addBtn = root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]');
    expect(addBtn).toBeTruthy();
    addBtn!.click();
    await el.updateComplete;

    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input');
    expect(input).toBeTruthy();
    expect(input!.getAttribute('label')).toBe('Comment (optional)');
    expect(input!.getAttribute('maxlength')).toBe('200');
    expect(root(el).querySelector('.cbox .sub')?.textContent?.trim()).toBe(
      'Sent with the choice you click.'
    );

    // Enter inside the comment input posts nothing.
    input!.value = '  Skip the load test  ';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    input!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await el.updateComplete;
    expect(apiFetch).not.toHaveBeenCalled();

    // Clicking a choice submits choice + trimmed comment in one POST.
    button(el, 'yes').click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect(body.choice_id).toBe('yes');
    expect(body.comment).toBe('Skip the load test');
    expect(root(el).querySelector('.cbox')).toBeNull();
    expect(root(el).querySelector('[data-decision-comment] .t')?.textContent).toBe(
      'Skip the load test'
    );
  });

  it('omits the comment key when no draft or whitespace-only draft is present, and Escape closes empty field', async () => {
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: answered('yes', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-1',
      })
    );
    const el = await mount([view()]);
    await settle(el);

    // Open and close empty field with Escape.
    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(root(el).querySelector('.cbox')).toBeNull();
    expect(root(el).querySelector('[data-action="add-comment"]')).toBeTruthy();

    // Open again, type spaces only, click choice -> no comment key in JSON.
    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input2 = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input2.value = '   ';
    input2.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    button(el, 'yes').click();
    await settle(el);
    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect('comment' in body).toBe(false);
  });

  it('shows counter at 160+ chars with aria-live polite at 180+ chars and keeps draft on network error', async () => {
    apiFetch.mockRejectedValueOnce(new Error('offline'));
    const el = await mount([view()]);
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;

    input.value = 'a'.repeat(165);
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    let cnt = root(el).querySelector('.cbox .cnt');
    expect(cnt?.textContent?.trim()).toBe('165 / 200');
    expect(cnt?.getAttribute('aria-live')).toBeNull();

    input.value = 'a'.repeat(185);
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    cnt = root(el).querySelector('.cbox .cnt');
    expect(cnt?.textContent?.trim()).toBe('185 / 200');
    expect(cnt?.getAttribute('aria-live')).toBe('polite');

    // Network failure keeps the draft open and populated.
    button(el, 'yes').click();
    await settle(el);
    const keptInput = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input');
    expect(keptInput).toBeTruthy();
    expect(keptInput!.value).toBe('a'.repeat(185));
  });

  it('drops the draft and appends "Your comment was not sent." on read-only 409 refusal', async () => {
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'already_answered',
          message: 'already answered',
          details: {
            decision: answered('no', { id: 'u-other', name: 'Alice' }),
          },
        },
      })
    );
    const el = await mount([view()]);
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input.value = 'my unsent comment';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    button(el, 'yes').click();
    await settle(el);

    expect(root(el).querySelector('.cbox')).toBeNull();
    expect(showToast).toHaveBeenCalledWith(
      'Already answered by Alice. Your comment was not sent.',
      'warning'
    );
  });

  it('shows interpreted confirm sub-line when draft is non-empty and renders answered comment as plain text', async () => {
    const interp = view({
      status: 'decided',
      askerAgentName: 'release-bot',
      decision: {
        choiceId: 'yes',
        label: 'Yes',
        answeredByUserId: 'u-me',
        answeredByName: 'Me',
        provenance: 'agent_interpreted',
        surface: 'native',
        responseMessageId: 'resp-0',
        at: '2026-11-12T15:42:00Z',
      },
    });
    const el = await mount([interp]);
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input.value = 'Page me when green';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    expect(root(el).querySelector('.cbox .sub')?.textContent?.trim()).toBe(
      'Confirming with a comment sends it to release-bot.'
    );

    // Answered card renders Markdown, HTML, and @mentions as literal plain text.
    const literal = '**bold** <img src=x onerror="window.__cmtXss=1"> @alice';
    el.decisions = [
      {
        ...answered('yes', { id: 'u-me', name: 'Me' }),
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
          comment: literal,
        },
      },
    ];
    await settle(el);
    const cmtSpan = root(el).querySelector('[data-decision-comment] .t');
    expect(cmtSpan?.textContent).toBe(literal);
    expect(cmtSpan?.children.length).toBe(0);
    expect((window as unknown as { __cmtXss?: number }).__cmtXss).toBeUndefined();
  });

  it('keeps a non-empty draft visible after answerability goes blocked then ok, and sends no comment key when field is collapsed', async () => {
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }),
          decision: {
            ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
            comment: 'secret plan B',
          },
        },
        responseMessageId: 'resp-1',
      })
    );
    const el = await mount([view()]);
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input.value = 'secret plan B';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    // Transition blocked -> ok: field must stay visible with the draft (never hidden).
    el.answerability = { state: 'blocked', reason: 'Agent paused.' };
    await el.updateComplete;
    expect(root(el).querySelector('.cbox')).toBeNull();

    el.answerability = { state: 'ok' };
    await el.updateComplete;
    const visibleInput = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input');
    expect(visibleInput).toBeTruthy();
    expect(visibleInput!.value).toBe('secret plan B');
    expect(root(el).querySelector('[data-action="add-comment"]')).toBeNull();

    button(el, 'yes').click();
    await settle(el);
    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body1 = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect(body1.choice_id).toBe('yes');
    expect(body1.comment).toBe('secret plan B');

    // Separate card with collapsed field (no draft) -> no comment key in POST body.
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: answered('no', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-2',
      })
    );
    const el2 = await mount([view({ rowId: 'r2' })]);
    await settle(el2);
    expect(root(el2).querySelector('.cbox')).toBeNull();
    expect(root(el2).querySelector('[data-action="add-comment"]')).toBeTruthy();
    button(el2, 'no').click();
    await settle(el2);
    expect(apiFetch).toHaveBeenCalledTimes(2);
    const body2 = JSON.parse(apiFetch.mock.calls[1]![1]!.body as string) as Record<string, unknown>;
    expect(body2.choice_id).toBe('no');
    expect('comment' in body2).toBe(false);
  });

  it('sends the trimmed comment draft on Enter on focused card, Other Send, and interpreted Confirm', async () => {
    // 1. Enter on focused card sends defaultChoiceId + comment.
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: answered('yes', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-enter',
      })
    );
    const elEnter = await mount([view()]);
    await settle(elEnter);
    root(elEnter).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await elEnter.updateComplete;
    const enterInput = root(elEnter).querySelector<HTMLElement & { value: string }>(
      '.cbox sl-input'
    )!;
    enterInput.value = '  ship via Enter  ';
    enterInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await elEnter.updateComplete;
    card(elEnter).dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await settle(elEnter);
    expect(apiFetch).toHaveBeenCalledTimes(1);
    const enterBody = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<
      string,
      unknown
    >;
    expect(enterBody.choice_id).toBe('yes');
    expect(enterBody.comment).toBe('ship via Enter');

    // 2. Other Send sends choice_id=$other, other_text, and comment.
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: answered('$other', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-other',
      })
    );
    const elOther = await mount([
      view({
        rowId: 'r-other',
        other: { label: 'Another region', placeholder: 'e.g. europe-west4' },
      }),
    ]);
    await settle(elOther);
    button(elOther, '$other').click();
    await elOther.updateComplete;
    const otherInput = root(elOther).querySelector<HTMLElement & { value: string }>(
      '.editor sl-input'
    )!;
    otherInput.value = 'europe-west4';
    otherInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    root(elOther).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await elOther.updateComplete;
    const otherCmt = root(elOther).querySelector<HTMLElement & { value: string }>(
      '.cbox sl-input'
    )!;
    otherCmt.value = 'lowest latency';
    otherCmt.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await elOther.updateComplete;
    root(elOther).querySelector<HTMLElement>('[data-action="send-other"]')!.click();
    await settle(elOther);
    expect(apiFetch).toHaveBeenCalledTimes(2);
    const otherBody = JSON.parse(apiFetch.mock.calls[1]![1]!.body as string) as Record<
      string,
      unknown
    >;
    expect(otherBody.choice_id).toBe('$other');
    expect(otherBody.other_text).toBe('europe-west4');
    expect(otherBody.comment).toBe('lowest latency');

    // 3. Interpreted Confirm sends choice_id + comment.
    apiFetch.mockResolvedValueOnce(
      res(200, {
        decision: answered('yes', { id: 'u-me', name: 'Me' }),
        responseMessageId: 'resp-confirm',
      })
    );
    const elConfirm = await mount([
      view({
        rowId: 'r-confirm',
        status: 'decided',
        askerAgentName: 'release-bot',
        decision: {
          choiceId: 'yes',
          label: 'Yes',
          answeredByUserId: 'u-me',
          answeredByName: 'Me',
          provenance: 'agent_interpreted',
          surface: 'native',
          responseMessageId: 'resp-0',
          at: '2026-11-12T15:42:00Z',
        },
      }),
    ]);
    await settle(elConfirm);
    root(elConfirm).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await elConfirm.updateComplete;
    const confirmCmt = root(elConfirm).querySelector<HTMLElement & { value: string }>(
      '.cbox sl-input'
    )!;
    confirmCmt.value = 'Page me when green';
    confirmCmt.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await elConfirm.updateComplete;
    root(elConfirm).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(elConfirm);
    expect(apiFetch).toHaveBeenCalledTimes(3);
    const confirmBody = JSON.parse(apiFetch.mock.calls[2]![1]!.body as string) as Record<
      string,
      unknown
    >;
    expect(confirmBody.choice_id).toBe('yes');
    expect(confirmBody.comment).toBe('Page me when green');
  });
});

describe('scion-chat-decisions set-card optional comment (ptone/scion#9839)', () => {
  function setViews(): DecisionView[] {
    return [
      view({ rowId: 'r1', key: 'region', question: 'Which region?', defaultChoiceId: 'yes' }),
      view({ rowId: 'r2', key: 'notify', question: 'Notify channel?' }),
    ];
  }

  it('shows .card-cmt strip, never gates Submit or counts in remaining, sends top-level comment, and renders once in done footer', async () => {
    const doneViews: DecisionView[] = [
      {
        ...answered('yes', { id: 'u-me', name: 'Me' }),
        rowId: 'r1',
        key: 'region',
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-1',
          comment: 'Hold the announcement',
        },
      },
      {
        ...answered('no', { id: 'u-me', name: 'Me' }),
        rowId: 'r2',
        key: 'notify',
        decision: {
          ...answered('no', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-1',
          comment: 'Hold the announcement',
        },
      },
    ];
    apiFetch.mockResolvedValueOnce(
      res(200, { decisions: doneViews, responseMessageId: 'resp-set-1', batchId: 'b-1' })
    );

    const el = await mount(setViews());
    await settle(el);

    expect(root(el).querySelector('.card-cmt [data-action="add-comment"]')).toBeTruthy();
    expect(root(el).querySelector('.card-foot .counter')?.textContent).toContain('2 remaining');

    // Open comment field: remaining count stays 2 and Submit is not gated by empty comment.
    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    expect(root(el).querySelector('.card-foot .counter')?.textContent).toContain('2 remaining');

    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;

    const submitBtn = root(el).querySelector<HTMLElement & { disabled?: boolean }>(
      '.card-foot sl-button.submit'
    )!;
    expect(root(el).querySelector('.card-foot .counter')?.textContent).toContain('0 remaining');
    expect(submitBtn.hasAttribute('disabled')).toBe(false);

    // Type comment and submit.
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = '  Hold the announcement  ';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    submitBtn.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect(body.comment).toBe('Hold the announcement');
    expect(root(el).querySelector('.card-cmt')).toBeNull();

    // Done footer shows the comment once above "Submitted by".
    const cmts = root(el).querySelectorAll('.card-foot [data-decision-comment]');
    expect(cmts.length).toBe(1);
    expect(cmts[0]!.querySelector('.t')?.textContent).toBe('Hold the announcement');
  });

  it('omits comment key when no draft or whitespace-only draft is present', async () => {
    const doneViews: DecisionView[] = [
      { ...answered('yes', { id: 'u-me', name: 'Me' }), rowId: 'r1', key: 'region' },
      { ...answered('no', { id: 'u-me', name: 'Me' }), rowId: 'r2', key: 'notify' },
    ];
    apiFetch
      .mockResolvedValueOnce(
        res(200, { decisions: doneViews, responseMessageId: 'resp-set-2a', batchId: 'b-2a' })
      )
      .mockResolvedValueOnce(
        res(200, { decisions: doneViews, responseMessageId: 'resp-set-2b', batchId: 'b-2b' })
      );

    // 1. Never-opened comment field omits comment key.
    const elNeverOpened = await mount(setViews());
    await settle(elNeverOpened);
    const rows0 = root(elNeverOpened).querySelectorAll('.row');
    rows0[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows0[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await elNeverOpened.updateComplete;
    root(elNeverOpened).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(elNeverOpened);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body0 = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect('comment' in body0).toBe(false);

    // 2. Opened field with whitespace-only draft also omits comment key.
    const el = await mount(setViews());
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = '   ';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;

    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(2);
    const body = JSON.parse(apiFetch.mock.calls[1]![1]!.body as string) as Record<string, unknown>;
    expect('comment' in body).toBe(false);
  });

  it('keeps a non-empty draft visible after answerability goes blocked -> ok and sends it on submit', async () => {
    const doneViews: DecisionView[] = [
      {
        ...answered('yes', { id: 'u-me', name: 'Me' }),
        rowId: 'r1',
        key: 'region',
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-unblock',
          comment: 'Still visible after unblock',
        },
      },
      {
        ...answered('no', { id: 'u-me', name: 'Me' }),
        rowId: 'r2',
        key: 'notify',
        decision: {
          ...answered('no', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-unblock',
          comment: 'Still visible after unblock',
        },
      },
    ];
    apiFetch.mockResolvedValueOnce(
      res(200, { decisions: doneViews, responseMessageId: 'resp-unblock', batchId: 'b-unblock' })
    );

    const el = await mount(setViews());
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = 'Still visible after unblock';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;

    // Transition answerability blocked -> ok.
    el.answerability = { state: 'blocked', reason: 'Messaging temporarily disabled' };
    await settle(el);
    expect(root(el).querySelector('.card-cmt')).toBeNull();

    el.answerability = { state: 'ok' };
    await settle(el);

    // Non-empty draft must be visible immediately (not hidden behind "Add comment").
    const visibleInput = root(el).querySelector<HTMLElement & { value: string }>(
      '.card-cmt sl-input'
    );
    expect(visibleInput).toBeTruthy();
    expect(visibleInput!.value).toBe('Still visible after unblock');

    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);

    expect(apiFetch).toHaveBeenCalledTimes(1);
    const body = JSON.parse(apiFetch.mock.calls[0]![1]!.body as string) as Record<string, unknown>;
    expect(body.comment).toBe('Still visible after unblock');
  });

  it('keeps draft on network error and on 409 answer_set_changed when actionable rows remain', async () => {
    apiFetch.mockRejectedValueOnce(new Error('offline'));
    const partialChanged: DecisionView[] = [
      { ...answered('yes', { id: 'u-other', name: 'Alice' }), rowId: 'r1', key: 'region' },
      view({ rowId: 'r2', key: 'notify', question: 'Notify channel?' }),
    ];
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'answer_set_changed',
          message: 'answer set changed',
          details: { decisions: partialChanged, reasons: { r1: 'decided' } },
        },
      })
    );

    const el = await mount(setViews());
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = 'Keep this draft';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;

    // 1. Network error keeps draft.
    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);
    expect(
      root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')?.value
    ).toBe('Keep this draft');

    // 2. 409 answer_set_changed with one actionable row still remaining keeps draft.
    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);
    expect(
      root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')?.value
    ).toBe('Keep this draft');
  });

  it('drops draft with toast note on read-only refusal (409 all closed and 403 denied) and renders plain text', async () => {
    const allClosed: DecisionView[] = [
      { ...answered('yes', { id: 'u-other', name: 'Alice' }), rowId: 'r1', key: 'region' },
      { ...answered('no', { id: 'u-other', name: 'Alice' }), rowId: 'r2', key: 'notify' },
    ];
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'answer_set_changed',
          message: 'answer set changed',
          details: { decisions: allClosed, reasons: { r1: 'decided', r2: 'decided' } },
        },
      })
    );

    const el = await mount(setViews());
    await settle(el);

    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = 'unsent set comment';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;

    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);
    expect(root(el).querySelector('.card-cmt')).toBeNull();
    expect(showToast).toHaveBeenCalledWith('Your comment was not sent.', 'warning');

    // 403 message_denied also drops draft and appends "Your comment was not sent."
    showToast.mockClear();
    const okAfterUnblock: DecisionView[] = [
      { ...answered('yes', { id: 'u-me', name: 'Me' }), rowId: 'r1', key: 'region' },
      { ...answered('no', { id: 'u-me', name: 'Me' }), rowId: 'r2', key: 'notify' },
    ];
    apiFetch
      .mockResolvedValueOnce(
        res(403, {
          error: {
            code: 'message_denied',
            message: 'denied',
            details: { reason: 'recipient_no_messages' },
          },
        })
      )
      .mockResolvedValueOnce(
        res(200, {
          decisions: okAfterUnblock,
          responseMessageId: 'resp-403-next',
          batchId: 'b-403',
        })
      );
    const el2 = await mount(setViews());
    await settle(el2);
    root(el2).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el2.updateComplete;
    const input2 = root(el2).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input2.value = 'blocked comment';
    input2.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el2.updateComplete;
    const rows2 = root(el2).querySelectorAll('.row');
    rows2[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    rows2[1]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el2.updateComplete;
    root(el2).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el2);
    expect(root(el2).querySelector('.card-cmt')).toBeNull();
    expect(showToast).toHaveBeenCalledWith(
      expect.stringContaining('Your comment was not sent.'),
      'warning'
    );

    // Observe the cleared draft directly: restore answerability, reopen comment field,
    // verify value is '' and a subsequent submit omits the comment key.
    (el2 as unknown as { denied: null }).denied = null;
    el2.answerability = { state: 'ok' };
    await settle(el2);
    expect(root(el2).querySelector('.card-cmt sl-input')).toBeNull();
    root(el2).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el2.updateComplete;
    const reopened = root(el2).querySelector<HTMLElement & { value: string }>(
      '.card-cmt sl-input'
    )!;
    expect(reopened.value).toBe('');
    root(el2).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el2);
    const nextBody = JSON.parse(
      apiFetch.mock.calls[apiFetch.mock.calls.length - 1]![1]!.body as string
    ) as Record<string, unknown>;
    expect('comment' in nextBody).toBe(false);

    // Done footer renders Markdown, HTML, and @mentions as literal plain text.
    const literal = '**bold** <img src=x onerror="window.__setCmtXss=1"> @alice';
    const el3 = await mount([
      {
        ...answered('yes', { id: 'u-me', name: 'Me' }),
        rowId: 'r1',
        key: 'region',
        decision: {
          ...answered('yes', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-xss',
          comment: literal,
        },
      },
      {
        ...answered('no', { id: 'u-me', name: 'Me' }),
        rowId: 'r2',
        key: 'notify',
        decision: {
          ...answered('no', { id: 'u-me', name: 'Me' }).decision!,
          batchId: 'b-xss',
          comment: literal,
        },
      },
    ]);
    await settle(el3);
    const cmtSpan = root(el3).querySelector('.card-foot [data-decision-comment] .t');
    expect(cmtSpan?.textContent).toBe(literal);
    expect(cmtSpan?.children.length).toBe(0);
    expect((window as unknown as { __setCmtXss?: number }).__setCmtXss).toBeUndefined();
  });
});

describe('scion-chat-decisions comment-only 403 refusal (ptone/scion#9994)', () => {
  beforeEach(() => {
    apiFetch.mockReset();
    showToast.mockReset();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  function interpretedView(
    choiceId: string,
    by: { id: string; name: string },
    over: Partial<DecisionView> = {}
  ): DecisionView {
    return view({
      status: 'decided',
      decision: {
        choiceId,
        label: choiceId === 'yes' ? 'Yes' : 'No',
        answeredByUserId: by.id,
        answeredByName: by.name,
        provenance: 'agent_interpreted',
        outcome: 'answer',
        interpretedByAgentId: 'a1',
        sourceMessageId: 'msg-reply-1',
        surface: 'web',
        responseMessageId: 'resp-interp',
        at: '2026-11-12T15:44:00Z',
      },
      ...over,
    });
  }

  it('single card: comment-only 403 keeps card interactive, prompts to remove comment, and succeeds once cleared', async () => {
    const interp = interpretedView('yes', { id: 'u-me', name: 'Me' });
    const confirmed = answered('yes', { id: 'u-me', name: 'Me' });
    apiFetch
      .mockResolvedValueOnce(
        res(403, {
          error: {
            code: 'message_denied',
            message: 'Message delivery denied',
            details: { reason: 'mode_none', commentOnly: true },
          },
        })
      )
      .mockResolvedValueOnce(res(200, { decision: confirmed, responseMessageId: 'resp-ok' }));

    const el = await mount([interp]);
    await settle(el);
    const deniedEvents: Event[] = [];
    el.addEventListener('decision-answer-denied', (e) => deniedEvents.push(e));

    // Open comment field and enter a draft.
    root(el).querySelector<HTMLButtonElement>('[data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    input.value = 'please note this';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    // Click Confirm -> 403 message_denied with commentOnly: true.
    root(el).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(el);

    expect(el.answerBlocked).toBe(false);
    expect(deniedEvents).toHaveLength(0);
    const errEl = root(el).querySelector('[data-comment-error]');
    // Announced once via toast; inline help-text stays non-live (linked by sl-input aria-describedby).
    expect(errEl?.getAttribute('role')).toBeNull();
    expect(errEl?.textContent).toContain("Comments can't be delivered to");
    expect(errEl?.textContent).toContain('Remove the comment to confirm.');
    expect(showToast).toHaveBeenCalledTimes(1);
    expect(showToast).toHaveBeenCalledWith(
      expect.stringContaining('Remove the comment to confirm.'),
      'warning'
    );
    // Switching to an override hides the confirm-only inline hint; cancelling restores confirm view.
    root(el).querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;
    expect(root(el).querySelector('[data-comment-error]')).toBeNull();
    root(el).querySelector<HTMLElement>('[data-action="cancel-change"]')!.click();
    await el.updateComplete;
    expect(root(el).querySelector('[data-comment-error]')).not.toBeNull();

    // Draft stays visible in the open input and Confirm remains interactive.
    const inputAfter = root(el).querySelector<HTMLElement & { value: string }>('.cbox sl-input')!;
    expect(inputAfter).not.toBeNull();
    expect(inputAfter.value).toBe('please note this');
    const confirmBtn = root(el).querySelector<HTMLElement>('[data-action="confirm"]')!;
    expect(confirmBtn).not.toBeNull();

    // Remove the comment -> inline error clears -> Confirm succeeds without comment.
    inputAfter.value = '';
    inputAfter.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(root(el).querySelector('[data-comment-error]')).toBeNull();

    confirmBtn.click();
    await settle(el);
    const secondBody = JSON.parse(apiFetch.mock.calls[1]![1]!.body as string) as Record<
      string,
      unknown
    >;
    expect('comment' in secondBody).toBe(false);
    expect(root(el).querySelector('[data-action="confirm"]')).toBeNull();
  });

  it('single card: non-comment 403 message_denied still blocks the card and emits decision-answer-denied', async () => {
    const interp = interpretedView('yes', { id: 'u-me', name: 'Me' });
    apiFetch.mockResolvedValueOnce(
      res(403, {
        error: {
          code: 'message_denied',
          message: 'Message delivery denied',
          details: { reason: 'mode_none' },
        },
      })
    );
    const el = await mount([interp]);
    await settle(el);
    const deniedEvents: Event[] = [];
    el.addEventListener('decision-answer-denied', (e) => deniedEvents.push(e));

    root(el).querySelector<HTMLElement>('[data-action="confirm"]')!.click();
    await settle(el);

    expect(el.answerBlocked).toBe(true);
    expect(deniedEvents).toHaveLength(1);
    expect(root(el).querySelector('[data-comment-error]')).toBeNull();
  });

  it('set card: comment-only 403 keeps card interactive, prompts to remove comment, and succeeds once cleared', async () => {
    const interpSet: DecisionView[] = [
      interpretedView('yes', { id: 'u-me', name: 'Me' }, { rowId: 'r1', key: 'region' }),
      interpretedView('no', { id: 'u-me', name: 'Me' }, { rowId: 'r2', key: 'notify' }),
    ];
    const confirmedSet: DecisionView[] = [
      { ...answered('yes', { id: 'u-me', name: 'Me' }), rowId: 'r1', key: 'region' },
      { ...answered('no', { id: 'u-me', name: 'Me' }), rowId: 'r2', key: 'notify' },
    ];
    apiFetch
      .mockResolvedValueOnce(
        res(403, {
          error: {
            code: 'message_denied',
            message: 'Message delivery denied',
            details: { reason: 'mode_none', commentOnly: true },
          },
        })
      )
      .mockResolvedValueOnce(
        res(200, {
          decisions: confirmedSet,
          responseMessageId: 'resp-set-ok',
          batchId: 'b-ok',
        })
      );

    const el = await mount(interpSet);
    await settle(el);
    const deniedEvents: Event[] = [];
    el.addEventListener('decision-answer-denied', (e) => deniedEvents.push(e));

    root(el).querySelector<HTMLButtonElement>('.card-cmt [data-action="add-comment"]')!.click();
    await el.updateComplete;
    const input = root(el).querySelector<HTMLElement & { value: string }>('.card-cmt sl-input')!;
    input.value = 'set confirm note';
    input.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!.click();
    await settle(el);

    expect(el.answerBlocked).toBe(false);
    expect(deniedEvents).toHaveLength(0);
    const errEl = root(el).querySelector('.card-cmt [data-comment-error]');
    // Announced once via toast; inline help-text stays non-live (linked by sl-input aria-describedby).
    expect(errEl?.getAttribute('role')).toBeNull();
    expect(errEl?.textContent).toContain("Comments can't be delivered to");
    expect(errEl?.textContent).toContain('Remove the comment to confirm.');
    expect(showToast).toHaveBeenCalledTimes(1);
    expect(showToast).toHaveBeenCalledWith(
      expect.stringContaining('Remove the comment to confirm.'),
      'warning'
    );
    // Switching a row to an override hides the confirm-only inline hint; switching back restores it.
    const rows = root(el).querySelectorAll('.row');
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="no"]')!.click();
    await el.updateComplete;
    expect(root(el).querySelector('.card-cmt [data-comment-error]')).toBeNull();
    rows[0]!.querySelector<HTMLButtonElement>('[data-choice="yes"]')!.click();
    await el.updateComplete;
    expect(root(el).querySelector('.card-cmt [data-comment-error]')).not.toBeNull();

    const inputAfter = root(el).querySelector<HTMLElement & { value: string }>(
      '.card-cmt sl-input'
    )!;
    expect(inputAfter).not.toBeNull();
    expect(inputAfter.value).toBe('set confirm note');
    const submitBtn = root(el).querySelector<HTMLElement>('.card-foot sl-button.submit')!;
    expect(submitBtn).not.toBeNull();

    // Clear comment -> inline error clears -> Submit succeeds without comment.
    inputAfter.value = '';
    inputAfter.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    expect(root(el).querySelector('.card-cmt [data-comment-error]')).toBeNull();

    submitBtn.click();
    await settle(el);
    const secondBody = JSON.parse(apiFetch.mock.calls[1]![1]!.body as string) as Record<
      string,
      unknown
    >;
    expect('comment' in secondBody).toBe(false);
    expect(root(el).querySelector('.card-foot sl-button.submit')).toBeNull();
  });
});

describe('rule-proposal decision cards (ptone/scion#11608)', () => {
  function proposalView(over: Partial<DecisionView> = {}): DecisionView {
    return {
      ...noDefault(),
      rowId: 'rp-row-1',
      messageId: 'rp-msg-1',
      key: 'rule-proposal',
      ref: 'rule-proposal',
      askerAgentId: 'agent-1',
      askerAgentName: 'trigger-bot',
      question: 'Approve update proposal for trigger?',
      choices: [
        { id: 'approve', label: 'Approve' },
        { id: 'reject', label: 'Reject' },
      ],
      ...over,
    };
  }

  it('403 with a server message shows that message and disables the card', async () => {
    const serverMsg = 'Approving this proposal requires trigger.update permission';
    const el = await mount([proposalView()]);
    apiFetch.mockResolvedValueOnce(res(403, { error: { code: 'forbidden', message: serverMsg } }));

    button(el, 'approve').click();
    await settle(el);

    expect(el.answerBlocked).toBe(true);
    expect(button(el, 'approve').hasAttribute('disabled')).toBe(true);
    expect(button(el, 'reject').hasAttribute('disabled')).toBe(true);
    const reasonEl = root(el).querySelector('.reason');
    expect(reasonEl?.textContent?.replace(/\s+/g, ' ').trim()).toBe(serverMsg);
    expect(showToast).toHaveBeenCalledWith(serverMsg, 'warning');
  });

  it('200 with decision closes the card', async () => {
    const el = await mount([proposalView()]);
    const answeredEvents: DecisionAnsweredDetail[] = [];
    el.addEventListener('decision-answered', (e) =>
      answeredEvents.push((e as CustomEvent<DecisionAnsweredDetail>).detail)
    );
    const closed = proposalView({
      status: 'withdrawn',
      withdrawn: {
        at: '2026-12-10T12:00:00Z',
        reason: 'proposal approved',
        byName: 'trigger-bot',
      },
    });
    apiFetch.mockResolvedValueOnce(res(200, { decision: closed, responseMessageId: '' }));

    button(el, 'approve').click();
    await settle(el);

    expect(root(el).querySelector('.row')?.getAttribute('data-status')).toBe('withdrawn');
    expect(button(el, 'approve').hasAttribute('disabled')).toBe(true);
    expect(button(el, 'reject').hasAttribute('disabled')).toBe(true);
    expect(answeredEvents).toHaveLength(1);
    expect(answeredEvents[0]!.decisions[0]!.status).toBe('withdrawn');
  });

  it('409 with details.decision closes the card and shows a toast', async () => {
    const el = await mount([proposalView()]);
    const answeredEvents: DecisionAnsweredDetail[] = [];
    el.addEventListener('decision-answered', (e) =>
      answeredEvents.push((e as CustomEvent<DecisionAnsweredDetail>).detail)
    );
    const closed = proposalView({
      status: 'withdrawn',
      withdrawn: {
        at: '2026-12-10T12:00:00Z',
        reason: 'proposal stale',
        byName: 'trigger-bot',
      },
    });
    const staleMsg = 'target trigger changed since proposal was created; proposal marked stale';
    apiFetch.mockResolvedValueOnce(
      res(409, {
        error: {
          code: 'proposal_stale',
          message: staleMsg,
          details: { decision: closed },
        },
      })
    );

    button(el, 'approve').click();
    await settle(el);

    expect(root(el).querySelector('.row')?.getAttribute('data-status')).toBe('withdrawn');
    expect(button(el, 'approve').hasAttribute('disabled')).toBe(true);
    expect(button(el, 'reject').hasAttribute('disabled')).toBe(true);
    expect(answeredEvents).toHaveLength(1);
    expect(answeredEvents[0]!.decisions[0]!.status).toBe('withdrawn');
    expect(showToast).toHaveBeenCalledWith(staleMsg, 'warning');
  });
});
