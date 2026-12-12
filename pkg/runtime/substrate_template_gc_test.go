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
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func gcReadyTemplate(atespace, name, uid string, created time.Time) *ateapipb.ActorTemplate {
	return &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   atespace,
			Name:       name,
			Uid:        uid,
			CreateTime: timestamppb.New(created),
			UpdateTime: timestamppb.New(created),
		},
		Status: &ateapipb.ActorTemplateStatus{
			GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
				GoldenTag: &ateapipb.ObjectRef{
					Atespace: "ate-golden",
					Name:     "golden-" + name,
				},
			},
		},
	}
}

func newTemplateGCHarness(t *testing.T, sc config.V1SubstrateConfig, now time.Time) (*SubstrateRuntime, *fakeControlClient, *[]*ateapipb.DeleteActorTemplateRequest) {
	t.Helper()
	resetSubstrateAgentStateForTest(t)

	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	var mu sync.Mutex
	var deleted []*ateapipb.DeleteActorTemplateRequest
	fc.deleteActorTemplate = func(req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		mu.Lock()
		deleted = append(deleted, req)
		mu.Unlock()
		return &ateapipb.ActorTemplate{}, nil
	}

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient("https://router.invalid"), nil, sc)
	rt.now = func() time.Time { return now }
	return rt, fc, &deleted
}

func deletedTemplateKeys(reqs []*ateapipb.DeleteActorTemplateRequest) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.GetActorTemplate().GetAtespace()+"/"+r.GetActorTemplate().GetName())
	}
	return out
}

func TestSubstrateTemplateGC_TTLEvictionAndIdleRefresh(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("evicts stale and keeps fresh or recently used", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL: "24h",
		}, now)

		stale := gcReadyTemplate("scion-p1", "scion-stale0000001", "uid-stale", now.Add(-30*time.Hour))
		refreshed := gcReadyTemplate("scion-p1", "scion-refresh00002", "uid-refresh", now.Add(-30*time.Hour))
		fresh := gcReadyTemplate("scion-p1", "scion-fresh0000003", "uid-fresh", now.Add(-2*time.Hour))

		// Simulate recent Run usage of refreshed 1 hour ago: TTL must measure
		// idle time from lastUsed, not CreateTime alone.
		rel := acquireSubstrateTemplateUse(rt.APIEndpoint(), "scion-p1", "scion-refresh00002", now.Add(-1*time.Hour))
		rel(now.Add(-1 * time.Hour))

		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{ActorTemplates: []*ateapipb.ActorTemplate{stale, refreshed, fresh}}, nil
		}

		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		if res.Scanned != 3 || res.Deleted != 1 || res.SkippedFresh != 2 || res.Failed != 0 {
			t.Fatalf("result = %+v, want Scanned=3 Deleted=1 SkippedFresh=2 Failed=0", res)
		}
		if got := deletedTemplateKeys(*deleted); !slices.Equal(got, []string{"scion-p1/scion-stale0000001"}) {
			t.Errorf("deleted = %v, want [scion-p1/scion-stale0000001]", got)
		}
		if (*deleted)[0].GetOptions().GetUid() != "uid-stale" {
			t.Errorf("delete UID precondition = %q, want uid-stale", (*deleted)[0].GetOptions().GetUid())
		}
	})

	t.Run("ttl=0s and max_count=0 is a no-op without listing", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL:      "0s",
			TemplateGCMaxCount: 0,
		}, now)
		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			t.Fatal("ListActorTemplates must not be called when both TTL and MaxCount are disabled")
			return nil, nil
		}
		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil || res != (TemplateGCResult{}) || len(*deleted) != 0 {
			t.Fatalf("CollectUnusedTemplates() = (%+v, %v), deleted=%d; want zero no-op", res, err, len(*deleted))
		}
	})
}

