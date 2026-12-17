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

package templatecache

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// mockTemplateService is a mock implementation of hubclient.TemplateService.
type mockTemplateService struct {
	getFunc             func(ctx context.Context, templateID string) (*hubclient.Template, error)
	requestDownloadURLs func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error)
	downloadFileFunc    func(ctx context.Context, url string) ([]byte, error)
}

func (m *mockTemplateService) List(ctx context.Context, opts *hubclient.ListTemplatesOptions) (*hubclient.ListTemplatesResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) Get(ctx context.Context, templateID string) (*hubclient.Template, error) {
	if m.getFunc != nil {
		return m.getFunc(ctx, templateID)
	}
	return nil, nil
}

func (m *mockTemplateService) Create(ctx context.Context, req *hubclient.CreateTemplateRequest) (*hubclient.CreateTemplateResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) Delete(ctx context.Context, templateID string) error {
	return nil
}

func (m *mockTemplateService) Clone(ctx context.Context, templateID string, req *hubclient.CloneTemplateRequest) (*hubclient.Template, error) {
	return nil, nil
}

func (m *mockTemplateService) Reimport(ctx context.Context, templateID string, sourceURL string) (*hubclient.ReimportTemplateResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) ImportResources(ctx context.Context, req *hubclient.ImportResourcesRequest) (*hubclient.ImportResourcesResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) DiscoverResources(ctx context.Context, req *hubclient.DiscoverResourcesRequest) (*hubclient.DiscoverResourcesResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) RequestUploadURLs(ctx context.Context, templateID string, files []hubclient.FileUploadRequest) (*hubclient.UploadResponse, error) {
	return nil, nil
}

func (m *mockTemplateService) Finalize(ctx context.Context, templateID string, manifest *hubclient.TemplateManifest, expectedContentHash, uploadID string) (*hubclient.Template, error) {
	return nil, nil
}

func (m *mockTemplateService) RequestDownloadURLs(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
	if m.requestDownloadURLs != nil {
		return m.requestDownloadURLs(ctx, templateID)
	}
	return nil, nil
}

func (m *mockTemplateService) UploadFile(ctx context.Context, url string, method string, headers map[string]string, content io.Reader) error {
	return nil
}

func (m *mockTemplateService) DownloadFile(ctx context.Context, url string) ([]byte, error) {
	if m.downloadFileFunc != nil {
		return m.downloadFileFunc(ctx, url)
	}
	return nil, nil
}

func (m *mockTemplateService) Validate(ctx context.Context, templateID string) (*hubclient.ValidationReport, error) {
	return nil, nil
}

// mockHubClient is a mock implementation of hubclient.Client.
type mockHubClient struct {
	templates      hubclient.TemplateService
	harnessConfigs hubclient.HarnessConfigService
}

