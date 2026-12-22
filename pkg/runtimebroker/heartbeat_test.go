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
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// mockRuntimeBrokerService implements hubclient.RuntimeBrokerService for testing.
type mockRuntimeBrokerService struct {
	mu             sync.Mutex
	heartbeatCalls []mockHeartbeatCall
	heartbeatErr   error
	// heartbeatResp is returned by Heartbeat; nil is an older Hub's empty
	// response body.
	heartbeatResp *hubclient.BrokerHeartbeatResponse

	messageFailureReports []*hubclient.MessageFailuresReport
	messageFailureResp    *hubclient.MessageFailuresResponse

	// launchReports records every ReportAgentLaunch call, in order.
	launchReports []*mockLaunchReportCall
	// launchReportFunc, when set, computes ReportAgentLaunch's answer for
	// each report; it lets a test script a sequence of Hub answers (claim
	// applied, a checkpoint 409, a terminal "completed", ...). When nil,
	// ReportAgentLaunch answers "applied" to everything.
	launchReportFunc func(req *hubclient.AgentLaunchReport) (*hubclient.AgentLaunchReportResult, error)
	// ctxHook, when set, is called with the ctx ReportAgentLaunch actually
	// received for every call, so a test can inspect the attempt ctx a
	// launchSender call site built (e.g. its deadline) without needing the
	// call to fail or time out.
	ctxHook func(ctx context.Context)
	// workspaceDownloadFunc, when set, answers WorkspaceDownload; when nil
	// it answers a 404 (a Hub without the route).
	workspaceDownloadFunc func(ctx context.Context, brokerID, agentID string, req *api.WorkspaceDownloadRequest) (*api.WorkspaceDownloadResponse, error)
}

// mockLaunchReportCall records one ReportAgentLaunch invocation.
type mockLaunchReportCall struct {
	BrokerID string
	AgentID  string
	Report   *hubclient.AgentLaunchReport
}

type mockHeartbeatCall struct {
	BrokerID  string
	Heartbeat *hubclient.BrokerHeartbeat
	Time      time.Time
}

func (m *mockRuntimeBrokerService) Create(ctx context.Context, req *hubclient.CreateBrokerRequest) (*hubclient.CreateBrokerResponse, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) Join(ctx context.Context, req *hubclient.JoinBrokerRequest) (*hubclient.JoinBrokerResponse, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) List(ctx context.Context, opts *hubclient.ListBrokersOptions) (*hubclient.ListBrokersResponse, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) Get(ctx context.Context, brokerID string) (*hubclient.RuntimeBroker, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) Update(ctx context.Context, brokerID string, req *hubclient.UpdateBrokerRequest) (*hubclient.RuntimeBroker, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) Delete(ctx context.Context, brokerID string) error {
	return nil
}

func (m *mockRuntimeBrokerService) ListProjects(ctx context.Context, brokerID string) (*hubclient.ListBrokerProjectsResponse, error) {
	return nil, nil
}

func (m *mockRuntimeBrokerService) Heartbeat(ctx context.Context, brokerID string, status *hubclient.BrokerHeartbeat) (*hubclient.BrokerHeartbeatResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.heartbeatCalls = append(m.heartbeatCalls, mockHeartbeatCall{
		BrokerID:  brokerID,
		Heartbeat: status,
		Time:      time.Now(),
	})
	if m.heartbeatErr != nil {
		return nil, m.heartbeatErr
	}
	return m.heartbeatResp, nil
}

func (m *mockRuntimeBrokerService) ReportMessageFailures(ctx context.Context, brokerID string, req *hubclient.MessageFailuresReport) (*hubclient.MessageFailuresResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messageFailureReports = append(m.messageFailureReports, req)
	if m.messageFailureResp != nil {
		cp := *m.messageFailureResp
		return &cp, nil
	}
	return &hubclient.MessageFailuresResponse{Marked: len(req.Failures)}, nil
}

func (m *mockRuntimeBrokerService) DeliverMessage(ctx context.Context, brokerID, agentID string, req *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error) {
	return http.StatusNotFound, agentcontrol.DeliverResponse{}, nil
}

func (m *mockRuntimeBrokerService) DeliverAppReference(ctx context.Context, brokerID, agentID string, req *agentcontrol.BrokerAppReferenceRequest) (int, agentcontrol.AppReferenceResponse, error) {
	return http.StatusNotFound, agentcontrol.AppReferenceResponse{}, nil
}

func (m *mockRuntimeBrokerService) WorkspaceDownload(ctx context.Context, brokerID, agentID string, req *api.WorkspaceDownloadRequest) (*api.WorkspaceDownloadResponse, error) {
	m.mu.Lock()
	fn := m.workspaceDownloadFunc
	m.mu.Unlock()
	if fn == nil {
		return nil, &apiclient.APIError{StatusCode: http.StatusNotFound}
	}
	return fn(ctx, brokerID, agentID, req)
}

func (m *mockRuntimeBrokerService) WorkspaceUpload(ctx context.Context, brokerID, agentID string, req *api.WorkspaceUploadRequest) (*api.WorkspaceUploadResponse, error) {
	return nil, &apiclient.APIError{StatusCode: http.StatusNotFound}
}

func (m *mockRuntimeBrokerService) getHeartbeatCalls() []mockHeartbeatCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]mockHeartbeatCall{}, m.heartbeatCalls...)
}

