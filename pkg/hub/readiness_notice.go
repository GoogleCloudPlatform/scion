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

package hub

import (
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// readyReasonHints maps generic (and known) readiness diagnostic reason codes
// to concise human-readable hints for delivery-failure notices (design §4.6,
// ptone/scion#11376). Unknown harness codes render as "[code]" with no hint.
var readyReasonHints = map[string]string{
	tmuxdeliver.ReadyReasonNoSession:           "tmux session not found",
	tmuxdeliver.ReadyReasonSessionUnknownStart: "tmux session start time unreadable",
	tmuxdeliver.ReadyReasonMarkerMissing:       "harness ready marker missing",
	tmuxdeliver.ReadyReasonSettling:            "harness still settling at deadline",
	tmuxdeliver.ReadyReasonPaneCaptureFailed:   "failed to capture harness pane",
	tmuxdeliver.ReadyReasonPaneUnmatched:       "harness pane did not match ready prompt",
	tmuxdeliver.ReadyReasonPanePatternInvalid:  "invalid readiness pane pattern",
	"composer_extra_lines":                     "composer has leftover blank lines",
	"feedback_survey_prompt":                   "interactive feedback survey prompt blocking composer",
}

// formatNotReadyReason renders the reason portion of a not_ready failure
// notice (design §4.6, ptone/scion#11376). base is the stored
// DispatchFailureReason (e.g. "agent did not become ready").
func formatNotReadyReason(base string, outcome *store.DeliveryOutcome, recipientSlug string) string {
	return formatNotReadyReasonParts(base, outcome, recipientSlug, "", false)
}

// formatNotReadyReasonParts assembles the not_ready failure reason with
// optional untrusted pane detail and enforces maxFailureReasonBytes by
// dropping the inspect hint first, then the detail (design §4.6).
func formatNotReadyReasonParts(base string, outcome *store.DeliveryOutcome, recipientSlug, detail string, includeDetail bool) string {
	core := strings.TrimSpace(base)
	if core == "" {
		core = store.MessageHoldFailReasonReadyTimeout
	}

	code := ""
	if outcome != nil && outcome.ReadyReason != "" {
		code, _ = sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{Reason: outcome.ReadyReason})
	}
	if code != "" {
		if hint, ok := readyReasonHints[code]; ok {
			core = fmt.Sprintf("%s — %s [%s]", core, hint, code)
		} else {
			core = fmt.Sprintf("%s — [%s]", core, code)
		}
	}

	var inspectPart string
	if slug := strings.TrimSpace(recipientSlug); slug != "" {
		inspectPart = fmt.Sprintf("Inspect with `scion look %s`.", slug)
	}

	var detailPart string
	if includeDetail && code == tmuxdeliver.ReadyReasonPaneUnmatched && detail != "" {
		_, cleanDetail := sanitizeReadyDiag(&tmuxdeliver.ReadyDiag{Detail: detail})
		if cleanDetail != "" {
			detailPart = fmt.Sprintf("Last pane lines (untrusted, from recipient): %q", cleanDetail)
		}
	}

	if full := joinNotReadyReason(core, inspectPart, detailPart); len(full) <= maxFailureReasonBytes {
		return full
	}
	// Cap exceeded: drop the inspect hint first.
	if withoutInspect := joinNotReadyReason(core, "", detailPart); len(withoutInspect) <= maxFailureReasonBytes {
		return withoutInspect
	}
	// Still over cap: drop the detail next.
	return core
}

func joinNotReadyReason(core, inspectPart, detailPart string) string {
	extras := make([]string, 0, 2)
	if inspectPart != "" {
		extras = append(extras, inspectPart)
	}
	if detailPart != "" {
		extras = append(extras, detailPart)
	}
	if len(extras) == 0 {
		return core
	}
	if !strings.HasSuffix(core, ".") {
		core += "."
	}
	return core + " " + strings.Join(extras, " ")
}
