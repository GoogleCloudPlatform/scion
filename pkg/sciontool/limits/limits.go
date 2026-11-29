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
	"path"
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

// DetectFrom reads effective cgroup limits directly from cgroupRoot (cgroup v2
// first, falling back to cgroup v1) and host memory info from procMemInfoPath.
// Missing or unreadable files are treated as unset/unavailable rather than
// fatal errors.
func DetectFrom(cgroupRoot, procMemInfoPath string, hostCPUs int) Limits {
	return DetectFromProc(cgroupRoot, "", procMemInfoPath, hostCPUs)
}

// DetectFromProc resolves the process's cgroup path from procCgroupPath (such
// as /proc/self/cgroup), walks from that cgroup up to cgroupRoot reporting the
// tightest effective CPU and memory limits enforced along the hierarchy, and
// reads host memory info from procMemInfoPath. When procCgroupPath is empty or
// unreadable, it falls back to checking cgroupRoot directly. Missing or
// unreadable parent cgroup files are skipped gracefully.
func DetectFromProc(cgroupRoot, procCgroupPath, procMemInfoPath string, hostCPUs int) Limits {
	l := Limits{
		HostCPUs: hostCPUs,
	}
	if cgroupRoot != "" {
		cgPaths := parseProcCgroup(procCgroupPath)
		l.CPUCores = readEffectiveCPULimit(cgroupRoot, cgPaths)
		l.MemoryBytes = readEffectiveMemoryLimit(cgroupRoot, cgPaths)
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

// procCgroupPaths holds relative cgroup paths parsed from /proc/self/cgroup.
type procCgroupPaths struct {
	v2     string // from "0::<path>"
	hasV2  bool
	v1CPU  string // from "<id>:...cpu...:<path>"
	v1Mem  string // from "<id>:...memory...:<path>"
	parsed bool
}

func parseProcCgroup(procCgroupPath string) procCgroupPaths {
	if procCgroupPath == "" {
		return procCgroupPaths{}
	}
	data, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return procCgroupPaths{}
	}
	var res procCgroupPaths
	res.parsed = true
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierID, controllers, rawPath := parts[0], parts[1], parts[2]
		rel := cleanRelCgroupPath(rawPath)
		if hierID == "0" && controllers == "" {
			res.v2 = rel
			res.hasV2 = true
			continue
		}
		for _, ctrl := range strings.Split(controllers, ",") {
			switch ctrl {
			case "cpu":
				res.v1CPU = rel
			case "memory":
				res.v1Mem = rel
			}
		}
	}
	return res
}

// cleanRelCgroupPath normalizes a cgroup path from /proc/self/cgroup into a
// relative path safe to join beneath cgroupRoot (never escaping via "..").
func cleanRelCgroupPath(raw string) string {
	cleaned := path.Clean("/" + raw)
	return strings.TrimPrefix(cleaned, "/")
}

// cgroupAncestors returns directories from filepath.Join(base, rel) up to and
// including base, ordered from leaf to root.
func cgroupAncestors(base, rel string) []string {
	if rel == "" {
		return []string{base}
	}
	parts := strings.Split(rel, "/")
	dirs := make([]string, 0, len(parts)+1)
	for i := len(parts); i > 0; i-- {
		elems := append([]string{base}, parts[:i]...)
		dirs = append(dirs, filepath.Join(elems...))
	}
	dirs = append(dirs, base)
	return dirs
}

func readEffectiveCPULimit(cgroupRoot string, cg procCgroupPaths) float64 {
	// Cgroup v2: walk from the resolved cgroup path up to cgroupRoot, taking
	// the tightest finite cpu.max quota/period.
	v2Dirs := cgroupAncestors(cgroupRoot, cg.v2)
	var minCores float64
	foundV2File := false
	for _, dir := range v2Dirs {
		cores, ok := readCPUMaxFile(filepath.Join(dir, "cpu.max"))
		if ok {
			foundV2File = true
			if cores > 0 && (minCores == 0 || cores < minCores) {
				minCores = cores
			}
		}
	}
	if foundV2File {
		return minCores
	}

	// Cgroup v1 fallback: walk under <cgroupRoot>/cpu (or directly under
	// cgroupRoot if mounted at the controller root) from the resolved v1 path
	// up to the controller root.
	for _, sub := range []string{"cpu", ""} {
		base := filepath.Join(cgroupRoot, sub)
		v1Dirs := cgroupAncestors(base, cg.v1CPU)
		foundV1 := false
		for _, dir := range v1Dirs {
			cores, ok := readV1CPUFiles(dir)
			if ok {
				foundV1 = true
				if cores > 0 && (minCores == 0 || cores < minCores) {
					minCores = cores
				}
			}
		}
		if foundV1 {
			return minCores
		}
	}

	return 0
}