func (m *mockRuntimeBrokerService) ReportAgentLaunch(ctx context.Context, brokerID, agentID string, req *hubclient.AgentLaunchReport) (*hubclient.AgentLaunchReportResult, error) {
	m.mu.Lock()
	m.launchReports = append(m.launchReports, &mockLaunchReportCall{BrokerID: brokerID, AgentID: agentID, Report: req})
	fn := m.launchReportFunc
	hook := m.ctxHook
	m.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	if fn == nil {
		return &hubclient.AgentLaunchReportResult{Result: hubclient.AgentLaunchReportResultApplied}, nil
	}
	// Run fn in its own goroutine and select on it against ctx, so a test's
	// fn that deliberately never returns (simulating an unresponsive Hub) is
	// still bounded by the real attemptCtx launchSender builds -- this mock
	// has no HTTP transport of its own to enforce that, unlike the real
	// hubclient.RuntimeBrokerService implementation.
	type fnResult struct {
		result *hubclient.AgentLaunchReportResult
		err    error
	}
	done := make(chan fnResult, 1)
	go func() {
		result, err := fn(req)
		done <- fnResult{result, err}
	}()
	select {
	case r := <-done:
		return r.result, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *mockRuntimeBrokerService) getLaunchReports() []*mockLaunchReportCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*mockLaunchReportCall{}, m.launchReports...)
}

// heartbeatMockManager implements agent.Manager for testing.
type heartbeatMockManager struct {
	agents []api.AgentInfo
	err    error
}

func (m *heartbeatMockManager) Provision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
	return nil, nil
}

func (m *heartbeatMockManager) Preflight(ctx context.Context, opts api.StartOptions) error {
	return nil
}

func (m *heartbeatMockManager) CleanupLaunch(ctx context.Context, handles []agent.ResourceHandle) error {
	return nil
}

func (m *heartbeatMockManager) Reprovision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error) {
	return nil, nil
}

func (m *heartbeatMockManager) Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	return nil, nil
}

func (m *heartbeatMockManager) Stop(ctx context.Context, agentID, projectPath, projectID, runID string) error {
	return nil
}

func (m *heartbeatMockManager) StopTarget(ctx context.Context, ref runtime.RunRef) error {
	return nil
}

func (m *heartbeatMockManager) Delete(ctx context.Context, agentID string, deleteFiles bool, projectPath, projectID string, removeBranch bool) (bool, error) {
	return false, nil
}

func (m *heartbeatMockManager) DeleteTarget(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, deleteFiles bool, projectPath string, removeBranch bool) (bool, error) {
	return false, nil
}

func (m *heartbeatMockManager) List(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
	return m.agents, m.err
}

func (m *heartbeatMockManager) Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	return nil
}

func (m *heartbeatMockManager) Interrupt(ctx context.Context, agentID, projectID string, cancelStatusRelay bool) error {
	return nil
}

func (m *heartbeatMockManager) SendKeys(ctx context.Context, projectID, agentSlug, expectedAgentID, keys string) error {
	return nil
}

func (m *heartbeatMockManager) SendKeysLocal(ctx context.Context, projectPath, agentSlug, expectedAgentID, keys string) error {
	return nil
}

func (m *heartbeatMockManager) Watch(ctx context.Context, agentID string) (<-chan api.StatusEvent, error) {
	return nil, nil
}

func (m *heartbeatMockManager) Close() {}

func TestHeartbeatService_StartStop(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", 100*time.Millisecond, nil, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the service
	svc.Start(ctx)

	if !svc.IsRunning() {
		t.Error("Expected service to be running after Start")
	}

	// Wait for at least one heartbeat
	time.Sleep(150 * time.Millisecond)

	// Stop the service
	svc.Stop()

	if svc.IsRunning() {
		t.Error("Expected service to not be running after Stop")
	}

	// Verify at least one heartbeat was sent
	calls := client.getHeartbeatCalls()
	if len(calls) == 0 {
		t.Error("Expected at least one heartbeat to be sent")
	}
}

func TestHeartbeatService_SendsInitialHeartbeat(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default()) // Long interval

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc.Start(ctx)
	defer svc.Stop()

	// Give it a moment for the initial heartbeat
	time.Sleep(50 * time.Millisecond)

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Errorf("Expected exactly 1 initial heartbeat, got %d", len(calls))
	}

	if calls[0].BrokerID != "test-host" {
		t.Errorf("Expected host ID 'test-host', got %q", calls[0].BrokerID)
	}

	if calls[0].Heartbeat.Status != "online" {
		t.Errorf("Expected status 'online', got %q", calls[0].Heartbeat.Status)
	}
}

func TestHeartbeatService_MinInterval(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	// Try to create with interval less than minimum
	svc := NewHeartbeatService(client, "test-host", 1*time.Millisecond, nil, nil, slog.Default())

	if svc.interval < MinHeartbeatInterval {
		t.Errorf("Interval should be at least %v, got %v", MinHeartbeatInterval, svc.interval)
	}
}

func TestHeartbeatService_ForceHeartbeat(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Errorf("Expected 1 heartbeat call, got %d", len(calls))
	}
}

// TestHeartbeatService_ReportsReprovisionCapability is the design §3.4
// Amendment A2.2(b) regression test: every heartbeat must report
// Capabilities.Reprovision=true, since that is what lets an already-joined
// remote broker's capabilities self-heal after an upgrade without a manual
// --force re-registration (the hub refreshes its stored capabilities from
// this field — see hub handlers_runtime_brokers.go's heartbeat handler).
func TestHeartbeatService_ReportsReprovisionCapability(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 heartbeat call, got %d", len(calls))
	}
	hb := calls[0].Heartbeat
	if hb.Capabilities == nil {
		t.Fatal("expected the heartbeat to include Capabilities")
	}
	if !hb.Capabilities.Reprovision {
		t.Error("expected Capabilities.Reprovision to be true on every heartbeat")
	}
	if !hb.Capabilities.Sync || !hb.Capabilities.Attach {
		t.Error("expected Sync and Attach capabilities to still be reported")
	}
}

