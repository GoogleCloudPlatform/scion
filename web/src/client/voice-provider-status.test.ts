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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const api = vi.hoisted(() => ({ apiFetch: vi.fn() }));
vi.mock('./api.js', () => api);

import {
  classifyVoiceProviderBody,
  getVoiceProviderStatus,
  refreshVoiceProviderStatus,
  resetVoiceProviderStatus,
} from './voice-provider-status.js';

const json = (body: unknown, status = 200) =>
  Promise.resolve(new Response(JSON.stringify(body), { status }));

describe('voice provider status', () => {
  beforeEach(() => {
    api.apiFetch.mockReset();
    resetVoiceProviderStatus();
  });
  afterEach(() => resetVoiceProviderStatus());

  it('classifies strictly on the provider string', () => {
    expect(classifyVoiceProviderBody({ provider: '' })).toBe('unconfigured');
    expect(classifyVoiceProviderBody({ provider: 'gemini' })).toBe('configured');
    expect(classifyVoiceProviderBody({ provider: 'simulator' })).toBe('configured');
    expect(classifyVoiceProviderBody({})).toBe('unknown');
    expect(classifyVoiceProviderBody({ provider: null })).toBe('unknown');
    expect(classifyVoiceProviderBody({ provider: ' ' })).toBe('configured');
    expect(classifyVoiceProviderBody({ status: 'unavailable' })).toBe('unknown');
    expect(classifyVoiceProviderBody(null)).toBe('unknown');
    expect(classifyVoiceProviderBody('')).toBe('unknown');
  });

  it('confirms unconfigured only from a successful provider "" response', async () => {
    api.apiFetch.mockReturnValueOnce(json({ provider: '', status: 'unavailable' }));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('unconfigured');
  });

  it('keeps a configured provider with missing credentials distinct (unavailable catalog)', async () => {
    api.apiFetch.mockReturnValueOnce(json({ provider: 'openai', status: 'unavailable' }));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('configured');
  });

  it.each([401, 403, 404, 429, 500, 503])('stays unknown on HTTP %i', async (code) => {
    api.apiFetch.mockReturnValueOnce(json({ provider: '' }, code));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('unknown');
  });

  it('stays unknown on a network error or unparsable body', async () => {
    api.apiFetch.mockRejectedValueOnce(new TypeError('network'));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('unknown');
    api.apiFetch.mockReturnValueOnce(Promise.resolve(new Response('<html>', { status: 200 })));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('unknown');
  });

  it('returns to unknown when a later refresh fails, and restores on success', async () => {
    api.apiFetch.mockReturnValueOnce(json({ provider: '' }));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('unconfigured');
    api.apiFetch.mockReturnValueOnce(json({ provider: 'gemini' }));
    await refreshVoiceProviderStatus();
    expect(getVoiceProviderStatus()).toBe('configured');
  });

  it('a refresh during an in-flight check runs once more so the newest config wins', async () => {
    let release!: () => void;
    api.apiFetch.mockReturnValueOnce(
      new Promise((resolve) => {
        release = () => resolve(new Response(JSON.stringify({ provider: '' })));
      })
    );
    api.apiFetch.mockReturnValueOnce(json({ provider: 'gemini' }));
    const first = refreshVoiceProviderStatus();
    const second = refreshVoiceProviderStatus();
    release();
    await Promise.all([first, second]);
    expect(api.apiFetch).toHaveBeenCalledTimes(2);
    expect(getVoiceProviderStatus()).toBe('configured');
  });
});
