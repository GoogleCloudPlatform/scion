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

import { apiFetch } from '../client/api.js';
import { SAFE_HARNESS_ICON_URL_RE } from './agent-badges.js';

export const HARNESS_ICON_MAX_RAW_UPLOAD_BYTES = 4 * 1024 * 1024; // 4 MiB
export const HARNESS_ICON_SLOT = 'harness-icon';
export const HARNESS_ICON_ACCEPT =
  'image/svg+xml,image/png,image/webp,image/jpeg,image/gif,.svg,.png,.webp,.jpg,.jpeg,.gif';

const ALLOWED_MIMES = new Set([
  'image/svg+xml',
  'image/png',
  'image/webp',
  'image/jpeg',
  'image/gif',
]);

const EXT_TO_MIME: Record<string, string> = {
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.webp': 'image/webp',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.gif': 'image/gif',
};

const BUILTIN_HARNESS_KEYS = new Set([
  'claude',
  'gemini',
  'codex',
  'opencode',
  'copilot',
  'grok',
  'hermes',
  'generic',
  'shell',
]);

const BRAND_HARNESS_KEY_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

export interface HarnessIconOverride {
  dataUrl: string;
  mediaType: string;
  bytes: number;
  url: string;
}

export interface PackageHarnessIconDefault {
  url: string;
  configId: string;
  configName: string;
  configSlug: string;
  logoPath: string;
}

export interface HarnessIconsBudget {
  usedBytes: number;
  maxBytes: number;
  usedCount: number;
  maxCount: number;
}

export interface HarnessIconsCollectionResponse {
  overrides: Record<string, HarnessIconOverride>;
  packageDefaults: Record<string, PackageHarnessIconDefault>;
  budget: HarnessIconsBudget;
}

export interface HarnessIconByKeyResponse {
  key: string;
  effectiveSource: 'override' | 'package' | 'none';
  effectiveUrl?: string;
  override?: HarnessIconOverride;
  packageDefault?: PackageHarnessIconDefault;
  budget: HarnessIconsBudget;
}

interface ApiErrorPayload {
  error?: { message?: string };
}

interface NormalizeAssetPayload extends ApiErrorPayload {
  dataUrl?: string;
  mediaType?: string;
  bytes?: number;
}

export function isBuiltinHarnessKey(key: string): boolean {
  return BUILTIN_HARNESS_KEYS.has(key.trim().toLowerCase());
}

export function isSafeHarnessIconUrl(url: string | undefined): url is string {
  return typeof url === 'string' && SAFE_HARNESS_ICON_URL_RE.test(url);
}

export function resolveHarnessIconMime(filename: string, fileType: string): string {
  const normalized = (fileType || '').trim().toLowerCase();
  if (ALLOWED_MIMES.has(normalized)) {
    return normalized;
  }
  const dot = filename.lastIndexOf('.');
  if (dot >= 0) {
    const ext = filename.slice(dot).toLowerCase();
    if (Object.prototype.hasOwnProperty.call(EXT_TO_MIME, ext)) {
      return EXT_TO_MIME[ext];
    }
  }
  return '';
}

export function validateHarnessIconFile(file: File): string | null {
  if (!file || file.size <= 0) {
    return 'Selected file is empty.';
  }
  if (file.size > HARNESS_ICON_MAX_RAW_UPLOAD_BYTES) {
    return 'Image exceeds the 4 MiB maximum upload size.';
  }
  const mime = resolveHarnessIconMime(file.name, file.type);
  if (!mime) {
    return 'Unsupported image format. Allowed: SVG, PNG, WebP, JPEG, GIF.';
  }
  return null;
}