func TestSubstrateTemplateGC_PerAtespaceLRU(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
		TemplateGCTTL:      "0s", // disable TTL so only LRU acts
		TemplateGCMaxCount: 2,
	}, now)

	// Atespace p1 has 4 templates: oldest (t1) is referenced by a running actor,
	// so LRU must evict t2 and t3 (keeping referenced t1 + newest t4 = 2 total).
	// Atespace p2 has 3 unreferenced templates with equal timestamps on t5/t6:
	// deterministic tie-break by name evicts t5 first.
	t1 := gcReadyTemplate("scion-p1", "scion-t1", "u1", now.Add(-4*time.Hour))
	t2 := gcReadyTemplate("scion-p1", "scion-t2", "u2", now.Add(-3*time.Hour))
	t3 := gcReadyTemplate("scion-p1", "scion-t3", "u3", now.Add(-2*time.Hour))
	t4 := gcReadyTemplate("scion-p1", "scion-t4", "u4", now.Add(-1*time.Hour))
	t5 := gcReadyTemplate("scion-p2", "scion-a5", "u5", now.Add(-3*time.Hour))
	t6 := gcReadyTemplate("scion-p2", "scion-b6", "u6", now.Add(-3*time.Hour))
	t7 := gcReadyTemplate("scion-p2", "scion-c7", "u7", now.Add(-1*time.Hour))

	fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{t1, t2, t3, t4, t5, t6, t7},
		}, nil
	}
	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{{
				Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "a1", Uid: "act-1"},
				ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-t1"},
				Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}},
		}, nil
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	want := []string{"scion-p1/scion-t2", "scion-p1/scion-t3", "scion-p2/scion-a5"}
	if got := deletedTemplateKeys(*deleted); !slices.Equal(got, want) {
		t.Errorf("LRU deleted = %v, want %v", got, want)
	}
	if res.SkippedReferenced != 1 || res.Deleted != 3 {
		t.Errorf("result = %+v, want SkippedReferenced=1 Deleted=3", res)
	}
}

func TestSubstrateTemplateGC_SkipsAllReferencesAndEvictsOwnGoldenTagOnly(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
		TemplateGCTTL: "1h",
	}, now)

	tRunning := gcReadyTemplate("scion-p1", "scion-running", "u-run", old)
	tSuspended := gcReadyTemplate("scion-p1", "scion-suspended", "u-susp", old)
	tCrashed := gcReadyTemplate("scion-p1", "scion-crashed", "u-crash", old)
	tSnapshot := gcReadyTemplate("scion-p1", "scion-snapref", "u-snap", old)
	tSourceTag := gcReadyTemplate("scion-p1", "scion-srctag", "u-src", old)
	tExtTag := gcReadyTemplate("scion-p1", "scion-exttag", "u-ext", old)
	tSnapTag := gcReadyTemplate("scion-p1", "scion-snaptag", "u-stag", old)
	tUnused := gcReadyTemplate("scion-p1", "scion-unused", "u-unused", old)
	tUnknownTagAtespace := gcReadyTemplate("scion-p2", "scion-blocked", "u-blk", old)

	fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{
				tRunning, tSuspended, tCrashed, tSnapshot, tSourceTag, tExtTag, tSnapTag, tUnused, tUnknownTagAtespace,
			},
		}, nil
	}
	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "a-run"},
					ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-running"},
					Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
				},
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "a-susp"},
					ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-suspended"},
					Status: &ateapipb.ActorStatus{
						State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
						Snapshots: []*ateapipb.Snapshot{
							{ActorTemplateUid: "u-snap"},
						},
					},
				},
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "a-crash"},
					ActorTemplate: &ateapipb.ObjectRef{Name: "scion-crashed"}, // omitted atespace defaults to actor's
					Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_CRASHED},
				},
				{
					Metadata:  &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "a-from-golden"},
					SourceTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-scion-srctag"},
					Status:    &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
				},
			},
		}, nil
	}
	fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
		return &ateapipb.ListTagsResponse{
			Tags: []*ateapipb.Tag{
				// tUnused's OWN golden tag in ate-golden must NOT prevent GC of tUnused.
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "ate-golden", Name: "golden-scion-unused"},
					Status:   &ateapipb.TagStatus{ActorTemplateUid: "u-unused"},
				},
				// External non-golden tag pointing to u-ext via TagStatus.ActorTemplateUid.
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "checkpoint-1"},
					Status:   &ateapipb.TagStatus{ActorTemplateUid: "u-ext"},
				},
				// External non-golden tag pointing to u-stag via Snapshot.ActorTemplateUid.
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "other-ns", Name: "checkpoint-2"},
					Status:   &ateapipb.TagStatus{Snapshot: &ateapipb.Snapshot{ActorTemplateUid: "u-stag"}},
				},
				// Unidentifiable tag in scion-p2 fails closed for scion-p2 only.
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p2", Name: "partial-tag"},
					Status:   &ateapipb.TagStatus{},
				},
			},
		}, nil
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	if got := deletedTemplateKeys(*deleted); !slices.Equal(got, []string{"scion-p1/scion-unused"}) {
		t.Errorf("deleted = %v, want ONLY [scion-p1/scion-unused]", got)
	}
	if res.Scanned != 9 || res.Deleted != 1 || res.SkippedReferenced != 8 {
		t.Errorf("result = %+v, want Scanned=9 Deleted=1 SkippedReferenced=8", res)
	}
}

