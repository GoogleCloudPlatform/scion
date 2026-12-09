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

// Node built-in test runner (Node >= 18; zero external npm dependencies).
// Run with: node --test harnesses/opencode/home/.config/opencode/plugins/scion-bridge.test.mjs
//
// Drives the shipped OpenCode 2.0 `scion-bridge.js` against scrubbed live
// `@opencode/cli@2.5.0` wire captures in
// `pkg/sciontool/hooks/dialects/testdata/opencode/bus-events-2.5.0.json`
// plus targeted synthetic edge-case tests.

import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import test from 'node:test';

import plugin, {
  createBridgeState,
  route,
  sessionErrorText,
  toolExecuteBeforeData,
  toolExecuteAfterData,
} from './scion-bridge.js';

const HERE = path.dirname(fileURLToPath(import.meta.url));
// harnesses/opencode/home/.config/opencode/plugins -> repo root is 6 levels up.
const REPO_ROOT = path.resolve(HERE, '..', '..', '..', '..', '..', '..');
const FIXTURE_PATH = path.join(
  REPO_ROOT,
  'pkg',
  'sciontool',
  'hooks',
  'dialects',
  'testdata',
  'opencode',
  'bus-events-2.5.0.json'
);

function loadFixture() {
  const raw = JSON.parse(readFileSync(FIXTURE_PATH, 'utf8'));
  const byRun = new Map();
  for (const rec of raw) {
    if (!byRun.has(rec.run)) byRun.set(rec.run, []);
    byRun.get(rec.run).push(rec);
  }
  return byRun;
}

function replayEvents(records, state = createBridgeState()) {
  const emissions = [];
  for (const rec of records) {
    if (rec.kind !== 'event') continue;
    for (const emission of route(state, rec.payload)) {
      emissions.push(emission);
    }
  }
  return { emissions, state };
}

function emissionsFor(records, name) {
  const { emissions } = replayEvents(records);
  return name ? emissions.filter((e) => e.name === name) : emissions;
}

test('default export satisfies OpenCode 2.0 PluginModule.loadServer shape', () => {
  assert.equal(plugin.id, 'scion.bridge');
  assert.equal(typeof plugin.setup, 'function');
});

// ---------------------------------------------------------------------------
// 1. Multi-step & fork (live 2.5.0 captures)
// ---------------------------------------------------------------------------

test('multistep: emits session-start, agent-start, 3 paired model-start/end with joined model & canonical tokens, and 1 agent-end', () => {
  const multistep = loadFixture().get('multistep');
  assert.ok(multistep && multistep.length > 0, 'fixture must contain multistep records');

  const { emissions, state } = replayEvents(multistep);
  const byName = (n) => emissions.filter((e) => e.name === n);

  assert.equal(byName('session.created').length, 1);
  assert.equal(byName('session.execution.started').length, 1);
  assert.equal(byName('session.execution.succeeded').length, 1);
  assert.equal(byName('session.step.started').length, 3);
  assert.equal(byName('session.step.ended').length, 3);

  for (const e of [...byName('session.step.started'), ...byName('session.step.ended')]) {
    assert.equal(e.data.model, 'mockprov/mock-model');
  }

  const ends = byName('session.step.ended');
  // Step 1: reasoning=5 must be summed into output_tokens (25 + 5 = 30), cache.read=0.
  assert.deepEqual(
    {
      input_tokens: ends[0].data.input_tokens,
      output_tokens: ends[0].data.output_tokens,
      cached_tokens: ends[0].data.cached_tokens,
      cache_write_tokens: ends[0].data.cache_write_tokens,
      reasoning_tokens: ends[0].data.reasoning_tokens,
    },
    { input_tokens: 400, output_tokens: 30, cached_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 5 }
  );
  assert.deepEqual(
    {
      input_tokens: ends[1].data.input_tokens,
      output_tokens: ends[1].data.output_tokens,
      cached_tokens: ends[1].data.cached_tokens,
      cache_write_tokens: ends[1].data.cache_write_tokens,
      reasoning_tokens: ends[1].data.reasoning_tokens,
    },
    { input_tokens: 516, output_tokens: 25, cached_tokens: 384, cache_write_tokens: 0, reasoning_tokens: 0 }
  );
  assert.deepEqual(
    {
      input_tokens: ends[2].data.input_tokens,
      output_tokens: ends[2].data.output_tokens,
      cached_tokens: ends[2].data.cached_tokens,
      cache_write_tokens: ends[2].data.cache_write_tokens,
      reasoning_tokens: ends[2].data.reasoning_tokens,
    },
    { input_tokens: 148, output_tokens: 18, cached_tokens: 1152, cache_write_tokens: 0, reasoning_tokens: 0 }
  );

  // Completed steps clean up per-step caches.
  assert.equal(state.modelByMessage.size, 0);
  assert.equal(state.startedStepIds.size, 0);
});

