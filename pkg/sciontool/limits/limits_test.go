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

package limits

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFakeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestDetectFrom_CgroupV2(t *testing.T) {
	t.Run("CPU and memory limits set", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu.max", "200000 100000\n")
		writeFakeFile(t, root, "memory.max", "8589934592\n")
		meminfo := filepath.Join(root, "meminfo")
		writeFakeFile(t, root, "meminfo", "MemTotal:       67108864 kB\nMemFree:        10485760 kB\nMemAvailable:   20971520 kB\n")

		got := DetectFrom(root, meminfo, 32)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2", got.CPUCores)
		}
		if got.MemoryBytes != 8<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(8<<30))
		}
		if got.HostCPUs != 32 {
			t.Errorf("HostCPUs = %d, want 32", got.HostCPUs)
		}
		if got.HostMemoryTotalBytes != 64<<30 {
			t.Errorf("HostMemoryTotalBytes = %d, want %d", got.HostMemoryTotalBytes, int64(64<<30))
		}
		if got.HostMemoryAvailBytes != 20<<30 {
			t.Errorf("HostMemoryAvailBytes = %d, want %d", got.HostMemoryAvailBytes, int64(20<<30))
		}
	})

	t.Run("fractional CPU and unlimited memory", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu.max", "150000 100000\n")
		writeFakeFile(t, root, "memory.max", "max\n")
		meminfo := filepath.Join(root, "meminfo")
		writeFakeFile(t, root, "meminfo", "MemTotal:       33554432 kB\nMemAvailable:   10485760 kB\n")

		got := DetectFrom(root, meminfo, 16)
		if got.CPUCores != 1.5 {
			t.Errorf("CPUCores = %v, want 1.5", got.CPUCores)
		}
		if got.MemoryBytes != 0 {
			t.Errorf("MemoryBytes = %d, want 0 (unlimited)", got.MemoryBytes)
		}
	})

	t.Run("both CPU and memory unlimited", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu.max", "max 100000\n")
		writeFakeFile(t, root, "memory.max", "max\n")

		got := DetectFrom(root, "", 8)
		if got.CPUCores != 0 {
			t.Errorf("CPUCores = %v, want 0", got.CPUCores)
		}
		if got.MemoryBytes != 0 {
			t.Errorf("MemoryBytes = %d, want 0", got.MemoryBytes)
		}
	})

	t.Run("non-default CFS period is respected", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu.max", "150000 300000\n")
		writeFakeFile(t, root, "memory.max", "max\n")

		got := DetectFrom(root, "", 16)
		if got.CPUCores != 0.5 {
			t.Errorf("CPUCores = %v, want 0.5", got.CPUCores)
		}
		env := got.GoRuntimeEnv(nil)
		if env["GOMAXPROCS"] != "1" {
			t.Errorf("GOMAXPROCS = %q, want %q", env["GOMAXPROCS"], "1")
		}
	})

	t.Run("non-default CFS period scaling multi-core quota", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu.max", "400000 200000\n")

		got := DetectFrom(root, "", 16)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2", got.CPUCores)
		}
		env := got.GoRuntimeEnv(nil)
		if env["GOMAXPROCS"] != "2" {
			t.Errorf("GOMAXPROCS = %q, want %q", env["GOMAXPROCS"], "2")
		}
	})
}

