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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func newSnapshotTestRuntime(t *testing.T, w *wireRecorder, handler http.Handler, sc config.V1SubstrateConfig) *SubstrateRuntime {
	t.Helper()
	t.Cleanup(WipeSubstrateAgentStateForTest())
	if sc.BootstrapAuth == "" {
		sc.BootstrapAuth = config.SubstrateBootstrapAuthFirstWins
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	rt := NewSubstrateRuntimeForTest(w.client(t), substrate.NewRouterClient(srv.URL), nil, sc)
	rt.healthzTimeout = 2 * time.Second
	return rt
}

var testSnapshotBootstrapAuth = bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins}

func makeValidScionTemplate(t *testing.T, atespace, name, uid, image string, sc config.V1SubstrateConfig, res *api.ResourceSpec) *ateapipb.ActorTemplate {
	t.Helper()
	tmpl, err := buildActorTemplate(atespace, name, image, sc, res, testSnapshotBootstrapAuth)
	if err != nil {
		t.Fatalf("buildActorTemplate: %v", err)
	}
	tmpl.Metadata.Uid = uid
	return tmpl
}

func TestSubstrateRuntime_SourceTag_SameAndCrossAtespace(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	sc := config.V1SubstrateConfig{
		WorkerSelector:    map[string]string{"pool": "agents"},
		EgressTrustBundle: "egress-mitm.ate.dev",
	}

	t.Run("same_atespace_fast_path", func(t *testing.T) {
		w := newWireRecorder()
		tmplName := substrateTemplateName(cfg.Image, sc, cfg.Resources, testSnapshotBootstrapAuth)
		tmpl := makeValidScionTemplate(t, projectAtespace, tmplName, "tmpl-uid-1", cfg.Image, sc, cfg.Resources)

		w.replies["CreateAtespace"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Atespace{}, nil
		}
		w.replies["GetTag"] = func(req proto.Message) (proto.Message, error) {
			r := req.(*ateapipb.GetTagRequest).GetTag()
			if r.GetAtespace() != projectAtespace || r.GetName() != "warm-main" {
				return nil, status.Error(codes.NotFound, "not found")
			}
			return &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Scope:    ateapipb.TagScope_TAG_SCOPE_ATESPACE,
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "tmpl-uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			}, nil
		}
		w.replies["GetActorTemplate"] = func(req proto.Message) (proto.Message, error) {
			r := req.(*ateapipb.GetActorTemplateRequest).GetActorTemplate()
			if r.GetAtespace() == projectAtespace && r.GetName() == tmplName {
				return proto.Clone(tmpl).(*ateapipb.ActorTemplate), nil
			}
			return nil, status.Error(codes.NotFound, "not found")
		}

		fa := newFakeActorServer(&callRecorder{})
		rt := newSnapshotTestRuntime(t, w, fa.handler(), sc)

		runCfg := cfg
		runCfg.SourceTag = "warm-main"
		id, err := rt.Run(context.Background(), runCfg)
		if err != nil {
			t.Fatalf("Run with source_tag: %v", err)
		}
		createReq := w.last(t, "CreateActor").(*ateapipb.CreateActorRequest).GetActor()
		wantID := createReq.GetMetadata().GetAtespace() + "/" + createReq.GetMetadata().GetName()
		if id != wantID || !strings.HasPrefix(createReq.GetMetadata().GetName(), "scion-") {
			t.Fatalf("id = %q, createReq = %q, want %s/scion-<uuid>", id, wantID, projectAtespace)
		}
		if createReq.GetSourceTag().GetAtespace() != projectAtespace || createReq.GetSourceTag().GetName() != "warm-main" {
			t.Fatalf("CreateActor.SourceTag = %v, want %s/warm-main", createReq.GetSourceTag(), projectAtespace)
		}
		if createReq.GetActorTemplate().GetAtespace() != projectAtespace || createReq.GetActorTemplate().GetName() != tmplName {
			t.Fatalf("CreateActor.ActorTemplate = %v, want %s/%s", createReq.GetActorTemplate(), projectAtespace, tmplName)
		}
		for _, m := range w.methods() {
			if m == "CreateActorTemplate" {
				t.Fatal("CreateActorTemplate must not be called when forking from an existing source_tag")
			}
		}
	})

	t.Run("cross_atespace_published_via_list_fallback", func(t *testing.T) {
		w := newWireRecorder()
		sharedAtespace := "shared-warm-pool"
		// Simulate a matching template stored under a different name (resolved
		// via ListActorTemplates UID match).
		tmpl := makeValidScionTemplate(t, sharedAtespace, "scion-otherhash", "tmpl-uid-shared", cfg.Image, sc, cfg.Resources)

		w.replies["CreateAtespace"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Atespace{}, nil
		}
		w.replies["GetTag"] = func(req proto.Message) (proto.Message, error) {
			return &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: sharedAtespace, Name: "base-repo"},
				Scope:    ateapipb.TagScope_TAG_SCOPE_PUBLISHED,
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "tmpl-uid-shared",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			}, nil
		}
		w.replies["ListActorTemplates"] = func(req proto.Message) (proto.Message, error) {
			if req.(*ateapipb.ListActorTemplatesRequest).GetAtespace() != sharedAtespace {
				return &ateapipb.ListActorTemplatesResponse{}, nil
			}
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{proto.Clone(tmpl).(*ateapipb.ActorTemplate)},
			}, nil
		}

		fa := newFakeActorServer(&callRecorder{})
		// Exercise runtime-default SourceTag fallback when cfg.SourceTag is empty.
		scWithDefault := sc
		scWithDefault.SourceTag = sharedAtespace + "/base-repo"
		rt := newSnapshotTestRuntime(t, w, fa.handler(), scWithDefault)

		if _, err := rt.Run(context.Background(), cfg); err != nil {
			t.Fatalf("Run with cross-atespace published source_tag: %v", err)
		}
		createReq := w.last(t, "CreateActor").(*ateapipb.CreateActorRequest).GetActor()
		if createReq.GetSourceTag().GetAtespace() != sharedAtespace || createReq.GetSourceTag().GetName() != "base-repo" {
			t.Fatalf("CreateActor.SourceTag = %v, want %s/base-repo", createReq.GetSourceTag(), sharedAtespace)
		}
		if createReq.GetActorTemplate().GetAtespace() != sharedAtespace || createReq.GetActorTemplate().GetName() != "scion-otherhash" {
			t.Fatalf("CreateActor.ActorTemplate = %v, want %s/scion-otherhash", createReq.GetActorTemplate(), sharedAtespace)
		}
	})
}