test('multistep: session.text.delta chunks return [] synchronously', () => {
  const multistep = loadFixture().get('multistep');
  const deltas = multistep.filter((r) => r.kind === 'event' && r.payload.type === 'session.text.delta');
  assert.ok(deltas.length > 0, 'fixture must include session.text.delta to prove synchronous ignore');

  const state = createBridgeState();
  for (const rec of deltas) {
    assert.deepEqual(route(state, rec.payload), []);
  }
});

test('fork: forked session emits zero replayed model-end events from parent history', () => {
  const byRun = loadFixture();
  const multistep = byRun.get('multistep');
  const fork = byRun.get('fork');
  assert.ok(fork && fork.length > 0, 'fixture must contain fork records');

  const origSession = multistep.find((r) => r.payload?.type === 'session.created').payload.data.sessionID;
  const forkEnds = emissionsFor(fork, 'session.step.ended');
  // The fork run executes 1 new prompt step (0 replayed steps from the 3-step parent).
  assert.equal(forkEnds.length, 1);
  assert.notEqual(forkEnds[0].data.session_id, origSession);
});

test('multistep: duplicate delivery of the same session.step.ended is deduped', () => {
  const multistep = loadFixture().get('multistep');
  const shared = createBridgeState();
  const first = replayEvents(multistep, shared).emissions;
  const second = replayEvents(multistep, shared).emissions;

  assert.equal(first.filter((e) => e.name === 'session.step.ended').length, 3);
  assert.equal(second.filter((e) => e.name === 'session.step.ended').length, 0);
});

// ---------------------------------------------------------------------------
// 2. Tool hooks (multistep & tool_error)
// ---------------------------------------------------------------------------

test('tool hooks: multistep shell and read extract tool_name, stringified input, session_id, and success: true', () => {
  const multistep = loadFixture().get('multistep');
  const befores = multistep.filter((r) => r.kind === 'tool.execute.before');
  const afters = multistep.filter((r) => r.kind === 'tool.execute.after');
  assert.equal(befores.length, 2);
  assert.equal(afters.length, 2);

  const b0 = toolExecuteBeforeData(befores[0].payload);
  assert.equal(b0.tool_name, 'shell');
  assert.equal(b0.tool_input, '{"command":"ls -la"}');
  assert.ok(b0.session_id);

  const b1 = toolExecuteBeforeData(befores[1].payload);
  assert.equal(b1.tool_name, 'read');
  assert.equal(b1.tool_input, '{"path":"/workspace/project/README.md"}');
  assert.ok(b1.session_id);

  for (const a of afters) {
    const out = toolExecuteAfterData(a.payload);
    assert.equal(out.success, true);
    assert.equal(out.error, undefined);
  }
});

