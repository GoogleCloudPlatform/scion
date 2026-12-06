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
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
)

const redactedEnvValue = "<redacted>"

// EnvMapKeys returns the sorted key names of an environment map without values.
func EnvMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// FormatEnvMap formats an environment map with sorted keys and redacted values
// so failure messages never leak environment values into test logs.
func FormatEnvMap(m map[string]string) string {
	if m == nil {
		return "<nil>"
	}
	if len(m) == 0 {
		return "map[]"
	}
	keys := EnvMapKeys(m)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + redactedEnvValue
	}
	return "map[" + strings.Join(parts, " ") + "]"
}

// DiffEnvMaps returns a key-only summary describing how got differs from want
// (missing keys, extra keys, changed keys, or nil vs empty map) without
// printing any values. Returns "" when want and got are identical.
func DiffEnvMaps(want, got map[string]string) string {
	if (want == nil) == (got == nil) && maps.Equal(want, got) {
		return ""
	}
	if len(want) == 0 && len(got) == 0 {
		if want == nil {
			return "want nil map, got empty non-nil map"
		}
		return "want empty non-nil map, got nil map"
	}

	var missing, extra, changed []string
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			missing = append(missing, k)
		} else if gv != wv {
			changed = append(changed, k)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	sort.Strings(changed)

	var parts []string
	if len(missing) > 0 {
		parts = append(parts, fmt.Sprintf("missing=%v", missing))
	}
	if len(extra) > 0 {
		parts = append(parts, fmt.Sprintf("extra=%v", extra))
	}
	if len(changed) > 0 {
		parts = append(parts, fmt.Sprintf("changed=%v", changed))
	}
	return strings.Join(parts, ", ")
}

// EnvSliceKeys returns the sorted, deduplicated key names from a slice of
// "KEY=VALUE" or "KEY" environment entries without values.
func EnvSliceKeys(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(env))
	keys := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, _ := strings.Cut(entry, "=")
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// FormatEnvSlice formats a slice of "KEY=VALUE" or "KEY" environment entries
// in order with values redacted so failure messages never leak environment values.
func FormatEnvSlice(env []string) string {
	if env == nil {
		return "<nil>"
	}
	if len(env) == 0 {
		return "[]"
	}
	parts := make([]string, len(env))
	for i, entry := range env {
		k, _, hasEq := strings.Cut(entry, "=")
		if hasEq {
			parts[i] = k + "=" + redactedEnvValue
		} else {
			parts[i] = k
		}
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// DiffEnvSlices returns a key-only summary describing how got differs from want
// without printing any values. Returns "" when want and got are identical.
func DiffEnvSlices(want, got []string) string {
	if (want == nil) == (got == nil) && slices.Equal(want, got) {
		return ""
	}
	if len(want) == 0 && len(got) == 0 {
		if want == nil {
			return "want nil slice, got empty non-nil slice"
		}
		return "want empty non-nil slice, got nil slice"
	}

	wantMap := envSliceToLastMap(want)
	gotMap := envSliceToLastMap(got)
	diff := DiffEnvMaps(wantMap, gotMap)
	if diff != "" {
		return diff
	}
	return fmt.Sprintf("order/duplicates differ (want keys=%s, got keys=%s)", FormatEnvSlice(want), FormatEnvSlice(got))
}

func envSliceToLastMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, hasEq := strings.Cut(entry, "=")
		if hasEq {
			m[k] = "=" + v
		} else {
			m[k] = ""
		}
	}
	return m
}

func formatExtraMsg(msgAndArgs []any) string {
	if len(msgAndArgs) == 0 {
		return ""
	}
	if format, ok := msgAndArgs[0].(string); ok {
		if len(msgAndArgs) == 1 {
			return ": " + format
		}
		return ": " + fmt.Sprintf(format, msgAndArgs[1:]...)
	}
	return ": " + fmt.Sprint(msgAndArgs...)
}

