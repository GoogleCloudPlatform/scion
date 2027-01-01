// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

/**
 * An agent DM on a phone. Its header carries the most actions of any
 * conversation, so in a narrow header everything but search and members
 * folds into a More menu (an action sheet on a phone), and the project
 * breadcrumb and the agent name each truncate to one line. The "Promote DM
 * to Thread" dialog opened from that menu must fit inside the app frame,
 * its text field must not trigger iOS focus zoom (16px or larger), and
 * nothing may run off the side.
 */

import { test, expect, type Locator, type Page } from '@playwright/test';
import { openChatRail, openGeneralThread, currentPanel } from './fixture.js';
import { AGENT_MEMBER_ID, PROJECT_A } from './mock-api.js';
import { assertNoHorizontalOverflow } from './helpers.js';

const LONG_AGENT_NAME = 'Coder One, the agent with an exceptionally long display name';

const TEST_AVATAR = {
  family: 'pocket-bots',
  version: '1',
  body: 'rotor',
  palette: 'plum',
};

/**
 * Open a DM with the fixture agent from the project's members list, so the
 * DM carries the project and its header shows the project breadcrumb.
 */
async function openAgentDM(
  page: Page,
  peerName = 'Coder One',
  avatar?: Record<string, unknown>,
  agentOverrides?: Record<string, unknown>
): Promise<void> {
  await openChatRail(page, async (p) => {
    await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/members/, (route) =>
      route.fulfill({
        json: {
          humans: [],
          agents: [
            {
              id: AGENT_MEMBER_ID,
              kind: 'agent',
              displayName: peerName,
              slug: 'coder-one',
              phase: 'running',
              activity: 'working',
              ...(avatar ? { avatar } : {}),
              ...(agentOverrides ?? {}),
            },
          ],
        },
      })
    );
  });
  await openGeneralThread(page);
  const phone = (page.viewportSize()?.width ?? 0) <= 768;
  if (phone) {
    await page.locator('.mobile-members').click();
    await expect(page.locator('.v2-panels')).toHaveAttribute('data-panel', 'right');
  }
  await page.locator('scion-chat-members .member-item', { hasText: peerName }).first().click();
  await expect(page.locator('.v2-thread-header .conv-name')).toHaveAttribute('title', peerName, {
    timeout: 15_000,
  });
  await expect(page.locator('.v2-thread-header .conv-crumb')).toHaveAttribute(
    'title',
    PROJECT_A.slug
  );
  if (phone) {
    expect(await currentPanel(page)).toBe('center');
  }
  // Let the panel slide back to the conversation before anything measures.
  await page.waitForTimeout(400);
}

const openSheet = (page: Page) => page.locator('scion-action-sheet[open]');

/** Open the header's More menu as an action sheet and choose `label`. */
async function chooseFromMoreSheet(page: Page, label: string): Promise<void> {
  await page.getByRole('button', { name: 'More actions' }).click();
  const sheet = openSheet(page);
  await expect(sheet).toHaveCount(1);
  await sheet.locator('.item', { hasText: label }).click();
}

/** Geometry of the open dialog's panel, body and text field, in CSS px. */
async function measureDialog(page: Page) {
  return page.evaluate(() => {
    const find = (root: ParentNode, selector: string): Element | null => {
      const hit = root.querySelector(selector);
      if (hit) return hit;
      for (const el of root.querySelectorAll('*')) {
        if (el.shadowRoot) {
          const nested = find(el.shadowRoot, selector);
          if (nested) return nested;
        }
      }
      return null;
    };
    const dialog = find(document, 'sl-dialog[label="Promote DM to Thread"]')!;
    const panel = dialog.shadowRoot!.querySelector('[part~="panel"]')!;
    const input = dialog.querySelector('sl-input')!.shadowRoot!.querySelector('input')!;
    // The frame height in px: the custom property can hold a dvh length.
    const probe = document.createElement('div');
    probe.style.cssText = 'position: fixed; top: 0; height: var(--scion-app-height, 100dvh);';
    document.body.appendChild(probe);
    const frame = probe.getBoundingClientRect().height;
    probe.remove();
    const p = panel.getBoundingClientRect();
    const descendants = [...dialog.querySelectorAll('*'), panel, ...panel.querySelectorAll('*')];
    const maxRight = Math.max(...descendants.map((el) => el.getBoundingClientRect().right));
    return {
      frame,
      innerWidth: window.innerWidth,
      panelTop: p.top,
      panelBottom: p.bottom,
      panelLeft: p.left,
      panelRight: p.right,
      maxRight,
      inputFontSize: parseFloat(getComputedStyle(input).fontSize),
    };
  });
}

test.describe('promote DM to thread dialog', () => {
  test.beforeEach(({ page: _page }, testInfo) => {
    test.skip(testInfo.project.name === 'desktop-1440', 'phone layout');
  });

  test('fits the frame, with a 16px field and no overflow', async ({ page }) => {
    await openAgentDM(page);
    await chooseFromMoreSheet(page, 'Promote to thread');
    const dialog = page.locator('sl-dialog[label="Promote DM to Thread"]');
    await expect(dialog).toHaveAttribute('open', '');
    // Let the open animation finish before measuring.
    await page.waitForTimeout(400);

    const m = await measureDialog(page);
    expect(m.panelTop, 'panel top inside the frame').toBeGreaterThanOrEqual(0);
    expect(m.panelBottom, 'panel bottom inside the frame').toBeLessThanOrEqual(m.frame + 0.5);
    expect(m.panelLeft, 'panel left inside the viewport').toBeGreaterThanOrEqual(0);
    expect(m.panelRight, 'panel right inside the viewport').toBeLessThanOrEqual(m.innerWidth + 0.5);
    expect(m.maxRight, 'no dialog content past the right edge').toBeLessThanOrEqual(
      m.innerWidth + 0.5
    );
    expect(m.inputFontSize, 'thread name field is 16px or larger').toBeGreaterThanOrEqual(16);

    // The action buttons are reachable.
    await expect(dialog.getByRole('button', { name: 'Promote' })).toBeInViewport();
    await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeInViewport();
    await assertNoHorizontalOverflow(page);
  });

  test('still fits when the keyboard shrinks the frame', async ({ page }) => {
    await openAgentDM(page);
    await chooseFromMoreSheet(page, 'Promote to thread');
    const dialog = page.locator('sl-dialog[label="Promote DM to Thread"]');
    await expect(dialog).toHaveAttribute('open', '');
    // What client/viewport.ts does while the keyboard is open.
    const vh = page.viewportSize()?.height ?? 812;
    const frame = Math.max(260, vh - 300);
    await page.evaluate((px) => {
      document.documentElement.style.setProperty('--scion-app-height', `${px}px`);
    }, frame);
    await page.waitForTimeout(400);
    const m = await measureDialog(page);
    expect(m.frame).toBe(frame);
    expect(m.panelTop, 'panel top inside the frame').toBeGreaterThanOrEqual(0);
    expect(m.panelBottom, 'panel bottom inside the shrunken frame').toBeLessThanOrEqual(
      frame + 0.5
    );
  });
});

