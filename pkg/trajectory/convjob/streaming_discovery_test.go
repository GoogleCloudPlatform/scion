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

package convjob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

type recordedListCall struct {
	Prefix           string
	Delimiter        string
	MaxResults       int
	StartOffset      string
	ObjectsReturned  int
	PrefixesReturned int
}

type pagedTrackingStorage struct {
	storage.Storage
	mu           sync.Mutex
	listCalls    []recordedListCall
	existsCalls  int
	getObjCalls  int
	downloadKeys []string
}

func (p *pagedTrackingStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	res, err := p.Storage.List(ctx, opts)
	p.mu.Lock()
	defer p.mu.Unlock()
	call := recordedListCall{
		Prefix:      opts.Prefix,
		Delimiter:   opts.Delimiter,
		MaxResults:  opts.MaxResults,
		StartOffset: opts.StartOffset,
	}
	if res != nil {
		call.ObjectsReturned = len(res.Objects)
		call.PrefixesReturned = len(res.Prefixes)
	}
	p.listCalls = append(p.listCalls, call)
	return res, err
}

func (p *pagedTrackingStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	p.mu.Lock()
	p.existsCalls++
	p.mu.Unlock()
	return p.Storage.Exists(ctx, objectPath)
}

func (p *pagedTrackingStorage) GetObject(ctx context.Context, objectPath string) (*storage.Object, error) {
	p.mu.Lock()
	p.getObjCalls++
	p.mu.Unlock()
	return p.Storage.GetObject(ctx, objectPath)
}

func (p *pagedTrackingStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	p.mu.Lock()
	p.downloadKeys = append(p.downloadKeys, objectPath)
	p.mu.Unlock()
	return p.Storage.Download(ctx, objectPath)
}

// TestDiscoverAndRun_StreamsPerProjectAndRunBounded proves that discovery
// paginates per project and streams per run so parent memory is bounded by a
// single run's listing rather than the hub's history, while preserving
// contract-v3 §E/§F guarantees (no per-run HEAD, manifests read only for runs
// that actually convert).
func TestDiscoverAndRun_StreamsPerProjectAndRunBounded(t *testing.T) {
	const (
		hubID        = "hub-bounded"
		numProjects  = 12
		runsPerProj  = 4
		segsPerRun   = 3
		listPageSize = 5
	)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	tCommit := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	expectedTotalRuns := numProjects * runsPerProj
	expectedAlreadyDone := 0
	expectedConverted := 0

	for p := 0; p < numProjects; p++ {
		projID := fmt.Sprintf("proj-%02d", p)
		for r := 0; r < runsPerProj; r++ {
			agentID := fmt.Sprintf("agent-%02d", r)
			runID := fmt.Sprintf("run-%02d", r)
			var byteStart int64
			for s := 0; s < segsPerRun; s++ {
				chunk := []byte(fmt.Sprintf("{\"line\":%d}\n", s))
				writeRawSegment(t, loc, testSegmentSpec{
					hubID: hubID, projectID: projID, agentID: agentID, runID: runID,
					harness: "claude", relPath: ".claude/projects/w/sess.jsonl",
					generation: 0, byteStart: byteStart, raw: chunk,
					committedAt: tCommit.Add(time.Duration(s) * time.Minute), v2: true,
				})
				byteStart += int64(len(chunk))
			}
			// Mark half the runs as already converted so we can prove zero
			// manifests are downloaded for them.
			if r%2 == 0 {
				expectedAlreadyDone++
				markerPath := l1.CompletionMarkerObjectPath(hubID, projID, agentID, runID, "claude-1", segsPerRun)
				zero := int64(0)
				if _, err := loc.Upload(context.Background(), markerPath, bytes.NewReader([]byte(`{"schema_version":1}`)), storage.UploadOptions{
					ContentType:       "application/json",
					IfGenerationMatch: &zero,
				}); err != nil {
					t.Fatalf("upload marker %s: %v", markerPath, err)
				}
			} else {
				expectedConverted++
			}
		}
	}

	tracker := &pagedTrackingStorage{Storage: loc}
	var peakRetainedNames int
	opts := Options{
		Storage:      tracker,
		HubID:        hubID,
		BaseURI:      "file://" + rootDir + "/" + hubID,
		Settle:       time.Hour,
		SettleSet:    true,
		Now:          func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:     &fakeClaudeExecutor{},
		InProcess:    true,
		ListPageSize: listPageSize,
		onDiscoveryAccumulatorPeak: func(n int) {
			if n > peakRetainedNames {
				peakRetainedNames = n
			}
		},
	}

	sum, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.DiscoveredRuns != expectedTotalRuns {
		t.Fatalf("DiscoveredRuns = %d, want %d", sum.DiscoveredRuns, expectedTotalRuns)
	}
	if sum.ConvertedRuns != expectedConverted {
		t.Fatalf("ConvertedRuns = %d, want %d", sum.ConvertedRuns, expectedConverted)
	}
	if sum.SkippedRuns != expectedAlreadyDone {
		t.Fatalf("SkippedRuns = %d, want %d", sum.SkippedRuns, expectedAlreadyDone)
	}

	// 1. Peak retained names in the streaming accumulator must be bounded by a
	// single run (segsPerRun segments + segsPerRun manifests = 6), never the
	// hub total (288) or even a single project's total (24).
	maxSingleRunNames := segsPerRun * 2
	if peakRetainedNames == 0 || peakRetainedNames > maxSingleRunNames {
		t.Fatalf("peakRetainedNames = %d, want in [1, %d] (hub total = %d)",
			peakRetainedNames, maxSingleRunNames, expectedTotalRuns*segsPerRun*2)
	}

	// 2. Zero per-run HEAD (Exists/GetObject) calls (contract-v3 §F).
	if tracker.existsCalls != 0 || tracker.getObjCalls != 0 {
		t.Errorf("expected 0 Exists/GetObject calls, got exists=%d getObject=%d",
			tracker.existsCalls, tracker.getObjCalls)
	}

	// 3. Verify pagination and per-project scoping of List calls.
	rawRoot := l1.RawPrefix(hubID, "")
	atifRoot := l1.ATIFPrefix(hubID, "")
	var projectPages, rawProjectCalls, atifProjectCalls int
	for _, c := range tracker.listCalls {
		if c.MaxResults != listPageSize {
			t.Errorf("List(%q) MaxResults = %d, want %d", c.Prefix, c.MaxResults, listPageSize)
		}
		if c.ObjectsReturned > listPageSize {
			t.Errorf("List(%q) returned %d objects (> pageSize %d)", c.Prefix, c.ObjectsReturned, listPageSize)
		}
		if c.PrefixesReturned > listPageSize {
			t.Errorf("List(%q) returned %d prefixes (> pageSize %d)", c.Prefix, c.PrefixesReturned, listPageSize)
		}
		switch {
		case c.Prefix == rawRoot:
			if c.Delimiter != "/" {
				t.Errorf("hub-wide raw listing must use Delimiter=/, got %q", c.Delimiter)
			}
			projectPages++
		case strings.HasPrefix(c.Prefix, rawRoot+"project="):
			rawProjectCalls++
		case c.Prefix == atifRoot:
			t.Errorf("unexpected hub-wide ATIF listing %q; markers must be listed per project", c.Prefix)
		case strings.HasPrefix(c.Prefix, atifRoot+"project="):
			atifProjectCalls++
		default:
			t.Errorf("unexpected List prefix %q", c.Prefix)
		}
	}
	// 12 projects with pageSize=5 must take at least 3 pages.
	if projectPages < 3 {
		t.Errorf("project discovery pages = %d, want >= 3 for %d projects at pageSize %d",
			projectPages, numProjects, listPageSize)
	}
	if rawProjectCalls < numProjects {
		t.Errorf("raw project list calls = %d, want >= %d", rawProjectCalls, numProjects)
	}
	if atifProjectCalls < numProjects {
		t.Errorf("atif project list calls = %d, want >= %d", atifProjectCalls, numProjects)
	}

	// 4. Manifests must ONLY be downloaded for runs that actually converted,
	// never for the already-converted runs (contract-v3 §E).
	manifestDownloads := 0
	for _, k := range tracker.downloadKeys {
		if strings.HasSuffix(k, manifestSuffix) {
			manifestDownloads++
		}
	}
	wantManifestDownloads := expectedConverted * segsPerRun
	if manifestDownloads != wantManifestDownloads {
		t.Errorf("manifest downloads = %d, want %d (already-converted runs must not read manifests)",
			manifestDownloads, wantManifestDownloads)
	}
}

