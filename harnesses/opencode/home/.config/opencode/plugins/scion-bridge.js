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

// Scion hook bridge plugin for OpenCode 2.0 (@opencode/cli >= 2.5.0).
//
// OpenCode 2.0's plugin runtime (`PluginModule.loadServer`) validates the
// default export structurally against `{ id, setup }` (with zero external
// runtime imports required, so `node --test scion-bridge.test.mjs` can import
// the pure routing helpers directly without installing `@opencode/plugin`).
//
// Bus events arrive on `ctx.event.subscribe({ signal })` as
// `{ id, created, type, data, ... }`. Tool execution hooks register via
// `ctx.tool.hook("execute.before" | "execute.after", handler)` with a single
// mutable `event` object (`event.input` holds args; `event.status` is
// `"completed"` or `"error"` on `execute.after`).
//
// Per-step model usage is derived from `session.step.started` (model-start,
// carrying `data.model`), `session.step.ended` (model-end, carrying `tokens`
// and `cost`, joined to `model` by `assistantMessageID`), and non-aborted
// `session.step.failed` (failed model-end). Note that OpenCode 2.0 emits
// `session.step.ended` after tool execution completes on tool-calling steps.
//
// Streaming events (`session.text.delta`, `session.usage.updated`, etc.) hit
// the default `switch` branch and return `[]` synchronously before any
// `execSync` call, so a busy stream never spawns a process per chunk.

import { execSync } from 'node:child_process';

const HOOK_TIMEOUT_MS = 5000;

function emitHookEvent(eventName, data) {
  try {
    const payload = JSON.stringify({
      hook_event_name: eventName,
      ...data,
    });
    execSync('sciontool hook --dialect=opencode', {
      input: payload,
      stdio: ['pipe', 'ignore', 'ignore'],
      timeout: HOOK_TIMEOUT_MS,
    });
  } catch (err) {
    // Best-effort — never crash the plugin.
    if (process.env.SCION_HOOK_DEBUG) {
      console.error(`[scion-bridge] ${eventName}: ${err.message}`);
    }
  }
}

function nonNegativeFinite(v) {
  return typeof v === 'number' && Number.isFinite(v) && v >= 0 ? Math.trunc(v) : undefined;
}

function firstNonEmptyString(...values) {
  for (const v of values) {
    if (typeof v === 'string') {
      const trimmed = v.trim();
      if (trimmed.length > 0) return trimmed;
    }
  }
  return undefined;
}

// MAX_CACHE_ENTRIES bounds every per-session/per-message cache below. A
// long-lived process never gets a natural point to forget old sessions or
// messages, so without a cap these grow for the life of the process. Eviction
// is FIFO by insertion order (Map/Set preserve it, and re-adding an existing
// key does not move it).
const MAX_CACHE_ENTRIES = 4096;

// evictOldest trims a Map or Set (both expose .size, .keys(), .delete()) down
// to maxEntries by removing entries in insertion order, oldest first.
function evictOldest(collection, maxEntries) {
  while (collection.size > maxEntries) {
    const oldestKey = collection.keys().next().value;
    collection.delete(oldestKey);
  }
}

// ---------------------------------------------------------------------------
// Pure event-routing core.
//
// Exported so a JS unit test can drive it directly against captured (or
// synthetic) bus events without spawning sciontool. No I/O happens here;
// `route()` only returns the list of {name, data} hook emissions a caller
// should make for one bus event, given the bridge's running state.
// ---------------------------------------------------------------------------

// createBridgeState returns the mutable, per-plugin-instance state route()
// needs across calls:
//   - modelByMessage: assistantMessageID -> { providerID, modelID } for
//     joining `model` onto `session.step.ended` / `session.step.failed`;
//   - startedStepIds: assistantMessageID set for deduplicating retry
//     `session.step.started` events so each logical step emits one
//     model-start -> model-end pair;
//   - seenModelEnds: `${sessionID}:${assistantMessageID}` set for
//     duplicate-delivery protection on model-end;
//   - childSessionIds: sessionID set for background subagent child sessions
//     (populated from `session.created` with truthy `data.parentID`).
export function createBridgeState() {
  return {
    modelByMessage: new Map(),
    startedStepIds: new Set(),
    seenModelEnds: new Set(),
    childSessionIds: new Set(),
  };
}

