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

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect, afterEach } from 'vitest';
import {
  agentMentionSlug,
  buildAmbiguousHumanHandles,
  extractProseMentionTokens,
  isMentionableHandle,
  resolveReplyAllTargets,
  toMentionSlug,
  userMentionSlug,
  type MentionRoster,
} from './prose-mentions.js';
import { buildKnownMentionSlugs, buildKnownUsersByEmail } from './chat-message.js';
import { CODE_SPAN_MENTIONS_FLAG, setFeatureFlag } from '../../../utils/feature-flags.js';

describe('extractProseMentionTokens', () => {
  it('extracts lowercased tokens in first-appearance order and deduplicates repeats', () => {
    expect(
      extractProseMentionTokens('Hey @Agent-B and @Alice-Smith, cc @agent-b and @Carol')
    ).toEqual(['agent-b', 'alice-smith', 'carol']);
  });

  it('skips backtick and tilde fenced code blocks, including unclosed fences', () => {
    const body = [
      'Before @first',
      '```ts',
      '@in-backtick-fence',
      '``',
      '@still-in-fence',
      '```',
      'Middle @second',
      '~~~',
      '@in-tilde-fence',
      '~~~',
      'After @third',
      '````md',
      '```',
      '@inside-four-backtick-fence',
    ].join('\n');

    expect(extractProseMentionTokens(body)).toEqual(['first', 'second', 'third']);
  });

  it('skips inline code spans while keeping mentions around unmatched backticks', () => {
    const body = [
      'Use `@ignored-one` and `` `@ignored-two` `` with @kept-one.',
      'Stray ` backtick before @kept-two and ```@ignored-inline``` after.',
    ].join('\n');

    expect(extractProseMentionTokens(body)).toEqual(['kept-one', 'kept-two']);
  });

  it('skips blockquote lines starting with >', () => {
    const body = [
      '> @quoted-agent said hello',
      '  > @indented-quote too',
      '@real-recipient please check',
    ].join('\n');

    expect(extractProseMentionTokens(body)).toEqual(['real-recipient']);
  });

  it('handles punctuation boundaries, sentence-ending periods, emails, and URLs', () => {
    const body =
      '(@agent-b, "@carol"!) Ask @alice.smith. Also @dave+dev@example.com. ' +
      'Ignore contact@example.com, @@double, and https://example.com/@urluser.';

    expect(extractProseMentionTokens(body)).toEqual([
      'agent-b',
      'carol',
      'alice.smith',
      'dave+dev@example.com',
    ]);
  });

  it('ignores bare numeric and hex ID/SHA tokens while keeping valid slugs and emails', () => {
    const fullSha = '847772c4cf1e6e1a692cb12ebd06c718ebcb7d4e';
    const body = `Reviewed @10 items at @5aaf533a and @847772c and @${fullSha} with @alice, @e2e, @abe, @agent-10, and @10@example.com.`;

    expect(extractProseMentionTokens(body)).toEqual([
      'alice',
      'e2e',
      'abe',
      'agent-10',
      '10@example.com',
    ]);

    expect(
      extractProseMentionTokens('See `@10` and `@5aaf533a` and `@alice`', {
        codeSpanMentions: true,
      })
    ).toEqual(['alice']);
  });
});

describe('mention slug helpers', () => {
  it('formats display names and falls back to email when display name is empty', () => {
    expect(toMentionSlug('  Preston   Holmes ')).toBe('preston-holmes');
    expect(userMentionSlug({ name: 'Alice Smith', email: 'alice@example.com' })).toBe(
      'alice-smith'
    );
    expect(userMentionSlug({ name: '', email: 'NoName@Example.com' })).toBe('noname@example.com');
  });
});