/** Geometry of the conversation header, its title, right-hand agent context and visible buttons. */
async function measureHeader(page: Page) {
  return page.locator('.v2-thread-header').evaluate((header) => {
    const line = (selector: string) => {
      const el = header.querySelector<HTMLElement>(selector);
      if (!el) return null;
      const cs = getComputedStyle(el);
      const rect = el.getBoundingClientRect();
      return {
        left: rect.left,
        right: rect.right,
        width: rect.width,
        height: rect.height,
        clientWidth: el.clientWidth,
        scrollWidth: el.scrollWidth,
        fontSize: parseFloat(cs.fontSize),
        truncated: el.clientWidth > 0 && el.scrollWidth > el.clientWidth,
        textOverflow: cs.textOverflow,
      };
    };
    const titleBox = header.querySelector<HTMLElement>('.conv-title');
    const contextBox = header.querySelector<HTMLElement>('.conv-agent-context');
    const actions = header.querySelector<HTMLElement>('.header-actions')!;
    const buttons = [...header.querySelectorAll<HTMLElement>('sl-icon-button')]
      .filter((b) => b.getClientRects().length > 0)
      .map((b) => {
        const r = b.getBoundingClientRect();
        return { label: b.getAttribute('label') ?? '', left: r.left, right: r.right };
      });
    const h = header.getBoundingClientRect();
    const headerCs = getComputedStyle(header);
    const a = actions.getBoundingClientRect();
    const statusBadgeEl = header.querySelector<HTMLElement>(
      'scion-chat-header-status-badge.conv-agent-status'
    );
    const statusBadgeInner =
      statusBadgeEl?.shadowRoot?.querySelector<HTMLElement>('.badge') ?? null;
    const statusLabelEl = statusBadgeInner?.querySelector<HTMLElement>('.label') ?? null;
    const statusLabelRect = statusLabelEl?.getBoundingClientRect() ?? null;
    const statusLabelCs = statusLabelEl ? getComputedStyle(statusLabelEl) : null;
    const groupAvatarEl = header.querySelector<HTMLElement>(
      '.conv-title > scion-agent-avatar.conv-hero-avatar'
    );
    const dmAvatarEl = header.querySelector<HTMLElement>(
      '.conv-title .conv-name > scion-agent-avatar.conv-hero-avatar'
    );
    const statusRect = statusBadgeEl?.getBoundingClientRect() ?? null;
    const groupAvatarRect = groupAvatarEl?.getBoundingClientRect() ?? null;
    const dmAvatarRect = dmAvatarEl?.getBoundingClientRect() ?? null;
    const nameTextEl = header.querySelector<HTMLElement>('.conv-name .conv-text');
    const dmOrder =
      dmAvatarEl && nameTextEl && statusBadgeEl
        ? Boolean(
            dmAvatarEl.compareDocumentPosition(nameTextEl) & Node.DOCUMENT_POSITION_FOLLOWING
          ) &&
          Boolean(
            nameTextEl.compareDocumentPosition(statusBadgeEl) & Node.DOCUMENT_POSITION_FOLLOWING
          )
        : null;
    return {
      compact: header.classList.contains('compact'),
      height: h.height,
      top: h.top,
      bottom: h.bottom,
      left: h.left,
      right: h.right,
      dmOrder,
      paddingLeft: parseFloat(headerCs.paddingLeft),
      paddingRight: parseFloat(headerCs.paddingRight),
      contentWidth: h.width - parseFloat(headerCs.paddingLeft) - parseFloat(headerCs.paddingRight),
      innerWidth: window.innerWidth,
      titleWidth: titleBox ? titleBox.getBoundingClientRect().width : null,
      titleTop: titleBox ? titleBox.getBoundingClientRect().top : null,
      titleRight: titleBox ? titleBox.getBoundingClientRect().right : null,
      contextLeft: contextBox ? contextBox.getBoundingClientRect().left : null,
      contextRight: contextBox ? contextBox.getBoundingClientRect().right : null,
      contextTop: contextBox ? contextBox.getBoundingClientRect().top : null,
      actionsLeft: a.left,
      actionsRight: a.right,
      actionsBottom: a.bottom,
      actionsWidth: a.width,
      statusBadge:
        statusBadgeEl && statusRect
          ? {
              status: statusBadgeEl.getAttribute('status'),
              iconOnly: statusBadgeInner?.classList.contains('icon-only') ?? false,
              role: statusBadgeInner?.getAttribute('role') ?? null,
              ariaLabel: statusBadgeInner?.getAttribute('aria-label') ?? null,
              labelText: statusLabelEl?.textContent?.trim() ?? null,
              labelWidth: statusLabelRect?.width ?? 0,
              labelHeight: statusLabelRect?.height ?? 0,
              labelTruncated: statusLabelEl
                ? statusLabelEl.clientWidth > 0 &&
                  statusLabelEl.scrollWidth > statusLabelEl.clientWidth
                : false,
              labelTextOverflow: statusLabelCs?.textOverflow ?? null,
              labelOverflow: statusLabelCs?.overflow ?? null,
              width: statusRect.width,
              height: statusRect.height,
              left: statusRect.left,
              right: statusRect.right,
              top: statusRect.top,
              bottom: statusRect.bottom,
            }
          : null,
      dmAvatar:
        dmAvatarEl && dmAvatarRect
          ? {
              size: dmAvatarEl.getAttribute('size'),
              left: dmAvatarRect.left,
              right: dmAvatarRect.right,
              top: dmAvatarRect.top,
              bottom: dmAvatarRect.bottom,
              width: dmAvatarRect.width,
              height: dmAvatarRect.height,
            }
          : null,
      groupAvatar:
        groupAvatarEl && groupAvatarRect
          ? {
              size: groupAvatarEl.getAttribute('size'),
              left: groupAvatarRect.left,
              right: groupAvatarRect.right,
              top: groupAvatarRect.top,
              bottom: groupAvatarRect.bottom,
              width: groupAvatarRect.width,
              height: groupAvatarRect.height,
            }
          : null,
      breadcrumbLeft:
        header.querySelector('.conv-agent-breadcrumb')?.getBoundingClientRect().left ?? null,
      hasEmoji: Boolean(header.textContent?.includes('🤖')),
      projectHref:
        header.querySelector<HTMLAnchorElement>('a.conv-crumb')?.getAttribute('href') ?? null,
      agentHref:
        header.querySelector<HTMLAnchorElement>('a.conv-agent-crumb')?.getAttribute('href') ?? null,
      folderIcon: header.querySelector('.conv-crumb sl-icon')?.getAttribute('name') ?? null,
      robotIcon: header.querySelector('.conv-agent-crumb sl-icon')?.getAttribute('name') ?? null,
      crumb: line('.conv-crumb .conv-text'),
      agentCrumb: line('.conv-agent-crumb .conv-text'),
      name: line('.conv-name .conv-text'),
      actionsOverflowX: getComputedStyle(actions).overflowX,
      buttons,
    };
  });
}

/** One title line: a single line of text, cut with an ellipsis if too long. */
function expectOneLine(
  line: Awaited<ReturnType<typeof measureHeader>>['crumb'],
  what: string
): void {
  expect(line, `${what} is rendered`).not.toBeNull();
  expect(line!.width, `${what} has positive visible width`).toBeGreaterThan(0);
  expect(line!.clientWidth, `${what} has positive clientWidth`).toBeGreaterThan(0);
  expect(line!.height, `${what} stays on one line`).toBeLessThan(line!.fontSize * 1.75);
  expect(line!.textOverflow, `${what} truncates with an ellipsis`).toBe('ellipsis');
}

