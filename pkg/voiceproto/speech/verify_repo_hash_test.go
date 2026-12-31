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

package speech

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

type repoHashR3Case struct {
	id         string
	category   string
	a          string
	b          string
	wantMain   bool
	wantFIR3   bool
	checkExact bool
	exactFwd   VerifyReason
	exactRev   VerifyReason
}

func repoHashR3Cases() []repoHashR3Case {
	return []repoHashR3Case{
		// --- R1 Preserved identical literals ---
		{
			id: "LIT-01-bare", category: "preserve_literal",
			a: "repo#2026", b: "repo#2026",
			wantMain: true, wantFIR3: true,
			checkExact: true, exactFwd: VerifyOK, exactRev: VerifyOK,
		},
		{
			id: "LIT-02-sentence", category: "preserve_literal",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo#2026 for review.",
			wantMain: true, wantFIR3: true,
			checkExact: true, exactFwd: VerifyOK, exactRev: VerifyOK,
		},
		{
			id: "LIT-03-case", category: "preserve_literal",
			a: "Tracked in Repo#2026 for review.", b: "Tracked in repo#2026 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-04-punct", category: "preserve_literal",
			a: "Tracked in (repo#2026) for review.", b: "Tracked in repo#2026 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-05-hyphen", category: "preserve_literal",
			a: "Tracked in my-repo#42 for review.", b: "Tracked in my-repo#42 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-06-underscore-dot", category: "preserve_literal",
			a: "See my_repo#42 and repo.js#7 today.", b: "See my_repo#42 and repo.js#7 today.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-07-leading-zero", category: "preserve_literal",
			a: "Tracked in repo#007 for review.", b: "Tracked in repo#007 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-08-zero", category: "preserve_literal",
			a: "Tracked in repo#0 for review.", b: "Tracked in repo#0 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-09-repeated", category: "preserve_repeated",
			a: "Compare repo#2026 and repo#2026 today.", b: "Compare repo#2026 and repo#2026 today.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "LIT-10-repeated-distinct", category: "preserve_repeated",
			a: "Compare repo#2026 and other#2027 today.", b: "Compare repo#2026 and other#2027 today.",
			wantMain: true, wantFIR3: true,
		},

		// --- R1 Preserved existing controls (contraction, time, percent, exact, PC-R4/PC-R5) ---
		{
			id: "CTL-contraction-ident", category: "preserve_contraction",
			a: "Check can't#123 now.", b: "Check can't#123 now.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CTL-contraction-reject", category: "preserve_contraction",
			a: "Check can't#123 now.", b: "Check cannot#123 now.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CTL-time-hash-3pm", category: "preserve_time",
			a: "Meet at #3pm today.", b: "Meet at #3 PM today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CTL-percent-hash-5", category: "preserve_percent",
			a: "item #5%", b: "item five percent",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CTL-percent-bare-hash-5", category: "preserve_percent",
			a: "#5%", b: "5 percent",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "CTL-exact-use-hash-5", category: "preserve_exact",
			a: "use #5", b: "use 5",
			wantMain: true, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "CTL-PC-R4", category: "preserve_pc_r4",
			a: "Tracked in acme/router#4102 for review.", b: "Tracked in acme router 4102 for review.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CTL-PC-R5", category: "preserve_pc_r5",
			a:        "The primary project is build-team/core and the secondary project is acme/router#4102 for this release.",
			b:        "The primary project is build-team/core and the secondary project is acme router 4102 for this release.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "CTL-OR-spoken-number", category: "preserve_owner_repo_fi",
			a: "Tracked in acme/router#2026 for review.", b: "Tracked in acme router number 2026 for review.",
			wantMain: false, wantFIR3: true,
		},
		{
			id: "CTL-OR-at", category: "preserve_owner_repo_fi",
			a: "Tracked in acme/router#2026 for review.", b: "Tracked in acme router @2026 for review.",
			wantMain: true, wantFIR3: false,
		},
		{
			id: "MIX-01-allow-pcr4", category: "preserve_mixed",
			a:        "Linked repo#2026 with acme/router#4102 for release.",
			b:        "Linked repo#2026 with acme router 4102 for release.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "MIX-02-allow-fi-spoken", category: "preserve_mixed_fi",
			a:        "Linked repo#2026 with acme/router#4102 for release.",
			b:        "Linked repo#2026 with acme router number 4102 for release.",
			wantMain: false, wantFIR3: true,
		},

		// --- R1 Reject: missing marker, swapped marker, delimiter, digits, name, spoken, repeated, mixed ---
		{
			id: "REJ-MISS-01-bare", category: "reject_missing_marker",
			a: "repo#2026", b: "repo 2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-MISS-02-sentence", category: "reject_missing_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-MISS-03-space-before-hash", category: "reject_missing_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo #2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MISS-04-space-after-hash", category: "reject_missing_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo# 2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MISS-05-hyphen-name", category: "reject_missing_marker",
			a: "Tracked in my-repo#42 for review.", b: "Tracked in my-repo 42 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MISS-06-zero", category: "reject_missing_marker",
			a: "Tracked in repo#0 for review.", b: "Tracked in repo 0 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MISS-07-article-name", category: "reject_missing_marker",
			a: "Check the#2026 in the build log today.", b: "Check 2026 in the build log today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MISS-08-filler-inserted", category: "reject_missing_marker",
			a: "Check repo#2026 in the build log today.", b: "Check repo um 2026 in the build log today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-01-at-bare", category: "reject_swapped_marker",
			a: "repo#2026", b: "repo@2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-SWAP-02-at-sentence", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo@2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-SWAP-03-slash-bare", category: "reject_swapped_marker",
			a: "repo#2026", b: "repo/2026",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-04-slash-sentence", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo/2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-05-hyphen", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo-2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-06-underscore", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo_2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-07-dot", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo.2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SWAP-08-colon", category: "reject_swapped_marker",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo:2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-DELIM-01-comma-bare", category: "reject_delimiter",
			a: "repo#2026", b: "repo, 2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-02-comma-sentence", category: "reject_delimiter",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo, 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-03-lf-bare", category: "reject_delimiter",
			a: "repo#2026", b: "repo\n2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-04-lf-sentence", category: "reject_delimiter",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo\n2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-05-crlf-bare", category: "reject_delimiter",
			a: "repo#2026", b: "repo\r\n2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-06-crlf-sentence", category: "reject_delimiter",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo\r\n2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyPartial, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DELIM-07-semicolon", category: "reject_delimiter",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo; 2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-DIG-01-changed", category: "reject_digits",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo#2027 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-DIG-02-leading-zero-diff", category: "reject_digits",
			a: "Tracked in repo#007 for review.", b: "Tracked in repo#7 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-DIG-03-comma-digits", category: "reject_digits",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo#2,026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-NAME-01-other-bare", category: "reject_name_sub",
			a: "repo#2026", b: "other#2026",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-NAME-02-other-sentence", category: "reject_name_sub",
			a: "Tracked in repo#2026 for review.", b: "Tracked in other#2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-NAME-03-sep-swap", category: "reject_name_sub",
			a: "Tracked in my-repo#42 for review.", b: "Tracked in my_repo#42 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-NAME-04-split-name", category: "reject_name_sub",
			a: "Tracked in my-repo#42 for review.", b: "Tracked in my repo#42 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-NAME-05-article-sub", category: "reject_name_sub",
			a: "Check the#2026 in the build log today.", b: "Check a#2026 in the build log today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SPOKEN-01-number", category: "reject_spoken_alias",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo number 2026 for review.",
			wantMain: false, wantFIR3: false,
			checkExact: true, exactFwd: VerifyMismatch, exactRev: VerifyMismatch,
		},
		{
			id: "REJ-SPOKEN-02-hash", category: "reject_spoken_alias",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo hash 2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SPOKEN-03-issue", category: "reject_spoken_alias",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo issue 2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-SPOKEN-04-issue-number", category: "reject_spoken_alias",
			a: "Tracked in repo#2026 for review.", b: "Tracked in repo issue number 2026 for review.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-REP-01-second-lost", category: "reject_repeated",
			a: "Compare repo#2026 and repo#2026 today.", b: "Compare repo#2026 and repo 2026 today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-REP-02-first-swapped", category: "reject_repeated",
			a: "Compare repo#2026 and repo#2027 today.", b: "Compare repo@2026 and repo#2027 today.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MIX-01-single-lost", category: "reject_mixed",
			a:        "Linked acme/router#4102 with repo#2026 for release.",
			b:        "Linked acme/router#4102 with repo 2026 for release.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MIX-02-pcr4-plus-single-swapped", category: "reject_mixed",
			a:        "Linked acme/router#4102 with repo#2026 for release.",
			b:        "Linked acme router 4102 with repo@2026 for release.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MIX-03-single-spoken", category: "reject_mixed",
			a:        "Linked acme/router#4102 with repo#2026 for release.",
			b:        "Linked acme/router#4102 with repo number 2026 for release.",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "REJ-MIX-04-single-vs-owner-repo", category: "reject_mixed",
			a: "Tracked in repo#2026 for review.", b: "Tracked in acme/repo#2026 for review.",
			wantMain: false, wantFIR3: false,
		},

		// --- R2 Compact & Spaced Comma-List Preserves ---
		{
			id: "R2-CMP-01-compact-vs-spaced", category: "r2_compact_preserve",
			a: "repo#42,repo#43", b: "repo#42, repo#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-02-compact-sentence-punct", category: "r2_compact_preserve",
			a: "See repo#42,repo#43.", b: "See repo#42, repo#43.",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-03-compact-parens", category: "r2_compact_preserve",
			a: "(repo#42,repo#43)", b: "repo#42, repo#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-04-compact-each-parens", category: "r2_compact_preserve",
			a: "(repo#42),(repo#43)", b: "repo#42, repo#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-05-compact-case-fold", category: "r2_compact_preserve",
			a: "Repo#42,Other#43", b: "repo#42, other#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-06-compact-leading-zero", category: "r2_compact_preserve",
			a: "repo#007,repo#008", b: "repo#007, repo#008",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-07-compact-3items", category: "r2_compact_preserve",
			a: "a#1,b#2,c#3", b: "a#1, b#2, c#3",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-08-compact-repeated-same", category: "r2_compact_repeated",
			a: "repo#42,repo#42", b: "repo#42, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-09-compact-mixed-pcr4", category: "r2_compact_mixed",
			a: "repo#42,acme/router#4102", b: "repo#42, acme router 4102",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-10-spaced-mixed-pcr4", category: "r2_compact_mixed",
			a: "repo#42, acme/router#4102", b: "repo#42, acme router 4102",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-11-grouped-num-control-bare", category: "r2_grouped_number",
			a: "1,000", b: "1000",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-12-grouped-num-before-compact", category: "r2_grouped_number",
			a: "1,000,repo#42", b: "1,000, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-13-grouped-num-folded-before-compact", category: "r2_grouped_number",
			a: "1,000,repo#42", b: "1000, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R2-CMP-14-grouped-num-sentence-with-compact", category: "r2_grouped_number",
			a: "Total 1,234,567 items in repo#42,repo#43.", b: "Total 1234567 items in repo#42, repo#43.",
			wantMain: true, wantFIR3: true,
		},

		// --- R2 Compact & Spaced Comma-List Rejects (every position, both directions) ---
		{
			id: "R2-REJ-01-compact-both-at", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo@42,repo@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-02-compact-second-at", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo#42,repo@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-03-compact-first-at", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo@42,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-04-compact-both-slash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo/42,repo/43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-05-compact-second-slash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo#42,repo/43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-06-compact-first-slash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo/42,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-07-compact-first-missing-hash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo 42,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-08-compact-second-missing-hash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo#42,repo 43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-09-compact-both-missing-hash", category: "r2_reject_compact_marker",
			a: "repo#42,repo#43", b: "repo 42,repo 43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-10-compact-order-swap", category: "r2_reject_compact_order",
			a: "repo#42,repo#43", b: "repo#43,repo#42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-11-spaced-order-swap", category: "r2_reject_compact_order",
			a: "repo#42, repo#43", b: "repo#43, repo#42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-12-compact-first-name-change", category: "r2_reject_compact_name",
			a: "repo#42,repo#43", b: "other#42,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-13-compact-second-name-change", category: "r2_reject_compact_name",
			a: "repo#42,repo#43", b: "repo#42,other#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-14-compact-first-digit-change", category: "r2_reject_compact_digits",
			a: "repo#42,repo#43", b: "repo#99,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-15-compact-second-digit-change", category: "r2_reject_compact_digits",
			a: "repo#42,repo#43", b: "repo#42,repo#99",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-16-compact-leading-zero-first", category: "r2_reject_compact_digits",
			a: "repo#007,repo#008", b: "repo#7,repo#008",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-17-compact-leading-zero-second", category: "r2_reject_compact_digits",
			a: "repo#007,repo#008", b: "repo#007,repo#8",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-18-3item-middle-at", category: "r2_reject_compact_3item",
			a: "a#1,b#2,c#3", b: "a#1,b@2,c#3",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-19-3item-middle-slash", category: "r2_reject_compact_3item",
			a: "a#1,b#2,c#3", b: "a#1,b/2,c#3",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-20-3item-middle-missing", category: "r2_reject_compact_3item",
			a: "a#1,b#2,c#3", b: "a#1,b 2,c#3",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-21-3item-middle-name", category: "r2_reject_compact_3item",
			a: "a#1,b#2,c#3", b: "a#1,x#2,c#3",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-22-3item-middle-digit", category: "r2_reject_compact_3item",
			a: "a#1,b#2,c#3", b: "a#1,b#9,c#3",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-23-spaced-first-at", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo@42, repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-24-spaced-second-at", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo#42, repo@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-25-spaced-first-slash", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo/42, repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-26-spaced-second-slash", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo#42, repo/43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-27-spaced-first-missing", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo 42, repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-28-spaced-second-missing", category: "r2_reject_spaced_marker",
			a: "repo#42, repo#43", b: "repo#42, repo 43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-29-repeated-compact-second-at", category: "r2_reject_compact_repeated",
			a: "repo#42,repo#42", b: "repo#42,repo@42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-30-repeated-compact-first-at", category: "r2_reject_compact_repeated",
			a: "repo#42,repo#42", b: "repo@42,repo#42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-31-repeated-compact-dropped-one", category: "r2_reject_compact_repeated",
			a: "repo#42,repo#42", b: "repo#42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-32-mixed-compact-single-at", category: "r2_reject_compact_mixed",
			a: "repo#42,acme/router#4102", b: "repo@42,acme/router#4102",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-33-mixed-compact-second-single-at", category: "r2_reject_compact_mixed",
			a: "acme/router#4102,repo#42", b: "acme/router#4102,repo@42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-34-grouped-num-plus-swapped", category: "r2_grouped_number",
			a: "1,000,repo#42", b: "1,000,repo@42",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-35-malformed-comma-digits", category: "r2_malformed_comma",
			a: "repo#422", b: "repo#42,2",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-36-malformed-comma-vs-spaced", category: "r2_malformed_comma",
			a: "repo#42, 2", b: "repo#42,2",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-37-double-comma-swapped", category: "r2_malformed_comma",
			a: "repo#42,,repo#43", b: "repo#42,,repo@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-38-grouped-digits-in-hash-list", category: "r2_malformed_comma",
			a: "repo#2,026,repo#43", b: "repo#2026,repo#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-39-grouped-digits-in-hash-list-second-at", category: "r2_malformed_comma",
			a: "repo#2,026,repo#43", b: "repo#2,026,repo@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R2-REJ-40-compact-article-elision", category: "r2_reject_compact_marker",
			a: "the#42,the#43", b: "42,43",
			wantMain: false, wantFIR3: false,
		},

		// --- R3 Digit-Leading Names & Ambiguous Numeric Tails ---
		{
			id: "R3-ALLOW-01-digit-leading-compact-vs-spaced", category: "r3_digit_leading_allow",
			a: "repo#42,3d#43", b: "repo#42, 3d#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-02-digit-leading-self", category: "r3_digit_leading_allow",
			a: "repo#42,3d#43", b: "repo#42,3d#43",
			wantMain: true, wantFIR3: true,
			checkExact: true, exactFwd: VerifyOK, exactRev: VerifyOK,
		},
		{
			id: "R3-ALLOW-03-digit-leading-first", category: "r3_digit_leading_allow",
			a: "3d#43,repo#42", b: "3d#43, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-04-both-digit-leading", category: "r3_digit_leading_allow",
			a: "3d#43,4e#44", b: "3d#43, 4e#44",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-05-triple-digit-leading", category: "r3_digit_leading_allow",
			a: "repo#42,3d#43,5f#45", b: "repo#42, 3d#43, 5f#45",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-06-digit-leading-punct", category: "r3_digit_leading_allow",
			a: "(repo#42,3d#43).", b: "repo#42, 3d#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-07-grouped-num-plus-digit-leading", category: "r3_digit_leading_allow",
			a: "1,000,3d#43", b: "1,000, 3d#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-08-grouped-num-unformatted-plus-digit-leading", category: "r3_digit_leading_allow",
			a: "1,000,3d#43", b: "1000, 3d#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-09-digit-leading-hyphen", category: "r3_digit_leading_allow",
			a: "repo#42,3d-app#43", b: "repo#42, 3d-app#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-10-grouped-decimal-plus-ref", category: "r3_grouped_control",
			a: "1,000.50,repo#42", b: "1,000.50, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-REJ-01-digit-leading-both-at", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo@42,3d@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-02-digit-leading-second-at", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo#42,3d@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-03-digit-leading-first-at", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo@42,3d#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-04-digit-leading-second-slash", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo#42,3d/43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-05-digit-leading-first-slash", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo/42,3d#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-06-digit-leading-missing-hash", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo#42,3d 43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-07-digit-leading-delimiter-collapse", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo#423d#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-08-both-digit-leading-collapse", category: "r3_digit_leading_reject",
			a: "3d#43,4e#44", b: "3d#434e#44",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-09-both-digit-leading-second-at", category: "r3_digit_leading_reject",
			a: "3d#43,4e#44", b: "3d#43,4e@44",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-10-grouped-num-digit-leading-at", category: "r3_digit_leading_reject",
			a: "1,000,3d#43", b: "1,000,3d@43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-11-digit-leading-number-change", category: "r3_digit_leading_reject",
			a: "repo#42,3d#43", b: "repo#42,3d#44",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-ALLOW-11-ambig-tail-literal-self", category: "r3_ambig_tail_allow",
			a: "repo#42,1,000", b: "repo#42,1,000",
			wantMain: true, wantFIR3: true,
			checkExact: true, exactFwd: VerifyOK, exactRev: VerifyOK,
		},
		{
			id: "R3-ALLOW-12-ambig-tail-sentence-punct", category: "r3_ambig_tail_allow",
			a: "See repo#42,1,000.", b: "See repo#42,1,000",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-ALLOW-13-ambig-tail-plus-digit-leading", category: "r3_ambig_tail_allow",
			a: "repo#42,1,000,3d#43", b: "repo#42,1,000, 3d#43",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-REJ-12-ambig-tail-vs-spaced", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo#42, 1,000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-13-ambig-tail-at", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo@42,1,000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-14-ambig-tail-slash", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo/42,1,000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-15-ambig-tail-missing-hash", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo 42,1,000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-16-ambig-tail-drop-commas", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo#421000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-17-ambig-tail-regroup", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000", b: "repo#421,000",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-18-grouped-digits-at", category: "r3_ambig_tail_reject",
			a: "repo#2,026", b: "repo@2,026",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-REJ-19-ambig-tail-plus-digit-leading-at", category: "r3_ambig_tail_reject",
			a: "repo#42,1,000,3d#43", b: "repo@42,1,000,3d#43",
			wantMain: false, wantFIR3: false,
		},
		{
			id: "R3-CTL-01-grouped-1000", category: "r3_grouped_control",
			a: "1,000", b: "1,000",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-CTL-02-grouped-1234567", category: "r3_grouped_control",
			a: "1,234,567", b: "1234567",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-CTL-03-grouped-1000-repo", category: "r3_grouped_control",
			a: "1,000,repo#42", b: "1000, repo#42",
			wantMain: true, wantFIR3: true,
		},
		{
			id: "R3-MIX-01-compact-owner-repo-vs-spaced", category: "r3_mixed_fi_recorded",
			a: "repo#42,acme/router#43", b: "repo#42, acme/router#43",
			wantMain: true, wantFIR3: false,
		},
		{
			id: "R3-MIX-02-compact-owner-repo-at", category: "r3_mixed_fi_recorded",
			a: "repo#42,acme/router#43", b: "repo@42,acme/router#43",
			wantMain: false, wantFIR3: false,
		},
	}
}

