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

package cliupdate

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"golang.org/x/mod/semver"
)

const (
	// SkewThrottleWindow is the minimum interval between patch/minor skew
	// warnings persisted in check-cache.json.
	SkewThrottleWindow = 24 * time.Hour

	// HubHostingHintText is the one-time hint printed when a Hub advertises
	// X-Scion-CLI-Hosting: enabled and the user's update source is not hub.
	HubHostingHintText = "This Hub hosts matching CLI binaries. Run 'scion config set cli.update.source hub' to update from this Hub."
)

// SkewSeverity describes the version skew between CLI and Hub.
type SkewSeverity int

const (
	// SkewNone indicates matching versions or an uncomparable build (dev/unknown).
	SkewNone SkewSeverity = iota
	// SkewMinorOrPatch indicates a patch, minor, prerelease, or nightly mismatch.
	SkewMinorOrPatch
	// SkewMajor indicates a major semver mismatch (e.g. v1.x vs v2.x).
	SkewMajor
)

// ClassifySkew compares cliVersion and hubVersion and returns the skew
// severity. Development ("dev") and unknown ("", "unknown") builds return
// SkewNone.
func ClassifySkew(cliVersion, hubVersion string) SkewSeverity {
	cli := strings.TrimSpace(cliVersion)
	hub := strings.TrimSpace(hubVersion)
	if isUncomparableVersion(cli) || isUncomparableVersion(hub) {
		return SkewNone
	}
	if cli == hub {
		return SkewNone
	}

	cliSem := normalizeSemver(cli)
	hubSem := normalizeSemver(hub)
	if semver.IsValid(cliSem) && semver.IsValid(hubSem) {
		if semver.Major(cliSem) != semver.Major(hubSem) {
			return SkewMajor
		}
		if semver.Compare(cliSem, hubSem) != 0 {
			return SkewMinorOrPatch
		}
		return SkewNone
	}

	// Nightly or mixed release tags: treat differing tags as minor/patch skew.
	if update.IsReleaseTag(cli) || update.IsReleaseTag(hub) {
		return SkewMinorOrPatch
	}
	return SkewNone
}

func isUncomparableVersion(v string) bool {
	if v == "" {
		return true
	}
	low := strings.ToLower(v)
	return low == "dev" || low == "unknown" || low == "none"
}

func normalizeSemver(v string) string {
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "v") && len(v) > 0 && v[0] >= '0' && v[0] <= '9' {
		return "v" + v
	}
	return v
}

// SkewOptions configures HandleSkewHeaders.
type SkewOptions struct {
	CLIVersion       string
	HubVersionHeader string
	CLIHostingHeader string
	EffectiveSource  string
	UpdateDir        string
	Interactive      bool
	IsJSON           bool
	IsAgentMode      bool
	Now              time.Time
	Stderr           io.Writer
}

// HandleSkewHeaders inspects X-Scion-Hub-Version and X-Scion-CLI-Hosting
// response headers, updates check-cache.json, and emits sanitized warnings or
// the one-time Hub CLI hosting hint to opts.Stderr when appropriate.
// It never modifies settings.yaml or changes cli.update.source.
func HandleSkewHeaders(opts SkewOptions) {
	if opts.IsJSON || opts.IsAgentMode || !opts.Interactive || opts.Stderr == nil {
		return
	}

	hubVer := SanitizeVersionForDisplay(strings.TrimSpace(opts.HubVersionHeader))
	cliVer := SanitizeVersionForDisplay(strings.TrimSpace(opts.CLIVersion))
	hostingEnabled := strings.EqualFold(strings.TrimSpace(opts.CLIHostingHeader), "enabled")
	if hubVer == "" && !hostingEnabled {
		return
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	severity := ClassifySkew(cliVer, hubVer)
	wantHostingHint := hostingEnabled && opts.EffectiveSource != SourceHub

	var printMajor bool
	var printMinor bool
	var printHint bool

	if opts.UpdateDir != "" {
		_, err := UpdateCheckCache(opts.UpdateDir, func(c *CheckCache) {
			if hubVer != "" {
				c.HubVersion = hubVer
			}
			switch severity {
			case SkewMajor:
				printMajor = true
			case SkewMinorOrPatch:
				if c.LastSkewWarnAt.IsZero() || now.Sub(c.LastSkewWarnAt) >= SkewThrottleWindow {
					printMinor = true
					c.LastSkewWarnAt = now.UTC()
				}
			}
			if wantHostingHint && !c.HubHostingHintShown {
				printHint = true
				c.HubHostingHintShown = true
			}
		})
		if err != nil {
			// Best-effort fallback if cache dir is unwritable: still show major
			// skew warning so critical mismatches are never silenced.
			if severity == SkewMajor {
				printMajor = true
			}
		}
	} else {
		switch severity {
		case SkewMajor:
			printMajor = true
		case SkewMinorOrPatch:
			printMinor = true
		}
		if wantHostingHint {
			printHint = true
		}
	}

	if printMajor {
		_, _ = fmt.Fprintf(opts.Stderr, "WARNING: Major version mismatch between scion CLI (%s) and Hub (%s). Run 'scion update' to align versions.\n", cliVer, hubVer)
	} else if printMinor {
		_, _ = fmt.Fprintf(opts.Stderr, "Notice: scion CLI (%s) differs from Hub (%s). Run 'scion update' to stay in sync.\n", cliVer, hubVer)
	}
	if printHint {
		_, _ = fmt.Fprintln(opts.Stderr, HubHostingHintText)
	}
}