test('tool_error: missing file read gives success: false (no leaked error.message); shell exit 42 gives success: true', () => {
  const toolErr = loadFixture().get('tool_error');
  const afters = toolErr.filter((r) => r.kind === 'tool.execute.after');
  assert.equal(afters.length, 2);

  const readAfter = afters.find((r) => r.payload.tool === 'read');
  const shellAfter = afters.find((r) => r.payload.tool === 'shell');
  assert.ok(readAfter && shellAfter);

  const readData = toolExecuteAfterData(readAfter.payload);
  assert.equal(readData.tool_name, 'read');
  assert.equal(readData.success, false);
  assert.equal(readData.error, undefined, 'must never carry free-text error.message');
  assert.deepEqual(Object.keys(readData).sort(), ['session_id', 'success', 'tool_name']);

  const shellData = toolExecuteAfterData(shellAfter.payload);
  assert.equal(shellData.tool_name, 'shell');
  assert.equal(shellData.success, true);
});

// ---------------------------------------------------------------------------
// 3. LLM non-retryable failure (llm_error_400)
// ---------------------------------------------------------------------------

test('llm_error_400: emits step.started -> step.failed (with joined model & error) -> execution.failed (1 agent-end)', () => {
  const err400 = loadFixture().get('llm_error_400');
  const { emissions, state } = replayEvents(err400);

  assert.deepEqual(
    emissions.map((e) => e.name),
    ['session.execution.started', 'session.step.started', 'session.step.failed', 'session.execution.failed']
  );

  const stepFailed = emissions[2];
  assert.equal(stepFailed.data.model, 'mockprov/llm_error_400');
  assert.equal(stepFailed.data.error, 'provider.invalid-request (status 400)');
  assert.equal(stepFailed.data.input_tokens, undefined, 'failed step without tokens emits no token fields');

  const execFailed = emissions[3];
  assert.equal(execFailed.data.error, 'provider.invalid-request (status 400)');
  assert.ok(!JSON.stringify(emissions).includes('sk-not-real'), 'must never leak provider error body/secrets');

  assert.equal(state.modelByMessage.size, 0);
  assert.equal(state.startedStepIds.size, 0);
});

// ---------------------------------------------------------------------------
// 4. LLM transient retry recovery (llm_retry_recover)
// ---------------------------------------------------------------------------

test('llm_retry_recover: two step.started with same assistantMessageID emit exactly one model-start and one model-end', () => {
  const retryRun = loadFixture().get('llm_retry_recover');
  const rawStarts = retryRun.filter((r) => r.kind === 'event' && r.payload.type === 'session.step.started');
  const rawRetries = retryRun.filter((r) => r.kind === 'event' && r.payload.type === 'session.retry.scheduled');
  assert.equal(rawStarts.length, 2, 'fixture must contain 2 raw session.step.started events');
  assert.equal(rawRetries.length, 1, 'fixture must contain session.retry.scheduled');
  assert.equal(rawStarts[0].payload.data.assistantMessageID, rawStarts[1].payload.data.assistantMessageID);

  const { emissions } = replayEvents(retryRun);
  assert.deepEqual(
    emissions.map((e) => e.name),
    ['session.execution.started', 'session.step.started', 'session.step.ended', 'session.execution.succeeded']
  );
  assert.equal(emissions[2].data.model, 'mockprov/llm_retry_recover');
  assert.equal(emissions[2].data.input_tokens, 150);
  assert.equal(emissions[2].data.output_tokens, 12);
});

// ---------------------------------------------------------------------------
// 5 & 6. User abort (abort_sigint) & non-user interrupts
// ---------------------------------------------------------------------------

test('abort_sigint: aborted step.failed emits nothing (cleans state) and execution.interrupted carries reason with no error', () => {
  const abortRun = loadFixture().get('abort_sigint');
  const { emissions, state } = replayEvents(abortRun);

  assert.deepEqual(
    emissions.map((e) => e.name),
    ['session.execution.started', 'session.step.started', 'session.execution.interrupted']
  );
  assert.equal(emissions[2].data.reason, 'user');
  assert.equal(emissions[2].data.error, undefined);

  assert.equal(state.modelByMessage.size, 0, 'aborted step.failed must still clean up modelByMessage');
  assert.equal(state.startedStepIds.size, 0, 'aborted step.failed must still clean up startedStepIds');
});

