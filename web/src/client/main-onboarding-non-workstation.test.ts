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
 * Onboarding redirect on incomplete system status (for example when no
 * container runtime is detected) applies only in workstation mode.
 * Non-workstation server modes must not redirect to /onboarding.
 */

import { afterAll, describe, expect, it, vi } from 'vitest';
import { BOOT_WAIT, bootMainAt, json } from './__fixtures__/main-boot.js';

vi.mock('../components/pages/home.js', () => {
  if (!customElements.get('scion-page-home')) {
    customElements.define('scion-page-home', class extends HTMLElement {});
  }
  return {};
});
vi.mock('../components/pages/onboarding.js', () => {
  if (!customElements.get('scion-page-onboarding')) {
    customElements.define('scion-page-onboarding', class extends HTMLElement {});
  }
  return {};
});

describe('main.ts onboarding redirect in non-workstation mode', () => {
  afterAll(() => {
    vi.unstubAllGlobals();
  });

  it('does not redirect to /onboarding when workstation is false and no container runtime is available', async () => {
    sessionStorage.clear();
    const { shouldRedirectToOnboarding } = await bootMainAt('/', (p) =>
      p === '/api/v1/system/status'
        ? Promise.resolve(json({ complete: false, runtimeOK: false, workstation: false }))
        : undefined
    );

    await vi.waitFor(
      () => expect(document.querySelector('scion-page-home')).not.toBeNull(),
      BOOT_WAIT
    );
    expect(document.querySelector('scion-page-onboarding')).toBeNull();
    expect(window.location.pathname).toBe('/');
    expect(sessionStorage.getItem('onboardingStatus')).toBeNull();

    // Direct predicate checks across workstation and completion states
    expect(shouldRedirectToOnboarding({ complete: false, workstation: true })).toBe(true);
    expect(shouldRedirectToOnboarding({ complete: true, workstation: true })).toBe(false);
    expect(shouldRedirectToOnboarding({ complete: false, workstation: false })).toBe(false);
    expect(shouldRedirectToOnboarding({ complete: false })).toBe(false);
  }, 15_000);
});