func TestVMRepoHashRehearsal3_DirectMatrix(t *testing.T) {
	target := os.Getenv("VM13328_TARGET")
	if target == "" {
		target = "fi-r3"
	}
	if target != "main" && target != "fi-r3" {
		t.Fatalf("unsupported VM13328_TARGET=%q", target)
	}
	for _, tc := range repoHashR3Cases() {
		t.Run(tc.id, func(t *testing.T) {
			want := tc.wantMain
			if target == "fi-r3" {
				want = tc.wantFIR3
			}
			fwd := VerifyTranscript(tc.a, tc.b)
			rev := VerifyTranscript(tc.b, tc.a)
			gotFwd := fwd == VerifyOK
			gotRev := rev == VerifyOK

			t.Logf("DIRECT target=%s id=%s cat=%s fwd=%v(%s) rev=%v(%s) want=%v",
				target, tc.id, tc.category, gotFwd, fwd, gotRev, rev, want)

			if gotFwd != want {
				t.Errorf("%s (%s) fwd: got %v (%q), want %v", tc.id, target, gotFwd, fwd, want)
			}
			if gotRev != want {
				t.Errorf("%s (%s) rev: got %v (%q), want %v", tc.id, target, gotRev, rev, want)
			}
			if tc.checkExact {
				exFwd := VerifyExactTranscript(tc.a, tc.b)
				exRev := VerifyExactTranscript(tc.b, tc.a)
				if exFwd != tc.exactFwd {
					t.Errorf("%s exact fwd: got %q, want %q", tc.id, exFwd, tc.exactFwd)
				}
				if exRev != tc.exactRev {
					t.Errorf("%s exact rev: got %q, want %q", tc.id, exRev, tc.exactRev)
				}
			}
		})
	}
}

