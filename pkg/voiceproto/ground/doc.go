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

// Package ground implements pure, deterministic pre-send grounding for Voice
// Mode (ptone/scion#12555).
//
// It owns the per-turn input evidence model (EvidenceBucket and
// SealedEvidence), verdict and resolution types, and the conservative
// bidirectional matcher (Decide) that determines whether a proposed send is
// grounded in independent user-input evidence.
//
// Privacy invariant: transcript text lives only in memory for the lifetime of a
// turn, is never logged or embedded in Verdict/Reason values, and is redacted
// by String() methods on evidence types.
package ground
