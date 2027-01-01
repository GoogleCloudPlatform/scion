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
 * Conversation header layout contract (ptone/scion#9657, ptone/scion#13100):
 * - Far left (title): `# <conversation-name>` for group conversations,
 *   `<agent-name>` for agent DMs, in the same place and style, with the
 *   agent activity badge (`scion-status-badge.conv-agent-status`) left-aligned
 *   immediately adjacent to the agent name (DM) or agent avatar (group).
 * - Right side, immediately left of the terminal icon / actions: the linked
 *   project / agent breadcrumb using `folder` and `robot` `<sl-icon>`s
 *   (omitted for user DMs and group conversations without a default agent;
 *   no standalone robot emoji).
 * - At narrow/mobile widths, the breadcrumb shrinks/truncates before the title
 *   while preserving header padding, icon hit areas, and keyboard-independent
 *   geometry.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render, type TemplateResult } from 'lit';
import { elementStyleRules } from './__fixtures__/css-rules.js';
import { FakeEventSource } from '../../client/__fixtures__/agent-store-harness.js';
import { applyBranding } from '../../client/branding.js';

/* eslint-disable @typescript-eslint/no-explicit-any */

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));

vi.mock('../../client/api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(() => Promise.resolve(new Response('{}', { status: 200 }))),
  };
});

const MOBILE = '@media (max-width: 768px)';

let rules: Map<string, string>;

beforeAll(async () => {
  await import('./chat.js');
  rules = elementStyleRules('scion-page-chat');
});

beforeEach(() => {
  vi.stubGlobal('EventSource', FakeEventSource);
});

afterEach(() => {
  applyBranding(null);
  vi.useRealTimers();
});

/** The last value a rule body gives `prop`, as the cascade would apply it. */
function decl(body: string | undefined, prop: string): string | undefined {
  if (!body) return undefined;
  let value: string | undefined;
  for (const part of body.split(';')) {
    const i = part.indexOf(':');
    if (i < 0) continue;
    if (part.slice(0, i).trim() === prop) value = part.slice(i + 1).trim();
  }
  return value;
}

/** The property names a rule body declares. */
function props(body: string): string[] {
  return body
    .split(';')
    .map((part) => part.slice(0, part.indexOf(':')).trim())
    .filter((p) => p.length > 0);
}

function renderToFragment(tpl: TemplateResult): HTMLElement {
  const host = document.createElement('div');
  render(tpl, host);
  return host;
}

/** A phone-layout page with an agent DM open; the header is compact before it is measured. */
function phonePageWithAgentDM(peerName: string): any {
  const el = document.createElement('scion-page-chat') as any;
  el.pageData = { user: { id: 'user-me' } };
  el.isMobileLayout = true;
  el.mobilePanel = 'center';
  el.v2AgentMembers = [
    {
      id: 'agent-1',
      kind: 'agent',
      displayName: peerName,
      slug: 'agent-1',
      projectId: 'proj-1',
      phase: 'running',
      activity: 'working',
    },
  ];
  el.v2Conversation = {
    conversationKey: 'dm:agent:agent-1:user:user-me',
    projectId: 'proj-1',
    projectSlug: 'proj-one',
    threadName: '',
    defaultAgent: '',
    isDM: true,
    peerName,
    peerId: 'agent-1',
    peerKind: 'agent',
    muted: false,
  };
  vi.spyOn(el, 'getAgentProjectSlug').mockReturnValue('a-project-with-a-long-slug');
  return el;
}

function pageWithGroupConversation(defaultAgent: string): any {
  const el = document.createElement('scion-page-chat') as any;
  el.pageData = { user: { id: 'user-me' } };
  el.isMobileLayout = false;
  el.v2AgentMembers = [
    {
      id: 'agent-1',
      kind: 'agent',
      displayName: 'preston-agent',
      slug: 'preston-agent',
      projectId: 'proj-1',
      phase: 'running',
      activity: 'working',
    },
  ];
  el._projectIdToSlug.set('proj-1', 'scion-fork');
  el.v2Conversation = {
    conversationKey: 'topic:proj-1:general',
    projectId: 'proj-1',
    projectSlug: 'scion-fork',
    threadName: 'general',
    defaultAgent,
    isDM: false,
    peerName: '',
    peerId: '',
    peerKind: 'user',
  };
  return el;
}

