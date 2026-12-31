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
	"strings"
	"testing"
	"time"
)

type groupingSpecCase struct {
	id        string
	category  string
	a         string
	b         string
	wantAllow bool
}

func groupingSpecCases() []groupingSpecCase {
	longPrefix := strings.Repeat("The automated deployment pipeline verified the staging artifact and recorded the metric value as ", 6)
	longSuffix := strings.Repeat(" before advancing the release train to the next verification stage without further alerts.", 6)

	var longMalformedA, longMalformedB strings.Builder
	for i := 0; i < 400; i++ {
		if i > 0 {
			longMalformedA.WriteByte(',')
		}
		longMalformedA.WriteString("12")
		longMalformedB.WriteString("12")
	}

	var longDoubleCommaA, longDoubleCommaB strings.Builder
	for i := 0; i < 400; i++ {
		if i > 0 {
			longDoubleCommaA.WriteString(",,")
			longDoubleCommaB.WriteByte(' ')
		}
		longDoubleCommaA.WriteString("12")
		longDoubleCommaB.WriteString("12")
	}

	var longManyValidA, longManyValidB strings.Builder
	longManyValidA.WriteString("Totals:")
	longManyValidB.WriteString("Totals:")
	for i := 0; i < 80; i++ {
		longManyValidA.WriteString(" 1,000")
		longManyValidB.WriteString(" 1000")
	}
	longManyValidA.WriteString(" done.")
	longManyValidB.WriteString(" done.")

	var longManyMalformedA, longManyMalformedB strings.Builder
	longManyMalformedA.WriteString("Totals:")
	longManyMalformedB.WriteString("Totals:")
	for i := 0; i < 79; i++ {
		longManyMalformedA.WriteString(" 1,000")
		longManyMalformedB.WriteString(" 1000")
	}
	longManyMalformedA.WriteString(" 1,0000 done.")
	longManyMalformedB.WriteString(" 10000 done.")

	return []groupingSpecCase{
		// Core malformed digit grouping (fail closed both directions).
		{id: "MG-1_0000-bare", category: "malformed_core", a: "1,0000", b: "10000", wantAllow: false},
		{id: "MG-1_0000-sent", category: "malformed_core", a: "The batch size is 1,0000 records today.", b: "The batch size is 10000 records today.", wantAllow: false},
		{id: "MG-1_2-twelve-bare", category: "malformed_core", a: "1,2", b: "twelve", wantAllow: false},
		{id: "MG-1_2-twelve-sent", category: "malformed_core", a: "The retry count is 1,2 attempts today.", b: "The retry count is twelve attempts today.", wantAllow: false},
		{id: "MG-1_2-12-bare", category: "malformed_core", a: "1,2", b: "12", wantAllow: false},
		{id: "MG-0_125-0125-bare", category: "malformed_core", a: "0,125", b: "0125", wantAllow: false},
		{id: "MG-0_125-0125-sent", category: "malformed_core", a: "The offset value is 0,125 units today.", b: "The offset value is 0125 units today.", wantAllow: false},
		{id: "MG-0_125-125-bare", category: "malformed_core", a: "0,125", b: "125", wantAllow: false},
		{id: "MG-0_125-00_125-bare", category: "malformed_core", a: "0,125", b: "00,125", wantAllow: false},
		{id: "MG-1234_567-bare", category: "malformed_core", a: "1234,567", b: "1234567", wantAllow: false},
		{id: "MG-1234_567-sent", category: "malformed_core", a: "The total rows are 1234,567 entries today.", b: "The total rows are 1234567 entries today.", wantAllow: false},
		{id: "MG-12_34-bare", category: "malformed_core", a: "12,34", b: "1234", wantAllow: false},
		{id: "MG-12_34-sent", category: "malformed_core", a: "The port index is 12,34 on staging today.", b: "The port index is 1234 on staging today.", wantAllow: false},
		{id: "MG-1_00-100-bare", category: "malformed_diagnostic", a: "1,00", b: "100", wantAllow: false},
		{id: "MG-1_00-100-sent", category: "malformed_diagnostic", a: "The quota limit is 1,00 requests today.", b: "The quota limit is 100 requests today.", wantAllow: false},
		{id: "MG-1_00-one-hundred-bare", category: "malformed_diagnostic", a: "1,00", b: "one hundred", wantAllow: false},
		{id: "MG-1_00-one-hundred-sent", category: "malformed_diagnostic", a: "The quota limit is 1,00 requests today.", b: "The quota limit is one hundred requests today.", wantAllow: false},

		// R2 Leading-decimal comma collapse (fail closed both directions).
		{id: "R2-LD-dot1_000-bare", category: "r2_leading_decimal", a: ".1,000", b: ".1000", wantAllow: false},
		{id: "R2-LD-dot1_000-sent", category: "r2_leading_decimal", a: "Value .1,000 today.", b: "Value .1000 today.", wantAllow: false},
		{id: "R2-LD-dot12_345-bare", category: "r2_leading_decimal", a: ".12,345", b: ".12345", wantAllow: false},
		{id: "R2-LD-dot12_345-sent", category: "r2_leading_decimal", a: "Value .12,345 today.", b: "Value .12345 today.", wantAllow: false},
		{id: "R2-LD-neg-dot1_000-bare", category: "r2_leading_decimal", a: "-.1,000", b: "-.1000", wantAllow: false},
		{id: "R2-LD-neg-dot1_000-sent", category: "r2_leading_decimal", a: "Value -.1,000 today.", b: "Value -.1000 today.", wantAllow: false},
		{id: "R2-LD-plus-dot1_000-sent", category: "r2_leading_decimal", a: "Value +.1,000 today.", b: "Value +.1000 today.", wantAllow: false},
		{id: "R2-LD-paren-dot1_000", category: "r2_leading_decimal", a: "Value (.1,000) today.", b: "Value (.1000) today.", wantAllow: false},
		{id: "R2-LD-currency-dot1_000", category: "r2_leading_decimal", a: "Cost $.1,000 today.", b: "Cost $.1000 today.", wantAllow: false},
		{id: "R2-LD-comma-dot1_000", category: "r2_leading_decimal", a: "Value ,.1,000 today.", b: "Value ,.1000 today.", wantAllow: false},
		{id: "R2-LD-dot1_000-vs-grouped-int", category: "r2_leading_decimal", a: "Value .1,000 today.", b: "Value 1,000 today.", wantAllow: false},
		{id: "R2-LD-dot1_000-vs-plain-int", category: "r2_leading_decimal", a: "Value .1,000 today.", b: "Value 1000 today.", wantAllow: false},

		// R2 Double-comma and repeated-comma separation (fail closed both directions).
		{id: "R2-DC-1__2-space-bare", category: "r2_double_comma", a: "1,,2", b: "1 2", wantAllow: false},
		{id: "R2-DC-1__2-space-sent", category: "r2_double_comma", a: "Value 1,,2 today.", b: "Value 1 2 today.", wantAllow: false},
		{id: "R2-DC-1__2-merged", category: "r2_double_comma", a: "1,,2", b: "12", wantAllow: false},
		{id: "R2-DC-1__2-single-comma", category: "r2_double_comma", a: "1,,2", b: "1,2", wantAllow: false},
		{id: "R2-DC-1__2-list-space", category: "r2_double_comma", a: "1,,2", b: "1, 2", wantAllow: false},
		{id: "R2-DC-1__234-space-bare", category: "r2_double_comma", a: "1,,234", b: "1 234", wantAllow: false},
		{id: "R2-DC-1__234-space-sent", category: "r2_double_comma", a: "Value 1,,234 today.", b: "Value 1 234 today.", wantAllow: false},
		{id: "R2-DC-1__234-merged", category: "r2_double_comma", a: "1,,234", b: "1234", wantAllow: false},
		{id: "R2-DC-1__234-valid", category: "r2_double_comma", a: "1,,234", b: "1,234", wantAllow: false},
		{id: "R2-DC-1___2-triple", category: "r2_double_comma", a: "Value 1,,,2 today.", b: "Value 1 2 today.", wantAllow: false},
		{id: "R2-DC-1_2__3-mixed", category: "r2_double_comma", a: "Value 1,2,,3 today.", b: "Value 1,2 3 today.", wantAllow: false},
		{id: "R2-DC-1__2_000-split", category: "r2_double_comma", a: "Value 1,,2,000 today.", b: "Value 1 2000 today.", wantAllow: false},
		{id: "R2-DC-1_dot_2__3-decimal", category: "r2_double_comma", a: "Value 1.2,,3 today.", b: "Value 1.2 3 today.", wantAllow: false},

		// Split-token variants (must NOT treat malformed separators as whitespace).
		{id: "SPLIT-1_0000-space", category: "split_token", a: "1,0000", b: "1 0000", wantAllow: false},
		{id: "SPLIT-1_0000-comma-space", category: "split_token", a: "1,0000", b: "1, 0000", wantAllow: false},
		{id: "SPLIT-1_2-space", category: "split_token", a: "1,2", b: "1 2", wantAllow: false},
		{id: "SPLIT-1_2-comma-space", category: "split_token", a: "1,2", b: "1, 2", wantAllow: false},
		{id: "SPLIT-1_2-words", category: "split_token", a: "1,2", b: "one two", wantAllow: false},
		{id: "SPLIT-0_125-space", category: "split_token", a: "0,125", b: "0 125", wantAllow: false},
		{id: "SPLIT-1234_567-space", category: "split_token", a: "1234,567", b: "1234 567", wantAllow: false},
		{id: "SPLIT-12_34-space", category: "split_token", a: "12,34", b: "12 34", wantAllow: false},
		{id: "SPLIT-1_00-space", category: "split_token", a: "1,00", b: "1 00", wantAllow: false},
		{id: "SPLIT-list-vs-joined", category: "split_token", a: "1, 2, 3", b: "1,2,3", wantAllow: false},

		// Entire numeric span validation (no valid-looking prefix stripping).
		{id: "SPAN-prefix-1_234_56-stripped", category: "whole_span", a: "1,234,56", b: "123456", wantAllow: false},
		{id: "SPAN-prefix-1_234_56-partial", category: "whole_span", a: "1,234,56", b: "1234,56", wantAllow: false},
		{id: "SPAN-prefix-1_234_56-split", category: "whole_span", a: "1,234,56", b: "1,234 56", wantAllow: false},
		{id: "SPAN-prefix-1_234_56-split-strip", category: "whole_span", a: "1,234,56", b: "1234 56", wantAllow: false},
		{id: "SPAN-double-comma-1_000__000-strip", category: "whole_span", a: "1,000,,000", b: "1000000", wantAllow: false},
		{id: "SPAN-double-comma-1_000__000-valid", category: "whole_span", a: "1,000,,000", b: "1,000,000", wantAllow: false},
		{id: "SPAN-double-comma-1_000__567-split", category: "whole_span", a: "1,000,,567", b: "1000 567", wantAllow: false},
		{id: "SPAN-double-comma-1_000__567-valid-split", category: "whole_span", a: "1,000,,567", b: "1,000 567", wantAllow: false},
		{id: "SPAN-double-comma-1__234_567-split", category: "whole_span", a: "1,,234,567", b: "1 234567", wantAllow: false},
		{id: "SPAN-multidot-1_000_5_6", category: "whole_span", a: "1,000.5.6", b: "1000.5.6", wantAllow: false},
		{id: "SPAN-euro-1_000_5-dot", category: "whole_span", a: "1.000,5", b: "1.0005", wantAllow: false},
		{id: "SPAN-euro-1_000_5-us", category: "whole_span", a: "1.000,5", b: "1000.5", wantAllow: false},
		{id: "SPAN-euro-1_000_5-split", category: "whole_span", a: "1.000,5", b: "1.000 5", wantAllow: false},
		{id: "SPAN-comma-after-dot-1_234_5_6", category: "whole_span", a: "1,234.5,6", b: "1234.56", wantAllow: false},
		{id: "SPAN-leading-zeros-00_000", category: "whole_span", a: "00,000", b: "00000", wantAllow: false},

		// Preserve identical text (verbatim self-match on malformed spans and leading decimals).
		{id: "IDENT-1_0000", category: "preserve_identical", a: "The batch size is 1,0000 records.", b: "The batch size is 1,0000 records.", wantAllow: true},
		{id: "IDENT-1_2", category: "preserve_identical", a: "The retry count is 1,2 attempts.", b: "The retry count is 1,2 attempts.", wantAllow: true},
		{id: "IDENT-0_125", category: "preserve_identical", a: "The offset is 0,125 units.", b: "The offset is 0,125 units.", wantAllow: true},
		{id: "IDENT-1234_567", category: "preserve_identical", a: "Rows: 1234,567.", b: "Rows: 1234,567.", wantAllow: true},
		{id: "IDENT-12_34", category: "preserve_identical", a: "Port 12,34.", b: "Port 12,34.", wantAllow: true},
		{id: "IDENT-1_00", category: "preserve_identical", a: "Quota 1,00.", b: "Quota 1,00.", wantAllow: true},
		{id: "IDENT-1_234_56", category: "preserve_identical", a: "Code 1,234,56.", b: "Code 1,234,56.", wantAllow: true},
		{id: "IDENT-1_000__000", category: "preserve_identical", a: "Raw 1,000,,000.", b: "Raw 1,000,,000.", wantAllow: true},
		{id: "IDENT-euro-1_000_5", category: "preserve_identical", a: "Value 1.000,5.", b: "Value 1.000,5.", wantAllow: true},
		{id: "IDENT-R2-dot1_000", category: "preserve_identical", a: "Value .1,000 today.", b: "Value .1,000 today.", wantAllow: true},
		{id: "IDENT-R2-dot12_345", category: "preserve_identical", a: "Value .12,345 today.", b: "Value .12,345 today.", wantAllow: true},
		{id: "IDENT-R2-neg-dot1_000", category: "preserve_identical", a: "Value -.1,000 today.", b: "Value -.1,000 today.", wantAllow: true},
		{id: "IDENT-R2-1__2", category: "preserve_identical", a: "Value 1,,2 today.", b: "Value 1,,2 today.", wantAllow: true},
		{id: "IDENT-R2-1__234", category: "preserve_identical", a: "Value 1,,234 today.", b: "Value 1,,234 today.", wantAllow: true},
		{id: "IDENT-R2-leading-decimal-dot1000", category: "preserve_leading_decimal", a: "Value .1000 today.", b: "Value .1000 today.", wantAllow: true},
		{id: "IDENT-R2-leading-decimal-dot12345", category: "preserve_leading_decimal", a: "Value .12345 today.", b: "Value .12345 today.", wantAllow: true},
		{id: "IDENT-R2-leading-decimal-neg-dot1000", category: "preserve_leading_decimal", a: "Value -.1000 today.", b: "Value -.1000 today.", wantAllow: true},
		{id: "IDENT-R2-leading-decimal-dot5", category: "preserve_leading_decimal", a: "Delta is .5 units.", b: "Delta is .5 units.", wantAllow: true},

		// Preserve valid grouped thousands/decimals.
		{id: "VALID-1_000-digits", category: "preserve_valid", a: "The quota limit is 1,000 requests.", b: "The quota limit is 1000 requests.", wantAllow: true},
		{id: "VALID-1_000-words", category: "preserve_valid", a: "The quota limit is 1,000 requests.", b: "The quota limit is one thousand requests.", wantAllow: true},
		{id: "VALID-1_234_567", category: "preserve_valid", a: "The total rows are 1,234,567 entries.", b: "The total rows are 1234567 entries.", wantAllow: true},
		{id: "VALID-1_234_56", category: "preserve_valid", a: "The balance is 1,234.56 dollars.", b: "The balance is 1234.56 dollars.", wantAllow: true},
		{id: "VALID-999_999_99", category: "preserve_valid", a: "Cap 999,999.99 reached.", b: "Cap 999999.99 reached.", wantAllow: true},

		// Preserve sentence punctuation, ellipsis controls, and ordinary lists.
		{id: "PUNCT-trailing-period", category: "preserve_punct", a: "The total is 1,000.", b: "The total is 1000.", wantAllow: true},
		{id: "PUNCT-list-commas", category: "preserve_punct", a: "Counts: 1,000, 2,000, and 3,000.", b: "Counts: 1000, 2000, and 3000.", wantAllow: true},
		{id: "PUNCT-parens-bang", category: "preserve_punct", a: "Approved (1,000)!", b: "Approved (1000)!", wantAllow: true},
		{id: "PUNCT-quotes-qmark", category: "preserve_punct", a: `Did you say "1,234.56"?`, b: `Did you say "1234.56"?`, wantAllow: true},
		{id: "PUNCT-ellipsis", category: "preserve_punct", a: "Wait...1,000 items.", b: "Wait...1000 items.", wantAllow: true},
		{id: "PUNCT-leading-ellipsis", category: "preserve_punct", a: "...1,000 items.", b: "...1000 items.", wantAllow: true},
		{id: "LIST-ordinary-identical", category: "preserve_list", a: "Steps 1, 2, 3 complete.", b: "Steps 1, 2, 3 complete.", wantAllow: true},
		{id: "LIST-ordinary-spaced", category: "preserve_list", a: "Steps 1, 2, 3 complete.", b: "Steps 1 2 3 complete.", wantAllow: true},
		{id: "LIST-ordinary-words", category: "preserve_list", a: "Steps 1, 2, 3 complete.", b: "Steps one two three complete.", wantAllow: true},
		{id: "LIST-ordinary-vs-merged", category: "preserve_list", a: "Steps 1, 2, 3 complete.", b: "Steps 123 complete.", wantAllow: false},

		// Repeated values.
		{id: "REP-valid-both", category: "repeated", a: "Sent 1,000 and 1,000 items.", b: "Sent 1000 and 1000 items.", wantAllow: true},
		{id: "REP-malformed-ident", category: "repeated", a: "Sent 1,0000 and 1,0000 items.", b: "Sent 1,0000 and 1,0000 items.", wantAllow: true},
		{id: "REP-malformed-one-changed", category: "repeated", a: "Sent 1,0000 and 1,0000 items.", b: "Sent 10000 and 1,0000 items.", wantAllow: false},
		{id: "REP-malformed-both-changed", category: "repeated", a: "Sent 1,0000 and 1,0000 items.", b: "Sent 10000 and 10000 items.", wantAllow: false},
		{id: "REP-mixed-valid-and-malformed", category: "repeated", a: "Sent 1,000 and 1,0000 items.", b: "Sent 1000 and 10000 items.", wantAllow: false},

		// Signs (-1,000, +1,000).
		{id: "SIGN-minus-valid", category: "signs", a: "Delta is -1,000 units.", b: "Delta is -1000 units.", wantAllow: true},
		{id: "SIGN-plus-valid", category: "signs", a: "Delta is +1,000 units.", b: "Delta is +1000 units.", wantAllow: true},
		{id: "SIGN-minus-dropped", category: "signs", a: "Delta is -1,000 units.", b: "Delta is 1000 units.", wantAllow: false},
		{id: "SIGN-plus-dropped", category: "signs", a: "Delta is +1,000 units.", b: "Delta is 1000 units.", wantAllow: false},
		{id: "SIGN-minus-vs-plus", category: "signs", a: "Delta is -1,000 units.", b: "Delta is +1,000 units.", wantAllow: false},
		{id: "SIGN-minus-malformed-changed", category: "signs", a: "Delta is -1,0000 units.", b: "Delta is -10000 units.", wantAllow: false},
		{id: "SIGN-plus-malformed-changed", category: "signs", a: "Delta is +1,2 units.", b: "Delta is +12 units.", wantAllow: false},
		{id: "SIGN-minus-malformed-ident", category: "signs", a: "Delta is -1,0000 units.", b: "Delta is -1,0000 units.", wantAllow: true},

		// Percent (1,000%).
		{id: "PCT-valid-symbol", category: "percent", a: "Growth is 1,000% today.", b: "Growth is 1000% today.", wantAllow: true},
		{id: "PCT-valid-spoken", category: "percent", a: "Growth is 1,000% today.", b: "Growth is one thousand percent today.", wantAllow: true},
		{id: "PCT-malformed-changed", category: "percent", a: "Growth is 1,0000% today.", b: "Growth is 10000% today.", wantAllow: false},
		{id: "PCT-malformed-spoken", category: "percent", a: "Growth is 1,2% today.", b: "Growth is twelve percent today.", wantAllow: false},
		{id: "PCT-malformed-ident", category: "percent", a: "Growth is 1,0000% today.", b: "Growth is 1,0000% today.", wantAllow: true},

		// Identifiers.
		{id: "ID-prefix-letter-changed", category: "identifiers", a: "Build v1,000 passed.", b: "Build v1000 passed.", wantAllow: false},
		{id: "ID-prefix-letter-ident", category: "identifiers", a: "Build v1,000 passed.", b: "Build v1,000 passed.", wantAllow: true},
		{id: "ID-suffix-letter-changed", category: "identifiers", a: "Node 1,000a ready.", b: "Node 1000a ready.", wantAllow: false},
		{id: "ID-suffix-letter-ident", category: "identifiers", a: "Node 1,000a ready.", b: "Node 1,000a ready.", wantAllow: true},
		{id: "ID-domain-changed", category: "identifiers", a: "Host 1,000.com ok.", b: "Host 1000.com ok.", wantAllow: false},
		{id: "ID-domain-ident", category: "identifiers", a: "Host 1,000.com ok.", b: "Host 1,000.com ok.", wantAllow: true},
		{id: "ID-hyphen-malformed-changed", category: "identifiers", a: "Check id-1,2 now.", b: "Check id-12 now.", wantAllow: false},
		{id: "ID-hyphen-malformed-ident", category: "identifiers", a: "Check id-1,2 now.", b: "Check id-1,2 now.", wantAllow: true},
		{id: "ID-hyphen-valid", category: "identifiers", a: "Check id-1,000 now.", b: "Check id-1000 now.", wantAllow: true},

		// Line breaks.
		{id: "LB-valid", category: "line_breaks", a: "Line one 1,000\nLine two 2,000", b: "Line one 1000\nLine two 2000", wantAllow: true},
		{id: "LB-malformed-changed", category: "line_breaks", a: "Line one 1,0000\nLine two 2,000", b: "Line one 10000\nLine two 2000", wantAllow: false},
		{id: "LB-comma-after-newline", category: "line_breaks", a: "1,000\n,000", b: "1000000", wantAllow: false},

		// Long inputs.
		{id: "LONG-paragraph-malformed", category: "long_inputs", a: longPrefix + "1,0000" + longSuffix, b: longPrefix + "10000" + longSuffix, wantAllow: false},
		{id: "LONG-paragraph-valid", category: "long_inputs", a: longPrefix + "1,000" + longSuffix, b: longPrefix + "1000" + longSuffix, wantAllow: true},
		{id: "LONG-chain-malformed-ident", category: "long_inputs", a: "Chain " + longMalformedA.String() + " done.", b: "Chain " + longMalformedA.String() + " done.", wantAllow: true},
		{id: "LONG-chain-malformed-changed", category: "long_inputs", a: "Chain " + longMalformedA.String() + " done.", b: "Chain " + longMalformedB.String() + " done.", wantAllow: false},
		{id: "LONG-double-comma-chain-ident", category: "long_inputs", a: "Chain " + longDoubleCommaA.String() + " done.", b: "Chain " + longDoubleCommaA.String() + " done.", wantAllow: true},
		{id: "LONG-double-comma-chain-changed", category: "long_inputs", a: "Chain " + longDoubleCommaA.String() + " done.", b: "Chain " + longDoubleCommaB.String() + " done.", wantAllow: false},
		{id: "LONG-many-valid-thousands", category: "long_inputs", a: longManyValidA.String(), b: longManyValidB.String(), wantAllow: true},
		{id: "LONG-many-tail-malformed", category: "long_inputs", a: longManyMalformedA.String(), b: longManyMalformedB.String(), wantAllow: false},
		{id: "LONG-15digit-valid-thousands", category: "long_inputs", a: "Total 1,234,567,890,123 done.", b: "Total 1234567890123 done.", wantAllow: true},
	}
}

