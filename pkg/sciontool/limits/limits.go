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

// Package limits reads effective container CPU and memory limits from Linux
// cgroups (v2 with v1 fallback) alongside host capacity and memory headroom.
package limits

import (
	"bufio"
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// goMemLimitPercent is the share of the container memory limit that
// GOMEMLIMIT is set to. Matches pkg/runtime's Kubernetes and Docker/Podman
// Go runtime env derivation.
const goMemLimitPercent = 90

// cgroupV1UnlimitedThreshold is the threshold above which a cgroup v1
// memory.limit_in_bytes value is treated as unlimited (the kernel writes a
// page-aligned value near math.MaxInt64, ~8 EiB, when no limit is set).
const cgroupV1UnlimitedThreshold int64 = 1 << 60 // 1 EiB

// Limits holds the effective container resource limits and host capacity
// observed inside a container.
type Limits struct {
	// CPUCores is the effective cgroup CPU quota in cores (e.g. 2.0, 1.5).
	// Zero means no cgroup CPU limit is set (unlimited).
	CPUCores float64
	// MemoryBytes is the effective cgroup memory limit in bytes.
	// Zero means no cgroup memory limit is set (unlimited).
	MemoryBytes int64
	// HostCPUs is the logical CPU count reported by the host/kernel.
	HostCPUs int
	// HostMemoryTotalBytes is MemTotal from /proc/meminfo (0 if unavailable).
	HostMemoryTotalBytes int64
	// HostMemoryAvailBytes is MemAvailable from /proc/meminfo (0 if unavailable).
	HostMemoryAvailBytes int64
}

// DetectFrom reads effective cgroup limits from cgroupRoot (cgroup v2 first,
// falling back to cgroup v1) and host memory info from procMemInfoPath.
// Missing or unreadable files are treated as unset/unavailable rather than
// fatal errors.
func DetectFrom(cgroupRoot, procMemInfoPath string, hostCPUs int) Limits {
	l := Limits{
		HostCPUs: hostCPUs,
	}
	if cgroupRoot != "" {
		l.CPUCores = readCPULimit(cgroupRoot)
		l.MemoryBytes = readMemoryLimit(cgroupRoot)
	}
	if procMemInfoPath != "" {
		l.HostMemoryTotalBytes, l.HostMemoryAvailBytes = readProcMemInfo(procMemInfoPath)
	}
	return l
}

// GoRuntimeEnv computes GOMAXPROCS and GOMEMLIMIT from effective cgroup limits,
// returning only variables that are not already present according to lookupEnv.
// Explicit user or runtime values (including GOMEMLIMIT=off) always win.
func (l Limits) GoRuntimeEnv(lookupEnv func(string) (string, bool)) map[string]string {
	out := make(map[string]string, 2)
	if lookupEnv == nil {
		lookupEnv = func(string) (string, bool) { return "", false }
	}

	if l.CPUCores > 0 && !math.IsNaN(l.CPUCores) && !math.IsInf(l.CPUCores, 0) {
		if _, exists := lookupEnv("GOMAXPROCS"); !exists {
			procs := math.Ceil(l.CPUCores)
			if procs >= 1 && procs <= math.MaxInt32 {
				out["GOMAXPROCS"] = strconv.FormatInt(int64(procs), 10)
			}
		}
	}

	if l.MemoryBytes > 0 {
		if _, exists := lookupEnv("GOMEMLIMIT"); !exists {
			// bytes/100*percent avoids overflow for very large limits; the
			// precision lost is below one MiB for any limit that matters.
			mib := (l.MemoryBytes / 100 * goMemLimitPercent) / (1 << 20)
			if mib > 0 {
				out["GOMEMLIMIT"] = fmt.Sprintf("%dMiB", mib)
			}
		}
	}

	return out
}

// FormatBanner formats a concise single-line startup banner describing the
// container's effective CPU and memory limits, explicitly stating "unlimited"
// with host capacity and memory headroom when no cgroup limit is enforced.
func (l Limits) FormatBanner() string {
	var cpuPart string
	if l.CPUCores > 0 {
		if l.HostCPUs > 0 {
			cpuPart = fmt.Sprintf("CPU %s (host: %d CPUs)", formatCores(l.CPUCores), l.HostCPUs)
		} else {
			cpuPart = fmt.Sprintf("CPU %s", formatCores(l.CPUCores))
		}
	} else {
		if l.HostCPUs > 0 {
			cpuPart = fmt.Sprintf("CPU unlimited (host: %d CPUs)", l.HostCPUs)
		} else {
			cpuPart = "CPU unlimited"
		}
	}

	var memPart string
	if l.MemoryBytes > 0 {
		memPart = fmt.Sprintf("Memory %s", formatBytes(l.MemoryBytes))
	} else {
		switch {
		case l.HostMemoryTotalBytes > 0 && l.HostMemoryAvailBytes > 0:
			memPart = fmt.Sprintf("Memory unlimited (host: %s, %s avail)", formatBytes(l.HostMemoryTotalBytes), formatBytes(l.HostMemoryAvailBytes))
		case l.HostMemoryTotalBytes > 0:
			memPart = fmt.Sprintf("Memory unlimited (host: %s)", formatBytes(l.HostMemoryTotalBytes))
		default:
			memPart = "Memory unlimited"
		}
	}

	return fmt.Sprintf("Resources: %s | %s", cpuPart, memPart)
}

func readCPULimit(cgroupRoot string) float64 {
	// Cgroup v2: cpu.max contains "<quota> <period>" or "max <period>".
	if data, err := os.ReadFile(filepath.Join(cgroupRoot, "cpu.max")); err == nil {
		fields := strings.Fields(strings.TrimSpace(string(data)))
		if len(fields) >= 2 {
			if fields[0] == "max" {
				return 0
			}
			quota, err1 := strconv.ParseInt(fields[0], 10, 64)
			period, err2 := strconv.ParseInt(fields[1], 10, 64)
			if err1 == nil && err2 == nil && quota > 0 && period > 0 {
				return float64(quota) / float64(period)
			}
		}
		return 0
	}

	// Cgroup v1 fallback: cpu/cpu.cfs_quota_us + cpu/cpu.cfs_period_us
	// (or directly under cgroupRoot if mounted at the controller root).
	for _, sub := range []string{"cpu", ""} {
		dir := filepath.Join(cgroupRoot, sub)
		qData, err1 := os.ReadFile(filepath.Join(dir, "cpu.cfs_quota_us"))
		pData, err2 := os.ReadFile(filepath.Join(dir, "cpu.cfs_period_us"))
		if err1 != nil || err2 != nil {
			continue
		}
		quota, err1 := strconv.ParseInt(strings.TrimSpace(string(qData)), 10, 64)
		period, err2 := strconv.ParseInt(strings.TrimSpace(string(pData)), 10, 64)
		if err1 == nil && err2 == nil && quota > 0 && period > 0 {
			return float64(quota) / float64(period)
		}
		return 0
	}

	return 0
}

func readMemoryLimit(cgroupRoot string) int64 {
	// Cgroup v2: memory.max contains "max" or a byte count.
	if data, err := os.ReadFile(filepath.Join(cgroupRoot, "memory.max")); err == nil {
		s := strings.TrimSpace(string(data))
		if s == "" || s == "max" {
			return 0
		}
		val, err := strconv.ParseInt(s, 10, 64)
		if err == nil && val > 0 {
			return val
		}
		return 0
	}

	// Cgroup v1 fallback: memory/memory.limit_in_bytes
	// (or directly under cgroupRoot).
	for _, sub := range []string{"memory", ""} {
		data, err := os.ReadFile(filepath.Join(cgroupRoot, sub, "memory.limit_in_bytes"))
		if err != nil {
			continue
		}
		val, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err == nil && val > 0 && val < cgroupV1UnlimitedThreshold {
			return val
		}
		return 0
	}

	return 0
}

func readProcMemInfo(path string) (totalBytes, availBytes int64) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			totalBytes = parseMemInfoKB(line)
		case strings.HasPrefix(line, "MemAvailable:"):
			availBytes = parseMemInfoKB(line)
		}
		if totalBytes > 0 && availBytes > 0 {
			break
		}
	}
	return totalBytes, availBytes
}