func (m *mockHubClient) Agents() hubclient.AgentService                                   { return nil }
func (m *mockHubClient) ProjectAgents(projectID string) hubclient.AgentService            { return nil }
func (m *mockHubClient) Projects() hubclient.ProjectService                               { return nil }
func (m *mockHubClient) RuntimeBrokers() hubclient.RuntimeBrokerService                   { return nil }
func (m *mockHubClient) Templates() hubclient.TemplateService                             { return m.templates }
func (m *mockHubClient) HarnessConfigs() hubclient.HarnessConfigService                   { return m.harnessConfigs }
func (m *mockHubClient) Workspace() hubclient.WorkspaceService                            { return nil }
func (m *mockHubClient) Users() hubclient.UserService                                     { return nil }
func (m *mockHubClient) Env() hubclient.EnvService                                        { return nil }
func (m *mockHubClient) Secrets() hubclient.SecretService                                 { return nil }
func (m *mockHubClient) Auth() hubclient.AuthService                                      { return nil }
func (m *mockHubClient) Experiments() hubclient.ExperimentService                         { return nil }
func (m *mockHubClient) Tokens() hubclient.TokenService                                   { return nil }
func (m *mockHubClient) MCPGrants() hubclient.MCPGrantService                             { return nil }
func (m *mockHubClient) Notifications() hubclient.NotificationService                     { return nil }
func (m *mockHubClient) Subscriptions() hubclient.SubscriptionService                     { return nil }
func (m *mockHubClient) SubscriptionTemplates() hubclient.SubscriptionTemplateService     { return nil }
func (m *mockHubClient) ScheduledEvents(projectID string) hubclient.ScheduledEventService { return nil }
func (m *mockHubClient) Schedules(projectID string) hubclient.ScheduleService             { return nil }
func (m *mockHubClient) WebhookEndpoints(projectID string) hubclient.WebhookEndpointService {
	return nil
}
func (m *mockHubClient) Triggers(projectID string) hubclient.TriggerService           { return nil }
func (m *mockHubClient) TriggerEvents(projectID string) hubclient.TriggerEventService { return nil }
func (m *mockHubClient) RuleProposals(projectID string) hubclient.RuleProposalService { return nil }
func (m *mockHubClient) GCPServiceAccounts() hubclient.GCPServiceAccountService       { return nil }
func (m *mockHubClient) Messages() hubclient.MessageService                           { return nil }
func (m *mockHubClient) Messaging() hubclient.MessagingService                        { return nil }
func (m *mockHubClient) AdminSettings() hubclient.AdminSettingsService                { return nil }
func (m *mockHubClient) Pricing() hubclient.PricingService                            { return nil }
func (m *mockHubClient) SystemOne() hubclient.SystemOneService                        { return nil }
func (m *mockHubClient) GitHubApp() hubclient.GitHubAppService                        { return nil }
func (m *mockHubClient) Jira() hubclient.JiraService                                  { return nil }
func (m *mockHubClient) SCIM() hubclient.SCIMService                                  { return nil }
func (m *mockHubClient) TriggerPresets() hubclient.TriggerPresetService               { return nil }
func (m *mockHubClient) Conversations() hubclient.ConversationService                 { return nil }
func (m *mockHubClient) ThreadGroups() hubclient.ThreadGroupService                   { return nil }
func (m *mockHubClient) AllowList() hubclient.AllowListService                        { return nil }
func (m *mockHubClient) Invites() hubclient.InviteService                             { return nil }
func (m *mockHubClient) Skills() hubclient.SkillService                               { return nil }
func (m *mockHubClient) SkillRegistries() hubclient.SkillRegistryService              { return nil }
func (m *mockHubClient) ProjectInjectedSkills(projectID string) hubclient.InjectedSkillsService {
	return nil
}
func (m *mockHubClient) UserInjectedSkills() hubclient.InjectedSkillsService { return nil }
func (m *mockHubClient) ProjectPreStartHooks(projectID string) hubclient.ProjectPreStartHookService {
	return nil
}
func (m *mockHubClient) ProjectVisitors(projectID string) hubclient.ProjectVisitorService {
	return nil
}
func (m *mockHubClient) HubPreStartHooks() hubclient.HubPreStartHookService { return nil }
func (m *mockHubClient) Artifacts() hubclient.ArtifactService               { return nil }
func (m *mockHubClient) TestIdentities() hubclient.TestIdentityService      { return nil }
func (m *mockHubClient) TestIdentityDelegations() hubclient.TestIdentityDelegationService {
	return nil
}
func (m *mockHubClient) AgentDelegations() hubclient.AgentDelegationService       { return nil }
func (m *mockHubClient) Decisions() hubclient.DecisionService                     { return nil }
func (m *mockHubClient) ProjectDecisions(string) hubclient.ProjectDecisionService { return nil }
func (m *mockHubClient) ProjectMessagePolicies(string) hubclient.MessagePolicyService {
	return nil
}
func (m *mockHubClient) MyDecisions() hubclient.MyDecisionService         { return nil }
func (m *mockHubClient) CommandRequests() hubclient.CommandRequestService { return nil }
func (m *mockHubClient) Usage() hubclient.UsageService                    { return nil }
func (m *mockHubClient) Trajectories() hubclient.TrajectoryService        { return nil }
func (m *mockHubClient) DiscoverSkillsDirectory(ctx context.Context, req hubclient.DiscoverSkillsDirectoryRequest) (*hubclient.DiscoverSkillsDirectoryResponse, error) {
	return nil, nil
}
func (m *mockHubClient) Health(ctx context.Context) (*hubclient.HealthResponse, error) {
	return nil, nil
}
func (m *mockHubClient) HealthSummary(ctx context.Context) (*hubclient.HealthSummary, error) {
	return nil, nil
}