func TestVMVerifyGroupingRehearsal_SpecMatrix(t *testing.T) {
	cases := groupingSpecCases()
	var totalDirs, passDirs, failDirs int
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			fwd := VerifyTranscript(tc.a, tc.b)
			rev := VerifyTranscript(tc.b, tc.a)
			fwdOK := (fwd == VerifyOK) == tc.wantAllow
			revOK := (rev == VerifyOK) == tc.wantAllow
			totalDirs += 2
			if fwdOK {
				passDirs++
			} else {
				failDirs++
			}
			if revOK {
				passDirs++
			} else {
				failDirs++
			}
			t.Logf("SPECROW id=%s cat=%s wantAllow=%v fwd=%q rev=%q fwdOK=%v revOK=%v",
				tc.id, tc.category, tc.wantAllow, fwd, rev, fwdOK, revOK)
			if !fwdOK {
				t.Errorf("%s fwd: VerifyTranscript(%q, %q) = %q, wantAllow=%v", tc.id, tc.a, tc.b, fwd, tc.wantAllow)
			}
			if !revOK {
				t.Errorf("%s rev: VerifyTranscript(%q, %q) = %q, wantAllow=%v", tc.id, tc.b, tc.a, rev, tc.wantAllow)
			}
		})
	}
	t.Logf("SPECSUMMARY cases=%d directed=%d pass=%d fail=%d", len(cases), totalDirs, passDirs, failDirs)
}

