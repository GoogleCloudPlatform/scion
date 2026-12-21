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

import { describe, it, expect } from 'vitest';
import {
  MODEL_SIZE_CHIPS,
  UNKNOWN_VENDOR_MARK,
  VENDOR_MARKS,
  agentBadgeView,
  vendorMark,
} from './agent-badges.js';

describe('agent badge view', () => {
  it('has a mark for every vendor pkg/harness Vendor returns', () => {
    // pkg/harness/vendor.go harnessVendors values.
    for (const v of ['anthropic', 'google', 'openai', 'xai', 'meta']) {
      expect(VENDOR_MARKS[v]?.multiVendor ?? false, v).toBe(false);
    }
    for (const v of ['opencode', 'copilot', 'hermes']) {
      expect(VENDOR_MARKS[v]?.multiVendor, v).toBe(true);
    }
  });

  it('points every mark at an image file named after its vendor id', () => {
    for (const [vendor, mark] of Object.entries(VENDOR_MARKS)) {
      expect(mark.src, vendor).toMatch(new RegExp(`vendor-marks/${vendor}\\.png`));
    }
    expect(UNKNOWN_VENDOR_MARK.src).toMatch(/vendor-marks\/unknown\.png/);
  });

  it('maps unknown, empty and differently cased vendors', () => {
    expect(vendorMark(undefined)).toBe(UNKNOWN_VENDOR_MARK);
    expect(vendorMark('')).toBe(UNKNOWN_VENDOR_MARK);
    expect(vendorMark('acme')).toEqual({ label: 'acme', src: UNKNOWN_VENDOR_MARK.src });
    expect(vendorMark('Anthropic')).toBe(VENDOR_MARKS.anthropic);
  });

  it('shows a chip for each size alias and none for an unknown or empty size', () => {
    expect(Object.keys(MODEL_SIZE_CHIPS)).toEqual([
      'auto',
      'small',
      'medium',
      'large',
      'extra-large',
    ]);
    expect(agentBadgeView('google', 'auto').size).toEqual({ chip: 'Auto', label: 'Auto' });
    expect(agentBadgeView('google', 'AUTO').size).toEqual({ chip: 'Auto', label: 'Auto' });
    expect(agentBadgeView('google', 'medium').size?.chip).toBe('M');
    expect(agentBadgeView('google', '').size).toBeNull();
    expect(agentBadgeView('google', undefined).size).toBeNull();
    expect(agentBadgeView('google', 'huge').size).toBeNull();
  });

  it('matches the size alias case-insensitively', () => {
    expect(agentBadgeView('google', 'Large').size?.chip).toBe('L');
    expect(agentBadgeView('google', 'EXTRA-LARGE').size).toEqual({
      chip: 'XL',
      label: 'Extra large',
    });
  });

  it('shows the size chip for a multi-vendor harness when modelSize is present', () => {
    const view = agentBadgeView('hermes', 'large', 'hermes');
    expect(view.size).toEqual({ chip: 'L', label: 'Large' });
    expect(view.harnessTitle).toBe('Harness: Hermes');
    expect(view.modelTitle).toBe('Configured model size: Large');
    expect(view.title).toBe('Harness: Hermes\nConfigured model size: Large');

    const autoView = agentBadgeView('opencode', 'auto', 'opencode');
    expect(autoView.size).toEqual({ chip: 'Auto', label: 'Auto' });
    expect(autoView.title).toBe('Harness: OpenCode\nConfigured model size: Auto');
  });

  it('prefers custom /brand/harness/{name} icon over vendor mark and unknown, rejecting unsafe URLs', () => {
    // 1. Custom icon overrides built-in vendor mark and keeps size chip for single-vendor harness.
    const claudeCustom = agentBadgeView(
      'anthropic',
      'large',
      'claude',
      '/brand/harness/claude?v=1234abcd'
    );
    expect(claudeCustom.mark.src).toBe('/brand/harness/claude?v=1234abcd');
    expect(claudeCustom.mark.label).toBe('Claude');
    expect(claudeCustom.size).toEqual({ chip: 'L', label: 'Large' });
    expect(claudeCustom.title).toBe('Harness: Claude (Anthropic)\nConfigured model size: Large');

    // 2. Custom icon on a custom harness (no vendor) overrides unknown mark and keeps size chip.
    const customHarness = agentBadgeView(
      undefined,
      'medium',
      'my-harness',
      '/brand/harness/my-harness?v=deadbeef'
    );
    expect(customHarness.mark.src).toBe('/brand/harness/my-harness?v=deadbeef');
    expect(customHarness.mark.label).toBe('my-harness');
    expect(customHarness.size).toEqual({ chip: 'M', label: 'Medium' });
    expect(customHarness.title).toBe('Harness: my-harness\nConfigured model size: Medium');

    // 3. Multi-vendor harness with custom icon also keeps the size chip when present.
    const multiCustom = agentBadgeView('opencode', 'large', 'opencode', '/brand/harness/opencode');
    expect(multiCustom.mark.src).toBe('/brand/harness/opencode');
    expect(multiCustom.size).toEqual({ chip: 'L', label: 'Large' });

    // 4. Non-/brand/harness/ URLs are rejected and fall back to vendor mark / unknown.
    for (const badUrl of [
      'javascript:alert(1)',
      'https://evil.example/x.png',
      'data:image/svg+xml;base64,PHN2Zz4=',
      '/brand/harness/../logo-light',
      '/brand/harness/Claude',
    ]) {
      const fallback = agentBadgeView('anthropic', 'small', 'claude', badUrl);
      expect(fallback.mark.src).toBe(VENDOR_MARKS.anthropic.src);
    }
  });

  it('honors showHarness and showModel options independently in chip and title', () => {
    const harnessOnly = agentBadgeView('anthropic', 'large', 'claude', undefined, {
      showHarness: true,
      showModel: false,
    });
    expect(harnessOnly.size).toBeNull();
    expect(harnessOnly.title).toBe('Harness: Claude (Anthropic)');

    const modelOnly = agentBadgeView('anthropic', 'large', 'claude', undefined, {
      showHarness: false,
      showModel: true,
    });
    expect(modelOnly.size).toEqual({ chip: 'L', label: 'Large' });
    expect(modelOnly.title).toBe('Configured model size: Large');

    const neither = agentBadgeView('anthropic', 'large', 'claude', undefined, {
      showHarness: false,
      showModel: false,
    });
    expect(neither.size).toBeNull();
    expect(neither.title).toBe('');
  });
});
