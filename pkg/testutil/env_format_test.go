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

package testutil

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

type spyTB struct {
	testing.TB
	errors []string
	fatals []string
}

func (s *spyTB) Helper() {}

func (s *spyTB) Errorf(format string, args ...any) {
	s.errors = append(s.errors, fmt.Sprintf(format, args...))
}

func (s *spyTB) Fatalf(format string, args ...any) {
	s.fatals = append(s.fatals, fmt.Sprintf(format, args...))
}

func TestEnvMapFormattingRedactsValues(t *testing.T) {
	const secretA = "SUPER_SECRET_VALUE_ALPHA_999"
	const secretB = "ANOTHER_SECRET_BETA_888"

	if got := FormatEnvMap(nil); got != "<nil>" {
		t.Errorf("FormatEnvMap(nil) = %q, want <nil>", got)
	}
	if got := FormatEnvMap(map[string]string{}); got != "map[]" {
		t.Errorf("FormatEnvMap(empty) = %q, want map[]", got)
	}

	m := map[string]string{"Z_KEY": secretA, "A_KEY": secretB}
	got := FormatEnvMap(m)
	want := "map[A_KEY=<redacted> Z_KEY=<redacted>]"
	if got != want {
		t.Errorf("FormatEnvMap = %q, want %q", got, want)
	}
	if strings.Contains(got, secretA) || strings.Contains(got, secretB) {
		t.Fatalf("FormatEnvMap leaked a value: %q", got)
	}

	if keys := EnvMapKeys(m); !slices.Equal(keys, []string{"A_KEY", "Z_KEY"}) {
		t.Errorf("EnvMapKeys = %v, want [A_KEY Z_KEY]", keys)
	}
	if keys := EnvMapKeys(nil); keys != nil {
		t.Errorf("EnvMapKeys(nil) = %v, want nil", keys)
	}
}

func TestDiffEnvMaps(t *testing.T) {
	const secretWant = "WANT_SECRET_VAL_123"
	const secretGot = "GOT_SECRET_VAL_456"

	if d := DiffEnvMaps(nil, nil); d != "" {
		t.Errorf("DiffEnvMaps(nil, nil) = %q, want empty", d)
	}
	if d := DiffEnvMaps(map[string]string{}, map[string]string{}); d != "" {
		t.Errorf("DiffEnvMaps(empty, empty) = %q, want empty", d)
	}
	if d := DiffEnvMaps(nil, map[string]string{}); d == "" {
		t.Errorf("DiffEnvMaps(nil, empty) should report mismatch")
	}
	if d := DiffEnvMaps(map[string]string{}, nil); d == "" {
		t.Errorf("DiffEnvMaps(empty, nil) should report mismatch")
	}

	want := map[string]string{"KEEP": "same", "MISS": secretWant, "CHG": secretWant}
	got := map[string]string{"KEEP": "same", "EXTRA": secretGot, "CHG": secretGot}
	d := DiffEnvMaps(want, got)
	for _, needle := range []string{"missing=[MISS]", "extra=[EXTRA]", "changed=[CHG]"} {
		if !strings.Contains(d, needle) {
			t.Errorf("DiffEnvMaps = %q, expected substring %q", d, needle)
		}
	}
	if strings.Contains(d, secretWant) || strings.Contains(d, secretGot) {
		t.Fatalf("DiffEnvMaps leaked a value: %q", d)
	}
}

