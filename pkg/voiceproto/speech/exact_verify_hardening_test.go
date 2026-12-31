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
	"strings"
	"testing"
	"time"
)

func TestVerifyExactTranscript_HardeningHomographsAndGrouping(t *testing.T) {
	bidirectionalRejects := []struct {
		name string
		a, b string
	}{
		// Apostrophe homographs (all 9 closed-set words, straight and curly, dotted I.D., repeated).
		{"its vs it's", "The cluster renewed its lease today.", "The cluster renewed it's lease today."},
		{"its vs it's curly", "The cluster renewed its lease today.", "The cluster renewed it\u2019s lease today."},
		{"well vs we'll", "The nightly rollout went well today.", "The nightly rollout went we'll today."},
		{"well vs we'll curly", "The nightly rollout went well today.", "The nightly rollout went we\u2019ll today."},
		{"were vs we're", "The archived logs were kept today.", "The archived logs we're kept today."},
		{"were vs we're curly", "The archived logs were kept today.", "The archived logs we\u2019re kept today."},
		{"shell vs she'll", "The container opened a shell today.", "The container opened a she'll today."},
		{"shell vs she'll curly", "The container opened a shell today.", "The container opened a she\u2019ll today."},
		{"lets vs let's", "The policy lets operators approve today.", "The policy let's operators approve today."},
		{"lets vs let's curly", "The policy lets operators approve today.", "The policy let\u2019s operators approve today."},
		{"ID vs I'd", "Please check the ID before rollout.", "Please check the I'd before rollout."},
		{"ID vs I'd curly", "Please check the ID before rollout.", "Please check the I\u2019d before rollout."},
		{"dotted I.D. vs I'd", "Please check the I.D. before rollout.", "Please check the I'd before rollout."},
		{"dotted I.D. vs I'd curly", "Please check the I.D. before rollout.", "Please check the I\u2019d before rollout."},
		{"ill vs I'll", "The worker looked ill after the spike.", "The worker looked I'll after the spike."},
		{"ill vs I'll curly", "The worker looked ill after the spike.", "The worker looked I\u2019ll after the spike."},
		{"cant vs can't", "The notes avoided empty cant today.", "The notes avoided empty can't today."},
		{"cant vs can't curly", "The notes avoided empty cant today.", "The notes avoided empty can\u2019t today."},
		{"wont vs won't", "As was their usual wont today.", "As was their usual won't today."},
		{"wont vs won't curly", "As was their usual wont today.", "As was their usual won\u2019t today."},
		{"repeated moved apostrophe it's/its", "It's clear the cluster renewed its lease.", "Its clear the cluster renewed it's lease."},
		{"repeated moved apostrophe we'll/well", "We'll make sure the rollout goes well.", "Well make sure the rollout goes we'll."},

		// Malformed digit grouping (both directions).
		{"MG bare 1,00 vs one hundred", "1,00", "one hundred"},
		{"MG 1,00 vs one hundred", "The quota limit is 1,00 requests per minute.", "The quota limit is one hundred requests per minute."},
		{"MG 1,00 vs 100", "The quota limit is 1,00 requests per minute.", "The quota limit is 100 requests per minute."},
		{"MG 1,0000 vs 10000", "The batch size is 1,0000 records today.", "The batch size is 10000 records today."},
		{"MG 1,0000 vs ten thousand", "The batch size is 1,0000 records today.", "The batch size is ten thousand records today."},
		{"MG 1,2 vs twelve", "The latency threshold is 1,2 seconds today.", "The latency threshold is twelve seconds today."},
		{"MG 1,2 vs 12", "The latency threshold is 1,2 seconds today.", "The latency threshold is 12 seconds today."},
		{"MG 1,2 vs 1 2", "The latency threshold is 1,2 seconds today.", "The latency threshold is 1 2 seconds today."},
		{"MG 0,125 vs 0125", "The weight is 0,125 units today.", "The weight is 0125 units today."},
		{"MG 0,125 vs one hundred twenty five", "The weight is 0,125 units today.", "The weight is one hundred twenty five units today."},
		{"MG 1234,567 vs 1234567", "The count is 1234,567 items today.", "The count is 1234567 items today."},
		{"MG 12,34 vs 1234", "The total is 12,34 units today.", "The total is 1234 units today."},
		{"MG 0,000 vs 0000", "The code is 0,000 today.", "The code is 0000 today."},
		{"MG 1,000,00 vs 100000", "The limit is 1,000,00 today.", "The limit is 100000 today."},
		{"MG 1,234,56 vs 123456", "The limit is 1,234,56 today.", "The limit is 123456 today."},
		{"MG 1,23,456 vs 123456", "The limit is 1,23,456 today.", "The limit is 123456 today."},
		{"MG 1,234.5,678 vs 1234.5678", "The value is 1,234.5,678 today.", "The value is 1234.5678 today."},
		{"MG 1.000,5 vs 1000.5", "The value is 1.000,5 today.", "The value is 1000.5 today."},
		{"MG $1,00 vs 100 dollars", "Pay $1,00 now.", "Pay 100 dollars now."},
		{"MG 1,000,.5,000 vs 1000 .5000", "Values 1,000,.5,000 today.", "Values 1000 .5000 today."},
		{"MG leading decimal .1,000 vs .1000", "The ratio is .1,000 today.", "The ratio is .1000 today."},
		{"MG leading decimal .12,345 vs .12345", "The ratio is .12,345 today.", "The ratio is .12345 today."},
		{"MG negative leading decimal -.1,000 vs -.1000", "The offset is -.1,000 today.", "The offset is -.1000 today."},
		{"MG double comma 1,,2 vs 1 2", "The sequence is 1,,2 today.", "The sequence is 1 2 today."},
		{"MG double comma 1,,234 vs 1 234", "The sequence is 1,,234 today.", "The sequence is 1 234 today."},
		{"MG double comma bare 1,,2 vs 1 2", "1,,2", "1 2"},
		{"MG double comma bare 1,,234 vs 1 234", "1,,234", "1 234"},
		{"MG double comma prefix 1,000,,234 vs 1000,,234", "The estimate is 1,000,,234 units today.", "The estimate is 1000,,234 units today."},
		{"MG double comma suffix 1,,234,567 vs 1,,234567", "The estimate is 1,,234,567 units today.", "The estimate is 1,,234567 units today."},
		{"MG decimal double comma 1.2,,000 vs 1.2 000", "Value 1.2,,000 today.", "Value 1.2 000 today."},
		{"MG numeric double dot 1..5 vs 1 5", "The estimate is 1..5 units today.", "The estimate is 1 5 units today."},
		{"MG bare double dot ..5 vs 5", "The estimate is ..5 units today.", "The estimate is 5 units today."},
		{"MG numeric double dot 1..1,000 vs 1 1000", "The estimate is 1..1,000 units today.", "The estimate is 1 1000 units today."},
		{"MG numeric triple dot 1...5 vs 1 5", "The estimate is 1...5 units today.", "The estimate is 1 5 units today."},
	}

	for _, tc := range bidirectionalRejects {
		t.Run(tc.name+"/forward", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
		t.Run(tc.name+"/reverse", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.b, tc.a, got, VerifyMismatch)
			}
		})
	}
}