func TestHydrateSuccess(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			return &hubclient.Template{
				ID:          "tmpl-123",
				Name:        "test-template",
				ContentHash: "hash-abc",
			}, nil
		},
		requestDownloadURLs: func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
			return &hubclient.DownloadResponse{
				Files: []hubclient.DownloadURLInfo{
					{Path: "scion-agent.yaml", URL: "file:///tmp/test1", Hash: transfer.HashBytes([]byte("harness: claude\n"))},
					{Path: "home/config.txt", URL: "file:///tmp/test2", Hash: transfer.HashBytes([]byte("config data"))},
				},
				Expires: time.Now().Add(time.Hour),
			}, nil
		},
		downloadFileFunc: func(ctx context.Context, url string) ([]byte, error) {
			switch url {
			case "file:///tmp/test1":
				return []byte("harness: claude\n"), nil
			case "file:///tmp/test2":
				return []byte("config data"), nil
			}
			return nil, errors.New("unknown URL")
		},
	}

	client := &mockHubClient{templates: templateSvc}
	hydrator := NewHydrator(cache, client)

	// Hydrate template
	path, err := hydrator.Hydrate(context.Background(), "test-template")
	if err != nil {
		t.Fatalf("Hydrate() error = %v", err)
	}
	if path == "" {
		t.Error("Hydrate() returned empty path")
	}

	// Second call should use cache
	path2, err := hydrator.Hydrate(context.Background(), "test-template")
	if err != nil {
		t.Fatalf("Hydrate() second call error = %v", err)
	}
	if path2 != path {
		t.Errorf("Second Hydrate() should return cached path")
	}
}

func TestHydrateWithHash(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Pre-populate cache
	files := map[string][]byte{"test.txt": []byte("cached content")}
	contentHash := "known-hash"
	cachedPath, err := cache.Put(downloadedEntryKey(files, nil), files)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	// Create hydrator with mock that returns the current manifest —
	// HydrateWithHash always verifies with the hub to prevent stale cache hits.
	getCalled := false
	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			getCalled = true
			return &hubclient.Template{
				ID:          "tmpl-999",
				ContentHash: contentHash, // Hub confirms the files are current.
				Files:       []hubclient.TemplateFile{{Path: "test.txt", Hash: transfer.HashBytes(files["test.txt"])}},
			}, nil
		},
	}

	client := &mockHubClient{templates: templateSvc}
	hydrator := NewHydrator(cache, client)

	// Hydrate with known hash should verify with hub, then return cached path.
	path, err := hydrator.HydrateWithHash(context.Background(), "tmpl-999", contentHash)
	if err != nil {
		t.Fatalf("HydrateWithHash() error = %v", err)
	}
	if path != cachedPath {
		t.Errorf("HydrateWithHash() should return cached path")
	}
	if !getCalled {
		t.Error("HydrateWithHash() should call Get() to verify hash freshness")
	}
}

func TestHydrateTemplateNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			return nil, nil // Template not found
		},
	}

	client := &mockHubClient{templates: templateSvc}
	hydrator := NewHydrator(cache, client)

	_, err = hydrator.Hydrate(context.Background(), "non-existent")
	if err == nil {
		t.Error("Hydrate() should error for non-existent template")
	}
}

func TestHydrateNoHubClient(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	hydrator := NewHydrator(cache, nil)

	_, err = hydrator.Hydrate(context.Background(), "template")
	if err == nil {
		t.Error("Hydrate() should error when hub client is nil")
	}
}