// ERROR_NAME_RE accepts V2 structured error types (e.g.
// "provider.invalid-request", "provider.rate-limit", "provider.internal",
// "aborted"): identifier with dots/underscores/hyphens, bounded to 64 chars.
const ERROR_NAME_RE = /^[A-Za-z][A-Za-z0-9_.-]{0,63}$/;

// sessionErrorText renders an OpenCode 2.0 structured error object
// ({ type, status, message, response, ... }) for telemetry. It carries only
// structured fields: `type` and, when present, numeric HTTP `status` — e.g.
// "provider.rate-limit (status 429)" or "provider.invalid-request (status 400)".
// Free-text fields (message, response.body, headers, URLs) are never read or
// emitted so credentials or account details cannot leak into telemetry.
export function sessionErrorText(err) {
  const rawType = typeof err?.type === 'string' ? err.type.trim() : '';
  const name = ERROR_NAME_RE.test(rawType) ? rawType : 'session error';
  const status = Number(err?.status);
  if (Number.isInteger(status) && status >= 100 && status <= 599) {
    return `${name} (status ${status})`;
  }
  return name;
}

// extractStepTokens converts OpenCode 2.0 `session.step.ended` /
// `session.step.failed` token fields to Scion's canonical hook payload keys.
//
// OpenCode 2.5.0 omits `tokens.total` and reports `tokens.output` exclusive of
// `tokens.reasoning`. Canonical Scion `output_tokens` includes reasoning
// (design §3.2), so the sum happens here once.
//
// When `tokens` is absent/non-object, no valid non-negative token fields are
// present, or every defined token field is 0 alongside an absent/zero `cost`,
// usage is treated as unknown (design §3.7) and no token fields are emitted so
// analytics records TokenStatus="not_reported". Otherwise every defined
// non-negative field is emitted, including measured 0s.
function extractStepTokens(tokens, cost) {
  if (!tokens || typeof tokens !== 'object') return {};
  const input = nonNegativeFinite(tokens.input);
  const rawOutput = nonNegativeFinite(tokens.output);
  const reasoning = nonNegativeFinite(tokens.reasoning);
  const output = rawOutput !== undefined ? rawOutput + (reasoning ?? 0) : undefined;
  const cacheRead = nonNegativeFinite(tokens.cache?.read);
  const cacheWrite = nonNegativeFinite(tokens.cache?.write);

  const defined = [input, output, cacheRead, cacheWrite, reasoning].filter((v) => v !== undefined);
  const finiteCost = typeof cost === 'number' && Number.isFinite(cost) ? cost : undefined;
  const unknownUsage =
    defined.length === 0 ||
    (defined.every((v) => v === 0) && (finiteCost === undefined || finiteCost === 0));
  if (unknownUsage) return {};

  const out = {};
  if (input !== undefined) out.input_tokens = input;
  if (output !== undefined) out.output_tokens = output;
  if (cacheRead !== undefined) out.cached_tokens = cacheRead;
  if (cacheWrite !== undefined) out.cache_write_tokens = cacheWrite;
  if (reasoning !== undefined) out.reasoning_tokens = reasoning;
  return out;
}

// route computes the hook emissions for one raw OpenCode 2.0 bus event
// ({ id, created, type, data, ... }). It never throws and returns [] for
// anything not relevant to Scion telemetry.
export function route(state, event) {
  if (!event || typeof event.type !== 'string') return [];

  switch (event.type) {
    case 'session.created':
      return routeSessionCreated(state, event);
    case 'session.execution.started':
      return routeSessionExecutionStarted(state, event);
    case 'session.execution.succeeded':
      return routeSessionExecutionSucceeded(state, event);
    case 'session.execution.failed':
      return routeSessionExecutionFailed(state, event);
    case 'session.execution.interrupted':
      return routeSessionExecutionInterrupted(state, event);
    case 'session.step.started':
      return routeSessionStepStarted(state, event);
    case 'session.step.ended':
      return routeSessionStepEnded(state, event);
    case 'session.step.failed':
      return routeSessionStepFailed(state, event);
    case 'permission.asked':
      return routePermissionAsked(event);
    case 'permission.replied':
      return routePermissionReplied(event);
    default:
      return [];
  }
}

