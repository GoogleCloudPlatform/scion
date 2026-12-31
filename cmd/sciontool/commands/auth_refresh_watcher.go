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

package commands

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
)

const (
	authRefreshStateRelPath   = ".scion/harness/outputs/auth-refresh-state.json"
	authRefreshPollInterval   = 10 * time.Minute
	authRefreshPreStopTimeout = 5 * time.Second
	authRefreshMaxFileBytes   = 64 * 1024
	authRefreshInitialBackoff = 1 * time.Minute
	authRefreshMaxBackoff     = 1 * time.Hour
	authRefreshRequestTimeout = 15 * time.Second
)

// authRefreshClient is the narrow Hub client interface used by the watcher.
type authRefreshClient interface {
	RefreshAuthSecret(ctx context.Context, key, scope string, baseVersion int, rawPayload []byte) (*hub.AuthRefreshResult, error)
}

// authRefreshTargetState persists non-secret watcher state across the
// sciontool init environ-purge re-exec and across container resumes.
// It NEVER stores credential values.
type authRefreshTargetState struct {
	Key         string `json:"key"`
	Target      string `json:"target"`
	Scope       string `json:"scope"`
	BaseVersion int    `json:"base_version"`
	LastSHA256  string `json:"last_sha256"`
	Paused      bool   `json:"paused,omitempty"`
}

type authRefreshStateFile struct {
	Targets []authRefreshTargetState `json:"targets"`
}

// seedAuthRefreshState writes the initial non-secret watcher state file after
// stagedsecrets.WriteWithReport runs (before the environ-purge re-exec).
// When no staged file secrets opt into RefreshWriteback, any stale state file
// is removed so disabling the experiment or allow_auth_refresh immediately
// stops write-back on next start/resume.
func seedAuthRefreshState(agentHome string, staged *stagedsecrets.Staged, uid, gid int) {
	if agentHome == "" || staged == nil {
		return
	}
	var targets []authRefreshTargetState
	for _, fs := range staged.FileSecrets {
		if !fs.RefreshWriteback || fs.Version < 1 || fs.Name == "" || fs.Target == "" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(fs.Value)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(decoded)
		scope := fs.Scope
		if scope == "" {
			scope = "project"
		}
		targets = append(targets, authRefreshTargetState{
			Key:         fs.Name,
			Target:      filepath.Clean(fs.Target),
			Scope:       scope,
			BaseVersion: fs.Version,
			LastSHA256:  hex.EncodeToString(sum[:]),
			Paused:      false,
		})
	}

	statePath := filepath.Join(agentHome, authRefreshStateRelPath)
	if len(targets) == 0 {
		_ = os.Remove(statePath)
		return
	}
	if err := saveAuthRefreshState(agentHome, &authRefreshStateFile{Targets: targets}, uid, gid); err != nil {
		log.Warn("Auth-refresh watcher: failed to persist initial state: %v", err)
	}
}