// TestHeartbeatService_ReportsEmptyPerAgentWorkspaceCapability pins that
// every heartbeat advertises empty-per-agent support (design #2703 P2), so
// the hub's dispatch gate admits this broker for such projects and an
// upgraded, already-joined broker self-heals its stored capabilities.
func TestHeartbeatService_ReportsEmptyPerAgentWorkspaceCapability(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}
	calls := client.getHeartbeatCalls()
	if len(calls) != 1 || calls[0].Heartbeat.Capabilities == nil {
		t.Fatalf("expected 1 heartbeat with capabilities, got %d calls", len(calls))
	}
	if !calls[0].Heartbeat.Capabilities.EmptyPerAgentWorkspace {
		t.Error("expected Capabilities.EmptyPerAgentWorkspace to be true on every heartbeat")
	}
}

// noEmptyPerAgentTestRuntime is a MockRuntime that opts out of the optional
// runtime.EmptyPerAgentCapableRuntime capability, as Cloud Run does.
type noEmptyPerAgentTestRuntime struct {
	*runtime.MockRuntime
}

func (r *noEmptyPerAgentTestRuntime) SupportsEmptyPerAgentWorkspace() bool { return false }

var _ runtime.EmptyPerAgentCapableRuntime = (*noEmptyPerAgentTestRuntime)(nil)

// TestHeartbeatService_EmptyPerAgentFollowsDefaultRuntime pins that the
// heartbeat's EmptyPerAgentWorkspace reflects the default runtime, like
// Attach: false when it opts out (Cloud Run), so the hub never routes an
// empty-per-agent project to a broker that would reject it at Run.
func TestHeartbeatService_EmptyPerAgentFollowsDefaultRuntime(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())
	svc.SetDefaultRuntime(&noEmptyPerAgentTestRuntime{MockRuntime: &runtime.MockRuntime{}})
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}
	calls := client.getHeartbeatCalls()
	if len(calls) != 1 || calls[0].Heartbeat.Capabilities == nil {
		t.Fatalf("expected 1 heartbeat with capabilities, got %d calls", len(calls))
	}
	if calls[0].Heartbeat.Capabilities.EmptyPerAgentWorkspace {
		t.Error("Capabilities.EmptyPerAgentWorkspace = true, want false for a default runtime that opts out")
	}
}

func TestHeartbeatService_IncludesAgentInfo(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	manager := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "agent-1", ProjectID: "project-1", Phase: "running", Activity: "thinking"},
			{Name: "agent-2", ProjectID: "project-1", Phase: "running", Activity: "waiting_for_input"},
			{Name: "agent-3", Project: "project-2", Phase: "running", Activity: "completed"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, manager, nil, slog.Default())
	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 2 {
		t.Errorf("Expected 2 projects in heartbeat, got %d", len(heartbeat.Projects))
	}

	// Check project counts
	projectCounts := make(map[string]int)
	for _, g := range heartbeat.Projects {
		projectCounts[g.ProjectID] = g.AgentCount
	}

	if projectCounts["project-1"] != 2 {
		t.Errorf("Expected project-1 to have 2 agents, got %d", projectCounts["project-1"])
	}
	if projectCounts["project-2"] != 1 {
		t.Errorf("Expected project-2 to have 1 agent, got %d", projectCounts["project-2"])
	}
}

// TestHeartbeatService_ReportsRunIDLabel: each listed entry carries its
// scion.run_id label (ptone/scion#3661); an unlabelled entry carries none.
func TestHeartbeatService_ReportsRunIDLabel(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	manager := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "labelled", ProjectID: "project-1", Phase: "running", RunID: "run-1"},
			{Name: "unlabelled", ProjectID: "project-1", Phase: "running"},
		},
	}
	svc := NewHeartbeatService(client, "test-host", time.Hour, manager, nil, slog.Default())
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}
	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}
	got := map[string]string{}
	for _, p := range calls[0].Heartbeat.Projects {
		for _, a := range p.Agents {
			got[a.Slug] = a.RunID
		}
	}
	if got["labelled"] != "run-1" {
		t.Errorf("labelled entry RunID = %q, want run-1", got["labelled"])
	}
	if v, ok := got["unlabelled"]; !ok || v != "" {
		t.Errorf("unlabelled entry RunID = %q (reported %v), want empty", v, ok)
	}
}

// TestHeartbeatService_ReportsAgentID: each entry carries its Hub agent ID,
// from AgentInfo.ID or else the agent_id label, and none when neither is
// known or the value is not a UUID, such as a legacy container's name label
// (ptone/scion#7930).
func TestHeartbeatService_ReportsAgentID(t *testing.T) {
	id1, id2 := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	client := &mockRuntimeBrokerService{}
	manager := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "by-id", ProjectID: "project-1", Phase: "running", ID: id1, Labels: map[string]string{api.LabelAgentID: id2}},
			{Name: "by-label", ProjectID: "project-1", Phase: "running", Labels: map[string]string{api.LabelAgentID: id2}},
			{Name: "legacy", ProjectID: "project-1", Phase: "running", Labels: map[string]string{api.LabelAgentID: "legacy"}},
			{Name: "upper", ProjectID: "project-1", Phase: "running", Labels: map[string]string{api.LabelAgentID: "{" + strings.ToUpper(id2) + "}"}},
			{Name: "unknown", ProjectID: "project-1", Phase: "running"},
		},
	}
	svc := NewHeartbeatService(client, "test-host", time.Hour, manager, nil, slog.Default())
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}
	got := map[string]string{}
	for _, p := range client.getHeartbeatCalls()[0].Heartbeat.Projects {
		for _, a := range p.Agents {
			got[a.Slug] = a.AgentID
		}
	}
	want := map[string]string{"by-id": id1, "by-label": id2, "legacy": "", "upper": id2, "unknown": ""}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("agent IDs = %v, want %v", got, want)
	}
}