// readCPUMaxFile parses a cgroup v2 cpu.max file. ok is true when the file
// existed and was readable; cores is > 0 for a finite quota and 0 for "max".
func readCPUMaxFile(filePath string) (cores float64, ok bool) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(strings.TrimSpace(string(data)))
	if len(fields) < 2 {
		return 0, true
	}
	if fields[0] == "max" {
		return 0, true
	}
	quota, err1 := strconv.ParseInt(fields[0], 10, 64)
	period, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 == nil && err2 == nil && quota > 0 && period > 0 {
		return float64(quota) / float64(period), true
	}
	return 0, true
}

// readV1CPUFiles parses cgroup v1 cpu.cfs_quota_us and cpu.cfs_period_us.
func readV1CPUFiles(dir string) (cores float64, ok bool) {
	qData, err1 := os.ReadFile(filepath.Join(dir, "cpu.cfs_quota_us"))
	pData, err2 := os.ReadFile(filepath.Join(dir, "cpu.cfs_period_us"))
	if err1 != nil || err2 != nil {
		return 0, false
	}
	quota, err1 := strconv.ParseInt(strings.TrimSpace(string(qData)), 10, 64)
	period, err2 := strconv.ParseInt(strings.TrimSpace(string(pData)), 10, 64)
	if err1 == nil && err2 == nil && quota > 0 && period > 0 {
		return float64(quota) / float64(period), true
	}
	return 0, true
}

func readEffectiveMemoryLimit(cgroupRoot string, cg procCgroupPaths) int64 {
	// Cgroup v2: walk from the resolved cgroup path up to cgroupRoot, taking
	// the tightest finite memory.max byte limit.
	v2Dirs := cgroupAncestors(cgroupRoot, cg.v2)
	var minBytes int64
	foundV2File := false
	for _, dir := range v2Dirs {
		b, ok := readMemoryMaxFile(filepath.Join(dir, "memory.max"))
		if ok {
			foundV2File = true
			if b > 0 && (minBytes == 0 || b < minBytes) {
				minBytes = b
			}
		}
	}
	if foundV2File {
		return minBytes
	}

	// Cgroup v1 fallback: walk under <cgroupRoot>/memory (or directly under
	// cgroupRoot) from the resolved v1 path up to the controller root.
	for _, sub := range []string{"memory", ""} {
		base := filepath.Join(cgroupRoot, sub)
		v1Dirs := cgroupAncestors(base, cg.v1Mem)
		foundV1 := false
		for _, dir := range v1Dirs {
			b, ok := readV1MemoryFile(filepath.Join(dir, "memory.limit_in_bytes"))
			if ok {
				foundV1 = true
				if b > 0 && (minBytes == 0 || b < minBytes) {
					minBytes = b
				}
			}
		}
		if foundV1 {
			return minBytes
		}
	}

	return 0
}

// readMemoryMaxFile parses a cgroup v2 memory.max file. ok is true when the
// file existed and was readable; bytes is > 0 for a finite limit and 0 for "max".
func readMemoryMaxFile(filePath string) (memBytes int64, ok bool) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(data))
	if s == "" || s == "max" {
		return 0, true
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err == nil && val > 0 {
		return val, true
	}
	return 0, true
}

// readV1MemoryFile parses a cgroup v1 memory.limit_in_bytes file.
func readV1MemoryFile(filePath string) (memBytes int64, ok bool) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return 0, false
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err == nil && val > 0 && val < cgroupV1UnlimitedThreshold {
		return val, true
	}
	return 0, true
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
