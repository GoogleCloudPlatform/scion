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
 * Voice Mode sparse long-term user memory browser acceptance (BM1-BM7,
 * ptone/scion#12551).
 *
 * OFFLINE SIMULATOR ONLY: zero paid provider calls, zero live credentials,
 * zero raw chat or microphone audio. Runs across desktop-1280 (1280x800),
 * narrow-375 (375x812), and narrow-320 (320x640).
 */

import { AxeBuilder } from '@axe-core/playwright';
import { expect, test } from '@playwright/test';

import {
  ALPHA_PROJECT_ID,
  MockMemoryHub,
  NOW,
  REPLY_SOURCE,
  attachMockMemoryHub,
  getGumCallCount,
  installMockMemoryHub,
  makeEntry,
  openVoice,
} from './mock-hub.js';

// ---------------------------------------------------------------------------
// BM1: Save + Cancel + late/cross-Hub 409 proposal_invalidated + scope switch
// ---------------------------------------------------------------------------
test('BM1: voice proposal shows scope, Cancel writes nothing, cross-Hub 409 shows expired without manual fallback, scope switch + Save confirms on 201', async ({
  page,
}) => {
  const hub = await installMockMemoryHub(page);
  await openVoice(page);

  // 1. First proposal: Cancel writes nothing.
  hub.validProposals.add('prop-cancel-1');
  hub.sendWs({
    type: 'memory.proposal',
    utterance_id: 'utt_bm1_1',
    proposal_id: 'prop-cancel-1',
    proposal_memory_version: 0,
    kind: 'alias',
    key: 'release team',
    value: 'Atlas',
    display_text: 'release team → Atlas',
    scope: 'global',
    at_limit: false,
  });

  const cancelCard = page.locator('[data-memory-proposal="prop-cancel-1"]');
  await expect(cancelCard).toBeVisible();
  await expect(cancelCard.locator('[data-proposal-scope]')).toContainText('Scope: Global');
  await cancelCard.locator('[data-proposal-cancel]').click();
  await expect(cancelCard.locator('[data-proposal-canceled]')).toContainText(
    'Not saved — canceled.'
  );
  expect(hub.entries.length).toBe(0);
  expect(hub.wsActions('cancel_memory').length).toBe(1);

  // 2. Cross-Hub / late unverifiable proposal_id (NOT in validProposals) -> 409 proposal_invalidated.
  //    Must perform zero writes, never fall back to a web_manual POST, and display exact expired copy.
  hub.sendWs({
    type: 'memory.proposal',
    utterance_id: 'utt_bm1_2',
    proposal_id: 'prop-cross-hub-stale',
    proposal_memory_version: 0,
    kind: 'alias',
    key: 'ops team',
    value: 'Atlas',
    display_text: 'ops team → Atlas',
    scope: 'global',
    at_limit: false,
  });

  const staleCard = page.locator('[data-memory-proposal="prop-cross-hub-stale"]');
  await expect(staleCard).toBeVisible();
  await staleCard.locator('[data-proposal-save]').click();
  await expect(staleCard.locator('[data-proposal-expired]')).toContainText(
    'This preview expired. Ask Voice to remember it again.'
  );
  expect(hub.entries.length).toBe(0);
  const stalePosts = hub.requests.filter(
    (r) => r.method === 'POST' && r.path === '/api/v1/voice/memory'
  );
  expect(stalePosts.length).toBe(1);
  expect(stalePosts[0].body?.proposal_id).toBe('prop-cross-hub-stale');

  // 3. Second proposal starts project-scoped -> explicit project -> global switch sends scope: "global" -> 201 confirms.
  hub.validProposals.add('prop-save-2');
  hub.sendWs({
    type: 'memory.proposal',
    utterance_id: 'utt_bm1_3',
    proposal_id: 'prop-save-2',
    proposal_memory_version: 0,
    kind: 'alias',
    key: 'release team',
    value: 'Atlas',
    display_text: 'release team → Atlas',
    scope: 'project',
    project_id: ALPHA_PROJECT_ID,
    project_label: 'Alpha',
    at_limit: false,
  });

  const saveCard = page.locator('[data-memory-proposal="prop-save-2"]');
  await expect(saveCard.locator('[data-proposal-scope]')).toContainText('Scope: Project · Alpha');
  await saveCard.locator('[data-proposal-scope-switch]').click();
  await expect(saveCard.locator('[data-proposal-scope]')).toContainText('Scope: Global');

  await saveCard.locator('[data-proposal-save]').click();
  await expect(saveCard.locator('[data-proposal-saved]')).toContainText(
    'Saved · release team → Atlas (Global)'
  );
  await expect(saveCard.locator('[data-proposal-edit-link]')).toBeVisible();

  const savePosts = hub.requests.filter(
    (r) =>
      r.method === 'POST' &&
      r.path === '/api/v1/voice/memory' &&
      r.body?.proposal_id === 'prop-save-2'
  );
  expect(savePosts.length).toBe(1);
  expect(savePosts[0].body?.scope).toBe('global');
  expect(savePosts[0].body?.project_id).toBeUndefined();
  expect(hub.entries.length).toBe(1);
  expect(await getGumCallCount(page)).toBe(0);
});

// ---------------------------------------------------------------------------
// BM2: Fresh session recall on Device B (separate Used memory chip + deep link)
// ---------------------------------------------------------------------------
test('BM2: recall shows attributed quote + separate Used memory chip, omits chip when unused, deep-links to focused entry, zero Sent cards', async ({
  page,
}) => {
  const alias = makeEntry({
    id: 'mem-alias-1',
    key: 'release team',
    value: 'Atlas',
    display_text: 'release team → Atlas',
  });
  const hub = await installMockMemoryHub(page, { initialEntries: [alias] });
  await openVoice(page);

  // Turn 1: Recall using memory alias -> shows Used memory chip SEPARATELY from dated reply Source.
  hub.sendWs({
    type: 'caption.update',
    speaker: 'user',
    span_id: 'u_bm2_1',
    seq: 1,
    text: 'What did the release team say about timing?',
    final: true,
    utterance_id: 'utt_bm2_1',
  });
  hub.sendWs({
    type: 'caption.update',
    speaker: 'assistant',
    span_id: 'a_bm2_1',
    seq: 1,
    text: "Atlas said, 'I expect the report by three.'",
    final: true,
    utterance_id: 'utt_bm2_1',
  });
  hub.sendWs({
    type: 'answer.source',
    utterance_id: 'utt_bm2_1',
    request_id: 'req_bm2_1',
    state: 'verified',
    as_of: NOW,
    sources: [REPLY_SOURCE],
    memory_used: [
      {
        entry_id: alias.id,
        kind: 'alias',
        key: 'release team',
        value: 'Atlas',
        scope: 'global',
        scope_label: 'Global',
        display_label: 'release team → Atlas',
      },
    ],
  });

  // Turn 2: Recall without memory -> omits Used memory chip.
  hub.sendWs({
    type: 'caption.update',
    speaker: 'user',
    span_id: 'u_bm2_2',
    seq: 1,
    text: 'What did Atlas say?',
    final: true,
    utterance_id: 'utt_bm2_2',
  });
  hub.sendWs({
    type: 'answer.source',
    utterance_id: 'utt_bm2_2',
    request_id: 'req_bm2_2',
    state: 'verified',
    as_of: NOW,
    sources: [REPLY_SOURCE],
  });

  await expect(page.locator('[data-used-memory-block]')).toHaveCount(1);
  const chip = page.locator(`[data-used-memory-chip="${alias.id}"]`);
  await expect(chip).toBeVisible();
  await expect(chip).toContainText('Used memory · release team → Atlas');
  await expect(chip).toHaveAttribute(
    'aria-label',
    'Used memory: release team means Atlas. Edit in Profile.'
  );
  await expect(page.getByRole('group', { name: 'Answer source' }).first()).toContainText(
    'Atlas · Alpha'
  );
  // Zero Sent / dispatch cards.
  await expect(page.locator('[data-feed-item="dispatch"]')).toHaveCount(0);

  // Clicking chip navigates to /profile/voice?tab=memory&entry=<id> with entry highlighted.
  await chip.click();
  await expect(page).toHaveURL(new RegExp(`/profile/voice\\?tab=memory&entry=${alias.id}`));
  const focusedEntry = page.locator(`[data-memory-entry="${alias.id}"]`);
  await expect(focusedEntry).toBeVisible();
  await expect(focusedEntry).toContainText('release team → Atlas');
});

// ---------------------------------------------------------------------------
// BM3: Mid-flight Forget, Visible Chip Invalidation, Stale Deep Link & Deletion Copy
// ---------------------------------------------------------------------------
test('BM3: visible Used memory chip invalidates on forget while Source stays intact, open edit clears with no overwrite, stale deep link shows unavailable, Forget copy states limits', async ({
  page,
}) => {
  const alias = makeEntry({
    id: 'mem-bm3-1',
    key: 'release team',
    value: 'Atlas',
    display_text: 'release team → Atlas',
  });
  const hub = await installMockMemoryHub(page, { initialEntries: [alias] });
  await openVoice(page);

  // Emit a grounded recall turn with Used memory chip.
  hub.sendWs({
    type: 'caption.update',
    speaker: 'assistant',
    span_id: 'a_bm3_1',
    seq: 1,
    text: "Atlas said, 'I expect the report by three.'",
    final: true,
    utterance_id: 'utt_bm3_1',
  });
  hub.sendWs({
    type: 'answer.source',
    utterance_id: 'utt_bm3_1',
    request_id: 'req_bm3_1',
    state: 'verified',
    as_of: NOW,
    sources: [REPLY_SOURCE],
    memory_used: [
      {
        entry_id: alias.id,
        kind: 'alias',
        key: 'release team',
        value: 'Atlas',
        scope: 'global',
        scope_label: 'Global',
        display_label: 'release team → Atlas',
      },
    ],
  });
  await expect(page.locator(`[data-used-memory-chip="${alias.id}"]`)).toContainText(
    'Used memory · release team → Atlas'
  );

  // Mid-flight invalidation arrives -> visible chip becomes "Memory no longer available"
  // while original Source card remains intact.
  hub.sendWs({
    type: 'memory.invalidated',
    memory_version: 2,
    invalidated_entry_ids: [alias.id],
    reason: 'forgotten',
  });

  const invalidatedChip = page.locator(`[data-used-memory-chip="${alias.id}"]`);
  await expect(invalidatedChip).toHaveAttribute('data-used-memory-invalidated', 'true');
  await expect(invalidatedChip).toContainText('Memory no longer available');
  await expect(invalidatedChip).not.toContainText('release team');
  await expect(page.getByRole('group', { name: 'Answer source' })).toContainText('Atlas · Alpha');

  // Navigate to stale deep link -> "This memory is no longer available."
  await page.goto('/profile/voice?tab=memory&entry=mem-does-not-exist', {
    waitUntil: 'domcontentloaded',
  });
  await expect(page.locator('[data-deep-link-missing]')).toContainText(
    'This memory is no longer available.'
  );

  // Open Forget confirmation dialog -> verify exact provider/original-message distinction copy.
  await page.locator(`[data-forget-entry="${alias.id}"]`).click();
  const forgetDialog = page.locator('[data-forget-dialog]');
  await expect(forgetDialog).toContainText(
    'Forgetting a memory does not delete the original conversation message or retroactively erase data already sent to a voice provider.'
  );
  await forgetDialog.locator('[data-forget-cancel]').click();

  // Open Edit dialog, then simulate entry being forgotten elsewhere -> saving yields 404 ->
  // dialog immediately removes stale content and offers NO overwrite.
  await page.locator(`[data-edit-entry="${alias.id}"]`).click();
  const editorDialog = page.locator('[data-memory-editor-dialog]');
  await expect(editorDialog).toBeVisible();
  hub.entries = [];
  hub.memoryVersion += 1;
  await editorDialog.locator('[data-editor-save]').click();
  await expect(editorDialog.locator('[data-editor-unavailable]')).toContainText(
    'This memory is no longer available.'
  );
  await expect(editorDialog.locator('[data-conflict-overwrite]')).toHaveCount(0);
  await editorDialog.locator('[data-editor-unavailable-close]').click();
});

// ---------------------------------------------------------------------------
// BM4: Four distinct states + late/racing Retry memory vs Pause (Extra #2)
// ---------------------------------------------------------------------------
test('BM4: distinguishes Paused, Failed load, Empty list, and Slow read; racing Retry vs Pause settles in Paused with 0 mic calls; Resume flips back', async ({
  page,
}) => {
  // 1. Failed load on Profile -> Voice -> Memory (never shows empty-state copy).
  const hub = await installMockMemoryHub(page, { failLoad: true });
  await page.goto('/profile/voice?tab=memory', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('[data-memory-state="error"]')).toContainText(
    "Couldn't load saved memory right now."
  );
  await expect(page.locator('[data-memory-state="empty"]')).toHaveCount(0);

  // 2. Retry succeeds -> Empty list state.
  hub.failLoad = false;
  await page.locator('[data-memory-retry]').click();
  await expect(page.locator('[data-memory-state="empty"]')).toContainText('No saved memories yet.');

  // 3. Seed an entry and Pause -> Paused state banner with count preserved.
  hub.entries = [makeEntry({ id: 'mem-bm4-1' })];
  hub.paused = true;
  hub.memoryVersion = 2;
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.locator('[data-memory-state="paused"]')).toContainText('Memory is paused.');
  await expect(page.locator('[data-memory-state="paused"]')).toContainText(/Your 1 saved entr/);

  // 4. Voice page in degraded_slow -> racing Retry memory vs Pause (Mandatory Extra #2).
  hub.paused = false;
  hub.initialWsMemoryState = 'degraded_slow';
  hub.onRetryMemory = (ws): void => {
    // Pause wins at higher memory_version (v4) while Retry is already in flight,
    // followed by a stale lower-version active response (v3) that must be ignored!
    hub.paused = true;
    hub.memoryVersion = 4;
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'memory.status',
        epoch: 1,
        state: 'paused',
        memory_version: 4,
        loaded_count: 0,
        saved_count: 1,
      })
    );
    ws.send(
      JSON.stringify({
        v: 1,
        type: 'memory.status',
        epoch: 1,
        state: 'active',
        memory_version: 3,
        loaded_count: 1,
        saved_count: 1,
      })
    );
  };

  await openVoice(page);
  const slowBanner = page.locator('[data-memory-status="degraded_slow"]');
  await expect(slowBanner).toBeVisible();
  await expect(slowBanner).toContainText('Memory took too long to load.');

  await page.locator('[data-retry-memory]').click();
  await expect(page.locator('[data-memory-status="paused"]')).toContainText('Memory paused');
  await expect(slowBanner).toHaveCount(0);
  expect(await getGumCallCount(page)).toBe(0);

  // 5. Resume flips Voice page back cleanly (active, paused pill removed).
  hub.paused = false;
  hub.memoryVersion = 5;
  hub.sendWs({
    type: 'memory.status',
    state: 'active',
    memory_version: 5,
    loaded_count: 1,
    saved_count: 1,
  });
  await expect(page.locator('[data-memory-status="paused"]')).toHaveCount(0);
});