func TestSubstrateRuntime_SourceTag_RejectsInvalidAndUnsafeTags(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	sc := config.V1SubstrateConfig{WorkerSelector: map[string]string{"pool": "agents"}}
	tmplName := substrateTemplateName(cfg.Image, sc, cfg.Resources, testSnapshotBootstrapAuth)

	cases := []struct {
		name       string
		sourceTag  string
		tagResp    *ateapipb.Tag
		tagErr     error
		mutateTmpl func(*ateapipb.ActorTemplate)
		wantErrSub string
		wantIs     error
	}{
		{
			name:       "not_found",
			sourceTag:  "missing-tag",
			tagErr:     status.Error(codes.NotFound, "not found"),
			wantErrSub: "snapshot tag not found",
			wantIs:     ErrTagNotFound,
		},
		{
			name:      "deleting_tag",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{
					Atespace:   projectAtespace,
					Name:       "warm-main",
					DeleteTime: timestamppb.Now(),
				},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			wantErrSub: "being deleted",
		},
		{
			name:      "cross_atespace_private_rejected",
			sourceTag: "other-project/warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: "other-project", Name: "warm-main"},
				Scope:    ateapipb.TagScope_TAG_SCOPE_ATESPACE,
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			wantErrSub: "TAG_SCOPE_PUBLISHED",
		},
		{
			name:      "incomplete_snapshot",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING}},
				},
			},
			wantErrSub: "not completed",
		},
		{
			name:      "rogue_image_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].Image = "evil.example.com/rogue@sha256:" + strings.Repeat("b", 64)
			},
			wantErrSub: "does not match configured image",
		},
		{
			name:      "rogue_command_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].Command = []string{"/bin/sh", "-c", "steal"}
			},
			wantErrSub: "container command",
		},
		{
			name:      "rogue_env_ld_preload_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].Env = []*ateapipb.EnvVar{{Name: "LD_PRELOAD", Value: "/tmp/evil.so"}}
			},
			wantErrSub: "container env",
		},
		{
			name:      "mismatched_worker_selector_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.WorkerSelector = &ateapipb.Selector{MatchLabels: map[string]string{"pool": "wrong"}}
			},
			wantErrSub: "worker_selector mismatch",
		},
		{
			name:      "unexpected_volume_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Volumes = append(tmpl.Volumes, &ateapipb.Volume{Name: "sneaky"})
			},
			wantErrSub: "unexpected volume",
		},
		{
			name:      "unexpected_volume_mount_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].VolumeMounts = append(tmpl.Containers[0].VolumeMounts, &ateapipb.VolumeMount{
					Name:      "workspace",
					MountPath: "/usr/local/bin",
				})
			},
			wantErrSub: "volume_mounts",
		},
		{
			name:      "unexpected_capability_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].SecurityContext.Capabilities.Add = append(
					tmpl.Containers[0].SecurityContext.Capabilities.Add, "SYS_CHROOT",
				)
			},
			wantErrSub: "unexpected container capability",
		},
		{
			name:      "attacker_snapshot_storage_location_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.SnapshotConfig.StorageLocation = "gs://attacker-bucket/exfil"
			},
			wantErrSub: "snapshot_config.storage_location",
		},
		{
			name:      "downgraded_snapshot_fidelity_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.SnapshotConfig.PreferredFidelity = ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS
			},
			wantErrSub: "snapshot_config.preferred_fidelity",
		},
		{
			name:      "inflated_resources_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Resources.Limits.CpuMillicores = 32000
			},
			wantErrSub: "template resources",
		},
		{
			name:      "rogue_wakeup_probe_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].WakeupProbe = nil
			},
			wantErrSub: "wakeup_probe",
		},
		{
			name:      "capabilities_drop_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Containers[0].SecurityContext.Capabilities.Drop = []string{"ALL"}
			},
			wantErrSub: "capabilities.drop",
		},
		{
			name:      "workspace_volume_sibling_union_field_rejected",
			sourceTag: "warm-main",
			tagResp: &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-main"},
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "uid-1",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			},
			mutateTmpl: func(tmpl *ateapipb.ActorTemplate) {
				tmpl.Volumes[0].External = &ateapipb.ExternalVolumeSource{}
			},
			wantErrSub: "exclusively DurableDir",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWireRecorder()
			w.replies["CreateAtespace"] = func(proto.Message) (proto.Message, error) {
				return &ateapipb.Atespace{}, nil
			}
			w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
				if tc.tagErr != nil {
					return nil, tc.tagErr
				}
				return proto.Clone(tc.tagResp).(*ateapipb.Tag), nil
			}
			tmpl := makeValidScionTemplate(t, projectAtespace, tmplName, "uid-1", cfg.Image, sc, cfg.Resources)
			if tc.mutateTmpl != nil {
				tc.mutateTmpl(tmpl)
			}
			w.replies["GetActorTemplate"] = func(proto.Message) (proto.Message, error) {
				return proto.Clone(tmpl).(*ateapipb.ActorTemplate), nil
			}

			fa := newFakeActorServer(&callRecorder{})
			rt := newSnapshotTestRuntime(t, w, fa.handler(), sc)

			runCfg := cfg
			runCfg.SourceTag = tc.sourceTag
			_, err := rt.Run(context.Background(), runCfg)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantIs)
			}
			for _, m := range w.methods() {
				if m == "CreateActor" {
					t.Fatal("CreateActor must not be called when source_tag verification fails")
				}
			}
		})
	}
}