func TestSubstrateTemplateGC_SkipsInFlightAndBuilding_EvictsFailed(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
		TemplateGCTTL:        "24h",
		TemplateReadyTimeout: "10m",
	}, now)

	tInFlight := gcReadyTemplate("scion-p1", "scion-inflight", "u-if", now.Add(-48*time.Hour))
	rel := acquireSubstrateTemplateUse(rt.APIEndpoint(), "scion-p1", "scion-inflight", now.Add(-48*time.Hour))
	defer rel(now)

	tBuilding := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "scion-p1",
			Name:       "scion-building",
			Uid:        "u-bld",
			CreateTime: timestamppb.New(now.Add(-2 * time.Minute)),
		},
		Status: &ateapipb.ActorTemplateStatus{},
	}
	tDeleting := gcReadyTemplate("scion-p1", "scion-deleting", "u-del", now.Add(-48*time.Hour))
	tDeleting.Metadata.DeleteTime = timestamppb.New(now.Add(-1 * time.Minute))

	tFailed := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "scion-p1",
			Name:       "scion-failed",
			Uid:        "u-fail",
			CreateTime: timestamppb.New(now.Add(-1 * time.Minute)), // younger than TTL, but failed!
		},
		Status: &ateapipb.ActorTemplateStatus{
			GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{ErrorMessage: "image pull failed"},
		},
	}

	fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{tInFlight, tBuilding, tDeleting, tFailed},
		}, nil
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	if got := deletedTemplateKeys(*deleted); !slices.Equal(got, []string{"scion-p1/scion-failed"}) {
		t.Errorf("deleted = %v, want [scion-p1/scion-failed]", got)
	}
	if res.SkippedActive != 3 || res.Deleted != 1 {
		t.Errorf("result = %+v, want SkippedActive=3 Deleted=1", res)
	}
}

func TestSubstrateTemplateGC_MultiTenantScopingAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)

	t.Run("ignores non-scion atespaces and non-scion template names", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{TemplateGCTTL: "1h"}, now)
		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("other-atespace", "scion-abc", "u1", old),
					gcReadyTemplate("scion-p1", "custom-manual-tmpl", "u2", old),
					gcReadyTemplate("scion-p1", "scion-managed", "u3", old),
				},
			}, nil
		}
		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		if res.Scanned != 1 || res.Deleted != 1 {
			t.Fatalf("result = %+v, want Scanned=1 Deleted=1", res)
		}
		if got := deletedTemplateKeys(*deleted); !slices.Equal(got, []string{"scion-p1/scion-managed"}) {
			t.Errorf("deleted = %v, want [scion-p1/scion-managed]", got)
		}
	})

	for _, tc := range []struct {
		name string
		wire func(fc *fakeControlClient)
	}{
		{"ListActorTemplates fails", func(fc *fakeControlClient) {
			fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			}
		}},
		{"ListActors fails", func(fc *fakeControlClient) {
			fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
				return &ateapipb.ListActorTemplatesResponse{ActorTemplates: []*ateapipb.ActorTemplate{gcReadyTemplate("scion-p1", "scion-a", "u1", old)}}, nil
			}
			fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			}
		}},
		{"ListTags fails", func(fc *fakeControlClient) {
			fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
				return &ateapipb.ListActorTemplatesResponse{ActorTemplates: []*ateapipb.ActorTemplate{gcReadyTemplate("scion-p1", "scion-a", "u1", old)}}, nil
			}
			fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
				return nil, status.Error(codes.Unavailable, "down")
			}
		}},
		{"repeated page token fails closed", func(fc *fakeControlClient) {
			fc.listActorTemplates = func(req *ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
				return &ateapipb.ListActorTemplatesResponse{
					ActorTemplates: []*ateapipb.ActorTemplate{gcReadyTemplate("scion-p1", "scion-a", "u1", old)},
					NextPageToken:  "stuck-token",
				}, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{TemplateGCTTL: "1h"}, now)
			tc.wire(fc)
			if _, err := rt.CollectUnusedTemplates(context.Background()); err == nil {
				t.Fatal("CollectUnusedTemplates() = nil, want fail-closed error")
			}
			if len(*deleted) != 0 {
				t.Errorf("must delete zero templates on list error, deleted %v", deletedTemplateKeys(*deleted))
			}
		})
	}
}