func TestEnvSliceFormattingAndDiffRedactsValues(t *testing.T) {
	const secretA = "SLICE_SECRET_A_777"
	const secretB = "SLICE_SECRET_B_666"

	if got := FormatEnvSlice(nil); got != "<nil>" {
		t.Errorf("FormatEnvSlice(nil) = %q, want <nil>", got)
	}
	if got := FormatEnvSlice([]string{}); got != "[]" {
		t.Errorf("FormatEnvSlice(empty) = %q, want []", got)
	}

	s := []string{"KEY_B=" + secretB, "PASSTHROUGH_KEY", "KEY_A=" + secretA}
	got := FormatEnvSlice(s)
	want := "[KEY_B=<redacted> PASSTHROUGH_KEY KEY_A=<redacted>]"
	if got != want {
		t.Errorf("FormatEnvSlice = %q, want %q", got, want)
	}
	if strings.Contains(got, secretA) || strings.Contains(got, secretB) {
		t.Fatalf("FormatEnvSlice leaked a value: %q", got)
	}

	keys := EnvSliceKeys(s)
	if !slices.Equal(keys, []string{"KEY_A", "KEY_B", "PASSTHROUGH_KEY"}) {
		t.Errorf("EnvSliceKeys = %v, want [KEY_A KEY_B PASSTHROUGH_KEY]", keys)
	}

	d := DiffEnvSlices([]string{"A=" + secretA, "B=1"}, []string{"B=2", "C=" + secretB})
	for _, needle := range []string{"missing=[A]", "extra=[C]", "changed=[B]"} {
		if !strings.Contains(d, needle) {
			t.Errorf("DiffEnvSlices = %q, expected substring %q", d, needle)
		}
	}
	if strings.Contains(d, secretA) || strings.Contains(d, secretB) {
		t.Fatalf("DiffEnvSlices leaked a value: %q", d)
	}

	orderDiff := DiffEnvSlices([]string{"A=" + secretA, "B=" + secretB}, []string{"B=" + secretB, "A=" + secretA})
	if !strings.Contains(orderDiff, "order/duplicates differ") {
		t.Errorf("DiffEnvSlices order diff = %q, expected order/duplicates note", orderDiff)
	}
	if strings.Contains(orderDiff, secretA) || strings.Contains(orderDiff, secretB) {
		t.Fatalf("DiffEnvSlices order diff leaked a value: %q", orderDiff)
	}
}