func TestHeartbeatService_IncludesPhaseActivity(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	manager := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{
				Name:      "agent-structured",
				ProjectID: "project-1",
				Phase:     "running",
				Activity:  "thinking",
			},
			{
				Name:      "agent-waiting",
				ProjectID: "project-1",
				Phase:     "running",
				Activity:  "waiting_for_input",
			},
			{
				Name:      "agent-stopped",
				ProjectID: "project-1",
				Phase:     "stopped",
			},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, manager, nil, slog.Default())
	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 1 {
		t.Fatalf("Expected 1 project in heartbeat, got %d", len(heartbeat.Projects))
	}

	project := heartbeat.Projects[0]
	if len(project.Agents) != 3 {
		t.Fatalf("Expected 3 agents, got %d", len(project.Agents))
	}

	// Build a map by slug for easy lookup
	agentMap := make(map[string]hubclient.AgentHeartbeat)
	for _, a := range project.Agents {
		agentMap[a.Slug] = a
	}

	// Verify structured fields flow through
	structured := agentMap["agent-structured"]
	if structured.Phase != "running" {
		t.Errorf("agent-structured Phase = %q, want %q", structured.Phase, "running")
	}
	if structured.Activity != "thinking" {
		t.Errorf("agent-structured Activity = %q, want %q", structured.Activity, "thinking")
	}
	if structured.Status != "thinking" {
		t.Errorf("agent-structured Status = %q, want %q", structured.Status, "thinking")
	}

	waiting := agentMap["agent-waiting"]
	if waiting.Phase != "running" {
		t.Errorf("agent-waiting Phase = %q, want %q", waiting.Phase, "running")
	}
	if waiting.Activity != "waiting_for_input" {
		t.Errorf("agent-waiting Activity = %q, want %q", waiting.Activity, "waiting_for_input")
	}

	stopped := agentMap["agent-stopped"]
	if stopped.Phase != "stopped" {
		t.Errorf("agent-stopped Phase = %q, want %q", stopped.Phase, "stopped")
	}
	if stopped.Activity != "" {
		t.Errorf("agent-stopped Activity = %q, want empty", stopped.Activity)
	}
}

func TestHeartbeatService_DisplayFailedStartIsNotEvidence(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, ".scion")
	slug := "pending-agent"
	projectID := "11111111-1111-4111-8111-111111111111"
	agentID := "22222222-2222-4222-8222-222222222222"
	agentDir := filepath.Join(projectDir, "agents", slug)
	if err := os.MkdirAll(filepath.Join(agentDir, "home"), 0755); err != nil {
		t.Fatal(err)
	}
	// This project directory lives in the workspace, and the display
	// record has the shape of a failed start for the listed run.
	if err := os.WriteFile(filepath.Join(agentDir, agent.HostStateFile), []byte(`{"runId":"run-2","startFailedRunId":"run-2"}`), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		phase, status string
		code          *int
	}{
		{phase: "starting", status: "Pending"},
		{phase: "stopped", status: "Exited (0)", code: new(int)},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			rt := &runtime.MockRuntime{ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{Name: slug, ID: agentID, ProjectID: projectID, ProjectPath: projectDir, RunID: "run-2",
					ContainerStatus: tc.status, Phase: tc.phase, ExitCode: tc.code, Runtime: "kubernetes",
					Labels: map[string]string{api.LabelAgentID: agentID, api.LabelRunID: "run-2", projectkeys.LabelProjectID: projectID},
				}}, nil
			}}
			mgr := agent.NewManager(rt)
			defer mgr.Close()
			displayed, err := mgr.List(context.Background(), nil)
			if err != nil || len(displayed) != 1 || displayed[0].Phase != "error" {
				t.Fatalf("local display did not keep the failed-start overlay: %v, %+v", err, displayed)
			}
			client := &mockRuntimeBrokerService{}
			svc := NewHeartbeatService(client, "test-host", time.Hour, mgr, nil, slog.Default())
			if err := svc.ForceHeartbeat(context.Background()); err != nil {
				t.Fatal(err)
			}
			sent := client.getHeartbeatCalls()[0].Heartbeat.Projects[0].Agents[0]
			if sent.Phase != tc.phase {
				t.Fatalf("heartbeat did not retain the runtime phase: %+v", sent)
			}
			if sent.StartFailed {
				t.Fatalf("display status unexpectedly carried authoritative failed-start evidence: %+v", sent)
			}
		})
	}
}