test.describe('agent DM header', () => {
  test.beforeEach(({ page: _page }, testInfo) => {
    test.skip(testInfo.project.name === 'desktop-1440', 'phone layout');
  });

  for (const [what, peerName] of [
    ['a short name', 'Coder One'],
    ['a long name', LONG_AGENT_NAME],
  ] as const) {
    test(`stays one compact row with ${what}, with every button on screen`, async ({ page }) => {
      await openAgentDM(page, peerName);
      const m = await measureHeader(page);
      const viewportWidth = page.viewportSize()?.width ?? 0;
      if (viewportWidth >= 375) {
        expect(m.height, 'header height').toBeLessThanOrEqual(76);
      } else {
        expect(m.height, 'ultra-narrow wrapped header height').toBeLessThanOrEqual(112);
      }
      expectOneLine(m.name, 'the agent name');
      expect(m.name!.width, 'agent name has readable width').toBeGreaterThanOrEqual(24);
      expectOneLine(m.crumb, 'the project breadcrumb');
      expect(m.statusBadge?.status, 'agent status badge rendered').toBe('working');
      expect(m.statusBadge?.iconOnly, 'agent status badge is icon-only').toBe(true);
      expect(m.statusBadge?.width, 'icon-only badge is 24px wide').toBe(24);
      expect(m.statusBadge?.height, 'icon-only badge is 24px tall').toBe(24);
      expect(
        m.statusBadge!.left,
        'compact DM status badge sits immediately right of the agent name on row 1'
      ).toBeGreaterThanOrEqual(m.name!.right - 0.5);
      expect(
        m.statusBadge!.left - m.name!.right,
        'compact DM status badge is adjacent to the agent name'
      ).toBeLessThanOrEqual(16);
      expect(
        m.statusBadge!.right,
        'compact DM status badge stays inside the header'
      ).toBeLessThanOrEqual(m.right + 0.5);
      expect(
        m.statusBadge!.right,
        'compact DM status badge does not overlap header actions'
      ).toBeLessThanOrEqual(m.actionsLeft + 0.5);
      expect(
        m.statusBadge!.bottom,
        'compact DM status badge sits above the wrapped breadcrumb row'
      ).toBeLessThanOrEqual(m.contextTop! + 0.5);
      if (peerName === LONG_AGENT_NAME) {
        expect(m.name!.truncated, 'long agent name truncates with ellipsis').toBe(true);
      }
      expect(m.hasEmoji, 'no standalone robot emoji in the header').toBe(false);
      expect(m.projectHref, 'project breadcrumb links to project overview').toBe(
        `/projects/${PROJECT_A.id}`
      );
      expect(m.agentHref, 'agent breadcrumb links to agent detail').toBe(
        `/agents/${AGENT_MEMBER_ID}`
      );
      expect(m.folderIcon, 'project breadcrumb uses folder icon').toBe('folder');
      expect(m.robotIcon, 'agent breadcrumb uses robot icon').toBe('robot');
      expect(m.contextRight, 'agent context stays inside the header').toBeLessThanOrEqual(
        m.right + 0.5
      );
      expect(m.crumb!.truncated, 'the long project slug is cut short').toBe(true);
      expect(m.actionsOverflowX, 'the actions row is not a sideways scroller').toBe('visible');
      for (const b of m.buttons) {
        expect(b.left, `${b.label} starts inside the header`).toBeGreaterThanOrEqual(m.left - 0.5);
        expect(b.right, `${b.label} ends on screen`).toBeLessThanOrEqual(m.innerWidth + 0.5);
      }
      expect(m.buttons.map((b) => b.label)).toEqual(['Back', 'More actions', 'Members']);
      await assertNoHorizontalOverflow(page);
    });
  }

  test('the composer destination chip keeps a long name to one line', async ({ page }) => {
    await openAgentDM(page, LONG_AGENT_NAME);
    const chip = page.locator('scion-chat-composer .destination-chip');
    await expect(chip).toBeVisible();
    const m = await chip.evaluate((el) => {
      const name = el.querySelector('.agent-name') as HTMLElement;
      const box = el.getBoundingClientRect();
      const cs = getComputedStyle(name);
      return {
        height: name.getBoundingClientRect().height,
        lineHeight: parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.5,
        truncated: name.scrollWidth > name.clientWidth,
        title: name.getAttribute('title'),
        right: box.right,
        innerWidth: window.innerWidth,
      };
    });
    expect(m.height, 'the name is one line').toBeLessThan(m.lineHeight * 1.5);
    expect(m.truncated, 'the long name is cut short').toBe(true);
    expect(m.title, 'the full name is in the title').toBe(`@${LONG_AGENT_NAME}`);
    expect(m.right, 'the chip ends on screen').toBeLessThanOrEqual(m.innerWidth + 0.5);
  });

  test('the More sheet offers the folded actions, and members is one tap away', async ({
    page,
  }) => {
    await openAgentDM(page);
    await page.getByRole('button', { name: 'More actions' }).click();
    const sheet = openSheet(page);
    await expect(sheet).toHaveCount(1);
    const labels = (await sheet.locator('.item .label').allTextContents()).map((l) => l.trim());
    expect(labels[0], 'Search messages is the first item in More on compact').toBe(
      'Search messages'
    );
    for (const label of [
      'Search messages',
      'Open terminal',
      'Density: Dense',
      'Density: Comfortable',
      'Density: Expanded',
      'Promote to thread',
      'Mute conversation',
      'Chime on',
      'Download as Markdown',
      'Print / Save as PDF',
      'Copy to clipboard',
    ]) {
      expect(labels.map((l) => l.replace('Chime off', 'Chime on'))).toContain(label);
    }
    await sheet.locator('.cancel').click();
    await expect(openSheet(page)).toHaveCount(0);

    const members = page.locator('.mobile-members');
    await expect(members).toBeInViewport();
    await members.click();
    await expect(page.locator('.v2-panels')).toHaveAttribute('data-panel', 'right');
  });

  test('closing the More sheet returns focus to the More button', async ({ page }) => {
    await openAgentDM(page);
    /** The focused element, followed down through the shadow roots, and the hosts above it. */
    const focusPath = () =>
      page.evaluate(() => {
        let el = document.activeElement;
        while (el?.shadowRoot?.activeElement) el = el.shadowRoot.activeElement;
        const path: string[] = [];
        for (let n: Node | null = el; n; ) {
          if (n instanceof Element) path.push(`${n.localName}.${[...n.classList].join('.')}`);
          n = n instanceof ShadowRoot ? n.host : n.parentNode;
        }
        return path;
      });
    const more = page.getByRole('button', { name: 'More actions' });
    await more.focus();
    await page.keyboard.press('Enter');
    await expect(openSheet(page)).toHaveCount(1);
    await page.keyboard.press('Escape');
    await expect(openSheet(page)).toHaveCount(0);
    await expect
      .poll(async () => (await focusPath()).some((n) => n.includes('header-more')))
      .toBe(true);

    // With the composer focused, opening the sheet still lowers the keyboard.
    const input = page.locator('scion-chat-composer textarea').first();
    await input.focus();
    await more.click();
    await expect(openSheet(page)).toHaveCount(1);
    expect((await focusPath())[0], 'the composer gave up focus').not.toMatch(/^textarea/);
  });

  test('a sheet action runs: Mute flips the conversation to muted', async ({ page }) => {
    await page.route('**/api/v1/chat/conversations/*/mute', (route) =>
      route.fulfill({ json: { muted: true } })
    );
    await openAgentDM(page);
    await chooseFromMoreSheet(page, 'Mute conversation');
    await expect(openSheet(page)).toHaveCount(0);
    await page.getByRole('button', { name: 'More actions' }).click();
    await expect(openSheet(page).locator('.item', { hasText: 'Unmute conversation' })).toHaveCount(
      1
    );
  });

  test('renders agent avatar to the left of the agent slug at 44px without duplicating it in the breadcrumb', async ({
    page,
  }) => {
    await openAgentDM(page, 'scion-tutor', TEST_AVATAR);
    const geom = await page.locator('.v2-thread-header').evaluate((header) => {
      const titleAvatar = header.querySelector<HTMLElement>(
        '.conv-title .conv-name > scion-agent-avatar.conv-hero-avatar'
      );
      const nameText = header.querySelector<HTMLElement>('.conv-title .conv-name > .conv-text');
      const crumbAvatar = header.querySelector('.conv-agent-crumb scion-agent-avatar');
      const crumbRobot = header.querySelector('.conv-agent-crumb sl-icon')?.getAttribute('name');
      const avatarBox = titleAvatar?.getBoundingClientRect();
      const nameBox = nameText?.getBoundingClientRect();
      return {
        compact: header.classList.contains('compact'),
        avatarSize: titleAvatar?.getAttribute('size') ?? null,
        avatarRect: avatarBox
          ? {
              left: avatarBox.left,
              right: avatarBox.right,
              width: avatarBox.width,
              height: avatarBox.height,
            }
          : null,
        nameRect: nameBox
          ? {
              left: nameBox.left,
              right: nameBox.right,
              width: nameBox.width,
              height: nameBox.height,
            }
          : null,
        hasCrumbAvatar: Boolean(crumbAvatar),
        crumbRobot: crumbRobot ?? null,
      };
    });
    expect(geom.compact).toBe(true);
    expect(geom.avatarSize).toBe('44');
    expect(geom.avatarRect).not.toBeNull();
    expect(geom.nameRect).not.toBeNull();
    expect(geom.avatarRect!.right, 'avatar sits to the left of the agent slug').toBeLessThanOrEqual(
      geom.nameRect!.left + 0.5
    );
    expect(geom.hasCrumbAvatar, 'breadcrumb does not duplicate the avatar').toBe(false);
    expect(geom.crumbRobot, 'breadcrumb keeps the robot icon').toBe('robot');
    await assertNoHorizontalOverflow(page);
  });

  test('renders group default-agent avatar at 42px beside the thread title on mobile', async ({
    page,
  }) => {
    await openChatRail(page, async (p) => {
      await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/threads/, async (route) => {
        await route.fulfill({
          json: {
            threads: [
              {
                id: 'thread-01',
                name: 'general',
                isGeneral: true,
                pinned: false,
                hasUnread: false,
                hasUnreadMention: false,
                defaultAgent: 'coder-one',
              },
            ],
          },
        });
      });
      await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/members/, (route) =>
        route.fulfill({
          json: {
            humans: [],
            agents: [
              {
                id: AGENT_MEMBER_ID,
                kind: 'agent',
                displayName: 'Coder One',
                slug: 'coder-one',
                phase: 'running',
                activity: 'working',
                avatar: TEST_AVATAR,
              },
            ],
          },
        })
      );
      await p.route(/\/api\/v1\/chat\/topics\//, (route) =>
        route.fulfill({ json: { id: 'thread-01', name: 'general', defaultAgent: 'coder-one' } })
      );
    });
    await openGeneralThread(page);
    const avatar = page.locator(
      '.v2-thread-header .conv-title scion-agent-avatar.conv-hero-avatar'
    );
    await expect(avatar).toBeVisible({ timeout: 15_000 });
    await expect(avatar).toHaveAttribute('size', '42');
    const m = await measureHeader(page);
    expectOneLine(m.name, 'group conversation title');
    expect(m.name!.width, 'short group title (#general) stays readable').toBeGreaterThanOrEqual(24);
    expect(m.statusBadge?.status, 'group status badge rendered').toBe('working');
    expect(m.statusBadge?.iconOnly, 'group status badge is icon-only').toBe(true);
    expect(m.statusBadge?.width, 'group icon-only badge is 24px wide').toBe(24);
    expect(
      m.statusBadge!.left,
      'compact group status badge sits immediately right of the group avatar on row 1'
    ).toBeGreaterThanOrEqual(m.groupAvatar!.right - 0.5);
    expect(
      m.statusBadge!.left - m.groupAvatar!.right,
      'compact group status badge is adjacent to the group avatar'
    ).toBeLessThanOrEqual(16);
    await assertNoHorizontalOverflow(page);
  });
});

/*
 * Phone landscape within the mobile single-column breakpoint (667x375):
 * the header must stay compact so secondary toolbar icons fold into the
 * More menu and the agent name renders untruncated.
 */
test.describe('agent DM header in mobile landscape (667x375)', () => {
  test.use({ viewport: { width: 667, height: 375 }, isMobile: true, hasTouch: true });

  test('folds secondary toolbar icons into More so the agent slug is not truncated', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'chromium-390', 'the viewport is fixed by this test');
    await openAgentDM(page, 'scion-tutor', TEST_AVATAR);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the agent name');
    expect(m.name!.truncated, 'agent slug is not truncated in mobile landscape').toBe(false);
    expect(m.buttons.map((b) => b.label)).toEqual(['Back', 'More actions', 'Members']);
    await page.getByRole('button', { name: 'More actions' }).click();
    const sheet = openSheet(page);
    await expect(sheet).toHaveCount(1);
    const labels = (await sheet.locator('.item .label').allTextContents()).map((l) => l.trim());
    expect(labels[0]).toBe('Search messages');
    expect(labels).toContain('Open terminal');
    expect(labels).toContain('Open in graph');
    await sheet.locator('.cancel').click();
    await assertNoHorizontalOverflow(page);
  });
});

/*
 * Tablet landscape (1024x768) 3-column layout: the centre column is narrower
 * than desktop, so secondary actions fold into More and the agent name stays
 * untruncated.
 */
