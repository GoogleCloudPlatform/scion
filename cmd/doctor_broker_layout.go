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

package cmd

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

const (
	doctorBrokerPrivateStateCheckName   = "broker-private-state"
	doctorBrokerRetiredMarkersCheckName = "broker-retired-markers"

	doctorBrokerRepairableRemediation = "repaired automatically on the next launch while experiment broker.layout_repair is on; restart the Runtime Broker (the 'scion server' process or the broker's service unit) if needed"
)

// brokerLayoutChecks runs the read-only broker layout audit for this host and
// appends broker-private-state and broker-retired-markers to the Runtime
// section (D4, §5.4).
func (r *doctorReport) brokerLayoutChecks() {
	globalDir, err := config.GetGlobalDir()
	if err != nil || globalDir == "" {
		return
	}
	for _, c := range checkDoctorBrokerLayout(globalDir) {
		r.add(&r.Checks, c)
	}
}

// checkDoctorBrokerLayout audits globalDir read-only via brokerlayout.Scan and
// returns the broker-private-state and broker-retired-markers CheckResults
// mapped per §3 (Repairable -> warn, Unrepairable -> fail, Advisory -> warn).
// On non-Unix platforms where brokerlayout.Scan returns errors.ErrUnsupported,
// it returns nil.
func checkDoctorBrokerLayout(globalDir string) []scionruntime.CheckResult {
	rep, err := brokerlayout.Scan(globalDir)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil
		}
		msg := fmt.Sprintf("Could not scan broker layout under %s: %v", globalDir, err)
		return []scionruntime.CheckResult{
			{Name: doctorBrokerPrivateStateCheckName, Status: "fail", Message: msg},
			{Name: doctorBrokerRetiredMarkersCheckName, Status: "fail", Message: msg},
		}
	}
	return []scionruntime.CheckResult{
		doctorPrivateStateResult(globalDir, rep),
		doctorRetiredMarkersResult(globalDir, rep),
	}
}

func doctorPrivateStateResult(globalDir string, rep *brokerlayout.Report) scionruntime.CheckResult {
	var repairable, unrepairable []brokerlayout.Finding
	if rep != nil {
		for _, f := range rep.Findings {
			if f.Kind != brokerlayout.KindPrivateStateMode {
				continue
			}
			switch f.Disposition {
			case brokerlayout.Repairable:
				repairable = append(repairable, f)
			case brokerlayout.Unrepairable:
				unrepairable = append(unrepairable, f)
			}
		}
	}

	if len(unrepairable) > 0 {
		reasons := uniqueDoctorFindingReasons(unrepairable)
		msg := fmt.Sprintf("%d unrepairable private-state permission finding(s) under %s (%s)",
			len(unrepairable), globalDir, strings.Join(reasons, ", "))
		if len(repairable) > 0 {
			msg += fmt.Sprintf("; %d additional repairable finding(s)", len(repairable))
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerPrivateStateCheckName,
			Status:      "fail",
			Message:     msg,
			Remediation: joinUniqueDoctorRemediations(unrepairable),
		}
	}

	if len(repairable) > 0 {
		return scionruntime.CheckResult{
			Name:        doctorBrokerPrivateStateCheckName,
			Status:      "warn",
			Message:     fmt.Sprintf("%d group-writable private-state directory(ies) under %s (repairable on next launch while broker.layout_repair is on)", len(repairable), globalDir),
			Remediation: doctorBrokerRepairableRemediation,
		}
	}

	return scionruntime.CheckResult{
		Name:    doctorBrokerPrivateStateCheckName,
		Status:  "pass",
		Message: "Private-state directory permissions are valid",
	}
}

func doctorRetiredMarkersResult(globalDir string, rep *brokerlayout.Report) scionruntime.CheckResult {
	var migratable, unrepairable, debris []brokerlayout.Finding
	if rep != nil {
		for _, f := range rep.Findings {
			switch f.Kind {
			case brokerlayout.KindRetiredMarker:
				switch f.Disposition {
				case brokerlayout.Repairable:
					migratable = append(migratable, f)
				case brokerlayout.Unrepairable:
					unrepairable = append(unrepairable, f)
				}
			case brokerlayout.KindBareRootDebris:
				if f.Disposition == brokerlayout.Advisory {
					debris = append(debris, f)
				}
			}
		}
	}

	if len(unrepairable) > 0 {
		reasons := uniqueDoctorFindingReasons(unrepairable)
		msg := fmt.Sprintf("%d unrepairable retired .scion marker(s) under %s (%s)",
			len(unrepairable), globalDir, strings.Join(reasons, ", "))
		if len(migratable) > 0 {
			msg += fmt.Sprintf("; %d migratable", len(migratable))
		}
		if len(debris) > 0 {
			msg += fmt.Sprintf("; %d bare-root debris dir(s)", len(debris))
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerRetiredMarkersCheckName,
			Status:      "fail",
			Message:     msg,
			Remediation: joinUniqueDoctorRemediations(unrepairable),
		}
	}

	if len(migratable) > 0 || len(debris) > 0 {
		var msgParts []string
		var remParts []string
		if len(migratable) > 0 {
			msgParts = append(msgParts, fmt.Sprintf("%d migratable retired .scion marker(s) under %s", len(migratable), globalDir))
			remParts = append(remParts, doctorBrokerRepairableRemediation)
		}
		if len(debris) > 0 {
			msgParts = append(msgParts, fmt.Sprintf("%d bare-root agent debris directory(ies) under projects/*/agents", len(debris)))
			if r := joinUniqueDoctorRemediations(debris); r != "" {
				remParts = append(remParts, r)
			}
		}
		return scionruntime.CheckResult{
			Name:        doctorBrokerRetiredMarkersCheckName,
			Status:      "warn",
			Message:     strings.Join(msgParts, "; "),
			Remediation: strings.Join(remParts, "; "),
		}
	}

	return scionruntime.CheckResult{
		Name:    doctorBrokerRetiredMarkersCheckName,
		Status:  "pass",
		Message: "No retired project markers or bare-root debris found",
	}
}

func uniqueDoctorFindingReasons(findings []brokerlayout.Finding) []string {
	seen := make(map[string]struct{}, len(findings))
	var out []string
	for _, f := range findings {
		if f.Reason == "" {
			continue
		}
		if _, ok := seen[f.Reason]; ok {
			continue
		}
		seen[f.Reason] = struct{}{}
		out = append(out, f.Reason)
	}
	sort.Strings(out)
	return out
}

func joinUniqueDoctorRemediations(findings []brokerlayout.Finding) string {
	seen := make(map[string]struct{}, len(findings))
	var out []string
	for _, f := range findings {
		if f.Remediation == "" {
			continue
		}
		if _, ok := seen[f.Remediation]; ok {
			continue
		}
		seen[f.Remediation] = struct{}{}
		out = append(out, f.Remediation)
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}