func parseMemInfoKB(line string) int64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	val, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || val <= 0 {
		return 0
	}
	// /proc/meminfo reports values in KiB (labelled "kB").
	if len(fields) >= 3 && strings.EqualFold(fields[2], "kB") {
		if val > math.MaxInt64/1024 {
			return 0
		}
		return val * 1024
	}
	return val
}

func formatCores(cores float64) string {
	rounded := math.Round(cores*100) / 100
	if rounded == math.Trunc(rounded) {
		return strconv.FormatInt(int64(rounded), 10)
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func formatBytes(b int64) string {
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
	)
	switch {
	case b >= gib:
		v := float64(b) / float64(gib)
		if b%gib == 0 {
			return fmt.Sprintf("%d GiB", b/gib)
		}
		// Avoid "8.0 GiB" when close to a whole number.
		s := fmt.Sprintf("%.1f", v)
		s = strings.TrimSuffix(s, ".0")
		return s + " GiB"
	case b >= mib:
		v := float64(b) / float64(mib)
		if b%mib == 0 {
			return fmt.Sprintf("%d MiB", b/mib)
		}
		s := fmt.Sprintf("%.1f", v)
		s = strings.TrimSuffix(s, ".0")
		return s + " MiB"
	case b >= kib:
		return fmt.Sprintf("%d KiB", b/kib)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
