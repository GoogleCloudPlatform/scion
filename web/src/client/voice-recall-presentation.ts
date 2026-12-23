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
 * Pure presentation helpers for Voice Mode recall (W3, ptone/scion#12544):
 * - Detects when spoken output is identical to an already-visible original
 *   source reply so the source card serves as the visible transcript with a
 *   playback indicator (no duplicate long blocks, no duplicate announcements).
 * - Preserves distinct spoken content (summaries, caveats, omissions) when
 *   speech differs from the written original.
 *
 * Lazy-only module: never imported from `main.ts`, `state.ts`, `login.ts`,
 * or `home.ts`.
 */

import type { VoiceCaptionEntry, VoiceStandaloneTurnItem } from './voice-feed.js';
import type { AnswerSourceEntry, ReplyCardMessage } from './voice-protocol.js';

/** Normalizes text for verbatim equality checks (NFKC, collapsed whitespace, lower-case). */
export function normalizeRecallText(text: string): string {
  return text.normalize('NFKC').replace(/\s+/g, ' ').trim().toLowerCase();
}

export interface KnownAttribution {
  readonly sender?: string;
  readonly project?: string;
}

function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function stripSurroundingQuotes(text: string): string {
  if (
    (text.startsWith('"') && text.endsWith('"')) ||
    (text.startsWith('“') && text.endsWith('”')) ||
    (text.startsWith("'") && text.endsWith("'"))
  ) {
    return text.slice(1, -1).trim();
  }
  return text;
}

/**
 * Strips a leading known attribution frame (e.g. "Designer said: ",
 * "The designer agent in Alpha replied: ", "From designer: ") so full reads
 * that differ only by known attribution reuse the written card as transcript.
 * Meaningful differences (summaries, caveats, omission disclosures) are never
 * stripped.
 */
function stripKnownAttribution(spokenNorm: string, attribution?: KnownAttribution): string {
  if (!attribution?.sender) return spokenNorm;
  const sender = escapeRegExp(normalizeRecallText(attribution.sender));
  if (!sender) return spokenNorm;
  const project = attribution.project ? escapeRegExp(normalizeRecallText(attribution.project)) : '';
  const projectClause = project
    ? `(?:\\s+(?:in|from)\\s+${project}(?:\\s+project)?|\\s*·\\s*${project})?`
    : '';
  const patterns = [
    new RegExp(
      `^(?:the\\s+)?${sender}(?:\\s+agent)?${projectClause}\\s+(?:said|says|replied|wrote|asked|asks|responded|sent)\\s*[:,]?\\s*`
    ),
    new RegExp(
      `^(?:reply\\s+)?from\\s+(?:the\\s+)?${sender}(?:\\s+agent)?${projectClause}\\s*[:,]\\s*`
    ),
    new RegExp(`^${sender}${projectClause}\\s*:\\s*`),
  ];
  for (const re of patterns) {
    const match = spokenNorm.match(re);
    if (match && match[0].length > 0 && match[0].length < spokenNorm.length) {
      return stripSurroundingQuotes(spokenNorm.slice(match[0].length).trim());
    }
  }
  return spokenNorm;
}

/**
 * Returns true when `spokenText` matches `sourceText` verbatim (after NFKC,
 * whitespace collapse, and case folding), including when only a leading known
 * attribution frame differs. While `streaming` is true (active non-final
 * playback), a non-empty prefix of `sourceText` also counts as matching so a
 * duplicate caption block does not flicker during full reads.
 */
export function isIdenticalFullRead(
  sourceText: string,
  spokenText: string,
  options?: { streaming?: boolean; attribution?: KnownAttribution }
): boolean {
  const normSource = normalizeRecallText(sourceText);
  const normSpoken = normalizeRecallText(spokenText);
  if (!normSource || !normSpoken) return false;
  const candidate = stripKnownAttribution(normSpoken, options?.attribution);
  if (normSource === normSpoken || normSource === candidate) return true;
  if (
    options?.streaming &&
    (normSource.startsWith(normSpoken) ||
      (candidate.length > 0 && normSource.startsWith(candidate)))
  ) {
    return true;
  }
  return false;
}

export interface ReplyCaptionPresentation {
  /**
   * True when assistant playback captions are identical to the written reply
   * card body (or differ only by known attribution, or a streaming prefix while
   * playing), so the source card itself acts as the visible transcript with a
   * playback indicator.
   */
  readonly useSourceAsTranscript: boolean;
  /** Captions that carry distinct spoken content (or user captions) and must stay visible. */
  readonly visibleCaptions: readonly VoiceCaptionEntry[];
}

/**
 * Classifies captions bound to a reply card.
 * - Identical full read (including known attribution-only difference): suppresses
 *   duplicate assistant caption block; the card serves as the visible transcript
 *   with a playback indicator.
 * - Distinct spoken content (e.g. summary or omission disclosure): keeps the
 *   spoken captions visible and accessible alongside the preserved written card.
 */
export function classifyReplyCardCaptions(
  sourceBody: string,
  captions: readonly VoiceCaptionEntry[],
  isPlaying: boolean,
  attribution?: KnownAttribution
): ReplyCaptionPresentation {
  if (captions.length === 0) {
    return { useSourceAsTranscript: false, visibleCaptions: [] };
  }
  const assistantCaptions = captions.filter((c) => c.speaker === 'assistant');
  if (assistantCaptions.length === 0) {
    return { useSourceAsTranscript: false, visibleCaptions: captions };
  }
  const combinedAssistant = assistantCaptions.map((c) => c.text).join(' ');
  const allFinal = assistantCaptions.every((c) => c.final);
  const identical = isIdenticalFullRead(sourceBody, combinedAssistant, {
    streaming: isPlaying && !allFinal,
    ...(attribution ? { attribution } : {}),
  });
  if (identical) {
    return {
      useSourceAsTranscript: true,
      visibleCaptions: captions.filter((c) => c.speaker !== 'assistant'),
    };
  }
  return {
    useSourceAsTranscript: false,
    visibleCaptions: captions,
  };
}

export type StandaloneTurnReadMode =
  | { readonly kind: 'standard' }
  | { readonly kind: 'spoken_summary' }
  | {
      readonly kind: 'full_read_in_feed';
      readonly cardMessageId: string;
      readonly source: AnswerSourceEntry;
    };

/**
 * Classifies a standalone turn for W3 recall presentation:
 * - If it is a verified single-reply recall answer whose spoken assistant
 *   caption is identical to a reply card already visible in the feed, returns
 *   `full_read_in_feed` so the visible source card serves as the transcript
 *   with a playback indicator (no duplicate long block or announcement).
 * - If it is a recall answer whose speech differs (or whose source card is not
 *   in the feed), returns `spoken_summary` so "Spoken summary" and the matching
 *   caption render once with "Read full reply".
 * - Non-recall turns remain `standard`.
 */
export function classifyStandaloneTurnRead(
  item: VoiceStandaloneTurnItem,
  replyCards: readonly ReplyCardMessage[],
  isPlaying: boolean,
  options?: { allowStreamingPrefix?: boolean }
): StandaloneTurnReadMode {
  const answer = item.answer;
  if (!answer) return { kind: 'standard' };
  const msg = answer.message;
  if (msg.state === 'access_changed') return { kind: 'spoken_summary' };

  const allowStreamingPrefix = options?.allowStreamingPrefix ?? true;
  const sources = msg.sources ?? [];
  if (msg.state === 'verified' && sources.length === 1) {
    const src = sources[0];
    const cardId = src.card_ref?.kind === 'reply' ? src.card_ref.message_id : undefined;
    if (cardId) {
      const card = replyCards.find((c) => c.message_id === cardId);
      if (card) {
        const assistantCaptions = item.captions.filter((c) => c.speaker === 'assistant');
        if (assistantCaptions.length > 0) {
          const combined = assistantCaptions.map((c) => c.text).join(' ');
          const allFinal = assistantCaptions.every((c) => c.final);
          if (!allowStreamingPrefix && !allFinal) {
            return { kind: 'spoken_summary' };
          }
          if (
            isIdenticalFullRead(card.summary, combined, {
              streaming: allowStreamingPrefix && isPlaying && !allFinal,
              attribution: { sender: card.sender, project: card.project },
            })
          ) {
            return {
              kind: 'full_read_in_feed',
              cardMessageId: card.message_id,
              source: src,
            };
          }
        }
      }
    }
  }
  return { kind: 'spoken_summary' };
}