func TestSubstrateTemplateGC_PaginationAndDeleteErrorHandling(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	rt, fc, _ := newTemplateGCHarness(t, config.V1SubstrateConfig{TemplateGCTTL: "1h"}, now)

	fc.listActorTemplates = func(req *ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		switch req.GetOptions().GetPageToken() {
		case "":
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("scion-p1", "scion-p1-del", "u-del", old),
					gcReadyTemplate("scion-p1", "scion-p1-precond", "u-pre", old),
				},
				NextPageToken: "p2",
			}, nil
		case "p2":
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("scion-p1", "scion-p1-notfound", "u-nf", old),
					gcReadyTemplate("scion-p1", "scion-p1-aborted", "u-abort", old),
					gcReadyTemplate("scion-p1", "scion-p1-err", "u-err", old),
					gcReadyTemplate("scion-p1", "scion-p1-keep-actor", "u-keep-a", old),
					gcReadyTemplate("scion-p1", "scion-p1-keep-tag", "u-keep-t", old),
				},
			}, nil
		default:
			t.Fatalf("unexpected template page token %q", req.GetOptions().GetPageToken())
			return nil, nil
		}
	}
	fc.listActors = func(req *ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		if req.GetOptions().GetPageToken() == "" {
			return &ateapipb.ListActorsResponse{NextPageToken: "a2"}, nil
		}
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{{
				Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "live"},
				ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-p1-keep-actor"},
			}},
		}, nil
	}
	fc.listTags = func(req *ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
		if req.GetOptions().GetPageToken() == "" {
			return &ateapipb.ListTagsResponse{NextPageToken: "t2"}, nil
		}
		return &ateapipb.ListTagsResponse{
			Tags: []*ateapipb.Tag{{
				Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "pinned"},
				Status:   &ateapipb.TagStatus{ActorTemplateUid: "u-keep-t"},
			}},
		}, nil
	}
	fc.deleteActorTemplate = func(req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		switch req.GetActorTemplate().GetName() {
		case "scion-p1-del":
			return &ateapipb.ActorTemplate{}, nil
		case "scion-p1-precond":
			return nil, status.Error(codes.FailedPrecondition, "in use")
		case "scion-p1-aborted":
			return nil, status.Error(codes.Aborted, "uid conflict or reconciler lease")
		case "scion-p1-notfound":
			return nil, status.Error(codes.NotFound, "already gone")
		case "scion-p1-err":
			return nil, status.Error(codes.Internal, "boom")
		default:
			t.Errorf("unexpected DeleteActorTemplate(%s)", req.GetActorTemplate().GetName())
			return &ateapipb.ActorTemplate{}, nil
		}
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	if res.Scanned != 7 || res.Deleted != 1 || res.SkippedReferenced != 4 || res.Failed != 1 {
		t.Fatalf("result = %+v, want Scanned=7 Deleted=1 SkippedReferenced=4 Failed=1", res)
	}
}

func TestSubstrateTemplateName_UnaffectedByGCSettings(t *testing.T) {
	img := "us-docker.pkg.dev/proj/repo/scion-agent@sha256:" + strings.Repeat("b", 64)
	base := config.V1SubstrateConfig{
		SnapshotStorage: "gs://bucket/prefix/",
		WorkerSelector:  map[string]string{"pool": "agents"},
	}
	withGC := base
	withGC.TemplateGCInterval = "15m"
	withGC.TemplateGCTTL = "48h"
	withGC.TemplateGCMaxCount = 5

	if got1, got2 := substrateTemplateName(img, base, nil, bootstrapTemplateAuth{}), substrateTemplateName(img, withGC, nil, bootstrapTemplateAuth{}); got1 != got2 {
		t.Errorf("template name changed when GC settings changed: %q vs %q", got1, got2)
	}
}

