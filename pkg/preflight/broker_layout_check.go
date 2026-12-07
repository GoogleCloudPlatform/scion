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

package preflight

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
)

const (
	// BrokerPrivateStatePermissionsCheckName is the check name for broker
	// private-state directory permission auditing (ptone/scion#11152).
	BrokerPrivateStatePermissionsCheckName = "broker.private_state_permissions"
	// BrokerRetiredMarkersCheckName is the check name for retired regular-file
	// .scion project markers and bare-root debris (ptone/scion#11151).
	BrokerRetiredMarkersCheckName = "broker.retired_markers"

	brokerLayoutCheckTimeout = 10 * time.Second
)

// scanBrokerLayout is the read-only layout scanner; a package variable so
// tests can inject synthetic reports or errors.ErrUnsupported.
var scanBrokerLayout = brokerlayout.Scan

// BrokerPrivateStatePermissionsCheck returns the broker.private_state_permissions
// preflight check. It runs read-only via brokerlayout.Scan and maps Repairable
// findings to warn and Unrepairable findings to block.
func BrokerPrivateStatePermissionsCheck() Check {
	return Check{
		Name:    BrokerPrivateStatePermissionsCheckName,
		Timeout: brokerLayoutCheckTimeout,
		Run:     runBrokerPrivateStatePermissionsCheck,
	}
}

// BrokerRetiredMarkersCheck returns the broker.retired_markers preflight check.
// It runs read-only via brokerlayout.Scan and maps Repairable markers to warn,
// Unrepairable markers to block, and Advisory bare_root_debris to info.
func BrokerRetiredMarkersCheck() Check {
	return Check{
		Name:    BrokerRetiredMarkersCheckName,
		Timeout: brokerLayoutCheckTimeout,
		Run:     runBrokerRetiredMarkersCheck,
	}
}

func runBrokerPrivateStatePermissionsCheck(_ context.Context, env Env) ([]Finding, error) {
	if env.GlobalDir == "" {
		return nil, nil
	}
	rep, err := scanBrokerLayout(env.GlobalDir)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil, nil
		}
		return nil, err
	}
	if rep == nil {
		return nil, nil
	}

	var repairableSubjects []string
	var unrepairableSubjects []string

	for _, f := range rep.Findings {
		if f.Kind != brokerlayout.KindPrivateStateMode {
			continue
		}
		subj := brokerSubjectPath(env.GlobalDir, f.Path)
		switch f.Disposition {
		case brokerlayout.Repairable:
			repairableSubjects = append(repairableSubjects, subj)
		case brokerlayout.Unrepairable:
			unrepairableSubjects = append(unrepairableSubjects, subj)
		}
	}

	var out []Finding
	if len(repairableSubjects) > 0 {
		repairableSubjects = uniqueSortedStrings(repairableSubjects)
		out = append(out, Finding{
			Code:        BrokerPrivateStatePermissionsCheckName + ".repairable",
			Severity:    SeverityWarn,
			Message:     fmt.Sprintf("%d private-state directory(ies) are group-writable by a user-private group; repaired on the first launch while experiment broker.layout_repair is on", len(repairableSubjects)),
			Remediation: "repaired automatically on the first agent launch while experiment broker.layout_repair is enabled; if disabled, run chmod g-w on the listed directories or enable broker.layout_repair",
			Subjects:    repairableSubjects,
		})
	}
	if len(unrepairableSubjects) > 0 {
		unrepairableSubjects = uniqueSortedStrings(unrepairableSubjects)
		out = append(out, Finding{
			Code:        BrokerPrivateStatePermissionsCheckName + ".unrepairable",
			Severity:    SeverityBlock,
			Message:     fmt.Sprintf("%d private-state directory(ies) have unsafe ownership, type, or permissions that cannot be auto-repaired", len(unrepairableSubjects)),
			Remediation: "run 'scion doctor' on this host to inspect the affected private-state directories and apply the reported ownership or permission fix",
			Subjects:    unrepairableSubjects,
		})
	}
	return out, nil
}

