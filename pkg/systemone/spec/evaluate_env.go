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

package spec

const (
	// EvaluateConsumerName is the ruleengine consumer name for standalone
	// System One evaluation (ptone/scion#10138, design §4.1).
	EvaluateConsumerName = "system_one_evaluate"
	// EvaluateEnvironmentName is the content environment name for standalone
	// System One evaluation (design §4.2).
	EvaluateEnvironmentName = "evaluate"
	// EvaluateEnvironmentVersion is the schema version of the standalone
	// evaluation content environment.
	EvaluateEnvironmentVersion = 1
	// EvaluateFieldText is the untrusted text input field (32 KiB max).
	EvaluateFieldText = "input.text"
	// EvaluateFieldJSON is the untrusted JSON input field (32 KiB max).
	EvaluateFieldJSON = "input.json"
	// EvaluateFieldMaxBytes is the per-field ceiling (32 KiB) for evaluate v1.
	EvaluateFieldMaxBytes = 32 * 1024
	// EvaluateMaxTotalBytes is the aggregate ceiling (64 KiB) for evaluate v1.
	EvaluateMaxTotalBytes = 64 * 1024
)

// EvaluateContentEnv returns the standalone System One evaluation v1
// ContentEnvironment (design §4.2, draft 3):
//   - input.text (text, 32 KiB, untrusted)
//   - input.json (json, 32 KiB, untrusted)
//   - max_total_bytes: 64 KiB
//   - no choice sets (caller-chosen labels travel in spec.Question.Options)
//   - no trusted fields and no rulefacts root names.
func EvaluateContentEnv() ContentEnvironment {
	return ContentEnvironment{
		Name:    EvaluateEnvironmentName,
		Version: EvaluateEnvironmentVersion,
		Fields: []FieldDecl{
			{
				Name:     EvaluateFieldText,
				Kind:     FieldKindText,
				MaxBytes: EvaluateFieldMaxBytes,
				Trust:    TrustUntrusted,
			},
			{
				Name:     EvaluateFieldJSON,
				Kind:     FieldKindJSON,
				MaxBytes: EvaluateFieldMaxBytes,
				Trust:    TrustUntrusted,
			},
		},
		MaxTotalBytes: EvaluateMaxTotalBytes,
	}
}