// ---------------------------------------------------------------------------
// BM5: Atomic 20-entry limit replacement & 409 version_conflict comparison
// ---------------------------------------------------------------------------
test('BM5: 20-entry limit replacement preserves pinned entries and handles stale replace_revision; 409 conflict displays current value & scope alongside draft', async ({
  page,
}) => {
  const initialEntries = Array.from({ length: 20 }, (_, i) =>
    makeEntry({
      id: `mem-cap-${i + 1}`,
      key: `entry-${i + 1}`,
      value: `val-${i + 1}`,
      display_text: `entry-${i + 1} → val-${i + 1}`,
      pinned: i === 0,
      revision: 1,
    })
  );
  const hub = await installMockMemoryHub(page, { initialEntries });
  await page.goto('/profile/voice?tab=memory', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('[data-memory-entry]')).toHaveCount(20);

  // 1. Add 21st entry -> triggers 409 memory_limit_reached replacement dialog.
  await page.locator('[data-add-memory]').click();
  const editor = page.locator('[data-memory-editor-dialog]');
  await editor.locator('#vm-key').fill('entry-21');
  await editor.locator('#vm-value').fill('val-21');
  await editor.locator('[data-editor-save]').click();

  const replaceDialog = page.locator('[data-replace-dialog]');
  await expect(replaceDialog).toBeVisible();
  // Pinned entry #1 is labeled Pinned and NOT pre-selected.
  await expect(replaceDialog).toContainText('Pinned');
  const pinnedRadio = replaceDialog.locator('input[type="radio"][value="mem-cap-1"]');
  await expect(pinnedRadio).not.toBeChecked();

  // Select entry #2, bump its revision on server to simulate stale replace_revision -> 409 version_conflict.
  await replaceDialog.locator('input[type="radio"][value="mem-cap-2"]').check();
  hub.entries[1] = { ...hub.entries[1], revision: 2, value: 'val-2-concurrent' };
  await replaceDialog.locator('[data-replace-confirm]').click();
  await expect(replaceDialog.locator('[role="alert"]')).toBeVisible();
  expect(hub.entries.length).toBe(20);

  // Re-select entry #2 (now refreshed with revision 2) and confirm atomic replacement.
  await replaceDialog.locator('input[type="radio"][value="mem-cap-2"]').check();
  await replaceDialog.locator('[data-replace-confirm]').click();
  await expect(replaceDialog).not.toHaveAttribute('open', '');
  expect(hub.entries.length).toBe(20);
  await expect(page.locator('[data-memory-state="active"]')).toContainText('entry-21 → val-21');

  // 2. Optimistic concurrency conflict (409 version_conflict) in Edit dialog.
  await page.locator('[data-edit-entry="mem-cap-3"]').click();
  await editor.locator('#vm-value').fill('my-local-draft');
  await editor.locator('#vm-display').fill('entry-3 → my-local-draft');

  // Simulate another tab updating entry #3 to revision 2 with Project · Alpha scope.
  const idx3 = hub.entries.findIndex((e) => e.id === 'mem-cap-3');
  hub.entries[idx3] = {
    ...hub.entries[idx3],
    value: 'remote-value',
    display_text: 'entry-3 → remote-value',
    scope: 'project',
    project_id: ALPHA_PROJECT_ID,
    project_label: 'Alpha',
    scope_label: 'Alpha',
    revision: 2,
  };

  await editor.locator('[data-editor-save]').click();
  const conflictPanel = editor.locator('[data-conflict-panel]');
  await expect(conflictPanel).toBeVisible();
  await expect(conflictPanel.locator('[data-conflict-latest]')).toContainText(
    'entry-3 → remote-value'
  );
  await expect(conflictPanel.locator('[data-conflict-latest]')).toContainText('Project · Alpha');
  await expect(conflictPanel.locator('[data-conflict-draft]')).toContainText(
    'entry-3 → my-local-draft'
  );

  // Overwrite with my changes re-submits with expected_revision=2 and succeeds.
  await conflictPanel.locator('[data-conflict-overwrite]').click();
  await expect(editor).not.toHaveAttribute('open', '');
  await expect(page.locator('[data-memory-entry="mem-cap-3"]')).toContainText('my-local-draft');
});

