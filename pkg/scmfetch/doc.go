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

// Package scmfetch defines the provider-neutral SCM fetching interface
// (Fetcher), dispatch Registry, and shared security-critical primitives
// (Limits, typed Error/Kind, Credential, Cooldown, Doer, os.Root tarball
// extraction, and cache keys).
//
// It is a leaf package that imports only pkg/scm, pkg/artifacts/remotefetch,
// pkg/util/*, and the Go standard library.
package scmfetch
