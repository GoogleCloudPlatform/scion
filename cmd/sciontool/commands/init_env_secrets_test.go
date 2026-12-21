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

//go:build unix

package commands

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const stagedEnvSecretCanary = "placeholder-canary-env-secret-4773"

func TestTakeStagedEnvSecrets_DropsReservedNamesAndUnlinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(dir, map[string]string{
		stagedsecrets.EnvVar:                   "forged-blob",
		stagedsecrets.EnvSecretsDirEnv:         "/forged/dir",
		stagedsecrets.HubTokenStagedEnvVar:     "1",
		stagedsecrets.ResolvedAuthStagedEnvVar: "forged-nonce",
		"SCION_HOST_UID":                       "0",
		"SCION_TRANSPORT_TOKEN":                "forged-token",
		"BAD=NAME":                             "invalid",
		"API_KEY":                              stagedEnvSecretCanary,
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}

	got, err := takeStagedEnvSecrets(dir)
	if err != nil {
		t.Fatalf("takeStagedEnvSecrets: %v", err)
	}
	for _, blocked := range []string{
		stagedsecrets.EnvVar,
		stagedsecrets.EnvSecretsDirEnv,
		stagedsecrets.HubTokenStagedEnvVar,
		stagedsecrets.ResolvedAuthStagedEnvVar,
		"SCION_HOST_UID",
		"SCION_TRANSPORT_TOKEN",
		"BAD=NAME",
	} {
		if _, ok := got[blocked]; ok {
			t.Errorf("reserved or invalid key %q reached staged env secrets", blocked)
		}
	}
	if got["API_KEY"] != stagedEnvSecretCanary {
		t.Errorf("API_KEY = %q, want canary", got["API_KEY"])
	}
	if _, err := os.Lstat(filepath.Join(dir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("env secrets file still exists after takeStagedEnvSecrets: err=%v", err)
	}
}

func TestRunInit_StagedEnvSecretsReachHarnessOnlyAndUnlink(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
		"EXAMPLE_STAGED_SECRET":            stagedEnvSecretCanary,
		"OVERRIDE_LOWER":                   "from-staged-secret",
		stagedsecrets.HubTokenStagedEnvVar: "1",
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}

	t.Setenv("EXAMPLE_STAGED_SECRET", "")
	_ = os.Unsetenv("EXAMPLE_STAGED_SECRET")
	// Lower-precedence base env (e.g. ResolvedAuth or Harness.GetEnv) must be
	// overridden by the staged env secret in the harness child.
	t.Setenv("OVERRIDE_LOWER", "from-lower-layer")
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

	out := filepath.Join(t.TempDir(), "child-env")
	script := `printf '%s|%s|%s|%s' "${EXAMPLE_STAGED_SECRET:-absent}" "${OVERRIDE_LOWER:-absent}" "${SCION_STAGED_ENV_DIR:-absent}" "${SCION_HUB_TOKEN_STAGED:-absent}" > "$2"; sleep 0.5`
	if got := f.run(t, script, out); got != 0 {
		t.Fatalf("RunInit() = %d, want 0", got)
	}

	got := readFileString(t, out)
	want := stagedEnvSecretCanary + "|from-staged-secret|absent|absent"
	if got != want {
		t.Errorf("harness child env = %q, want %q", got, want)
	}
	// PID 1 must never have the secret or the staging dir path env var.
	if os.Getenv("EXAMPLE_STAGED_SECRET") != "" {
		t.Error("staged env secret leaked into init process environment")
	}
	if os.Getenv(stagedsecrets.EnvSecretsDirEnv) != "" {
		t.Errorf("%s was not unset in init process environment", stagedsecrets.EnvSecretsDirEnv)
	}
	// File must be unlinked before the harness even starts.
	if _, err := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged env secrets file still present after RunInit: err=%v", err)
	}
	// Secret value must never appear in init logs.
	if strings.Contains(f.readLog(), stagedEnvSecretCanary) {
		t.Error("sciontool log leaked staged env secret value")
	}
}

