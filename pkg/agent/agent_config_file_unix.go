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

package agent

import (
	"errors"
	"fmt"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func openAgentConfigDir(agentDir string) (*scionfs.Dir, error) {
	dir, err := scionfs.Open(agentDir, scionfs.Options{
		Policy:       scionfs.PolicyPrivateState,
		MaxReadBytes: maxAgentConfigFileBytes,
	})
	if err != nil {
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotDirectory) {
			return nil, errAgentDirRefused
		}
		return nil, fmt.Errorf("open agent directory: %w", err)
	}
	return dir, nil
}

func isAgentConfigEntryRefused(err error) bool {
	return errors.Is(err, scionfs.ErrSymlink) ||
		errors.Is(err, scionfs.ErrHardLinked) ||
		errors.Is(err, scionfs.ErrNotRegular)
}

// WriteAgentConfigFile writes data as agentDir's scion-agent.json, the one
// way the broker writes that file. It never writes through a symbolic link:
//   - agentDir itself is opened via pkg/scionfs without following a link at its
//     last component (PolicyPrivateState), so a linked agent directory cannot
//     redirect the write into another directory;
//   - an existing entry that is not a plain single-link regular file is
//     refused (errAgentConfigEntryRefused, wrapping
//     config.ErrAgentStateConflict) and left as it is;
//   - the content goes to a new temporary file created in agentDir through
//     scionfs.WriteFileAtomic (O_CREAT|O_EXCL|O_NOFOLLOW, fsync, renameat,
//     parent fsync).
func WriteAgentConfigFile(agentDir string, data []byte) error {
	dir, err := openAgentConfigDir(agentDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := dir.WriteFileAtomic(agentConfigFileName, data, 0o644); err != nil {
		if isAgentConfigEntryRefused(err) {
			return errAgentConfigEntryRefused
		}
		return fmt.Errorf("write %s: %w", agentConfigFileName, err)
	}
	return nil
}

// ReadAgentConfigFile reads agentDir's scion-agent.json through pkg/scionfs
// (PolicyPrivateState, single-link regular file only, bounded). A missing file
// satisfies errors.Is(err, fs.ErrNotExist); a refused entry is
// errAgentConfigEntryRefused.
func ReadAgentConfigFile(agentDir string) ([]byte, error) {
	dir, err := openAgentConfigDir(agentDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	data, err := dir.ReadFile(agentConfigFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if isAgentConfigEntryRefused(err) {
			return nil, errAgentConfigEntryRefused
		}
		return nil, fmt.Errorf("read %s: %w", agentConfigFileName, err)
	}
	return data, nil
}
