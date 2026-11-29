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

//go:build !no_sqlite && unix

package e2e

import (
	"context"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usageevent"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	scionhub "github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func TestBrokerHarvest_EndToEnd(t *testing.T) {
	ctx := context.Background()

	// 1. Stand up a real Hub server on local storage with both
	//    tokenomics.trajectory_capture and tokenomics.usage_ledger enabled.
	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-harvest",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-broker-harvest-secret-32b",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	// 2. Register a real broker with HMAC secret, project, agent, run attribution,
	//    and an agent token so the in-container shipper can ship initial bytes.
	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-harvest-hmac-key-0123456")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-harvest-broker",
		Slug: "e2e-harvest-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-broker-harvest-proj",
		Slug: "e2e-broker-harvest-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-harvest-agent",
		Name:            "e2e-harvest-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	// 3. Run the in-container shipper in a temp home: baseline pre-existing
	//    history, ship a first segment, then simulate a mid-run crash leaving
	//    unshipped bytes (including an incomplete tail) and crash-left usage
	//    events in staging.jsonl.
	homeDir := t.TempDir()
	sessRel := ".claude/projects/demo/session-harvest.jsonl"
	sessPath := filepath.Join(homeDir, filepath.FromSlash(sessRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))

	preBaseline := "{\"role\":\"system\",\"note\":\"pre-baseline-must-not-ship\"}\n"
	require.NoError(t, os.WriteFile(sessPath, []byte(preBaseline), 0o600))

	agentHubClient := scionhub.NewClientWithConfig(httpSrv.URL, agentTok, ag.ID)
	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:  homeDir,
		RunID:    runID,
		Harness:  "claude",
		Uploader: scionhub.NewTrajectoryUploader(agentHubClient),
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	part1 := "{\"turn\":1,\"text\":\"shipped-by-agent\"}\n"
	appendFile(t, sessPath, part1)
	r1, err := inContainerShipper.RunRound(ctx, shipper.RoundOptions{
		Final:  false,
		Reason: shipper.ReasonPeriodic,
	})
	require.NoError(t, err)
	require.Equal(t, 1, r1.SegmentsShipped)

	// Simulate mid-run crash: more bytes written (including an incomplete tail
	// without trailing newline) that the killed shipper never shipped.
	part2 := "{\"turn\":2,\"text\":\"left-at-crash\"}\n{\"turn\":3,\"partial\":true}"
	appendFile(t, sessPath, part2)

	// Simulate crash-left usage outbox events in staging.jsonl (never finalized).
	ob, err := telemetry.OpenAnalyticsOutbox(telemetry.HubAnalyticsOutboxDirFor(homeDir))
	require.NoError(t, err)
	_, err = ob.PinHubID(hubID)
	require.NoError(t, err)

	now := time.Now().UTC()
	inTok := int64(42)
	for _, id := range []string{"ev-harvest-1", "ev-harvest-2"} {
		ev := &telemetrycontract.UsageEvent{
			Envelope:            telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, id, "sciontool/agent/"+ag.ID, now, now),
			UsageSource:         telemetrycontract.UsageSourceNative,
			SourceKind:          "claude.api_request",
			SourceSchemaVersion: "1",
			SourceEventID:       "rid-" + id,
			SourceIdentity:      telemetrycontract.SourceIdentityRequestID,
			RunID:               runID,
			Harness:             "claude",
			Model:               "claude-sonnet-4-6",
			ModelSource:         telemetrycontract.ModelSourceEvent,
			Status:              telemetrycontract.StatusSuccess,
			Calls:               1,
			Input:               &inTok,
			InputDerivation:     telemetrycontract.InputDerivationReported,
			TokenStatus:         telemetrycontract.TokenStatusReported,
			MalformedFields:     []string{},
		}
		ev.AgentID = ag.ID
		_, err = ob.AppendUsage(ev)
		require.NoError(t, err)
	}

	// 4. Run a broker pre_delete harvest against the real Hub test server.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok, "hubclient.Client must implement BrokerHarvestClient")

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	target := harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}

	rep := eng.Harvest(ctx, target, harvest.TriggerPreDelete)
	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, rep.Trajectory)
	require.Equal(t, telemetrycontract.TrajectoryHarvestUsageDrained, rep.Usage)
	require.Equal(t, 1, rep.SegmentsCommitted)
	require.Equal(t, int64(len(part2)), rep.BytesCommitted)
	require.Equal(t, 2, rep.UsageEventsDrained)
	require.Equal(t, 0, rep.UsageEventsPending)

	// 5. Assert reassembled bytes from Hub storage are byte-identical to all
	//    post-baseline bytes (part1 + part2) and include both upload sources.
	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segs, 2)
	sort.Slice(segs, func(i, j int) bool { return segs[i].ByteStart < segs[j].ByteStart })
	require.Equal(t, telemetrycontract.TrajectoryUploadSourceAgent, segs[0].UploadSource)
	require.Equal(t, telemetrycontract.TrajectoryUploadSourceBrokerHarvest, segs[1].UploadSource)

	reassembled := reassembleGeneration(t, ctx, loc, segs, 0)
	require.Equal(t, part1+part2, string(reassembled), "reassembled bytes must be byte-identical to post-baseline bytes")

	// 6. Assert usage events were ingested once.
	usageCount, err := entClient.UsageEvent.Query().Where(usageevent.AgentIDEQ(ag.ID)).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, usageCount)

	// 7. Assert trajectory_harvests row has outcome=complete.
	row, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerPreDelete)
	require.NoError(t, err)
	require.Equal(t, rep.HarvestID, row.HarvestID)
	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, row.Outcome)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, row.Trajectory)
	require.Equal(t, telemetrycontract.TrajectoryHarvestUsageDrained, row.Usage)
	require.Equal(t, 1, row.SegmentsCommitted)
	require.Equal(t, 2, row.UsageEventsDrained)

	// 8. Replay harvest: must report nothing_pending with zero duplicates.
	rep2 := eng.Harvest(ctx, target, harvest.TriggerPreDelete)
	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeNothingPending, rep2.Outcome, "replay=%+v", rep2)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryNothingPending, rep2.Trajectory)
	require.Equal(t, telemetrycontract.TrajectoryHarvestUsageNothingPending, rep2.Usage)

	segsAfter, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segsAfter, 2, "replay must not create duplicate trajectory segments")

	usageCountAfter, err := entClient.UsageEvent.Query().Where(usageevent.AgentIDEQ(ag.ID)).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, usageCountAfter, "replay must not create duplicate usage events")
}