// TestRun_RejectsConverterASAboveSingleRunAS verifies Follow-up 10: setting
// converter RLIMIT_AS above the single-run child RLIMIT_AS returns an explicit
// error instead of silently clamping inside the grandchild.
func TestRun_RejectsConverterASAboveSingleRunAS(t *testing.T) {
	t.Run("converter AS above explicit single-run AS fails", func(t *testing.T) {
		_, err := Run(context.Background(), Options{
			HubID: "hub-1",
			Limits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 8192,
			},
			SingleRunLimits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 6144,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") || !strings.Contains(err.Error(), "--single-run-max-address-space-mib") {
			t.Fatalf("err = %v, want explicit --max-address-space-mib vs --single-run-max-address-space-mib error", err)
		}
	})

	t.Run("default converter AS above lowered single-run AS fails", func(t *testing.T) {
		_, err := Run(context.Background(), Options{
			HubID: "hub-1",
			SingleRunLimits: trajectory.NormalizeLimits{
				MaxAddressSpaceMiB: 2048,
			},
		})
		if err == nil || !strings.Contains(err.Error(), "--max-address-space-mib") {
			t.Fatalf("err = %v, want explicit error when default converter AS exceeds single-run AS", err)
		}
	})

	t.Run("negative address space limits fail", func(t *testing.T) {
		if _, err := Run(context.Background(), Options{
			HubID:  "hub-1",
			Limits: trajectory.NormalizeLimits{MaxAddressSpaceMiB: -1},
		}); err == nil {
			t.Fatal("expected error for negative --max-address-space-mib")
		}
		if _, err := Run(context.Background(), Options{
			HubID:           "hub-1",
			SingleRunLimits: trajectory.NormalizeLimits{MaxAddressSpaceMiB: -1},
		}); err == nil {
			t.Fatal("expected error for negative --single-run-max-address-space-mib")
		}
	})
}
