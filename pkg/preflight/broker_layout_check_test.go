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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
)

func TestBrokerLayoutChecks_MappingAndPrefixes(t *testing.T) {
	origScan := scanBrokerLayout
	t.Cleanup(func() { scanBrokerLayout = origScan })

	globalDir := filepath.Join(string(filepath.Separator), "var", "lib", "scion")
	scanBrokerLayout = func(got string) (*brokerlayout.Report, error) {
		if got != globalDir {
			t.Errorf("scanBrokerLayout(%q), want %q", got, globalDir)
		}
		return &brokerlayout.Report{
			Findings: []brokerlayout.Finding{
				{
					Kind:        brokerlayout.KindPrivateStateMode,
					Disposition: brokerlayout.Repairable,
					Reason:      brokerlayout.ReasonGroupWritableUPG,
					Path:        filepath.Join(globalDir, "launch-markers"),
					Root:        "launch-markers",
					Scope:       brokerlayout.ScopeHost,
					Remediation: "chmod g-w '/var/lib/scion/launch-markers'",
				},
				{
					Kind:        brokerlayout.KindPrivateStateMode,
					Disposition: brokerlayout.Unrepairable,
					Reason:      brokerlayout.ReasonWorldWritable,
					Path:        filepath.Join(globalDir, "project-configs", "alpha__12345678", ".scion"),
					Root:        "project-configs",
					Scope:       brokerlayout.ScopeProject("alpha"),
					Remediation: "inspect '/var/lib/scion/project-configs/alpha__12345678/.scion' then chmod o-w",
				},
				{
					Kind:        brokerlayout.KindRetiredMarker,
					Disposition: brokerlayout.Repairable,
					Reason:      brokerlayout.ReasonMarkerMigratable,
					Path:        filepath.Join(globalDir, "projects", "mig-proj", ".scion"),
					Root:        "projects",
					Scope:       brokerlayout.ScopeProject("mig-proj"),
				},
				{
					Kind:        brokerlayout.KindRetiredMarker,
					Disposition: brokerlayout.Unrepairable,
					Reason:      brokerlayout.ReasonRecordConflict,
					Path:        filepath.Join(globalDir, "projects", "bad-proj", ".scion"),
					Root:        "projects",
					Scope:       brokerlayout.ScopeProject("bad-proj"),
					Remediation: "reconcile workspace record for bad-proj",
				},
				{
					Kind:        brokerlayout.KindBareRootDebris,
					Disposition: brokerlayout.Advisory,
					Reason:      brokerlayout.ReasonBareRootDebris,
					Path:        filepath.Join(globalDir, "projects", "mig-proj", "agents", "agent-1"),
					Root:        "projects",
					Scope:       brokerlayout.ScopeProject("mig-proj"),
					Remediation: "after confirming the agent was re-created, rm -rf '/var/lib/scion/projects/mig-proj/agents/agent-1'",
				},
			},
		}, nil
	}

	reg := NewRegistry()
	reg.Register(BrokerPrivateStatePermissionsCheck())
	reg.Register(BrokerRetiredMarkersCheck())

	rep := reg.RunAll(context.Background(), Env{GlobalDir: globalDir})
	if rep.Blocking != 2 {
		t.Fatalf("blocking = %d, want 2 (findings: %+v)", rep.Blocking, rep.Findings)
	}
	if rep.Warnings != 2 {
		t.Fatalf("warnings = %d, want 2 (findings: %+v)", rep.Warnings, rep.Findings)
	}
	if len(rep.Findings) != 5 {
		t.Fatalf("len(findings) = %d, want 5 (%+v)", len(rep.Findings), rep.Findings)
	}

	byCode := make(map[string]Finding, len(rep.Findings))
	for _, f := range rep.Findings {
		if !strings.HasPrefix(f.Code, f.Check+".") {
			t.Errorf("finding code %q does not have check prefix %q.", f.Code, f.Check)
		}
		byCode[f.Code] = f
	}

	checkCase := func(code string, wantSev Severity, wantSubj string) {
		t.Helper()
		f, ok := byCode[code]
		if !ok {
			t.Fatalf("missing finding %q (got %+v)", code, rep.Findings)
		}
		if f.Severity != wantSev {
			t.Errorf("%s severity = %q, want %q", code, f.Severity, wantSev)
		}
		if len(f.Subjects) != 1 || f.Subjects[0] != wantSubj {
			t.Errorf("%s subjects = %v, want [%q]", code, f.Subjects, wantSubj)
		}
	}

	checkCase(BrokerPrivateStatePermissionsCheckName+".repairable", SeverityWarn, "launch-markers")
	checkCase(BrokerPrivateStatePermissionsCheckName+".unrepairable", SeverityBlock, "project-configs/alpha__12345678/.scion")
	checkCase(BrokerRetiredMarkersCheckName+".migratable", SeverityWarn, "mig-proj")
	checkCase(BrokerRetiredMarkersCheckName+".unrepairable", SeverityBlock, "bad-proj")
	checkCase(BrokerRetiredMarkersCheckName+".bare_root_debris", SeverityInfo, "projects/mig-proj/agents/agent-1")

	if !strings.Contains(byCode[BrokerPrivateStatePermissionsCheckName+".repairable"].Message, "broker.layout_repair") {
		t.Errorf("repairable perm message should mention broker.layout_repair: %q", byCode[BrokerPrivateStatePermissionsCheckName+".repairable"].Message)
	}
	if !strings.Contains(byCode[BrokerRetiredMarkersCheckName+".migratable"].Message, "broker.layout_repair") {
		t.Errorf("migratable marker message should mention broker.layout_repair: %q", byCode[BrokerRetiredMarkersCheckName+".migratable"].Message)
	}
}