// TestBrokerHarvest_LargeIncompressibleTailRespectsProxiedUploadCap proves that
// the broker harvest engine caps segments at telemetrycontract.BrokerProxiedUploadMaxRawBytes
// so a pending tail larger than the cap with incompressible bytes is cut into
// multiple segments <= the cap and ships cleanly through the real Hub's
// HMAC-signed proxied upload path without hitting the 2 MiB signed body limit.
func TestBrokerHarvest_LargeIncompressibleTailRespectsProxiedUploadCap(t *testing.T) {
	ctx := context.Background()

	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-harvest-cap",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-broker-harvest-cap-secret-32b",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-harvest-cap-hmac-key-012345")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-harvest-cap-broker",
		Slug: "e2e-harvest-cap-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-broker-harvest-cap-proj",
		Slug: "e2e-broker-harvest-cap-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-harvest-cap-agent",
		Name:            "e2e-harvest-cap-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	// Baseline an empty session file, then append an incompressible tail strictly
	// larger than telemetrycontract.BrokerProxiedUploadMaxRawBytes without newlines
	// so the first segment hits the exact cap (worst case for gzip expansion under
	// the Hub's 2 MiB HMAC signed-request body limit).
	homeDir := t.TempDir()
	sessRel := ".claude/projects/demo/session-cap.jsonl"
	sessPath := filepath.Join(homeDir, filepath.FromSlash(sessRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, nil, 0o600))

	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir: homeDir,
		RunID:   runID,
		Harness: "claude",
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	const extraBytes = 256 * 1024
	tailLen := int(telemetrycontract.BrokerProxiedUploadMaxRawBytes) + extraBytes
	tail := make([]byte, tailLen)
	rng := rand.NewChaCha8([32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	_, _ = rng.Read(tail)
	// Avoid accidental '\n' bytes so the first chunk packs exactly BrokerProxiedUploadMaxRawBytes.
	for i := range tail {
		if tail[i] == '\n' {
			tail[i] = 0x20
		}
	}
	f, err := os.OpenFile(sessPath, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = f.Write(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok, "hubclient.Client must implement BrokerHarvestClient")

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, rep.Trajectory)
	require.Equal(t, 2, rep.SegmentsCommitted, "tail > cap must be split into 2 segments")
	require.Equal(t, int64(tailLen), rep.BytesCommitted)

	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segs, 2)
	sort.Slice(segs, func(i, j int) bool { return segs[i].ByteStart < segs[j].ByteStart })
	for i, seg := range segs {
		segRawLen := seg.ByteEnd - seg.ByteStart
		require.LessOrEqual(t, segRawLen, telemetrycontract.BrokerProxiedUploadMaxRawBytes,
			"segment %d raw length %d exceeds BrokerProxiedUploadMaxRawBytes (%d)",
			i, segRawLen, telemetrycontract.BrokerProxiedUploadMaxRawBytes)
		require.Equal(t, telemetrycontract.TrajectoryUploadSourceBrokerHarvest, seg.UploadSource)
	}
	require.Equal(t, telemetrycontract.BrokerProxiedUploadMaxRawBytes, segs[0].ByteEnd-segs[0].ByteStart)
	require.Equal(t, int64(extraBytes), segs[1].ByteEnd-segs[1].ByteStart)

	reassembled := reassembleGeneration(t, ctx, loc, segs, 0)
	require.Equal(t, tail, reassembled, "reassembled bytes must match incompressible tail byte-for-byte")
}

type failingShipperUploader struct{ err error }

func (f *failingShipperUploader) Ship(_ context.Context, _ shipper.Segment) (shipper.ShipResult, error) {
	return shipper.ShipResult{Outcome: shipper.OutcomeRetryable, Message: f.err.Error()}, f.err
}

// TestBrokerHarvest_CrashLeftOversizedPendingSegmentRePlannedUnderCap defeats
// Pass 3 R2: an in-container shipper running with the default 16 MiB cap
// persists a 2.35 MiB incompressible Pending segment and crashes mid-Ship.
// The broker harvest replays under BrokerProxiedUploadMaxRawBytes (2,090,000 B),
// discards the oversized Pending record, re-plans into segments <= the cap,
// ships cleanly through the real Hub's HMAC-signed proxied upload path, and
// reassembles byte-for-byte.
func TestBrokerHarvest_CrashLeftOversizedPendingSegmentRePlannedUnderCap(t *testing.T) {
	ctx := context.Background()

	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-harvest-pending",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-broker-harvest-pend-secret-32b",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-harvest-pend-hmac-key-01234")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-harvest-pend-broker",
		Slug: "e2e-harvest-pend-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-broker-harvest-pend-proj",
		Slug: "e2e-broker-harvest-pend-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-harvest-pend-agent",
		Name:            "e2e-harvest-pend-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	// 1. In-container shipper (default 16 MiB cap) baselines and starts shipping
	//    a 2.35 MiB incompressible payload, persisting entry.Pending=[0, 2352144),
	//    then fails mid-Ship (simulating SIGKILL / crash).
	homeDir := t.TempDir()
	sessRel := ".claude/projects/demo/session-pending.jsonl"
	sessPath := filepath.Join(homeDir, filepath.FromSlash(sessRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, nil, 0o600))

	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:  homeDir,
		RunID:    runID,
		Harness:  "claude",
		Uploader: &failingShipperUploader{err: context.DeadlineExceeded},
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	const pendingLen = 2_352_144 // 2.35 MB (> BrokerProxiedUploadMaxRawBytes = 2,090,000)
	payload := make([]byte, pendingLen)
	rng := rand.NewChaCha8([32]byte{11, 12, 13, 14, 15, 16, 17, 18})
	_, _ = rng.Read(payload)
	for i := range payload {
		if payload[i] == '\n' {
			payload[i] = 0x20
		}
	}
	payload[len(payload)-1] = '\n'
	require.NoError(t, os.WriteFile(sessPath, payload, 0o600))

	_, err = inContainerShipper.RunRound(ctx, shipper.RoundOptions{
		Final:  false,
		Reason: shipper.ReasonPeriodic,
	})
	require.NoError(t, err)

	// Confirm the crash-left Pending record exceeds BrokerProxiedUploadMaxRawBytes.
	stBefore, exists, err := shipper.LoadState(homeDir)
	require.NoError(t, err)
	require.True(t, exists)
	entry := stBefore.Artifacts[sessRel]
	require.NotNil(t, entry)
	require.NotNil(t, entry.Pending, "in-container shipper must have persisted Pending")
	require.Equal(t, int64(pendingLen), entry.Pending.ByteEnd)
	require.Greater(t, entry.Pending.ByteEnd, telemetrycontract.BrokerProxiedUploadMaxRawBytes)

	// 2. Broker pre_delete harvest against real Hub with local storage must
	//    discard the oversized Pending, re-plan into 2 segments <= cap, and ship cleanly.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok)

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, rep.Trajectory)
	require.Equal(t, 2, rep.SegmentsCommitted)
	require.Equal(t, int64(pendingLen), rep.BytesCommitted)

	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segs, 2)
	sort.Slice(segs, func(i, j int) bool { return segs[i].ByteStart < segs[j].ByteStart })
	for i, seg := range segs {
		segRawLen := seg.ByteEnd - seg.ByteStart
		require.LessOrEqual(t, segRawLen, telemetrycontract.BrokerProxiedUploadMaxRawBytes,
			"segment %d raw length %d exceeds BrokerProxiedUploadMaxRawBytes", i, segRawLen)
		require.Equal(t, telemetrycontract.TrajectoryUploadSourceBrokerHarvest, seg.UploadSource)
	}
	reassembled := reassembleGeneration(t, ctx, loc, segs, 0)
	require.Equal(t, payload, reassembled, "reassembled bytes must be byte-identical to 2.35 MB payload")
}