func loadAuthRefreshState(agentHome string) (*authRefreshStateFile, error) {
	statePath := filepath.Join(agentHome, authRefreshStateRelPath)
	dir := filepath.Dir(statePath)
	leaf := filepath.Base(statePath)
	dirFd, underHome, err := dirfd.EnsureDirNoFollowUnderRoot(agentHome, dir, 0755, 0, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	if !underHome {
		return nil, os.ErrPermission
	}
	data, _, err := dirfd.ReadAtNoFollowInfo(dirFd, leaf, 64*1024)
	if err != nil {
		return nil, err
	}
	var sf authRefreshStateFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

func saveAuthRefreshState(agentHome string, sf *authRefreshStateFile, uid, gid int) error {
	statePath := filepath.Join(agentHome, authRefreshStateRelPath)
	dir := filepath.Dir(statePath)
	leaf := filepath.Base(statePath)
	dirFd, underHome, err := dirfd.EnsureDirNoFollowUnderRoot(agentHome, dir, 0755, uid, gid)
	if err != nil {
		return err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	if !underHome {
		return os.ErrPermission
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	return dirfd.WriteAtNoFollowWithChown(dirFd, leaf, statePath, data, 0600, uid, gid, dirfd.TruncateInPlaceOrCreate, dirfd.Fchown)
}

type targetRuntimeState struct {
	authRefreshTargetState
	hasStat     bool
	lastModTime time.Time
	lastSize    int64
	backoff     time.Duration
	nextRetryAt time.Time
}

// authRefreshWatcher periodically checks opted-in credential files under
// agentHome and pushes valid JSON changes to the Hub via CAS write-back.
type authRefreshWatcher struct {
	agentHome string
	client    authRefreshClient
	interval  time.Duration
	now       func() time.Time
	uid, gid  int

	mu      sync.Mutex
	targets []*targetRuntimeState
}

func newAuthRefreshWatcher(agentHome string, client authRefreshClient, uid, gid int) *authRefreshWatcher {
	if agentHome == "" || client == nil {
		return nil
	}
	sf, err := loadAuthRefreshState(agentHome)
	if err != nil || len(sf.Targets) == 0 {
		return nil
	}
	targets := make([]*targetRuntimeState, 0, len(sf.Targets))
	for _, t := range sf.Targets {
		if t.Key == "" || t.Target == "" || t.BaseVersion < 1 {
			continue
		}
		targets = append(targets, &targetRuntimeState{authRefreshTargetState: t})
	}
	if len(targets) == 0 {
		return nil
	}
	return &authRefreshWatcher{
		agentHome: agentHome,
		client:    client,
		interval:  authRefreshPollInterval,
		now:       time.Now,
		uid:       uid,
		gid:       gid,
		targets:   targets,
	}
}

// Start launches the background periodic watcher goroutine and returns a stop
// function that cancels the loop and waits for it to exit cleanly.
func (w *authRefreshWatcher) Start(parentCtx context.Context) func() {
	if w == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := w.interval
		if interval <= 0 {
			interval = authRefreshPollInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.CheckOnce(ctx)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// CheckOnce inspects all active watched targets and pushes any valid changed
// JSON credential files to the Hub. Errors are logged and backed off — never
// fatal to the supervised harness.
func (w *authRefreshWatcher) CheckOnce(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	dirty := false
	now := w.now()

	for _, t := range w.targets {
		if t.Paused {
			continue
		}
		if !t.nextRetryAt.IsZero() && now.Before(t.nextRetryAt) {
			continue
		}
		if ctx.Err() != nil {
			break
		}

		data, info, err := readTargetNoFollow(w.agentHome, t.Target)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > authRefreshMaxFileBytes {
			continue
		}
		if t.hasStat && info.ModTime().Equal(t.lastModTime) && info.Size() == t.lastSize {
			continue
		}
		recordStat := func() {
			t.hasStat = true
			t.lastModTime = info.ModTime()
			t.lastSize = info.Size()
		}

		sum := sha256.Sum256(data)
		shaHex := hex.EncodeToString(sum[:])
		if shaHex == t.LastSHA256 {
			recordStat()
			continue
		}
		if !isValidJSONObject(data) {
			recordStat()
			log.Warn("Auth-refresh watcher: skipping non-JSON credential file (key=%s)", t.Key)
			continue
		}

		reqCtx, reqCancel := context.WithTimeout(ctx, authRefreshRequestTimeout)
		res, err := w.client.RefreshAuthSecret(reqCtx, t.Key, t.Scope, t.BaseVersion, data)
		reqCancel()

		if err != nil {
			w.applyBackoff(t, now)
			log.Warn("Auth-refresh watcher: Hub write-back failed (key=%s, backoff=%s): %v", t.Key, t.backoff, err)
			continue
		}
		if res.Conflict {
			recordStat()
			t.Paused = true
			t.backoff = 0
			t.nextRetryAt = time.Time{}
			dirty = true
			log.Info("Hub auth secret already advanced by another writer; backing off (key=%s, current_version=%d)", t.Key, res.CurrentVersion)
			continue
		}

		recordStat()
		t.BaseVersion = res.Version
		t.LastSHA256 = shaHex
		t.backoff = 0
		t.nextRetryAt = time.Time{}
		dirty = true
		log.Info("Auth-refresh watcher: updated Hub secret (key=%s, scope=%s, version=%d)", t.Key, t.Scope, t.BaseVersion)
	}

	if dirty {
		sf := &authRefreshStateFile{Targets: make([]authRefreshTargetState, 0, len(w.targets))}
		for _, t := range w.targets {
			sf.Targets = append(sf.Targets, t.authRefreshTargetState)
		}
		if err := saveAuthRefreshState(w.agentHome, sf, w.uid, w.gid); err != nil {
			log.Warn("Auth-refresh watcher: failed to persist updated state: %v", err)
		}
	}
}

func (w *authRefreshWatcher) applyBackoff(t *targetRuntimeState, now time.Time) {
	if t.backoff <= 0 {
		t.backoff = authRefreshInitialBackoff
	} else {
		t.backoff *= 2
		if t.backoff > authRefreshMaxBackoff {
			t.backoff = authRefreshMaxBackoff
		}
	}
	t.nextRetryAt = now.Add(t.backoff)
}

func readTargetNoFollow(agentHome, target string) ([]byte, os.FileInfo, error) {
	dir := filepath.Dir(target)
	leaf := filepath.Base(target)
	dirFd, underHome, err := dirfd.EnsureDirNoFollowUnderRoot(agentHome, dir, 0755, 0, 0)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = dirfd.Close(dirFd) }()
	if !underHome {
		return nil, nil, os.ErrPermission
	}
	return dirfd.ReadAtNoFollowInfo(dirFd, leaf, authRefreshMaxFileBytes)
}

func isValidJSONObject(data []byte) bool {
	if len(data) == 0 || len(data) > authRefreshMaxFileBytes || !utf8.Valid(data) {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return false
	}
	return len(obj) > 0
}