func TestVerifyExactTranscript_HardeningPreservedControls(t *testing.T) {
	bidirectionalAccepts := []struct {
		name string
		a, b string
	}{
		// Faithful readbacks & identical text.
		{"identical prose", "The nightly rollout went well on staging.", "The nightly rollout went well on staging."},
		{"identical malformed 1,00", "The quota limit is 1,00 requests.", "The quota limit is 1,00 requests."},
		{"identical malformed 0,125", "The weight is 0,125 units.", "The weight is 0,125 units."},
		{"identical malformed 1,2", "The latency is 1,2 seconds.", "The latency is 1,2 seconds."},
		{"identical malformed .1,000", "The ratio is .1,000 today.", "The ratio is .1,000 today."},
		{"identical malformed .12,345", "The ratio is .12,345 today.", "The ratio is .12,345 today."},
		{"identical malformed -.1,000", "The offset is -.1,000 today.", "The offset is -.1,000 today."},
		{"identical malformed 1,,2", "The sequence is 1,,2 today.", "The sequence is 1,,2 today."},
		{"identical malformed 1,,234", "The sequence is 1,,234 today.", "The sequence is 1,,234 today."},
		{"identical malformed 1,000,,234", "The estimate is 1,000,,234 units today.", "The estimate is 1,000,,234 units today."},
		{"identical malformed 1,,234,567", "The estimate is 1,,234,567 units today.", "The estimate is 1,,234,567 units today."},
		{"identical numeric dot run 1..5", "The estimate is 1..5 units today.", "The estimate is 1..5 units today."},
		{"identical bare dot run ..5", "The estimate is ..5 units today.", "The estimate is ..5 units today."},
		{"identical numeric dot run 1..1,000", "The estimate is 1..1,000 units today.", "The estimate is 1..1,000 units today."},
		{"identical numeric triple dot 1...5", "The estimate is 1...5 units today.", "The estimate is 1...5 units today."},

		// Legitimate lists, leading decimals, and ellipsis controls preserved.
		{"legitimate list 1, 2, 3", "Check 1, 2, 3 today.", "Check 1 2 3 today."},
		{"legitimate list of thousands", "Ship 1,234, 5,678 today.", "Ship 1234 5678 today."},
		{"leading decimal .5 vs 0.5", "Use .5 seconds.", "Use 0.5 seconds."},
		{"negative leading decimal -.5 vs minus 0.5", "Offset is -.5.", "Offset is minus 0.5."},
		{"ellipsis Wait...1,000 vs Wait...1000", "Wait...1,000", "Wait...1000"},
		{"ellipsis Wait...1,000 vs Wait 1000", "Wait...1,000", "Wait 1000"},

		// Valid thousands preserved.
		{"valid 1,000 vs 1000", "The quota limit is 1,000 requests per minute.", "The quota limit is 1000 requests per minute."},
		{"valid 1,234,567 vs 1234567", "The count is 1,234,567 items.", "The count is 1234567 items."},
		{"valid 1,000,000 vs 1000000", "The count is 1,000,000 items.", "The count is 1000000 items."},
		{"valid 10,000 vs 10000", "The batch size is 10,000 records.", "The batch size is 10000 records."},
		{"valid 1,000.50 vs 1000.50", "The balance is 1,000.50 units.", "The balance is 1000.50 units."},
		{"valid 1,234.56 vs 1234.56", "The balance is 1,234.56 units.", "The balance is 1234.56 units."},
		{"valid 1,000.00 vs 1000.00", "The balance is 1,000.00 units.", "The balance is 1000.00 units."},
		{"valid 1,000.000 vs 1000.000", "The balance is 1,000.000 units.", "The balance is 1000.000 units."},
		{"valid $1,000 vs 1000 dollars", "Pay $1,000 today.", "Pay 1000 dollars today."},
		{"valid -1,000 vs minus 1000", "Offset is -1,000.", "Offset is minus 1000."},
		{"valid sentence-final 1,000.", "Limit is 1,000.", "Limit is 1000"},
		{"valid clause-comma 1,000,", "Ship 1,000, not 2,000.", "Ship 1000 not 2000"},

		// Apostrophe typography equivalence (straight ' vs curly ’).
		{"typo it's straight vs curly", "It's ready.", "It\u2019s ready."},
		{"typo we'll straight vs curly", "We'll ship it.", "We\u2019ll ship it."},
		{"typo we're straight vs curly", "We're ready.", "We\u2019re ready."},
		{"typo she'll straight vs curly", "She'll check.", "She\u2019ll check."},
		{"typo let's straight vs curly", "Let's ship.", "Let\u2019s ship."},
		{"typo I'd straight vs curly", "I'd check.", "I\u2019d check."},
		{"typo I'll straight vs curly", "I'll check.", "I\u2019ll check."},
		{"typo can't straight vs curly", "We can't ship.", "We can\u2019t ship."},
		{"typo won't straight vs curly", "It won't run.", "It won\u2019t run."},
		{"typo non-homograph don't straight vs curly", "Don't ship yet.", "Don\u2019t ship yet."},

		// Existing unchanged equivalences.
		{"ID vs I.D.", "Check the ID now.", "Check the I.D. now."},
		{"non-homograph Here's vs Heres", "Here's the log.", "Heres the log."},
		{"hyphenated well-known", "A well-known fix.", "A well known fix."},
	}

	for _, tc := range bidirectionalAccepts {
		t.Run(tc.name+"/forward", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.a, tc.b, got)
			}
		})
		t.Run(tc.name+"/reverse", func(t *testing.T) {
			if got := VerifyExactTranscript(tc.b, tc.a); got != VerifyOK {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want VerifyOK", tc.b, tc.a, got)
			}
		})
	}

	// Truncation with homograph stays VerifyPartial.
	if got := VerifyExactTranscript("The run finished and it's ready for deployment.", "The run finished and it's ready"); got != VerifyPartial {
		t.Errorf("truncation with homograph = %q, want %q", got, VerifyPartial)
	}

	// Existing control_pos rejection (1,000 vs spoken "one thousand") stays VerifyMismatch.
	if got := VerifyExactTranscript("The quota limit is 1,000 requests per minute.", "The quota limit is one thousand requests per minute."); got != VerifyMismatch {
		t.Errorf("1,000 vs one thousand = %q, want %q", got, VerifyMismatch)
	}
}

