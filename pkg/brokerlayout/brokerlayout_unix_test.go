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

//go:build unix

package brokerlayout

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/GoogleCloudPlatform/scion/internal/writesonread"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
)

// writeUPGFixture creates temporary passwd/group files for the current euid/egid
// and installs them via SetUPGFilesForTest.
func writeUPGFixture(t *testing.T, proven bool) {
	t.Helper()
	euid := os.Geteuid()
	egid := os.Getegid()
	dir := t.TempDir()
	pPath := filepath.Join(dir, "passwd")
	gPath := filepath.Join(dir, "group")

	passwd := fmt.Sprintf("scion:x:%d:%d:Scion:/home/scion:/bin/bash\nroot:x:0:0:root:/root:/bin/bash\n", euid, egid)
	var group string
	if proven {
		group = fmt.Sprintf("scion:x:%d:\nroot:x:0:\n", egid)
	} else {
		group = fmt.Sprintf("shared:x:%d:scion,other\nroot:x:0:\n", egid)
	}
	if err := os.WriteFile(pPath, []byte(passwd), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gPath, []byte(group), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetUPGFilesForTest(pPath, gPath))
}

func TestUPGProof(t *testing.T) {
	tests := []struct {
		name   string
		euid   uint32
		gid    uint32
		passwd string
		group  string
		want   bool
	}{
		{
			name:   "proven empty members",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\nbob:x:1001:1001::/home/bob:/bin/sh\n",
			group:  "alice:x:1000:\nbob:x:1001:\n",
			want:   true,
		},
		{
			name:   "proven self member only",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\n",
			group:  "alice:x:1000:alice\n",
			want:   true,
		},
		{
			name:   "other member in group",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\n",
			group:  "alice:x:1000:alice,bob\n",
			want:   false,
		},
		{
			name:   "another user shares primary gid",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\nbob:x:1001:1000::/home/bob:/bin/sh\n",
			group:  "alice:x:1000:\n",
			want:   false,
		},
		{
			name:   "group name mismatch",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\n",
			group:  "staff:x:1000:\n",
			want:   false,
		},
		{
			name:   "gid absent from /etc/group (NSS-only)",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\n",
			group:  "root:x:0:\n",
			want:   false,
		},
		{
			name:   "malformed passwd line fails closed",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\nbadline\n",
			group:  "alice:x:1000:\n",
			want:   false,
		},
		{
			name:   "malformed group line fails closed",
			euid:   1000,
			gid:    1000,
			passwd: "alice:x:1000:1000::/home/alice:/bin/sh\n",
			group:  "alice:x:1000:\nbadline\n",
			want:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isProvenUPGFromReaders(tc.euid, tc.gid, strings.NewReader(tc.passwd), strings.NewReader(tc.group))
			if got != tc.want {
				t.Fatalf("isProvenUPGFromReaders = %v, want %v", got, tc.want)
			}
		})
	}

	// Missing files fail closed.
	restore := SetUPGFilesForTest("/nonexistent/passwd", "/nonexistent/group")
	defer restore()
	if isProvenUPG(uint32(os.Geteuid()), uint32(os.Getegid())) {
		t.Fatal("missing passwd/group files must fail closed (false)")
	}
}

func makeCleanGlobalDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	globalDir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return globalDir
}

