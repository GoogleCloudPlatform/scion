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

package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Tests for ptone/scion#5591: last-sharer worktree teardown and concurrent
// ProvisionShared join serialize on the provisioning lock so a join never ends
// up registered on a worktree that delete just removed underneath it.

func TestDeleteLastSharer_JoinSerializedWithTeardown(t *testing.T) {
	cases := []struct {
		name        string
		useStateDir bool
	}{
		{name: "project-root-lock", useStateDir: false},
		{name: "state-dir-lock", useStateDir: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newSharerKeyProject(t)
			sentinelDir := ""
			if tc.useStateDir {
				sentinelDir = provision.ProjectStateDir(p.base)
				if err := os.MkdirAll(sentinelDir, 0o755); err != nil {
					t.Fatalf("mkdir state dir: %v", err)
				}
			}

			provisionAgent := func(key string) error {
				return provision.ProvisionShared(provision.ProvisionInput{
					Resolved:    provision.ResolvedWorkspace{HostPath: p.base, Backend: "local"},
					SentinelDir: sentinelDir,
					Mode:        store.SharingModeWorktreePerAgent,
					ProjectID:   "p1",
					AgentID:     key,
					AgentName:   "shared-feat",
					GitClone:    p.gc,
				})
			}

			if err := provisionAgent("id-a"); err != nil {
				t.Fatalf("provision agent-a: %v", err)
			}
			if err := os.MkdirAll(filepath.Join(p.scionDir, "agents", "agent-a"), 0o755); err != nil {
				t.Fatal(err)
			}

			enteredRemove := make(chan struct{})
			allowRemove := make(chan struct{})
			origRemove := removeWorktree
			t.Cleanup(func() { removeWorktree = origRemove })
			removeWorktree = func(base, path, repoRoot, branch string) (bool, error) {
				close(enteredRemove)
				<-allowRemove
				return origRemove(base, path, repoRoot, branch)
			}

			deleteErr := make(chan error, 1)
			go func() {
				_, err := DeleteHubAgentFiles("agent-a", "id-a", p.scionDir, "", false)
				deleteErr <- err
			}()

			const waitTimeout = 30 * time.Second

			select {
			case <-enteredRemove:
			case err := <-deleteErr:
				t.Fatalf("DeleteHubAgentFiles returned before entering removeWorktree (err=%v)", err)
			case <-time.After(waitTimeout):
				t.Fatalf("timed out after %v waiting for DeleteHubAgentFiles to enter removeWorktree", waitTimeout)
			}

			// Start a concurrent join while delete is paused between ListSharers
			// and removing the worktree. With proper locking, the join must block
			// until delete finishes and releases the provisioning lock.
			joinDone := make(chan error, 1)
			go func() {
				joinDone <- provisionAgent("id-b")
			}()

			select {
			case err := <-joinDone:
				close(allowRemove)
				select {
				case delErr := <-deleteErr:
					t.Fatalf("concurrent join completed while last-sharer teardown was removing the worktree (joinErr=%v, deleteErr=%v)", err, delErr)
				case <-time.After(waitTimeout):
					t.Fatalf("concurrent join completed while last-sharer teardown was removing the worktree (joinErr=%v; DeleteHubAgentFiles timed out after %v)", err, waitTimeout)
				}
			case <-time.After(150 * time.Millisecond):
				// Expected: join is blocked on the provisioning lock.
			}

			close(allowRemove)
			select {
			case err := <-deleteErr:
				if err != nil {
					t.Fatalf("DeleteHubAgentFiles: %v", err)
				}
			case <-time.After(waitTimeout):
				t.Fatalf("timed out after %v waiting for DeleteHubAgentFiles to complete (possible deadlock)", waitTimeout)
			}
			select {
			case err := <-joinDone:
				if err != nil {
					t.Fatalf("concurrent ProvisionShared join: %v", err)
				}
			case <-time.After(waitTimeout):
				t.Fatalf("timed out after %v waiting for concurrent ProvisionShared join to complete (possible deadlock)", waitTimeout)
			}

			// After both finish, id-b must be registered and its worktree must exist.
			sharers, wtPath, err := provision.ListSharers(p.base, p.scionDir, "shared-feat")
			if err != nil {
				t.Fatalf("ListSharers: %v", err)
			}
			if !slices.Contains(sharers, "id-b") {
				t.Fatalf("expected id-b in sharers, got %v", sharers)
			}
			if slices.Contains(sharers, "id-a") {
				t.Fatalf("expected id-a removed from sharers, got %v", sharers)
			}
			if wtPath == "" {
				t.Fatal("expected non-empty worktreePath for id-b")
			}
			if _, err := os.Stat(filepath.Join(wtPath, ".git")); err != nil {
				t.Fatalf("registered sharer id-b's worktree %s is missing or invalid: %v", wtPath, err)
			}
		})
	}
}

func TestDeleteLastSharer_ConcurrentJoinRace(t *testing.T) {
	p := newSharerKeyProject(t)
	stateDir := provision.ProjectStateDir(p.base)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	provisionAgent := func(key string) error {
		return provision.ProvisionShared(provision.ProvisionInput{
			Resolved:    provision.ResolvedWorkspace{HostPath: p.base, Backend: "local"},
			SentinelDir: stateDir,
			Mode:        store.SharingModeWorktreePerAgent,
			ProjectID:   "p1",
			AgentID:     key,
			AgentName:   "race-branch",
			GitClone:    p.gc,
		})
	}

	if err := provisionAgent("id-a"); err != nil {
		t.Fatalf("provision agent-a: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(p.scionDir, "agents", "agent-a"), 0o755); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	delErr := make(chan error, 1)
	joinErr := make(chan error, 1)

	go func() {
		<-start
		_, err := DeleteHubAgentFiles("agent-a", "id-a", p.scionDir, "", false)
		delErr <- err
	}()
	go func() {
		<-start
		joinErr <- provisionAgent("id-b")
	}()

	close(start)

	const waitTimeout = 30 * time.Second
	select {
	case err := <-delErr:
		if err != nil {
			t.Fatalf("DeleteHubAgentFiles: %v", err)
		}
	case <-time.After(waitTimeout):
		t.Fatalf("timed out after %v waiting for DeleteHubAgentFiles (possible deadlock)", waitTimeout)
	}
	select {
	case err := <-joinErr:
		if err != nil {
			t.Fatalf("ProvisionShared join: %v", err)
		}
	case <-time.After(waitTimeout):
		t.Fatalf("timed out after %v waiting for ProvisionShared join (possible deadlock)", waitTimeout)
	}

	sharers, wtPath, err := provision.ListSharers(p.base, p.scionDir, "race-branch")
	if err != nil {
		t.Fatalf("ListSharers: %v", err)
	}
	if !slices.Contains(sharers, "id-b") {
		t.Fatalf("expected id-b in sharers, got %v", sharers)
	}
	if slices.Contains(sharers, "id-a") {
		t.Fatalf("expected id-a removed from sharers, got %v", sharers)
	}
	if wtPath == "" {
		t.Fatal("expected non-empty worktreePath for id-b")
	}
	if _, err := os.Stat(filepath.Join(wtPath, ".git")); err != nil {
		t.Fatalf("registered sharer id-b's worktree %s is missing or invalid: %v", wtPath, err)
	}
}