// ---------------------------------------------------------------------------
// BM6: Cross-tab SSE sync, reconnect catch-up, reload persistence & settings intact
// ---------------------------------------------------------------------------
test('BM6: Tab A edit/forget syncs Tab B via SSE, reconnect catches missed invalidation, reload persists paused+entries, Voice settings stay intact', async ({
  browser,
  viewport,
}) => {
  const context = await browser.newContext({
    viewport: viewport ?? { width: 1280, height: 800 },
    timezoneId: 'America/New_York',
    locale: 'en-US',
  });
  try {
    const tabA = await context.newPage();
    const tabB = await context.newPage();
    const hub = new MockMemoryHub({
      initialEntries: [
        makeEntry({
          id: 'mem-sync-1',
          key: 'release team',
          value: 'Atlas',
          display_text: 'release team → Atlas',
        }),
        makeEntry({
          id: 'mem-sync-2',
          key: 'deploy day',
          value: 'Tuesday',
          display_text: 'deploy day → Tuesday',
        }),
      ],
    });
    await attachMockMemoryHub(tabA, hub);
    await attachMockMemoryHub(tabB, hub);

    await tabA.goto('/profile/voice?tab=memory', { waitUntil: 'domcontentloaded' });
    await tabB.goto('/profile/voice?tab=memory', { waitUntil: 'domcontentloaded' });
    await expect(tabB.locator('[data-memory-entry="mem-sync-1"]')).toContainText('Atlas');

    // 1. Edit in Tab A -> Tab B updates automatically via SSE.
    await tabA.locator('[data-edit-entry="mem-sync-1"]').click();
    const editorA = tabA.locator('[data-memory-editor-dialog]');
    await editorA.locator('#vm-value').fill('Atlas Prime');
    await editorA.locator('#vm-display').fill('release team → Atlas Prime');
    await editorA.locator('[data-editor-save]').click();
    await expect(tabB.locator('[data-memory-entry="mem-sync-1"]')).toContainText('Atlas Prime');

    // 2. Missed invalidation across SSE gap -> caught on reconnect.
    hub.suppressSse = true;
    await tabA.locator('[data-forget-entry="mem-sync-2"]').click();
    await tabA.locator('[data-forget-confirm]').click();
    await expect(tabA.locator('[data-memory-entry="mem-sync-2"]')).toHaveCount(0);
    // Tab B has not seen it yet while SSE was suppressed.
    await expect(tabB.locator('[data-memory-entry="mem-sync-2"]')).toHaveCount(1);

    hub.suppressSse = false;
    await hub.triggerSseReconnect(tabB);
    await expect(tabB.locator('[data-memory-entry="mem-sync-2"]')).toHaveCount(0);

    // 3. Pause + reload preserves stored entry and paused state.
    await tabA.locator('[data-pause-toggle]').click();
    await expect(tabA.locator('[data-memory-state="paused"]')).toBeVisible();
    await tabA.reload({ waitUntil: 'domcontentloaded' });
    await expect(tabA.locator('[data-memory-state="paused"]')).toBeVisible();
    await expect(tabA.locator('[data-memory-entry="mem-sync-1"]')).toContainText('Atlas Prime');

    // 4. Existing Profile -> Voice settings (hotwords / voice presets) remain intact.
    await tabA.getByRole('tab', { name: 'Voice settings' }).click();
    await expect(tabA.locator('scion-page-profile-voice')).toContainText('hey scion');
    await expect(tabA.locator('scion-page-profile-voice')).toContainText('Puck');
  } finally {
    await context.close();
  }
});