func TestScanMarkers(t *testing.T) {
	writeUPGFixture(t, true)
	const projID = "12345678-1234-1234-1234-1234567890ab"

	setupProjectConfig := func(t *testing.T, globalDir, slug, id string) {
		t.Helper()
		m := config.ProjectMarker{ProjectID: id, ProjectSlug: slug}
		dir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name     string
		slug     string
		setup    func(t *testing.T, globalDir, projDir string)
		wantDisp Disposition
		wantCode string
	}{
		{
			name: "absent marker",
			slug: "absent",
			setup: func(t *testing.T, _, _ string) {
			},
			wantCode: "",
		},
		{
			name: "directory .scion",
			slug: "dir-scion",
			setup: func(t *testing.T, _, projDir string) {
				if err := os.Mkdir(filepath.Join(projDir, ".scion"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantCode: "",
		},
		{
			name: "marker symlink",
			slug: "sym-marker",
			setup: func(t *testing.T, _, projDir string) {
				if err := os.Symlink("/etc/hosts", filepath.Join(projDir, ".scion")); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerSymlink,
		},
		{
			name: "marker non-regular fifo",
			slug: "fifo-marker",
			setup: func(t *testing.T, _, projDir string) {
				if err := unix.Mkfifo(filepath.Join(projDir, ".scion"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerType,
		},
		{
			name: "marker unparseable yaml",
			slug: "bad-yaml",
			setup: func(t *testing.T, _, projDir string) {
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte("project-id: [unterminated\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerUnparseable,
		},
		{
			name: "marker oversize 64KiB+1",
			slug: "oversize",
			setup: func(t *testing.T, _, projDir string) {
				buf := bytes.Repeat([]byte("a"), 64*1024+1)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), buf, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerUnparseable,
		},
		{
			name: "marker hard-linked",
			slug: "hardlink",
			setup: func(t *testing.T, globalDir, projDir string) {
				setupProjectConfig(t, globalDir, "hardlink", projID)
				other := filepath.Join(t.TempDir(), "other")
				content := fmt.Sprintf("project-id: %s\nproject-slug: hardlink\n", projID)
				if err := os.WriteFile(other, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(other, filepath.Join(projDir, ".scion")); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerUnparseable,
		},
		{
			name: "marker invalid id",
			slug: "bad-id",
			setup: func(t *testing.T, _, projDir string) {
				content := "project-id: ../evil\nproject-slug: bad-id\n"
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerInvalidID,
		},
		{
			name: "marker slug mismatch",
			slug: "slug-a",
			setup: func(t *testing.T, _, projDir string) {
				content := fmt.Sprintf("project-id: %s\nproject-slug: slug-b\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerSlugMismatch,
		},
		{
			name: "marker noncanonical slug",
			slug: "Bad_Slug",
			setup: func(t *testing.T, _, projDir string) {
				content := fmt.Sprintf("project-id: %s\nproject-slug: Bad_Slug\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerNoncanonical,
		},
		{
			name: "marker orphan",
			slug: "orphan",
			setup: func(t *testing.T, _, projDir string) {
				content := fmt.Sprintf("project-id: %s\nproject-slug: orphan\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonMarkerOrphan,
		},
		{
			name: "record conflict",
			slug: "conflict",
			setup: func(t *testing.T, globalDir, projDir string) {
				setupProjectConfig(t, globalDir, "conflict", projID)
				content := fmt.Sprintf("project-id: %s\nproject-slug: conflict\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				bw := filepath.Join(globalDir, "broker-workspaces")
				if err := os.MkdirAll(bw, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bw, "conflict"), []byte("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Unrepairable,
			wantCode: ReasonRecordConflict,
		},
		{
			name: "marker redundant",
			slug: "redundant",
			setup: func(t *testing.T, globalDir, projDir string) {
				setupProjectConfig(t, globalDir, "redundant", projID)
				content := fmt.Sprintf("project-id: %s\nproject-slug: redundant\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				bw := filepath.Join(globalDir, "broker-workspaces")
				if err := os.MkdirAll(bw, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bw, "redundant"), []byte(projID+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Repairable,
			wantCode: ReasonMarkerRedundant,
		},
		{
			name: "marker migratable",
			slug: "migratable",
			setup: func(t *testing.T, globalDir, projDir string) {
				setupProjectConfig(t, globalDir, "migratable", projID)
				content := fmt.Sprintf("project-id: %s\nproject-name: Migratable\nproject-slug: migratable\n", projID)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Repairable,
			wantCode: ReasonMarkerMigratable,
		},
		{
			name: "marker legacy keys read-only",
			slug: "legacy-proj",
			setup: func(t *testing.T, globalDir, projDir string) {
				setupProjectConfig(t, globalDir, "legacy-proj", projID)
				content := fmt.Sprintf("%s: %s\n%s: Legacy\n%s: legacy-proj\n",
					projectkeys.LegacyMarkerProjectIDKey, projID,
					projectkeys.LegacyMarkerProjectNameKey,
					projectkeys.LegacyMarkerProjectSlugKey,
				)
				if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantDisp: Repairable,
			wantCode: ReasonMarkerMigratable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			globalDir := makeCleanGlobalDir(t)
			projDir := filepath.Join(globalDir, "projects", tc.slug)
			if err := os.MkdirAll(projDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, globalDir, projDir)

			rep, err := Scan(globalDir)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}

			var markerFindings []Finding
			for _, f := range rep.Findings {
				if f.Kind == KindRetiredMarker {
					markerFindings = append(markerFindings, f)
				}
			}
			if tc.wantCode == "" {
				if len(markerFindings) != 0 {
					t.Fatalf("expected no marker findings, got %+v", markerFindings)
				}
				return
			}
			if len(markerFindings) != 1 {
				t.Fatalf("expected 1 marker finding, got %+v", markerFindings)
			}
			f := markerFindings[0]
			if f.Disposition != tc.wantDisp || f.Reason != tc.wantCode || f.Scope != ScopeProject(tc.slug) {
				t.Fatalf("got (%s, %s, %s), want (%s, %s, %s)", f.Disposition, f.Reason, f.Scope, tc.wantDisp, tc.wantCode, ScopeProject(tc.slug))
			}

			// Verify legacy marker was NOT rewritten by Scan.
			if tc.slug == "legacy-proj" {
				raw, err := os.ReadFile(filepath.Join(projDir, ".scion"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(raw), projectkeys.LegacyMarkerProjectIDKey+":") {
					t.Fatalf("Scan mutated legacy marker file: %q", string(raw))
				}
			}
		})
	}
}

func TestScanPermissionsAndPruning(t *testing.T) {
	globalDir := makeCleanGlobalDir(t)

	// Create directories with umask 0002 to simulate 0775 broker state.
	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	// Phase 0 roots including all 5 additions.
	auditedDirs := []string{
		filepath.Join(globalDir, "launch-markers"),
		filepath.Join(globalDir, "cache", "agent-names"),
		filepath.Join(globalDir, "cache", "remote-templates"),
		filepath.Join(globalDir, "plugins", "broker"),
		filepath.Join(globalDir, "project-configs", "demo__12345678", "shared-dirs"),
		filepath.Join(globalDir, "project-configs", "demo__12345678", ".scion", "agents", "a1", "harness-inputs"),
		filepath.Join(globalDir, "agents", "g1", "harness-inputs"),
	}
	for _, d := range auditedDirs {
		if err := os.MkdirAll(d, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o775); err != nil {
			t.Fatal(err)
		}
	}

	// Setgid 2775 on launch-markers to verify setgid preservation on Apply.
	lmDir := filepath.Join(globalDir, "launch-markers")
	if err := os.Chmod(lmDir, os.ModeSetgid|0o775); err != nil {
		t.Fatal(err)
	}

	// World-writable directory (must be Unrepairable and untouched by Apply).
	wwDir := filepath.Join(globalDir, "harness-configs")
	if err := os.MkdirAll(wwDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wwDir, 0o777); err != nil {
		t.Fatal(err)
	}

	// Pruned subtrees (0777 inside home, workspace, worktrees, shared-dirs/*):
	// must NEVER be reported or modified.
	prunedDirs := []string{
		filepath.Join(globalDir, "project-configs", "demo__12345678", "shared-dirs", "myshare"),
		filepath.Join(globalDir, "project-configs", "demo__12345678", ".scion", "agents", "a1", "home"),
		filepath.Join(globalDir, "project-configs", "demo__12345678", ".scion", "agents", "a1", "workspace"),
		filepath.Join(globalDir, "projects", "demo", "workspace", "worktrees"),
		filepath.Join(globalDir, "agents", "g1", "home"),
	}
	for _, d := range prunedDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}

	// 1. With non-UPG group: all 0775 dirs are Unrepairable (group_writable_shared).
	writeUPGFixture(t, false)
	repShared, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan(non-UPG): %v", err)
	}
	if repShared.HasRepairable() {
		t.Fatalf("non-UPG scan should have no repairable findings, got %+v", repShared.Repairable())
	}
	if !repShared.HasUnrepairableHost() {
		t.Fatal("non-UPG scan should report host-wide unrepairable findings")
	}
	if !strings.HasPrefix(repShared.HealthSummary(), "degraded: ") {
		t.Fatalf("HealthSummary = %q, want degraded prefix", repShared.HealthSummary())
	}
	if strings.Contains(repShared.HealthSummary(), globalDir) {
		t.Fatalf("HealthSummary leaked host path: %q", repShared.HealthSummary())
	}

	// 2. With proven UPG: 0775 dirs are Repairable; 0777 is Unrepairable; pruned dirs absent.
	writeUPGFixture(t, true)
	repUPG, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan(UPG): %v", err)
	}
	foundByPath := make(map[string]Finding)
	for _, f := range repUPG.Findings {
		foundByPath[f.Path] = f
	}
	for _, d := range auditedDirs {
		f, ok := foundByPath[d]
		if !ok {
			t.Fatalf("audited dir %s missing from findings", d)
		}
		if f.Disposition != Repairable || f.Reason != ReasonGroupWritableUPG {
			t.Fatalf("dir %s = (%s, %s), want (repairable, group_writable_upg)", d, f.Disposition, f.Reason)
		}
	}
	if f, ok := foundByPath[wwDir]; !ok || f.Disposition != Unrepairable || f.Reason != ReasonWorldWritable {
		t.Fatalf("world-writable dir = %+v, want (unrepairable, world_writable)", f)
	}
	for _, d := range prunedDirs {
		if f, ok := foundByPath[d]; ok {
			t.Fatalf("pruned dir %s should NOT be audited, got %+v", d, f)
		}
	}

	// Apply tightens all UPG dirs (preserving setgid on launch-markers) and leaves 0777 untouched.
	res, err := Apply(globalDir, repUPG)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.DirsTightened < len(auditedDirs) {
		t.Fatalf("DirsTightened = %d, want >= %d", res.DirsTightened, len(auditedDirs))
	}
	lmInfo, err := os.Stat(lmDir)
	if err != nil {
		t.Fatal(err)
	}
	if lmInfo.Mode().Perm() != 0o755 || lmInfo.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("launch-markers mode after Apply = %v, want setgid + 0755", lmInfo.Mode())
	}
	wwInfo, err := os.Stat(wwDir)
	if err != nil {
		t.Fatal(err)
	}
	if wwInfo.Mode().Perm() != 0o777 {
		t.Fatalf("world-writable dir was modified: mode = %04o, want 0777", wwInfo.Mode().Perm())
	}

	// Verify durable 0600 mode-repair JSONL log was written with old/new modes.
	modeLogPath := filepath.Join(globalDir, ModeRepairLogName)
	modeLogInfo, err := os.Stat(modeLogPath)
	if err != nil {
		t.Fatalf("mode repair log missing: %v", err)
	}
	if modeLogInfo.Mode().Perm() != 0o600 {
		t.Fatalf("mode repair log perm = %04o, want 0600", modeLogInfo.Mode().Perm())
	}
	rawLog, err := os.ReadFile(modeLogPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) < len(auditedDirs) {
		t.Fatalf("mode repair log lines = %d, want >= %d", len(lines), len(auditedDirs))
	}
	sawLM := false
	for _, line := range lines {
		var rec ModeRepairRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
		if rec.Timestamp == "" || rec.Path == "" || rec.OldMode == "" || rec.NewMode == "" {
			t.Fatalf("incomplete ModeRepairRecord: %+v", rec)
		}
		if rec.Path == "launch-markers" && rec.OldMode == "2775" && rec.NewMode == "2755" {
			sawLM = true
		}
	}
	if !sawLM {
		t.Fatalf("mode repair log missing launch-markers 2775->2755 record:\n%s", string(rawLog))
	}
}

func TestApplyIdempotentZeroWrites(t *testing.T) {
	writeUPGFixture(t, true)
	globalDir := makeCleanGlobalDir(t)

	const projID = "12345678-1234-1234-1234-1234567890ab"
	const slug = "demo"
	m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug}

	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	projDir := filepath.Join(globalDir, "projects", slug)
	cfgDir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
	if err := os.MkdirAll(projDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(projDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfgDir, 0o775); err != nil {
		t.Fatal(err)
	}
	markerBytes := []byte(fmt.Sprintf("project-id: %s\nproject-name: Demo\nproject-slug: %s\n", projID, slug))
	if err := os.WriteFile(filepath.Join(projDir, ".scion"), markerBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// First pass: Scan + Apply repairs permissions and migrates marker.
	rep1, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan 1: %v", err)
	}
	res1, err := Apply(globalDir, rep1)
	if err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	if res1.DirsTightened == 0 || res1.MarkersMigrated != 1 {
		t.Fatalf("Apply 1 = %+v, want DirsTightened>0 and MarkersMigrated=1", res1)
	}

	// Verify record, backup, and marker removal.
	rec, err := os.ReadFile(filepath.Join(globalDir, "broker-workspaces", slug))
	if err != nil || string(rec) != projID {
		t.Fatalf("record = %q (%v), want %q", string(rec), err, projID)
	}
	bak, err := os.ReadFile(filepath.Join(cfgDir, retiredMarkerBackupName))
	if err != nil || !bytes.Equal(bak, markerBytes) {
		t.Fatalf("backup mismatch: %q (%v)", string(bak), err)
	}
	if _, err := os.Lstat(filepath.Join(projDir, ".scion")); !os.IsNotExist(err) {
		t.Fatalf("marker should be removed, got err=%v", err)
	}

	// Second pass: Scan + Apply must perform ZERO writes.
	var writes atomic.Int32
	restore := scionfs.SetBeforeStepHookForTest(func(op, _ string) {
		switch op {
		case "fchmod", "write_no_replace", "write_no_replace_link", "remove_regular", "remove", "write_atomic":
			writes.Add(1)
		}
	})
	defer restore()

	rep2, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan 2: %v", err)
	}
	if len(rep2.Findings) != 0 {
		t.Fatalf("Scan 2 expected 0 findings, got %+v", rep2.Findings)
	}
	res2, err := Apply(globalDir, rep2)
	if err != nil {
		t.Fatalf("Apply 2: %v", err)
	}
	if res2.DirsTightened != 0 || res2.MarkersMigrated != 0 || writes.Load() != 0 {
		t.Fatalf("second Apply was not a zero-write no-op: res=%+v writes=%d", res2, writes.Load())
	}
}

func TestApplyCrashWindowRecovery(t *testing.T) {
	writeUPGFixture(t, true)
	const projID = "12345678-1234-1234-1234-1234567890ab"
	const slug = "crashproj"
	m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug}
	markerBytes := []byte(fmt.Sprintf("project-id: %s\nproject-slug: %s\n", projID, slug))

	for _, withBackup := range []bool{false, true} {
		name := "after_record"
		if withBackup {
			name = "after_backup"
		}
		t.Run(name, func(t *testing.T) {
			globalDir := makeCleanGlobalDir(t)
			projDir := filepath.Join(globalDir, "projects", slug)
			cfgDir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
			bwDir := filepath.Join(globalDir, "broker-workspaces")
			for _, d := range []string{projDir, cfgDir, bwDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(projDir, ".scion"), markerBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bwDir, slug), []byte(projID), 0o644); err != nil {
				t.Fatal(err)
			}
			if withBackup {
				if err := os.WriteFile(filepath.Join(cfgDir, retiredMarkerBackupName), markerBytes, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			rep, err := Scan(globalDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Findings) != 1 || rep.Findings[0].Reason != ReasonMarkerRedundant {
				t.Fatalf("expected marker_redundant, got %+v", rep.Findings)
			}
			res, err := Apply(globalDir, rep)
			if err != nil {
				t.Fatal(err)
			}
			if res.MarkersMigrated != 1 {
				t.Fatalf("MarkersMigrated = %d, want 1", res.MarkersMigrated)
			}
			if _, err := os.Lstat(filepath.Join(projDir, ".scion")); !os.IsNotExist(err) {
				t.Fatalf("marker should be removed after recovery, err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(cfgDir, retiredMarkerBackupName)); err != nil {
				t.Fatalf("backup should exist after recovery: %v", err)
			}
		})
	}
}

func TestApplyRaces(t *testing.T) {
	writeUPGFixture(t, true)
	const projID = "12345678-1234-1234-1234-1234567890ab"

	t.Run("swap marker for symlink before unlink", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		slug := "race-sym"
		m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug}
		projDir := filepath.Join(globalDir, "projects", slug)
		cfgDir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
		for _, d := range []string{projDir, cfgDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		markerPath := filepath.Join(projDir, ".scion")
		if err := os.WriteFile(markerPath, []byte(fmt.Sprintf("project-id: %s\nproject-slug: %s\n", projID, slug)), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}

		restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
			if op == "remove_regular" && rel == ".scion" {
				_ = os.Remove(markerPath)
				_ = os.Symlink("/etc/hosts", markerPath)
			}
		})
		defer restore()

		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatal(err)
		}
		if res.MarkersMigrated != 0 || len(res.Unrepairable) != 1 || res.Unrepairable[0].Reason != ReasonMarkerChanged {
			t.Fatalf("expected marker_changed refusal, got %+v", res)
		}
		info, err := os.Lstat(markerPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("swapped symlink should remain untouched, info=%v err=%v", info, err)
		}
	})

	t.Run("concurrent record write with different id before linkat", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		slug := "race-rec"
		m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug}
		projDir := filepath.Join(globalDir, "projects", slug)
		cfgDir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
		for _, d := range []string{projDir, cfgDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		markerPath := filepath.Join(projDir, ".scion")
		if err := os.WriteFile(markerPath, []byte(fmt.Sprintf("project-id: %s\nproject-slug: %s\n", projID, slug)), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}

		recPath := filepath.Join(globalDir, "broker-workspaces", slug)
		restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
			if op == "write_no_replace_link" && rel == slug {
				_ = os.WriteFile(recPath, []byte("99999999-9999-9999-9999-999999999999"), 0o644)
			}
		})
		defer restore()

		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatal(err)
		}
		if res.MarkersMigrated != 0 || len(res.Unrepairable) != 1 || res.Unrepairable[0].Reason != ReasonRecordConflict {
			t.Fatalf("expected record_conflict, got %+v", res)
		}
		// Marker must be kept on conflict.
		if _, err := os.Lstat(markerPath); err != nil {
			t.Fatalf("marker should be kept on record_conflict: %v", err)
		}
	})

	t.Run("replace dir with symlink before fchmod", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		oldMask := syscall.Umask(0o002)
		defer syscall.Umask(oldMask)

		lmDir := filepath.Join(globalDir, "launch-markers")
		if err := os.MkdirAll(lmDir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lmDir, 0o775); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}

		targetDir := t.TempDir()
		if err := os.Chmod(targetDir, 0o775); err != nil {
			t.Fatal(err)
		}

		var swapped atomic.Bool
		restore := scionfs.SetBeforeStepHookForTest(func(op, rel string) {
			if op == "open_below" && strings.HasSuffix(rel, "launch-markers") && swapped.CompareAndSwap(false, true) {
				_ = os.Remove(lmDir)
				_ = os.Symlink(targetDir, lmDir)
			}
		})
		defer restore()

		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatal(err)
		}
		if res.DirsTightened != 0 || len(res.Unrepairable) != 1 || res.Unrepairable[0].Reason != ReasonChangedDuringRepair {
			t.Fatalf("expected changed_during_repair, got %+v", res)
		}
		info, err := os.Stat(targetDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o775 {
			t.Fatalf("symlink target dir was modified: mode = %04o, want 0775", info.Mode().Perm())
		}
	})
}

func TestApplyWritesOnReadNoOp(t *testing.T) {
	writesonread.IsolateForTest(t)
	writeUPGFixture(t, true)
	globalDir := makeCleanGlobalDir(t)

	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)
	lmDir := filepath.Join(globalDir, "launch-markers")
	if err := os.MkdirAll(lmDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lmDir, 0o775); err != nil {
		t.Fatal(err)
	}

	rep, err := Scan(globalDir)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.HasRepairable() {
		t.Fatal("expected repairable finding")
	}

	writesonread.Set()
	res, err := Apply(globalDir, rep)
	if err != nil {
		t.Fatal(err)
	}
	if res.DirsTightened != 0 || res.MarkersMigrated != 0 {
		t.Fatalf("expected no-op under writesonread, got %+v", res)
	}
	info, err := os.Stat(lmDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o775 {
		t.Fatalf("dir modified under writesonread: mode = %04o, want 0775", info.Mode().Perm())
	}
}

func TestScanScope(t *testing.T) {
	writeUPGFixture(t, true)
	globalDir := makeCleanGlobalDir(t)

	for _, slug := range []string{"proj-a", "proj-b"} {
		projDir := filepath.Join(globalDir, "projects", slug)
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/hosts", filepath.Join(projDir, ".scion")); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := ScanScope(globalDir, "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Scope != ScopeProject("proj-a") {
		t.Fatalf("ScanScope(proj-a) = %+v, want single finding for proj-a only", rep.Findings)
	}
}

func TestReportForLaunch_ScopeAgent(t *testing.T) {
	rep := &Report{
		Findings: []Finding{
			{Kind: KindPrivateStateMode, Disposition: Repairable, Reason: ReasonGroupWritableUPG, Scope: ScopeAgent("g1")},
			{Kind: KindPrivateStateMode, Disposition: Unrepairable, Reason: ReasonWorldWritable, Scope: ScopeAgent("g2")},
			{Kind: KindPrivateStateMode, Disposition: Repairable, Reason: ReasonGroupWritableUPG, Scope: ScopeProject("proj-a")},
		},
	}

	// Global launch for g1 sees only g1's finding.
	if got := rep.RepairableForLaunch("", "g1"); len(got) != 1 || got[0].Scope != ScopeAgent("g1") {
		t.Fatalf("RepairableForLaunch('', 'g1') = %+v, want [g1]", got)
	}
	if got := rep.UnrepairableForLaunch("", "g1"); len(got) != 0 {
		t.Fatalf("UnrepairableForLaunch('', 'g1') = %+v, want empty", got)
	}
	// Global launch for g2 sees g2's unrepairable finding.
	if got := rep.UnrepairableForLaunch("", "g2"); len(got) != 1 || got[0].Scope != ScopeAgent("g2") {
		t.Fatalf("UnrepairableForLaunch('', 'g2') = %+v, want [g2]", got)
	}
	// Global launch with empty agentName sees all ScopeAgent findings.
	if got := rep.RepairableForLaunch("", ""); len(got) != 1 || got[0].Scope != ScopeAgent("g1") {
		t.Fatalf("RepairableForLaunch('', '') = %+v, want [g1]", got)
	}
	// Named-project launch ignores ScopeAgent findings.
	if got := rep.RepairableForLaunch("proj-a", "g1"); len(got) != 1 || got[0].Scope != ScopeProject("proj-a") {
		t.Fatalf("RepairableForLaunch('proj-a', 'g1') = %+v, want [proj-a]", got)
	}
}

func TestScanUnopenableDirFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 directory permissions")
	}
	writeUPGFixture(t, true)
	globalDir := makeCleanGlobalDir(t)

	lmDir := filepath.Join(globalDir, "launch-markers")
	if err := os.MkdirAll(lmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lmDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lmDir, 0o755) })

	rep, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !rep.HasUnrepairableHost() {
		t.Fatalf("expected unrepairable host finding for 0000 launch-markers, got %+v", rep.Findings)
	}
	host := rep.UnrepairableHost()
	if len(host) != 1 || host[0].Reason != ReasonUnreadable || host[0].Path != lmDir {
		t.Fatalf("unexpected host findings: %+v", host)
	}
	if !strings.HasPrefix(rep.HealthSummary(), "degraded: ") || !strings.Contains(rep.HealthSummary(), ReasonUnreadable) {
		t.Fatalf("HealthSummary = %q, want degraded with %s", rep.HealthSummary(), ReasonUnreadable)
	}
}

func TestApplyPermissionsLockContentionAndConcurrency(t *testing.T) {
	writeUPGFixture(t, true)

	t.Run("external lock prevents permission mutation and mode log write", func(t *testing.T) {
		oldMask := syscall.Umask(0o002)
		defer syscall.Umask(oldMask)

		globalDir := makeCleanGlobalDir(t)
		lmDir := filepath.Join(globalDir, "launch-markers")
		if err := os.MkdirAll(lmDir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lmDir, 0o775); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.HasRepairable() {
			t.Fatal("expected repairable finding")
		}

		lk, err := filelock.Acquire(filepath.Join(globalDir, brokerLayoutLockName), 0o600, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer lk.Unlock()

		prevWait := brokerLayoutLockWait
		brokerLayoutLockWait = 100 * time.Millisecond
		defer func() { brokerLayoutLockWait = prevWait }()

		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if res.DirsTightened != 0 {
			t.Fatalf("DirsTightened = %d, want 0 while lock held", res.DirsTightened)
		}
		fi, err := os.Stat(lmDir)
		if err != nil || fi.Mode().Perm() != 0o775 {
			t.Fatalf("dir mode modified while lock held: %v (%v)", fi, err)
		}
		if _, err := os.Stat(filepath.Join(globalDir, ModeRepairLogName)); !os.IsNotExist(err) {
			t.Fatalf("mode log should not be written while lock held: %v", err)
		}
	})

	t.Run("concurrent Apply calls preserve all JSONL mode records", func(t *testing.T) {
		oldMask := syscall.Umask(0o002)
		defer syscall.Umask(oldMask)

		globalDir := makeCleanGlobalDir(t)
		lmDir := filepath.Join(globalDir, "launch-markers")
		cacheDir := filepath.Join(globalDir, "cache")
		for _, d := range []string{lmDir, cacheDir} {
			if err := os.MkdirAll(d, 0o775); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, 0o775); err != nil {
				t.Fatal(err)
			}
		}

		fullRep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		rep1 := &Report{}
		rep2 := &Report{}
		for _, f := range fullRep.Findings {
			switch f.Root {
			case "launch-markers":
				rep1.Findings = append(rep1.Findings, f)
			case "cache":
				rep2.Findings = append(rep2.Findings, f)
			}
		}
		if len(rep1.Findings) != 1 || len(rep2.Findings) != 1 {
			t.Fatalf("expected 1 finding each, got %d and %d", len(rep1.Findings), len(rep2.Findings))
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = Apply(globalDir, rep1)
		}()
		go func() {
			defer wg.Done()
			_, _ = Apply(globalDir, rep2)
		}()
		wg.Wait()

		raw, err := os.ReadFile(filepath.Join(globalDir, ModeRepairLogName))
		if err != nil {
			t.Fatalf("read mode log: %v", err)
		}
		seen := make(map[string]bool)
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var rec ModeRepairRecord
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("invalid JSONL %q: %v", line, err)
			}
			seen[rec.Path] = true
		}
		if !seen["launch-markers"] || !seen["cache"] {
			t.Fatalf("lost JSONL record under concurrent Apply: seen=%v raw=%s", seen, string(raw))
		}
	})
}

func TestMarkerReadOptionsRequiresCurrentUserOwnership(t *testing.T) {
	if !markerReadOptions.Policy.RequireOwnedByCurrentUser {
		t.Fatal("markerReadOptions.Policy.RequireOwnedByCurrentUser = false, want true")
	}
	if !markerReadOptions.Policy.RequireSingleLink {
		t.Fatal("markerReadOptions.Policy.RequireSingleLink = false, want true")
	}
}

func TestScanSkipsRepairableMarkerInUnrepairableProjectDir(t *testing.T) {
	writeUPGFixture(t, false) // group is NOT UPG -> 0775 is group_writable_shared (Unrepairable)

	for _, tc := range []struct {
		name       string
		dirMode    os.FileMode
		wantReason string
	}{
		{"world_writable", 0o777, ReasonWorldWritable},
		{"group_writable_shared", 0o775, ReasonGroupWritableShared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			globalDir := makeCleanGlobalDir(t)
			slug := "proj-untrusted"
			const projectID = "550e8400-e29b-41d4-a716-446655440000"
			projDir := filepath.Join(globalDir, config.ProjectsDir, slug)
			if err := os.MkdirAll(projDir, 0o755); err != nil {
				t.Fatal(err)
			}
			cfgDir := filepath.Join(globalDir, config.ProjectConfigsDir, slug+"__550e8400", config.DotScion)
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			markerBytes := []byte("project-id: " + projectID + "\nproject-slug: " + slug + "\nproject-name: " + slug + "\n")
			if err := os.WriteFile(filepath.Join(projDir, config.DotScion), markerBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(projDir, tc.dirMode); err != nil {
				t.Fatal(err)
			}

			rep, err := Scan(globalDir)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			var sawPermUnrepairable bool
			for _, f := range rep.Findings {
				if f.Kind == KindPrivateStateMode && f.Disposition == Unrepairable && f.Reason == tc.wantReason && f.Path == projDir {
					sawPermUnrepairable = true
				}
				if f.Kind == KindRetiredMarker && f.Disposition == Repairable {
					t.Fatalf("retired marker inside unrepairable %s dir must not be classified Repairable: %+v", tc.name, f)
				}
			}
			if !sawPermUnrepairable {
				t.Fatalf("expected Unrepairable %s finding on %s, got %+v", tc.wantReason, projDir, rep.Findings)
			}
		})
	}
}

func TestAuditRetiredMarker_NonENOENTLstatIsUnrepairable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0400 directory search restrictions")
	}
	writeUPGFixture(t, true)
	globalDir := makeCleanGlobalDir(t)

	slug := "proj-nox"
	projDir := filepath.Join(globalDir, config.ProjectsDir, slug)
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Openable (O_RDONLY) because read bit is set, but lacking execute (+x)
	// causes fstatat(".scion") inside projDir to fail with EACCES (non-ENOENT).
	if err := os.Chmod(projDir, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(projDir, 0o755) })

	rep, err := Scan(globalDir)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	found := false
	for _, f := range rep.Findings {
		if f.Kind == KindRetiredMarker && f.Disposition == Unrepairable && f.Reason == ReasonUnreadable && f.Scope == ScopeProject(slug) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected Unrepairable ReasonUnreadable retired-marker finding for EACCES lstat, got %+v", rep.Findings)
	}
}

func TestParseGroup_RejectsExtraColonFields(t *testing.T) {
	if _, ok := parseGroup(strings.NewReader("alice:x:1000:alice:extra\n")); ok {
		t.Fatal("parseGroup accepted 5-field line, want rejection (len(fields) != 4)")
	}
	if _, ok := parseGroup(strings.NewReader("alice:x:1000\n")); ok {
		t.Fatal("parseGroup accepted 3-field line, want rejection (len(fields) != 4)")
	}
	entries, ok := parseGroup(strings.NewReader("alice:x:1000:alice\n"))
	if !ok || len(entries) != 1 || entries[0].name != "alice" || entries[0].gid != 1000 {
		t.Fatalf("parseGroup valid 4-field line = (%+v, %v), want valid alice entry", entries, ok)
	}
}

func TestBareRootDebrisAdvisoryAndNeverDeleted(t *testing.T) {
	writeUPGFixture(t, true)
	const projID = "12345678-1234-1234-1234-1234567890ab"

	t.Run("reported per agent dir when workspace record exists and Apply never deletes it", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		slug := "proj-rec"
		projDir := filepath.Join(globalDir, "projects", slug)
		agentAlpha := filepath.Join(projDir, "agents", "alpha")
		agentBeta := filepath.Join(projDir, "agents", "beta")
		for _, d := range []string{agentAlpha, agentBeta, filepath.Join(globalDir, "broker-workspaces")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		sentinel := filepath.Join(agentAlpha, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("do not delete"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "broker-workspaces", slug), []byte(projID), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 2 {
			t.Fatalf("got %d findings (%+v), want 2", len(rep.Findings), rep.Findings)
		}
		for i, wantPath := range []string{agentAlpha, agentBeta} {
			f := rep.Findings[i]
			if f.Kind != KindBareRootDebris || f.Disposition != Advisory || f.Reason != ReasonBareRootDebris {
				t.Errorf("finding[%d] = %+v, want Advisory bare_root_debris", i, f)
			}
			if f.Path != wantPath {
				t.Errorf("finding[%d].Path = %q, want %q", i, f.Path, wantPath)
			}
			if f.Scope != ScopeProject(slug) {
				t.Errorf("finding[%d].Scope = %+v, want project:%s", i, f.Scope, slug)
			}
			wantRem := fmt.Sprintf("after confirming the agent was re-created, rm -rf -- %s", shellQuote(wantPath))
			if f.Remediation != wantRem {
				t.Errorf("finding[%d].Remediation = %q, want %q", i, f.Remediation, wantRem)
			}
		}

		// Apply must never delete or modify Advisory debris findings.
		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatal(err)
		}
		if res.DirsTightened != 0 || res.MarkersMigrated != 0 || len(res.Unrepairable) != 0 {
			t.Fatalf("unexpected Apply result for advisory-only report: %+v", res)
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("Apply deleted bare-root debris: %v", err)
		}
	})

	t.Run("reported alongside migratable marker and preserved after Apply migrates marker", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		slug := "proj-mig"
		projDir := filepath.Join(globalDir, "projects", slug)
		agentDir := filepath.Join(projDir, "agents", "stuck-agent")
		cfgDir := filepath.Join(globalDir, "project-configs", slug+"__12345678", ".scion")
		for _, d := range []string{agentDir, cfgDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		markerBody := fmt.Sprintf("project-id: %s\nproject-slug: %s\nproject-name: Proj Mig\n", projID, slug)
		if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(markerBody), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		var sawMarker, sawDebris bool
		for _, f := range rep.Findings {
			if f.Kind == KindRetiredMarker && f.Disposition == Repairable {
				sawMarker = true
			}
			if f.Kind == KindBareRootDebris && f.Disposition == Advisory && f.Path == agentDir {
				sawDebris = true
			}
		}
		if !sawMarker || !sawDebris {
			t.Fatalf("expected both repairable marker and advisory debris, got %+v", rep.Findings)
		}

		res, err := Apply(globalDir, rep)
		if err != nil {
			t.Fatal(err)
		}
		if res.MarkersMigrated != 1 {
			t.Fatalf("expected 1 marker migrated, got %+v", res)
		}
		// Debris must still exist after Apply.
		if _, err := os.Stat(agentDir); err != nil {
			t.Fatalf("Apply removed bare-root debris dir during marker migration: %v", err)
		}
	})

	t.Run("not reported when project has no external config dir resolution", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		agentDir := filepath.Join(globalDir, "projects", "bare-only", "agents", "a1")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 0 {
			t.Fatalf("expected no findings without record or migratable marker, got %+v", rep.Findings)
		}
	})

	t.Run("ignores symlinked agents dir and symlinked child entries", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		externalTarget := t.TempDir()
		if err := os.MkdirAll(filepath.Join(externalTarget, "outside-agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(globalDir, "broker-workspaces"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Case 1: projects/proj-sym-dir/agents is a symlink.
		projSymDir := filepath.Join(globalDir, "projects", "proj-sym-dir")
		if err := os.MkdirAll(projSymDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(externalTarget, filepath.Join(projSymDir, "agents")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "broker-workspaces", "proj-sym-dir"), []byte(projID), 0o644); err != nil {
			t.Fatal(err)
		}

		// Case 2: projects/proj-sym-child/agents contains a symlinked agent dir.
		projSymChild := filepath.Join(globalDir, "projects", "proj-sym-child", "agents")
		if err := os.MkdirAll(projSymChild, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(externalTarget, filepath.Join(projSymChild, "linked-agent")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(globalDir, "broker-workspaces", "proj-sym-child"), []byte(projID), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 0 {
			t.Fatalf("symlinks must not be followed or reported as bare_root_debris, got %+v", rep.Findings)
		}
	})

	t.Run("safely shell-quotes agent dir names with shell metacharacters", func(t *testing.T) {
		globalDir := makeCleanGlobalDir(t)
		slug := "proj-meta"
		evilName := "bad'$(touch pwn);name"
		debrisPath := filepath.Join(globalDir, "projects", slug, "agents", evilName)
		for _, d := range []string{debrisPath, filepath.Join(globalDir, "broker-workspaces")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(globalDir, "broker-workspaces", slug), []byte(projID), 0o644); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(globalDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 1 {
			t.Fatalf("got %d findings (%+v), want 1", len(rep.Findings), rep.Findings)
		}
		wantRem := fmt.Sprintf("after confirming the agent was re-created, rm -rf -- %s", shellQuote(debrisPath))
		if rep.Findings[0].Remediation != wantRem {
			t.Fatalf("Remediation = %q, want %q", rep.Findings[0].Remediation, wantRem)
		}
		if !strings.Contains(rep.Findings[0].Remediation, `'\''$(touch pwn);name'`) {
			t.Errorf("Remediation did not single-quote metacharacters safely: %q", rep.Findings[0].Remediation)
		}
	})
}