describe('resolveReplyAllTargets', () => {
  const roster: MentionRoster = {
    members: [
      { id: 'u-me', name: 'Me User', email: 'me@example.com', kind: 'user' },
      { id: 'u-alice', name: 'Alice Smith', email: 'asmith@example.com', kind: 'user' },
      { id: 'u-carol', name: 'Carol', email: 'carol@example.com', kind: 'user' },
      { id: 'u-noname', name: '', email: 'noname@example.com', kind: 'user' },
      { id: 'u-alex-1', name: 'Alex One', email: 'alex@corp.com', kind: 'user' },
      { id: 'u-alex-2', name: 'Alex Two', email: 'alex@other.org', kind: 'user' },
      { id: 'a-writer', name: 'Writer Bot', email: '', slug: 'writer', kind: 'agent' },
    ],
    agentMembers: [
      { id: 'a-sender', slug: 'agent-a', displayName: 'Agent A' },
      { id: 'a-peer', slug: 'agent-b', displayName: 'Agent B' },
    ],
  };

  it('resolves agents and users in first-appearance order and ignores non-members', () => {
    const targets = resolveReplyAllTargets(
      {
        sender: 'agent:agent-a',
        senderId: 'a-sender',
        msg: 'See `@Override` — @agent-b @alice-smith @departed @writer thoughts?',
      },
      roster,
      'u-me'
    );

    expect(targets).toEqual([
      { kind: 'agent', id: 'a-peer', insertSlug: 'agent-b' },
      { kind: 'user', id: 'u-alice', insertSlug: 'alice-smith' },
      { kind: 'agent', id: 'a-writer', insertSlug: 'writer' },
    ]);
  });

  it('matches users by slug, single-word name, full email, and unique email local-part', () => {
    const targets = resolveReplyAllTargets(
      {
        sender: 'agent:agent-a',
        senderId: 'a-sender',
        msg: '@asmith @Carol @noname@example.com',
      },
      roster,
      'u-me'
    );

    expect(targets).toEqual([
      { kind: 'user', id: 'u-alice', insertSlug: 'alice-smith' },
      { kind: 'user', id: 'u-carol', insertSlug: 'carol' },
      { kind: 'user', id: 'u-noname', insertSlug: 'noname@example.com' },
    ]);
  });

  it('ignores ambiguous email local-parts while allowing exact slug or full email', () => {
    expect(
      resolveReplyAllTargets(
        { sender: 'agent:agent-a', senderId: 'a-sender', msg: 'Hey @alex check this' },
        roster,
        'u-me'
      )
    ).toEqual([]);

    expect(
      resolveReplyAllTargets(
        {
          sender: 'agent:agent-a',
          senderId: 'a-sender',
          msg: 'Hey @alex@corp.com and @alex-two check this',
        },
        roster,
        'u-me'
      )
    ).toEqual([
      { kind: 'user', id: 'u-alex-1', insertSlug: 'alex-one' },
      { kind: 'user', id: 'u-alex-2', insertSlug: 'alex-two' },
    ]);
  });

  it('deduplicates the same participant mentioned via multiple forms', () => {
    const targets = resolveReplyAllTargets(
      {
        sender: 'agent:agent-a',
        senderId: 'a-sender',
        msg: '@alice-smith and @asmith@example.com and @asmith and @Agent-B and @agent-b',
      },
      roster,
      'u-me'
    );

    expect(targets).toEqual([
      { kind: 'user', id: 'u-alice', insertSlug: 'alice-smith' },
      { kind: 'agent', id: 'a-peer', insertSlug: 'agent-b' },
    ]);
  });

  it('excludes both current user (self) and original sender (by senderId or sender ref)', () => {
    expect(
      resolveReplyAllTargets(
        {
          sender: 'agent:agent-a',
          senderId: 'a-sender',
          msg: '@me-user @agent-a only us two',
        },
        roster,
        'u-me'
      )
    ).toEqual([]);

    // Fallback when senderId is absent on historical message
    expect(
      resolveReplyAllTargets(
        {
          sender: 'user:asmith@example.com',
          msg: '@alice-smith @me@example.com',
        },
        roster,
        'u-me'
      )
    ).toEqual([]);
  });

  it('includes other mentioned participants on the current user own message', () => {
    const targets = resolveReplyAllTargets(
      {
        sender: 'user:me@example.com',
        senderId: 'u-me',
        msg: '@me-user @agent-b @carol following up',
      },
      roster,
      'u-me'
    );

    expect(targets).toEqual([
      { kind: 'agent', id: 'a-peer', insertSlug: 'agent-b' },
      { kind: 'user', id: 'u-carol', insertSlug: 'carol' },
    ]);
  });

  it('normalizes empty-slug agent fallback to a single mention token while keeping agentMentionSlug slug || name', () => {
    expect(agentMentionSlug({ slug: 'agent-b', name: 'Agent B' })).toBe('agent-b');
    expect(agentMentionSlug({ slug: '', name: 'Bot Name' })).toBe('Bot Name');

    const emptySlugRoster: MentionRoster = {
      agentMembers: [{ id: 'a-noslug', slug: '', displayName: 'Bot Name' }],
      members: [
        { id: 'u-me', name: 'Me User', email: 'me@example.com', kind: 'user' },
        { id: 'a-noslug', name: 'Bot Name', email: '', slug: '', kind: 'agent' },
      ],
    };

    const targets = resolveReplyAllTargets(
      {
        sender: 'agent:agent-a',
        senderId: 'a-sender',
        msg: 'Check with @bot-name please',
      },
      emptySlugRoster,
      'u-me'
    );

    expect(targets).toEqual([{ kind: 'agent', id: 'a-noslug', insertSlug: 'bot-name' }]);
  });
});