test('non-user interrupts (shutdown / superseded) emit execution.interrupted with reason and no error', () => {
  for (const reason of ['shutdown', 'superseded']) {
    const state = createBridgeState();
    const out = route(state, {
      type: 'session.execution.interrupted',
      data: { sessionID: 'ses_int', reason },
    });
    assert.deepEqual(out, [{ name: 'session.execution.interrupted', data: { session_id: 'ses_int', reason } }]);
  }
});

// ---------------------------------------------------------------------------
// 7. Background subagent (subagent)
// ---------------------------------------------------------------------------

test('subagent: child session filtered from session-start/agent-start/agent-end, while child model steps are counted', () => {
  const subRun = loadFixture().get('subagent');
  const childCreated = subRun.find((r) => r.kind === 'event' && r.payload.type === 'session.created' && r.payload.data.parentID);
  assert.ok(childCreated, 'fixture must contain child session.created with parentID');
  const childID = childCreated.payload.data.sessionID;
  const parentID = childCreated.payload.data.parentID;

  const { emissions, state } = replayEvents(subRun);
  assert.ok(state.childSessionIds.has(childID));

  // Child session.created and session.execution.* are filtered out.
  assert.equal(emissions.filter((e) => e.name === 'session.created').length, 0);
  const execStarts = emissions.filter((e) => e.name === 'session.execution.started');
  const execEnds = emissions.filter((e) => e.name === 'session.execution.succeeded');
  assert.equal(execStarts.length, 1);
  assert.equal(execStarts[0].data.session_id, parentID);
  assert.equal(execEnds.length, 1);
  assert.equal(execEnds[0].data.session_id, parentID);

  // Child model steps ARE counted alongside parent steps.
  const stepEnds = emissions.filter((e) => e.name === 'session.step.ended');
  assert.ok(stepEnds.some((e) => e.data.session_id === childID), 'child model-end must be counted');
  assert.ok(stepEnds.some((e) => e.data.session_id === parentID), 'parent model-end must be counted');
});

// ---------------------------------------------------------------------------
// 8. Permissions (permission)
// ---------------------------------------------------------------------------

test('permission: permission.asked extracts resources[0] (falling back to action/message/default) and permission.replied emits prompt-submit', () => {
  const permRun = loadFixture().get('permission');
  const asked = emissionsFor(permRun, 'permission.asked');
  const replied = emissionsFor(permRun, 'permission.replied');
  assert.equal(asked.length, 1);
  assert.equal(asked[0].data.message, 'echo hello_perm');
  assert.ok(asked[0].data.session_id);
  assert.equal(replied.length, 1);
  assert.ok(replied[0].data.session_id);

  // Fallback precedence: resources[0] -> action -> message -> 'Permission requested'.
  const s = createBridgeState();
  assert.equal(route(s, { type: 'permission.asked', data: { action: 'shell' } })[0].data.message, 'shell');
  assert.equal(route(s, { type: 'permission.asked', data: { message: 'Allow write?' } })[0].data.message, 'Allow write?');
  assert.equal(route(s, { type: 'permission.asked', data: {} })[0].data.message, 'Permission requested');
});

// ---------------------------------------------------------------------------
// 9. Unknown-usage vs measured-zero (synthetic)
// ---------------------------------------------------------------------------