func TestDetectFromProc_NestedAndParentLimits(t *testing.T) {
	t.Run("v2 leaf unlimited inherits tightest parent limit", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/kubepods/burstable/pod123/container456\n")

		// Grandparent sets 4 CPUs / 8 GiB; parent sets 1 CPU / 4 GiB; leaf is max.
		writeFakeFile(t, root, "kubepods/burstable/cpu.max", "400000 100000\n")
		writeFakeFile(t, root, "kubepods/burstable/memory.max", "8589934592\n")
		writeFakeFile(t, root, "kubepods/burstable/pod123/cpu.max", "100000 100000\n")
		writeFakeFile(t, root, "kubepods/burstable/pod123/memory.max", "4294967296\n")
		writeFakeFile(t, root, "kubepods/burstable/pod123/container456/cpu.max", "max 100000\n")
		writeFakeFile(t, root, "kubepods/burstable/pod123/container456/memory.max", "max\n")

		got := DetectFromProc(root, procCgroup, "", 32)
		if got.CPUCores != 1 {
			t.Errorf("CPUCores = %v, want 1", got.CPUCores)
		}
		if got.MemoryBytes != 4<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(4<<30))
		}
	})

	t.Run("v2 takes tightest limit across leaf and parent independently", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/pod/ctr\n")

		// Parent has looser CPU (4) but tighter memory (2 GiB); leaf has tighter CPU (1.5) and looser memory (8 GiB).
		writeFakeFile(t, root, "pod/cpu.max", "400000 100000\n")
		writeFakeFile(t, root, "pod/memory.max", "2147483648\n")
		writeFakeFile(t, root, "pod/ctr/cpu.max", "150000 100000\n")
		writeFakeFile(t, root, "pod/ctr/memory.max", "8589934592\n")

		got := DetectFromProc(root, procCgroup, "", 16)
		if got.CPUCores != 1.5 {
			t.Errorf("CPUCores = %v, want 1.5", got.CPUCores)
		}
		if got.MemoryBytes != 2<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(2<<30))
		}
	})

	t.Run("v2 skips missing intermediate parent files gracefully", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/slice/pod/ctr\n")

		// Only root/slice has limits; intermediate pod dir has no cpu.max/memory.max; leaf is max.
		writeFakeFile(t, root, "slice/cpu.max", "200000 100000\n")
		writeFakeFile(t, root, "slice/memory.max", "4294967296\n")
		writeFakeFile(t, root, "slice/pod/ctr/cpu.max", "max 100000\n")
		writeFakeFile(t, root, "slice/pod/ctr/memory.max", "max\n")

		got := DetectFromProc(root, procCgroup, "", 8)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2", got.CPUCores)
		}
		if got.MemoryBytes != 4<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(4<<30))
		}
	})

	t.Run("v2 root cgroup 0::/ behaves identically to default", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/\n")
		writeFakeFile(t, root, "cpu.max", "200000 100000\n")
		writeFakeFile(t, root, "memory.max", "max\n")

		got := DetectFromProc(root, procCgroup, "", 32)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2", got.CPUCores)
		}
		if got.MemoryBytes != 0 {
			t.Errorf("MemoryBytes = %d, want 0", got.MemoryBytes)
		}
	})

	t.Run("v1 nested cgroup walks parent for tightest limit", func(t *testing.T) {
		root := t.TempDir()
		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "5:cpu,cpuacct:/docker/ctr1\n8:memory:/docker/ctr1\n")

		// Parent sets 2 CPUs (with non-default 250ms period) and 2 GiB; leaf is unlimited.
		writeFakeFile(t, root, "cpu/docker/cpu.cfs_quota_us", "500000\n")
		writeFakeFile(t, root, "cpu/docker/cpu.cfs_period_us", "250000\n")
		writeFakeFile(t, root, "cpu/docker/ctr1/cpu.cfs_quota_us", "-1\n")
		writeFakeFile(t, root, "cpu/docker/ctr1/cpu.cfs_period_us", "100000\n")
		writeFakeFile(t, root, "memory/docker/memory.limit_in_bytes", "2147483648\n")
		writeFakeFile(t, root, "memory/docker/ctr1/memory.limit_in_bytes", "9223372036854771712\n")

		got := DetectFromProc(root, procCgroup, "", 16)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2", got.CPUCores)
		}
		if got.MemoryBytes != 2<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(2<<30))
		}
	})

	t.Run("v2 traversal path never reads decoy parent outside cgroupRoot", func(t *testing.T) {
		outer := t.TempDir()
		// Decoy limits placed outside cgroupRoot (both parent and grandparent).
		writeFakeFile(t, outer, "cpu.max", "100000 100000\n")
		writeFakeFile(t, outer, "memory.max", "536870912\n")
		writeFakeFile(t, outer, "sub/cpu.max", "100000 100000\n")
		writeFakeFile(t, outer, "sub/memory.max", "536870912\n")

		cgRoot := filepath.Join(outer, "sub", "cgroup")
		writeFakeFile(t, cgRoot, "cpu.max", "max 100000\n")
		writeFakeFile(t, cgRoot, "memory.max", "max\n")

		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/../..\n")

		got := DetectFromProc(cgRoot, procCgroup, "", 16)
		if got.CPUCores != 0 {
			t.Errorf("CPUCores = %v, want 0 (decoy outside cgroupRoot must not be read)", got.CPUCores)
		}
		if got.MemoryBytes != 0 {
			t.Errorf("MemoryBytes = %d, want 0 (decoy outside cgroupRoot must not be read)", got.MemoryBytes)
		}
	})

	t.Run("v2 mixed traversal path a/../../x never reads decoy outside cgroupRoot", func(t *testing.T) {
		outer := t.TempDir()
		writeFakeFile(t, outer, "x/cpu.max", "100000 100000\n")
		writeFakeFile(t, outer, "cpu.max", "100000 100000\n")

		cgRoot := filepath.Join(outer, "cgroup")
		writeFakeFile(t, cgRoot, "cpu.max", "200000 100000\n")

		procCgroup := filepath.Join(t.TempDir(), "cgroup")
		writeFakeFile(t, filepath.Dir(procCgroup), "cgroup", "0::/a/../../x\n")

		got := DetectFromProc(cgRoot, procCgroup, "", 16)
		if got.CPUCores != 2 {
			t.Errorf("CPUCores = %v, want 2 (decoy outside cgroupRoot must not be read)", got.CPUCores)
		}
	})
}