func TestHeartbeatService_ForwardsFailedStartEvidence(t *testing.T) {
	projectID := "11111111-1111-4111-8111-111111111111"
	agentID := "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name, project, agent, run, status string
		want                              bool
	}{
		{"failed pending current run", projectID, agentID, "run-2", "Pending", true},
		{"different run", projectID, agentID, "run-3", "Pending", false},
		{"different agent", projectID, "33333333-3333-4333-8333-333333333333", "run-2", "Pending", false},
		{"different project", "44444444-4444-4444-8444-444444444444", agentID, "run-2", "Pending", false},
		{"missing run", projectID, agentID, "", "Pending", false},
		{"runtime now live", projectID, agentID, "run-2", "Running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &failedStartTracker{}
			finish := tracker.trackDispatch(projectID, agentID, "run-2")("run-2")
			finish(true)
			client := &mockRuntimeBrokerService{}
			manager := &heartbeatMockManager{agents: []api.AgentInfo{{
				Name: "failed-start", ID: tc.agent, ProjectID: tc.project, RunID: tc.run, Phase: "starting", ContainerStatus: tc.status,
			}}}
			svc := NewHeartbeatService(client, "test-host", time.Hour, manager, nil, slog.Default())
			svc.failedStarts = tracker
			if err := svc.ForceHeartbeat(context.Background()); err != nil {
				t.Fatal(err)
			}
			sent := client.getHeartbeatCalls()[0].Heartbeat.Projects[0].Agents[0]
			if sent.StartFailed != tc.want {
				t.Fatalf("failed-start evidence = %v, want %v: %+v", sent.StartFailed, tc.want, sent)
			}
			if tc.want && sent.Phase != "error" {
				t.Fatalf("failed pending start reported as %+v", sent)
			}
			if !tc.want && sent.Phase != "starting" {
				t.Fatalf("unconfirmed start reported as %+v", sent)
			}
		})
	}
}

func TestFailedStartTracker_ReplacedAttempts(t *testing.T) {
	tracker := &failedStartTracker{}
	if finish := tracker.trackDispatch("project", "agent", "run-1")("other-run"); finish != nil {
		t.Fatal("callback accepted a run other than its dispatch")
	}
	old := tracker.trackDispatch("project", "agent", "run-1")("run-1")
	current := tracker.trackDispatch("project", "agent", "run-2")("run-2")
	old(true)
	if tracker.confirmed("project", "agent", "run-1") || tracker.confirmed("project", "agent", "run-2") {
		t.Fatal("old attempt produced failure evidence after replacement")
	}
	current(true)
	if !tracker.confirmed("project", "agent", "run-2") {
		t.Fatal("current failed attempt was not recorded")
	}
	retry := tracker.trackDispatch("project", "agent", "run-2")("run-2")
	if tracker.confirmed("project", "agent", "run-2") {
		t.Fatal("new attempt retained the previous failure")
	}
	retry(false)
	if tracker.confirmed("project", "agent", "run-2") {
		t.Fatal("successful attempt reported failed")
	}
}

func TestHeartbeatService_DoubleStart(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc.Start(ctx)
	svc.Start(ctx) // Should be a no-op
	defer svc.Stop()

	if !svc.IsRunning() {
		t.Error("Expected service to be running")
	}
}

func TestHeartbeatService_DoubleStop(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc.Start(ctx)
	svc.Stop()
	svc.Stop() // Should be a no-op

	if svc.IsRunning() {
		t.Error("Expected service to not be running")
	}
}

func TestHeartbeatService_ContextCancellation(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	ctx, cancel := context.WithCancel(context.Background())

	svc.Start(ctx)

	// Cancel the context
	cancel()

	// Wait a moment for the goroutine to exit
	time.Sleep(50 * time.Millisecond)

	// Service should have stopped
	// Note: The service goroutine exits but IsRunning may still return true
	// until Stop is called to clean up. This is expected behavior.
}

func TestHeartbeatService_StopNotStarted(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	svc := NewHeartbeatService(client, "test-host", time.Hour, nil, nil, slog.Default())

	// Stop without starting should be a no-op
	svc.Stop()

	if svc.IsRunning() {
		t.Error("Service should not be running")
	}
}

func TestDefaultHeartbeatConfig(t *testing.T) {
	cfg := DefaultHeartbeatConfig()

	if cfg.Interval != DefaultHeartbeatInterval {
		t.Errorf("Expected interval %v, got %v", DefaultHeartbeatInterval, cfg.Interval)
	}
	if !cfg.Enabled {
		t.Error("Expected Enabled to be true by default")
	}
}

func TestHeartbeatService_IncludesAuxiliaryRuntimes(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	// Default manager has docker agents
	defaultMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "docker-agent", ProjectID: "project-1", Phase: "running"},
		},
	}

	// Auxiliary manager has K8s agents
	auxMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "k8s-agent", ProjectID: "project-1", Phase: "running", Activity: "thinking"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())
	svc.auxiliaryManagers = func() []agent.Manager { return []agent.Manager{auxMgr} }

	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 1 {
		t.Fatalf("Expected 1 project, got %d", len(heartbeat.Projects))
	}

	project := heartbeat.Projects[0]
	if project.AgentCount != 2 {
		t.Errorf("Expected 2 agents (docker + k8s), got %d", project.AgentCount)
	}

	agentMap := make(map[string]hubclient.AgentHeartbeat)
	for _, ag := range project.Agents {
		agentMap[ag.Slug] = ag
	}
	if _, ok := agentMap["k8s-agent"]; !ok {
		t.Error("Expected k8s-agent from auxiliary runtime in heartbeat")
	}
}

