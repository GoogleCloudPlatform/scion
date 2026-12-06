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

import { describe, expect, it } from 'vitest';
import { countCritic, onlyMarksChanged, projectCritic } from './critic.js';
import {
  findOutOfMarkEdits,
  revertAllOutOfMarkEdits,
  revertOutOfMarkEdit,
} from './critic-unmarked.js';

describe('critic-unmarked (#7506)', () => {
  it('returns empty array when only marks changed', () => {
    const base = 'Hello world.\nSecond line.\n';
    const review = 'Hello {++brave ++}world.{>>nice<<}\n{~~Second~>2nd~~} line.\n';
    expect(findOutOfMarkEdits(review, base)).toEqual([]);
  });

  it('locates and reverts an unmarked insertion without touching marks', () => {
    const base = 'Alpha beta gamma.\n';
    const review = 'Alpha {++added ++}beta OOPS gamma.{>>note<<}\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(1);
    expect(edits[0].kind).toBe('inserted');
    expect(edits[0].actual).toBe('OOPS ');
    expect(edits[0].expected).toBe('');
    expect(edits[0].line).toBe(1);

    const reverted = revertOutOfMarkEdit(review, edits[0]);
    expect(reverted).toBe('Alpha {++added ++}beta gamma.{>>note<<}\n');
    expect(onlyMarksChanged(reverted, base)).toBe(true);
    expect(countCritic(reverted)).toEqual({ suggestions: 1, comments: 1, highlights: 0 });
  });

  it('locates and reverts a deleted placeholder outside a deletion mark (reported #7506 case)', () => {
    const base = 'Q: Target date?\nA: [placeholder]\nNotes: keep.\n';
    const review = 'Q: Target date?\nA: {++2026-12-10++}\nNotes: keep.{>>checked<<}\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(1);
    expect(edits[0].kind).toBe('deleted');
    expect(edits[0].expected).toBe('[placeholder]');
    expect(edits[0].actual).toBe('');
    expect(edits[0].line).toBe(2);

    const reverted = revertOutOfMarkEdit(review, edits[0]);
    expect(onlyMarksChanged(reverted, base)).toBe(true);
    expect(reverted).toContain('{++2026-12-10++}');
    expect(reverted).toContain('{>>checked<<}');
    expect(reverted).toContain('[placeholder]');
  });

  it('locates multiple spans and reverts them one by one or all at once', () => {
    const base = 'Line one.\nLine two.\nLine three.\n';
    const review = 'Line ONE.\nLine {++extra ++}two.\nLine three!{>>keep me<<}\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(2);
    expect(edits[0].kind).toBe('replaced');
    expect(edits[0].line).toBe(1);
    expect(edits[0].expected).toBe('one');
    expect(edits[0].actual).toBe('ONE');
    expect(edits[1].kind).toBe('replaced');
    expect(edits[1].line).toBe(3);
    expect(edits[1].expected).toBe('.');
    expect(edits[1].actual).toBe('!');

    // Revert just the first span
    const afterFirst = revertOutOfMarkEdit(review, edits[0]);
    expect(onlyMarksChanged(afterFirst, base)).toBe(false);
    expect(findOutOfMarkEdits(afterFirst, base)).toHaveLength(1);
    expect(afterFirst).toContain('{++extra ++}');
    expect(afterFirst).toContain('{>>keep me<<}');

    // Revert all at once
    const afterAll = revertAllOutOfMarkEdits(review, edits);
    expect(afterAll).toBe('Line one.\nLine {++extra ++}two.\nLine three.{>>keep me<<}\n');
    expect(onlyMarksChanged(afterAll, base)).toBe(true);
  });

  it('preserves a mark that sits between two changed unmarked characters', () => {
    const base = 'AB\n';
    const review = 'X{++keep++}Y\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(1);
    const reverted = revertOutOfMarkEdit(review, edits[0]);
    expect(reverted).toContain('{++keep++}');
    expect(onlyMarksChanged(reverted, base)).toBe(true);
  });

  it('handles CRLF line endings consistently with normalizeCritic', () => {
    const base = 'First\r\nSecond\r\n';
    const review = 'First\r\nSecXnd{++ ok++}\r\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(1);
    expect(edits[0].line).toBe(2);
    const reverted = revertOutOfMarkEdit(review, edits[0]);
    expect(onlyMarksChanged(reverted, base)).toBe(true);
    expect(reverted).toContain('{++ ok++}');
  });

  it('handles edits adjacent to deletion and substitution marks without corrupting them', () => {
    const base = 'Start old end.\n';
    const review = 'StartX {--old--} endY.\n';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(2);
    const reverted = revertAllOutOfMarkEdits(review, edits);
    expect(reverted).toBe('Start {--old--} end.\n');
    expect(onlyMarksChanged(reverted, base)).toBe(true);
  });

  it('keeps pure deletions immediately after deletion, substitution, and highlight marks outside delimiters', () => {
    const base = 'foo bar';

    // Immediately after {--...--}
    const delReview = '{--foo--}bar';
    const delEdits = findOutOfMarkEdits(delReview, base);
    expect(delEdits).toHaveLength(1);
    const delReverted = revertOutOfMarkEdit(delReview, delEdits[0]);
    expect(delReverted).toBe('{--foo--} bar');
    expect(onlyMarksChanged(delReverted, base)).toBe(true);
    expect(projectCritic(delReverted, 'accept')).toBe(' bar');

    // Immediately after {~~...~>...~~}
    const subReview = '{~~foo~>FOO~~}bar';
    const subEdits = findOutOfMarkEdits(subReview, base);
    expect(subEdits).toHaveLength(1);
    const subReverted = revertOutOfMarkEdit(subReview, subEdits[0]);
    expect(subReverted).toBe('{~~foo~>FOO~~} bar');
    expect(onlyMarksChanged(subReverted, base)).toBe(true);
    expect(projectCritic(subReverted, 'accept')).toBe('FOO bar');

    // Immediately after {==...==}
    const hiReview = '{==foo==}bar';
    const hiEdits = findOutOfMarkEdits(hiReview, base);
    expect(hiEdits).toHaveLength(1);
    const hiReverted = revertOutOfMarkEdit(hiReview, hiEdits[0]);
    expect(hiReverted).toBe('{==foo==} bar');
    expect(onlyMarksChanged(hiReverted, base)).toBe(true);
    expect(projectCritic(hiReverted, 'accept')).toBe('foo bar');
  });

  it('keeps pure deletions immediately before deletion, substitution, and highlight marks outside delimiters', () => {
    const base = 'foo bar';

    // Immediately before {--...--}
    const delReview = '{--bar--}';
    const delEdits = findOutOfMarkEdits(delReview, base);
    expect(delEdits).toHaveLength(1);
    const delReverted = revertOutOfMarkEdit(delReview, delEdits[0]);
    expect(delReverted).toBe('foo {--bar--}');
    expect(onlyMarksChanged(delReverted, base)).toBe(true);
    expect(projectCritic(delReverted, 'accept')).toBe('foo ');

    // Immediately before {~~...~>...~~}
    const subReview = '{~~bar~>BAR~~}';
    const subEdits = findOutOfMarkEdits(subReview, base);
    expect(subEdits).toHaveLength(1);
    const subReverted = revertOutOfMarkEdit(subReview, subEdits[0]);
    expect(subReverted).toBe('foo {~~bar~>BAR~~}');
    expect(onlyMarksChanged(subReverted, base)).toBe(true);
    expect(projectCritic(subReverted, 'accept')).toBe('foo BAR');

    // Immediately before {==...==}
    const hiReview = '{==bar==}';
    const hiEdits = findOutOfMarkEdits(hiReview, base);
    expect(hiEdits).toHaveLength(1);
    const hiReverted = revertOutOfMarkEdit(hiReview, hiEdits[0]);
    expect(hiReverted).toBe('foo {==bar==}');
    expect(onlyMarksChanged(hiReverted, base)).toBe(true);
    expect(projectCritic(hiReverted, 'accept')).toBe('foo bar');
  });

  it('keeps pure deletions between two adjacent marks outside both delimiters', () => {
    const base = 'foo bar';
    const review = '{--foo--}{~~bar~>BAR~~}';
    const edits = findOutOfMarkEdits(review, base);
    expect(edits).toHaveLength(1);
    const reverted = revertOutOfMarkEdit(review, edits[0]);
    expect(reverted).toBe('{--foo--} {~~bar~>BAR~~}');
    expect(onlyMarksChanged(reverted, base)).toBe(true);
    expect(projectCritic(reverted, 'accept')).toBe(' BAR');
  });
});
