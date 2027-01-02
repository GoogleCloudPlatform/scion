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
 * Real-browser coverage for labeled Markdown `scion://artifact/...` links in
 * `<scion-chat-message>` (ptone/scion#13515): click + Enter keyboard
 * activation, pinned version loading even when a newer version exists,
 * preservation of ordinary HTTPS links, and stripping of unsafe/malformed
 * hrefs.
 */

import { test, expect, type Page } from '@playwright/test';
import { stubMainClientModule } from '../client-main-stub.js';
import { PEER_USER_ID, PROJECT_A, SELF_USER_ID } from './data.js';
import type { Message } from '../../src/shared/types.js';

const ARTIFACT_ID = '00000000-0000-4000-8000-000000000000';
const GUIDE_V2_BODY = 'Guide v2 content — pinned version.';
const GUIDE_V3_BODY = 'Guide v3 content — latest version.';

const BOLD_LABELED_V2_MSG: Message = {
  id: 'msg-art-bold-v2',
  projectId: PROJECT_A,
  sender: 'user:peer',
  senderId: PEER_USER_ID,
  recipient: 'user:self',
  recipientId: SELF_USER_ID,
  msg: `**[Review the guide](scion://artifact/${ARTIFACT_ID}@2)**`,
  type: 'chat',
  agentId: '',
  createdAt: '2026-01-01T00:00:01Z',
  senderProjectId: PROJECT_A,
};

const PLAIN_LABELED_UNVERSIONED_MSG: Message = {
  id: 'msg-art-plain-latest',
  projectId: PROJECT_A,
  sender: 'user:peer',
  senderId: PEER_USER_ID,
  recipient: 'user:self',
  recipientId: SELF_USER_ID,
  msg: `Read [Current guide](scion://artifact/${ARTIFACT_ID}) and [External docs](https://example.com/docs).`,
  type: 'chat',
  agentId: '',
  createdAt: '2026-01-01T00:00:02Z',
  senderProjectId: PROJECT_A,
};

const BARE_V2_MSG: Message = {
  id: 'msg-art-bare-v2',
  projectId: PROJECT_A,
  sender: 'user:peer',
  senderId: PEER_USER_ID,
  recipient: 'user:self',
  recipientId: SELF_USER_ID,
  msg: `Bare reference: scion://artifact/${ARTIFACT_ID}@2`,
  type: 'chat',
  agentId: '',
  createdAt: '2026-01-01T00:00:03Z',
  senderProjectId: PROJECT_A,
};

const UNSAFE_AND_MALFORMED_MSG: Message = {
  id: 'msg-art-unsafe',
  projectId: PROJECT_A,
  sender: 'user:peer',
  senderId: PEER_USER_ID,
  recipient: 'user:self',
  recipientId: SELF_USER_ID,
  msg: [
    `[Attachment](scion://attachment/${ARTIFACT_ID})`,
    `[OtherScion](scion://other/${ARTIFACT_ID})`,
    `[BadUuid](scion://artifact/not-a-uuid)`,
    `[ZeroSeq](scion://artifact/${ARTIFACT_ID}@0)`,
    `[UpperScheme](SCION://artifact/${ARTIFACT_ID})`,
    `[UpperHost](scion://ARTIFACT/${ARTIFACT_ID})`,
    `[EncodedAt](scion://artifact/${ARTIFACT_ID}%402)`,
    `[JsLink](javascript:alert(1))`,
    `[DataLink](data:text/html,<script>alert(1)</script>)`,
    `[VbsLink](vbscript:msgbox(1))`,
  ].join(' '),
  type: 'chat',
  agentId: '',
  createdAt: '2026-01-01T00:00:04Z',
  senderProjectId: PROJECT_A,
};

const ARTIFACT_MESSAGES = [
  BOLD_LABELED_V2_MSG,
  PLAIN_LABELED_UNVERSIONED_MSG,
  BARE_V2_MSG,
  UNSAFE_AND_MALFORMED_MSG,
];

function artifactResponse(seq: number) {
  return {
    artifact: {
      id: ARTIFACT_ID,
      title: 'Deployment Guide',
      scopeKind: 'project',
      scopeRef: PROJECT_A,
      ownerKind: 'user',
      ownerRef: PEER_USER_ID,
      currentSeq: 3,
      createdAt: '2026-01-01T00:00:00Z',
      updatedAt: '2026-01-01T00:00:00Z',
    },
    version: {
      seq,
      ref: `scion://artifact/${ARTIFACT_ID}@${seq}`,
      entryPath: 'guide.txt',
      createdAt: '2026-01-01T00:00:00Z',
      files: [
        {
          path: 'guide.txt',
          mediaType: 'text/plain',
          size: seq === 2 ? GUIDE_V2_BODY.length : GUIDE_V3_BODY.length,
        },
      ],
    },
  };
}

async function setupArtifactThread(page: Page): Promise<string[]> {
  const artifactRequests: string[] = [];
  await stubMainClientModule(page);

  await page.route('**/api/v1/**', async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname;
    const method = req.method();

    if (path.endsWith('/messages') && method === 'GET') {
      return route.fulfill({ json: { items: ARTIFACT_MESSAGES } });
    }

    if (path === `/api/v1/artifacts/${ARTIFACT_ID}/versions/2` && method === 'GET') {
      artifactRequests.push(path);
      return route.fulfill({ json: artifactResponse(2) });
    }
    if (path === `/api/v1/artifacts/${ARTIFACT_ID}` && method === 'GET') {
      artifactRequests.push(path);
      return route.fulfill({ json: artifactResponse(3) });
    }
    if (
      path === `/api/v1/artifacts/${ARTIFACT_ID}/versions/2/files/guide.txt` &&
      method === 'GET'
    ) {
      return route.fulfill({
        status: 200,
        contentType: 'text/plain; charset=utf-8',
        body: GUIDE_V2_BODY,
      });
    }
    if (
      path === `/api/v1/artifacts/${ARTIFACT_ID}/versions/3/files/guide.txt` &&
      method === 'GET'
    ) {
      return route.fulfill({
        status: 200,
        contentType: 'text/plain; charset=utf-8',
        body: GUIDE_V3_BODY,
      });
    }

    if (path === '/api/v1/settings/public') {
      return route.fulfill({ json: { nativeChatEnabled: true } });
    }
    if (path === '/api/v1/experiments') {
      return route.fulfill({ json: { experiments: {} } });
    }
    if (path === '/api/v1/auth/me') {
      return route.fulfill({
        json: { id: SELF_USER_ID, email: 'self@example.com', displayName: 'Self User' },
      });
    }
    return route.fulfill({ json: {} });
  });

  await page.goto('/e2e/chat-file-preview/fixture.html', { waitUntil: 'domcontentloaded' });
  await page.waitForFunction(() => !!document.querySelector('scion-chat-thread'));
  await expect(page.locator('scion-chat-thread scion-chat-message')).toHaveCount(
    ARTIFACT_MESSAGES.length
  );
  return artifactRequests;
}