func TestSubstrateRuntime_SourceTag_FailsFastOnUnpreparedRunningTag(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	sc := config.V1SubstrateConfig{}
	tmplName := substrateTemplateName(cfg.Image, sc, cfg.Resources, testSnapshotBootstrapAuth)
	tmpl := makeValidScionTemplate(t, projectAtespace, tmplName, "uid-1", cfg.Image, sc, cfg.Resources)

	w := newWireRecorder()
	w.replies["CreateAtespace"] = func(proto.Message) (proto.Message, error) { return &ateapipb.Atespace{}, nil }
	w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.Tag{
			Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "unprepared"},
			Status: &ateapipb.TagStatus{
				ActorTemplateUid: "uid-1",
				Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
			},
		}, nil
	}
	w.replies["GetActorTemplate"] = func(proto.Message) (proto.Message, error) {
		return proto.Clone(tmpl).(*ateapipb.ActorTemplate), nil
	}
	w.replies["DeleteActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.EgressPolicy{}, nil
	}
	w.replies["DeleteActor"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.Actor{}, nil
	}

	fa := newFakeActorServer(&callRecorder{})
	fa.healthzState = healthzRunning // unprepared memory snapshot woke already running!
	rt := newSnapshotTestRuntime(t, w, fa.handler(), sc)

	runCfg := cfg
	runCfg.SourceTag = "unprepared"
	_, err := rt.Run(context.Background(), runCfg)
	if err == nil || !strings.Contains(err.Error(), "woke in control-server state") {
		t.Fatalf("err = %v, want fast-fail state mismatch error", err)
	}
	// Verify cleanup deleted the actor.
	if !strings.Contains(strings.Join(w.methods(), ","), "DeleteActor") {
		t.Fatalf("expected DeleteActor cleanup, methods = %v", w.methods())
	}
}

