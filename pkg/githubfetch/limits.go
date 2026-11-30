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

package githubfetch

import "github.com/GoogleCloudPlatform/scion/pkg/scmfetch"

// Policy selects how an unsupported or special entry (submodule, symlink) is
// handled during tree validation and tarball extraction.
type Policy = scmfetch.Policy

const (
	// PolicySkip skips the entry and records it in SkipCounts.
	PolicySkip = scmfetch.PolicySkip
	// PolicyReject fails the fetch with KindUnsupportedContent.
	PolicyReject = scmfetch.PolicyReject
)

const (
	// DefaultMaxNameBytes is the default maximum relative path length (in bytes)
	// for a single file or directory inside a fetched folder.
	DefaultMaxNameBytes = scmfetch.DefaultMaxNameBytes

	// DefaultRawMaxFiles is the default maximum number of files in a tree for
	// which FetchFolder uses the per-file raw download strategy.
	DefaultRawMaxFiles = scmfetch.DefaultRawMaxFiles

	// DefaultRawMaxBytes is the default maximum total file bytes in a tree for
	// which FetchFolder uses the per-file raw download strategy.
	DefaultRawMaxBytes = scmfetch.DefaultRawMaxBytes

	// DefaultRawConcurrency is the default maximum number of concurrent raw
	// file downloads in FetchFolder.
	DefaultRawConcurrency = scmfetch.DefaultRawConcurrency

	// DefaultFetchFileMaxBytes is the fallback per-file byte limit used by
	// Client.FetchFile when neither File.Size nor a caller limit is set.
	DefaultFetchFileMaxBytes = scmfetch.DefaultFetchFileMaxBytes
)

// Limits bounds one GitHub tree listing and folder materialization.
type Limits = scmfetch.Limits

// SkillLimits returns the limits for gh:// skill resolution and installation.
func SkillLimits() Limits { return scmfetch.SkillLimits() }

// ImportHostedLimits returns the limits for hosted Hub imports and reimports.
func ImportHostedLimits() Limits { return scmfetch.ImportHostedLimits() }

// ImportLocalLimits returns the limits for workstation Hub and CLI imports.
func ImportLocalLimits() Limits { return scmfetch.ImportLocalLimits() }