// routeSessionCreated tracks background subagent child sessions (those with a
// truthy `data.parentID`) in `childSessionIds` and excludes them from
// `session-start`. Top-level and forked sessions (no `parentID`) emit
// `session.created`.
function routeSessionCreated(state, event) {
  const data = event.data;
  const sessionID = firstNonEmptyString(data?.sessionID);
  if (!sessionID) return [];
  if (data.parentID) {
    state.childSessionIds.add(sessionID);
    evictOldest(state.childSessionIds, MAX_CACHE_ENTRIES);
    return [];
  }
  return [{ name: 'session.created', data: { session_id: sessionID } }];
}

function routeSessionExecutionStarted(state, event) {
  const sessionID = firstNonEmptyString(event.data?.sessionID);
  if (!sessionID || state.childSessionIds.has(sessionID)) return [];
  return [{ name: 'session.execution.started', data: { session_id: sessionID } }];
}

function routeSessionExecutionSucceeded(state, event) {
  const sessionID = firstNonEmptyString(event.data?.sessionID);
  if (!sessionID || state.childSessionIds.has(sessionID)) return [];
  return [{ name: 'session.execution.succeeded', data: { session_id: sessionID } }];
}

function routeSessionExecutionFailed(state, event) {
  const sessionID = firstNonEmptyString(event.data?.sessionID);
  if (!sessionID || state.childSessionIds.has(sessionID)) return [];
  return [{
    name: 'session.execution.failed',
    data: {
      session_id: sessionID,
      error: sessionErrorText(event.data?.error),
    },
  }];
}

function routeSessionExecutionInterrupted(state, event) {
  const sessionID = firstNonEmptyString(event.data?.sessionID);
  if (!sessionID || state.childSessionIds.has(sessionID)) return [];
  const data = { session_id: sessionID };
  const reason = firstNonEmptyString(event.data?.reason);
  if (reason) data.reason = reason;
  return [{ name: 'session.execution.interrupted', data }];
}

// routeSessionStepStarted emits one model-start per logical LLM step
// (identified by `assistantMessageID`), deduplicating provider retry attempts
// (`session.retry.scheduled` followed by another `session.step.started` with
// the same `assistantMessageID`). Child-session steps are intentionally kept so
// background subagent LLM calls and tokens are counted.
function routeSessionStepStarted(state, event) {
  const d = event.data;
  const sessionID = firstNonEmptyString(d?.sessionID);
  const assistantMessageID = firstNonEmptyString(d?.assistantMessageID);
  if (!sessionID || !assistantMessageID) return [];

  const providerID = firstNonEmptyString(d?.model?.providerID);
  const modelID = firstNonEmptyString(d?.model?.id);
  if (providerID && modelID) {
    state.modelByMessage.set(assistantMessageID, { providerID, modelID });
    evictOldest(state.modelByMessage, MAX_CACHE_ENTRIES);
  }

  if (state.startedStepIds.has(assistantMessageID)) {
    return [];
  }
  state.startedStepIds.add(assistantMessageID);
  evictOldest(state.startedStepIds, MAX_CACHE_ENTRIES);

  const out = { session_id: sessionID };
  if (providerID && modelID) {
    out.model = `${providerID}/${modelID}`;
  }
  return [{ name: 'session.step.started', data: out }];
}

function routeSessionStepEnded(state, event) {
  const d = event.data;
  const sessionID = firstNonEmptyString(d?.sessionID);
  const assistantMessageID = firstNonEmptyString(d?.assistantMessageID);
  if (!sessionID || !assistantMessageID) return [];

  const model = state.modelByMessage.get(assistantMessageID);
  state.startedStepIds.delete(assistantMessageID);
  state.modelByMessage.delete(assistantMessageID);

  const dedupeKey = `${sessionID}:${assistantMessageID}`;
  if (state.seenModelEnds.has(dedupeKey)) return [];
  state.seenModelEnds.add(dedupeKey);
  evictOldest(state.seenModelEnds, MAX_CACHE_ENTRIES);

  const out = { session_id: sessionID };
  if (model) {
    out.model = `${model.providerID}/${model.modelID}`;
  }
  Object.assign(out, extractStepTokens(d?.tokens, d?.cost));
  return [{ name: 'session.step.ended', data: out }];
}