func TestAssertEnvHelpersFailWithoutLeakingValues(t *testing.T) {
	const secretVal = "TOP_SECRET_NEVER_PRINT_ME_42"

	m := map[string]string{"TOKEN": secretVal, "OTHER": "plain"}
	s := []string{"TOKEN=" + secretVal, "OTHER=plain"}

	checkNoLeak := func(name string, msgs []string, wantSubstr string) {
		t.Helper()
		if len(msgs) != 1 {
			t.Fatalf("%s: got %d failures, want 1: %v", name, len(msgs), msgs)
		}
		if strings.Contains(msgs[0], secretVal) {
			t.Fatalf("%s: leaked secret value in failure message: %q", name, msgs[0])
		}
		if !strings.Contains(msgs[0], wantSubstr) {
			t.Errorf("%s: failure message %q missing expected %q", name, msgs[0], wantSubstr)
		}
	}

	// Passing cases
	passSpy := &spyTB{TB: t}
	AssertEnvMapEqual(passSpy, map[string]string{"TOKEN": secretVal, "OTHER": "plain"}, m)
	AssertEnvMapContainsKey(passSpy, m, "TOKEN")
	AssertEnvMapNotContainsKey(passSpy, m, "ABSENT")
	RequireEnvMapNotContainsKey(passSpy, m, "ABSENT")
	AssertEnvMapEmpty(passSpy, map[string]string{})
	AssertEnvMapNil(passSpy, nil)
	AssertEnvMapLen(passSpy, m, 2)
	AssertEnvSliceEqual(passSpy, []string{"TOKEN=" + secretVal, "OTHER=plain"}, s)
	AssertEnvSliceContains(passSpy, s, "TOKEN="+secretVal)
	AssertEnvSliceNotContains(passSpy, s, "ABSENT=x")
	AssertEnvSliceEmpty(passSpy, []string{})
	AssertEnvSliceNil(passSpy, nil)
	if len(passSpy.errors) != 0 || len(passSpy.fatals) != 0 {
		t.Fatalf("passing assertions recorded unexpected failures: errors=%v fatals=%v", passSpy.errors, passSpy.fatals)
	}

	// Failing cases
	spy := &spyTB{TB: t}
	AssertEnvMapEqual(spy, map[string]string{"TOKEN": "different"}, m, "custom context")
	checkNoLeak("AssertEnvMapEqual", spy.errors, "changed=[TOKEN]")

	spy = &spyTB{TB: t}
	AssertEnvMapContainsKey(spy, m, "MISSING_KEY")
	checkNoLeak("AssertEnvMapContainsKey", spy.errors, "MISSING_KEY")

	spy = &spyTB{TB: t}
	AssertEnvMapNotContainsKey(spy, m, "TOKEN")
	checkNoLeak("AssertEnvMapNotContainsKey", spy.errors, "TOKEN")

	spy = &spyTB{TB: t}
	RequireEnvMapNotContainsKey(spy, m, "TOKEN")
	checkNoLeak("RequireEnvMapNotContainsKey", spy.fatals, "TOKEN")

	spy = &spyTB{TB: t}
	AssertEnvMapEmpty(spy, m)
	checkNoLeak("AssertEnvMapEmpty", spy.errors, "TOKEN")

	spy = &spyTB{TB: t}
	AssertEnvMapNil(spy, m)
	checkNoLeak("AssertEnvMapNil", spy.errors, "TOKEN=<redacted>")

	spy = &spyTB{TB: t}
	AssertEnvMapLen(spy, m, 1)
	checkNoLeak("AssertEnvMapLen", spy.errors, "TOKEN")

	spy = &spyTB{TB: t}
	AssertEnvSliceEqual(spy, []string{"TOKEN=other"}, s)
	checkNoLeak("AssertEnvSliceEqual", spy.errors, "changed=[TOKEN]")

	spy = &spyTB{TB: t}
	AssertEnvSliceContains(spy, s, "TOKEN=other_val")
	checkNoLeak("AssertEnvSliceContains(diff value)", spy.errors, `has key "TOKEN" with a different value`)

	spy = &spyTB{TB: t}
	AssertEnvSliceContains(spy, s, "TOKEN")
	checkNoLeak("AssertEnvSliceContains(bare key vs KEY=VAL)", spy.errors, `missing exact bare entry "TOKEN"`)

	spy = &spyTB{TB: t}
	AssertEnvSliceContains(spy, s, "MISSING=val")
	checkNoLeak("AssertEnvSliceContains(missing)", spy.errors, `missing key "MISSING"`)

	spy = &spyTB{TB: t}
	AssertEnvSliceNotContains(spy, s, "TOKEN="+secretVal)
	checkNoLeak("AssertEnvSliceNotContains", spy.errors, `unexpectedly contains entry for key "TOKEN"`)

	spy = &spyTB{TB: t}
	AssertEnvSliceEmpty(spy, s)
	checkNoLeak("AssertEnvSliceEmpty", spy.errors, "TOKEN=<redacted>")

	spy = &spyTB{TB: t}
	AssertEnvSliceNil(spy, s)
	checkNoLeak("AssertEnvSliceNil", spy.errors, "TOKEN=<redacted>")
}

