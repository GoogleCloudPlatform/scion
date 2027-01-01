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

//go:build !no_sqlite

package secret

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestLocalBackend_SetIfVersion(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	_, meta1, err := backend.Set(ctx, &SetSecretInput{
		Name:       "CODEX_AUTH",
		Value:      `{"access_token":"v1"}`,
		SecretType: TypeFile,
		Target:     "~/.codex/auth.json",
		Scope:      ScopeProject,
		ScopeID:    "proj-1",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if meta1.Version != 1 {
		t.Fatalf("initial version = %d, want 1", meta1.Version)
	}

	// Matching version advances v1 -> v2 and sets UpdatedBy.
	meta2, err := backend.SetIfVersion(ctx, &SetSecretInput{
		Name:      "CODEX_AUTH",
		Value:     `{"access_token":"v2"}`,
		Scope:     ScopeProject,
		ScopeID:   "proj-1",
		UpdatedBy: "agent:agent-a",
	}, 1)
	if err != nil {
		t.Fatalf("SetIfVersion(1) failed: %v", err)
	}
	if meta2.Version != 2 {
		t.Fatalf("version after CAS = %d, want 2", meta2.Version)
	}
	if meta2.UpdatedBy != "agent:agent-a" {
		t.Fatalf("UpdatedBy = %q, want %q", meta2.UpdatedBy, "agent:agent-a")
	}

	// Stale version fails with *VersionConflictError carrying CurrentVersion=2.
	_, err = backend.SetIfVersion(ctx, &SetSecretInput{
		Name:      "CODEX_AUTH",
		Value:     `{"access_token":"stale"}`,
		Scope:     ScopeProject,
		ScopeID:   "proj-1",
		UpdatedBy: "agent:agent-b",
	}, 1)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale SetIfVersion err = %v, want ErrVersionConflict", err)
	}
	var conflictErr *VersionConflictError
	if !errors.As(err, &conflictErr) || conflictErr.CurrentVersion != 2 {
		t.Fatalf("conflict error = %v, want CurrentVersion=2", err)
	}

	// Value remains v2.
	sv, err := backend.Get(ctx, "CODEX_AUTH", ScopeProject, "proj-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if sv.Value != `{"access_token":"v2"}` {
		t.Fatalf("stored value = %q, want v2", sv.Value)
	}

	// Nonexistent secret returns store.ErrNotFound.
	_, err = backend.SetIfVersion(ctx, &SetSecretInput{
		Name:    "MISSING_KEY",
		Value:   `{"access_token":"v2"}`,
		Scope:   ScopeProject,
		ScopeID: "proj-1",
	}, 1)
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing secret err = %v, want store.ErrNotFound", err)
	}
}