test.describe('agent DM header on tablet landscape (1024x768)', () => {
  test.use({ viewport: { width: 1024, height: 768 } });

  test('folds secondary toolbar icons into More so the agent slug is not truncated', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the viewport is fixed by this test');
    await openAgentDM(page, 'scion-tutor', TEST_AVATAR);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the agent name');
    expect(m.name!.truncated, 'agent slug is not truncated on tablet landscape').toBe(false);
    expect(m.buttons.map((b) => b.label)).toEqual(['More actions', 'Show/Hide members']);
    for (const b of m.buttons) {
      expect(b.right, `${b.label} ends inside the centre column`).toBeLessThanOrEqual(
        m.right + 0.5
      );
    }
    await page.getByRole('button', { name: 'More actions' }).click();
    const menu = page.locator('sl-dropdown.header-more sl-menu');
    await expect(menu).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: 'Search messages' })).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: 'Open terminal' })).toBeVisible();
    await expect(menu.getByRole('menuitem', { name: 'Open in graph' })).toBeVisible();
    await page.keyboard.press('Escape');
  });
});

/*
 * Standard 1280x800 desktop 3-column layout: an agent DM with an avatar
 * keeps the full single-row toolbar (non-compact) without folding terminal
 * or graph into the More menu.
 */
test.describe('agent DM header on 1280x800 desktop', () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test('stays non-compact with full single-row toolbar when agent has an avatar', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the viewport is fixed by this test');
    await openAgentDM(page, 'scion-tutor', TEST_AVATAR);
    const compact = await page
      .locator('.v2-thread-header')
      .evaluate((el) => el.classList.contains('compact'));
    expect(compact, '1280x800 desktop header stays non-compact').toBe(false);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the agent name');
    expect(m.name!.truncated, 'agent slug is not truncated on 1280x800 desktop').toBe(false);
    expect(m.buttons.map((b) => b.label)).toEqual([
      'Open terminal',
      'Open in graph',
      'Search messages',
      'More actions',
      'Show/Hide members',
    ]);
    for (const b of m.buttons) {
      expect(b.right, `${b.label} ends inside the header`).toBeLessThanOrEqual(m.right + 0.5);
    }

    // Even with a much longer project breadcrumb slug (wider overflow than
    // default font metrics), the breadcrumb absorbs the overflow and the
    // agent slug still loses zero pixels.
    await page.locator('.v2-thread-header .conv-crumb .conv-text').evaluate((el) => {
      el.textContent =
        'an-extraordinarily-long-project-slug-to-stress-flexbox-overflow-across-font-metrics-0123456789';
    });
    const stressed = await measureHeader(page);
    expect(
      stressed.name!.truncated,
      'agent slug stays untruncated under heavy breadcrumb overflow'
    ).toBe(false);
    expect(stressed.crumb!.truncated, 'long project breadcrumb absorbs the overflow').toBe(true);
  });

  test('still ellipsizes a very long agent name without pushing buttons off-screen', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the viewport is fixed by this test');
    await openAgentDM(page, LONG_AGENT_NAME, TEST_AVATAR);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the agent name');
    expect(m.name!.truncated, 'very long agent name truncates with ellipsis').toBe(true);
    for (const b of m.buttons) {
      expect(b.right, `${b.label} ends inside the header`).toBeLessThanOrEqual(m.right + 0.5);
    }
  });
});

/*
 * A landscape phone is wider than the mobile breakpoint, so the header sits
 * in the centre column between the rail and the members tray, a column no
 * wider than a portrait phone. The viewport is set here, so one Chromium
 * project is enough.
 */
test.describe('agent DM header in touch landscape (844x390)', () => {
  test.use({ viewport: { width: 844, height: 390 }, isMobile: true, hasTouch: true });

  test('the actions fit the centre column and the folded ones are in More', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'chromium-390', 'the viewport is fixed by this test');
    await openAgentDM(page, LONG_AGENT_NAME);
    const m = await measureHeader(page);
    expect(m.height, 'header height').toBeLessThanOrEqual(76);
    expectOneLine(m.crumb, 'the project breadcrumb');
    expectOneLine(m.name, 'the agent name');
    for (const b of m.buttons) {
      expect(b.right, `${b.label} ends inside the centre column`).toBeLessThanOrEqual(
        m.right + 0.5
      );
    }
    expect(m.buttons.map((b) => b.label)).toEqual(['More actions', 'Show/Hide members']);

    const more = page.getByRole('button', { name: 'More actions' });
    const trigger = await more.boundingBox();
    expect(trigger, 'the More button has a box').not.toBeNull();
    await more.click();
    const menu = page.locator('sl-dropdown.header-more sl-menu');
    await expect(menu).toBeVisible();
    // Nine items are taller than the frame: the menu fits below the header
    // and scrolls, so the last item is still reachable.
    await expect(async () => {
      const box = await menu.boundingBox();
      expect(box, 'the menu has a box').not.toBeNull();
      expect(box!.y, 'the menu opens below its button').toBeGreaterThanOrEqual(
        trigger!.y + trigger!.height - 1
      );
      expect(box!.y + box!.height, 'the menu ends inside the frame').toBeLessThanOrEqual(390.5);
    }).toPass({ timeout: 5_000 });
    const last = menu.getByRole('menuitem', { name: 'Copy to clipboard' });
    await last.scrollIntoViewIfNeeded();
    await expect(last).toBeInViewport();
    await expect(menu.getByRole('menuitem', { name: /^Chime (on|off)$/ })).toBeVisible();
    await menu.getByRole('menuitem', { name: 'Promote to thread' }).click();
    await expect(page.locator('sl-dialog[label="Promote DM to Thread"]')).toHaveAttribute(
      'open',
      ''
    );
  });
  test('a modified or middle click on a folded link opens it in a new tab', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'chromium-390', 'the viewport is fixed by this test');
    await openAgentDM(page);
    const before = page.url();
    const more = page.getByRole('button', { name: 'More actions' });
    const menu = page.locator('sl-dropdown.header-more sl-menu');
    const cases: Array<[string, Parameters<Locator['click']>[0], RegExp]> = [
      ['Open terminal', { modifiers: ['ControlOrMeta'] }, /\/terminals?\b/],
      ['Open in graph', { button: 'middle' }, /\/agents\/graph\?/],
    ];
    for (const [label, click, path] of cases) {
      await more.click();
      await expect(menu).toBeVisible();
      const popup = page.context().waitForEvent('page');
      await menu.getByRole('menuitem', { name: label }).click(click);
      const tab = await popup;
      await tab.waitForURL(path);
      expect(
        await tab.evaluate((): unknown => window.opener),
        'opened without an opener'
      ).toBeNull();
      await tab.close();
      expect(page.url(), 'this tab stays on the conversation').toBe(before);
      await expect(menu).toBeHidden();
    }

    // An Alt-click is left to the browser: no new tab, and no action here.
    let opened = 0;
    page.context().on('page', () => opened++);
    await more.click();
    await expect(menu).toBeVisible();
    await menu.getByRole('menuitem', { name: 'Open terminal' }).click({ modifiers: ['Alt'] });
    await page.waitForTimeout(500);
    expect(opened, 'no new tab').toBe(0);
    expect(page.url(), 'this tab stays on the conversation').toBe(before);
  });
});