// TestHeartbeatService_AuxiliaryRuntimeSlugCollisionAcrossProjects is a
// regression test for cross-project agent slug collisions. When a
// default-runtime agent and an auxiliary-runtime agent share the same slug but
// belong to different projects, both must be reported in the heartbeat.
// Previously the auxiliary agent was deduplicated away by slug alone, so its
// status never reached the Hub and it appeared stuck at its last-known phase
// (e.g. "starting") forever.
func TestHeartbeatService_AuxiliaryRuntimeSlugCollisionAcrossProjects(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	// Default-runtime "coordinator" lives in project-1.
	defaultMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "coordinator", ProjectID: "project-1", Phase: "running", Activity: "thinking"},
		},
	}

	// Auxiliary-runtime "coordinator" lives in a different project, project-2.
	auxMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "coordinator", ProjectID: "project-2", Phase: "running", Activity: "working"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())
	svc.auxiliaryManagers = func() []agent.Manager { return []agent.Manager{auxMgr} }

	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 2 {
		t.Fatalf("Expected 2 projects (project-1 and project-2), got %d", len(heartbeat.Projects))
	}

	// Both projects must report their "coordinator" agent with its own status.
	byProject := make(map[string][]hubclient.AgentHeartbeat)
	for _, p := range heartbeat.Projects {
		byProject[p.ProjectID] = p.Agents
	}

	p1 := byProject["project-1"]
	if len(p1) != 1 || p1[0].Slug != "coordinator" || p1[0].Activity != "thinking" {
		t.Errorf("project-1 coordinator missing or wrong status: %+v", p1)
	}

	p2 := byProject["project-2"]
	if len(p2) != 1 || p2[0].Slug != "coordinator" || p2[0].Activity != "working" {
		t.Errorf("project-2 coordinator missing or wrong status (dropped by slug-only dedup?): %+v", p2)
	}
}

// TestHeartbeatService_ForwardsStartingAgent (ptone/scion#4756): an agent
// the manager lists with Phase and ContainerStatus "starting" (a start the
// runtime has not confirmed, for example one interrupted by a crash) is
// reported to the hub with those values, so the hub does not treat it as
// missing.
func TestHeartbeatService_ForwardsStartingAgent(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	mgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "starter", ProjectID: "project-1", Phase: "starting", ContainerStatus: "starting"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, mgr, nil, slog.Default())
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}
	var found []hubclient.AgentHeartbeat
	for _, p := range calls[0].Heartbeat.Projects {
		if p.ProjectID != "project-1" {
			continue
		}
		for _, a := range p.Agents {
			if a.Slug == "starter" {
				found = append(found, a)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("starting agent reported %d times in project-1, want 1: %+v", len(found), calls[0].Heartbeat.Projects)
	}
	got := found[0]
	if got.Phase != "starting" || got.ContainerStatus != "starting" || got.Status != "starting" {
		t.Errorf("starting agent reported as Phase=%q ContainerStatus=%q Status=%q, want all \"starting\"", got.Phase, got.ContainerStatus, got.Status)
	}
}

// TestHeartbeatService_AuxiliaryRuntimeDedupSameAgent verifies the dedup still
// collapses the *same* agent (same slug and project) reported by both the
// default and auxiliary managers, so it is not double-counted.
func TestHeartbeatService_AuxiliaryRuntimeDedupSameAgent(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	defaultMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "coordinator", ProjectID: "project-1", Phase: "running"},
		},
	}
	auxMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "coordinator", ProjectID: "project-1", Phase: "running"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())
	svc.auxiliaryManagers = func() []agent.Manager { return []agent.Manager{auxMgr} }

	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 1 {
		t.Fatalf("Expected 1 project, got %d", len(heartbeat.Projects))
	}
	if got := heartbeat.Projects[0].AgentCount; got != 1 {
		t.Errorf("Expected the same agent to be deduplicated to 1, got %d", got)
	}
}

// TestHeartbeatService_DedupedEntryReportedWithRunLabel: an agent listed by
// the default and an auxiliary runtime is reported once, and the auxiliary
// entry goes with it as an OtherEntries item carrying its target and run
// label; the inventory says every entry's label is reported only while
// every target is identified and listed (ptone/scion#3661).
func TestHeartbeatService_DedupedEntryReportedWithRunLabel(t *testing.T) {
	newSvc := func(auxErr error, auxName string) (*HeartbeatService, *mockRuntimeBrokerService) {
		client := &mockRuntimeBrokerService{}
		defaultMgr := &namedHeartbeatManager{name: "docker", heartbeatMockManager: heartbeatMockManager{
			agents: []api.AgentInfo{{Name: "coordinator", ProjectID: "project-1", Phase: "running", RunID: "run-default"}},
		}}
		auxMgr := &namedHeartbeatManager{name: auxName, targetID: k8sTargetA, heartbeatMockManager: heartbeatMockManager{
			agents: []api.AgentInfo{{Name: "coordinator", ProjectID: "project-1", Phase: "running", RunID: "run-aux"}},
			err:    auxErr,
		}}
		if auxName == "" {
			auxMgr.targetID = ""
		}
		svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())
		svc.auxiliaryManagers = func() []agent.Manager { return []agent.Manager{auxMgr} }
		return svc, client
	}

	svc, client := newSvc(nil, "kubernetes")
	hb := lastHeartbeat(t, svc, client)
	if !hb.Inventory.RunLabels {
		t.Fatalf("inventory must report RunLabels: %+v", hb.Inventory)
	}
	if len(hb.Projects) != 1 || len(hb.Projects[0].Agents) != 1 {
		t.Fatalf("expected one reported agent, got %+v", hb.Projects)
	}
	ag := hb.Projects[0].Agents[0]
	if ag.RunID != "run-default" || ag.RuntimeTarget != "docker" {
		t.Errorf("reported entry = %q on %q, want run-default on docker", ag.RunID, ag.RuntimeTarget)
	}
	want := []hubclient.AgentRuntimeEntry{{RuntimeTarget: k8sTargetA, RunID: "run-aux"}}
	if !reflect.DeepEqual(ag.OtherEntries, want) {
		t.Errorf("OtherEntries = %+v, want %+v", ag.OtherEntries, want)
	}

	// A failed listing, or an unidentified target, may hide entries.
	svc, client = newSvc(errors.New("forbidden"), "kubernetes")
	if hb := lastHeartbeat(t, svc, client); hb.Inventory.RunLabels {
		t.Error("RunLabels must be false when a target's listing failed")
	}
	svc, client = newSvc(nil, "")
	if hb := lastHeartbeat(t, svc, client); hb.Inventory.RunLabels {
		t.Error("RunLabels must be false when a target is unidentified")
	}
}