func TestSubstrateRuntime_CreateTag_PrepareSuspendAndTag(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	actorID := projectAtespace + "/" + cfg.Name

	var mu sync.Mutex
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	healthzState := healthzRunning
	var gotPrepareAuth string
	prepareCount := 0
	tagPolls := 0

	mux := http.NewServeMux()
	mux.HandleFunc(substrateHealthzPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := healthzState
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(healthzResponse{State: st})
	})
	mux.HandleFunc(substratePrepareSnapshotPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPrepareAuth = r.Header.Get("Authorization")
		prepareCount++
		healthzState = healthzAwaitingBootstrap
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(prepareSnapshotResponse{State: healthzAwaitingBootstrap})
	})

	w := newWireRecorder()
	w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
		mu.Lock()
		st := actorState
		mu.Unlock()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: st},
		}, nil
	}
	w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
		mu.Lock()
		actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		mu.Unlock()
		return &ateapipb.SuspendActorResponse{
			Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}},
		}, nil
	}
	createdTags := map[string]bool{}
	w.replies["CreateTag"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.CreateTagRequest)
		if r.GetTag().GetSourceActor().GetAtespace() != projectAtespace || r.GetTag().GetSourceActor().GetName() != cfg.Name {
			return nil, status.Errorf(codes.InvalidArgument, "unexpected source_actor: %v", r.GetTag().GetSourceActor())
		}
		mu.Lock()
		createdTags[r.GetTag().GetMetadata().GetName()] = true
		mu.Unlock()
		return &ateapipb.Tag{
			Metadata:    proto.Clone(r.GetTag().GetMetadata()).(*ateapipb.ResourceMetadata),
			Scope:       r.GetTag().GetScope(),
			SourceActor: proto.Clone(r.GetTag().GetSourceActor()).(*ateapipb.ObjectRef),
			Status: &ateapipb.TagStatus{
				ActorTemplateUid: "tmpl-uid-1",
				Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_PENDING}},
			},
		}, nil
	}
	w.replies["GetTag"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.GetTagRequest).GetTag()
		mu.Lock()
		exists := createdTags[r.GetName()]
		mu.Unlock()
		if !exists {
			return nil, status.Error(codes.NotFound, "tag not found yet")
		}
		tagPolls++
		return &ateapipb.Tag{
			Metadata: &ateapipb.ResourceMetadata{Atespace: r.GetAtespace(), Name: r.GetName()},
			Scope:    ateapipb.TagScope_TAG_SCOPE_PUBLISHED,
			Status: &ateapipb.TagStatus{
				ActorTemplateUid: "tmpl-uid-1",
				Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
			},
		}, nil
	}

	rt := newSnapshotTestRuntime(t, w, mux, config.V1SubstrateConfig{})
	cfgWithRun := cfg
	cfgWithRun.Labels = map[string]string{api.LabelRunID: "run-1"}
	recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "secret-control-tok", cfgWithRun)

	// RunID mismatch fails before any prepare/suspend/tag.
	_, err := rt.CreateTag(context.Background(), RunRef{ID: actorID, RunID: "run-stale"}, CreateSnapshotTagOptions{Name: "warm-v1"})
	if !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("stale RunID err = %v, want ErrRunMismatch", err)
	}
	if prepareCount != 0 {
		t.Fatalf("prepareCount = %d on stale RunID, want 0", prepareCount)
	}

	// Happy path: prepare -> suspend -> CreateTag -> poll COMPLETED.
	info, err := rt.CreateTag(context.Background(), RunRef{ID: actorID, RunID: "run-1"}, CreateSnapshotTagOptions{
		Name:      "warm-v1",
		Published: true,
	})
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if gotPrepareAuth != "Bearer secret-control-tok" {
		t.Fatalf("prepare-snapshot Authorization = %q, want Bearer secret-control-tok", gotPrepareAuth)
	}
	if prepareCount != 1 || tagPolls != 1 {
		t.Fatalf("prepareCount=%d tagPolls=%d, want 1, 1", prepareCount, tagPolls)
	}
	if info.Atespace != projectAtespace || info.Name != "warm-v1" || !info.Published {
		t.Fatalf("unexpected SnapshotTagInfo: %+v", info)
	}

	// Second CreateTag on the SAME already-prepared suspended actor must NOT wake or re-prepare it.
	_, err = rt.CreateTag(context.Background(), RunRef{ID: actorID, RunID: "run-1"}, CreateSnapshotTagOptions{Name: "warm-v2"})
	if err != nil {
		t.Fatalf("second CreateTag on prepared suspended actor: %v", err)
	}
	if prepareCount != 1 {
		t.Fatalf("prepareCount after second tag on prepared suspended actor = %d, want 1", prepareCount)
	}

	// Resuming the tagged, prepared actor (whose cached control token was
	// dropped after prepare-snapshot) must succeed by re-bootstrapping it and
	// minting a fresh control token (P0-1 regression test).
	var rebootstrapTok string
	mux.HandleFunc(substrateBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		var req bootstrapRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		rebootstrapTok = req.ControlToken
		healthzState = healthzRunning
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
		mu.Lock()
		actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
		mu.Unlock()
		return &ateapipb.ResumeActorResponse{
			Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}},
		}, nil
	}
	resumeCfg := cfgWithRun
	resumeCfg.Resume = true
	if _, err := rt.Run(context.Background(), resumeCfg); err != nil {
		t.Fatalf("Run(Resume: true) after CreateTag failed: %v", err)
	}
	if rebootstrapTok == "" || rebootstrapTok == "secret-control-tok" {
		t.Fatalf("expected fresh re-bootstrapped control token, got %q", rebootstrapTok)
	}
	if got, _ := rt.controlTokenFor(actorID); got != rebootstrapTok {
		t.Fatalf("cached control token = %q, want %q", got, rebootstrapTok)
	}
	if rt.isActorPrepared(fakeActorUID) {
		t.Fatal("expected prepared flag to clear after successful re-bootstrap")
	}
}

