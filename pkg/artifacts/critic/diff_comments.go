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

package critic

import "strings"

// maxLCSCells bounds the O(M*N) DP table for DiffNewCommentEntries so a
// pathological document with thousands of comments cannot exhaust memory.
const maxLCSCells = 1_000_000

// CommentEntry is one CriticMarkup Comment ({>>...<<}) segment in a document,
// carrying its 1-based document-order Index (matching #comment-{Index} in
// rendered review previews) and its trimmed Text.
type CommentEntry struct {
	Index int
	Text  string
}

// DiffNewComments returns the trimmed text of CriticMarkup Comment ({>>...<<})
// segments in reviewed that were added or changed relative to base.
//
// Only Comment segments outside inline code spans and fenced code blocks are
// considered; Suggest marks (Insertion, Deletion, Substitution), Highlight,
// and unmarked body Text are ignored.
func DiffNewComments(base, reviewed []byte) []string {
	entries := DiffNewCommentEntries(base, reviewed)
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Text
	}
	return out
}

// DiffNewCommentEntries returns the CriticMarkup Comment ({>>...<<}) segments
// in reviewed that were added or changed relative to base, along with each
// comment's 1-based document-order index in reviewed.
//
// Comments are compared by trimmed text using Longest Common Subsequence (LCS)
// so adding a duplicate comment text at a new location yields 1 new comment,
// editing an existing comment marks it as changed, and deleting an old comment
// yields 0 new comments. Empty/whitespace-only comments still advance the
// 1-based document index (matching rendered numbering) and are omitted from
// the returned slice.
func DiffNewCommentEntries(base, reviewed []byte) []CommentEntry {
	revComments := parseCommentEntries(reviewed)
	if len(revComments) == 0 {
		return nil
	}
	baseComments := parseCommentTexts(base)
	if len(baseComments) == 0 {
		return filterNonEmptyComments(revComments)
	}

	m := len(baseComments)
	n := len(revComments)
	if m*n > maxLCSCells {
		return diffCommentsMultiset(baseComments, revComments)
	}

	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if baseComments[i] == revComments[j].Text {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	matched := make([]bool, n)
	i, j := 0, 0
	for i < m && j < n {
		if baseComments[i] == revComments[j].Text {
			matched[j] = true
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			i++
		} else {
			j++
		}
	}

	var out []CommentEntry
	for idx, c := range revComments {
		if !matched[idx] && c.Text != "" {
			out = append(out, c)
		}
	}
	return out
}

func parseCommentEntries(src []byte) []CommentEntry {
	var out []CommentEntry
	n := 0
	for _, seg := range Parse(src) {
		if seg.Kind != Comment {
			continue
		}
		n++
		out = append(out, CommentEntry{
			Index: n,
			Text:  strings.TrimSpace(string(seg.Text)),
		})
	}
	return out
}

func parseCommentTexts(src []byte) []string {
	var out []string
	for _, seg := range Parse(src) {
		if seg.Kind != Comment {
			continue
		}
		out = append(out, strings.TrimSpace(string(seg.Text)))
	}
	return out
}

func filterNonEmptyComments(entries []CommentEntry) []CommentEntry {
	var out []CommentEntry
	for _, e := range entries {
		if e.Text != "" {
			out = append(out, e)
		}
	}
	return out
}

func diffCommentsMultiset(base []string, reviewed []CommentEntry) []CommentEntry {
	counts := make(map[string]int, len(base))
	for _, c := range base {
		counts[c]++
	}
	var out []CommentEntry
	for _, e := range reviewed {
		if counts[e.Text] > 0 {
			counts[e.Text]--
			continue
		}
		if e.Text != "" {
			out = append(out, e)
		}
	}
	return out
}