func runBrokerRetiredMarkersCheck(_ context.Context, env Env) ([]Finding, error) {
	if env.GlobalDir == "" {
		return nil, nil
	}
	rep, err := scanBrokerLayout(env.GlobalDir)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil, nil
		}
		return nil, err
	}
	if rep == nil {
		return nil, nil
	}

	var migratableSubjects []string
	var unrepairableSubjects []string
	var debrisSubjects []string

	for _, f := range rep.Findings {
		switch f.Kind {
		case brokerlayout.KindRetiredMarker:
			subj := f.Scope.Slug
			if subj == "" {
				subj = brokerSubjectPath(env.GlobalDir, f.Path)
			}
			switch f.Disposition {
			case brokerlayout.Repairable:
				migratableSubjects = append(migratableSubjects, subj)
			case brokerlayout.Unrepairable:
				unrepairableSubjects = append(unrepairableSubjects, subj)
			}
		case brokerlayout.KindBareRootDebris:
			if f.Disposition == brokerlayout.Advisory {
				debrisSubjects = append(debrisSubjects, brokerSubjectPath(env.GlobalDir, f.Path))
			}
		}
	}

	var out []Finding
	if len(migratableSubjects) > 0 {
		migratableSubjects = uniqueSortedStrings(migratableSubjects)
		out = append(out, Finding{
			Code:        BrokerRetiredMarkersCheckName + ".migratable",
			Severity:    SeverityWarn,
			Message:     fmt.Sprintf("%d project(s) use a retired .scion marker file; migrated on the first launch while experiment broker.layout_repair is on", len(migratableSubjects)),
			Remediation: "migrated automatically on the first agent launch while experiment broker.layout_repair is enabled; if disabled, enable broker.layout_repair or run 'scion doctor' for details",
			Subjects:    migratableSubjects,
		})
	}
	if len(unrepairableSubjects) > 0 {
		unrepairableSubjects = uniqueSortedStrings(unrepairableSubjects)
		out = append(out, Finding{
			Code:        BrokerRetiredMarkersCheckName + ".unrepairable",
			Severity:    SeverityBlock,
			Message:     fmt.Sprintf("%d project(s) have retired .scion markers that cannot be automatically migrated", len(unrepairableSubjects)),
			Remediation: "run 'scion doctor' on this host to inspect and reconcile the unrepairable retired project markers listed in subjects",
			Subjects:    unrepairableSubjects,
		})
	}
	if len(debrisSubjects) > 0 {
		debrisSubjects = uniqueSortedStrings(debrisSubjects)
		out = append(out, Finding{
			Code:        BrokerRetiredMarkersCheckName + ".bare_root_debris",
			Severity:    SeverityInfo,
			Message:     fmt.Sprintf("%d bare-root agent debris directory(ies) found under projects/*/agents; remove manually after confirming agents were re-created", len(debrisSubjects)),
			Remediation: "after confirming agents were re-created under project-configs, run 'scion doctor' on this host for the exact cleanup commands for the listed bare-root directories",
			Subjects:    debrisSubjects,
		})
	}
	return out, nil
}

// brokerSubjectPath converts a host path under globalDir into a root-relative
// slash path so preflight subjects never carry absolute host paths or file
// contents.
func brokerSubjectPath(globalDir, path string) string {
	if path == "" {
		return "."
	}
	cleanPath := filepath.Clean(path)
	if globalDir != "" {
		cleanGlobal := filepath.Clean(globalDir)
		if cleanPath == cleanGlobal {
			return "."
		}
		prefix := cleanGlobal + string(filepath.Separator)
		if strings.HasPrefix(cleanPath, prefix) {
			return filepath.ToSlash(strings.TrimPrefix(cleanPath, prefix))
		}
	}
	return filepath.Base(cleanPath)
}

func uniqueSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