test('extractStepTokens: suppresses all-zero usage with zero/absent cost, preserves measured zeros and cache.write', () => {
  const mkEnded = (msgID, tokens, cost) => ({
    type: 'session.step.ended',
    data: { sessionID: 'ses_tok', assistantMessageID: msgID, tokens, cost },
  });

  // All-zero with cost: 0 -> no token fields.
  let out = route(createBridgeState(), mkEnded('m1', { input: 0, output: 0, reasoning: 0, cache: { read: 0, write: 0 } }, 0));
  assert.equal(out.length, 1);
  assert.equal(out[0].data.input_tokens, undefined);
  assert.equal(out[0].data.output_tokens, undefined);

  // All-zero with cost: undefined -> no token fields.
  out = route(createBridgeState(), mkEnded('m2', { input: 0, output: 0, reasoning: 0, cache: { read: 0, write: 0 } }, undefined));
  assert.equal(out[0].data.input_tokens, undefined);

  // Missing tokens -> no token fields.
  out = route(createBridgeState(), mkEnded('m3', undefined, undefined));
  assert.equal(out[0].data.input_tokens, undefined);

  // Positive input with measured 0s -> all 5 fields emitted.
  out = route(createBridgeState(), mkEnded('m4', { input: 400, output: 25, reasoning: 5, cache: { read: 0, write: 0 } }, 0));
  assert.deepEqual(
    {
      input_tokens: out[0].data.input_tokens,
      output_tokens: out[0].data.output_tokens,
      cached_tokens: out[0].data.cached_tokens,
      cache_write_tokens: out[0].data.cache_write_tokens,
      reasoning_tokens: out[0].data.reasoning_tokens,
    },
    { input_tokens: 400, output_tokens: 30, cached_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 5 }
  );

  // Non-zero cache.write -> cache_write_tokens emitted.
  out = route(createBridgeState(), mkEnded('m5', { input: 100, output: 10, reasoning: 0, cache: { read: 0, write: 7 } }, 0));
  assert.equal(out[0].data.cache_write_tokens, 7);
});

// ---------------------------------------------------------------------------
// 10. Secret safety (sessionErrorText)
// ---------------------------------------------------------------------------

test('sessionErrorText: accepts hyphenated V2 types + HTTP status, rejects malformed types, never leaks free text', () => {
  assert.equal(
    sessionErrorText({
      type: 'provider.rate-limit',
      status: 429,
      message: 'Bearer sk-secret-token-12345',
      response: { body: 'Authorization: Bearer top-secret' },
    }),
    'provider.rate-limit (status 429)'
  );
  assert.equal(sessionErrorText({ type: 'provider.invalid-request', status: 400 }), 'provider.invalid-request (status 400)');
  assert.equal(sessionErrorText({ type: 'provider.internal', status: 500 }), 'provider.internal (status 500)');
  assert.equal(sessionErrorText({ type: 'provider.auth', status: 99 }), 'provider.auth');
  assert.equal(sessionErrorText({ type: 'provider.auth', status: 600 }), 'provider.auth');
  assert.equal(sessionErrorText({ type: 'not valid spaces!' }), 'session error');
  assert.equal(sessionErrorText({ type: 'a'.repeat(65) }), 'session error');
  assert.equal(sessionErrorText(null), 'session error');
});

// ---------------------------------------------------------------------------
// 11. State cleanup & FIFO cap
// ---------------------------------------------------------------------------

test('state caches stay bounded at MAX_CACHE_ENTRIES (4096)', () => {
  const state = createBridgeState();
  for (let i = 0; i < 4200; i++) {
    route(state, { type: 'session.created', data: { sessionID: `child_${i}`, parentID: 'parent_1' } });
    route(state, {
      type: 'session.step.started',
      data: {
        sessionID: 'parent_1',
        assistantMessageID: `msg_open_${i}`,
        model: { providerID: 'p', id: 'm' },
      },
    });
    route(state, {
      type: 'session.step.ended',
      data: { sessionID: 'parent_1', assistantMessageID: `msg_done_${i}` },
    });
  }
  assert.equal(state.childSessionIds.size, 4096);
  assert.equal(state.modelByMessage.size, 4096);
  assert.equal(state.startedStepIds.size, 4096);
  assert.equal(state.seenModelEnds.size, 4096);
});