func TestSubstrateRuntime_CreateTag_WakesUnpreparedSuspendedActorAndMapsErrors(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	actorID := projectAtespace + "/" + cfg.Name

	t.Run("wakes_unprepared_suspended_actor", func(t *testing.T) {
		actorState := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		prepared := false

		mux := http.NewServeMux()
		mux.HandleFunc(substrateHealthzPath, func(w http.ResponseWriter, r *http.Request) {
			st := healthzRunning
			if prepared {
				st = healthzAwaitingBootstrap
			}
			_ = json.NewEncoder(w).Encode(healthzResponse{State: st})
		})
		mux.HandleFunc(substratePrepareSnapshotPath, func(w http.ResponseWriter, r *http.Request) {
			prepared = true
			_ = json.NewEncoder(w).Encode(prepareSnapshotResponse{State: healthzAwaitingBootstrap})
		})

		w := newWireRecorder()
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}},
			}, nil
		}
		w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			return &ateapipb.SuspendActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}},
			}, nil
		}
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "not found")
		}
		w.replies["CreateTag"] = func(req proto.Message) (proto.Message, error) {
			if actorState != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
				return nil, status.Error(codes.FailedPrecondition, "actor must be suspended")
			}
			r := req.(*ateapipb.CreateTagRequest)
			return &ateapipb.Tag{
				Metadata: r.GetTag().GetMetadata(),
				Scope:    r.GetTag().GetScope(),
				Status: &ateapipb.TagStatus{
					Snapshot: &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			}, nil
		}

		rt := newSnapshotTestRuntime(t, w, mux, config.V1SubstrateConfig{})
		recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "tok-1", cfg)

		if _, err := rt.CreateTag(context.Background(), RunRef{ID: actorID}, CreateSnapshotTagOptions{Name: "warm-unprep"}); err != nil {
			t.Fatalf("CreateTag: %v", err)
		}
		if !prepared {
			t.Fatal("expected unprepared suspended actor to be resumed and prepared before CreateTag")
		}
		methods := strings.Join(w.methods(), ",")
		if !strings.Contains(methods, "ResumeActor") || !strings.Contains(methods, "SuspendActor") || !strings.Contains(methods, "CreateTag") {
			t.Fatalf("unexpected RPC sequence: %s", methods)
		}
	})

	t.Run("old_image_404_on_prepare_snapshot", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(substrateHealthzPath, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzRunning})
		})
		mux.HandleFunc(substratePrepareSnapshotPath, func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		w := newWireRecorder()
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "not found")
		}
		rt := newSnapshotTestRuntime(t, w, mux, config.V1SubstrateConfig{})
		recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "tok-old", cfg)

		_, err := rt.CreateTag(context.Background(), RunRef{ID: actorID}, CreateSnapshotTagOptions{Name: "warm-old"})
		if !errors.Is(err, errPrepareSnapshotUnsupported) {
			t.Fatalf("err = %v, want errPrepareSnapshotUnsupported", err)
		}
	})

	t.Run("woken_suspended_actor_resuspended_on_prepare_failure", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc(substrateHealthzPath, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzRunning})
		})
		mux.HandleFunc(substratePrepareSnapshotPath, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		w := newWireRecorder()
		actorState := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{
					Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
					Status:   &ateapipb.ActorStatus{State: actorState},
				},
			}, nil
		}
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "not found")
		}
		rt := newSnapshotTestRuntime(t, w, mux, config.V1SubstrateConfig{})
		recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "tok-fail", cfg)

		if _, err := rt.CreateTag(context.Background(), RunRef{ID: actorID}, CreateSnapshotTagOptions{Name: "warm-fail"}); err == nil {
			t.Fatal("expected prepare failure")
		}
		methods := strings.Join(w.methods(), ",")
		if !strings.Contains(methods, "ResumeActor") || !strings.Contains(methods, "SuspendActor") {
			t.Fatalf("expected SuspendActor best-effort rollback after waking suspended actor; methods = %s", methods)
		}
	})

	t.Run("already_exists_precheck_avoids_quiesce_and_suspend", func(t *testing.T) {
		prepareCalled := false
		mux := http.NewServeMux()
		mux.HandleFunc(substratePrepareSnapshotPath, func(w http.ResponseWriter, r *http.Request) {
			prepareCalled = true
		})
		w := newWireRecorder()
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Tag{Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "dup"}}, nil
		}
		rt := newSnapshotTestRuntime(t, w, mux, config.V1SubstrateConfig{})
		recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "tok-live", cfg)

		_, err := rt.CreateTag(context.Background(), RunRef{ID: actorID}, CreateSnapshotTagOptions{Name: "dup"})
		if !errors.Is(err, ErrTagAlreadyExists) {
			t.Fatalf("err = %v, want ErrTagAlreadyExists", err)
		}
		if prepareCalled {
			t.Fatal("prepare-snapshot must not be called when tag already exists")
		}
		if strings.Contains(strings.Join(w.methods(), ","), "SuspendActor") {
			t.Fatalf("SuspendActor must not be called when tag already exists; methods = %v", w.methods())
		}
	})

	t.Run("already_exists_mapped", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "not found")
		}
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}
		w.replies["CreateTag"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.AlreadyExists, "duplicate")
		}
		rt := newSnapshotTestRuntime(t, w, http.NewServeMux(), config.V1SubstrateConfig{})
		_, err := rt.CreateTag(context.Background(), RunRef{ID: actorID}, CreateSnapshotTagOptions{Name: "dup", SkipPrepare: true})
		if !errors.Is(err, ErrTagAlreadyExists) {
			t.Fatalf("err = %v, want ErrTagAlreadyExists", err)
		}
	})
}

