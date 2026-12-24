import { describe, expect, it } from 'vitest';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { projectInboxSummary } from './voice-inbox-projection.js';
import { decodeServerMessage, type AnswerSourceMessage } from './voice-protocol.js';

interface GoldenCase {
  name: string;
  input: unknown;
  expected: Record<string, unknown> & { summary?: string[] };
}

// Shared with Go (recall.ProjectInbox): hand-written, neither side computes the other's expectation.
const golden = JSON.parse(
  readFileSync(
    resolve(__dirname, '../../../pkg/voiceproto/recall/testdata/inbox_projection.json'),
    'utf8'
  )
) as { cases: GoldenCase[] };

/** The wire object is the Go projection without the model-only sentences. */
function wireInbox(c: GoldenCase): Record<string, unknown> {
  const { summary: _summary, ...rest } = c.expected;
  void _summary;
  return rest;
}

function frame(inbox: unknown, extra: Record<string, unknown> = {}): string {
  return JSON.stringify({
    v: 1,
    type: 'answer.source',
    epoch: 1,
    utterance_id: 'u1',
    state: 'verified',
    answer_kind: 'inbox',
    as_of: '2026-12-24T22:14:03Z',
    sources: [
      { ref: 's1', kind: 'hub', label: 'Scion Inbox', recorded_at: '2026-12-24T22:14:03Z' },
    ],
    inbox,
    ...extra,
  });
}

describe('Inbox projection parity with the Go golden fixture', () => {
  it('has the fixture cases', () => {
    expect(golden.cases.length).toBeGreaterThanOrEqual(12);
  });

  for (const c of golden.cases) {
    it(`projects ${c.name} exactly as Go does`, () => {
      expect(projectInboxSummary(c.input)).toEqual(wireInbox(c));
    });

    it(`decodes the Go wire object for ${c.name}`, () => {
      const msg = decodeServerMessage(frame(wireInbox(c))) as AnswerSourceMessage;
      expect(msg.inbox).toEqual(wireInbox(c));
      expect(msg.answer_kind).toBe('inbox');
    });
  }

  it('keeps non-ok groups at zero and never calls an unchecked group clear', () => {
    for (const c of golden.cases) {
      const out = projectInboxSummary(c.input);
      for (const g of out.groups) {
        if (g.state !== 'ok')
          expect({ id: g.id, count: g.count, capped: g.capped }).toEqual({
            id: g.id,
            count: 0,
            capped: false,
          });
      }
      if (out.partial) expect(out.complete).toBe(false);
    }
  });

  it('never copies agentIds, nextExpiresAt, previews, hrefs or sub-counts', () => {
    const c = golden.cases.find((x) => x.name.startsWith('leak_probe'))!;
    const text = JSON.stringify(projectInboxSummary(c.input));
    const input = JSON.stringify(c.input);
    expect(input).toMatch(/agentIds|nextExpiresAt|previews/);
    for (const key of [
      'agentIds',
      'nextExpiresAt',
      'previews',
      'href":"/profile/inbox?',
      'drafts',
      'dms',
      'mentions',
      'starred',
    ]) {
      expect(text).not.toContain(key);
    }
    expect(Object.keys(projectInboxSummary(c.input)).sort()).toEqual(
      ['complete', 'generated_at', 'groups', 'href', 'partial', 'total', 'total_capped'].sort()
    );
  });

  it('treats an unusable body as eight failed groups, never zeros', () => {
    for (const bad of [null, 'x', 7, [], {}, { categories: 3 }]) {
      const out = projectInboxSummary(bad, Date.parse('2026-12-24T22:14:03Z'));
      expect(out.groups).toHaveLength(8);
      expect(out.groups.every((g) => g.state === 'failed' && g.count === 0)).toBe(true);
      expect(out.complete).toBe(false);
      expect(out.generated_at).toBe('2026-12-24T22:14:03Z');
    }
  });
});

describe('answer.source inbox decoding is strict', () => {
  const base = wireInbox(golden.cases[0]!);

  it('rejects unknown fields at every level', () => {
    for (const extra of ['agentIds', 'nextExpiresAt', 'previews', 'href2', 'agent_ids']) {
      expect(() => decodeServerMessage(frame({ ...base, [extra]: [] }))).toThrow();
    }
    const groups = (base.groups as Record<string, unknown>[]).map((g, i) =>
      i === 0 ? { ...g, previews: [] } : g
    );
    expect(() => decodeServerMessage(frame({ ...base, groups }))).toThrow();
    expect(() => decodeServerMessage(frame(base, { agentIds: ['a'] }))).toThrow();
  });

  it('rejects malformed objects', () => {
    const groups = base.groups as Record<string, unknown>[];
    const cases: Record<string, unknown>[] = [
      { ...base, href: '/profile/inbox?x=1' },
      { ...base, groups: groups.slice(1) },
      { ...base, groups: [groups[1], groups[0], ...groups.slice(2)] },
      { ...base, total: -1 },
      { ...base, total: 1_000_001 },
      { ...base, partial: 'no' },
      { ...base, generated_at: 'soon' },
      { ...base, groups: groups.map((g, i) => (i === 0 ? { ...g, state: 'weird' } : g)) },
      {
        ...base,
        groups: groups.map((g, i) => (i === 0 ? { ...g, state: 'failed', count: 2 } : g)),
      },
      {
        ...base,
        groups: groups.map((g, i) => (i === 0 ? { ...g, state: 'timed_out', capped: true } : g)),
      },
    ];
    for (const c of cases) expect(() => decodeServerMessage(frame(c))).toThrow();
  });

  it('allows a checked group with count 0 and capped', () => {
    const groups = (base.groups as Record<string, unknown>[]).map((g, i) =>
      i === 0 ? { ...g, state: 'ok', count: 0, capped: true } : g
    );
    expect(() => decodeServerMessage(frame({ ...base, groups }))).not.toThrow();
  });

  it('requires the inbox object for a verified inbox answer and forbids it elsewhere', () => {
    expect(() => decodeServerMessage(frame(undefined))).toThrow();
    expect(() => decodeServerMessage(frame(base, { answer_kind: 'recall' }))).toThrow();
    expect(() => decodeServerMessage(frame(base, { state: 'unavailable', sources: [] }))).toThrow();
    expect(() =>
      decodeServerMessage(frame(base, { state: 'access_changed', sources: undefined }))
    ).toThrow();
  });

  it('decodes unavailable reasons and rejects them on other states', () => {
    for (const reason of ['unavailable_here', 'read_failed', 'ambiguous']) {
      const msg = decodeServerMessage(
        frame(undefined, { state: 'unavailable', sources: undefined, reason })
      ) as AnswerSourceMessage;
      expect(msg.reason).toBe(reason);
      expect(msg.inbox).toBeUndefined();
    }
    expect(() =>
      decodeServerMessage(
        frame(undefined, { state: 'unavailable', sources: undefined, reason: 'x' })
      )
    ).toThrow();
    expect(() => decodeServerMessage(frame(base, { reason: 'read_failed' }))).toThrow();
  });

  it('still decodes legacy answer.source frames unchanged', () => {
    const msg = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'u',
        state: 'unavailable',
        as_of: '2026-12-24T22:14:03Z',
      })
    ) as AnswerSourceMessage;
    expect(msg.reason).toBeUndefined();
    expect(msg.inbox).toBeUndefined();
  });
});