// TestVerifyExactTranscript_LongNumericSpans exercises long valid thousands
// spans and long malformed-tail spans to confirm per-span validation keeps
// valid commas stripped, malformed spans material throughout, and identical
// malformed spans equal without brittle timing assertions.
func TestVerifyExactTranscript_LongNumericSpans(t *testing.T) {
	for _, groups := range []int{128, 512, 2048} {
		t.Run(fmt.Sprintf("groups_%d", groups), func(t *testing.T) {
			validGrouped := "1" + strings.Repeat(",000", groups)
			validPlain := "1" + strings.Repeat("000", groups)
			if got := VerifyExactTranscript(validGrouped, validGrouped); got != VerifyOK {
				t.Fatalf("long valid self match (groups=%d) = %q, want VerifyOK", groups, got)
			}
			if got := VerifyExactTranscript(validGrouped, validPlain); got != VerifyOK {
				t.Fatalf("long valid grouped vs plain (groups=%d) = %q, want VerifyOK", groups, got)
			}
			if got := VerifyExactTranscript(validPlain, validGrouped); got != VerifyOK {
				t.Fatalf("long valid plain vs grouped (groups=%d) = %q, want VerifyOK", groups, got)
			}

			// A single malformed tail group invalidates the entire numeric span:
			// every comma in that span stays material.
			malformedTail := validGrouped + ",00"
			malformedPlain := validPlain + "00"
			malformedPartialStrip := validPlain + ",00"
			if got := VerifyExactTranscript(malformedTail, malformedTail); got != VerifyOK {
				t.Fatalf("long malformed-tail self match (groups=%d) = %q, want VerifyOK", groups, got)
			}
			if got := VerifyExactTranscript(malformedTail, malformedPlain); got != VerifyMismatch {
				t.Fatalf("long malformed-tail vs plain (groups=%d) = %q, want VerifyMismatch", groups, got)
			}
			if got := VerifyExactTranscript(malformedPlain, malformedTail); got != VerifyMismatch {
				t.Fatalf("long plain vs malformed-tail (groups=%d) = %q, want VerifyMismatch", groups, got)
			}
			if got := VerifyExactTranscript(malformedTail, malformedPartialStrip); got != VerifyMismatch {
				t.Fatalf("long malformed-tail vs partial strip (groups=%d) = %q, want VerifyMismatch", groups, got)
			}

			// A doubled comma inside an otherwise valid thousands run invalidates
			// the entire span so neither prefix nor suffix commas are stripped.
			malformedDouble := validGrouped + ",,234"
			malformedDoublePrefixStripped := validPlain + ",,234"
			if got := VerifyExactTranscript(malformedDouble, malformedDouble); got != VerifyOK {
				t.Fatalf("long doubled-comma self match (groups=%d) = %q, want VerifyOK", groups, got)
			}
			if got := VerifyExactTranscript(malformedDouble, malformedDoublePrefixStripped); got != VerifyMismatch {
				t.Fatalf("long doubled-comma vs prefix stripped (groups=%d) = %q, want VerifyMismatch", groups, got)
			}
		})
	}

	// Adjacent valid/malformed spans separated by ",." remain disjoint.
	adj := "1,000" + strings.Repeat(",.5,000", 512)
	adjStripped := "1000" + strings.Repeat(" .5000", 512)
	if got := VerifyExactTranscript(adj, adj); got != VerifyOK {
		t.Fatalf("long adjacent ,. self match = %q, want VerifyOK", got)
	}
	if got := VerifyExactTranscript(adj, adjStripped); got != VerifyMismatch {
		t.Fatalf("long adjacent ,. vs stripped = %q, want VerifyMismatch", got)
	}

	// Long repeated-comma run between digits stays material and linear.
	longCommas := "1" + strings.Repeat(",", 2048) + "2"
	if got := VerifyExactTranscript(longCommas, longCommas); got != VerifyOK {
		t.Fatalf("long comma run self match = %q, want VerifyOK", got)
	}
	if got := VerifyExactTranscript(longCommas, "1 2"); got != VerifyMismatch {
		t.Fatalf("long comma run vs space-separated = %q, want VerifyMismatch", got)
	}

	// Long dot runs (prose ellipsis and numeric dot run) with a coarse 5s
	// ceiling per case to guard against severe slowdown (not a proof of linear
	// scaling). Inputs are built before timing and measured synchronously.
	const maxDotRunDuration = 5 * time.Second
	t.Run("prose_200k_dots", func(t *testing.T) {
		longProseDots := "a" + strings.Repeat(".", 200_000) + "5"
		start := time.Now()
		got := VerifyExactTranscript(longProseDots, "a 5")
		elapsed := time.Since(start)
		if got != VerifyOK {
			t.Fatalf("long prose dot run vs space-separated = %q, want VerifyOK", got)
		}
		t.Logf("prose_200k_dots elapsed=%s", elapsed)
		if elapsed > maxDotRunDuration {
			t.Fatalf("long prose dot run took %s, exceeds coarse %s slowdown guard", elapsed, maxDotRunDuration)
		}
	})
	t.Run("numeric_200k_dots", func(t *testing.T) {
		longNumDots := "1" + strings.Repeat(".", 200_000) + "5"
		start := time.Now()
		got := VerifyExactTranscript(longNumDots, "1 5")
		elapsed := time.Since(start)
		if got != VerifyMismatch {
			t.Fatalf("long numeric dot run vs space-separated = %q, want VerifyMismatch", got)
		}
		t.Logf("numeric_200k_dots elapsed=%s", elapsed)
		if elapsed > maxDotRunDuration {
			t.Fatalf("long numeric dot run took %s, exceeds coarse %s slowdown guard", elapsed, maxDotRunDuration)
		}
		if got := VerifyExactTranscript(longNumDots, longNumDots); got != VerifyOK {
			t.Fatalf("long numeric dot run self match = %q, want VerifyOK", got)
		}
	})
}