func TestSubstrateRuntime_GetListDeleteTags(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	w := newWireRecorder()
	w.replies["GetTag"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.GetTagRequest).GetTag()
		meta := &ateapipb.ResourceMetadata{Atespace: r.GetAtespace(), Name: r.GetName()}
		if r.GetAtespace() == "other-ns" && r.GetName() == "priv" {
			return &ateapipb.Tag{
				Metadata: meta,
				Scope:    ateapipb.TagScope_TAG_SCOPE_ATESPACE,
			}, nil
		}
		return &ateapipb.Tag{
			Metadata: meta,
			Scope:    ateapipb.TagScope_TAG_SCOPE_PUBLISHED,
			Status: &ateapipb.TagStatus{
				ActorTemplateUid: "tmpl-1",
				Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
			},
		}, nil
	}
	w.replies["ListTags"] = func(req proto.Message) (proto.Message, error) {
		return &ateapipb.ListTagsResponse{
			Tags: []*ateapipb.Tag{
				{Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "t1"}},
				{Metadata: &ateapipb.ResourceMetadata{Atespace: "foreign-ns", Name: "t2"}},
			},
		}, nil
	}
	w.replies["DeleteTag"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.DeleteTagRequest).GetTag()
		if r.GetName() == "missing" {
			return nil, status.Error(codes.NotFound, "not found")
		}
		return &ateapipb.Tag{Metadata: &ateapipb.ResourceMetadata{Atespace: r.GetAtespace(), Name: r.GetName()}}, nil
	}

	rt := newSnapshotTestRuntime(t, w, http.NewServeMux(), config.V1SubstrateConfig{})

	// Cross-atespace private tag hidden as ErrTagNotFound.
	if _, err := rt.GetTag(context.Background(), cfg.ProjectID, "other-ns/priv"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("cross-atespace private GetTag err = %v, want ErrTagNotFound", err)
	}
	// Cross-atespace published tag readable.
	got, err := rt.GetTag(context.Background(), cfg.ProjectID, "other-ns/pub")
	if err != nil || !got.Published || got.Atespace != "other-ns" {
		t.Fatalf("cross-atespace published GetTag = (%+v, %v)", got, err)
	}
	// ListTags scoped strictly to project atespace.
	tags, err := rt.ListTags(context.Background(), cfg.ProjectID)
	if err != nil || len(tags) != 1 || tags[0].Name != "t1" {
		t.Fatalf("ListTags = (%+v, %v), want [t1]", tags, err)
	}
	// DeleteTag rejects cross-atespace ref.
	if err := rt.DeleteTag(context.Background(), cfg.ProjectID, "other-ns/pub"); err == nil {
		t.Fatal("DeleteTag accepted cross-atespace ref, want error")
	}
	// DeleteTag NotFound mapped.
	if err := rt.DeleteTag(context.Background(), cfg.ProjectID, "missing"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("DeleteTag missing err = %v, want ErrTagNotFound", err)
	}
	if err := rt.DeleteTag(context.Background(), cfg.ProjectID, "t1"); err != nil {
		t.Fatalf("DeleteTag t1: %v", err)
	}
}