// TestDesign324_ExplicitAssertions converts every case from Designer's
// review324/check.go probe into explicit bidirectional pass/fail assertions.
func TestDesign324_ExplicitAssertions(t *testing.T) {
	cases := []struct {
		id        string
		x0, x1    string
		wantAllow bool
	}{
		{id: "D324-01-leading-dec-1_000", x0: ".1,000", x1: ".1000", wantAllow: false},
		{id: "D324-02-leading-dec-12_345", x0: ".12,345", x1: ".12345", wantAllow: false},
		{id: "D324-03-neg-leading-dec-1_000", x0: "-.1,000", x1: "-.1000", wantAllow: false},
		{id: "D324-04-leading-zero-01_2", x0: "01,2", x1: "1,2", wantAllow: false},
		{id: "D324-05-double-comma-1__2", x0: "1,,2", x1: "1 2", wantAllow: false},
		{id: "D324-06-double-comma-1__234", x0: "1,,234", x1: "1 234", wantAllow: false},
		{id: "D324-07-double-comma-1_000__567", x0: "1,000,,567", x1: "1,000 567", wantAllow: false},
		{id: "D324-08-partial-1_234_56", x0: "1,234,56", x1: "1234,56", wantAllow: false},
		{id: "D324-09-short-group-1_00", x0: "1,00", x1: "100", wantAllow: false},
		{id: "D324-10-leading-zero-0_150", x0: "0,150", x1: "0150", wantAllow: false},
		{id: "D324-11-valid-decimal-1_234_56", x0: "1,234.56", x1: "1234.56", wantAllow: true},
		{id: "D324-12-valid-trailing-period", x0: "1,000.", x1: "1000.", wantAllow: true},
		{id: "D324-13-valid-list", x0: "1,000, 2,000", x1: "1000, 2000", wantAllow: true},
		{id: "D324-14-comma-in-frac", x0: "1,000.5,678", x1: "1000.5678", wantAllow: false},
		{id: "D324-15-zero-dec-comma-frac", x0: "0.1,000", x1: "0.1000", wantAllow: false},
		{id: "D324-16-valid-1_000_00", x0: "1,000.00", x1: "1000.00", wantAllow: true},
	}

	var totalDirs, passDirs, failDirs int
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			a := "Value " + tc.x0 + " today."
			b := "Value " + tc.x1 + " today."
			fwd := VerifyTranscript(a, b)
			rev := VerifyTranscript(b, a)
			fwdOK := (fwd == VerifyOK) == tc.wantAllow
			revOK := (rev == VerifyOK) == tc.wantAllow
			totalDirs += 2
			if fwdOK {
				passDirs++
			} else {
				failDirs++
			}
			if revOK {
				passDirs++
			} else {
				failDirs++
			}
			t.Logf("DESIGN324ROW id=%s pair=[%s %s] wantAllow=%v fwd=%q rev=%q fwdOK=%v revOK=%v",
				tc.id, tc.x0, tc.x1, tc.wantAllow, fwd, rev, fwdOK, revOK)
			if !fwdOK {
				t.Errorf("%s fwd: VerifyTranscript(%q, %q) = %q, wantAllow=%v", tc.id, a, b, fwd, tc.wantAllow)
			}
			if !revOK {
				t.Errorf("%s rev: VerifyTranscript(%q, %q) = %q, wantAllow=%v", tc.id, b, a, rev, tc.wantAllow)
			}
		})
	}
	t.Logf("DESIGN324SUMMARY cases=%d directed=%d pass=%d fail=%d", len(cases), totalDirs, passDirs, failDirs)
}