test('bold labeled scion://artifact link activates via click and pins version 2', async ({
  page,
}) => {
  const requests = await setupArtifactThread(page);
  const msg = page.locator(`#msg-${BOLD_LABELED_V2_MSG.id}`);
  const link = msg.locator('.md-content strong a.artifact-link');
  await expect(link).toHaveCount(1);
  await expect(link).toHaveText('Review the guide');
  await expect(link).toHaveAttribute('href', '#');
  await expect(link).toHaveAttribute('data-artifact-id', ARTIFACT_ID);
  await expect(link).toHaveAttribute('data-artifact-seq', '2');

  // Click activation opens pinned version 2 even though currentSeq is 3.
  await link.click();
  const dialog = msg.locator('scion-chat-file-preview sl-dialog.file-preview-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  await expect(dialog).toContainText(GUIDE_V2_BODY);
  expect(requests).toContain(`/api/v1/artifacts/${ARTIFACT_ID}/versions/2`);
  expect(requests).not.toContain(`/api/v1/artifacts/${ARTIFACT_ID}`);
});

test('bold labeled scion://artifact link activates via keyboard Enter and pins version 2', async ({
  page,
}) => {
  const requests = await setupArtifactThread(page);
  const msg = page.locator(`#msg-${BOLD_LABELED_V2_MSG.id}`);
  const link = msg.locator('.md-content strong a.artifact-link');
  await expect(link).toHaveCount(1);

  await link.focus();
  await page.keyboard.press('Enter');
  const dialog = msg.locator('scion-chat-file-preview sl-dialog.file-preview-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  await expect(dialog).toContainText(GUIDE_V2_BODY);
  expect(requests).toContain(`/api/v1/artifacts/${ARTIFACT_ID}/versions/2`);
  expect(requests).not.toContain(`/api/v1/artifacts/${ARTIFACT_ID}`);
});

test('plain labeled unversioned link opens latest version and preserves ordinary HTTPS links', async ({
  page,
}) => {
  const requests = await setupArtifactThread(page);
  const msg = page.locator(`#msg-${PLAIN_LABELED_UNVERSIONED_MSG.id}`);

  const artLink = msg.locator('.md-content a.artifact-link');
  await expect(artLink).toHaveCount(1);
  await expect(artLink).toHaveText('Current guide');

  const httpsLink = msg.locator('.md-content a[href="https://example.com/docs"]');
  await expect(httpsLink).toHaveCount(1);
  await expect(httpsLink).toHaveText('External docs');
  await expect(httpsLink).toHaveAttribute('target', '_blank');
  await expect(httpsLink).toHaveAttribute('rel', 'noopener noreferrer');

  await artLink.click();
  const dialog = msg.locator('scion-chat-file-preview sl-dialog.file-preview-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  await expect(dialog).toContainText(GUIDE_V3_BODY);
  expect(requests).toContain(`/api/v1/artifacts/${ARTIFACT_ID}`);
});

test('bare scion://artifact URI continues to open the pinned version preview', async ({ page }) => {
  const requests = await setupArtifactThread(page);
  const msg = page.locator(`#msg-${BARE_V2_MSG.id}`);
  const link = msg.locator('.md-content a.artifact-link');
  await expect(link).toHaveCount(1);
  await link.click();
  const dialog = msg.locator('scion-chat-file-preview sl-dialog.file-preview-dialog');
  await expect(dialog).toHaveAttribute('open', '');
  await expect(dialog).toContainText(GUIDE_V2_BODY);
  expect(requests).toContain(`/api/v1/artifacts/${ARTIFACT_ID}/versions/2`);
});

test('unsafe schemes, non-artifact scion:// paths, and malformed/case/encoded refs stay stripped', async ({
  page,
}) => {
  const requests = await setupArtifactThread(page);
  const msg = page.locator(`#msg-${UNSAFE_AND_MALFORMED_MSG.id}`);
  await expect(msg.locator('.md-content')).toHaveCount(1);
  await expect(msg.locator('.md-content a.artifact-link')).toHaveCount(0);

  const anchors = msg.locator('.md-content a');
  const count = await anchors.count();
  expect(count).toBeGreaterThan(0);
  for (let i = 0; i < count; i++) {
    const a = anchors.nth(i);
    expect(await a.getAttribute('href'), `href stripped on anchor ${i}`).toBeNull();
    expect(await a.getAttribute('data-artifact-id')).toBeNull();
  }

  // Clicking a stripped anchor does not open any preview or fetch any artifact.
  await anchors.first().click();
  await expect(
    msg.locator('scion-chat-file-preview sl-dialog.file-preview-dialog[open]')
  ).toHaveCount(0);
  expect(requests).toHaveLength(0);
});
