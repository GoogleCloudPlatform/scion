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

package provider

import "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"

// MaxBatchQuestionsCeiling is the shared upper bound on questions sent in a
// single batched provider request (A2.1 §8.2, §9.2; mirrors
// ruleengine.MaxBatchQuestionsCeiling without importing pkg/ruleengine).
const MaxBatchQuestionsCeiling = 32

// SingleSpecQuestionLimit returns the effective per-spec authoring/execution
// question limit: min(spec.MaxQuestionsPerSpec, caps.MaxQuestionsPerRequest)
// when caps.MaxQuestionsPerRequest > 0, else spec.MaxQuestionsPerSpec
// (A2.1 §8.4, O-10).
func SingleSpecQuestionLimit(caps Capabilities) int {
	if caps.MaxQuestionsPerRequest > 0 && caps.MaxQuestionsPerRequest < spec.MaxQuestionsPerSpec {
		return caps.MaxQuestionsPerRequest
	}
	return spec.MaxQuestionsPerSpec
}

// UnionQuestionLimit returns the effective batch-union question limit for a
// resolved configuration: min(MaxBatchQuestionsCeiling, caps.MaxQuestionsPerRequest,
// attestedMax). Never includes spec.MaxQuestionsPerSpec (A2.1 §8.4, §9.2, O-10).
// Returns 0 when attestedMax <= 0 or caps.MaxQuestionsPerRequest <= 0.
func UnionQuestionLimit(caps Capabilities, attestedMax int) int {
	if attestedMax <= 0 || caps.MaxQuestionsPerRequest <= 0 {
		return 0
	}
	return min(MaxBatchQuestionsCeiling, caps.MaxQuestionsPerRequest, attestedMax)
}

// CodecRequestQuestionCap returns the codec's per-request question cap,
// decoupled from spec.MaxQuestionsPerSpec and bounded by MaxBatchQuestionsCeiling:
// min(MaxBatchQuestionsCeiling, caps.MaxQuestionsPerRequest) when
// caps.MaxQuestionsPerRequest > 0, else MaxBatchQuestionsCeiling (A2.1 §9 item 7c).
func CodecRequestQuestionCap(caps Capabilities) int {
	if caps.MaxQuestionsPerRequest > 0 && caps.MaxQuestionsPerRequest < MaxBatchQuestionsCeiling {
		return caps.MaxQuestionsPerRequest
	}
	return MaxBatchQuestionsCeiling
}
