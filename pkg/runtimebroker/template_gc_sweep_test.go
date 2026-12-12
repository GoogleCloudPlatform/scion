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

package runtimebroker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

type fakeTemplateGCRuntime struct {
	scionrt.Runtime
	name     string
	interval time.Duration
	res      scionrt.TemplateGCResult
	err      error
	onSweep  func(ctx context.Context) (scionrt.TemplateGCResult, error)

	calls atomic.Int64
}

func (f *fakeTemplateGCRuntime) Name() string                      { return f.name }
func (f *fakeTemplateGCRuntime) TemplateGCInterval() time.Duration { return f.interval }
func (f *fakeTemplateGCRuntime) CollectUnusedTemplates(ctx context.Context) (scionrt.TemplateGCResult, error) {
	f.calls.Add(1)
	if f.onSweep != nil {
		return f.onSweep(ctx)
	}
	return f.res, f.err
}

func TestTemplateGCSweeper_SkipsImmediateSweepAndRunsAfterInterval(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	gcRT := &fakeTemplateGCRuntime{
		name:     "substrate",
		interval: 30 * time.Minute,
		res:      scionrt.TemplateGCResult{Scanned: 2, Deleted: 1},
	}
	disabledRT := &fakeTemplateGCRuntime{
		name:     "substrate-disabled",
		interval: 0,
	}
	plainRT := &scionrt.MockRuntime{NameFunc: func() string { return "docker" }}

	sw := newTemplateGCSweeper(func() []scionrt.Runtime {
		// Include gcRT twice to verify deduplication.
		return []scionrt.Runtime{gcRT, gcRT, disabledRT, plainRT, nil}
	}, slog.Default())
	sw.now = curNow
	sw.discoveryPoll = time.Hour

	// Priming at startup schedules the first sweep one full interval out.
	wait := sw.scheduleNextWait(curNow())
	if wait != 30*time.Minute {
		t.Fatalf("initial wait = %s, want 30m", wait)
	}

	// Sweeping before the interval elapses does nothing.
	advance(10 * time.Minute)
	sw.sweepDue(context.Background())
	if got := gcRT.calls.Load(); got != 0 {
		t.Fatalf("sweeps before interval = %d, want 0", got)
	}

	// Crossing the interval runs exactly one sweep (deduplicated).
	advance(20 * time.Minute)
	sw.sweepDue(context.Background())
	if got := gcRT.calls.Load(); got != 1 {
		t.Fatalf("sweeps at interval = %d, want 1", got)
	}
	if got := disabledRT.calls.Load(); got != 0 {
		t.Fatalf("disabled collector sweeps = %d, want 0", got)
	}

	// Next sweep is scheduled one interval later again.
	advance(29 * time.Minute)
	sw.sweepDue(context.Background())
	if got := gcRT.calls.Load(); got != 1 {
		t.Fatalf("sweeps before second interval = %d, want 1", got)
	}
	advance(1 * time.Minute)
	sw.sweepDue(context.Background())
	if got := gcRT.calls.Load(); got != 2 {
		t.Fatalf("sweeps at second interval = %d, want 2", got)
	}
}

func TestTemplateGCSweeper_DiscoversLateRegisteredAuxiliaryRuntime(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	rts := []scionrt.Runtime{&scionrt.MockRuntime{NameFunc: func() string { return "docker" }}}

	sw := newTemplateGCSweeper(func() []scionrt.Runtime {
		mu.Lock()
		defer mu.Unlock()
		return append([]scionrt.Runtime(nil), rts...)
	}, slog.Default())
	sw.now = func() time.Time { return now }
	sw.discoveryPoll = 5 * time.Minute

	if wait := sw.scheduleNextWait(now); wait != 5*time.Minute {
		t.Fatalf("idle wait = %s, want discoveryPoll (5m)", wait)
	}

	lateRT := &fakeTemplateGCRuntime{name: "substrate", interval: 10 * time.Minute}
	mu.Lock()
	rts = append(rts, lateRT)
	mu.Unlock()

	// Discovery sees lateRT and schedules its first sweep 10m out, never at t=0.
	now = now.Add(5 * time.Minute)
	sw.sweepDue(context.Background())
	if got := lateRT.calls.Load(); got != 0 {
		t.Fatalf("late collector swept immediately on discovery: %d", got)
	}
	if wait := sw.scheduleNextWait(now); wait != 5*time.Minute {
		// Capped by discoveryPoll (5m < 10m).
		t.Fatalf("wait after discovery = %s, want 5m", wait)
	}

	now = now.Add(10 * time.Minute)
	sw.sweepDue(context.Background())
	if got := lateRT.calls.Load(); got != 1 {
		t.Fatalf("late collector sweeps after interval = %d, want 1", got)
	}
}