// TestVMRepoHashRehearsal3_DesignerProbeSingle pins the single-segment
// repo#digits regression cases.
func TestVMRepoHashRehearsal3_DesignerProbeSingle(t *testing.T) {
	for _, x := range []string{
		"repo#2026",
		"repo#007",
		"build-team#42",
		"(Repo#2026)",
		"repo#42, repo#43",
		"the#2026",
		"repo#42,repo#43",
		"See repo#2026.",
	} {
		if got := VerifyTranscript(x, x); got != VerifyOK {
			t.Errorf("self(%q) = %q, want VerifyOK", x, got)
		}
	}
	pairs := []struct {
		id   string
		a, b string
		want bool
	}{
		{"S01-at", "repo#2026", "repo@2026", false},
		{"S02-leading-zero", "repo#007", "repo#7", false},
		{"S03-spaced-second-missing", "repo#42, repo#43", "repo#42, repo 43", false},
		{"S04-compact-both-at", "repo#42,repo#43", "repo@42,repo@43", false},
		{"S05-compact-second-at", "repo#42,repo#43", "repo#42,repo@43", false},
		{"S06-compact-vs-spaced", "repo#42,repo#43", "repo#42, repo#43", true},
		{"S07-case", "repo#42", "Repo#42", true},
		{"S08-spoken-number", "repo#42", "repo number 42", false},
		{"S09-missing-hash", "repo#42", "repo 42", false},
		{"S10-article-elision", "the#42", "42", false},
		{"S11-digit-change", "repo#42", "repo#43", false},
		{"S12-sentence-punct", "repo#42!", "repo#42", true},
	}
	for _, p := range pairs {
		t.Run(p.id, func(t *testing.T) {
			fwd := VerifyTranscript(p.a, p.b) == VerifyOK
			rev := VerifyTranscript(p.b, p.a) == VerifyOK
			t.Logf("PROBE id=%s pair=[%q %q] fwd=%v rev=%v want=%v", p.id, p.a, p.b, fwd, rev, p.want)
			if fwd != p.want || rev != p.want {
				t.Errorf("%s [%q %q]: got fwd=%v rev=%v, want %v", p.id, p.a, p.b, fwd, rev, p.want)
			}
		})
	}
}