func TestSubstrateTemplateGC_MultiClusterIsolation(t *testing.T) {
	resetSubstrateAgentStateForTest(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)

	recA, recB := &callRecorder{}, &callRecorder{}
	fcA, fcB := newFakeControlClient(recA), newFakeControlClient(recB)
	var deletedA, deletedB []*ateapipb.DeleteActorTemplateRequest
	fcA.deleteActorTemplate = func(req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		deletedA = append(deletedA, req)
		return &ateapipb.ActorTemplate{}, nil
	}
	fcB.deleteActorTemplate = func(req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		deletedB = append(deletedB, req)
		return &ateapipb.ActorTemplate{}, nil
	}

	rtA := NewSubstrateRuntimeForTest(fcA, substrate.NewRouterClient("https://router-a.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:   "api.cluster-a:443",
		TemplateGCTTL: "24h",
	})
	rtB := NewSubstrateRuntimeForTest(fcB, substrate.NewRouterClient("https://router-b.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:   "api.cluster-b:443",
		TemplateGCTTL: "24h",
	})
	rtA.now = func() time.Time { return now }
	rtB.now = func() time.Time { return now }

	// Same atespace/template name exists on both clusters; record recent use +
	// in-flight pin on Cluster A only.
	relA := acquireSubstrateTemplateUse(rtA.APIEndpoint(), "scion-p1", "scion-shared", now.Add(-1*time.Hour))
	fcA.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{gcReadyTemplate("scion-p1", "scion-shared", "uid-a", old)},
		}, nil
	}
	fcB.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{gcReadyTemplate("scion-p1", "scion-shared", "uid-b", old)},
		}, nil
	}

	// Sweeping Cluster B must NOT be blocked by Cluster A's in-flight pin, and
	// must NOT prune Cluster A's lastUsed entry.
	resB, err := rtB.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("Cluster B CollectUnusedTemplates() error = %v", err)
	}
	if resB.Deleted != 1 || len(deletedB) != 1 || deletedB[0].GetOptions().GetUid() != "uid-b" {
		t.Fatalf("Cluster B sweep = (%+v, deleted=%d), want 1 deletion of uid-b", resB, len(deletedB))
	}

	// Release Cluster A's in-flight pin (keeping its 1h-old lastUsed timestamp):
	// Cluster A's template must still be protected as fresh because Cluster B's
	// sweep did not prune Cluster A's usage state.
	relA(now.Add(-1 * time.Hour))
	resA, err := rtA.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("Cluster A CollectUnusedTemplates() error = %v", err)
	}
	if resA.Deleted != 0 || resA.SkippedFresh != 1 || len(deletedA) != 0 {
		t.Fatalf("Cluster A sweep = (%+v, deleted=%d), want Deleted=0 SkippedFresh=1", resA, len(deletedA))
	}
}