// TestHeartbeatService_DefaultManagerFailsFallsBackToAuxiliary verifies that
// when the default manager's List() returns an error (e.g. the runtime binary
// is missing), the heartbeat still collects agents from auxiliary managers
// instead of short-circuiting with nil.
func TestHeartbeatService_DefaultManagerFailsFallsBackToAuxiliary(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	// Default manager fails (simulating missing "container" binary on macOS)
	defaultMgr := &heartbeatMockManager{
		err: fmt.Errorf("exec: \"container\": executable file not found in $PATH"),
	}

	// Auxiliary manager (e.g. podman) has agents
	auxMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "podman-agent-1", ProjectID: "project-1", Phase: "running", Activity: "thinking"},
			{Name: "podman-agent-2", ProjectID: "project-1", Phase: "running", Activity: "working"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())
	svc.auxiliaryManagers = func() []agent.Manager { return []agent.Manager{auxMgr} }

	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if len(heartbeat.Projects) != 1 {
		t.Fatalf("Expected 1 project from auxiliary runtime, got %d", len(heartbeat.Projects))
	}

	project := heartbeat.Projects[0]
	if project.ProjectID != "project-1" {
		t.Errorf("Expected project ID 'project-1', got %q", project.ProjectID)
	}
	if project.AgentCount != 2 {
		t.Errorf("Expected 2 agents from auxiliary runtime, got %d", project.AgentCount)
	}

	// Verify both agents are present
	agentMap := make(map[string]hubclient.AgentHeartbeat)
	for _, ag := range project.Agents {
		agentMap[ag.Slug] = ag
	}
	if _, ok := agentMap["podman-agent-1"]; !ok {
		t.Error("Expected podman-agent-1 from auxiliary runtime in heartbeat")
	}
	if _, ok := agentMap["podman-agent-2"]; !ok {
		t.Error("Expected podman-agent-2 from auxiliary runtime in heartbeat")
	}
}

// TestHeartbeatService_DefaultManagerFailsNoAuxiliary verifies that when the
// default manager fails and there are no auxiliary managers, the heartbeat
// still sends successfully with no project data (rather than crashing).
func TestHeartbeatService_DefaultManagerFailsNoAuxiliary(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	defaultMgr := &heartbeatMockManager{
		err: fmt.Errorf("exec: \"container\": executable file not found in $PATH"),
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, defaultMgr, nil, slog.Default())

	err := svc.ForceHeartbeat(context.Background())
	if err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if heartbeat.Status != "online" {
		t.Errorf("Expected status 'online', got %q", heartbeat.Status)
	}
	if len(heartbeat.Projects) != 0 {
		t.Errorf("Expected 0 projects when default manager fails and no auxiliary, got %d", len(heartbeat.Projects))
	}
}

// TestHeartbeatService_SwapManagerUpdatesRuntime verifies that calling
// SwapManager replaces the agent manager used by the heartbeat, so that
// after a runtime swap (e.g. from a missing "container" binary to
// podman), the heartbeat uses the new working manager instead of the
// stale one that was captured at construction time.
func TestHeartbeatService_SwapManagerUpdatesRuntime(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	// Original manager fails (simulates missing "container" binary)
	oldMgr := &heartbeatMockManager{
		err: fmt.Errorf("exec: \"container\": executable file not found in $PATH"),
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, oldMgr, nil, slog.Default())

	// First heartbeat: old manager fails, no agents reported
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat (before swap) failed: %v", err)
	}
	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}
	if len(calls[0].Heartbeat.Projects) != 0 {
		t.Errorf("Expected 0 projects before swap, got %d", len(calls[0].Heartbeat.Projects))
	}

	// Swap to a working manager (simulates runtime detection fixing the binary)
	newMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "agent-1", ProjectID: "project-1", Phase: "running"},
		},
	}
	svc.SwapManager(newMgr)

	// Second heartbeat: new manager works, agents are reported
	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat (after swap) failed: %v", err)
	}
	calls = client.getHeartbeatCalls()
	if len(calls) != 2 {
		t.Fatalf("Expected 2 heartbeat calls, got %d", len(calls))
	}
	heartbeat := calls[1].Heartbeat
	if len(heartbeat.Projects) != 1 {
		t.Fatalf("Expected 1 project after swap, got %d", len(heartbeat.Projects))
	}
	if heartbeat.Projects[0].AgentCount != 1 {
		t.Errorf("Expected 1 agent after swap, got %d", heartbeat.Projects[0].AgentCount)
	}
}

