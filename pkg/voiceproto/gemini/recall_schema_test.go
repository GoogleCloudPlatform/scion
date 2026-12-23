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

package gemini

import "testing"

// A schema decoded from JSON holds arrays as []any, so type names nested in an
// array (anyOf, oneOf) must be converted too.
func TestGeminiSchema_ConvertsTypesInsideArrays(t *testing.T) {
	in := map[string]any{"type": "object", "anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "integer"}}}
	got := geminiSchema(in)
	arr, ok := got["anyOf"].([]any)
	if !ok || len(arr) != 2 {
		t.Fatalf("anyOf = %#v", got["anyOf"])
	}
	if arr[0].(map[string]any)["type"] != "STRING" || arr[1].(map[string]any)["type"] != "INTEGER" {
		t.Fatalf("nested types not converted: %#v", arr)
	}
}