func TestEnvSliceEdgeCasesRedactValues(t *testing.T) {
	assertNoLeak := func(name, output string, secrets ...string) {
		t.Helper()
		for _, sec := range secrets {
			if strings.Contains(output, sec) {
				t.Fatalf("%s: leaked secret %q in output: %q", name, sec, output)
			}
		}
	}

	t.Run("malformed leading equals", func(t *testing.T) {
		const sec1 = "MALFORMED_SECRET_111"
		const sec2 = "MALFORMED_SECRET_222"

		formatted := FormatEnvSlice([]string{"=" + sec1})
		if formatted != "[=<redacted>]" {
			t.Errorf("FormatEnvSlice = %q, want [=<redacted>]", formatted)
		}
		assertNoLeak("FormatEnvSlice", formatted, sec1)

		keys := EnvSliceKeys([]string{"=" + sec1})
		if !slices.Equal(keys, []string{""}) {
			t.Errorf("EnvSliceKeys = %q, want [\"\"]", keys)
		}

		diff := DiffEnvSlices([]string{"=" + sec1}, []string{"=" + sec2})
		if !strings.Contains(diff, "changed=[]") {
			t.Errorf("DiffEnvSlices = %q, want changed=[]", diff)
		}
		assertNoLeak("DiffEnvSlices", diff, sec1, sec2)

		spy := &spyTB{TB: t}
		AssertEnvSliceContains(spy, []string{"=" + sec1}, "="+sec2)
		if len(spy.errors) != 1 {
			t.Fatalf("expected 1 failure, got %v", spy.errors)
		}
		assertNoLeak("AssertEnvSliceContains", spy.errors[0], sec1, sec2)
	})

	t.Run("value containing equals", func(t *testing.T) {
		const valWant = "a=b=c_SECRET_WANT"
		const valGot = "a=b=d_SECRET_GOT"

		formatted := FormatEnvSlice([]string{"KEY=" + valWant})
		if formatted != "[KEY=<redacted>]" {
			t.Errorf("FormatEnvSlice = %q, want [KEY=<redacted>]", formatted)
		}
		assertNoLeak("FormatEnvSlice", formatted, valWant, "a=b", "c_SECRET_WANT")

		keys := EnvSliceKeys([]string{"KEY=" + valWant})
		if !slices.Equal(keys, []string{"KEY"}) {
			t.Errorf("EnvSliceKeys = %v, want [KEY]", keys)
		}

		diff := DiffEnvSlices([]string{"KEY=" + valWant}, []string{"KEY=" + valGot})
		if !strings.Contains(diff, "changed=[KEY]") {
			t.Errorf("DiffEnvSlices = %q, want changed=[KEY]", diff)
		}
		assertNoLeak("DiffEnvSlices", diff, valWant, valGot, "a=b")
	})

	t.Run("empty value", func(t *testing.T) {
		const sec = "NON_EMPTY_SECRET_999"

		formatted := FormatEnvSlice([]string{"KEY="})
		if formatted != "[KEY=<redacted>]" {
			t.Errorf("FormatEnvSlice = %q, want [KEY=<redacted>]", formatted)
		}

		if diff := DiffEnvSlices([]string{"KEY="}, []string{"KEY="}); diff != "" {
			t.Errorf("DiffEnvSlices(same empty value) = %q, want empty", diff)
		}

		diffBare := DiffEnvSlices([]string{"KEY="}, []string{"KEY"})
		if !strings.Contains(diffBare, "changed=[KEY]") {
			t.Errorf("DiffEnvSlices(KEY= vs KEY) = %q, want changed=[KEY]", diffBare)
		}

		diffSecret := DiffEnvSlices([]string{"KEY="}, []string{"KEY=" + sec})
		if !strings.Contains(diffSecret, "changed=[KEY]") {
			t.Errorf("DiffEnvSlices(KEY= vs KEY=sec) = %q, want changed=[KEY]", diffSecret)
		}
		assertNoLeak("DiffEnvSlices", diffSecret, sec)
	})

	t.Run("duplicate keys with differing earlier values", func(t *testing.T) {
		const early1 = "EARLY_DUP_SECRET_1"
		const early2 = "EARLY_DUP_SECRET_2"
		const finalVal = "FINAL_DUP_SECRET"

		want := []string{"A=" + early1, "A=" + finalVal}
		got := []string{"A=" + early2, "A=" + finalVal}

		diff := DiffEnvSlices(want, got)
		if !strings.Contains(diff, "order/duplicates differ") {
			t.Errorf("DiffEnvSlices = %q, want order/duplicates differ", diff)
		}
		assertNoLeak("DiffEnvSlices", diff, early1, early2, finalVal)

		spy := &spyTB{TB: t}
		AssertEnvSliceEqual(spy, want, got)
		if len(spy.errors) != 1 {
			t.Fatalf("expected 1 failure, got %v", spy.errors)
		}
		assertNoLeak("AssertEnvSliceEqual", spy.errors[0], early1, early2, finalVal)
	})
}