// TestVMRepoHashRehearsal3_DesignerProbeCompact pins all 13 compact-comma
// repo#digits list regression pairs.
func TestVMRepoHashRehearsal3_DesignerProbeCompact(t *testing.T) {
	target := os.Getenv("VM13328_TARGET")
	if target == "" {
		target = "fi-r3"
	}
	if target != "main" && target != "fi-r3" {
		t.Fatalf("unsupported VM13328_TARGET=%q", target)
	}
	pairs := []struct {
		id       string
		a, b     string
		wantMain bool
		wantFIR3 bool
	}{
		{"C01-compact-vs-spaced", "repo#42,repo#43", "repo#42, repo#43", true, true},
		{"C02-compact-both-at", "repo#42,repo#43", "repo@42,repo@43", false, false},
		{"C03-compact-second-at", "repo#42,repo#43", "repo#42,repo@43", false, false},
		{"C04-grouped-1000-repo", "1,000,repo#42", "1000, repo#42", true, true},
		{"C05-ambig-tail-vs-spaced", "repo#42,1,000", "repo#42, 1,000", false, false},
		{"C06-ambig-tail-at", "repo#42,1,000", "repo@42,1,000", false, false},
		{"C07-3d-compact-vs-spaced", "repo#42,3d#43", "repo#42, 3d#43", true, true},
		{"C08-3d-both-at", "repo#42,3d#43", "repo@42,3d@43", false, false},
		{"C09-3d-second-at", "repo#42,3d#43", "repo#42,3d@43", false, false},
		{"C10-3d-delimiter-collapse", "repo#42,3d#43", "repo#423d#43", false, false},
		{"C11-3d-self", "repo#42,3d#43", "repo#42,3d#43", true, true},
		{"C12-mixed-owner-repo-vs-spaced", "repo#42,acme/router#43", "repo#42, acme/router#43", true, false},
		{"C13-mixed-owner-repo-at", "repo#42,acme/router#43", "repo@42,acme/router#43", false, false},
	}
	for _, p := range pairs {
		t.Run(p.id, func(t *testing.T) {
			want := p.wantMain
			if target == "fi-r3" {
				want = p.wantFIR3
			}
			fwd := VerifyTranscript(p.a, p.b) == VerifyOK
			rev := VerifyTranscript(p.b, p.a) == VerifyOK
			t.Logf("COMPACT_PROBE target=%s id=%s pair=[%q %q] fwd=%v rev=%v want=%v", target, p.id, p.a, p.b, fwd, rev, want)
			if fwd != want || rev != want {
				t.Errorf("%s (%s) [%q %q]: got fwd=%v rev=%v, want %v", p.id, target, p.a, p.b, fwd, rev, want)
			}
		})
	}
}

