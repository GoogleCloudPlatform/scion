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
 * Shared types and pure helpers for Jira Cloud trigger UI surfaces (Phase D1).
 */

import type { TriggerActionSpec, TriggerMatchRuleSpec } from '../types.js';

export const JIRA_SOURCE_KIND = 'jira';

export const JIRA_PRESET_IDS = [
  'jira.asa_mentioned',
  'jira.status_changed',
  'jira.label_added',
  'jira.issue_created',
] as const;

export type JiraPresetId = (typeof JIRA_PRESET_IDS)[number];

export interface JiraTriggerSourceSettings {
  triggers_enabled: boolean;
  linked: boolean;
  warnings?: string[];
}

export interface JiraPresetFieldOptions {
  source: string;
}

export interface JiraPresetFieldSchema {
  name: string;
  type: string;
  enum?: string[];
  default?: unknown;
  required: boolean;
  help: string;
  options?: JiraPresetFieldOptions;
}

export interface JiraTriggerPresetSchema {
  id: string;
  source: string;
  version: number;
  title: string;
  description: string;
  fields: JiraPresetFieldSchema[];
  action_kinds: string[];
}

export interface JiraCompiledTriggerPreset {
  match: {
    types: string[];
    rules: TriggerMatchRuleSpec[];
  };
  subject?: {
    mode: string;
    coalesce_window?: string;
    expr?: string;
  };
  form: {
    preset: string;
    version: number;
    fields: Record<string, unknown>;
  };
  suggested_action?: TriggerActionSpec;
  suggested_actions?: TriggerActionSpec[];
}

const JIRA_ISSUE_KEY_RE = /^[A-Z][A-Z0-9_]*-\d+$/;

function extractSafeHttpsHost(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  if (trimmed.includes('://')) {
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol !== 'https:') return null;
      if (parsed.username || parsed.password) return null;
      return parsed.hostname ? parsed.hostname.toLowerCase() : null;
    } catch {
      return null;
    }
  }
  // Bare hostname form (e.g. "acme.atlassian.net")
  if (/[\s/?#@:\\]/.test(trimmed)) return null;
  try {
    const parsed = new URL(`https://${trimmed}`);
    if (parsed.protocol !== 'https:') return null;
    if (parsed.username || parsed.password) return null;
    if (!parsed.hostname || parsed.hostname.toLowerCase() !== trimmed.toLowerCase()) {
      return null;
    }
    return parsed.hostname.toLowerCase();
  } catch {
    return null;
  }
}

/**
 * Builds a validated external Jira issue URL (`https://<site>/browse/<issue_key>`)
 * ONLY from the server-provided `siteUrl` (from `GET /api/v1/projects/{id}/jira`).
 *
 * Returns `null` (caller renders plain text) if:
 * - `siteUrl` is missing, not `https:`, contains credentials, or has no host
 * - `eventSiteAttr` is present and its host does not match `siteUrl`'s host (case-insensitive)
 * - `issueKey` is missing or fails `/^[A-Z][A-Z0-9_]*-\d+$/`
 */
export function buildSafeJiraIssueUrl(
  siteUrl: string | undefined | null,
  eventSiteAttr: string | undefined | null,
  issueKey: string | undefined | null
): string | null {
  const rawSiteUrl = typeof siteUrl === 'string' ? siteUrl.trim() : '';
  const rawIssueKey = typeof issueKey === 'string' ? issueKey.trim() : '';
  if (!rawSiteUrl || !rawIssueKey) return null;
  if (!JIRA_ISSUE_KEY_RE.test(rawIssueKey)) return null;

  let parsedSite: URL;
  try {
    parsedSite = new URL(rawSiteUrl);
  } catch {
    return null;
  }

  if (parsedSite.protocol !== 'https:') return null;
  if (parsedSite.username || parsedSite.password) return null;
  if (!parsedSite.hostname) return null;

  const rawEventSite = typeof eventSiteAttr === 'string' ? eventSiteAttr.trim() : '';
  if (rawEventSite) {
    const eventHost = extractSafeHttpsHost(rawEventSite);
    if (!eventHost || eventHost !== parsedSite.hostname.toLowerCase()) {
      return null;
    }
  }

  return `${parsedSite.origin}/browse/${encodeURIComponent(rawIssueKey)}`;
}

/**
 * Extracts per-field validation error messages from a Hub 400 preset compile response.
 */
export function parseJiraPresetCompileErrors(body: unknown): {
  fieldErrors: Record<string, string>;
  messages: string[];
} {
  const fieldErrors: Record<string, string> = {};
  const messages: string[] = [];
  if (!body || typeof body !== 'object') {
    return { fieldErrors, messages };
  }
  const errObj = (body as { error?: { message?: string; details?: Record<string, unknown> } })
    .error;
  const rawFields = errObj?.details?.['fields'];
  if (Array.isArray(rawFields)) {
    for (const item of rawFields) {
      if (!item || typeof item !== 'object') continue;
      const obj = item as Record<string, unknown>;
      const field = typeof obj['field'] === 'string' ? obj['field'] : '';
      const message = typeof obj['message'] === 'string' ? obj['message'] : '';
      if (field && message) {
        fieldErrors[field] = message;
        messages.push(`${field}: ${message}`);
      } else if (message) {
        messages.push(message);
      }
    }
  }
  if (messages.length === 0 && typeof errObj?.message === 'string' && errObj.message) {
    messages.push(errObj.message);
  }
  return { fieldErrors, messages };
}