// routeSessionStepFailed emits a failed model-end for non-aborted provider
// failures while always cleaning up per-step state. User aborts
// (`error.type === "aborted"`) are excluded so SIGINT interrupts do not record
// provider errors or pending harness errors.
function routeSessionStepFailed(state, event) {
  const d = event.data;
  const sessionID = firstNonEmptyString(d?.sessionID);
  const assistantMessageID = firstNonEmptyString(d?.assistantMessageID);
  if (!sessionID || !assistantMessageID) return [];

  const model = state.modelByMessage.get(assistantMessageID);
  state.startedStepIds.delete(assistantMessageID);
  state.modelByMessage.delete(assistantMessageID);

  if (d?.error?.type === 'aborted') return [];

  const dedupeKey = `${sessionID}:${assistantMessageID}`;
  if (state.seenModelEnds.has(dedupeKey)) return [];
  state.seenModelEnds.add(dedupeKey);
  evictOldest(state.seenModelEnds, MAX_CACHE_ENTRIES);

  const out = {
    session_id: sessionID,
    error: sessionErrorText(d?.error),
  };
  if (model) {
    out.model = `${model.providerID}/${model.modelID}`;
  }
  Object.assign(out, extractStepTokens(d?.tokens, d?.cost));
  return [{ name: 'session.step.failed', data: out }];
}

function routePermissionAsked(event) {
  const d = event.data;
  const sessionID = firstNonEmptyString(d?.sessionID);
  const message =
    firstNonEmptyString(d?.resources?.[0], d?.action, d?.message) || 'Permission requested';
  const out = { message };
  if (sessionID) out.session_id = sessionID;
  return [{ name: 'permission.asked', data: out }];
}

function routePermissionReplied(event) {
  const sessionID = firstNonEmptyString(event.data?.sessionID);
  const out = {};
  if (sessionID) out.session_id = sessionID;
  return [{ name: 'permission.replied', data: out }];
}

// toolExecuteBeforeData and toolExecuteAfterData are pure (no execSync), so
// the JS unit test can verify V2 tool hook field extraction directly.
export function toolExecuteBeforeData(event) {
  const out = {
    tool_name: event?.tool || 'unknown',
    tool_input: typeof event?.input === 'string' ? event.input : JSON.stringify(event?.input || {}),
  };
  const sessionID = firstNonEmptyString(event?.sessionID);
  if (sessionID) out.session_id = sessionID;
  return out;
}

// On OpenCode 2.0, `execute.after` fires for both completed and failed tool
// executions, with `event.status === "completed"` or `"error"`. Free-text
// `event.error.message` is deliberately omitted for secret safety.
export function toolExecuteAfterData(event) {
  const out = {
    tool_name: event?.tool || 'unknown',
    success: event?.status === 'completed',
  };
  const sessionID = firstNonEmptyString(event?.sessionID);
  if (sessionID) out.session_id = sessionID;
  return out;
}

export default {
  id: 'scion.bridge',
  async setup(ctx) {
    const state = createBridgeState();
    const ac = new AbortController();

    ctx.tool.hook('execute.before', (event) => {
      emitHookEvent('tool.execute.before', toolExecuteBeforeData(event));
    });
    ctx.tool.hook('execute.after', (event) => {
      emitHookEvent('tool.execute.after', toolExecuteAfterData(event));
    });

    // Run subscription in the background; do NOT await it in setup(), or
    // OpenCode's plugin loader would block indefinitely.
    const subscription = (async () => {
      try {
        for await (const event of ctx.event.subscribe({ signal: ac.signal })) {
          for (const { name, data } of route(state, event)) {
            emitHookEvent(name, data);
          }
        }
      } catch (err) {
        if (!ac.signal.aborted && process.env.SCION_HOOK_DEBUG) {
          console.error(`[scion-bridge] event loop: ${err?.message || err}`);
        }
      }
    })();
    void subscription;

    return () => {
      ac.abort();
    };
  },
};