func TestVMRepoHashRehearsal3_Scaling(t *testing.T) {
	sizes := []int{50, 200, 800, 3200}
	workloads := []struct {
		name  string
		build func(reps int) (a, b string)
	}{
		{
			name: "compact_vs_spaced_list",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(',')
						b.WriteString(", ")
					}
					fmt.Fprintf(&a, "repo#%d", i+1)
					fmt.Fprintf(&b, "repo#%d", i+1)
				}
				return a.String(), b.String()
			},
		},
		{
			name: "digit_leading_compact_list",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(',')
						b.WriteString(", ")
					}
					fmt.Fprintf(&a, "3d#%d", i+1)
					fmt.Fprintf(&b, "3d#%d", i+1)
				}
				return a.String(), b.String()
			},
		},
		{
			name: "adversarial_comma_heavy",
			build: func(reps int) (string, string) {
				var a, b strings.Builder
				for i := 0; i < reps; i++ {
					if i > 0 {
						a.WriteByte(' ')
						b.WriteByte(' ')
					}
					a.WriteString("1,000,repo#42,3d#43,repo#42,1,000")
					b.WriteString("1,000,repo#42,3d#43,repo#42,1,000")
				}
				return a.String(), b.String()
			},
		},
	}

	for _, wl := range workloads {
		var tokTimes []time.Duration
		for _, n := range sizes {
			a, b := wl.build(n)
			start := time.Now()
			ta := tokenizeWithKeys(a)
			tb := tokenizeWithKeys(b)
			tokDur := time.Since(start)
			if len(ta.tokens) == 0 || len(tb.tokens) == 0 {
				t.Fatalf("%s reps=%d: empty tokens", wl.name, n)
			}
			var verifyDur time.Duration
			if n <= 200 {
				vStart := time.Now()
				res := VerifyTranscript(a, b)
				verifyDur = time.Since(vStart)
				if res != VerifyOK {
					t.Fatalf("%s reps=%d: VerifyTranscript = %q, want VerifyOK", wl.name, n, res)
				}
			}
			tokTimes = append(tokTimes, tokDur)
			t.Logf("SCALING workload=%s reps=%d tokens_a=%d tokens_b=%d tokenize=%s verify=%s",
				wl.name, n, len(ta.tokens), len(tb.tokens), tokDur, verifyDur)
		}
		base := tokTimes[0]
		if base < 50*time.Microsecond {
			base = 50 * time.Microsecond
		}
		ratio := float64(tokTimes[len(tokTimes)-1]) / float64(base)
		t.Logf("SCALING_RATIO workload=%s 50->3200 ratio=%.1fx (linear=64x, quadratic=4096x)", wl.name, ratio)
		if ratio > 300 {
			t.Errorf("workload %s tokenize scaling ratio %.1fx exceeds linear bound (300x for 64x input)", wl.name, ratio)
		}
	}
}
