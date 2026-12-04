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

package pricing

import (
	"errors"
	"strings"
	"testing"
)

func FuzzParseConfigDocument(f *testing.F) {
	seeds := []string{
		`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`,
		`{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","provider":"anthropic","effective_from":"2026-12-01T00:00:00Z","input_per_1m":"2.5","output_per_1m":"12"}],"aliases":[{"alias":"corp-s","model_key":"claude-sonnet-4-6"}]}`,
		`{"format":"scion.pricing-config","version":1,"source":[[[[[[[[[[[[[[[[[[]]]]]]]]]]]]]]]]]]}` + "",
		`{"format":"scion.pricing-config","version":1,"source":{"a":1,"a":2,"a":3}}`,
		`{"format":"scion.pricing-config","version":1,"overrides":[{"model_key":"claude-sonnet-4-6","input_per_1m":1e3}]}`,
		"\xef\xbb\xbf{\"format\":\"scion.pricing-config\",\"version\":1}",
		`{}`,
		`[]`,
		`null`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		doc, err := ParseConfigDocument(data)
		if err != nil {
			var valErr *ConfigValidationError
			if errors.As(err, &valErr) {
				if len(valErr.Problems) > MaxConfigProblems+1 {
					t.Fatalf("problem list exceeded cap: got %d > %d", len(valErr.Problems), MaxConfigProblems+1)
				}
				for _, p := range valErr.Problems {
					if strings.Contains(p.Message, "Go struct") {
						t.Fatalf("problem leaked Go type info: %+v", p)
					}
				}
			}
			return
		}
		if doc == nil {
			t.Fatal("nil doc with nil error")
		}
		if len(doc.Overrides) > MaxConfigOverrides {
			t.Fatalf("overrides exceeded cap: %d", len(doc.Overrides))
		}
		if len(doc.Aliases) > MaxConfigAliases {
			t.Fatalf("aliases exceeded cap: %d", len(doc.Aliases))
		}
		_, valErr := ValidateConfigDocumentDefault(doc)
		if valErr != nil {
			var cve *ConfigValidationError
			if errors.As(valErr, &cve) && len(cve.Problems) > MaxConfigProblems+1 {
				t.Fatalf("validation problem list exceeded cap: got %d > %d", len(cve.Problems), MaxConfigProblems+1)
			}
		}
	})
}