// lostACKUploader forwards Ship to inner (committing the segment at the Hub)
// and then simulates a lost ACK so the shipper leaves entry.Pending intact.
type lostACKUploader struct {
	inner shipper.Uploader
}

func (u *lostACKUploader) Ship(ctx context.Context, seg shipper.Segment) (shipper.ShipResult, error) {
	res, err := u.inner.Ship(ctx, seg)
	if err != nil || res.Outcome != shipper.OutcomeCommitted {
		return res, err
	}
	return shipper.ShipResult{Outcome: shipper.OutcomeRetryable, Message: "simulated lost commit ACK"}, context.DeadlineExceeded
}

// TestBrokerHarvest_CrashLeftOversizedPendingAlreadyCommittedAdvancesWatermark
// defeats the lost-ACK half of Pass 3 R2: an in-container shipper commits a
// 2.35 MiB segment (> BrokerProxiedUploadMaxRawBytes) to the real Hub, then
// loses the commit ACK leaving entry.Pending=[0, 2352144) in state.json.
// Broker harvest probes segments:prepare with the original pending identity,
// receives state="committed", advances the watermark with zero PUT uploads and
// no generation bump, and ships any newly appended tail at generation 0.
func TestBrokerHarvest_CrashLeftOversizedPendingAlreadyCommittedAdvancesWatermark(t *testing.T) {
	ctx := context.Background()

	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-harvest-lostack",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-broker-harvest-lack-secret-32b",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-harvest-lack-hmac-key-01234")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-harvest-lack-broker",
		Slug: "e2e-harvest-lack-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-broker-harvest-lack-proj",
		Slug: "e2e-broker-harvest-lack-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-harvest-lack-agent",
		Name:            "e2e-harvest-lack-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	homeDir := t.TempDir()
	sessRel := ".claude/projects/demo/session-lostack.jsonl"
	sessPath := filepath.Join(homeDir, filepath.FromSlash(sessRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, nil, 0o600))

	agentHubClient := scionhub.NewClientWithConfig(httpSrv.URL, agentTok, ag.ID)
	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:  homeDir,
		RunID:    runID,
		Harness:  "claude",
		Uploader: &lostACKUploader{inner: scionhub.NewTrajectoryUploader(agentHubClient)},
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	// 1. In-container shipper commits a 2.35 MiB segment (> broker cap) to the
	//    real Hub, then loses the ACK so entry.Pending=[0, 2352144) remains on disk.
	const pendingLen = 2_352_144
	payload := make([]byte, pendingLen)
	rng := rand.NewChaCha8([32]byte{21, 22, 23, 24, 25, 26, 27, 28})
	_, _ = rng.Read(payload)
	for i := range payload {
		if payload[i] == '\n' {
			payload[i] = 0x20
		}
	}
	payload[len(payload)-1] = '\n'
	require.NoError(t, os.WriteFile(sessPath, payload, 0o600))

	_, err = inContainerShipper.RunRound(ctx, shipper.RoundOptions{
		Final:  false,
		Reason: shipper.ReasonPeriodic,
	})
	require.NoError(t, err)

	stBefore, exists, err := shipper.LoadState(homeDir)
	require.NoError(t, err)
	require.True(t, exists)
	require.NotNil(t, stBefore.Artifacts[sessRel].Pending)
	require.Equal(t, int64(pendingLen), stBefore.Artifacts[sessRel].Pending.ByteEnd)

	// Append a small trailing turn after the committed 2.35 MiB segment.
	tail := []byte("{\"turn\":2,\"after\":\"lost-ack\"}\n")
	appendFile(t, sessPath, string(tail))

	// 2. Broker pre_delete harvest must probe the oversized Pending, see
	//    state=committed (no re-upload, no generation bump), advance the
	//    watermark, and ship only the small trailing turn at generation 0.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok)

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, rep.Trajectory)

	// Hub DB must have exactly 2 segments in generation 0: the original 2.35 MiB
	// agent-uploaded segment (never re-uploaded) + the small broker-harvested tail.
	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segs, 2, "must not bump generation or re-upload already-committed 2.35 MB segment")
	sort.Slice(segs, func(i, j int) bool { return segs[i].ByteStart < segs[j].ByteStart })
	require.Equal(t, 0, segs[0].Generation)
	require.Equal(t, int64(0), segs[0].ByteStart)
	require.Equal(t, int64(pendingLen), segs[0].ByteEnd)
	require.Equal(t, telemetrycontract.TrajectoryUploadSourceAgent, segs[0].UploadSource)
	require.Equal(t, 0, segs[1].Generation)
	require.Equal(t, int64(pendingLen), segs[1].ByteStart)
	require.Equal(t, int64(pendingLen+len(tail)), segs[1].ByteEnd)
	require.Equal(t, telemetrycontract.TrajectoryUploadSourceBrokerHarvest, segs[1].UploadSource)

	stAfter, existsAfter, err := shipper.LoadState(homeDir)
	require.NoError(t, err)
	require.True(t, existsAfter)
	require.Equal(t, 0, stAfter.Artifacts[sessRel].Generation, "generation must stay 0")
	require.Nil(t, stAfter.Artifacts[sessRel].Pending)
	require.Equal(t, int64(pendingLen+len(tail)), stAfter.Artifacts[sessRel].RawCommittedOffset)

	reassembled := reassembleGeneration(t, ctx, loc, segs, 0)
	require.Equal(t, append(payload, tail...), reassembled)
}