func TestLocalBackend_SetIfVersion_ConcurrentRace(t *testing.T) {
	backend, _ := createTestBackend(t)
	ctx := context.Background()

	_, meta1, err := backend.Set(ctx, &SetSecretInput{
		Name:       "CODEX_AUTH",
		Value:      `{"access_token":"v1"}`,
		SecretType: TypeFile,
		Target:     "~/.codex/auth.json",
		Scope:      ScopeProject,
		ScopeID:    "proj-race",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	const workers = 6
	var winners atomic.Int32
	var conflicts atomic.Int32
	var winningVal atomic.Value
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			val := fmt.Sprintf(`{"access_token":"worker-%d"}`, id)
			meta, err := backend.SetIfVersion(ctx, &SetSecretInput{
				Name:      "CODEX_AUTH",
				Value:     val,
				Scope:     ScopeProject,
				ScopeID:   "proj-race",
				UpdatedBy: fmt.Sprintf("agent:worker-%d", id),
			}, meta1.Version)
			if err == nil {
				winners.Add(1)
				winningVal.Store(val)
				if meta.Version != meta1.Version+1 {
					t.Errorf("winner version = %d, want %d", meta.Version, meta1.Version+1)
				}
				return
			}
			if errors.Is(err, ErrVersionConflict) {
				conflicts.Add(1)
				return
			}
			t.Errorf("worker %d unexpected error: %v", id, err)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("winners = %d, want 1", got)
	}
	if got := conflicts.Load(); got != workers-1 {
		t.Fatalf("conflicts = %d, want %d", got, workers-1)
	}
	sv, err := backend.Get(ctx, "CODEX_AUTH", ScopeProject, "proj-race")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if want := winningVal.Load().(string); sv.Value != want {
		t.Fatalf("stored value = %q, want winner %q", sv.Value, want)
	}
}

type orphanTrackingSMClient struct {
	*mockSMClient
	mu               sync.Mutex
	disabledVersions []string
	onAddVersion     func() // optional hook to simulate concurrent DB version bump between AddSecretVersion and DB CAS
}

func (c *orphanTrackingSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	resp, err := c.mockSMClient.AddSecretVersion(ctx, req)
	if err == nil && c.onAddVersion != nil {
		c.onAddVersion()
	}
	return resp, err
}

func (c *orphanTrackingSMClient) ListSecretVersions(_ context.Context, _ *smpb.ListSecretVersionsRequest) ([]*smpb.SecretVersion, error) {
	return nil, nil
}

func (c *orphanTrackingSMClient) DisableSecretVersion(_ context.Context, req *smpb.DisableSecretVersionRequest) (*smpb.SecretVersion, error) {
	c.mu.Lock()
	c.disabledVersions = append(c.disabledVersions, req.Name)
	c.mu.Unlock()
	return &smpb.SecretVersion{Name: req.Name, State: smpb.SecretVersion_DISABLED}, nil
}

func TestGCPBackend_SetIfVersion_AndOrphanCleanup(t *testing.T) {
	backend, mockSM := createTestGCPBackend(t)
	tracker := &orphanTrackingSMClient{mockSMClient: mockSM}
	backend.smClient = tracker
	ctx := context.Background()

	_, meta1, err := backend.Set(ctx, &SetSecretInput{
		Name:       "CODEX_AUTH",
		Value:      `{"access_token":"v1"}`,
		SecretType: TypeFile,
		Target:     "~/.codex/auth.json",
		Scope:      ScopeProject,
		ScopeID:    "proj-gcp",
	})
	if err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Happy path CAS: v1 -> v2.
	meta2, err := backend.SetIfVersion(ctx, &SetSecretInput{
		Name:      "CODEX_AUTH",
		Value:     `{"access_token":"v2"}`,
		Scope:     ScopeProject,
		ScopeID:   "proj-gcp",
		UpdatedBy: "agent:agent-a",
	}, meta1.Version)
	if err != nil {
		t.Fatalf("SetIfVersion(v1) failed: %v", err)
	}
	if meta2.Version != 2 {
		t.Fatalf("version = %d, want 2", meta2.Version)
	}

	// Stale version detected before touching SM.
	_, err = backend.SetIfVersion(ctx, &SetSecretInput{
		Name:    "CODEX_AUTH",
		Value:   `{"access_token":"stale"}`,
		Scope:   ScopeProject,
		ScopeID: "proj-gcp",
	}, 1)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale SetIfVersion err = %v, want ErrVersionConflict", err)
	}

	// Simulate a cross-replica DB version bump landing between AddSecretVersion
	// and UpdateSecretRefIfMatches: the orphaned SM version must be disabled!
	tracker.onAddVersion = func() {
		tracker.onAddVersion = nil
		applied, uerr := backend.store.UpdateSecretRefIfMatches(ctx, "CODEX_AUTH", ScopeProject, "proj-gcp", store.SecretRefCondition{
			ID:         meta2.ID,
			Ref:        meta2.SecretRef,
			Version:    meta2.Version,
			SecretType: TypeFile,
		}, meta2.SecretRef)
		if uerr != nil || !applied {
			t.Errorf("simulated concurrent DB bump failed: applied=%v err=%v", applied, uerr)
		}
	}

	_, err = backend.SetIfVersion(ctx, &SetSecretInput{
		Name:    "CODEX_AUTH",
		Value:   `{"access_token":"orphaned"}`,
		Scope:   ScopeProject,
		ScopeID: "proj-gcp",
	}, meta2.Version)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("racing SetIfVersion err = %v, want ErrVersionConflict", err)
	}
	var conflictErr *VersionConflictError
	if !errors.As(err, &conflictErr) || conflictErr.CurrentVersion != 3 {
		t.Fatalf("conflict err = %v, want CurrentVersion=3", err)
	}

	tracker.mu.Lock()
	disabledCount := len(tracker.disabledVersions)
	tracker.mu.Unlock()
	if disabledCount != 1 {
		t.Fatalf("disabled orphaned SM versions = %d, want 1", disabledCount)
	}
}