func TestBrokerLayoutChecks_UnsupportedPlatformIsNoOp(t *testing.T) {
	origScan := scanBrokerLayout
	t.Cleanup(func() { scanBrokerLayout = origScan })
	scanBrokerLayout = func(string) (*brokerlayout.Report, error) {
		return nil, fmt.Errorf("broker layout: %w on this platform", errors.ErrUnsupported)
	}

	reg := NewRegistry()
	reg.Register(BrokerPrivateStatePermissionsCheck())
	reg.Register(BrokerRetiredMarkersCheck())

	rep := reg.RunAll(context.Background(), Env{GlobalDir: "/tmp/scion"})
	if rep.Blocking != 0 || rep.Warnings != 0 || len(rep.Findings) != 0 {
		t.Fatalf("expected clean skip on ErrUnsupported, got %+v", rep)
	}
}

func TestBrokerLayoutChecks_SubjectsCappedAtMaxSubjects(t *testing.T) {
	origScan := scanBrokerLayout
	t.Cleanup(func() { scanBrokerLayout = origScan })

	globalDir := filepath.Join(string(filepath.Separator), "tmp", "scion")
	var findings []brokerlayout.Finding
	for i := 0; i < MaxSubjects+5; i++ {
		slug := fmt.Sprintf("proj-%02d", i)
		findings = append(findings, brokerlayout.Finding{
			Kind:        brokerlayout.KindRetiredMarker,
			Disposition: brokerlayout.Unrepairable,
			Reason:      brokerlayout.ReasonMarkerOrphan,
			Path:        filepath.Join(globalDir, "projects", slug, ".scion"),
			Scope:       brokerlayout.ScopeProject(slug),
			Remediation: "remove orphan marker",
		})
	}
	scanBrokerLayout = func(string) (*brokerlayout.Report, error) {
		return &brokerlayout.Report{Findings: findings}, nil
	}

	reg := NewRegistry()
	reg.Register(BrokerRetiredMarkersCheck())
	rep := reg.RunAll(context.Background(), Env{GlobalDir: globalDir})
	if len(rep.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if len(f.Subjects) != MaxSubjects {
		t.Errorf("len(Subjects) = %d, want %d", len(f.Subjects), MaxSubjects)
	}
	if f.SubjectCount != MaxSubjects+5 {
		t.Errorf("SubjectCount = %d, want %d", f.SubjectCount, MaxSubjects+5)
	}
}

func TestBrokerLayoutChecks_NoFileContentsOrUncappedRemediations(t *testing.T) {
	origScan := scanBrokerLayout
	t.Cleanup(func() { scanBrokerLayout = origScan })

	globalDir := filepath.Join(string(filepath.Separator), "srv", "secret-host-path", ".scion")
	secrets := []string{
		"SECRET_MARKER_VALUE",
		"SECRET_SLUG_VALUE",
		"SECRET_REC_ID",
		"SECRET_MARKER_ID",
		"secret-host-path",
	}

	var findings []brokerlayout.Finding
	// Synthetic unrepairable marker findings carrying raw file contents in Remediation.
	findings = append(findings,
		brokerlayout.Finding{
			Kind:        brokerlayout.KindRetiredMarker,
			Disposition: brokerlayout.Unrepairable,
			Reason:      brokerlayout.ReasonMarkerInvalidID,
			Path:        filepath.Join(globalDir, "projects", "p-invalid", ".scion"),
			Scope:       brokerlayout.ScopeProject("p-invalid"),
			Remediation: `inspect marker '/srv/secret-host-path/.scion/projects/p-invalid/.scion': invalid project-id "SECRET_MARKER_VALUE"`,
		},
		brokerlayout.Finding{
			Kind:        brokerlayout.KindRetiredMarker,
			Disposition: brokerlayout.Unrepairable,
			Reason:      brokerlayout.ReasonMarkerSlugMismatch,
			Path:        filepath.Join(globalDir, "projects", "p-mismatch", ".scion"),
			Scope:       brokerlayout.ScopeProject("p-mismatch"),
			Remediation: `inspect marker '/srv/secret-host-path/.scion/projects/p-mismatch/.scion': project-slug "SECRET_SLUG_VALUE" does not match directory name "p-mismatch"`,
		},
		brokerlayout.Finding{
			Kind:        brokerlayout.KindRetiredMarker,
			Disposition: brokerlayout.Unrepairable,
			Reason:      brokerlayout.ReasonRecordConflict,
			Path:        filepath.Join(globalDir, "projects", "p-conflict", ".scion"),
			Scope:       brokerlayout.ScopeProject("p-conflict"),
			Remediation: `workspace record '/srv/secret-host-path/.scion/broker-workspaces/p-conflict' ("SECRET_REC_ID") disagrees with marker '/srv/secret-host-path/.scion/projects/p-conflict/.scion' ("SECRET_MARKER_ID")`,
		},
	)
	// MaxSubjects + 5 distinct unrepairable permissions and bare-root debris findings.
	for i := 0; i < MaxSubjects+5; i++ {
		findings = append(findings,
			brokerlayout.Finding{
				Kind:        brokerlayout.KindPrivateStateMode,
				Disposition: brokerlayout.Unrepairable,
				Reason:      brokerlayout.ReasonWorldWritable,
				Path:        filepath.Join(globalDir, "project-configs", fmt.Sprintf("proj-%02d__12345678", i), ".scion"),
				Scope:       brokerlayout.ScopeProject(fmt.Sprintf("proj-%02d", i)),
				Remediation: fmt.Sprintf("inspect '%s/project-configs/proj-%02d__12345678/.scion', then chmod o-w", globalDir, i),
			},
			brokerlayout.Finding{
				Kind:        brokerlayout.KindBareRootDebris,
				Disposition: brokerlayout.Advisory,
				Reason:      brokerlayout.ReasonBareRootDebris,
				Path:        filepath.Join(globalDir, "projects", fmt.Sprintf("proj-%02d", i), "agents", fmt.Sprintf("agent-%02d", i)),
				Scope:       brokerlayout.ScopeProject(fmt.Sprintf("proj-%02d", i)),
				Remediation: fmt.Sprintf("after confirming the agent was re-created, rm -rf -- '%s/projects/proj-%02d/agents/agent-%02d'", globalDir, i, i),
			},
		)
	}

	scanBrokerLayout = func(string) (*brokerlayout.Report, error) {
		return &brokerlayout.Report{Findings: findings}, nil
	}

	reg := NewRegistry()
	reg.Register(BrokerPrivateStatePermissionsCheck())
	reg.Register(BrokerRetiredMarkersCheck())
	rep := reg.RunAll(context.Background(), Env{GlobalDir: globalDir})

	if len(rep.Findings) != 3 {
		t.Fatalf("expected 3 findings, got %d (%+v)", len(rep.Findings), rep.Findings)
	}
	for _, f := range rep.Findings {
		if len(f.Remediation) > 256 {
			t.Errorf("%s remediation is unexpectedly large (%d bytes): %q", f.Code, len(f.Remediation), f.Remediation)
		}
		for _, secret := range secrets {
			if strings.Contains(f.Message, secret) {
				t.Errorf("%s Message leaked %q: %q", f.Code, secret, f.Message)
			}
			if strings.Contains(f.Remediation, secret) {
				t.Errorf("%s Remediation leaked %q: %q", f.Code, secret, f.Remediation)
			}
			for _, subj := range f.Subjects {
				if strings.Contains(subj, secret) {
					t.Errorf("%s Subject leaked %q: %q", f.Code, secret, subj)
				}
			}
		}
	}
}