interface SharedVectorCase {
  name: string;
  text: string;
  codeSpanOff: string[];
  codeSpanOn: string[];
}

interface SharedVectorFile {
  roster: {
    agents: Array<{ id: string; slug: string; name: string }>;
    users: Array<{ id: string; name: string; email: string }>;
  };
  cases: SharedVectorCase[];
}

const here = dirname(fileURLToPath(import.meta.url));
const sharedVectors: SharedVectorFile = JSON.parse(
  readFileSync(
    resolve(here, '../../../../../pkg/messages/testdata/code_span_mentions_vectors.json'),
    'utf8'
  )
);

describe('extractProseMentionTokens — shared cross-language code-span vectors', () => {
  afterEach(() => {
    delete window.__SCION_FEATURES__;
  });

  for (const tc of sharedVectors.cases) {
    it(`${tc.name} (off and on)`, () => {
      expect(extractProseMentionTokens(tc.text, { codeSpanMentions: false })).toEqual(
        tc.codeSpanOff.map((s) => s.toLowerCase())
      );
      expect(extractProseMentionTokens(tc.text, { codeSpanMentions: true })).toEqual(
        tc.codeSpanOn.map((s) => s.toLowerCase())
      );
    });
  }

  it('resolveReplyAllTargets respects hub.code_span_mentions feature flag', () => {
    const roster: MentionRoster = {
      agentMembers: sharedVectors.roster.agents.map((a) => ({
        id: a.id,
        slug: a.slug,
        displayName: a.name,
      })),
      members: sharedVectors.roster.users.map((u) => ({
        id: u.id,
        name: u.name,
        email: u.email,
        kind: 'user' as const,
      })),
    };
    const msg = {
      sender: 'agent:alice',
      senderId: 'ag-alice',
      msg: 'Please check with `@coordinator` and `@jane.doe@example.com`, not `` `@bob` ``.',
    };

    setFeatureFlag(CODE_SPAN_MENTIONS_FLAG, false);
    expect(resolveReplyAllTargets(msg, roster, 'usr-other')).toEqual([]);

    setFeatureFlag(CODE_SPAN_MENTIONS_FLAG, true);
    expect(resolveReplyAllTargets(msg, roster, 'usr-other')).toEqual([
      { kind: 'agent', id: 'ag-coord', insertSlug: 'coordinator' },
      { kind: 'user', id: 'usr-jane', insertSlug: 'jane-doe' },
    ]);
  });
});

interface MentionSlugFixture {
  slugCases: Array<{
    name: string;
    input: string;
    expected?: string;
    expectedGo?: string;
    expectedJs?: string;
  }>;
  mentionableCases: Array<{
    handle: string;
    mentionable: boolean;
  }>;
}