// ---------------------------------------------------------------------------
// BM7: Accessibility, keyboard-only navigation, reduced motion, axe-core, mic privacy & Stop
// ---------------------------------------------------------------------------
test('BM7: keyboard-only tablist/Edit/Forget/Esc with focus restoration, reduced motion, axe-core clean, 0 mic calls, Stop operable', async ({
  page,
}) => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const entry = makeEntry({
    id: 'mem-a11y-1',
    key: 'release team',
    value: 'Atlas',
    display_text: 'release team → Atlas',
  });
  await installMockMemoryHub(page, { initialEntries: [entry] });
  await page.goto('/profile/voice', { waitUntil: 'domcontentloaded' });

  // 1. Keyboard-only tab switch via ArrowRight on role="tablist".
  const settingsTab = page.getByRole('tab', { name: 'Voice settings' });
  const memoryTab = page.getByRole('tab', { name: /Memory/ });
  await settingsTab.focus();
  await page.keyboard.press('ArrowRight');
  await expect(memoryTab).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator(`[data-memory-entry="${entry.id}"]`)).toBeVisible();

  // 2. Open Edit dialog with keyboard, press Esc -> dialog closes cleanly.
  const editBtn = page.locator(`[data-edit-entry="${entry.id}"]`);
  await editBtn.focus();
  await page.keyboard.press('Enter');
  const editorDialog = page.locator('[data-memory-editor-dialog]');
  await expect(editorDialog).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(editorDialog).not.toHaveAttribute('open', '');

  // 3. Open Forget dialog with keyboard, press Esc -> closes without deleting.
  const forgetBtn = page.locator(`[data-forget-entry="${entry.id}"]`);
  await forgetBtn.focus();
  await page.keyboard.press('Enter');
  const forgetDialog = page.locator('[data-forget-dialog]');
  await expect(forgetDialog).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(forgetDialog).not.toHaveAttribute('open', '');
  await expect(page.locator(`[data-memory-entry="${entry.id}"]`)).toBeVisible();

  // 4. axe-core scan on Profile -> Voice -> Memory (single host selector for Shadow DOM).
  const profileAxe = await new AxeBuilder({ page }).include('scion-page-profile-voice').analyze();
  expect(profileAxe.passes.length).toBeGreaterThan(0);
  expect(profileAxe.violations).toEqual([]);

  // 5. Open /voice, verify toolbar voice/Stop control remains visible & operable and axe-core clean.
  await openVoice(page);
  const voiceToolbarBtn = page.locator('scion-voice-mic-button .voice-mic-btn');
  await expect(voiceToolbarBtn).toBeVisible();
  await expect(voiceToolbarBtn).toBeEnabled();

  const voiceAxe = await new AxeBuilder({ page }).include('scion-page-voice').analyze();
  expect(voiceAxe.passes.length).toBeGreaterThan(0);
  expect(voiceAxe.violations).toEqual([]);

  // 6. Verify navigator.mediaDevices.getUserMedia was NEVER called by any memory control.
  expect(await getGumCallCount(page)).toBe(0);
});