func TestDetectFrom_CgroupV1Fallback(t *testing.T) {
	t.Run("CPU and memory limits set in v1 hierarchy", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu/cpu.cfs_quota_us", "400000\n")
		writeFakeFile(t, root, "cpu/cpu.cfs_period_us", "100000\n")
		writeFakeFile(t, root, "memory/memory.limit_in_bytes", "4294967296\n")

		got := DetectFrom(root, "", 16)
		if got.CPUCores != 4 {
			t.Errorf("CPUCores = %v, want 4", got.CPUCores)
		}
		if got.MemoryBytes != 4<<30 {
			t.Errorf("MemoryBytes = %d, want %d", got.MemoryBytes, int64(4<<30))
		}
	})

	t.Run("v1 unlimited sentinels (-1 quota and huge limit_in_bytes)", func(t *testing.T) {
		root := t.TempDir()
		writeFakeFile(t, root, "cpu/cpu.cfs_quota_us", "-1\n")
		writeFakeFile(t, root, "cpu/cpu.cfs_period_us", "100000\n")
		writeFakeFile(t, root, "memory/memory.limit_in_bytes", "9223372036854771712\n")

		got := DetectFrom(root, "", 16)
		if got.CPUCores != 0 {
			t.Errorf("CPUCores = %v, want 0", got.CPUCores)
		}
		if got.MemoryBytes != 0 {
			t.Errorf("MemoryBytes = %d, want 0", got.MemoryBytes)
		}
	})

	t.Run("missing cgroup files degrade cleanly to unlimited", func(t *testing.T) {
		root := t.TempDir()
		got := DetectFrom(root, filepath.Join(root, "nonexistent"), 4)
		if got.CPUCores != 0 || got.MemoryBytes != 0 || got.HostMemoryTotalBytes != 0 {
			t.Errorf("got = %+v, want zero limits and zero host memory", got)
		}
		if got.HostCPUs != 4 {
			t.Errorf("HostCPUs = %d, want 4", got.HostCPUs)
		}
	})
}

