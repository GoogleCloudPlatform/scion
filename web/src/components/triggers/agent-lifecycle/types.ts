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

import type { TriggerActionSpec } from '../types.js';

export const AGENT_LIFECYCLE_SOURCE_KIND = 'agent_lifecycle';

export const AGENT_LIFECYCLE_PRESET_IDS = [
  'agent_lifecycle.agent_stalled',
  'agent_lifecycle.agent_errored',
  'agent_lifecycle.agent_stopped',
] as const;

export interface AgentLifecyclePresetFieldSchema {
  name: string;
  type: 'string' | 'enum' | 'boolean';
  enum?: string[];
  default?: unknown;
  required: boolean;
  help: string;
}

export interface AgentLifecycleTriggerPresetSchema {
  id: string;
  source: string;
  version: number;
  title: string;
  description: string;
  fields: AgentLifecyclePresetFieldSchema[];
  action_kinds: string[];
}

export interface AgentLifecycleCompiledPresetRule {
  dialect: string;
  expr: string;
}

export interface AgentLifecycleCompiledTriggerPreset {
  match: {
    types: string[];
    rules: AgentLifecycleCompiledPresetRule[];
  };
  subject?: {
    mode: 'new' | 'skip' | 'reuse';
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

export function parseAgentLifecyclePresetCompileErrors(body: unknown): {
  fieldErrors: Record<string, string>;
  messages: string[];
} {
  const fieldErrors: Record<string, string> = {};
  const messages: string[] = [];
  if (!body || typeof body !== 'object') {
    return { fieldErrors, messages };
  }
  const errObj = (body as { error?: unknown }).error;
  if (!errObj || typeof errObj !== 'object') {
    return { fieldErrors, messages };
  }
  const details = (errObj as { details?: unknown }).details;
  if (details && typeof details === 'object') {
    const fields = (details as { fields?: unknown }).fields;
    if (Array.isArray(fields)) {
      for (const item of fields) {
        if (!item || typeof item !== 'object') continue;
        const f = item as { field?: unknown; message?: unknown };
        const fieldName = typeof f.field === 'string' ? f.field : '';
        const msg = typeof f.message === 'string' ? f.message : '';
        if (fieldName && msg) {
          fieldErrors[fieldName] = msg;
          messages.push(`${fieldName}: ${msg}`);
        } else if (msg) {
          messages.push(msg);
        }
      }
    }
  }
  if (messages.length === 0) {
    const topMsg = (errObj as { message?: unknown }).message;
    if (typeof topMsg === 'string' && topMsg.trim()) {
      messages.push(topMsg.trim());
    }
  }
  return { fieldErrors, messages };
}