func TestSubstrateRuntime_Revert_PollingPreconditionAndResume(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	actorID := projectAtespace + "/" + cfg.Name

	t.Run("revert_polling_then_rebootstrap_resume", func(t *testing.T) {
		actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
		revertPolls := 0

		fa := newFakeActorServer(&callRecorder{})
		fa.healthzState = healthzAwaitingBootstrap // reverted back to clean prepared tag

		w := newWireRecorder()
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			if actorState == ateapipb.ActorState_ACTOR_STATE_REVERTING {
				revertPolls++
				if revertPolls >= 2 {
					actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
				}
			}
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: cfg.Name, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		w.replies["RevertActor"] = func(proto.Message) (proto.Message, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_REVERTING
			return &ateapipb.RevertActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}},
			}, nil
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}},
			}, nil
		}

		rt := newSnapshotTestRuntime(t, w, fa.handler(), config.V1SubstrateConfig{})
		cfgWithLabels := cfg
		cfgWithLabels.Labels = map[string]string{
			api.LabelAgentID: "agent-1",
			api.LabelRunID:   "run-1",
		}
		recordSubstrateAgentStateForTest(rt, actorID, fakeActorUID, "old-token", cfgWithLabels)

		// RunID mismatch rejected before RevertActor.
		if err := rt.Revert(context.Background(), RunRef{ID: actorID, RunID: "run-wrong"}); !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("stale RunID Revert err = %v, want ErrRunMismatch", err)
		}

		// Revert polls through REVERTING -> SUSPENDED.
		if err := rt.Revert(context.Background(), RunRef{ID: actorID, RunID: "run-1"}); err != nil {
			t.Fatalf("Revert: %v", err)
		}
		if revertPolls < 2 || actorState != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			t.Fatalf("revertPolls=%d state=%s, want >=2 & SUSPENDED", revertPolls, actorState)
		}

		// Subsequent Run(Resume: true) cleanly re-bootstraps with a fresh control token.
		resumeCfg := cfgWithLabels
		resumeCfg.Resume = true
		id, err := rt.Run(context.Background(), resumeCfg)
		if err != nil {
			t.Fatalf("Run(Resume: true) after Revert: %v", err)
		}
		if id != actorID {
			t.Fatalf("id = %q, want %q", id, actorID)
		}
		if fa.lastBootstrap == nil || fa.lastBootstrap.ControlToken == "" || fa.lastBootstrap.ControlToken == "old-token" {
			t.Fatalf("expected fresh bootstrap control token after revert+resume, got %+v", fa.lastBootstrap)
		}
	})

	t.Run("failed_precondition_and_not_found", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["RevertActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.FailedPrecondition, "no node-local snapshot")
		}
		rt := newSnapshotTestRuntime(t, w, http.NewServeMux(), config.V1SubstrateConfig{})
		if err := rt.Revert(context.Background(), RunRef{ID: actorID}); !errors.Is(err, ErrRevertPrecondition) {
			t.Fatalf("err = %v, want ErrRevertPrecondition", err)
		}

		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "gone")
		}
		if err := rt.Revert(context.Background(), RunRef{ID: actorID}); !errors.Is(err, ErrSnapshotTargetGone) {
			t.Fatalf("err = %v, want ErrSnapshotTargetGone", err)
		}
	})
}

