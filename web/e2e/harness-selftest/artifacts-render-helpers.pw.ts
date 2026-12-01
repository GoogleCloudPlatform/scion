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
 * Unit checks of the artifacts-access journey's pending header read tracker
 * and per-step afterRow draining (no hub, no browser).
 */

import { expect, test } from '@playwright/test';

import { createJourney } from '../artifacts-access/journey-core.js';
import { createPendingReads } from '../artifacts-access/journey-lib.js';

test('createPendingReads drains queued and cascading reads to zero', async () => {
  const reads = createPendingReads(1_000);
  const settled: string[] = [];

  reads.track(
    new Promise<void>((resolve) => {
      setTimeout(() => {
        settled.push('first');
        // A response listener can queue a follow-up header read while the first settles.
        reads.track(
          new Promise<void>((resolveSecond) => {
            setTimeout(() => {
              settled.push('second');
              resolveSecond();
            }, 15);
          })
        );
        resolve();
      }, 15);
    })
  );
  // A rejected header read must also settle and be removed from the pending set.
  reads.track(Promise.reject(new Error('closed page')));

  expect(reads.pending).toBeGreaterThan(0);
  const remaining = await reads.drain();
  expect(remaining).toBe(0);
  expect(reads.pending).toBe(0);
  expect(settled).toEqual(['first', 'second']);
});

test('createPendingReads reports unsettled reads when drain times out', async () => {
  const reads = createPendingReads(40);
  let release!: () => void;
  const hung = new Promise<void>((resolve) => {
    release = resolve;
  });
  reads.track(hung);

  const remaining = await reads.drain();
  expect(remaining).toBe(1);
  expect(reads.pending).toBe(1);

  release();
  await expect.poll(() => reads.pending).toBe(0);
});

test('createJourney afterRow drains pending reads after every step, including on failure', async () => {
  const reads = createPendingReads(1_000);
  const drainedRows: string[] = [];
  const j = createJourney({
    keys: ['owner'] as const,
    rows: {
      S1: { role: 'owner', title: 'step 1' },
      S2: { role: 'owner', title: 'step 2 (throws)' },
      S3: { role: 'owner', title: 'step 3 (hung read)' },
    },
    remotePrefix: 'E2E_TEST',
    purpose: 'selftest',
    afterRow: async (id) => {
      const remaining = await reads.drain(50);
      drainedRows.push(id);
      if (remaining > 0) {
        throw new Error(`step ${id} left ${remaining} pending header read(s)`);
      }
    },
  });

  let step1ReadDone = false;
  const ok1 = await j.row('S1', () => {
    reads.track(
      new Promise<void>((resolve) => {
        setTimeout(() => {
          step1ReadDone = true;
          resolve();
        }, 15);
      })
    );
  });
  expect(ok1).toBe(true);
  expect(step1ReadDone).toBe(true);
  expect(reads.pending).toBe(0);

  let step2ReadDone = false;
  const ok2 = await j.row('S2', () => {
    reads.track(
      new Promise<void>((resolve) => {
        setTimeout(() => {
          step2ReadDone = true;
          resolve();
        }, 15);
      })
    );
    throw new Error('boom');
  });
  expect(ok2).toBe(false);
  expect(step2ReadDone).toBe(true);
  expect(reads.pending).toBe(0);

  let releaseHung!: () => void;
  const ok3 = await j.row('S3', () => {
    reads.track(
      new Promise<void>((resolve) => {
        releaseHung = resolve;
      })
    );
  });
  expect(ok3).toBe(false);
  expect(j.state.rows.S3?.errors.join('\n')).toContain('step S3 left 1 pending header read(s)');
  expect(drainedRows).toEqual(['S1', 'S2', 'S3']);

  releaseHung();
  await expect.poll(() => reads.pending).toBe(0);
});
