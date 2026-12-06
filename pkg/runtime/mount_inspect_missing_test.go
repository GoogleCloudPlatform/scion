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

package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
)

func TestVerifyRunningContainerBinds_MissingSourceTypedAndNoHostPath(t *testing.T) {
	_, _, outside := controlPathFixture(t)
	missing0 := filepath.Join(outside, "secret-host-dir-zero")
	missing2 := filepath.Join(outside, "secret-host-dir-two")

	ib := InspectedBinds{
		ReportedKnown: true,
		DaemonLocal:   func() (bool, error) { return true, nil },
		Reported: []BindMount{
			{Source: missing0, Destination: "/mnt/zero"},
			{Source: outside, Destination: "/mnt/one"},
			{Source: missing2, Destination: "/mnt/two"},
		},
	}

	err := VerifyRunningContainerBinds(ib)
	if err == nil {
		t.Fatal("expected MissingBindSourceError, got nil")
	}
	if !errors.Is(err, ErrMissingBindSource) {
		t.Fatalf("expected ErrMissingBindSource, got %v", err)
	}
	if !errors.Is(err, ErrMountsUnverifiable) {
		t.Fatalf("expected ErrMountsUnverifiable, got %v", err)
	}
	if errors.Is(err, brokercontrol.ErrControlPathMount) {
		t.Fatalf("missing source must not wrap ErrControlPathMount: %v", err)
	}
	var mbe *MissingBindSourceError
	if !errors.As(err, &mbe) {
		t.Fatalf("expected *MissingBindSourceError, got %T", err)
	}
	if mbe.VolumeIndex != 0 {
		t.Fatalf("VolumeIndex = %d, want 0", mbe.VolumeIndex)
	}
	if !reflect.DeepEqual(mbe.MissingIndices, []int{0, 2}) {
		t.Fatalf("MissingIndices = %v, want [0 2]", mbe.MissingIndices)
	}
	if strings.Contains(err.Error(), missing0) || strings.Contains(err.Error(), missing2) || strings.Contains(err.Error(), outside) {
		t.Fatalf("error text leaked host path: %q", err.Error())
	}
}

func TestVerifyRunningContainerBinds_ThreeTierPrecedence(t *testing.T) {
	_, global, outside := controlPathFixture(t)
	missing := filepath.Join(outside, "missing-dir")
	local := func() (bool, error) { return true, nil }

	t.Run("tier1_control_path_beats_tier3_missing", func(t *testing.T) {
		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: missing, Destination: "/mnt/missing"},
				{Source: global, Destination: "/mnt/control"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if !errors.Is(err, brokercontrol.ErrControlPathMount) {
			t.Fatalf("expected ErrControlPathMount to beat MissingBindSourceError, got %v", err)
		}
		if errors.Is(err, ErrMissingBindSource) {
			t.Fatalf("ErrControlPathMount must not wrap ErrMissingBindSource: %v", err)
		}
	})

	t.Run("tier1_dangling_symlink_beats_tier3_missing", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test is unix-only")
		}
		dangling := filepath.Join(outside, "dangling-link")
		if err := os.Symlink(filepath.Join(outside, "nonexistent-target"), dangling); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: missing, Destination: "/mnt/missing"},
				{Source: dangling, Destination: "/mnt/dangling"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if !errors.Is(err, brokercontrol.ErrControlPathMount) {
			t.Fatalf("expected dangling symlink ErrControlPathMount to beat MissingBindSourceError, got %v", err)
		}
	})

	t.Run("tier2_non_absolute_beats_tier3_missing", func(t *testing.T) {
		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: missing, Destination: "/mnt/missing"},
				{Source: "relative/path", Destination: "/mnt/rel"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if !errors.Is(err, ErrMountsUnverifiable) {
			t.Fatalf("expected ErrMountsUnverifiable, got %v", err)
		}
		if errors.Is(err, ErrMissingBindSource) {
			t.Fatalf("non-absolute bind must beat MissingBindSourceError, got %v", err)
		}
	})

	t.Run("tier1_beats_tier2_non_absolute", func(t *testing.T) {
		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: "relative/path", Destination: "/mnt/rel"},
				{Source: global, Destination: "/mnt/control"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if !errors.Is(err, brokercontrol.ErrControlPathMount) {
			t.Fatalf("expected ErrControlPathMount to beat non-absolute bind, got %v", err)
		}
	})

	t.Run("enotdir_beats_tier3_missing", func(t *testing.T) {
		regularFile := filepath.Join(outside, "regular-file-parent")
		if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		notDirChild := filepath.Join(regularFile, "secret-child")
		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: missing, Destination: "/mnt/missing"},
				{Source: notDirChild, Destination: "/mnt/notdir"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if err == nil {
			t.Fatal("expected error for ENOTDIR bind, got nil")
		}
		if errors.Is(err, ErrMissingBindSource) {
			t.Fatalf("ENOTDIR must beat MissingBindSourceError, got %v", err)
		}
		if !errors.Is(err, brokercontrol.ErrControlPathMount) && !errors.Is(err, ErrMountsUnverifiable) {
			t.Fatalf("expected ErrControlPathMount or ErrMountsUnverifiable, got %v", err)
		}
	})

	t.Run("tier1_eacces_beats_tier3_missing", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("EACCES chmod test requires non-root unix")
		}
		lockedDir := filepath.Join(outside, "locked-parent")
		child := filepath.Join(lockedDir, "secret-child")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatalf("chmod 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

		ib := InspectedBinds{
			ReportedKnown: true,
			DaemonLocal:   local,
			Reported: []BindMount{
				{Source: missing, Destination: "/mnt/missing"},
				{Source: child, Destination: "/mnt/locked"},
			},
		}
		err := VerifyRunningContainerBinds(ib)
		if err == nil {
			t.Fatal("expected error for EACCES bind, got nil")
		}
		if errors.Is(err, ErrMissingBindSource) {
			t.Fatalf("EACCES must beat MissingBindSourceError, got %v", err)
		}
		if !errors.Is(err, brokercontrol.ErrControlPathMount) && !errors.Is(err, ErrMountsUnverifiable) {
			t.Fatalf("expected ErrControlPathMount or ErrMountsUnverifiable, got %v", err)
		}
	})
}

func TestBindMountsDigest(t *testing.T) {
	a := []BindMount{{Source: "/a", Destination: "/dst/a"}, {Source: "/b", Destination: "/dst/b"}}
	b := []BindMount{{Source: "/a", Destination: "/dst/a"}, {Source: "/b", Destination: "/dst/b"}}
	c := []BindMount{{Source: "/b", Destination: "/dst/b"}, {Source: "/a", Destination: "/dst/a"}}
	if BindMountsDigest(a) != BindMountsDigest(b) {
		t.Fatal("identical bind slices must have identical digests")
	}
	if BindMountsDigest(a) == BindMountsDigest(c) {
		t.Fatal("reordered bind slices must have distinct digests")
	}
}
