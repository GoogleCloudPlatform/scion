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

package c19driver

import (
	"fmt"
	"runtime/debug"
	"strings"
)

// BuildCandidateSHA may be injected at link time for -buildvcs=false builds via:
//
//	-ldflags "-X github.com/GoogleCloudPlatform/scion/hack/conduit-c19/c19driver.BuildCandidateSHA=<git-sha>"
var BuildCandidateSHA string

// readBuildInfo is injectable for unit tests.
var readBuildInfo = debug.ReadBuildInfo

// Provenance embeds candidate commit and binary build metadata in the JSON
// report so every L6 artifact is self-attributing.
type Provenance struct {
	CandidateSHA        string `json:"candidate_sha,omitempty"`
	BuildRevision       string `json:"build_revision,omitempty"`
	BuildRevisionSource string `json:"build_revision_source,omitempty"` // "ldflags", "vcs", or "unavailable"
	BuildVCSRevision    string `json:"build_vcs_revision,omitempty"`
	BuildVCSTime        string `json:"build_vcs_time,omitempty"`
	BuildVCSModified    *bool  `json:"build_vcs_modified,omitempty"`
	GoVersion           string `json:"go_version,omitempty"`
	Mismatch            bool   `json:"mismatch,omitempty"`
	MismatchDetail      string `json:"mismatch_detail,omitempty"`
}

// ReadBinaryProvenance reads the binary's ldflags-injected BuildCandidateSHA
// and runtime/debug.ReadBuildInfo VCS settings. Builds compiled with
// -buildvcs=false and no ldflags report BuildRevisionSource="unavailable".
func ReadBinaryProvenance() Provenance {
	var p Provenance
	if bi, ok := readBuildInfo(); ok && bi != nil {
		p.GoVersion = bi.GoVersion
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				p.BuildVCSRevision = strings.TrimSpace(s.Value)
			case "vcs.time":
				p.BuildVCSTime = strings.TrimSpace(s.Value)
			case "vcs.modified":
				switch s.Value {
				case "true":
					v := true
					p.BuildVCSModified = &v
				case "false":
					v := false
					p.BuildVCSModified = &v
				}
			}
		}
	}
	if ld := strings.TrimSpace(BuildCandidateSHA); ld != "" {
		p.BuildRevision = ld
		p.BuildRevisionSource = "ldflags"
	} else if p.BuildVCSRevision != "" {
		p.BuildRevision = p.BuildVCSRevision
		p.BuildRevisionSource = "vcs"
	} else {
		p.BuildRevisionSource = "unavailable"
	}
	return p
}

// IsValidCandidateSHA reports whether s is a valid 7-to-40 character
// hexadecimal Git commit SHA.
func IsValidCandidateSHA(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// CandidateSHAsMatch reports whether two hexadecimal commit SHAs refer to the
// same commit (supporting full 40-char and abbreviated >=7-char prefixes).
func CandidateSHAsMatch(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if !IsValidCandidateSHA(a) || !IsValidCandidateSHA(b) {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// evaluateProvenance combines the CLI-supplied candidate SHA with binary build
// info and discloses any mismatch between them.
func evaluateProvenance(candidateSHA string, base Provenance) Provenance {
	p := base
	p.CandidateSHA = strings.TrimSpace(candidateSHA)
	p.Mismatch = false
	p.MismatchDetail = ""

	if p.BuildRevision != "" && p.BuildVCSRevision != "" && !CandidateSHAsMatch(p.BuildRevision, p.BuildVCSRevision) {
		p.Mismatch = true
		p.MismatchDetail = fmt.Sprintf("build_revision %q (source=%s) does not match vcs.revision %q", p.BuildRevision, p.BuildRevisionSource, p.BuildVCSRevision)
	}
	if p.CandidateSHA != "" && p.BuildRevision != "" && !CandidateSHAsMatch(p.CandidateSHA, p.BuildRevision) {
		p.Mismatch = true
		p.MismatchDetail = fmt.Sprintf("candidate_sha %q does not match binary build_revision %q (source=%s)", p.CandidateSHA, p.BuildRevision, p.BuildRevisionSource)
	}
	return p
}