func TestLimits_GoRuntimeEnv(t *testing.T) {
	tests := []struct {
		name         string
		limits       Limits
		existing     map[string]string
		wantMaxProcs string
		wantMemLimit string
	}{
		{
			name:         "CPU 2 and 8 GiB memory",
			limits:       Limits{CPUCores: 2, MemoryBytes: 8 << 30},
			wantMaxProcs: "2",
			wantMemLimit: "7372MiB",
		},
		{
			name:         "fractional CPU rounds up to next whole core",
			limits:       Limits{CPUCores: 1.5},
			wantMaxProcs: "2",
		},
		{
			name:         "sub-core CPU clamps to 1",
			limits:       Limits{CPUCores: 0.1},
			wantMaxProcs: "1",
		},
		{
			name:         "CPU-only limit sets only GOMAXPROCS",
			limits:       Limits{CPUCores: 2},
			wantMaxProcs: "2",
		},
		{
			name:         "memory-only limit sets only GOMEMLIMIT",
			limits:       Limits{MemoryBytes: 2 << 30},
			wantMemLimit: "1843MiB",
		},
		{
			name:   "unlimited sets neither",
			limits: Limits{HostCPUs: 32, HostMemoryTotalBytes: 64 << 30},
		},
		{
			name:         "existing GOMAXPROCS is preserved",
			limits:       Limits{CPUCores: 2, MemoryBytes: 8 << 30},
			existing:     map[string]string{"GOMAXPROCS": "8"},
			wantMemLimit: "7372MiB",
		},
		{
			name:         "existing GOMEMLIMIT=off is preserved",
			limits:       Limits{CPUCores: 2, MemoryBytes: 8 << 30},
			existing:     map[string]string{"GOMEMLIMIT": "off"},
			wantMaxProcs: "2",
		},
		{
			name:   "memory limit too small for 1 MiB sets nothing",
			limits: Limits{MemoryBytes: 1 << 20},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) {
				v, ok := tt.existing[k]
				return v, ok
			}
			got := tt.limits.GoRuntimeEnv(lookup)
			if got["GOMAXPROCS"] != tt.wantMaxProcs {
				t.Errorf("GOMAXPROCS = %q, want %q", got["GOMAXPROCS"], tt.wantMaxProcs)
			}
			if got["GOMEMLIMIT"] != tt.wantMemLimit {
				t.Errorf("GOMEMLIMIT = %q, want %q", got["GOMEMLIMIT"], tt.wantMemLimit)
			}
		})
	}
}

func TestLimits_FormatBanner(t *testing.T) {
	tests := []struct {
		name   string
		limits Limits
		want   string
	}{
		{
			name: "CPU limited and memory unlimited with host headroom",
			limits: Limits{
				CPUCores:             2,
				HostCPUs:             32,
				HostMemoryTotalBytes: 64 << 30,
				HostMemoryAvailBytes: 10 << 30,
			},
			want: "Resources: CPU 2 (host: 32 CPUs) | Memory unlimited (host: 64 GiB, 10 GiB avail)",
		},
		{
			name: "both CPU and memory limited",
			limits: Limits{
				CPUCores:    1.5,
				MemoryBytes: 8 << 30,
				HostCPUs:    16,
			},
			want: "Resources: CPU 1.5 (host: 16 CPUs) | Memory 8 GiB",
		},
		{
			name: "both unlimited with host info",
			limits: Limits{
				HostCPUs:             8,
				HostMemoryTotalBytes: 16 << 30,
				HostMemoryAvailBytes: int64(3.5 * (1 << 30)),
			},
			want: "Resources: CPU unlimited (host: 8 CPUs) | Memory unlimited (host: 16 GiB, 3.5 GiB avail)",
		},
		{
			name: "small memory limit in MiB",
			limits: Limits{
				CPUCores:    1,
				MemoryBytes: 512 << 20,
				HostCPUs:    4,
			},
			want: "Resources: CPU 1 (host: 4 CPUs) | Memory 512 MiB",
		},
		{
			name:   "no host info available",
			limits: Limits{},
			want:   "Resources: CPU unlimited | Memory unlimited",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.limits.FormatBanner(); got != tt.want {
				t.Errorf("FormatBanner() = %q, want %q", got, tt.want)
			}
		})
	}
}