test.describe('agent DM header on a wide desktop', () => {
  test('keeps the full row of actions with status badge and linked breadcrumb immediately left of terminal', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the wide layout');
    await openAgentDM(page, LONG_AGENT_NAME);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the agent name');
    expectOneLine(m.crumb, 'the project breadcrumb');
    expectOneLine(m.agentCrumb, 'the agent breadcrumb');
    expect(m.statusBadge?.status, 'agent status badge rendered').toBe('working');
    expect(m.statusBadge?.iconOnly, 'desktop agent status badge shows icon plus state text').toBe(
      false
    );
    expect(m.statusBadge?.labelText, 'desktop agent status badge renders state text').toBe(
      'working'
    );
    expect(
      m.statusBadge!.labelWidth,
      'desktop badge state text has non-zero width'
    ).toBeGreaterThan(0);
    expect(
      m.statusBadge!.left,
      'desktop DM activity badge sits immediately right of the agent name'
    ).toBeGreaterThanOrEqual(m.name!.right - 0.5);
    expect(
      m.statusBadge!.left - m.name!.right,
      'desktop DM activity badge is adjacent to the agent name'
    ).toBeLessThanOrEqual(20);
    expect(
      m.statusBadge!.right,
      'agent status badge sits to the left of the agent breadcrumb'
    ).toBeLessThanOrEqual(m.breadcrumbLeft! + 0.5);
    expect(m.hasEmoji, 'no standalone robot emoji rendered').toBe(false);
    expect(m.projectHref, 'project breadcrumb links to project overview').toBe(
      `/projects/${PROJECT_A.id}`
    );
    expect(m.agentHref, 'agent breadcrumb links to agent detail').toBe(
      `/agents/${AGENT_MEMBER_ID}`
    );
    expect(m.folderIcon, 'folder icon rendered').toBe('folder');
    expect(m.robotIcon, 'robot icon rendered').toBe('robot');
    const terminalBtn = m.buttons.find((b) => b.label === 'Open terminal');
    expect(terminalBtn, 'terminal button is visible').toBeDefined();
    expect(
      m.contextRight,
      'agent context sits immediately left of the terminal button'
    ).toBeLessThanOrEqual(terminalBtn!.left + 0.5);
    expect(
      terminalBtn!.left - m.contextRight!,
      'agent context is adjacent to the terminal button'
    ).toBeLessThanOrEqual(24);
    const labels = m.buttons.map((b) => b.label);
    expect(labels).toEqual([
      'Open terminal',
      'Open in graph',
      'Search messages',
      'More actions',
      'Show/Hide members',
    ]);
    for (const b of m.buttons) {
      expect(b.right, `${b.label} ends inside the header`).toBeLessThanOrEqual(m.right + 0.5);
    }

    // Moved actions live in the always-visible More actions menu at wide width too.
    const more = page.getByRole('button', { name: 'More actions' });
    await more.click();
    const menu = page.locator('sl-dropdown.header-more sl-menu');
    await expect(menu).toBeVisible();
    for (const label of ['Density: Dense', 'Density: Comfortable', 'Density: Expanded']) {
      await expect(menu.getByRole('menuitemcheckbox', { name: label })).toBeVisible();
    }
    for (const label of [
      'Promote to thread',
      'Mute conversation',
      'Download as Markdown',
      'Print / Save as PDF',
      'Copy to clipboard',
    ]) {
      await expect(menu.getByRole('menuitem', { name: label })).toBeVisible();
    }
    await expect(menu.getByRole('menuitem', { name: /^Chime (on|off)$/ })).toBeVisible();
    // Search, terminal, and graph are visible in the wide toolbar, not duplicated in the menu.
    await expect(menu.getByRole('menuitem', { name: 'Search messages' })).toHaveCount(0);
    await expect(menu.getByRole('menuitem', { name: 'Open terminal' })).toHaveCount(0);
    await expect(menu.getByRole('menuitem', { name: 'Open in graph' })).toHaveCount(0);
    await page.keyboard.press('Escape');
    await expect(menu).toBeHidden();

    // Clicking the breadcrumb segments navigates to the console pages.
    await page.locator('.v2-thread-header a.conv-crumb').click();
    await expect(page).toHaveURL(new RegExp(`/projects/${PROJECT_A.id}$`));
    await page.goBack();
    await expect(page.locator('.v2-thread-header a.conv-agent-crumb')).toBeVisible({
      timeout: 15_000,
    });
    await page.locator('.v2-thread-header a.conv-agent-crumb').click();
    await expect(page).toHaveURL(new RegExp(`/agents/${AGENT_MEMBER_ID}$`));
  });

  test('group conversation with default agent uses the same right-hand status badge + linked breadcrumb layout', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the wide layout');
    await openChatRail(page, async (p) => {
      await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/threads/, async (route) => {
        await route.fulfill({
          json: {
            threads: [
              {
                id: 'thread-01',
                name: 'general',
                isGeneral: true,
                pinned: false,
                hasUnread: false,
                hasUnreadMention: false,
                defaultAgent: 'coder-one',
              },
            ],
          },
        });
      });
      await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/members/, (route) =>
        route.fulfill({
          json: {
            humans: [],
            agents: [
              {
                id: AGENT_MEMBER_ID,
                kind: 'agent',
                displayName: 'Coder One',
                slug: 'coder-one',
                phase: 'running',
                activity: 'working',
              },
            ],
          },
        })
      );
      await p.route(/\/api\/v1\/chat\/topics\//, (route) =>
        route.fulfill({ json: { id: 'thread-01', name: 'general', defaultAgent: 'coder-one' } })
      );
    });
    await openGeneralThread(page);
    await expect(page.locator('.v2-thread-header .conv-crumb')).toHaveAttribute(
      'title',
      PROJECT_A.slug,
      { timeout: 15_000 }
    );
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the thread name');
    expectOneLine(m.crumb, 'the project breadcrumb');
    expectOneLine(m.agentCrumb, 'the default agent breadcrumb');
    expect(m.statusBadge?.status, 'agent status badge rendered').toBe('working');
    expect(
      m.statusBadge!.left,
      'agent status badge sits immediately to the right of the agent name'
    ).toBeGreaterThanOrEqual(m.name!.right - 0.5);
    expect(
      m.statusBadge!.left - m.name!.right,
      'agent status badge is adjacent to the agent name'
    ).toBeLessThanOrEqual(20);
    expect(
      m.statusBadge!.right,
      'agent status badge sits to the left of the agent breadcrumb'
    ).toBeLessThanOrEqual(m.breadcrumbLeft! + 0.5);
    expect(m.hasEmoji, 'no standalone robot emoji rendered').toBe(false);
    expect(m.projectHref, 'project breadcrumb links to project overview').toBe(
      `/projects/${PROJECT_A.id}`
    );
    expect(m.agentHref, 'agent breadcrumb links to agent detail').toBe(
      `/agents/${AGENT_MEMBER_ID}`
    );
    expect(m.folderIcon, 'folder icon rendered').toBe('folder');
    expect(m.robotIcon, 'robot icon rendered').toBe('robot');
    const terminalBtn = m.buttons.find((b) => b.label === 'Open terminal');
    expect(terminalBtn, 'terminal button is visible').toBeDefined();
    expect(
      m.contextRight,
      'agent context sits immediately left of the terminal button'
    ).toBeLessThanOrEqual(terminalBtn!.left + 0.5);
  });

  test('group conversation without default agent shows no robot emoji or breadcrumb', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'the wide layout');
    await openChatRail(page);
    await openGeneralThread(page);
    const m = await measureHeader(page);
    expectOneLine(m.name, 'the thread name');
    expect(m.hasEmoji, 'no robot emoji without default agent').toBe(false);
    expect(m.crumb, 'no project breadcrumb without default agent').toBeNull();
    expect(m.agentCrumb, 'no agent breadcrumb without default agent').toBeNull();
  });
});

const LONG_THREAD_NAME =
  'very-long-group-conversation-title-for-header-truncation-regression-check-0123456789';

/** Open a group conversation with a default agent and optional avatar. */
async function openGroupWithDefaultAgent(
  page: Page,
  threadName: string,
  avatar?: Record<string, unknown>
): Promise<void> {
  await openChatRail(page, async (p) => {
    await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/threads/, async (route) => {
      await route.fulfill({
        json: {
          threads: [
            {
              id: 'thread-01',
              name: threadName,
              isGeneral: true,
              pinned: false,
              hasUnread: false,
              hasUnreadMention: false,
              defaultAgent: 'coder-one',
            },
          ],
        },
      });
    });
    await p.route(/\/api\/v1\/chat\/spaces\/([^/]+)\/members/, (route) =>
      route.fulfill({
        json: {
          humans: [],
          agents: [
            {
              id: AGENT_MEMBER_ID,
              kind: 'agent',
              displayName: 'Coder One',
              slug: 'coder-one',
              phase: 'running',
              activity: 'working',
              ...(avatar ? { avatar } : {}),
            },
          ],
        },
      })
    );
    await p.route(/\/api\/v1\/chat\/topics\//, (route) =>
      route.fulfill({ json: { id: 'thread-01', name: threadName, defaultAgent: 'coder-one' } })
    );
  });
  await page.locator('scion-chat-space-rail .thread-item', { hasText: threadName }).first().click();
  await expect(page.locator('.v2-thread-header .conv-name')).toHaveAttribute(
    'title',
    `#${threadName}`,
    { timeout: 15_000 }
  );
  await expect(page.locator('.v2-thread-header .conv-crumb')).toHaveAttribute(
    'title',
    PROJECT_A.slug,
    { timeout: 15_000 }
  );
  await page.waitForTimeout(400);
}