func TestTemplateGCSweeper_ErrorDoesNotStopSubsequentSweepsAndRunStopsOnCancel(t *testing.T) {
	swept := make(chan int64, 4)
	var gcRT *fakeTemplateGCRuntime
	gcRT = &fakeTemplateGCRuntime{
		name:     "substrate",
		interval: 15 * time.Millisecond,
		onSweep: func(ctx context.Context) (scionrt.TemplateGCResult, error) {
			n := gcRT.calls.Load()
			select {
			case swept <- n:
			default:
			}
			if n == 1 {
				return scionrt.TemplateGCResult{}, errors.New("transient ateapi error")
			}
			return scionrt.TemplateGCResult{Scanned: 1, Deleted: 1}, nil
		},
	}

	sw := newTemplateGCSweeper(func() []scionrt.Runtime { return []scionrt.Runtime{gcRT} }, slog.Default())
	sw.discoveryPoll = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sw.run(ctx)
		close(done)
	}()

	// Wait for at least 2 sweeps: call 1 returns an error, call 2 succeeds.
	for want := int64(1); want <= 2; want++ {
		select {
		case got := <-swept:
			if got != want {
				cancel()
				t.Fatalf("sweep #%d received call number %d, want %d", want, got, want)
			}
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for sweep #%d (total calls=%d)", want, gcRT.calls.Load())
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("templateGCSweeper.run did not exit promptly on context cancellation")
	}
}

type countingGCControlClient struct {
	ateapipb.ControlClient
	listTemplatesCalls atomic.Int64
}

func (c *countingGCControlClient) ListActorTemplates(context.Context, *ateapipb.ListActorTemplatesRequest, ...grpc.CallOption) (*ateapipb.ListActorTemplatesResponse, error) {
	c.listTemplatesCalls.Add(1)
	return &ateapipb.ListActorTemplatesResponse{}, nil
}

func (c *countingGCControlClient) ListActors(context.Context, *ateapipb.ListActorsRequest, ...grpc.CallOption) (*ateapipb.ListActorsResponse, error) {
	return &ateapipb.ListActorsResponse{}, nil
}

func (c *countingGCControlClient) ListTags(context.Context, *ateapipb.ListTagsRequest, ...grpc.CallOption) (*ateapipb.ListTagsResponse, error) {
	return &ateapipb.ListTagsResponse{}, nil
}

