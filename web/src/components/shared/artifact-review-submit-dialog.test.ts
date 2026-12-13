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

import { describe, it, expect, beforeEach, afterEach } from 'vitest';

import './artifact-review-submit-dialog.js';
import type { ScionReviewSubmitDialog } from './artifact-review-submit-dialog.js';
import type { MentionsCheckResponse } from '../../client/artifacts.js';

describe('scion-review-submit-dialog', () => {
  let el: ScionReviewSubmitDialog;

  beforeEach(async () => {
    el = document.createElement('scion-review-submit-dialog') as ScionReviewSubmitDialog;
    document.body.appendChild(el);
    await el.updateComplete;
  });

  afterEach(() => {
    el.remove();
  });

  const sampleCheck: MentionsCheckResponse = {
    canGrant: true,
    recipients: [
      {
        handle: 'alice',
        kind: 'user',
        ref: 'u-alice',
        displayName: 'Alice Reader',
        status: 'will_notify',
        canRead: true,
      },
      {
        handle: 'bob@example.com',
        kind: 'user',
        ref: 'u-bob',
        displayName: 'Bob SameProj',
        accountStatus: 'invited',
        status: 'no_access',
        canRead: false,
        canGrant: true,
        allowedGrantPermissions: ['read', 'review'],
        defaultGrantPermission: 'read',
      },
      {
        handle: 'home-bot',
        kind: 'agent',
        ref: 'a-home',
        displayName: 'Home Bot',
        status: 'no_access',
        canRead: false,
        canGrant: true,
        allowedGrantPermissions: ['read'],
        defaultGrantPermission: 'read',
      },
      {
        handle: 'cross-user',
        kind: 'user',
        ref: 'u-cross',
        displayName: 'Cross User',
        status: 'no_access',
        canRead: false,
        canGrant: false,
      },
    ],
    unresolved: ['mystery'],
    truncated: true,
  };

  it('renders notified, no-access, grant controls, unresolved, and truncation note', async () => {
    const p = el.prompt(sampleCheck);
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.textContent).toContain('Will be notified (1)');
    expect(root.textContent).toContain('Alice Reader');
    expect(root.textContent).toContain("Won't be notified — no read access (3)");
    expect(root.textContent).toContain('Bob SameProj');
    expect(root.textContent).toContain('Invited');
    expect(root.textContent).toContain('Home Bot');
    expect(root.textContent).toContain('Cross User');
    expect(root.textContent).toContain('Not in this project — use Manage Access');
    expect(root.textContent).toContain('@mystery');
    expect(root.textContent).toContain('Showing the first 10 mentioned recipients');

    // Grant checkboxes are unchecked by default.
    const bobRow = root.querySelector('[data-recipient="user:u-bob"]')!;
    const bobCb = bobRow.querySelector('sl-checkbox') as HTMLElement;
    expect(bobCb.hasAttribute('checked')).toBe(false);
    const bobSelect = bobRow.querySelector('sl-select') as HTMLElement & {
      value: string;
    };
    expect(bobSelect).not.toBeNull();
    expect(bobSelect.value).toBe('read');
    expect(bobSelect.hasAttribute('disabled')).toBe(true);

    // Agent row has no sl-select (View only).
    const botRow = root.querySelector('[data-recipient="agent:a-home"]')!;
    expect(botRow.querySelector('sl-select')).toBeNull();
    expect(botRow.querySelector('sl-checkbox')).not.toBeNull();

    // Cross-project row has no grant checkbox.
    const crossRow = root.querySelector('[data-recipient="user:u-cross"]')!;
    expect(crossRow.querySelector('sl-checkbox')).toBeNull();

    // Cancel resolves null.
    const cancelBtn = root.querySelector('sl-button[variant="default"]') as HTMLElement;
    cancelBtn.click();
    await expect(p).resolves.toBeNull();
  });

  it('collects selected grants with chosen permission and suppressMentionNotifications', async () => {
    const p = el.prompt(sampleCheck);
    await el.updateComplete;
    const root = el.shadowRoot!;

    // Check Bob and change his permission to review.
    const bobRow = root.querySelector('[data-recipient="user:u-bob"]')!;
    const bobCb = bobRow.querySelector('sl-checkbox') as HTMLElement & { checked: boolean };
    bobCb.checked = true;
    bobCb.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    const bobSelect = bobRow.querySelector('sl-select') as HTMLElement & {
      value: string;
    };
    expect(bobSelect.hasAttribute('disabled')).toBe(false);
    bobSelect.value = 'review';
    bobSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    // Bubbled sl-hide from nested sl-select must NOT dismiss the dialog.
    bobSelect.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
    await el.updateComplete;

    // Check Home Bot (defaults to read).
    const botRow = root.querySelector('[data-recipient="agent:a-home"]')!;
    const botCb = botRow.querySelector('sl-checkbox') as HTMLElement & { checked: boolean };
    botCb.checked = true;
    botCb.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    // Toggle "Send without notifying".
    const optOutCb = root.querySelector('.opt-out-box sl-checkbox') as HTMLElement & {
      checked: boolean;
    };
    optOutCb.checked = true;
    optOutCb.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    const submitBtn = root.querySelector('sl-button[variant="primary"]') as HTMLElement;
    expect(submitBtn.textContent?.trim()).toBe('Submit without notifying');
    submitBtn.click();

    await expect(p).resolves.toEqual({
      grants: [
        { kind: 'user', ref: 'u-bob', permission: 'review' },
        { kind: 'agent', ref: 'a-home', permission: 'read' },
      ],
      suppressMentionNotifications: true,
    });
  });

  it('shows informational no-access note for canReview-only callers', async () => {
    const p = el.prompt({
      canGrant: false,
      recipients: [
        {
          handle: 'bob',
          kind: 'user',
          ref: 'u-bob',
          displayName: 'Bob',
          status: 'no_access',
          canRead: false,
          canGrant: false,
        },
      ],
      unresolved: [],
      truncated: false,
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.textContent).toContain("Won't be notified — no read access.");
    expect(root.querySelector('[data-recipient="user:u-bob"] sl-checkbox')).toBeNull();

    const submitBtn = root.querySelector('sl-button[variant="primary"]') as HTMLElement;
    submitBtn.click();
    await expect(p).resolves.toEqual({
      grants: [],
      suppressMentionNotifications: false,
    });
  });
});