// uploadThenCrashBeforeCommitUploader prepares and PUTs the segment object to
// the Hub (leaving the immutable object in storage) and then simulates a crash
// before Commit so the pending row stays upload_required with object present.
type uploadThenCrashBeforeCommitUploader struct {
	client *scionhub.Client
}

func (u *uploadThenCrashBeforeCommitUploader) Ship(ctx context.Context, seg shipper.Segment) (shipper.ShipResult, error) {
	prepResp, err := u.client.PrepareTrajectorySegment(ctx, telemetrycontract.TrajectorySegmentPrepareRequest{
		Harness:            seg.Harness,
		NativeRelativePath: seg.NativeRelativePath,
		ArtifactKind:       string(seg.ArtifactKind),
		Generation:         seg.Generation,
		ByteStart:          seg.ByteStart,
		ByteEnd:            seg.ByteEnd,
		RawSHA256:          seg.RawSHA256,
		CompressedSize:     seg.CompressedSize,
		CompressedSHA256:   seg.CompressedSHA256,
		ContentEncoding:    seg.ContentEncoding,
		IncompleteTail:     seg.IncompleteTail,
		SessionID:          seg.SessionID,
		OriginHubID:        seg.OriginHubID,
	})
	if err != nil {
		return shipper.ShipResult{Outcome: shipper.OutcomeRetryable, Message: err.Error()}, err
	}
	if prepResp.Upload != nil {
		if _, err := u.client.UploadTrajectorySegment(ctx, *prepResp.Upload, seg.Compressed); err != nil {
			return shipper.ShipResult{Outcome: shipper.OutcomeRetryable, Message: err.Error()}, err
		}
	}
	// Simulate crash before Commit.
	return shipper.ShipResult{Outcome: shipper.OutcomeRetryable, Message: "crashed before commit"}, context.DeadlineExceeded
}