func TestTemplateGCSweeper_MultiProfileSameClusterAndMultiCluster(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	clusterAClient := &countingGCControlClient{}
	clusterBClient := &countingGCControlClient{}

	// Two distinct *SubstrateRuntime instances targeting the SAME cluster
	// (e.g. two operator profiles with different egress_allow) plus a third
	// targeting a distinct cluster.
	rtAProfile1 := scionrt.NewSubstrateRuntimeForTest(clusterAClient, substrate.NewRouterClient("https://router-a.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:        "api.cluster-a:443",
		TemplateGCInterval: "10m",
		TemplateGCTTL:      "24h",
	})
	rtAProfile2 := scionrt.NewSubstrateRuntimeForTest(clusterAClient, substrate.NewRouterClient("https://router-a.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:        "API.CLUSTER-A:443",
		EgressAllow:        []string{"example.com"},
		TemplateGCInterval: "10m",
		TemplateGCTTL:      "24h",
	})
	rtB := scionrt.NewSubstrateRuntimeForTest(clusterBClient, substrate.NewRouterClient("https://router-b.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:        "api.cluster-b:443",
		TemplateGCInterval: "15m",
		TemplateGCTTL:      "24h",
	})

	var mu sync.Mutex
	active := []scionrt.Runtime{rtAProfile1, rtAProfile2, rtB}
	sw := newTemplateGCSweeper(func() []scionrt.Runtime {
		mu.Lock()
		defer mu.Unlock()
		return append([]scionrt.Runtime(nil), active...)
	}, slog.Default())
	sw.now = func() time.Time { return now }
	sw.discoveryPoll = time.Hour

	// Prime at t=0: Cluster A due at +10m, Cluster B due at +15m.
	if wait := sw.scheduleNextWait(now); wait != 10*time.Minute {
		t.Fatalf("initial wait = %s, want 10m", wait)
	}

	// Simulate auxiliary runtime rotation at +5m (only Profile 2 visible for Cluster A):
	// nextDue MUST NOT reset when the concrete *SubstrateRuntime pointer rotates.
	now = now.Add(5 * time.Minute)
	mu.Lock()
	active = []scionrt.Runtime{rtAProfile2, rtB}
	mu.Unlock()
	sw.sweepDue(context.Background())
	if clusterAClient.listTemplatesCalls.Load() != 0 || clusterBClient.listTemplatesCalls.Load() != 0 {
		t.Fatalf("unexpected early sweep at +5m: A=%d B=%d", clusterAClient.listTemplatesCalls.Load(), clusterBClient.listTemplatesCalls.Load())
	}

	// At +10m (with BOTH Cluster A profiles back in the list), Cluster A must
	// sweep exactly ONCE (deduplicated, not starved and not double-swept),
	// while Cluster B is not due until +15m.
	now = now.Add(5 * time.Minute)
	mu.Lock()
	active = []scionrt.Runtime{rtAProfile1, rtAProfile2, rtB}
	mu.Unlock()
	sw.sweepDue(context.Background())
	if got := clusterAClient.listTemplatesCalls.Load(); got != 1 {
		t.Fatalf("Cluster A sweeps at +10m = %d, want 1", got)
	}
	if got := clusterBClient.listTemplatesCalls.Load(); got != 0 {
		t.Fatalf("Cluster B sweeps at +10m = %d, want 0", got)
	}

	// At +15m, Cluster B sweeps independently on its own schedule.
	now = now.Add(5 * time.Minute)
	sw.sweepDue(context.Background())
	if got := clusterAClient.listTemplatesCalls.Load(); got != 1 {
		t.Fatalf("Cluster A sweeps at +15m = %d, want 1", got)
	}
	if got := clusterBClient.listTemplatesCalls.Load(); got != 1 {
		t.Fatalf("Cluster B sweeps at +15m = %d, want 1", got)
	}
}

func TestTemplateGCSweeper_DisabledDefaultSuppressesAuxiliaryOnSameCluster(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clusterClient := &countingGCControlClient{}

	// Default runtime explicitly disables GC (0s) while an auxiliary profile
	// targeting the same cluster leaves GC enabled. sweptRuntimes places the
	// default runtime first, so GC must stay disabled for that cluster.
	defaultDisabled := scionrt.NewSubstrateRuntimeForTest(clusterClient, substrate.NewRouterClient("https://router.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:        "api.cluster-a:443",
		TemplateGCInterval: "0s",
	})
	auxEnabled := scionrt.NewSubstrateRuntimeForTest(clusterClient, substrate.NewRouterClient("https://router.invalid"), nil, config.V1SubstrateConfig{
		APIEndpoint:        "dns:///api.cluster-a:443",
		TemplateGCInterval: "10m",
		TemplateGCTTL:      "24h",
	})

	sw := newTemplateGCSweeper(func() []scionrt.Runtime {
		return []scionrt.Runtime{defaultDisabled, auxEnabled}
	}, slog.Default())
	sw.now = func() time.Time { return now }
	sw.discoveryPoll = time.Hour

	if wait := sw.scheduleNextWait(now); wait != time.Hour {
		t.Fatalf("wait with default GC disabled = %s, want discoveryPoll (1h)", wait)
	}
	now = now.Add(30 * time.Minute)
	sw.sweepDue(context.Background())
	if got := clusterClient.listTemplatesCalls.Load(); got != 0 {
		t.Fatalf("sweeps with disabled default runtime = %d, want 0", got)
	}
}
