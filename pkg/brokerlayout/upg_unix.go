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
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	upgFilesMu     sync.RWMutex
	passwdFilePath = "/etc/passwd"
	groupFilePath  = "/etc/group"
)

// SetUPGFilesForTest overrides the passwd and group file paths used by the
// user-private-group proof and returns a restore function. For tests only.
func SetUPGFilesForTest(passwdPath, groupPath string) func() {
	upgFilesMu.Lock()
	prevPasswd := passwdFilePath
	prevGroup := groupFilePath
	passwdFilePath = passwdPath
	groupFilePath = groupPath
	upgFilesMu.Unlock()
	return func() {
		upgFilesMu.Lock()
		passwdFilePath = prevPasswd
		groupFilePath = prevGroup
		upgFilesMu.Unlock()
	}
}

type passwdEntry struct {
	name string
	uid  uint32
	gid  uint32
}

type groupEntry struct {
	name    string
	gid     uint32
	members []string
}

// parsePasswd parses /etc/passwd formatted lines. Any malformed non-empty,
// non-comment line returns ok=false so callers fail closed.
func parsePasswd(r io.Reader) ([]passwdEntry, bool) {
	var entries []passwdEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] == "" {
			return nil, false
		}
		uid64, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return nil, false
		}
		gid64, err := strconv.ParseUint(fields[3], 10, 32)
		if err != nil {
			return nil, false
		}
		entries = append(entries, passwdEntry{
			name: fields[0],
			uid:  uint32(uid64),
			gid:  uint32(gid64),
		})
	}
	if sc.Err() != nil {
		return nil, false
	}
	return entries, true
}

// parseGroup parses /etc/group formatted lines. Any malformed non-empty,
// non-comment line returns ok=false so callers fail closed.
func parseGroup(r io.Reader) ([]groupEntry, bool) {
	var entries []groupEntry
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 4 || fields[0] == "" {
			return nil, false
		}
		gid64, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return nil, false
		}
		var members []string
		if fields[3] != "" {
			for _, m := range strings.Split(fields[3], ",") {
				m = strings.TrimSpace(m)
				if m != "" {
					members = append(members, m)
				}
			}
		}
		entries = append(entries, groupEntry{
			name:    fields[0],
			gid:     uint32(gid64),
			members: members,
		})
	}
	if sc.Err() != nil {
		return nil, false
	}
	return entries, true
}

// isProvenUPGFromReaders evaluates the 4-rule user-private-group proof (§4.3):
//  1. The passwd entry for euid exists and its primary gid is gid.
//  2. The group entry for gid exists and its name equals euid's login name.
//  3. The member list of that group entry is empty or contains only euid's login name.
//  4. No other passwd entry has primary gid == gid.
func isProvenUPGFromReaders(euid, gid uint32, passwdR, groupR io.Reader) bool {
	pEntries, ok := parsePasswd(passwdR)
	if !ok {
		return false
	}
	gEntries, ok := parseGroup(groupR)
	if !ok {
		return false
	}

	var loginName string
	foundUser := false
	for _, pe := range pEntries {
		if pe.uid == euid {
			if foundUser {
				// Duplicate UID entries are ambiguous; fail closed.
				return false
			}
			if pe.gid != gid {
				return false
			}
			loginName = pe.name
			foundUser = true
		} else if pe.gid == gid {
			// Rule 4: another user shares this primary gid.
			return false
		}
	}
	if !foundUser || loginName == "" {
		return false
	}

	foundGroup := false
	for _, ge := range gEntries {
		if ge.gid != gid {
			continue
		}
		if foundGroup {
			// Duplicate GID entries are ambiguous; fail closed.
			return false
		}
		// Rule 2: group name must match user's login name.
		if ge.name != loginName {
			return false
		}
		// Rule 3: member list empty or only loginName.
		for _, m := range ge.members {
			if m != loginName {
				return false
			}
		}
		foundGroup = true
	}
	return foundGroup
}

// isProvenUPG checks whether gid is a proven user-private group for euid by
// reading /etc/passwd and /etc/group directly (no cgo / NSS). Any read error
// or missing entry returns false (fail closed).
func isProvenUPG(euid, gid uint32) bool {
	upgFilesMu.RLock()
	pPath := passwdFilePath
	gPath := groupFilePath
	upgFilesMu.RUnlock()

	pf, err := os.Open(pPath)
	if err != nil {
		return false
	}
	defer func() { _ = pf.Close() }()

	gf, err := os.Open(gPath)
	if err != nil {
		return false
	}
	defer func() { _ = gf.Close() }()

	return isProvenUPGFromReaders(euid, gid, pf, gf)
}
