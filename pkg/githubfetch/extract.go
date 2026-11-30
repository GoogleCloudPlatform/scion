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

import (
	"io"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// SkipCounts records non-fatal entries skipped during extraction.
type SkipCounts = scmfetch.SkipCounts

var (
	// ErrPAXMissing is wrapped in a KindUpstream Error when an archive has no
	// leading PAX global commit-ID header and RequireLeadingPAX is set.
	ErrPAXMissing = scmfetch.ErrPAXMissing

	// ErrPAXMismatch is wrapped in a KindUpstream Error when an archive's PAX
	// global commit-ID header does not match the expected commit SHA.
	ErrPAXMismatch = scmfetch.ErrPAXMismatch
)

// ExtractBudget tracks cumulative file and byte counts across one or more
// ExtractTarGz calls against Limits.MaxFiles and Limits.MaxTotal.
type ExtractBudget = scmfetch.ExtractBudget

// TarExtractOptions configures ExtractTarGz for callers that supply their own
// gzipped GitHub tarball stream (such as welcome staging).
type TarExtractOptions = scmfetch.TarExtractOptions

// ExtractResult reports the files, bytes, and skipped entries for one
// ExtractTarGz call.
type ExtractResult = scmfetch.ExtractResult

func extractTarGz(r io.Reader, repo, subPath, expectedSHA string, tree *Tree, dst *os.Root, l Limits) (int, int64, SkipCounts, error) {
	res, err := ExtractTarGz(r, dst, TarExtractOptions{
		Provider:    scm.GitHub,
		Repo:        repo,
		SubPath:     subPath,
		ExpectedSHA: expectedSHA,
		Tree:        tree,
		Limits:      l,
	})
	return res.Files, res.Bytes, res.Skipped, err
}

// ExtractTarGz streams a GitHub gzip tarball into dst (*os.Root) in a single
// pass, enforcing opts.Limits and archive safety rules.
func ExtractTarGz(r io.Reader, dst *os.Root, opts TarExtractOptions) (ExtractResult, error) {
	if opts.Provider == "" {
		opts.Provider = scm.GitHub
	}
	return scmfetch.ExtractTarGz(r, dst, opts)
}