// AssertEnvMapEqual asserts that two environment maps are equal (including
// nil vs empty distinction) and reports only key-level differences on failure.
func AssertEnvMapEqual(t testing.TB, want, got map[string]string, msgAndArgs ...any) bool {
	t.Helper()
	if diff := DiffEnvMaps(want, got); diff != "" {
		t.Errorf("env map mismatch (%s)%s", diff, formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvMapContainsKey asserts that key is present in m without printing values.
func AssertEnvMapContainsKey(t testing.TB, m map[string]string, key string, msgAndArgs ...any) bool {
	t.Helper()
	if _, ok := m[key]; !ok {
		t.Errorf("env map missing key %q (present keys: %v)%s", key, EnvMapKeys(m), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvMapNotContainsKey asserts that key is absent from m without printing values.
func AssertEnvMapNotContainsKey(t testing.TB, m map[string]string, key string, msgAndArgs ...any) bool {
	t.Helper()
	if _, ok := m[key]; ok {
		t.Errorf("env map unexpectedly contains key %q (present keys: %v)%s", key, EnvMapKeys(m), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// RequireEnvMapNotContainsKey fails immediately if key is present in m without printing values.
func RequireEnvMapNotContainsKey(t testing.TB, m map[string]string, key string, msgAndArgs ...any) {
	t.Helper()
	if _, ok := m[key]; ok {
		t.Fatalf("env map unexpectedly contains key %q (present keys: %v)%s", key, EnvMapKeys(m), formatExtraMsg(msgAndArgs))
	}
}

// AssertEnvMapEmpty asserts that m has zero entries without printing values.
func AssertEnvMapEmpty(t testing.TB, m map[string]string, msgAndArgs ...any) bool {
	t.Helper()
	if len(m) != 0 {
		t.Errorf("expected empty env map, got keys %v%s", EnvMapKeys(m), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvMapNil asserts that m is nil without printing values.
func AssertEnvMapNil(t testing.TB, m map[string]string, msgAndArgs ...any) bool {
	t.Helper()
	if m != nil {
		t.Errorf("expected nil env map, got %s%s", FormatEnvMap(m), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvMapLen asserts that m has length wantLen without printing values.
func AssertEnvMapLen(t testing.TB, m map[string]string, wantLen int, msgAndArgs ...any) bool {
	t.Helper()
	if len(m) != wantLen {
		t.Errorf("expected env map len %d, got %d (keys: %v)%s", wantLen, len(m), EnvMapKeys(m), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvSliceEqual asserts that two environment slices are equal (including
// nil vs empty distinction) and reports only key-level differences on failure.
func AssertEnvSliceEqual(t testing.TB, want, got []string, msgAndArgs ...any) bool {
	t.Helper()
	if diff := DiffEnvSlices(want, got); diff != "" {
		t.Errorf("env slice mismatch (%s)%s", diff, formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvSliceContains asserts that entry ("KEY=VALUE" or "KEY") is present
// in env without printing any environment values on failure.
func AssertEnvSliceContains(t testing.TB, env []string, entry string, msgAndArgs ...any) bool {
	t.Helper()
	if slices.Contains(env, entry) {
		return true
	}
	wantKey, _, hasEq := strings.Cut(entry, "=")
	keyPresent := false
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if k == wantKey {
			keyPresent = true
			break
		}
	}
	if hasEq && keyPresent {
		t.Errorf("env slice has key %q with a different value (present keys: %v)%s", wantKey, EnvSliceKeys(env), formatExtraMsg(msgAndArgs))
	} else if !hasEq && keyPresent {
		t.Errorf("env slice missing exact bare entry %q (key is present with a value; present keys: %v)%s", wantKey, EnvSliceKeys(env), formatExtraMsg(msgAndArgs))
	} else {
		t.Errorf("env slice missing key %q (present keys: %v)%s", wantKey, EnvSliceKeys(env), formatExtraMsg(msgAndArgs))
	}
	return false
}

// AssertEnvSliceNotContains asserts that entry ("KEY=VALUE" or "KEY") is absent
// from env without printing any environment values on failure.
func AssertEnvSliceNotContains(t testing.TB, env []string, entry string, msgAndArgs ...any) bool {
	t.Helper()
	if !slices.Contains(env, entry) {
		return true
	}
	key, _, hasEq := strings.Cut(entry, "=")
	if hasEq {
		t.Errorf("env slice unexpectedly contains entry for key %q (present keys: %v)%s", key, EnvSliceKeys(env), formatExtraMsg(msgAndArgs))
	} else {
		t.Errorf("env slice unexpectedly contains key %q (present keys: %v)%s", key, EnvSliceKeys(env), formatExtraMsg(msgAndArgs))
	}
	return false
}

// AssertEnvSliceEmpty asserts that env has zero entries without printing values.
func AssertEnvSliceEmpty(t testing.TB, env []string, msgAndArgs ...any) bool {
	t.Helper()
	if len(env) != 0 {
		t.Errorf("expected empty env slice, got %s%s", FormatEnvSlice(env), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}

// AssertEnvSliceNil asserts that env is nil without printing values.
func AssertEnvSliceNil(t testing.TB, env []string, msgAndArgs ...any) bool {
	t.Helper()
	if env != nil {
		t.Errorf("expected nil env slice, got %s%s", FormatEnvSlice(env), formatExtraMsg(msgAndArgs))
		return false
	}
	return true
}
