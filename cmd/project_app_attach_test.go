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

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

type fakeAttachProjectService struct {
	hubclient.ProjectService
	binding    *hubclient.ProjectAppBinding
	dryResp    *hubclient.ProjectAppUpgradeResponse
	applyResp  *hubclient.ProjectAppUpgradeResponse
	attachReqs []*hubclient.ProjectAppAttachRequest
}

func (f *fakeAttachProjectService) GetApp(_ context.Context, _ string) (*hubclient.ProjectAppResponse, error) {
	return &hubclient.ProjectAppResponse{Binding: f.binding}, nil
}

func (f *fakeAttachProjectService) AttachApp(_ context.Context, _ string, req *hubclient.ProjectAppAttachRequest) (*hubclient.ProjectAppUpgradeResponse, error) {
	cp := *req
	f.attachReqs = append(f.attachReqs, &cp)
	if req.DryRun {
		return f.dryResp, nil
	}
	return f.applyResp, nil
}

func TestProjectAppAttach_GatesAndModes(t *testing.T) {
	if agentAllowed["project.app.attach"] {
		t.Fatal("project.app.attach must NOT be in agentAllowed (human-only)")
	}
	if !windowsAllowed["project.app.attach"] {
		t.Fatal("project.app.attach must be listed in windowsAllowed")
	}
}

func TestRunProjectAppAttach(t *testing.T) {
	const (
		digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commit = "1111111111111111111111111111111111111111"
	)

	t.Run("AlreadyBoundFailsFast", func(t *testing.T) {
		svc := &fakeAttachProjectService{
			binding: &hubclient.ProjectAppBinding{Name: "existing-app"},
		}
		err := runProjectAppAttach(context.Background(), svc, "proj-1", projectAppAttachOptions{
			SourceURL: "https://github.com/org/app",
		})
		if err == nil || !strings.Contains(err.Error(), "already bound") {
			t.Fatalf("expected already bound error, got %v", err)
		}
		if len(svc.attachReqs) != 0 {
			t.Fatalf("expected 0 AttachApp calls, got %d", len(svc.attachReqs))
		}
	})

	t.Run("DryRunOnly", func(t *testing.T) {
		svc := &fakeAttachProjectService{
			dryResp: &hubclient.ProjectAppUpgradeResponse{
				DryRun:         true,
				SnapshotDigest: digest,
				SourceCommit:   commit,
				Plan: &hubclient.ProjectAppUpgradePlan{
					Items: []hubclient.ProjectAppItemChange{
						{Kind: "template", Slug: "worker", Op: "add"},
					},
				},
			},
		}
		var out bytes.Buffer
		err := runProjectAppAttach(context.Background(), svc, "proj-1", projectAppAttachOptions{
			SourceURL: "https://github.com/org/app",
			Ref:       "v1.0.0",
			SubPath:   "apps/demo",
			DryRun:    true,
			Out:       &out,
		})
		if err != nil {
			t.Fatalf("dry-run attach: %v", err)
		}
		if len(svc.attachReqs) != 1 || !svc.attachReqs[0].DryRun {
			t.Fatalf("expected 1 dry-run request, got %+v", svc.attachReqs)
		}
		if !strings.Contains(out.String(), "Dry run (attach)") {
			t.Fatalf("unexpected dry-run output: %s", out.String())
		}
	})

	t.Run("ApplyPinsDigestAndCommitWithResolutions", func(t *testing.T) {
		svc := &fakeAttachProjectService{
			dryResp: &hubclient.ProjectAppUpgradeResponse{
				DryRun:         true,
				SnapshotDigest: digest,
				SourceCommit:   commit,
				Plan: &hubclient.ProjectAppUpgradePlan{
					ExecutableChanges: []hubclient.ProjectAppExecChange{
						{Kind: "pre_start_hook", Target: "init", Op: "add", Summary: "hook"},
					},
				},
			},
			applyResp: &hubclient.ProjectAppUpgradeResponse{
				DryRun:         false,
				SnapshotDigest: digest,
				SourceCommit:   commit,
				Binding:        &hubclient.ProjectAppBinding{Revision: 2, Name: "demo-app"},
			},
		}
		var out bytes.Buffer
		err := runProjectAppAttach(context.Background(), svc, "proj-1", projectAppAttachOptions{
			SourceURL:                    "https://github.com/org/app",
			Ref:                          "v1.0.0",
			Yes:                          true,
			AcknowledgeExecutableContent: true,
			Resolutions:                  map[string]string{"template/worker": "adopt"},
			Out:                          &out,
		})
		if err != nil {
			t.Fatalf("apply attach: %v", err)
		}
		if len(svc.attachReqs) != 2 {
			t.Fatalf("expected 2 AttachApp calls (dry-run + apply), got %d", len(svc.attachReqs))
		}
		applyReq := svc.attachReqs[1]
		if applyReq.DryRun || applyReq.ExpectedDigest != digest || applyReq.ExpectedSourceCommit != commit || !applyReq.AcknowledgeExecutableContent {
			t.Fatalf("unexpected apply request: %+v", applyReq)
		}
		if applyReq.Resolutions["template/worker"] != "adopt" {
			t.Fatalf("expected resolution propagated, got %+v", applyReq.Resolutions)
		}
		if !strings.Contains(out.String(), "Attached application") {
			t.Fatalf("unexpected apply output: %s", out.String())
		}
	})

	t.Run("InteractiveConfirmationAccepted", func(t *testing.T) {
		svc := &fakeAttachProjectService{
			dryResp: &hubclient.ProjectAppUpgradeResponse{
				DryRun:         true,
				SnapshotDigest: digest,
				SourceCommit:   commit,
				Plan:           &hubclient.ProjectAppUpgradePlan{},
			},
			applyResp: &hubclient.ProjectAppUpgradeResponse{
				SnapshotDigest: digest,
				SourceCommit:   commit,
				Binding:        &hubclient.ProjectAppBinding{Revision: 2},
			},
		}
		var out bytes.Buffer
		err := runProjectAppAttach(context.Background(), svc, "proj-1", projectAppAttachOptions{
			SourceURL: "https://github.com/org/app",
			IsTTY:     true,
			In:        strings.NewReader("y\n"),
			Out:       &out,
		})
		if err != nil {
			t.Fatalf("interactive attach: %v", err)
		}
		if len(svc.attachReqs) != 2 {
			t.Fatalf("expected 2 AttachApp calls, got %d", len(svc.attachReqs))
		}
	})

	t.Run("UnresolvedConflictsAbortBeforeApply", func(t *testing.T) {
		svc := &fakeAttachProjectService{
			dryResp: &hubclient.ProjectAppUpgradeResponse{
				DryRun:         true,
				SnapshotDigest: digest,
				Plan: &hubclient.ProjectAppUpgradePlan{
					Conflicts: []hubclient.ImportProjectBundleConflict{
						{ItemID: "template/worker", Kind: "template", Slug: "worker"},
					},
				},
			},
		}
		var out bytes.Buffer
		err := runProjectAppAttach(context.Background(), svc, "proj-1", projectAppAttachOptions{
			SourceURL: "https://github.com/org/app",
			Yes:       true,
			Out:       &out,
		})
		if err == nil || !strings.Contains(err.Error(), "unresolved conflict") {
			t.Fatalf("expected unresolved conflict error, got %v", err)
		}
		if len(svc.attachReqs) != 1 {
			t.Fatalf("expected only dry-run call, got %d", len(svc.attachReqs))
		}
	})
}