// TestBrokerHarvest_CrashLeftOversizedPendingUploadedUncommittedCommitsWithoutReplan
// defeats Pass 4 O2: an in-container shipper uploads a 2.35 MiB segment object
// to storage and crashes before Commit. Broker harvest probes prepare (getting
// upload_required), tries Commit(segment_id) first, succeeds without re-upload
// or generation bump, and ships any trailing bytes at generation 0.
func TestBrokerHarvest_CrashLeftOversizedPendingUploadedUncommittedCommitsWithoutReplan(t *testing.T) {
	ctx := context.Background()

	entClient := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(entClient)

	cur := experiments.Default()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture || e.Name == experiments.TokenomicsUsageLedger {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)

	srv, err := hub.New(hub.ServerConfig{
		HubID:               "hub-e2e-harvest-o2",
		DevAuthToken:        "e2e-dev-token",
		SharedSigningSecret: "test-e2e-broker-harvest-o2-secret-32by",
		BrokerAuthConfig:    hub.DefaultBrokerAuthConfig(),
		Experiments:         reg,
	}, st)
	require.NoError(t, err)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	brokerID := api.NewUUID()
	brokerKey := []byte("test-broker-harvest-o2-hmac-key-012345")
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:   brokerID,
		Name: "e2e-harvest-o2-broker",
		Slug: "e2e-harvest-o2-broker",
	}))
	require.NoError(t, st.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: brokerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now().UTC(),
		Status:    store.BrokerSecretStatusActive,
	}))

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "e2e-broker-harvest-o2-proj",
		Slug: "e2e-broker-harvest-o2-proj",
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "e2e-harvest-o2-agent",
		Name:            "e2e-harvest-o2-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           runID,
		OwnerID:         hub.DevUserID,
		CreatedBy:       hub.DevUserID,
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))

	hubID := srv.HubID()
	_, err = st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		HubID:         hubID,
		ProjectID:     proj.ID,
		AgentID:       ag.ID,
		AgentSlug:     ag.Slug,
		Harness:       "claude",
		HarnessConfig: "claude-default",
		Template:      "developer",
	})
	require.NoError(t, err)

	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   ag.ID,
		ProjectID: proj.ID,
		Scopes:    []hub.AgentTokenScope{hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, st.CreateAgentCredential(ctx, cred))

	homeDir := t.TempDir()
	sessRel := ".claude/projects/demo/session-o2.jsonl"
	sessPath := filepath.Join(homeDir, filepath.FromSlash(sessRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, nil, 0o600))

	agentHubClient := scionhub.NewClientWithConfig(httpSrv.URL, agentTok, ag.ID)
	inContainerShipper, err := shipper.New(shipper.Config{
		HomeDir:  homeDir,
		RunID:    runID,
		Harness:  "claude",
		Uploader: &uploadThenCrashBeforeCommitUploader{client: agentHubClient},
	})
	require.NoError(t, err)
	_, err = inContainerShipper.Baseline(ctx)
	require.NoError(t, err)

	const pendingLen = 2_352_144
	payload := make([]byte, pendingLen)
	rng := rand.NewChaCha8([32]byte{31, 32, 33, 34, 35, 36, 37, 38})
	_, _ = rng.Read(payload)
	for i := range payload {
		if payload[i] == '\n' {
			payload[i] = 0x20
		}
	}
	payload[len(payload)-1] = '\n'
	require.NoError(t, os.WriteFile(sessPath, payload, 0o600))

	_, err = inContainerShipper.RunRound(ctx, shipper.RoundOptions{
		Final:  false,
		Reason: shipper.ReasonPeriodic,
	})
	require.NoError(t, err)

	// Broker harvest must probe prepare (upload_required), commit the already-uploaded
	// segment_id without a 409 generation bump, and advance the watermark cleanly.
	hc, err := hubclient.New(httpSrv.URL, hubclient.WithHMACAuth(brokerID, brokerKey))
	require.NoError(t, err)
	bhc, ok := hc.(hubclient.BrokerHarvestClient)
	require.True(t, ok)

	eng := harvest.New(harvest.Config{
		Hub:   harvest.NewHubClientAdapter(bhc, brokerID),
		HubID: hubID,
	})
	rep := eng.Harvest(ctx, harvest.Target{
		AgentID:      ag.ID,
		Slug:         ag.Slug,
		ProjectID:    proj.ID,
		RunID:        runID,
		Harness:      "claude",
		HomeDir:      homeDir,
		RuntimeName:  "docker",
		HomeReadable: true,
	}, harvest.TriggerPreDelete)

	require.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeComplete, rep.Outcome, "report=%+v", rep)
	require.Equal(t, telemetrycontract.TrajectoryHarvestTrajectoryShipped, rep.Trajectory)
	require.Equal(t, 1, rep.SegmentsCommitted)

	segs, err := entClient.TrajectorySegment.Query().All(ctx)
	require.NoError(t, err)
	require.Len(t, segs, 1, "must commit existing uploaded object without generation bump or re-upload")
	require.Equal(t, 0, segs[0].Generation)
	require.Equal(t, int64(pendingLen), segs[0].ByteEnd)

	reassembled := reassembleGeneration(t, ctx, loc, segs, 0)
	require.Equal(t, payload, reassembled)
}
