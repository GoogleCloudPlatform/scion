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

package hub

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type spyProjectUpdatePublisher struct {
	noopEventPublisher
	count atomic.Int32
}

func (p *spyProjectUpdatePublisher) PublishProjectUpdated(_ context.Context, _ *store.Project) {
	p.count.Add(1)
}

func TestDryRunMintSeams_NoStatusWriteOrPublish(t *testing.T) {
	var statusWrites atomic.Int32
	hs := &hubstorefakes.HookStore{
		OnUpdateProjectGitHubAppStatus: func(_ context.Context, _ string, _ *store.GitHubAppProjectStatus) error {
			statusWrites.Add(1)
			return nil
		},
	}
	pub := &spyProjectUpdatePublisher{}
	srv := &Server{
		store:  hs,
		events: pub,
	}

	proj := &store.Project{ID: "proj-dryrun-mint-seams"}

	// Dry-run seams: ReadOnlyStore + noopEventPublisher + persistStatus=false.
	drySeams := githubMintSeamsForServer(withDryRunPreview(context.Background()), srv, false)
	if !drySeams.dryRun || drySeams.persistStatus {
		t.Fatalf("drySeams = %+v, want dryRun=true persistStatus=false", drySeams)
	}
	if _, ok := drySeams.store.(*dryrun.ReadOnlyStore); !ok {
		t.Fatalf("drySeams.store = %T, want *dryrun.ReadOnlyStore", drySeams.store)
	}
	if _, ok := drySeams.events.(noopEventPublisher); !ok {
		t.Fatalf("drySeams.events = %T, want noopEventPublisher", drySeams.events)
	}

	// Even if persistStatus were forced true on the dry-run ReadOnlyStore,
	// UpdateProjectGitHubAppStatus must fail closed with dryrun.ErrReadOnly
	// and never reach the underlying store or publisher.
	updateProjectGitHubAppStatusWithSeams(context.Background(), drySeams, proj, store.GitHubAppStateError, "err", "msg")
	if statusWrites.Load() != 0 || pub.count.Load() != 0 {
		t.Fatalf("dry-run seams wrote status=%d published=%d, want 0/0", statusWrites.Load(), pub.count.Load())
	}
	if err := drySeams.store.UpdateProjectGitHubAppStatus(context.Background(), proj.ID, &store.GitHubAppProjectStatus{}); err != dryrun.ErrReadOnly {
		t.Fatalf("drySeams.store.UpdateProjectGitHubAppStatus() = %v, want dryrun.ErrReadOnly", err)
	}
	if statusWrites.Load() != 0 {
		t.Fatalf("underlying store was touched on ReadOnlyStore write: %d", statusWrites.Load())
	}

	// Live seams (extraRead=false) keep live behaviour identical: writes status and publishes.
	liveSeams := githubMintSeamsForServer(context.Background(), srv, false)
	if liveSeams.dryRun || !liveSeams.persistStatus {
		t.Fatalf("liveSeams = %+v, want dryRun=false persistStatus=true", liveSeams)
	}
	updateProjectGitHubAppStatusWithSeams(context.Background(), liveSeams, proj, store.GitHubAppStateError, "err", "msg")
	if statusWrites.Load() != 1 || pub.count.Load() != 1 {
		t.Fatalf("live seams wrote status=%d published=%d, want 1/1", statusWrites.Load(), pub.count.Load())
	}
}

func TestMintGitHubAppTokenForProjectReadOnly_NoStatusWriteOrPublish(t *testing.T) {
	var statusWrites atomic.Int32
	hs := &hubstorefakes.HookStore{
		OnUpdateProjectGitHubAppStatus: func(_ context.Context, _ string, _ *store.GitHubAppProjectStatus) error {
			statusWrites.Add(1)
			return nil
		},
	}
	pub := &spyProjectUpdatePublisher{}
	srv := &Server{
		store:  hs,
		events: pub,
	}
	srv.config.GitHubAppConfig.AppID = 12345

	installID := int64(999)
	proj := &store.Project{
		ID:                   "proj-readonly-mint",
		GitRemote:            "gitlab.example.com/org/repo",
		GitHubInstallationID: &installID,
	}

	// Read-only mint without withDryRunPreview in ctx: host check refuses the
	// association before any store read, and must NOT write project.GitHubAppStatus
	// or publish events.
	_, _, err := MintGitHubAppTokenForProjectReadOnly(context.Background(), srv, proj)
	if err == nil {
		t.Fatalf("expected error for unauthorized host association, got nil")
	}
	if statusWrites.Load() != 0 || pub.count.Load() != 0 {
		t.Fatalf("MintGitHubAppTokenForProjectReadOnly wrote status=%d published=%d, want 0/0", statusWrites.Load(), pub.count.Load())
	}
	if proj.GitHubAppStatus != nil {
		t.Fatalf("MintGitHubAppTokenForProjectReadOnly mutated proj.GitHubAppStatus = %+v, want nil", proj.GitHubAppStatus)
	}

	// Positive control: live MintGitHubAppTokenForProject on the same project
	// persists the error status and publishes project-updated.
	_, _, err = srv.MintGitHubAppTokenForProject(context.Background(), proj)
	if err == nil {
		t.Fatalf("expected error for live unauthorized host association, got nil")
	}
	if statusWrites.Load() != 1 || pub.count.Load() != 1 {
		t.Fatalf("live MintGitHubAppTokenForProject wrote status=%d published=%d, want 1/1", statusWrites.Load(), pub.count.Load())
	}
}