func TestIsHubConnectivityError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "HubConnectivityError",
			err:      &HubConnectivityError{Cause: errors.New("test")},
			expected: true,
		},
		{
			name:     "wrapped HubConnectivityError",
			err:      errors.New("wrapper: " + (&HubConnectivityError{Cause: errors.New("test")}).Error()),
			expected: false, // Not using errors.As, just wrapping
		},
		{
			name:     "connection refused",
			err:      errors.New("dial tcp: connection refused"),
			expected: true,
		},
		{
			name:     "no such host",
			err:      errors.New("no such host"),
			expected: true,
		},
		{
			name:     "timeout",
			err:      errors.New("request timeout"),
			expected: true,
		},
		{
			name:     "network unreachable",
			err:      errors.New("network is unreachable"),
			expected: true,
		},
		{
			name:     "regular error",
			err:      errors.New("some other error"),
			expected: false,
		},
		{
			name:     "ECONNREFUSED",
			err:      syscall.ECONNREFUSED,
			expected: true,
		},
		{
			name:     "url.Error",
			err:      &url.Error{Op: "Get", URL: "http://localhost", Err: errors.New("test")},
			expected: true,
		},
		{
			name:     "net.Error timeout",
			err:      &mockNetError{timeout: true},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsHubConnectivityError(tt.err)
			if result != tt.expected {
				t.Errorf("IsHubConnectivityError(%v) = %v, want %v", tt.err, result, tt.expected)
			}
		})
	}
}

type mockNetError struct {
	timeout   bool
	temporary bool
}

func (e *mockNetError) Error() string   { return "mock net error" }
func (e *mockNetError) Timeout() bool   { return e.timeout }
func (e *mockNetError) Temporary() bool { return e.temporary }

var _ net.Error = (*mockNetError)(nil)

func TestHubConnectivityError(t *testing.T) {
	cause := errors.New("connection refused")
	err := &HubConnectivityError{Cause: cause}

	// Test Error()
	if err.Error() == "" {
		t.Error("Error() should return non-empty string")
	}

	// Test Unwrap()
	if err.Unwrap() != cause {
		t.Error("Unwrap() should return the cause")
	}

	// Test errors.Is
	if !errors.Is(err, cause) {
		t.Error("errors.Is should find the cause")
	}
}

func TestPrefetchTemplate(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	callCount := 0
	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			callCount++
			return &hubclient.Template{
				ID:          "tmpl-prefetch",
				ContentHash: "prefetch-hash",
			}, nil
		},
		requestDownloadURLs: func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
			return &hubclient.DownloadResponse{
				Files: []hubclient.DownloadURLInfo{
					{Path: "test.txt", URL: "mock://test", Hash: transfer.HashBytes([]byte("prefetch content"))},
				},
			}, nil
		},
		downloadFileFunc: func(ctx context.Context, url string) ([]byte, error) {
			return []byte("prefetch content"), nil
		},
	}

	client := &mockHubClient{templates: templateSvc}
	hydrator := NewHydrator(cache, client)

	// Prefetch template
	err = hydrator.PrefetchTemplate(context.Background(), "tmpl-prefetch")
	if err != nil {
		t.Fatalf("PrefetchTemplate() error = %v", err)
	}

	if callCount != 1 {
		t.Errorf("Expected 1 Get call, got %d", callCount)
	}

	// Verify it's cached, under the key of the downloaded files.
	path, ok := cache.Get(downloadedEntryKey(map[string][]byte{"test.txt": []byte("prefetch content")}, nil))
	if !ok {
		t.Error("Template should be cached after prefetch")
	}
	if path == "" {
		t.Error("Cached path should not be empty")
	}
}