describe('conversation header — consistent layout markup', () => {
  it('renders desktop and compact agent DM with icon-only status badge next to avatar/name and Search in More on compact only', () => {
    const name = '会話のとても長いエージェント名 with-a-very-long-unbroken-identifier-0123456789';

    // Desktop (non-compact): status badge in .conv-title after .conv-name; Search button on header row and not in More.
    const desktopPage = phonePageWithAgentDM(name);
    desktopPage.isMobileLayout = false;
    const desktopHeader = renderToFragment(desktopPage.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    expect(desktopHeader?.classList.contains('compact')).toBe(false);
    const desktopTitle = desktopHeader?.querySelector('.conv-title');
    const desktopConvName = desktopTitle?.querySelector('.conv-name');
    const desktopBadge = desktopTitle?.querySelector(
      'scion-chat-header-status-badge.conv-agent-status'
    );
    const desktopText = desktopConvName?.querySelector('.conv-text');
    expect(desktopText?.textContent?.trim()).toBe(name);
    expect(desktopBadge?.getAttribute('status')).toBe('working');
    expect(desktopBadge?.hasAttribute('icon-only')).toBe(false);
    expect(Array.from(desktopConvName?.children ?? [])).toEqual([desktopText]);
    expect(Array.from(desktopTitle?.children ?? [])).toEqual([desktopConvName, desktopBadge]);
    const desktopContext = desktopHeader?.querySelector('.conv-agent-context');
    expect(
      desktopContext?.querySelector('scion-chat-header-status-badge.conv-agent-status')
    ).toBeNull();
    expect(Array.from(desktopContext?.children ?? [])).toEqual([
      desktopContext?.querySelector('.conv-agent-breadcrumb'),
    ]);
    expect(
      desktopHeader?.querySelector('sl-icon-button[name="search"]')?.getAttribute('label')
    ).toBe('Search messages');
    expect(
      desktopPage.headerMoreActions(desktopPage.v2Conversation).map((a: { id: string }) => a.id)
    ).not.toContain('search');

    // Compact (mobile / narrow): icon-only status badge stays in .conv-title after .conv-name on row 1;
    // Search button is removed from the header row and placed 1st in More actions.
    const page = phonePageWithAgentDM(name);
    const header = renderToFragment(page.renderV2Conversation()).querySelector('.v2-thread-header');

    expect(header?.classList.contains('compact')).toBe(true);

    const title = header?.querySelector('.conv-title');
    const convName = title?.querySelector('.conv-name');
    const statusBadge = title?.querySelector('scion-chat-header-status-badge.conv-agent-status');
    const convText = convName?.querySelector('.conv-text');
    expect(convText?.textContent?.trim()).toBe(name);
    expect(statusBadge?.getAttribute('status')).toBe('working');
    expect(statusBadge?.hasAttribute('icon-only')).toBe(true);
    expect(Array.from(convName?.children ?? [])).toEqual([convText]);
    expect(Array.from(title?.children ?? [])).toEqual([convName, statusBadge]);
    expect(title?.querySelector('.conv-crumb')).toBeNull();
    expect(header?.textContent).not.toContain('🤖');
    expect(header?.querySelector('.conv-agent-emoji')).toBeNull();

    const context = header?.querySelector('.conv-agent-context');
    expect(context).not.toBeNull();
    expect(context?.nextElementSibling?.classList.contains('header-actions')).toBe(true);
    expect(context?.querySelector('scion-chat-header-status-badge.conv-agent-status')).toBeNull();
    const breadcrumb = context?.querySelector('.conv-agent-breadcrumb');
    expect(Array.from(context?.children ?? [])).toEqual([breadcrumb]);

    const projectLink = breadcrumb?.querySelector('a.conv-crumb');
    const sep = breadcrumb?.querySelector('.conv-crumb-sep');
    const agentLink = breadcrumb?.querySelector('a.conv-agent-crumb');
    expect(Array.from(breadcrumb?.children ?? [])).toEqual([projectLink, sep, agentLink]);
    expect(projectLink?.getAttribute('href')).toBe('/projects/proj-1');
    expect(projectLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('folder');
    expect(projectLink?.querySelector('.conv-text')?.textContent?.trim()).toBe(
      'a-project-with-a-long-slug'
    );
    expect(agentLink?.getAttribute('href')).toBe('/agents/agent-1');
    expect(agentLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('robot');
    expect(agentLink?.querySelector('.conv-text')?.textContent?.trim()).toBe(name);

    // First action button in .header-actions is the terminal icon (hidden via .header-secondary on compact).
    expect(header?.querySelector('.header-actions sl-icon-button')?.getAttribute('name')).toBe(
      'terminal'
    );

    // The compact row's controls, each with an accessible name; Search is removed from the header.
    for (const sel of ['.mobile-back', '.mobile-members', '.header-more']) {
      expect(header?.querySelector(sel)?.getAttribute('label'), sel).toBeTruthy();
    }
    expect(header?.querySelector('sl-icon-button[name="search"]')).toBeNull();
    const compactMore = page.headerMoreActions(page.v2Conversation);
    expect(compactMore[0]).toMatchObject({
      id: 'search',
      label: 'Search messages',
      icon: 'search',
    });
    // The folded actions are still mounted (and offered by More), not dropped.
    expect(header?.querySelector('.header-secondary')).not.toBeNull();
  });

  it('renders group conversation with default agent with left-aligned status badge and right-hand linked breadcrumb', () => {
    const page = pageWithGroupConversation('preston-agent');
    const header = renderToFragment(page.renderV2Conversation()).querySelector('.v2-thread-header');

    // Far left: # <conversation-name> followed by status badge (no avatar configured).
    const title = header?.querySelector('.conv-title');
    const convName = title?.querySelector('.conv-name');
    const statusBadge = title?.querySelector('scion-chat-header-status-badge.conv-agent-status');
    expect(title?.querySelector('.hash')?.textContent?.trim()).toBe('#');
    expect(convName?.querySelector('.conv-text')?.textContent?.trim()).toBe('general');
    expect(statusBadge?.getAttribute('status')).toBe('working');
    expect(statusBadge?.hasAttribute('icon-only')).toBe(false);
    expect(Array.from(title?.children ?? [])).toEqual([convName, statusBadge]);
    expect(header?.textContent).not.toContain('🤖');
    expect(header?.querySelector('.conv-agent-emoji')).toBeNull();

    // Right side, immediately left of .header-actions (which starts with terminal): breadcrumb only.
    const context = header?.querySelector('.conv-agent-context');
    expect(context).not.toBeNull();
    expect(context?.nextElementSibling?.classList.contains('header-actions')).toBe(true);
    expect(context?.querySelector('scion-chat-header-status-badge.conv-agent-status')).toBeNull();
    const breadcrumb = context?.querySelector('.conv-agent-breadcrumb');
    expect(Array.from(context?.children ?? [])).toEqual([breadcrumb]);

    const projectLink = breadcrumb?.querySelector('a.conv-crumb');
    const sep = breadcrumb?.querySelector('.conv-crumb-sep');
    const agentLink = breadcrumb?.querySelector('a.conv-agent-crumb');
    expect(Array.from(breadcrumb?.children ?? [])).toEqual([projectLink, sep, agentLink]);
    expect(projectLink?.getAttribute('href')).toBe('/projects/proj-1');
    expect(projectLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('folder');
    expect(projectLink?.querySelector('.conv-text')?.textContent?.trim()).toBe('scion-fork');
    expect(agentLink?.getAttribute('href')).toBe('/agents/agent-1');
    expect(agentLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('robot');
    expect(agentLink?.querySelector('.conv-text')?.textContent?.trim()).toBe('preston-agent');
    expect(header?.querySelector('.header-actions sl-icon-button')?.getAttribute('name')).toBe(
      'terminal'
    );
  });

  it('preserves the suspended-state label and tooltip on the icon-only status badge', () => {
    const dmPage = phonePageWithAgentDM('Coder One');
    dmPage.v2AgentMembers[0].phase = 'suspended';
    dmPage.v2AgentMembers[0].activity = 'idle';
    dmPage.v2AgentMembers[0].suspendReason = 'idle';
    const dmHeader = renderToFragment(dmPage.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    const dmBadge = dmHeader?.querySelector(
      '.conv-title scion-chat-header-status-badge.conv-agent-status'
    );
    expect(dmBadge?.getAttribute('status')).toBe('suspended');
    expect(dmBadge?.getAttribute('label')).toBe('suspended · idle (idle)');
    expect(dmBadge?.getAttribute('tooltip')).toBeTruthy();

    const groupPage = pageWithGroupConversation('preston-agent');
    groupPage.v2AgentMembers[0].phase = 'suspended';
    groupPage.v2AgentMembers[0].activity = 'idle';
    groupPage.v2AgentMembers[0].suspendReason = 'idle';
    const groupHeader = renderToFragment(groupPage.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    const groupBadge = groupHeader?.querySelector(
      '.conv-title scion-chat-header-status-badge.conv-agent-status'
    );
    expect(groupBadge?.getAttribute('status')).toBe('suspended');
    expect(groupBadge?.getAttribute('label')).toBe('suspended · idle (idle)');
    expect(groupBadge?.getAttribute('tooltip')).toBeTruthy();
  });

  it('omits status badge and breadcrumb for a group conversation without a default agent', () => {
    const page = pageWithGroupConversation('');
    const header = renderToFragment(page.renderV2Conversation()).querySelector('.v2-thread-header');

    expect(header?.querySelector('.conv-title .conv-name .conv-text')?.textContent?.trim()).toBe(
      'general'
    );
    expect(header?.querySelector('scion-chat-header-status-badge.conv-agent-status')).toBeNull();
    expect(header?.querySelector('.conv-agent-context')).toBeNull();
    expect(header?.textContent).not.toContain('🤖');
  });

  it('omits status badge and breadcrumb for a user-to-user DM', () => {
    const el = document.createElement('scion-page-chat') as any;
    el.pageData = { user: { id: 'user-me' } };
    el.isMobileLayout = false;
    el.v2Conversation = {
      conversationKey: 'dm:user:user-2:user:user-me',
      projectId: '',
      projectSlug: '',
      threadName: '',
      defaultAgent: '',
      isDM: true,
      peerName: 'Ada Lovelace',
      peerId: 'user-2',
      peerKind: 'user',
    };
    const header = renderToFragment(el.renderV2Conversation()).querySelector('.v2-thread-header');

    expect(header?.querySelector('.conv-title .conv-name .conv-text')?.textContent?.trim()).toBe(
      'Ada Lovelace'
    );
    expect(header?.querySelector('.conv-title sl-icon[name="person"]')).not.toBeNull();
    expect(header?.querySelector('scion-chat-header-status-badge.conv-agent-status')).toBeNull();
    expect(header?.querySelector('.conv-agent-context')).toBeNull();
    expect(header?.textContent).not.toContain('🤖');
  });

  it('renders dedicated agent avatar immediately right of group conversation title at 36px on desktop followed by status badge', () => {
    const page = pageWithGroupConversation('preston-agent');
    page.v2AgentMembers[0].avatar = {
      family: 'pocket-bots',
      version: '1',
      body: 'pip',
      palette: 'jade',
    };
    const header = renderToFragment(page.renderV2Conversation()).querySelector('.v2-thread-header');

    expect(header?.classList.contains('compact')).toBe(false);
    const title = header?.querySelector('.conv-title');
    const convName = title?.querySelector('.conv-name');
    const avatar = title?.querySelector('scion-agent-avatar.conv-hero-avatar');
    const statusBadge = title?.querySelector('scion-chat-header-status-badge.conv-agent-status');
    expect(avatar).not.toBeNull();
    expect(statusBadge).not.toBeNull();
    expect(Array.from(title?.children ?? [])).toEqual([convName, avatar, statusBadge]);
    expect(avatar?.getAttribute('size')).toBe('36');
    expect(avatar?.getAttribute('state')).toBe('idle');
    expect(avatar?.getAttribute('placement')).toBe('conversation');
    expect(avatar?.hasAttribute('animated')).toBe(true);
    expect(avatar?.getAttribute('family')).toBe('pocket-bots');
    expect(avatar?.getAttribute('body')).toBe('pip');
    expect(avatar?.getAttribute('finish')).toBe('jade');
    expect(avatar?.getAttribute('phase-seed')).toBe('agent-1');

    const agentCrumb = header?.querySelector('a.conv-agent-crumb');
    expect(agentCrumb?.querySelector('scion-agent-avatar')).toBeNull();
    expect(agentCrumb?.querySelector('sl-icon')?.getAttribute('name')).toBe('robot');
    expect(agentCrumb?.querySelector('.conv-text')?.textContent?.trim()).toBe('preston-agent');
  });

  it('renders dedicated agent avatar immediately right of group conversation title at 42px in compact headers followed by icon-only status badge on row 1', () => {
    const page = pageWithGroupConversation('preston-agent');
    page.isMobileLayout = true;
    page.mobilePanel = 'center';
    page.v2AgentMembers[0].avatar = {
      family: 'pocket-bots',
      version: '1',
      body: 'rotor',
      palette: 'honey',
    };
    const header = renderToFragment(page.renderV2Conversation()).querySelector('.v2-thread-header');

    expect(header?.classList.contains('compact')).toBe(true);
    const title = header?.querySelector('.conv-title');
    const convName = title?.querySelector('.conv-name');
    const avatar = title?.querySelector('scion-agent-avatar.conv-hero-avatar');
    const statusBadge = title?.querySelector('scion-chat-header-status-badge.conv-agent-status');
    const context = header?.querySelector('.conv-agent-context');
    const breadcrumb = context?.querySelector('.conv-agent-breadcrumb');
    expect(avatar).not.toBeNull();
    expect(statusBadge).not.toBeNull();
    expect(statusBadge?.hasAttribute('icon-only')).toBe(true);
    expect(Array.from(title?.children ?? [])).toEqual([convName, avatar, statusBadge]);
    expect(Array.from(context?.children ?? [])).toEqual([breadcrumb]);
    expect(avatar?.getAttribute('size')).toBe('42');
    expect(avatar?.getAttribute('state')).toBe('idle');
    expect(avatar?.getAttribute('placement')).toBe('conversation');
    expect(avatar?.hasAttribute('animated')).toBe(true);

    const agentCrumb = header?.querySelector('a.conv-agent-crumb');
    expect(agentCrumb?.querySelector('scion-agent-avatar')).toBeNull();
    expect(agentCrumb?.querySelector('sl-icon')?.getAttribute('name')).toBe('robot');
  });

  it('orders agent DM avatar, agent slug, then activity badge at 56px on desktop and 44px in compact headers', () => {
    const avatarSpec = {
      family: 'pocket-bots',
      version: '1',
      body: 'pip',
      palette: 'sky',
    };

    // Desktop DM: 56px hero + peer name in .conv-name, followed by status badge in .conv-title; crumb has robot icon.
    const desktopPage = phonePageWithAgentDM('Coder One');
    desktopPage.isMobileLayout = false;
    desktopPage.v2AgentMembers[0].avatar = avatarSpec;
    const desktopHeader = renderToFragment(desktopPage.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    expect(desktopHeader?.classList.contains('compact')).toBe(false);
    const desktopTitle = desktopHeader?.querySelector('.conv-title');
    const desktopName = desktopTitle?.querySelector(':scope > .conv-name');
    const desktopAvatar = desktopName?.querySelector(
      ':scope > scion-agent-avatar.conv-hero-avatar'
    );
    const desktopText = desktopName?.querySelector(':scope > .conv-text');
    const desktopBadge = desktopTitle?.querySelector(
      ':scope > scion-chat-header-status-badge.conv-agent-status'
    );
    expect(Array.from(desktopName?.children ?? [])).toEqual([desktopAvatar, desktopText]);
    expect(Array.from(desktopTitle?.children ?? [])).toEqual([desktopName, desktopBadge]);
    expect(
      (desktopAvatar!.compareDocumentPosition(desktopText!) & Node.DOCUMENT_POSITION_FOLLOWING) !==
        0
    ).toBe(true);
    expect(
      (desktopText!.compareDocumentPosition(desktopBadge!) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0
    ).toBe(true);
    expect(desktopAvatar?.getAttribute('size')).toBe('56');
    expect(desktopAvatar?.getAttribute('state')).toBe('idle');
    expect(desktopAvatar?.hasAttribute('animated')).toBe(true);
    expect(desktopHeader?.querySelector('.conv-agent-crumb scion-agent-avatar')).toBeNull();
    expect(desktopHeader?.querySelector('.conv-agent-crumb sl-icon')?.getAttribute('name')).toBe(
      'robot'
    );

    // Compact DM (narrow phone / landscape / tablet): 44px hero + agent slug in .conv-name,
    // followed by icon-only status badge in .conv-title; no redundant avatar in .conv-agent-crumb.
    const compactPage = phonePageWithAgentDM('scion-tutor');
    compactPage.v2AgentMembers[0].avatar = avatarSpec;
    const compactHeader = renderToFragment(compactPage.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    expect(compactHeader?.classList.contains('compact')).toBe(true);
    const compactTitle = compactHeader?.querySelector('.conv-title');
    const compactName = compactTitle?.querySelector(':scope > .conv-name');
    const compactAvatar = compactName?.querySelector(
      ':scope > scion-agent-avatar.conv-hero-avatar'
    );
    const compactText = compactName?.querySelector(':scope > .conv-text');
    const compactBadge = compactTitle?.querySelector(
      ':scope > scion-chat-header-status-badge.conv-agent-status'
    );
    expect(Array.from(compactName?.children ?? [])).toEqual([compactAvatar, compactText]);
    expect(Array.from(compactTitle?.children ?? [])).toEqual([compactName, compactBadge]);
    expect(
      (compactAvatar!.compareDocumentPosition(compactText!) & Node.DOCUMENT_POSITION_FOLLOWING) !==
        0
    ).toBe(true);
    expect(
      (compactText!.compareDocumentPosition(compactBadge!) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0
    ).toBe(true);
    expect(compactAvatar?.getAttribute('size')).toBe('44');
    expect(compactAvatar?.getAttribute('state')).toBe('idle');
    expect(compactAvatar?.hasAttribute('animated')).toBe(true);
    expect(compactHeader?.querySelector('.conv-agent-crumb scion-agent-avatar')).toBeNull();
    expect(compactHeader?.querySelector('.conv-agent-crumb sl-icon')?.getAttribute('name')).toBe(
      'robot'
    );
  });

  it('folds agent DM toolbar actions into More at landscape phone and tablet widths while keeping wide desktop single-row', () => {
    const avatarSpec = {
      family: 'pocket-bots',
      version: '1',
      body: 'rotor',
      palette: 'plum',
    };

    // Landscape phone (~667px viewport -> ~635px content width, mobile layout).
    const landscapePhone = phonePageWithAgentDM('scion-tutor');
    landscapePhone.v2AgentMembers[0].avatar = avatarSpec;
    landscapePhone.headerWidth = 635;
    const landscapeHeader = renderToFragment(landscapePhone.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    expect(landscapeHeader?.classList.contains('compact')).toBe(true);
    const landscapeMoreIds = landscapePhone
      .headerMoreActions(landscapePhone.v2Conversation)
      .map((a: { id: string }) => a.id);
    expect(landscapeMoreIds).toContain('terminal');
    expect(landscapeMoreIds).toContain('graph');

    // Tablet center column (~540px between rail and members sidebar, desktop layout).
    const tablet = phonePageWithAgentDM('scion-tutor');
    tablet.isMobileLayout = false;
    tablet.v2AgentMembers[0].avatar = avatarSpec;
    tablet.headerWidth = 540;
    const tabletHeader = renderToFragment(tablet.renderV2Conversation()).querySelector(
      '.v2-thread-header'
    );
    expect(tabletHeader?.classList.contains('compact')).toBe(true);
    const tabletMoreIds = tablet
      .headerMoreActions(tablet.v2Conversation)
      .map((a: { id: string }) => a.id);
    expect(tabletMoreIds).toContain('terminal');
    expect(tabletMoreIds).toContain('graph');

    // Desktop 1280px center column (~748px content width, ~780px box width):
    // stays single-row with full toolbar even with web.decisions enabled.
    (window as unknown as { __SCION_FEATURES__?: Record<string, boolean> }).__SCION_FEATURES__ = {
      'web.decisions': true,
    };
    try {
      for (const width of [748, 780, 900]) {
        const desktop = phonePageWithAgentDM('scion-tutor');
        desktop.isMobileLayout = false;
        desktop.v2AgentMembers[0].avatar = avatarSpec;
        desktop.headerWidth = width;
        const desktopHeader = renderToFragment(desktop.renderV2Conversation()).querySelector(
          '.v2-thread-header'
        );
        expect(desktopHeader?.classList.contains('compact'), `width=${width}`).toBe(false);
        const desktopMoreIds = desktop
          .headerMoreActions(desktop.v2Conversation)
          .map((a: { id: string }) => a.id);
        expect(desktopMoreIds, `width=${width}`).not.toContain('terminal');
        expect(desktopMoreIds, `width=${width}`).not.toContain('graph');
      }
    } finally {
      delete (window as unknown as { __SCION_FEATURES__?: unknown }).__SCION_FEATURES__;
    }
  });
});

describe('phone conversation header — style contract', () => {
  it('truncates the agent breadcrumb before the conversation title and aligns it immediately left of actions', () => {
    const titleFlex = decl(rules.get('.conv-title'), 'flex') ?? '';
    const contextFlex = decl(rules.get('.conv-agent-context'), 'flex') ?? '';
    const titleShrink = Number(titleFlex.split(/\s+/)[1]);
    const contextShrink = Number(contextFlex.split(/\s+/)[1]);
    expect(contextShrink).toBeGreaterThan(titleShrink);
    expect(decl(rules.get('.conv-agent-context'), 'margin-left')).toBe('auto');
    expect(decl(rules.get('.conv-agent-context + .header-actions'), 'margin-left')).toBe('0');
  });

  it('keeps each title and breadcrumb segment to one line, cut with an ellipsis', () => {
    const base = rules.get('.conv-text');
    expect(decl(base, 'white-space')).toBe('nowrap');
    expect(decl(base, 'text-overflow')).toBe('ellipsis');
    expect(decl(base, 'overflow')).toBe('hidden');
    for (const [key, body] of rules) {
      if (!key.includes('.conv-text') || key === '.conv-text') continue;
      for (const prop of ['white-space', 'display', '-webkit-line-clamp', 'line-clamp']) {
        expect(decl(body, prop), `${key} overrides ${prop}`).toBeUndefined();
      }
    }
  });

  it('keeps the compact row rules minimal so header geometry stays stable', () => {
    expect(decl(rules.get('.header-more'), 'display')).toBe('inline-flex');
    const allowed: Record<string, string[]> = {
      '.v2-thread-header.compact': ['flex-wrap', 'row-gap'],
      '.v2-thread-header.compact .header-secondary': ['display'],
      '.v2-thread-header.compact .conv-title': ['flex'],
      '.v2-thread-header.compact .conv-agent-context': ['order', 'flex', 'margin-left'],
      '.v2-thread-header.compact .conv-agent-breadcrumb': ['font-size'],
      '.v2-thread-header.compact .conv-name': ['line-height'],
      '@media (max-width: 360px) .v2-thread-header.compact .conv-title:has(.conv-hero-avatar)': [
        'order',
        'flex',
      ],
      '@media (max-width: 360px) .v2-thread-header.compact .conv-agent-context': ['order'],
      '@media (max-width: 360px) .v2-thread-header.compact .conv-agent-context + .header-actions': [
        'margin-left',
      ],
    };
    const isCompact = (key: string): boolean => key.includes('.v2-thread-header.compact');
    const compactKeys = [...rules.keys()].filter(isCompact);
    expect(compactKeys.sort()).toEqual(Object.keys(allowed).sort());
    for (const key of compactKeys) {
      expect(props(rules.get(key)!).sort(), key).toEqual([...allowed[key]!].sort());
    }
    expect(decl(rules.get('.v2-thread-header.compact .conv-agent-breadcrumb'), 'font-size')).toBe(
      'var(--chat-fs-xs)'
    );
    expect(decl(rules.get('.v2-thread-header.compact .conv-name'), 'line-height')).toBe('1.3');
  });

  it('keeps the shared header padding and the baseline phone hit areas', () => {
    // One padding for the header in both states: the fold measures the
    // content box, so per-state inline padding would shift it.
    expect(decl(rules.get('.v2-thread-header'), 'padding')).toBe('0.5rem 1rem');
    const mobileHeaderKeys = [...rules.keys()].filter((key) =>
      key.startsWith(`${MOBILE} .v2-thread-header`)
    );
    expect(mobileHeaderKeys.sort()).toEqual(
      [
        `${MOBILE} .v2-thread-header sl-icon-button::part(base)`,
        `${MOBILE} .v2-thread-header sl-icon-button::part(base)::before`,
      ].sort()
    );
    // The native-size button with a hit area grown by an invisible overlay.
    const overlay = rules.get(`${MOBILE} .v2-thread-header sl-icon-button::part(base)::before`);
    expect(decl(overlay, 'inset')).toBe('-6px -2px');
  });

  it('makes no header rule depend on the keyboard state', () => {
    const keyboardTokens = /--scion-(kb|chat-kb|chat-tight)/;
    const headerRules = [...rules].filter(([key]) => key.includes('v2-thread-header'));
    expect(headerRules.length).toBeGreaterThan(0);
    for (const [key, body] of headerRules) {
      expect(body, key).not.toMatch(keyboardTokens);
    }
  });

  it('enables Hub-gated motion and active burst on DM and group conversation header avatars', () => {
    vi.useFakeTimers();
    const avatar = {
      family: 'pocket-bots',
      version: '1',
      body: 'fin',
      palette: 'sky',
    } as const;

    // Desktop DM peer hero in .conv-title (motion enabled by default)
    const dmDesktop = phonePageWithAgentDM('coord');
    dmDesktop.isMobileLayout = false;
    dmDesktop.v2AgentMembers[0].avatar = avatar;
    dmDesktop.v2AgentMembers[0].phase = 'running';
    dmDesktop.v2AgentMembers[0].activity = 'waiting_for_input';
    const dmDesktopHeader = renderToFragment(dmDesktop.renderV2Conversation());
    const dmDesktopAv = dmDesktopHeader.querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(dmDesktopAv).not.toBeNull();
    expect(dmDesktopAv.placement).toBe('conversation');
    expect(dmDesktopAv.state).toBe('waiting');
    expect(dmDesktopAv.animated).toBe(true);

    // Compact DM peer hero in .conv-title
    const dmCompact = phonePageWithAgentDM('coord');
    dmCompact.v2AgentMembers[0].avatar = avatar;
    dmCompact.v2AgentMembers[0].phase = 'suspended';
    dmCompact.v2AgentMembers[0].activity = 'idle';
    const dmCompactHeader = renderToFragment(dmCompact.renderV2Conversation());
    const dmCompactAv = dmCompactHeader.querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(dmCompactAv).not.toBeNull();
    expect(dmCompactAv.placement).toBe('conversation');
    expect(dmCompactAv.state).toBe('suspended');
    expect(dmCompactAv.animated).toBe(true);

    // Group conversation default agent hero (right of .conv-name inside .conv-title):
    // idle at rest while motion is enabled, enters 3s active burst on thinking -> executing
    // transition, then returns to idle.
    const groupPage = pageWithGroupConversation('preston-agent');
    groupPage.v2AgentMembers = [
      { ...groupPage.v2AgentMembers[0], avatar, phase: 'running', activity: 'thinking' },
    ];
    groupPage.checkHeaderAgentStateChanges();
    let groupAv = renderToFragment(groupPage.renderV2Conversation()).querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(groupAv).not.toBeNull();
    expect(groupAv.placement).toBe('conversation');
    expect(groupAv.state).toBe('idle');
    expect(groupAv.animated).toBe(true);

    groupPage.v2AgentMembers = [
      { ...groupPage.v2AgentMembers[0], phase: 'running', activity: 'executing' },
    ];
    groupPage.checkHeaderAgentStateChanges();
    groupAv = renderToFragment(groupPage.renderV2Conversation()).querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(groupAv.state).toBe('active');
    expect(groupAv.animated).toBe(true);

    // Disabling Hub agent_avatar_motion immediately turns motion off and degrades to static pose
    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'disabled',
    });
    groupPage._handleBrandingUpdated();
    groupAv = renderToFragment(groupPage.renderV2Conversation()).querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(groupAv.animated).toBe(false);
    expect(groupAv.state).toBe('active');

    // Re-enabling motion resumes animated mode; after 3s the burst expires back to idle
    applyBranding({
      name: 'Scion',
      shortName: 'Scion',
      attribution: 'shown',
      themeColor: '#3b82f6',
      agentAvatars: 'pocket-bots',
      agentAvatarMotion: 'enabled',
    });
    groupPage._handleBrandingUpdated();
    vi.advanceTimersByTime(3100);
    groupAv = renderToFragment(groupPage.renderV2Conversation()).querySelector(
      '.conv-title scion-agent-avatar.conv-hero-avatar'
    ) as HTMLElement & { state: string; animated: boolean; placement: string };
    expect(groupAv.animated).toBe(true);
    expect(groupAv.state).toBe('idle');
  });
});