// TestHeartbeatService_SwapManagerToNil verifies that swapping the manager
// to nil (e.g. when the runtime is removed) gracefully produces an empty
// heartbeat rather than panicking.
func TestHeartbeatService_SwapManagerToNil(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	mgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "agent-1", ProjectID: "project-1", Phase: "running"},
		},
	}
	svc := NewHeartbeatService(client, "test-host", time.Hour, mgr, nil, slog.Default())

	// Swap to nil
	svc.SwapManager(nil)

	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat after swap to nil failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}
	if len(calls[0].Heartbeat.Projects) != 0 {
		t.Errorf("Expected 0 projects after swap to nil, got %d", len(calls[0].Heartbeat.Projects))
	}
}

// TestHeartbeatService_ConcurrentSwapDuringHeartbeat exercises SwapManager
// racing with ForceHeartbeat to verify there are no data races. This test
// is primarily useful under `go test -race`.
func TestHeartbeatService_ConcurrentSwapDuringHeartbeat(t *testing.T) {
	client := &mockRuntimeBrokerService{}

	initialMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "agent-old", ProjectID: "proj-1", Phase: "running"},
		},
	}
	swappedMgr := &heartbeatMockManager{
		agents: []api.AgentInfo{
			{Name: "agent-new", ProjectID: "proj-1", Phase: "running"},
		},
	}

	svc := NewHeartbeatService(client, "test-host", time.Hour, initialMgr, nil, slog.Default())

	// Run concurrent heartbeats and swaps. The race detector will flag any
	// unsynchronised access to the manager field.
	var wg sync.WaitGroup
	const iterations = 50

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = svc.ForceHeartbeat(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if i%2 == 0 {
				svc.SwapManager(swappedMgr)
			} else {
				svc.SwapManager(initialMgr)
			}
		}
	}()

	wg.Wait()

	// Sanity: at least some heartbeats were sent
	calls := client.getHeartbeatCalls()
	if len(calls) == 0 {
		t.Fatal("Expected at least one heartbeat call")
	}
}

func TestHeartbeatService_ManagerReturnsEmptyList(t *testing.T) {
	client := &mockRuntimeBrokerService{}
	mgr := &heartbeatMockManager{agents: nil, err: nil}
	svc := NewHeartbeatService(client, "broker-1", time.Hour, mgr, nil, slog.Default())

	if err := svc.ForceHeartbeat(context.Background()); err != nil {
		t.Fatalf("ForceHeartbeat failed: %v", err)
	}

	calls := client.getHeartbeatCalls()
	if len(calls) != 1 {
		t.Fatalf("Expected 1 heartbeat call, got %d", len(calls))
	}

	heartbeat := calls[0].Heartbeat
	if heartbeat.Status != "online" {
		t.Errorf("Expected status 'online', got %q", heartbeat.Status)
	}
	if len(heartbeat.Projects) != 0 {
		t.Errorf("Expected 0 projects when manager returns empty list, got %d", len(heartbeat.Projects))
	}
}

func TestHeartbeatService_DetailMessageFiltering(t *testing.T) {
	const staleRefusal = "agent start refused: workspace policy check failed"
	const authLost = "AUTH_LOST: Hub token expired and could not be refreshed"

	cases := []struct {
		name        string
		agent       api.AgentInfo
		wantMessage string
	}{
		{
			name: "running idle suppresses stale detail.message",
			agent: api.AgentInfo{
				Name: "a1", Project: "p1", Phase: "running", Activity: "idle",
				Detail: &api.AgentDetail{Message: staleRefusal},
			},
			wantMessage: "",
		},
		{
			name: "running working suppresses stale detail.message",
			agent: api.AgentInfo{
				Name: "a2", Project: "p1", Phase: "running", Activity: "working",
				Detail: &api.AgentDetail{Message: staleRefusal},
			},
			wantMessage: "",
		},
		{
			name: "running harness_error preserves detail.message",
			agent: api.AgentInfo{
				Name: "a3", Project: "p1", Phase: "running", Activity: "harness_error",
				Detail: &api.AgentDetail{Message: "model API error 500"},
			},
			wantMessage: "model API error 500",
		},
		{
			name: "running AUTH_LOST preserves detail.message",
			agent: api.AgentInfo{
				Name: "a4", Project: "p1", Phase: "running", Activity: "idle",
				Detail: &api.AgentDetail{Message: authLost},
			},
			wantMessage: authLost,
		},
		{
			name: "error phase preserves detail.message",
			agent: api.AgentInfo{
				Name: "a5", Project: "p1", Phase: "error",
				Detail: &api.AgentDetail{Message: staleRefusal},
			},
			wantMessage: staleRefusal,
		},
		{
			name: "stopped phase preserves detail.message",
			agent: api.AgentInfo{
				Name: "a6", Project: "p1", Phase: "stopped", Activity: "limits_exceeded",
				Detail: &api.AgentDetail{Message: "limits exceeded"},
			},
			wantMessage: "limits exceeded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockRuntimeBrokerService{}
			mgr := &heartbeatMockManager{agents: []api.AgentInfo{tc.agent}}
			svc := NewHeartbeatService(client, "broker-1", time.Hour, mgr, nil, slog.Default())
			if err := svc.ForceHeartbeat(context.Background()); err != nil {
				t.Fatalf("ForceHeartbeat failed: %v", err)
			}
			calls := client.getHeartbeatCalls()
			if len(calls) != 1 || len(calls[0].Heartbeat.Projects) != 1 || len(calls[0].Heartbeat.Projects[0].Agents) != 1 {
				t.Fatalf("unexpected heartbeat shape: %+v", calls)
			}
			got := calls[0].Heartbeat.Projects[0].Agents[0].Message
			if got != tc.wantMessage {
				t.Errorf("heartbeat Message = %q, want %q", got, tc.wantMessage)
			}
		})
	}
}
