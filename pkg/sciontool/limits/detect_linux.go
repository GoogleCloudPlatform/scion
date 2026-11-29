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

//go:build linux

package limits

import "runtime"

const (
	defaultCgroupRoot  = "/sys/fs/cgroup"
	defaultProcCgroup  = "/proc/self/cgroup"
	defaultProcMemInfo = "/proc/meminfo"
)

// Detect reads the effective container CPU and memory limits from Linux cgroups
// (/sys/fs/cgroup, resolving the process's own cgroup via /proc/self/cgroup and
// walking ancestors for the tightest effective limit) and host capacity/headroom
// from runtime.NumCPU and /proc/meminfo.
func Detect() (Limits, error) {
	return DetectFromProc(defaultCgroupRoot, defaultProcCgroup, defaultProcMemInfo, runtime.NumCPU()), nil
}
