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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

// sbxRecord is what the docker-sandbox runtime remembers about one sandbox
// it created. sbx has no labels, so the scion labels that List reports (and
// that the Runtime Broker matches agents by) are kept here, on the broker,
// where the agent cannot change them. The record is written before the
// sandbox is created and removed after it is deleted.
type sbxRecord struct {
	RunID  string            `json:"run_id,omitempty"`
	Labels map[string]string `json:"labels"`
	Image  string            `json:"image"`
	// Workdir is the in-sandbox working directory.
	Workdir string `json:"workdir,omitempty"`
	// Workspace is the host source of the mount at Workdir (or at
	// /workspace), for GetWorkspacePath.
	Workspace string `json:"workspace,omitempty"`
	// InitLog is the host path of the file sciontool init's output goes to,
	// for GetLogs. It lies in the agent home, which the sandbox mounts.
	InitLog   string    `json:"init_log,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// sbxRecordsFile is the records file's name, in sbxRecordsDir under the
// broker's global directory.
const (
	sbxRecordsDir  = "runtime-state"
	sbxRecordsFile = "docker-sandbox.json"
	// sbxRecordsMaxBytes bounds a read of the records file.
	sbxRecordsMaxBytes = 16 << 20
)

// sbxRecordsMu serialises every read-modify-write of a records file in this
// process. The Runtime Broker is the file's only writer.
var sbxRecordsMu sync.Mutex

// sbxRecordStore is the docker-sandbox runtime's records file. Its zero
// value is not usable: dir must be set.
type sbxRecordStore struct {
	// dir holds the records file; it is created private on first write.
	dir string
}

// defaultSbxRecordStore returns the store under the broker's global
// directory (~/.scion/runtime-state).
func defaultSbxRecordStore() (*sbxRecordStore, error) {
	global, err := config.GetGlobalDir()
	if err != nil {
		return nil, fmt.Errorf("docker-sandbox records: %w", err)
	}
	return &sbxRecordStore{dir: filepath.Join(global, sbxRecordsDir)}, nil
}

// load reads every record. A missing file is no records. The caller holds
// sbxRecordsMu.
func (s *sbxRecordStore) load() (map[string]*sbxRecord, error) {
	tree, err := privatefs.OpenTree(s.dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return nil, fmt.Errorf("docker-sandbox records: %w", err)
	}
	defer func() { _ = tree.Close() }()
	data, err := tree.ReadPrivate(sbxRecordsFile, sbxRecordsMaxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]*sbxRecord{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("docker-sandbox records: %w", err)
	}
	recs := map[string]*sbxRecord{}
	if len(data) == 0 {
		return recs, nil
	}
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("docker-sandbox records: parse %s: %w", sbxRecordsFile, err)
	}
	for name, r := range recs {
		if r == nil {
			delete(recs, name)
			continue
		}
		if r.Labels == nil {
			r.Labels = map[string]string{}
		}
	}
	return recs, nil
}

// save replaces the records file with recs. The caller holds sbxRecordsMu.
func (s *sbxRecordStore) save(recs map[string]*sbxRecord) error {
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return fmt.Errorf("docker-sandbox records: %w", err)
	}
	tree, err := privatefs.OpenTree(s.dir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return fmt.Errorf("docker-sandbox records: %w", err)
	}
	defer func() { _ = tree.Close() }()
	if err := tree.WriteFile(sbxRecordsFile, data, privatefs.Private); err != nil {
		return fmt.Errorf("docker-sandbox records: %w", err)
	}
	return nil
}

// all returns a snapshot of every record.
func (s *sbxRecordStore) all() (map[string]*sbxRecord, error) {
	sbxRecordsMu.Lock()
	defer sbxRecordsMu.Unlock()
	return s.load()
}

// get returns the record of name, or nil.
func (s *sbxRecordStore) get(name string) (*sbxRecord, error) {
	recs, err := s.all()
	if err != nil {
		return nil, err
	}
	return recs[name], nil
}

// put stores rec as the record of name, replacing any earlier one.
func (s *sbxRecordStore) put(name string, rec *sbxRecord) error {
	sbxRecordsMu.Lock()
	defer sbxRecordsMu.Unlock()
	recs, err := s.load()
	if err != nil {
		return err
	}
	recs[name] = rec
	return s.save(recs)
}

// remove drops the record of name, if any. When runID is not empty, the
// record is dropped only if it belongs to that run, so a stale delete never
// removes a newer run's record.
func (s *sbxRecordStore) remove(name, runID string) error {
	sbxRecordsMu.Lock()
	defer sbxRecordsMu.Unlock()
	recs, err := s.load()
	if err != nil {
		return err
	}
	rec, ok := recs[name]
	if !ok || (runID != "" && rec.RunID != runID) {
		return nil
	}
	delete(recs, name)
	return s.save(recs)
}