export async function normalizeHarnessIconFile(
  file: File
): Promise<{ dataUrl: string; mediaType: string; bytes: number }> {
  const validationErr = validateHarnessIconFile(file);
  if (validationErr) {
    throw new Error(validationErr);
  }
  const formData = new FormData();
  formData.append('slot', HARNESS_ICON_SLOT);
  const declaredMime = resolveHarnessIconMime(file.name, file.type);
  if (declaredMime) {
    formData.append('declared_mime', declaredMime);
  }
  formData.append('file', file, file.name);

  const res = await apiFetch('/api/v1/admin/branding/normalize-asset', {
    method: 'POST',
    body: formData,
    authErrors: 'caller',
  });
  const payload = (await res.json().catch(() => ({}))) as NormalizeAssetPayload;
  if (!res.ok) {
    throw new Error(
      payload.error?.message || `Failed to normalise uploaded image (HTTP ${res.status}).`
    );
  }
  if (!payload.dataUrl) {
    throw new Error('Hub returned an empty normalised image.');
  }
  return {
    dataUrl: payload.dataUrl,
    mediaType: payload.mediaType || declaredMime,
    bytes: payload.bytes ?? 0,
  };
}

export async function fetchHarnessIconsCollection(): Promise<HarnessIconsCollectionResponse | null> {
  const res = await apiFetch('/api/v1/admin/branding/harness-icons', { authErrors: 'caller' });
  if (res.status === 401 || res.status === 403) {
    return null;
  }
  if (!res.ok) {
    throw new Error(`Failed to load harness icons (HTTP ${res.status}).`);
  }
  return (await res.json()) as HarnessIconsCollectionResponse;
}

export async function fetchHarnessIconByKey(key: string): Promise<HarnessIconByKeyResponse | null> {
  const normalized = key.trim().toLowerCase();
  if (!BRAND_HARNESS_KEY_RE.test(normalized)) {
    return null;
  }
  const res = await apiFetch(
    `/api/v1/admin/branding/harness-icons/${encodeURIComponent(normalized)}`,
    { authErrors: 'caller' }
  );
  if (res.status === 401 || res.status === 403) {
    return null;
  }
  if (!res.ok) {
    throw new Error(`Failed to load harness icon state (HTTP ${res.status}).`);
  }
  return (await res.json()) as HarnessIconByKeyResponse;
}

export async function putHarnessIconOverride(
  key: string,
  dataUrl: string
): Promise<HarnessIconByKeyResponse> {
  const normalized = key.trim().toLowerCase();
  const res = await apiFetch(
    `/api/v1/admin/branding/harness-icons/${encodeURIComponent(normalized)}`,
    {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ dataUrl }),
      authErrors: 'caller',
    }
  );
  const payload = (await res.json().catch(() => ({}))) as HarnessIconByKeyResponse &
    ApiErrorPayload;
  if (!res.ok) {
    throw new Error(
      payload.error?.message || `Failed to save harness icon override (HTTP ${res.status}).`
    );
  }
  return payload;
}

export async function deleteHarnessIconOverride(key: string): Promise<HarnessIconByKeyResponse> {
  const normalized = key.trim().toLowerCase();
  const res = await apiFetch(
    `/api/v1/admin/branding/harness-icons/${encodeURIComponent(normalized)}`,
    {
      method: 'DELETE',
      authErrors: 'caller',
    }
  );
  const payload = (await res.json().catch(() => ({}))) as HarnessIconByKeyResponse &
    ApiErrorPayload;
  if (!res.ok) {
    throw new Error(
      payload.error?.message || `Failed to remove harness icon override (HTTP ${res.status}).`
    );
  }
  return payload;
}

export function buildLiveHarnessIconsMap(
  col: HarnessIconsCollectionResponse
): Record<string, string> {
  const next: Record<string, string> = {};
  if (col.packageDefaults) {
    for (const key of Object.keys(col.packageDefaults)) {
      if (
        BRAND_HARNESS_KEY_RE.test(key) &&
        Object.prototype.hasOwnProperty.call(col.packageDefaults, key)
      ) {
        const url = col.packageDefaults[key]?.url;
        if (isSafeHarnessIconUrl(url)) {
          next[key] = url;
        }
      }
    }
  }
  if (col.overrides) {
    for (const key of Object.keys(col.overrides)) {
      if (
        BRAND_HARNESS_KEY_RE.test(key) &&
        Object.prototype.hasOwnProperty.call(col.overrides, key)
      ) {
        const url = col.overrides[key]?.url;
        if (isSafeHarnessIconUrl(url)) {
          next[key] = url;
        }
      }
    }
  }
  return next;
}