func TestSubstrateTemplateGC_EvictsStuckUnreadyImmediatelyAndSkipsEmptyUID(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("stuck unready evicted before TTL and ahead of healthy templates under LRU-only", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL:        "0s", // LRU-only mode
			TemplateGCMaxCount:   2,
			TemplateReadyTimeout: "10m",
		}, now)

		healthyOld1 := gcReadyTemplate("scion-p1", "scion-warm1", "u-w1", now.Add(-5*time.Hour))
		healthyOld2 := gcReadyTemplate("scion-p1", "scion-warm2", "u-w2", now.Add(-4*time.Hour))
		stuckUnready := &ateapipb.ActorTemplate{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace:   "scion-p1",
				Name:       "scion-stuck",
				Uid:        "u-stuck",
				CreateTime: timestamppb.New(now.Add(-15 * time.Minute)), // past 10m ready timeout, newer than warm1/warm2
			},
			Status: &ateapipb.ActorTemplateStatus{},
		}

		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{healthyOld1, healthyOld2, stuckUnready},
			}, nil
		}

		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		if got := deletedTemplateKeys(*deleted); !slices.Equal(got, []string{"scion-p1/scion-stuck"}) {
			t.Errorf("deleted = %v, want ONLY [scion-p1/scion-stuck] so both healthy warm templates stay", got)
		}
		if res.Deleted != 1 || res.SkippedFresh != 2 {
			t.Errorf("result = %+v, want Deleted=1 SkippedFresh=2", res)
		}
	})

	t.Run("empty metadata UID is skipped fail-closed", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{TemplateGCTTL: "1h"}, now)
		noUID := gcReadyTemplate("scion-p1", "scion-nouid", "", now.Add(-48*time.Hour))
		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{ActorTemplates: []*ateapipb.ActorTemplate{noUID}}, nil
		}
		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		if len(*deleted) != 0 || res.Deleted != 0 || res.SkippedActive != 1 {
			t.Fatalf("empty-UID template result = (%+v, deleted=%d), want Deleted=0 SkippedActive=1", res, len(*deleted))
		}
	})

	t.Run("interval floor and nil client guard", func(t *testing.T) {
		if _, err := (&SubstrateRuntime{}).CollectUnusedTemplates(context.Background()); err == nil {
			t.Error("CollectUnusedTemplates on nil-client runtime = nil, want error")
		}
		if got := (&SubstrateRuntime{cfg: config.V1SubstrateConfig{TemplateGCInterval: "30s"}}).TemplateGCInterval(); got != substrate.MinTemplateGCInterval {
			t.Errorf("TemplateGCInterval(30s) = %s, want floor %s", got, substrate.MinTemplateGCInterval)
		}
		if got := (&SubstrateRuntime{cfg: config.V1SubstrateConfig{TemplateGCInterval: "0s"}}).TemplateGCInterval(); got != 0 {
			t.Errorf("TemplateGCInterval(0s) = %s, want 0", got)
		}
		if got := (&SubstrateRuntime{}).TemplateGCInterval(); got != defaultTemplateGCInterval {
			t.Errorf("TemplateGCInterval(default) = %s, want %s", got, defaultTemplateGCInterval)
		}
	})
}

func TestSubstrateTemplateGC_SubstrateV1GoldenActorAndIncompleteTag(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
		TemplateGCTTL:        "24h",
		TemplateReadyTimeout: "10m",
	}, now)

	// Real Substrate v1 layout: each template's golden actor and golden tag
	// live in tmpl.Metadata.Atespace named tmpl.Metadata.Uid.
	tFailed := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "scion-p1",
			Name:       "scion-failed-v1",
			Uid:        "tmpl-uid-failed",
			CreateTime: timestamppb.New(now.Add(-2 * time.Minute)),
		},
		Status: &ateapipb.ActorTemplateStatus{
			GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{ErrorMessage: "wakeup probe failed"},
		},
	}
	tStuck := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "scion-p1",
			Name:       "scion-stuck-v1",
			Uid:        "tmpl-uid-stuck",
			CreateTime: timestamppb.New(now.Add(-15 * time.Minute)), // past 10m ready timeout
		},
		Status: &ateapipb.ActorTemplateStatus{},
	}
	tFreshBuild := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   "scion-p1",
			Name:       "scion-building-v1",
			Uid:        "tmpl-uid-building",
			CreateTime: timestamppb.New(now.Add(-2 * time.Minute)), // within 10m ready timeout
		},
		Status: &ateapipb.ActorTemplateStatus{},
	}
	tHealthy := gcReadyTemplate("scion-p1", "scion-warm-v1", "tmpl-uid-warm", now.Add(-1*time.Hour))

	fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{tFailed, tStuck, tFreshBuild, tHealthy},
		}, nil
	}
	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{
				// Crashed golden actor retained by Substrate v1 until DeleteActorTemplate.
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "tmpl-uid-failed", Uid: "ga-1"},
					ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-failed-v1"},
					Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_CRASHED},
				},
				// Stuck golden actor past template_ready_timeout.
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "tmpl-uid-stuck", Uid: "ga-2"},
					ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-stuck-v1"},
					Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
				},
				// Fresh in-progress golden actor (protected by readyTimeout).
				{
					Metadata:      &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "tmpl-uid-building", Uid: "ga-3"},
					ActorTemplate: &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "scion-building-v1"},
					Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
				},
			},
		}, nil
	}
	fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
		return &ateapipb.ListTagsResponse{
			Tags: []*ateapipb.Tag{
				// Incomplete golden tag created before GoldenSnapshotStatus.GoldenTag is populated:
				// must be recognized as owned by tmpl-uid-stuck (neither marking it referenced
				// nor tripping atespaceHasUnknownTag for scion-p1).
				{
					Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "tmpl-uid-stuck"},
					Status:   &ateapipb.TagStatus{},
				},
			},
		}, nil
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	want := []string{"scion-p1/scion-failed-v1", "scion-p1/scion-stuck-v1"}
	if got := deletedTemplateKeys(*deleted); !slices.Equal(got, want) {
		t.Errorf("deleted = %v, want %v", got, want)
	}
	if res.Scanned != 4 || res.Deleted != 2 || res.SkippedActive != 1 || res.SkippedFresh != 1 || res.SkippedReferenced != 0 {
		t.Errorf("result = %+v, want Scanned=4 Deleted=2 SkippedActive=1 SkippedFresh=1 SkippedReferenced=0", res)
	}
}

