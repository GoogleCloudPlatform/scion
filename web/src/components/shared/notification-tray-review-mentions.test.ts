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

import { describe, expect, it } from 'vitest';
import type { Notification } from '../../shared/types.js';
import {
  ARTIFACT_REVIEW_MENTION_KIND,
  notificationFromEvent,
  reviewSummaryExcerpt,
  reviewSummaryLink,
} from './notification-tray.js';

describe('notification-tray artifact_review_mention deep linking', () => {
  const projectId = '11111111-1111-4111-8111-111111111111';
  const artifactId = '22222222-2222-4222-8222-222222222222';

  it('builds /v/{seq}#comment-{index} from structured fields only', () => {
    const n: Notification = {
      id: 'n-1',
      subscriptionId: '',
      agentId: '00000000-0000-0000-0000-000000000000',
      projectId,
      subscriberType: 'user',
      subscriberId: 'u-1',
      status: 'ARTIFACT_REVIEW_MENTIONED',
      message: 'Reviewer mentioned you in a review comment (v3):',
      dispatched: false,
      acknowledged: false,
      createdAt: '2026-12-13T16:00:00Z',
      kind: ARTIFACT_REVIEW_MENTION_KIND,
      resourceType: 'artifact',
      resourceId: artifactId,
      excerpt: 'Hey @alice please check /projects/evil/artifacts/evil',
      versionSeq: 3,
      commentIndex: 2,
    };

    expect(reviewSummaryLink(n)).toBe(
      `/projects/${projectId}/artifacts/${artifactId}/v/3#comment-2`
    );
    expect(reviewSummaryExcerpt(n)).toBe('Hey @alice please check /projects/evil/artifacts/evil');
  });

  it('preserves versionSeq and commentIndex from SSE notificationFromEvent', () => {
    const evt = notificationFromEvent(
      {
        id: 'n-2',
        agentId: '00000000-0000-0000-0000-000000000000',
        projectId,
        subscriberId: 'u-1',
        status: 'ARTIFACT_REVIEW_MENTIONED',
        message: 'Reviewer mentioned you in a review comment (v4):',
        createdAt: '2026-12-13T16:00:00Z',
        kind: ARTIFACT_REVIEW_MENTION_KIND,
        resourceType: 'artifact',
        resourceId: artifactId,
        excerpt: '@alice check this',
        versionSeq: 4,
        commentIndex: 5,
      },
      'u-1'
    );
    expect(evt).not.toBeNull();
    expect(evt!.versionSeq).toBe(4);
    expect(evt!.commentIndex).toBe(5);
    expect(reviewSummaryLink(evt!)).toBe(
      `/projects/${projectId}/artifacts/${artifactId}/v/4#comment-5`
    );
  });
});