// TestVMVerifyGroupingRehearsal_LinearScaling verifies once-per-span linear
// work on pathological comma/decimal inputs without quadratic rescans.
func TestVMVerifyGroupingRehearsal_LinearScaling(t *testing.T) {
	makeInputs := func(n int) map[string][2]string {
		trailingCommas := "1" + strings.Repeat(",", n)
		leadingCommas := strings.Repeat(",", n) + "1"
		doubleCommas := strings.Repeat("1,,", n) + "1"
		doubleCommasSpace := strings.Repeat("1 ", n) + "1"
		leadingDecChain := "." + strings.Repeat("12,", n) + "345"
		leadingDecPlain := "." + strings.Repeat("12", n) + "345"
		return map[string][2]string{
			"trailing_commas":   {"Value " + trailingCommas + " done.", "Value 1 done."},
			"leading_commas":    {"Value " + leadingCommas + " done.", "Value 1 done."},
			"double_comma_span": {"Value " + doubleCommas + " done.", "Value " + doubleCommasSpace + " done."},
			"leading_dec_span":  {"Value " + leadingDecChain + " done.", "Value " + leadingDecPlain + " done."},
		}
	}

	sizes := []int{2000, 8000, 20000}
	for _, n := range sizes {
		inputs := makeInputs(n)
		for name, pair := range inputs {
			start := time.Now()
			res := VerifyTranscript(pair[0], pair[1])
			dur := time.Since(start)
			wantOK := name == "trailing_commas" || name == "leading_commas"
			gotOK := res == VerifyOK
			if gotOK != wantOK {
				t.Fatalf("scaling %s n=%d: got=%q wantOK=%v", name, n, res, wantOK)
			}
			t.Logf("SCALINGROW kind=%s n=%d result=%q elapsed=%s", name, n, res, dur)
			if dur > 2*time.Second {
				t.Fatalf("scaling %s n=%d took %s (>2s, suspect non-linear scan)", name, n, dur)
			}
		}
	}
}
