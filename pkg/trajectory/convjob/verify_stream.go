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

package convjob

import "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"

// StreamVerifyOptions configures VerifyConverterStream.
type StreamVerifyOptions = stream.VerifyOptions

// StreamVerifyResult reports the exact acceptance metrics produced by running
// converter output lines through the convert job's real stream parser and ATIF
// trajectory builder.
type StreamVerifyResult = stream.VerifyResult

// VerifyConverterStream runs encoded converter JSONL lines through the convert
// job's real per-line acceptance path (pkg/trajectory/convjob/stream).
func VerifyConverterStream(lines [][]byte, opts StreamVerifyOptions) (StreamVerifyResult, error) {
	return stream.VerifyConverterStream(lines, opts)
}
