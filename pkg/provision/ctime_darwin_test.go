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

//go:build darwin

package provision

import "syscall"

// statCtime returns st's change time as (sec, nsec). Darwin's syscall.Stat_t
// names the field Ctimespec; linux's names it Ctim (see ctime_linux_test.go).
func statCtime(st *syscall.Stat_t) fileCtime {
	return fileCtime{sec: int64(st.Ctimespec.Sec), nsec: int64(st.Ctimespec.Nsec)}
}