// TestVerifyExactTranscript_IsolatedFromOrdinaryVerifyTranscript confirms that
// hardening exact_verify.go does not alter VerifyTranscript (verify.go)
// behavior on malformed groupings.
func TestVerifyExactTranscript_IsolatedFromOrdinaryVerifyTranscript(t *testing.T) {
	isolatedPairs := []struct {
		name      string
		a, b      string
		wantOrdOK bool
	}{
		{"MG-10000_to_10000", "The batch size is 1,0000 records today.", "The batch size is 10000 records today.", false},
		{"MG-1_2_to_twelve", "The latency threshold is 1,2 seconds today.", "The latency threshold is twelve seconds today.", false},
		{"MG-0_125_to_0125", "The weight is 0,125 units today.", "The weight is 0125 units today.", false},
		{"MG-1234_567_to_1234567", "The count is 1234,567 items today.", "The count is 1234567 items today.", false},
		{"MG-12_34_to_1234", "The total is 12,34 units today.", "The total is 1234 units today.", false},
		{"1_00_to_one_hundred", "The quota limit is 1,00 requests per minute.", "The quota limit is one hundred requests per minute.", false},
	}
	for _, tc := range isolatedPairs {
		t.Run(tc.name, func(t *testing.T) {
			ordOK := VerifyTranscript(tc.a, tc.b) == VerifyOK
			if ordOK != tc.wantOrdOK {
				t.Errorf("VerifyTranscript(%q, %q) ok=%v, want %v (must stay isolated from exact_verify.go)", tc.a, tc.b, ordOK, tc.wantOrdOK)
			}
			if got := VerifyExactTranscript(tc.a, tc.b); got != VerifyMismatch {
				t.Errorf("VerifyExactTranscript(%q, %q) = %q, want %q", tc.a, tc.b, got, VerifyMismatch)
			}
		})
	}
}