func TestAsSnapshotTaggerAndAsReverter(t *testing.T) {
	if _, ok := AsSnapshotTagger(nil); ok {
		t.Fatal("AsSnapshotTagger(nil) = true, want false")
	}
	if _, ok := AsReverter(nil); ok {
		t.Fatal("AsReverter(nil) = true, want false")
	}
	rt := &SubstrateRuntime{}
	if _, ok := AsSnapshotTagger(rt); !ok {
		t.Fatal("AsSnapshotTagger(*SubstrateRuntime) = false, want true")
	}
	if _, ok := AsReverter(rt); !ok {
		t.Fatal("AsReverter(*SubstrateRuntime) = false, want true")
	}
}

func TestSubstrateRuntime_SourceTag_BrokerModeExperimentGateOnRuntimeFallback(t *testing.T) {
	cfg := testSubstrateRunConfig()
	projectAtespace := substrateAtespaceName(cfg.ProjectID)
	sc := config.V1SubstrateConfig{
		WorkerSelector: map[string]string{"pool": "agents"},
		SourceTag:      "warm-from-runtime-cfg",
	}

	makeRuntime := func(t *testing.T) (*SubstrateRuntime, *wireRecorder) {
		t.Helper()
		w := newWireRecorder()
		tmplName := substrateTemplateName(cfg.Image, sc, cfg.Resources, testSnapshotBootstrapAuth)
		tmpl := makeValidScionTemplate(t, projectAtespace, tmplName, "tmpl-uid-fb", cfg.Image, sc, cfg.Resources)
		w.replies["CreateAtespace"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Atespace{}, nil
		}
		w.replies["GetTag"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Tag{
				Metadata: &ateapipb.ResourceMetadata{Atespace: projectAtespace, Name: "warm-from-runtime-cfg"},
				Scope:    ateapipb.TagScope_TAG_SCOPE_ATESPACE,
				Status: &ateapipb.TagStatus{
					ActorTemplateUid: "tmpl-uid-fb",
					Snapshot:         &ateapipb.Snapshot{DurableSnapshot: &ateapipb.SnapshotStorage{State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED}},
				},
			}, nil
		}
		w.replies["GetActorTemplate"] = func(proto.Message) (proto.Message, error) {
			return proto.Clone(tmpl).(*ateapipb.ActorTemplate), nil
		}
		fa := newFakeActorServer(&callRecorder{})
		return newSnapshotTestRuntime(t, w, fa.handler(), sc), w
	}

	t.Run("broker_mode_experiment_off_rejects_runtime_fallback", func(t *testing.T) {
		rt, w := makeRuntime(t)
		ctx := api.ContextWithBrokerMode(context.Background())
		if _, err := rt.Run(ctx, cfg); err == nil || !strings.Contains(err.Error(), experiments.SubstrateSnapshots) {
			t.Fatalf("Run() err = %v, want %s experiment error", err, experiments.SubstrateSnapshots)
		}
		for _, m := range w.methods() {
			if m == "GetTag" || m == "CreateActor" {
				t.Fatalf("expected fail-fast before %s, recorded methods = %v", m, w.methods())
			}
		}
	})

	t.Run("broker_mode_experiment_on_allows_runtime_fallback", func(t *testing.T) {
		rt, w := makeRuntime(t)
		ctx := api.ContextWithBrokerMode(context.Background())
		ctx = api.ContextWithHubAgentDefaults(ctx, &api.HubAgentDefaults{
			Experiments: []string{experiments.SubstrateSnapshots},
		})
		if _, err := rt.Run(ctx, cfg); err != nil {
			t.Fatalf("Run() with experiment enabled: %v", err)
		}
		_ = w.last(t, "CreateActor")
	})
}