func TestSubstrateTemplateGC_LastUsedCapEvictsOldestPreservingInFlight(t *testing.T) {
	resetSubstrateAgentStateForTest(t)
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Pin entry 0 (the very oldest timestamp) as in-flight; it must NOT be evicted.
	relInFlight := acquireSubstrateTemplateUse("api.cap:443", "scion-p", "scion-inflight-0", base)
	defer relInFlight(base)

	// Fill up to maxSubstrateTemplateLastUsed with older non-in-flight entries,
	// where entry 1 is the oldest evictable key.
	for i := 1; i < maxSubstrateTemplateLastUsed; i++ {
		key := substrateTemplateUsageKey("api.cap:443", "scion-p", fmt.Sprintf("scion-t-%04d", i))
		touchSubstrateTemplateLastUsed(key, base.Add(time.Duration(i)*time.Second))
	}
	// Inserting one more key must evict entry 1 while keeping entry 0 (in-flight).
	extraKey := substrateTemplateUsageKey("api.cap:443", "scion-p", "scion-extra")
	touchSubstrateTemplateLastUsed(extraKey, base.Add(time.Duration(maxSubstrateTemplateLastUsed+1)*time.Second))

	substrateTemplateUsageMu.Lock()
	defer substrateTemplateUsageMu.Unlock()
	if len(substrateTemplateLastUsed) != maxSubstrateTemplateLastUsed {
		t.Fatalf("len(substrateTemplateLastUsed) = %d, want %d", len(substrateTemplateLastUsed), maxSubstrateTemplateLastUsed)
	}
	if _, ok := substrateTemplateLastUsed[substrateTemplateUsageKey("api.cap:443", "scion-p", "scion-inflight-0")]; !ok {
		t.Error("in-flight oldest entry was unexpectedly evicted")
	}
	if _, ok := substrateTemplateLastUsed[substrateTemplateUsageKey("api.cap:443", "scion-p", "scion-t-0001")]; ok {
		t.Error("oldest non-in-flight entry scion-t-0001 should have been evicted")
	}
	if _, ok := substrateTemplateLastUsed[extraKey]; !ok {
		t.Error("newly inserted entry missing after cap eviction")
	}
}

func TestSubstrateTemplateGC_EmptyUIDTemplateGoldenTagDoesNotSuppressOtherUIDProtection(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{TemplateGCTTL: "1h"}, now)

	// Malformed template with empty UID naming a golden tag that actually
	// points to realTemplate's UID: must NOT suppress realTemplate's protection.
	malformed := gcReadyTemplate("scion-p1", "scion-malformed", "", old)
	malformed.Status.GoldenSnapshotStatus.GoldenTag = &ateapipb.ObjectRef{Atespace: "scion-p1", Name: "shared-tag"}
	realTmpl := gcReadyTemplate("scion-p1", "scion-real", "uid-real", old)

	fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
		return &ateapipb.ListActorTemplatesResponse{
			ActorTemplates: []*ateapipb.ActorTemplate{malformed, realTmpl},
		}, nil
	}
	fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
		return &ateapipb.ListTagsResponse{
			Tags: []*ateapipb.Tag{{
				Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p1", Name: "shared-tag"},
				Status:   &ateapipb.TagStatus{ActorTemplateUid: "uid-real"},
			}},
		}, nil
	}

	res, err := rt.CollectUnusedTemplates(context.Background())
	if err != nil {
		t.Fatalf("CollectUnusedTemplates() error = %v", err)
	}
	if len(*deleted) != 0 || res.Deleted != 0 || res.SkippedReferenced != 1 || res.SkippedActive != 1 {
		t.Fatalf("result = (%+v, deleted=%d), want Deleted=0 SkippedReferenced=1 SkippedActive=1", res, len(*deleted))
	}
}