test.describe('conversation header activity badge and enlarged group avatar', () => {
  test('enlarged group avatar keeps header height unchanged and preserves title ellipsis', async ({
    page,
  }) => {
    const viewportWidth = page.viewportSize()?.width ?? 0;
    const phone = viewportWidth <= 768;
    const expectedSize = phone ? 42 : 36;

    // Baseline: same group conversation with default agent, without avatar.
    await openGroupWithDefaultAgent(page, LONG_THREAD_NAME);
    const baseline = await measureHeader(page);
    expect(baseline.groupAvatar, 'no avatar in baseline').toBeNull();
    expect(
      Math.abs(baseline.right - baseline.paddingRight - baseline.actionsRight),
      `baseline header actions stay right-aligned (actionsRight=${baseline.actionsRight}, contentRight=${baseline.right - baseline.paddingRight})`
    ).toBeLessThanOrEqual(1);
    if (phone && viewportWidth <= 360) {
      expect(
        baseline.titleTop,
        'group title without hero avatar stays on row 1 alongside header actions'
      ).toBeLessThan(baseline.actionsBottom - 0.5);
    }

    // With enlarged group avatar: header height must remain unchanged on desktop, 390, and 375.
    await openGroupWithDefaultAgent(page, LONG_THREAD_NAME, TEST_AVATAR);
    const withAvatar = await measureHeader(page);

    expect(withAvatar.groupAvatar, 'group avatar rendered').not.toBeNull();
    expect(withAvatar.groupAvatar!.size, 'group avatar size attribute').toBe(String(expectedSize));
    expect(
      Math.abs(withAvatar.groupAvatar!.width - expectedSize),
      'group avatar rendered width matches size'
    ).toBeLessThanOrEqual(1);
    expect(
      Math.abs(withAvatar.groupAvatar!.height - expectedSize),
      'group avatar rendered height matches size'
    ).toBeLessThanOrEqual(1);
    if (viewportWidth >= 375) {
      expect(
        Math.abs(withAvatar.height - baseline.height),
        `header height unchanged (baseline=${baseline.height}, withAvatar=${withAvatar.height})`
      ).toBeLessThanOrEqual(0.5);
    }

    expectOneLine(withAvatar.name, 'long group conversation title');
    expect(
      withAvatar.name!.width,
      `long group title retains readable width (titleWidth=${withAvatar.titleWidth}, actionsWidth=${withAvatar.actionsWidth})`
    ).toBeGreaterThanOrEqual(24);
    expect(withAvatar.name!.truncated, 'long group title truncates with ellipsis').toBe(true);
    expect(
      withAvatar.groupAvatar!.right,
      'group avatar stays inside title container'
    ).toBeLessThanOrEqual(withAvatar.titleRight! + 0.5);

    expect(withAvatar.statusBadge?.status, 'group activity badge rendered').toBe('working');
    expect(withAvatar.statusBadge!.height, 'group activity badge is 24px tall').toBe(24);
    if (phone) {
      expect(withAvatar.statusBadge?.iconOnly, 'phone group activity badge is icon-only').toBe(
        true
      );
      expect(withAvatar.statusBadge?.labelText, 'phone group badge hides state text').toBeNull();
      expect(withAvatar.statusBadge!.width, 'phone group icon-only badge is 24px wide').toBe(24);
    } else {
      expect(
        withAvatar.statusBadge?.iconOnly,
        'desktop group activity badge shows icon plus state text'
      ).toBe(false);
      expect(withAvatar.statusBadge?.labelText, 'desktop group badge renders state text').toBe(
        'working'
      );
      expect(
        withAvatar.statusBadge!.labelWidth,
        'desktop group badge state text has non-zero width'
      ).toBeGreaterThan(0);
      expect(
        withAvatar.statusBadge!.width,
        'desktop group badge is wider than 24px icon-only pill'
      ).toBeGreaterThan(24);
    }
    expect(
      withAvatar.statusBadge!.left,
      'group activity badge sits immediately right of the group avatar'
    ).toBeGreaterThanOrEqual(withAvatar.groupAvatar!.right - 0.5);
    expect(
      withAvatar.statusBadge!.left - withAvatar.groupAvatar!.right,
      'group activity badge is adjacent to the group avatar'
    ).toBeLessThanOrEqual(20);
    expect(
      withAvatar.statusBadge!.right,
      'group activity badge stays inside title container'
    ).toBeLessThanOrEqual(withAvatar.titleRight! + 0.5);

    if (!phone) {
      expect(
        withAvatar.statusBadge!.right,
        'desktop group activity badge sits left of the right-hand breadcrumb'
      ).toBeLessThanOrEqual(withAvatar.breadcrumbLeft! + 0.5);
      expect(
        withAvatar.statusBadge!.right,
        'desktop group activity badge does not overlap header actions'
      ).toBeLessThanOrEqual(withAvatar.actionsLeft + 0.5);
    } else {
      if (viewportWidth >= 375) {
        expect(withAvatar.height, 'compact group header stays 2-row').toBeLessThanOrEqual(76);
        expect(
          withAvatar.statusBadge!.right,
          'group activity badge does not overlap header actions'
        ).toBeLessThanOrEqual(withAvatar.actionsLeft + 0.5);
      } else {
        // <= 360px: title + avatar + icon-only badge wrap to their own full-width row below header actions.
        expect(withAvatar.height, '320px wrapped group header height').toBeLessThanOrEqual(125);
        expect(
          withAvatar.titleTop,
          'ultra-narrow title row wraps below header actions (no overlap)'
        ).toBeGreaterThanOrEqual(withAvatar.actionsBottom - 0.5);
        expect(
          withAvatar.statusBadge!.right,
          'ultra-narrow group activity badge stays inside header'
        ).toBeLessThanOrEqual(withAvatar.right + 0.5);
      }
    }
    expect(
      Math.abs(withAvatar.right - withAvatar.paddingRight - withAvatar.actionsRight),
      `group header actions stay right-aligned (actionsRight=${withAvatar.actionsRight}, contentRight=${withAvatar.right - withAvatar.paddingRight})`
    ).toBeLessThanOrEqual(1);
    if (phone) {
      await assertNoHorizontalOverflow(page);
    } else {
      expect(withAvatar.right, 'header stays inside viewport').toBeLessThanOrEqual(
        withAvatar.innerWidth + 0.5
      );
      for (const b of withAvatar.buttons) {
        expect(b.right, `${b.label} ends inside header`).toBeLessThanOrEqual(
          withAvatar.right + 0.5
        );
      }
    }
  });

  test('@static DM header orders avatar, agent slug, then activity badge and keeps badge visible when slug truncates', async ({
    page,
  }) => {
    const viewportWidth = page.viewportSize()?.width ?? 0;
    const phone = viewportWidth <= 768;
    const veryLongAgentName = `${LONG_AGENT_NAME} with-additional-trailing-characters-to-overflow-wide-desktop-headers-0123456789`;
    await openAgentDM(page, veryLongAgentName, TEST_AVATAR);
    const m = await measureHeader(page);

    expectOneLine(m.name, 'long agent name');
    expect(
      m.name!.width,
      `long agent name retains readable width (titleWidth=${m.titleWidth}, actionsWidth=${m.actionsWidth})`
    ).toBeGreaterThanOrEqual(24);
    expect(m.name!.truncated, 'long agent name truncates with ellipsis').toBe(true);
    expect(m.name!.scrollWidth, 'long agent name scrollWidth exceeds clientWidth').toBeGreaterThan(
      m.name!.clientWidth
    );
    expect(m.statusBadge?.status, 'DM activity badge rendered').toBe('working');
    expect(m.statusBadge!.height, 'DM activity badge is 24px tall').toBeGreaterThanOrEqual(23.5);
    expect(m.statusBadge!.height, 'DM activity badge does not wrap').toBeLessThanOrEqual(24.5);
    if (phone) {
      expect(m.statusBadge?.iconOnly, 'phone DM activity badge is icon-only').toBe(true);
      expect(m.statusBadge?.labelText, 'phone DM badge hides state text').toBeNull();
      expect(m.statusBadge!.width, 'phone DM icon-only badge is 24px wide').toBeGreaterThanOrEqual(
        23.5
      );
      expect(m.statusBadge!.width, 'phone DM icon-only badge is 24px wide').toBeLessThanOrEqual(
        24.5
      );
    } else {
      expect(m.statusBadge?.iconOnly, 'desktop DM activity badge shows icon plus state text').toBe(
        false
      );
      expect(m.statusBadge?.labelText, 'desktop DM badge renders state text').toBe('working');
      expect(
        m.statusBadge!.labelWidth,
        'desktop DM badge state text has non-zero width'
      ).toBeGreaterThan(0);
      expect(
        m.statusBadge!.width,
        'desktop DM badge is wider than 24px icon-only pill'
      ).toBeGreaterThan(24);
    }
    expect(m.dmAvatar, 'DM hero avatar rendered').not.toBeNull();
    expect(m.dmOrder, 'DOM order is avatar, agent slug, then activity badge').toBe(true);
    expect(
      m.dmAvatar!.right,
      'DM avatar sits immediately left of the agent name'
    ).toBeLessThanOrEqual(m.name!.left + 0.5);
    expect(
      m.name!.left - m.dmAvatar!.right,
      'DM avatar is adjacent to the agent name'
    ).toBeLessThanOrEqual(16);
    expect(
      m.statusBadge!.left,
      'DM activity badge sits immediately right of the agent name without overlapping'
    ).toBeGreaterThanOrEqual(m.name!.right - 0.5);
    expect(
      m.statusBadge!.left - m.name!.right,
      'DM activity badge is adjacent to the agent name'
    ).toBeLessThanOrEqual(16);
    // Badge bounding box is fully inside the header bounding box.
    expect(m.statusBadge!.left, 'badge left inside header').toBeGreaterThanOrEqual(m.left - 0.5);
    expect(m.statusBadge!.right, 'badge right inside header').toBeLessThanOrEqual(m.right + 0.5);
    expect(m.statusBadge!.top, 'badge top inside header').toBeGreaterThanOrEqual(m.top - 0.5);
    expect(m.statusBadge!.bottom, 'badge bottom inside header').toBeLessThanOrEqual(m.bottom + 0.5);

    if (!phone) {
      expect(
        m.statusBadge!.right,
        'desktop DM activity badge stays inside title container'
      ).toBeLessThanOrEqual(m.titleRight! + 0.5);
      expect(
        m.statusBadge!.right,
        'desktop DM activity badge sits left of the right-hand breadcrumb'
      ).toBeLessThanOrEqual(m.breadcrumbLeft! + 0.5);
      expect(
        m.statusBadge!.right,
        'desktop DM activity badge does not overlap header actions'
      ).toBeLessThanOrEqual(m.actionsLeft + 0.5);
    } else {
      if (viewportWidth >= 375) {
        expect(m.height, 'compact DM header with 44px avatar stays 2-row').toBeLessThanOrEqual(84);
        expect(
          m.statusBadge!.right,
          'DM activity badge does not overlap header actions'
        ).toBeLessThanOrEqual(m.actionsLeft + 0.5);
      } else {
        expect(m.height, '320px wrapped DM header height').toBeLessThanOrEqual(125);
        expect(
          m.titleTop,
          'ultra-narrow DM title row wraps below header actions (no overlap)'
        ).toBeGreaterThanOrEqual(m.actionsBottom - 0.5);
        expect(
          m.statusBadge!.right,
          'ultra-narrow DM activity badge stays inside header'
        ).toBeLessThanOrEqual(m.right + 0.5);
      }
    }
    expect(
      Math.abs(m.right - m.paddingRight - m.actionsRight),
      `DM header actions stay right-aligned (actionsRight=${m.actionsRight}, contentRight=${m.right - m.paddingRight})`
    ).toBeLessThanOrEqual(1);
    if (phone) {
      await assertNoHorizontalOverflow(page);
    } else {
      expect(m.right, 'header stays inside viewport').toBeLessThanOrEqual(m.innerWidth + 0.5);
      for (const b of m.buttons) {
        expect(b.right, `${b.label} ends inside header`).toBeLessThanOrEqual(m.right + 0.5);
      }
    }
  });

  test('@static DM activity badge stays visible after truncated slug across state glyph classes', async ({
    page,
  }) => {
    const veryLongAgentName = `${LONG_AGENT_NAME} with-additional-trailing-characters-to-overflow-wide-desktop-headers-0123456789`;
    await openAgentDM(page, veryLongAgentName, TEST_AVATAR);

    // Exercise each badge variant / glyph class (primary emoji+pulse, warning emoji,
    // success emoji, danger emoji, neutral sl-icon, neutral emoji) without reloading.
    const states = ['working', 'waiting_for_input', 'idle', 'error', 'stopped', 'suspended'];
    for (const status of states) {
      await page
        .locator('.v2-thread-header scion-chat-header-status-badge.conv-agent-status')
        .evaluate(async (el, nextStatus) => {
          const badge = el as HTMLElement & { status: string; updateComplete: Promise<boolean> };
          badge.setAttribute('status', nextStatus);
          await badge.updateComplete;
        }, status);

      const m = await measureHeader(page);
      expect(m.dmOrder, `${status}: DOM order is avatar, name, badge`).toBe(true);
      expect(m.name!.truncated, `${status}: long slug stays truncated`).toBe(true);
      expect(m.statusBadge?.status, `${status}: badge status updated`).toBe(status);
      expect(m.statusBadge!.width, `${status}: badge keeps positive width`).toBeGreaterThanOrEqual(
        23.5
      );
      expect(m.statusBadge!.height, `${status}: badge stays single-line`).toBeGreaterThanOrEqual(
        23.5
      );
      expect(m.statusBadge!.height, `${status}: badge does not wrap`).toBeLessThanOrEqual(24.5);
      expect(m.statusBadge!.left, `${status}: badge follows name`).toBeGreaterThanOrEqual(
        m.name!.right - 0.5
      );
      expect(m.statusBadge!.right, `${status}: badge inside header right`).toBeLessThanOrEqual(
        m.right + 0.5
      );
      expect(m.statusBadge!.top, `${status}: badge inside header top`).toBeGreaterThanOrEqual(
        m.top - 0.5
      );
      expect(m.statusBadge!.bottom, `${status}: badge inside header bottom`).toBeLessThanOrEqual(
        m.bottom + 0.5
      );
    }
  });

  test('header badge exposes accessible name, tooltip, focus ring, and 44x44px hit target on phone, and Search works via More on compact and header button on desktop', async ({
    page,
  }) => {
    const viewportWidth = page.viewportSize()?.width ?? 0;
    const phone = viewportWidth <= 768;
    await openAgentDM(page, 'Coder One', TEST_AVATAR);

    // Verify badge accessibility, visible label on desktop vs 44x44px ::before target on phone, and lazy tooltip.
    const badgeMetrics = await page.locator('.v2-thread-header').evaluate((header) => {
      const host = header.querySelector<HTMLElement>(
        'scion-chat-header-status-badge.conv-agent-status'
      );
      const inner = host?.shadowRoot?.querySelector<HTMLElement>('.badge');
      if (!host || !inner) return null;
      const rect = inner.getBoundingClientRect();
      const labelEl = inner.querySelector<HTMLElement>('.label');
      const labelRect = labelEl?.getBoundingClientRect() ?? null;
      const beforeCs = getComputedStyle(inner, '::before');
      const beforeWidth = parseFloat(beforeCs.width);
      const beforeHeight = parseFloat(beforeCs.height);
      return {
        iconOnly: inner.classList.contains('icon-only'),
        role: inner.getAttribute('role'),
        tabIndex: inner.getAttribute('tabindex'),
        ariaLabel: inner.getAttribute('aria-label'),
        labelText: labelEl?.textContent?.trim() ?? null,
        labelWidth: labelRect?.width ?? 0,
        width: rect.width,
        height: rect.height,
        beforeWidth,
        beforeHeight,
      };
    });
    expect(badgeMetrics).not.toBeNull();
    expect(badgeMetrics!.tabIndex).toBe('0');
    expect(badgeMetrics!.height).toBe(24);
    if (phone) {
      expect(badgeMetrics!.iconOnly).toBe(true);
      expect(badgeMetrics!.role).toBe('img');
      expect(badgeMetrics!.ariaLabel).toBe('working');
      expect(badgeMetrics!.labelText).toBeNull();
      expect(badgeMetrics!.width).toBe(24);
      expect(badgeMetrics!.beforeWidth).toBeGreaterThanOrEqual(44);
      expect(badgeMetrics!.beforeHeight).toBeGreaterThanOrEqual(44);
    } else {
      expect(badgeMetrics!.iconOnly).toBe(false);
      expect(badgeMetrics!.role).toBeNull();
      // Without an extended tooltip, visible text is the accessible name (no duplicate aria-label).
      expect(badgeMetrics!.ariaLabel).toBeNull();
      expect(badgeMetrics!.labelText).toBe('working');
      expect(badgeMetrics!.labelWidth).toBeGreaterThan(0);
      expect(badgeMetrics!.width).toBeGreaterThan(24);
    }

    // Focusing the badge mounts and shows its hoisted tooltip with the full state text.
    await page
      .locator('.v2-thread-header scion-chat-header-status-badge.conv-agent-status .badge')
      .focus();
    const tooltip = page.locator(
      '.v2-thread-header scion-chat-header-status-badge.conv-agent-status sl-tooltip'
    );
    await expect(tooltip).toHaveCount(1);
    const tipContent = await tooltip.evaluate(
      (el) => (el as HTMLElement & { content: string }).content
    );
    expect(tipContent).toBe('working');

    // Search entry point: More sheet on compact, header button on desktop.
    if (phone) {
      await expect(
        page.locator('.v2-thread-header sl-icon-button[label="Search messages"]')
      ).toHaveCount(0);
      await chooseFromMoreSheet(page, 'Search messages');
      await expect(page.locator('scion-chat-search')).toBeVisible({ timeout: 5_000 });
    } else {
      await page.locator('.v2-thread-header sl-icon-button[label="Search messages"]').click();
      await expect(page.locator('scion-chat-search')).toBeVisible({ timeout: 5_000 });
    }
  });

  test('retained suspended label is visible on desktop, icon-only on phone, truncates long labels sanely, and preserves tooltip and accessible name in both modes', async ({
    page,
  }) => {
    const viewportWidth = page.viewportSize()?.width ?? 0;
    const phone = viewportWidth <= 768;
    await openAgentDM(page, 'Coder One', TEST_AVATAR, {
      phase: 'suspended',
      activity: 'idle',
      suspendReason: 'idle',
    });

    const m = await measureHeader(page);
    expect(m.statusBadge).not.toBeNull();
    expect(m.statusBadge!.status).toBe('suspended');
    expect(m.statusBadge!.height).toBe(24);
    expect(m.statusBadge!.ariaLabel).toContain('suspended · idle (idle):');

    // Tooltip carries the full suspended label + reason in both modes.
    await page
      .locator('.v2-thread-header scion-chat-header-status-badge.conv-agent-status .badge')
      .focus();
    const tooltip = page.locator(
      '.v2-thread-header scion-chat-header-status-badge.conv-agent-status sl-tooltip'
    );
    await expect(tooltip).toHaveCount(1);
    const tipContent = await tooltip.evaluate(
      (el) => (el as HTMLElement & { content: string }).content
    );
    expect(tipContent).toContain('suspended · idle (idle):');

    if (phone) {
      expect(m.statusBadge!.iconOnly).toBe(true);
      expect(m.statusBadge!.role).toBe('img');
      expect(m.statusBadge!.labelText).toBeNull();
      expect(m.statusBadge!.width).toBe(24);
      await assertNoHorizontalOverflow(page);
    } else {
      expect(m.statusBadge!.iconOnly).toBe(false);
      expect(m.statusBadge!.role).toBe('img');
      expect(m.statusBadge!.labelText).toBe('suspended · idle (idle)');
      expect(m.statusBadge!.labelWidth).toBeGreaterThan(0);
      expect(m.statusBadge!.width).toBeGreaterThan(24);
      expect(m.name!.left).toBeGreaterThanOrEqual(m.dmAvatar!.right - 0.5);
      expect(m.statusBadge!.left).toBeGreaterThanOrEqual(m.name!.right - 0.5);
      expect(m.statusBadge!.right).toBeLessThanOrEqual(m.actionsLeft + 0.5);
      expect(m.right).toBeLessThanOrEqual(m.innerWidth + 0.5);

      // Verify very long state strings truncate with ellipsis without pushing avatar, title, or actions.
      await page
        .locator('.v2-thread-header scion-chat-header-status-badge')
        .evaluate(async (el) => {
          const badge = el as HTMLElement & { label: string; updateComplete: Promise<boolean> };
          badge.label =
            'suspended · waiting for a very long custom state description that must truncate';
          await badge.updateComplete;
        });
      const longM = await measureHeader(page);
      expect(longM.statusBadge!.labelTruncated, 'long state label truncates').toBe(true);
      expect(longM.statusBadge!.labelTextOverflow).toBe('ellipsis');
      expect(longM.statusBadge!.labelOverflow).toBe('hidden');
      expect(longM.statusBadge!.width, 'long state badge capped at max-width').toBeLessThanOrEqual(
        260
      );
      expect(longM.name!.width, 'agent name remains readable').toBeGreaterThanOrEqual(24);
      expect(longM.name!.left).toBeGreaterThanOrEqual(longM.dmAvatar!.right - 0.5);
      expect(longM.statusBadge!.left).toBeGreaterThanOrEqual(longM.name!.right - 0.5);
      expect(longM.statusBadge!.right).toBeLessThanOrEqual(longM.actionsLeft + 0.5);
      expect(
        Math.abs(longM.right - longM.paddingRight - longM.actionsRight),
        'actions stay right-aligned with long state label'
      ).toBeLessThanOrEqual(1);
      expect(longM.right).toBeLessThanOrEqual(longM.innerWidth + 0.5);
    }
  });

  test('switches between icon-only and icon+text cleanly across the exact compact breakpoint boundary', async ({
    page,
  }, testInfo) => {
    test.skip(testInfo.project.name !== 'desktop-1440', 'breakpoint resize check runs on desktop');
    await openAgentDM(page, LONG_AGENT_NAME, TEST_AVATAR);

    // Find the exact 1px viewport width where the header transitions from compact
    // (icon-only badge) to non-compact (icon + state text) via binary search.
    const initial = await measureHeader(page);
    expect(initial.compact).toBe(false);
    let lo = 769;
    let hi = initial.innerWidth;
    while (lo < hi) {
      const mid = Math.floor((lo + hi) / 2);
      await page.setViewportSize({ width: mid, height: 900 });
      await page.waitForTimeout(80);
      const probe = await measureHeader(page);
      if (probe.compact) {
        lo = mid + 1;
      } else {
        hi = mid;
      }
    }
    const breakpointVp = lo;
    expect(breakpointVp, 'found compact breakpoint above mobile cutoff').toBeGreaterThan(769);
    expect(breakpointVp, 'found compact breakpoint below desktop width').toBeLessThan(
      initial.innerWidth
    );

    // breakpoint - 1: compact header -> icon-only badge.
    await page.setViewportSize({ width: breakpointVp - 1, height: 900 });
    await expect
      .poll(async () => (await measureHeader(page)).compact, { timeout: 5_000 })
      .toBe(true);
    const below = await measureHeader(page);
    expect(below.statusBadge!.iconOnly, 'breakpoint-1 is icon-only').toBe(true);
    expect(below.statusBadge!.labelText, 'breakpoint-1 hides label').toBeNull();
    expect(below.statusBadge!.width, 'breakpoint-1 badge is 24px').toBe(24);
    expect(below.statusBadge!.height).toBe(24);
    expect(below.right).toBeLessThanOrEqual(below.innerWidth + 0.5);
    expect(
      Math.abs(below.right - below.paddingRight - below.actionsRight),
      'breakpoint-1 actions stay right-aligned'
    ).toBeLessThanOrEqual(1);

    // breakpoint: non-compact header -> icon + visible state text, no overflow.
    await page.setViewportSize({ width: breakpointVp, height: 900 });
    await expect
      .poll(async () => (await measureHeader(page)).compact, { timeout: 5_000 })
      .toBe(false);
    const at = await measureHeader(page);
    expect(at.statusBadge!.iconOnly, 'breakpoint is icon+text').toBe(false);
    expect(at.statusBadge!.labelText, 'breakpoint shows state text').toBe('working');
    expect(at.statusBadge!.labelWidth).toBeGreaterThan(0);
    expect(at.statusBadge!.width).toBeGreaterThan(24);
    expect(at.statusBadge!.height).toBe(24);
    expect(at.name!.width, 'breakpoint title retains readable width').toBeGreaterThanOrEqual(24);
    expect(at.name!.left).toBeGreaterThanOrEqual(at.dmAvatar!.right - 0.5);
    expect(at.statusBadge!.left).toBeGreaterThanOrEqual(at.name!.right - 0.5);
    expect(at.statusBadge!.right).toBeLessThanOrEqual(at.actionsLeft + 0.5);
    expect(at.right).toBeLessThanOrEqual(at.innerWidth + 0.5);
    expect(
      Math.abs(at.right - at.paddingRight - at.actionsRight),
      'breakpoint actions stay right-aligned'
    ).toBeLessThanOrEqual(1);

    // breakpoint + 1: non-compact header -> icon + visible state text, no overflow.
    await page.setViewportSize({ width: breakpointVp + 1, height: 900 });
    await expect
      .poll(async () => (await measureHeader(page)).compact, { timeout: 5_000 })
      .toBe(false);
    const above = await measureHeader(page);
    expect(above.statusBadge!.iconOnly, 'breakpoint+1 is icon+text').toBe(false);
    expect(above.statusBadge!.labelText, 'breakpoint+1 shows state text').toBe('working');
    expect(above.statusBadge!.labelWidth).toBeGreaterThan(0);
    expect(above.statusBadge!.width).toBeGreaterThan(24);
    expect(above.name!.width, 'breakpoint+1 title retains readable width').toBeGreaterThanOrEqual(
      24
    );
    expect(above.right).toBeLessThanOrEqual(above.innerWidth + 0.5);
    expect(
      Math.abs(above.right - above.paddingRight - above.actionsRight),
      'breakpoint+1 actions stay right-aligned'
    ).toBeLessThanOrEqual(1);
  });

  test('@static initializing, stopping, and quota_exhausted render canonical glyphs without overflow in icon-only and desktop headers', async ({
    page,
  }) => {
    const viewportWidth = page.viewportSize()?.width ?? 0;
    const phone = viewportWidth <= 768;

    const cases = [
      {
        phase: 'running',
        activity: 'initializing',
        status: 'initializing',
        emoji: '🔌',
        label: 'starting',
      },
      {
        phase: 'stopping',
        activity: '',
        status: 'stopping',
        emoji: '🛑',
        label: 'stopping',
      },
      {
        phase: 'running',
        activity: 'quota_exhausted',
        status: 'quota_exhausted',
        emoji: '🪫',
        label: 'quota exhausted',
      },
    ] as const;

    for (const c of cases) {
      await openAgentDM(page, 'Coder One', TEST_AVATAR, {
        phase: c.phase,
        activity: c.activity,
      });

      const badge = await page.locator('.v2-thread-header').evaluate((header) => {
        const host = header.querySelector<HTMLElement>(
          'scion-chat-header-status-badge.conv-agent-status'
        );
        const inner = host?.shadowRoot?.querySelector<HTMLElement>('.badge');
        if (!host || !inner) return null;
        const rect = inner.getBoundingClientRect();
        const emojiEl = inner.querySelector<HTMLElement>('.emoji');
        const labelEl = inner.querySelector<HTMLElement>('.label');
        const emojiRect = emojiEl?.getBoundingClientRect() ?? null;
        return {
          status: host.getAttribute('status'),
          iconOnly: inner.classList.contains('icon-only'),
          emoji: emojiEl?.textContent?.trim() ?? null,
          labelText: labelEl?.textContent?.trim() ?? null,
          left: rect.left,
          right: rect.right,
          top: rect.top,
          bottom: rect.bottom,
          width: rect.width,
          height: rect.height,
          emojiLeft: emojiRect?.left ?? 0,
          emojiRight: emojiRect?.right ?? 0,
          emojiTop: emojiRect?.top ?? 0,
          emojiBottom: emojiRect?.bottom ?? 0,
          emojiWidth: emojiRect?.width ?? 0,
          emojiHeight: emojiRect?.height ?? 0,
          labelHeight: labelEl?.getBoundingClientRect().height ?? 0,
          scrollWidth: inner.scrollWidth,
          clientWidth: inner.clientWidth,
        };
      });

      expect(badge, `${c.status} badge present`).not.toBeNull();
      expect(badge!.status).toBe(c.status);
      expect(badge!.emoji).toBe(c.emoji);
      expect(badge!.emojiWidth).toBeGreaterThan(0);
      expect(badge!.emojiHeight).toBeGreaterThan(0);
      expect(badge!.height).toBe(24);
      // Emoji fits inside the badge pill bounds without clipping or overflowing.
      expect(badge!.emojiLeft).toBeGreaterThanOrEqual(badge!.left - 0.5);
      expect(badge!.emojiRight).toBeLessThanOrEqual(badge!.right + 0.5);
      expect(badge!.emojiTop).toBeGreaterThanOrEqual(badge!.top - 0.5);
      expect(badge!.emojiBottom).toBeLessThanOrEqual(badge!.bottom + 0.5);

      if (phone) {
        expect(badge!.iconOnly).toBe(true);
        expect(badge!.labelText).toBeNull();
        expect(badge!.width).toBe(24);
        await assertNoHorizontalOverflow(page);
      } else {
        expect(badge!.iconOnly).toBe(false);
        expect(badge!.labelText).toBe(c.label);
        expect(badge!.width).toBeGreaterThan(24);
        expect(badge!.labelHeight).toBeLessThanOrEqual(badge!.height);
        expect(badge!.scrollWidth).toBeLessThanOrEqual(badge!.clientWidth + 1);
        const m = await measureHeader(page);
        expect(m.right).toBeLessThanOrEqual(m.innerWidth + 0.5);
      }
    }
  });
});