func TestHydrateHashMismatch(t *testing.T) {
	tmpDir := t.TempDir()
	cache, err := New(tmpDir, DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			return &hubclient.Template{
				ID:          "tmpl-hash-mismatch",
				ContentHash: "expected-hash",
			}, nil
		},
		requestDownloadURLs: func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
			return &hubclient.DownloadResponse{
				Files: []hubclient.DownloadURLInfo{
					{Path: "test.txt", URL: "mock://test", Hash: "wrong-hash"},
				},
			}, nil
		},
		downloadFileFunc: func(ctx context.Context, url string) ([]byte, error) {
			return []byte("content with wrong hash"), nil
		},
	}

	client := &mockHubClient{templates: templateSvc}
	hydrator := NewHydrator(cache, client)

	_, err = hydrator.Hydrate(context.Background(), "tmpl-hash-mismatch")
	if err == nil {
		t.Error("Hydrate() should error on hash mismatch")
	}
}

// TestHydrate_CachesUnderDownloadContentHash covers the cache-key race of
// ptone/scion#4221: the metadata read says version H1, but a commit lands
// before the download URLs are signed, so the files are version H2. The
// files must be cached under the key of the files downloaded, not H1, or a
// later H1 lookup would serve H2's files. For a hub that records v2
// (ptone/scion#5658) that key is H2, the hash the download response names.
func TestHydrate_CachesUnderDownloadContentHash(t *testing.T) {
	cache, err := New(t.TempDir(), DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	v2 := []byte("harness: gemini\n")
	h1 := transfer.HashBytes([]byte("version one"))
	h2 := transfer.ComputeContentHashV2([]transfer.FileInfo{{Path: "scion-agent.yaml", Hash: transfer.HashBytes(v2)}})

	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			return &hubclient.Template{ID: "tmpl-race", Name: "race", ContentHash: h1}, nil
		},
		requestDownloadURLs: func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
			return &hubclient.DownloadResponse{
				Files:       []hubclient.DownloadURLInfo{{Path: "scion-agent.yaml", URL: "u2", Hash: transfer.HashBytes(v2)}},
				ContentHash: h2,
			}, nil
		},
		downloadFileFunc: func(ctx context.Context, url string) ([]byte, error) { return v2, nil },
	}
	hydrator := NewHydrator(cache, &mockHubClient{templates: templateSvc})
	if _, err := hydrator.Hydrate(context.Background(), "race"); err != nil {
		t.Fatalf("Hydrate() error = %v", err)
	}
	if _, ok := cache.Get(h1); ok {
		t.Errorf("version-two files were cached under the metadata hash %s", h1)
	}
	if _, ok := cache.Get(h2); !ok {
		t.Errorf("files not cached under the key of the downloaded files %s", h2)
	}
}

// TestHydrate_IgnoresMalformedDownloadContentHash: a content hash the hub
// sends is never used as a cache directory name; the files are cached under
// the key the broker computes from them.
func TestHydrate_IgnoresMalformedDownloadContentHash(t *testing.T) {
	cache, err := New(t.TempDir(), DefaultMaxSize)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	data := []byte("x")
	h1 := transfer.ComputeContentHashV2([]transfer.FileInfo{{Path: "a", Hash: transfer.HashBytes(data)}})
	templateSvc := &mockTemplateService{
		getFunc: func(ctx context.Context, templateID string) (*hubclient.Template, error) {
			return &hubclient.Template{ID: "tmpl-bad", Name: "bad", ContentHash: h1}, nil
		},
		requestDownloadURLs: func(ctx context.Context, templateID string) (*hubclient.DownloadResponse, error) {
			return &hubclient.DownloadResponse{
				Files:       []hubclient.DownloadURLInfo{{Path: "a", URL: "u", Hash: transfer.HashBytes(data)}},
				ContentHash: "../../escape",
			}, nil
		},
		downloadFileFunc: func(ctx context.Context, url string) ([]byte, error) { return data, nil },
	}
	hydrator := NewHydrator(cache, &mockHubClient{templates: templateSvc})
	if _, err := hydrator.Hydrate(context.Background(), "bad"); err != nil {
		t.Fatalf("Hydrate() error = %v", err)
	}
	if _, ok := cache.Get(h1); !ok {
		t.Errorf("files not cached under the key of the downloaded files %s", h1)
	}
}