func TestSubstrateTemplateGC_ConcurrentWarmTemplateAcquireReleaseDuringSweep(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)

	t.Run("acquire and release completes during delete loop", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL: "24h",
		}, now)

		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("scion-p1", "scion-aa-first", "uid-1", old),
					gcReadyTemplate("scion-p1", "scion-zz-second", "uid-2", old),
				},
			}, nil
		}

		origDelete := fc.deleteActorTemplate
		fc.deleteActorTemplate = func(req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
			if req.GetActorTemplate().GetName() == "scion-aa-first" {
				// Simulate a fast concurrent warm-template Run that acquires,
				// calls CreateActor, and releases scion-zz-second while GC is
				// deleting an earlier template in toDelete.
				done := make(chan struct{})
				go func() {
					defer close(done)
					rel := acquireSubstrateTemplateUse(rt.APIEndpoint(), "scion-p1", "scion-zz-second", now)
					rel(now)
				}()
				<-done
			}
			return origDelete(req)
		}

		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		want := []string{"scion-p1/scion-aa-first"}
		if got := deletedTemplateKeys(*deleted); !slices.Equal(got, want) {
			t.Errorf("deleted = %v, want %v (warm template used mid-sweep must not be deleted)", got, want)
		}
		if res.Scanned != 2 || res.Deleted != 1 || res.SkippedActive != 1 {
			t.Errorf("result = %+v, want Scanned=2 Deleted=1 SkippedActive=1", res)
		}
	})

	t.Run("acquire and release completes during listTags under LRU max_count", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL:      "0s",
			TemplateGCMaxCount: 1,
		}, now)

		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("scion-p1", "scion-lru-oldest", "uid-1", old),
					gcReadyTemplate("scion-p1", "scion-lru-newer", "uid-2", now.Add(-1*time.Hour)),
				},
			}, nil
		}
		fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
			// Simulate a fast warm-template Run completing after ListActors
			// returned empty and before candidate filtering, using the same
			// frozen timestamp as the sweep clock.
			done := make(chan struct{})
			go func() {
				defer close(done)
				rel := acquireSubstrateTemplateUse(rt.APIEndpoint(), "scion-p1", "scion-lru-oldest", now)
				rel(now)
			}()
			<-done
			return &ateapipb.ListTagsResponse{}, nil
		}

		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		want := []string{"scion-p1/scion-lru-newer"}
		if got := deletedTemplateKeys(*deleted); !slices.Equal(got, want) {
			t.Errorf("deleted = %v, want %v (recently used template must not be LRU-evicted)", got, want)
		}
		if res.Scanned != 2 || res.Deleted != 1 || res.SkippedActive != 1 {
			t.Errorf("result = %+v, want Scanned=2 Deleted=1 SkippedActive=1", res)
		}
	})

	t.Run("acquired before sweep and released during listTags", func(t *testing.T) {
		rt, fc, deleted := newTemplateGCHarness(t, config.V1SubstrateConfig{
			TemplateGCTTL: "24h",
		}, now)

		rel := acquireSubstrateTemplateUse(rt.APIEndpoint(), "scion-p1", "scion-in-progress", old)

		fc.listActorTemplates = func(*ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
			return &ateapipb.ListActorTemplatesResponse{
				ActorTemplates: []*ateapipb.ActorTemplate{
					gcReadyTemplate("scion-p1", "scion-in-progress", "uid-1", old),
				},
			}, nil
		}
		fc.listTags = func(*ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				rel(old)
			}()
			<-done
			return &ateapipb.ListTagsResponse{}, nil
		}

		res, err := rt.CollectUnusedTemplates(context.Background())
		if err != nil {
			t.Fatalf("CollectUnusedTemplates() error = %v", err)
		}
		if len(*deleted) != 0 || res.Deleted != 0 || res.SkippedActive != 1 {
			t.Fatalf("result = (%+v, deleted=%v), want Deleted=0 SkippedActive=1", res, deletedTemplateKeys(*deleted))
		}
	})
}