const slugFixture: MentionSlugFixture = JSON.parse(
  readFileSync(resolve(here, '../../../../../pkg/hub/testdata/mention_slug_cases.json'), 'utf8')
);

describe('toMentionSlug & isMentionableHandle — shared Go/TS parity fixture', () => {
  for (const tc of slugFixture.slugCases) {
    it(`slug: ${tc.name}`, () => {
      const want = tc.expectedJs ?? tc.expected ?? '';
      expect(toMentionSlug(tc.input)).toBe(want);
    });
  }

  for (const tc of slugFixture.mentionableCases) {
    it(`mentionable: ${tc.handle || '(empty)'}`, () => {
      expect(isMentionableHandle(tc.handle)).toBe(tc.mentionable);
    });
  }
});

describe('collision disambiguation in reply-all and chat-message helpers', () => {
  const collidingMembers = [
    { id: 'u1', name: 'Alex Kim', email: 'alex.kim1@example.com', kind: 'user' as const },
    { id: 'u2', name: 'Alex  Kim', email: 'alex.kim2@example.com', kind: 'user' as const },
    { id: 'u3', name: 'Builder', email: 'builder.human@example.com', kind: 'user' as const },
    { id: 'u4', name: 'José García', email: 'jose@example.com', kind: 'user' as const },
    { id: 'u5', name: 'Grace Hopper', email: 'grace@example.com', kind: 'user' as const },
  ];
  const agents = [{ id: 'a1', slug: 'builder', displayName: 'Builder' }];

  it('buildAmbiguousHumanHandles flags colliding humans and agent-colliding slugs', () => {
    const ambiguous = buildAmbiguousHumanHandles(collidingMembers, ['builder']);
    expect(ambiguous.has('alex-kim')).toBe(true);
    expect(ambiguous.has('builder')).toBe(true);
    expect(ambiguous.has('grace-hopper')).toBe(false);
    expect(ambiguous.has('alex.kim1@example.com')).toBe(false);
    expect(ambiguous.has('builder.human')).toBe(false);
  });

  it('resolveReplyAllTargets skips ambiguous @alex-kim, resolves @email with @email insertSlug, and gives agents precedence', () => {
    const roster: MentionRoster = { members: collidingMembers, agentMembers: agents };
    const targets = resolveReplyAllTargets(
      {
        sender: 'user:other@example.com',
        senderId: 'u-other',
        msg: 'Ping @alex-kim, @alex.kim2@example.com, @builder, @builder.human@example.com, and @grace-hopper',
      },
      roster,
      'u-self'
    );
    expect(targets).toEqual([
      { kind: 'user', id: 'u2', insertSlug: 'alex.kim2@example.com' },
      { kind: 'agent', id: 'a1', insertSlug: 'builder' },
      { kind: 'user', id: 'u3', insertSlug: 'builder.human@example.com' },
      { kind: 'user', id: 'u5', insertSlug: 'grace-hopper' },
    ]);
  });

  it('buildKnownUsersByEmail rewrites @email to @slug only when unambiguous and mentionable', () => {
    const map = buildKnownUsersByEmail(collidingMembers, '', agents);
    expect(map.get('grace@example.com')).toBe('grace-hopper');
    expect(map.get('alex.kim1@example.com')).toBe('alex.kim1@example.com');
    expect(map.get('alex.kim2@example.com')).toBe('alex.kim2@example.com');
    expect(map.get('builder.human@example.com')).toBe('builder.human@example.com');
    expect(map.get('jose@example.com')).toBe('jose@example.com');
  });

  it('buildKnownMentionSlugs excludes ambiguous and non-mentionable human slugs while keeping agent slugs and emails', () => {
    const slugs = buildKnownMentionSlugs(collidingMembers, agents, '');
    expect(slugs.has('grace-hopper')).toBe(true);
    expect(slugs.has('builder')).toBe(true);
    expect(slugs.has('alex-kim')).toBe(false);
    expect(slugs.has('josé-garcía')).toBe(false);
    expect(slugs.has('alex.kim1@example.com')).toBe(true);
    expect(slugs.has('jose@example.com')).toBe(true);
  });
});