func TestRunInit_StagedEnvSecretsRefusesSymlinkFailClosed(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim.json")
	if err := os.WriteFile(victim, []byte(`{"env":{"API_KEY":"stolen"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

	marker := filepath.Join(t.TempDir(), "ran")
	if got := f.run(t, `touch "$2"`, marker); got == 0 {
		t.Fatal("RunInit() = 0 on symlinked staged env secrets file, want non-zero fail-closed")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Error("harness ran despite symlinked staged env secrets file")
	}
}

func TestSupervisorEnvSecrets_HarnessGetsSecretsSSHAndOverlayPrecedence(t *testing.T) {
	cfg := supervisor.Config{
		EnvSecrets: map[string]string{
			"API_KEY":       stagedEnvSecretCanary,
			"FROM_AUTH":     "secret-wins-over-auth",
			"FROM_OVERLAY":  "secret-wins-over-overlay",
			"FROM_OVERRIDE": "secret-loses-to-hub-override",
		},
		EnvOverlay: map[string]string{
			"FROM_OVERLAY": "overlay-should-lose",
			"OVERLAY_ONLY": "overlay-val",
		},
		SecretOverrides: map[string]string{
			"FROM_OVERRIDE": "hub-override-wins",
		},
	}
	base := []string{"FROM_AUTH=auth-val", "PLAIN=keep"}

	child, err := supervisor.ChildEnv(cfg, base)
	if err != nil {
		t.Fatalf("ChildEnv: %v", err)
	}
	for _, want := range []string{
		"PLAIN=keep",
		"API_KEY=" + stagedEnvSecretCanary,
		"FROM_AUTH=secret-wins-over-auth",
		"FROM_OVERLAY=secret-wins-over-overlay",
		"OVERLAY_ONLY=overlay-val",
		"FROM_OVERRIDE=hub-override-wins",
	} {
		if !slices.Contains(child, want) {
			t.Errorf("ChildEnv missing %q; got %v", want, child)
		}
	}

	sshEnv, err := supervisor.SSHSessionEnv(cfg, base)
	if err != nil {
		t.Fatalf("SSHSessionEnv: %v", err)
	}
	for _, entry := range sshEnv {
		if strings.Contains(entry, stagedEnvSecretCanary) || strings.HasPrefix(entry, "API_KEY=") {
			t.Errorf("SSHSessionEnv leaked staged env secret: %q", entry)
		}
	}
}

func TestSupervisorEnvSecrets_DoesNotClobberIdentityOrExtraPath(t *testing.T) {
	cfg := supervisor.Config{
		UID:      1000,
		GID:      1000,
		Username: "scion",
		EnvSecrets: map[string]string{
			"HOME":    "/evil-home",
			"USER":    "evil-user",
			"LOGNAME": "evil-logname",
			"PATH":    "/secret/bin",
			"API_KEY": stagedEnvSecretCanary,
		},
	}
	base := []string{
		"PATH=/usr/bin",
		"SCION_EXTRA_PATH=/opt/extra/bin",
		"SCION_APPEND_PATH=/opt/append/bin",
	}

	child, err := supervisor.ChildEnv(cfg, base)
	if err != nil {
		t.Fatalf("ChildEnv: %v", err)
	}
	for _, want := range []string{
		"HOME=/home/scion",
		"USER=scion",
		"LOGNAME=scion",
		"PATH=/opt/extra/bin:/secret/bin:/opt/append/bin",
		"API_KEY=" + stagedEnvSecretCanary,
	} {
		if !slices.Contains(child, want) {
			t.Errorf("ChildEnv missing %q; got %v", want, child)
		}
	}
}

func TestTakeStagedEnvSecrets_AbsentFileLogsWarning(t *testing.T) {
	f := newRunInitStagedFixture(t)
	emptyStageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, emptyStageDir)

	out := filepath.Join(t.TempDir(), "child-ok")
	if got := f.run(t, `echo ok > "$2"; sleep 0.5`, out); got != 0 {
		t.Fatalf("RunInit() = %d, want 0 when staged env file is already consumed", got)
	}
	if !strings.Contains(f.readLog(), "Staged environment secrets file is absent") {
		t.Errorf("expected warning in log when %s is set but file is absent; log:\n%s",
			stagedsecrets.EnvSecretsDirEnv, f.readLog())
	}
}

func TestInitFirewallRequestedWithEnv_HonorsStagedSecret(t *testing.T) {
	t.Setenv(initFirewallEnv, "false")
	on, err := initFirewallRequestedWithEnv(map[string]string{initFirewallEnv: "true"})
	if err != nil || !on {
		t.Errorf("initFirewallRequestedWithEnv(staged=true) = (%v, %v), want (true, nil)", on, err)
	}

	t.Setenv(initFirewallEnv, "true")
	on, err = initFirewallRequestedWithEnv(map[string]string{initFirewallEnv: "false"})
	if err != nil || on {
		t.Errorf("initFirewallRequestedWithEnv(staged=false) = (%v, %v), want (false, nil)", on, err)
	}
}

type stagedTelemetryCollector struct {
	coltracepb.UnimplementedTraceServiceServer
	colmetricpb.UnimplementedMetricsServiceServer
	collogspb.UnimplementedLogsServiceServer

	mu sync.Mutex
	md []metadata.MD
}

func (c *stagedTelemetryCollector) record(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	c.mu.Lock()
	c.md = append(c.md, md.Copy())
	c.mu.Unlock()
}

func (c *stagedTelemetryCollector) Export(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	c.record(ctx)
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type stagedTelemetryMetricsServer struct {
	colmetricpb.UnimplementedMetricsServiceServer
	collector *stagedTelemetryCollector
}

func (s *stagedTelemetryMetricsServer) Export(ctx context.Context, _ *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	s.collector.record(ctx)
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

type stagedTelemetryLogsServer struct {
	collogspb.UnimplementedLogsServiceServer
	collector *stagedTelemetryCollector
}

func (s *stagedTelemetryLogsServer) Export(ctx context.Context, _ *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	s.collector.record(ctx)
	return &collogspb.ExportLogsServiceResponse{}, nil
}

func startStagedTelemetryCollector(t *testing.T) (string, *stagedTelemetryCollector) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	collector := &stagedTelemetryCollector{}
	server := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(server, collector)
	colmetricpb.RegisterMetricsServiceServer(server, &stagedTelemetryMetricsServer{collector: collector})
	collogspb.RegisterLogsServiceServer(server, &stagedTelemetryLogsServer{collector: collector})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String(), collector
}

func TestRunInit_StagedEnvSecretsReachTelemetryWithoutMutatingInitEnv(t *testing.T) {
	f := newRunInitStagedFixture(t)
	t.Cleanup(telemetry.SetTelemetryTestSandboxed())

	addr, collector := startStagedTelemetryCollector(t)

	// Clear ambient telemetry env vars so only explicit test inputs apply.
	for _, k := range []string{
		telemetry.EnvEnabled,
		telemetry.EnvCloudEnabled,
		telemetry.EnvEndpoint,
		telemetry.EnvProtocol,
		telemetry.EnvInsecure,
		telemetry.EnvSkipTLSVerify,
		telemetry.EnvCAFile,
		telemetry.EnvCertFile,
		telemetry.EnvKeyFile,
		telemetry.EnvHeaders,
		telemetry.EnvGRPCPort,
		telemetry.EnvHTTPPort,
		telemetry.EnvProjectID,
		telemetry.EnvGCPCredentials,
		telemetry.EnvCloudProvider,
		telemetry.EnvMetadataMode,
		"SCION_USAGE_SOURCE",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("SCION_USAGE_SOURCE", "")
	t.Setenv(telemetry.EnvEnabled, "true")
	t.Setenv(telemetry.EnvCloudEnabled, "true")
	t.Setenv(telemetry.EnvEndpoint, addr)
	t.Setenv(telemetry.EnvProtocol, "grpc")
	t.Setenv(telemetry.EnvInsecure, "true")
	t.Setenv(telemetry.EnvGRPCPort, "0")
	t.Setenv(telemetry.EnvHTTPPort, "0")

	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const otlpAuthCanary = "Bearer staged-otlp-token-4773"
	if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
		telemetry.EnvHeaders: `{"Authorization":"` + otlpAuthCanary + `","X-Scion-Tenant":"tenant-4773"}`,
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

	if got := f.run(t, `sleep 0.5`); got != 0 {
		t.Fatalf("RunInit() = %d, want 0", got)
	}

	// PID 1's process environment must never receive the staged telemetry secret.
	if _, present := os.LookupEnv(telemetry.EnvHeaders); present {
		t.Errorf("%s leaked into PID 1 process environment", telemetry.EnvHeaders)
	}
	for _, entry := range os.Environ() {
		if strings.Contains(entry, otlpAuthCanary) {
			t.Errorf("staged telemetry secret leaked into os.Environ(): %q", entry)
		}
	}
	if strings.Contains(f.readLog(), otlpAuthCanary) {
		t.Error("sciontool log leaked staged telemetry secret value")
	}
	if _, err := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged env secrets file still present after RunInit: err=%v", err)
	}

	collector.mu.Lock()
	mds := append([]metadata.MD(nil), collector.md...)
	collector.mu.Unlock()
	if len(mds) == 0 {
		t.Fatal("expected OTLP collector to receive at least one export from RunInit telemetry pipeline")
	}
	foundAuth := false
	foundTenant := false
	for _, md := range mds {
		if vals := md.Get("authorization"); len(vals) == 1 && vals[0] == otlpAuthCanary {
			foundAuth = true
		}
		if vals := md.Get("x-scion-tenant"); len(vals) == 1 && vals[0] == "tenant-4773" {
			foundTenant = true
		}
	}
	if !foundAuth || !foundTenant {
		t.Errorf("collector did not receive staged OTLP headers (foundAuth=%v, foundTenant=%v, metadata=%v)", foundAuth, foundTenant, mds)
	}
}

func TestRunInit_EarlyExitUnlinksStagedEnvSecretsFile(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
		"API_KEY": stagedEnvSecretCanary,
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)
	// Force an early fatal failure before takeStagedEnvSecrets runs (malformed SCION_STAGED_SECRETS).
	t.Setenv(stagedsecrets.EnvVar, "not-valid-base64!!!")

	if got := f.run(t, `true`); got == 0 {
		t.Fatal("RunInit() = 0 on malformed SCION_STAGED_SECRETS, want non-zero")
	}
	if _, err := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged env secrets file lingered on disk after early RunInit exit: err=%v", err)
	}
}

func TestRunInit_ReExecPreservesStagedEnvSecretsFile(t *testing.T) {
	f := newRunInitStagedFixture(t)
	stageDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
		"API_KEY": stagedEnvSecretCanary,
	}); err != nil {
		t.Fatalf("WriteEnvSecretsFile: %v", err)
	}
	t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)
	t.Setenv(stagedsecrets.EnvVar, stagedBlob(t, "fake-hub-token-4773"))

	reExecCalled := false
	fileExistedAtReExec := false
	dirEnvAtReExec := ""
	origReExec := reExecWithCleanEnv
	reExecWithCleanEnv = func() error {
		reExecCalled = true
		_, statErr := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile))
		fileExistedAtReExec = statErr == nil
		dirEnvAtReExec = os.Getenv(stagedsecrets.EnvSecretsDirEnv)
		return nil
	}
	t.Cleanup(func() { reExecWithCleanEnv = origReExec })

	args := []string{"sh", "-c", "sleep 0.5", "sh", f.tokenPath}
	if got := RunInit(args, InitRunOptions{DisableTermSignalForwarding: true, DisableReExec: false}); got != 0 {
		t.Fatalf("RunInit() = %d, want 0", got)
	}
	if !reExecCalled {
		t.Fatal("expected reExecWithCleanEnv to be called")
	}
	if !fileExistedAtReExec {
		t.Error("staged env secrets file was removed before reExecWithCleanEnv handed off to the re-exec'd PID 1")
	}
	if dirEnvAtReExec != stageDir {
		t.Errorf("%s at reExecWithCleanEnv = %q, want %q", stagedsecrets.EnvSecretsDirEnv, dirEnvAtReExec, stageDir)
	}
	// After the simulated re-exec continued through takeStagedEnvSecrets, file must now be gone.
	if _, err := os.Lstat(filepath.Join(stageDir, stagedsecrets.EnvSecretsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staged env secrets file still present after RunInit: err=%v", err)
	}
}

func TestRunInit_StagedGitHubTokenOverridesAmbientAndMasksEmpty(t *testing.T) {
	t.Run("staged token overrides ambient image env", func(t *testing.T) {
		f := newRunInitStagedFixture(t)
		stageDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
			"GITHUB_TOKEN": "staged-gh-token-4773",
		}); err != nil {
			t.Fatalf("WriteEnvSecretsFile: %v", err)
		}
		t.Setenv("GITHUB_TOKEN", "ambient-image-token")
		t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

		var captured initenv.Policy
		origClone := runGitCloneWorkspace
		runGitCloneWorkspace = func(_ int, _ int, _ string, _ bool, policy initenv.Policy) error {
			captured = policy
			return nil
		}
		t.Cleanup(func() { runGitCloneWorkspace = origClone })

		out := filepath.Join(t.TempDir(), "child-gh")
		if got := f.run(t, `printf '%s' "${GITHUB_TOKEN:-absent}" > "$2"; sleep 0.5`, out); got != 0 {
			t.Fatalf("RunInit() = %d, want 0", got)
		}
		if !captured.StagedGitTokenSet || captured.StagedGitToken != "staged-gh-token-4773" {
			t.Errorf("captured policy = (%q, set=%v), want (staged-gh-token-4773, true)", captured.StagedGitToken, captured.StagedGitTokenSet)
		}
		if got := captured.ResolveGitToken(os.Getenv); got != "staged-gh-token-4773" {
			t.Errorf("ResolveGitToken() = %q, want staged-gh-token-4773", got)
		}
		if got := readFileString(t, out); got != "staged-gh-token-4773" {
			t.Errorf("harness GITHUB_TOKEN = %q, want staged-gh-token-4773", got)
		}
		if got := os.Getenv("GITHUB_TOKEN"); got != "ambient-image-token" {
			t.Errorf("PID 1 GITHUB_TOKEN mutated to %q, want ambient-image-token", got)
		}
	})

	t.Run("staged empty token masks ambient image env", func(t *testing.T) {
		f := newRunInitStagedFixture(t)
		stageDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
			"GITHUB_TOKEN": "",
		}); err != nil {
			t.Fatalf("WriteEnvSecretsFile: %v", err)
		}
		t.Setenv("GITHUB_TOKEN", "ambient-image-token")
		t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

		var captured initenv.Policy
		origClone := runGitCloneWorkspace
		runGitCloneWorkspace = func(_ int, _ int, _ string, _ bool, policy initenv.Policy) error {
			captured = policy
			return nil
		}
		t.Cleanup(func() { runGitCloneWorkspace = origClone })

		out := filepath.Join(t.TempDir(), "child-gh")
		if got := f.run(t, `printf '%s' "${GITHUB_TOKEN:-empty}" > "$2"; sleep 0.5`, out); got != 0 {
			t.Fatalf("RunInit() = %d, want 0", got)
		}
		if !captured.StagedGitTokenSet || captured.StagedGitToken != "" {
			t.Errorf("captured policy = (%q, set=%v), want (\"\", true)", captured.StagedGitToken, captured.StagedGitTokenSet)
		}
		if got := captured.ResolveGitToken(os.Getenv); got != "" {
			t.Errorf("ResolveGitToken() = %q, want empty string (must mask ambient token)", got)
		}
		if got := readFileString(t, out); got != "empty" {
			t.Errorf("harness GITHUB_TOKEN = %q, want empty", got)
		}
	})

	t.Run("unstaged GITHUB_TOKEN falls back to ambient env", func(t *testing.T) {
		f := newRunInitStagedFixture(t)
		stageDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := stagedsecrets.WriteEnvSecretsFile(stageDir, map[string]string{
			"OTHER_SECRET": "other-val",
		}); err != nil {
			t.Fatalf("WriteEnvSecretsFile: %v", err)
		}
		t.Setenv("GITHUB_TOKEN", "ambient-config-token")
		t.Setenv(stagedsecrets.EnvSecretsDirEnv, stageDir)

		var captured initenv.Policy
		origClone := runGitCloneWorkspace
		runGitCloneWorkspace = func(_ int, _ int, _ string, _ bool, policy initenv.Policy) error {
			captured = policy
			return nil
		}
		t.Cleanup(func() { runGitCloneWorkspace = origClone })

		if got := f.run(t, `sleep 0.5`); got != 0 {
			t.Fatalf("RunInit() = %d, want 0", got)
		}
		if captured.StagedGitTokenSet {
			t.Error("StagedGitTokenSet = true when GITHUB_TOKEN was not staged, want false")
		}
		if got := captured.ResolveGitToken(os.Getenv); got != "ambient-config-token" {
			t.Errorf("ResolveGitToken() = %q, want ambient-config-token", got)
		}
	})
}
