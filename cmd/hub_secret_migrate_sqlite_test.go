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

//go:build !no_sqlite

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// secretMigrateMockSMClient is a minimal secret.SMClient fake for exercising
// hub secret migrate against GCPBackend without any GCP network calls.
type secretMigrateMockSMClient struct {
	mu       sync.Mutex
	secrets  map[string]*smpb.Secret
	versions map[string][]byte
}

var _ secret.SMClient = (*secretMigrateMockSMClient)(nil)

func newSecretMigrateMockSMClient() *secretMigrateMockSMClient {
	return &secretMigrateMockSMClient{
		secrets:  make(map[string]*smpb.Secret),
		versions: make(map[string][]byte),
	}
}

func (m *secretMigrateMockSMClient) CreateSecret(_ context.Context, req *smpb.CreateSecretRequest) (*smpb.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fullName := fmt.Sprintf("%s/secrets/%s", req.Parent, req.SecretId)
	if _, exists := m.secrets[fullName]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "secret %s already exists", fullName)
	}
	sec := &smpb.Secret{Name: fullName, Labels: req.Secret.GetLabels()}
	m.secrets[fullName] = sec
	return sec, nil
}

func (m *secretMigrateMockSMClient) AddSecretVersion(_ context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.secrets[req.Parent]; !exists {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", req.Parent)
	}
	m.versions[req.Parent] = req.Payload.Data
	return &smpb.SecretVersion{Name: req.Parent + "/versions/1"}, nil
}

func (m *secretMigrateMockSMClient) AccessSecretVersion(_ context.Context, req *smpb.AccessSecretVersionRequest) (*smpb.AccessSecretVersionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := req.Name
	for _, suffix := range []string{"/versions/latest", "/versions/1"} {
		if strings.HasSuffix(name, suffix) {
			name = strings.TrimSuffix(name, suffix)
			break
		}
	}
	data, exists := m.versions[name]
	if !exists {
		return nil, status.Errorf(codes.NotFound, "version not found for %s", req.Name)
	}
	return &smpb.AccessSecretVersionResponse{Name: req.Name, Payload: &smpb.SecretPayload{Data: data}}, nil
}

func (m *secretMigrateMockSMClient) DeleteSecret(_ context.Context, req *smpb.DeleteSecretRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.secrets[req.Name]; !exists {
		return status.Errorf(codes.NotFound, "secret %s not found", req.Name)
	}
	delete(m.secrets, req.Name)
	delete(m.versions, req.Name)
	return nil
}

func (m *secretMigrateMockSMClient) GetSecret(_ context.Context, req *smpb.GetSecretRequest) (*smpb.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sec, exists := m.secrets[req.Name]
	if !exists {
		return nil, status.Errorf(codes.NotFound, "secret %s not found", req.Name)
	}
	return sec, nil
}

func (m *secretMigrateMockSMClient) Close() error { return nil }

func (m *secretMigrateMockSMClient) seed(t *testing.T, projectID, smName, value string) {
	t.Helper()
	ctx := context.Background()
	fullName := fmt.Sprintf("projects/%s/secrets/%s", projectID, smName)
	_, err := m.CreateSecret(ctx, &smpb.CreateSecretRequest{
		Parent:   fmt.Sprintf("projects/%s", projectID),
		SecretId: smName,
		Secret:   &smpb.Secret{},
	})
	require.NoError(t, err)
	_, err = m.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent:  fullName,
		Payload: &smpb.SecretPayload{Data: []byte(value)},
	})
	require.NoError(t, err)
}

// secretMigrateFaultSMClient wraps secretMigrateMockSMClient to record
// AccessSecretVersion and AddSecretVersion calls and allow injecting read-back
// mismatches or errors per secret path.
type secretMigrateFaultSMClient struct {
	*secretMigrateMockSMClient
	fmu         sync.Mutex
	accessCount int
	addCount    int
	accessData  map[string][]byte
	accessErr   map[string]error
}

func newSecretMigrateFaultSMClient() *secretMigrateFaultSMClient {
	return &secretMigrateFaultSMClient{
		secretMigrateMockSMClient: newSecretMigrateMockSMClient(),
		accessData:                make(map[string][]byte),
		accessErr:                 make(map[string]error),
	}
}

func (f *secretMigrateFaultSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	f.fmu.Lock()
	f.addCount++
	f.fmu.Unlock()
	return f.secretMigrateMockSMClient.AddSecretVersion(ctx, req)
}

func (f *secretMigrateFaultSMClient) AccessSecretVersion(ctx context.Context, req *smpb.AccessSecretVersionRequest) (*smpb.AccessSecretVersionResponse, error) {
	path := req.Name
	if idx := strings.Index(path, "/versions/"); idx >= 0 {
		path = path[:idx]
	}
	f.fmu.Lock()
	f.accessCount++
	err, hasErr := f.accessErr[path]
	data, hasData := f.accessData[path]
	f.fmu.Unlock()
	if hasErr {
		return nil, err
	}
	if hasData {
		return &smpb.AccessSecretVersionResponse{Name: req.Name, Payload: &smpb.SecretPayload{Data: data}}, nil
	}
	return f.secretMigrateMockSMClient.AccessSecretVersion(ctx, req)
}

func (f *secretMigrateFaultSMClient) latestValue(ref string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fullName := strings.TrimPrefix(ref, "gcpsm:")
	b, ok := f.versions[fullName]
	return string(b), ok
}

// secretMigrateTestEnv prepares an isolated SQLite DB, server config file,
// fake SMClient, and restores all package globals after the test.
func secretMigrateTestEnv(t *testing.T, hubID string) (dbPath, cfgPath string, mock *secretMigrateFaultSMClient) {
	t.Helper()
	isolateServerSecretEnv(t)
	oldOverlay := config.GetGlobalSettingsOverlay()
	t.Cleanup(func() { config.SetGlobalSettingsOverlay(oldOverlay) })
	config.SetGlobalSettingsOverlay(nil)
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SCION_SERVER_") {
			t.Setenv(k, v)
			require.NoError(t, os.Unsetenv(k))
		}
	}

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".scion"), 0o755))

	dbPath = filepath.Join(dir, "hub.db")
	ec, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs := entadapter.NewCompositeStore(ec)
	require.NoError(t, cs.Migrate(context.Background()))
	require.NoError(t, cs.Close())

	cfgPath = filepath.Join(dir, "settings.yaml")
	cfgYAML := fmt.Sprintf("schema_version: \"1\"\nserver:\n  database:\n    driver: sqlite\n    url: %q\n  hub:\n    hub_id: %q\n", dbPath, hubID)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgYAML), 0o600))

	mock = newSecretMigrateFaultSMClient()
	oldNewGCP := secretMigrateNewGCPBackend
	secretMigrateNewGCPBackend = func(_ context.Context, s store.SecretStore, cfg secret.GCPBackendConfig, hID string) (*secret.GCPBackend, error) {
		return secret.NewGCPBackendWithClient(s, mock, cfg.ProjectID, hID), nil
	}
	t.Cleanup(func() { secretMigrateNewGCPBackend = oldNewGCP })

	oldProject, oldCreds, oldDryRun, oldHubID, oldTimeout, oldCfg, oldKR, oldWR :=
		migrateProject, migrateCredentials, migrateDryRun, migrateHubID, migrateTimeout, migrateConfigPath, migrateKeyringFile, migrateKeyringAllowWorldReadable
	t.Cleanup(func() {
		migrateProject, migrateCredentials, migrateDryRun, migrateHubID, migrateTimeout, migrateConfigPath, migrateKeyringFile, migrateKeyringAllowWorldReadable =
			oldProject, oldCreds, oldDryRun, oldHubID, oldTimeout, oldCfg, oldKR, oldWR
	})

	return dbPath, cfgPath, mock
}

func openTestSecretStore(t *testing.T, dbPath string) *entadapter.CompositeStore {
	t.Helper()
	ec, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	cs := entadapter.NewCompositeStore(ec)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func runHubSecretMigrateCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	// Reset flag globals to defaults before each invocation.
	migrateProject = ""
	migrateCredentials = ""
	migrateDryRun = false
	migrateHubID = ""
	migrateTimeout = 5 * time.Minute
	migrateConfigPath = ""
	migrateKeyringFile = ""
	migrateKeyringAllowWorldReadable = false

	cmd := &cobra.Command{
		Use:          "migrate",
		Args:         gcpProjectArgs(cobra.ArbitraryArgs),
		RunE:         runSecretMigrate,
		SilenceUsage: true,
	}
	cmd.Flags().StringVar(&migrateProject, "gcp-project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&migrateCredentials, "credentials", "", "Path to GCP credentials JSON file")
	cmd.Flags().BoolVar(&migrateDryRun, "dry-run", false, "Show what would be migrated without making changes")
	cmd.Flags().StringVar(&migrateHubID, "hub-id", "", "Hub instance ID")
	cmd.Flags().DurationVar(&migrateTimeout, "timeout", 5*time.Minute, "Maximum time to run")
	cmd.Flags().StringVarP(&migrateConfigPath, "config", "c", "", "Path to server configuration file")
	cmd.Flags().StringVar(&migrateKeyringFile, "keyring-file", "", "Keyring file path")
	cmd.Flags().BoolVar(&migrateKeyringAllowWorldReadable, "keyring-file-allow-world-readable", false, "Allow world-readable keyring file")
	_ = cmd.MarkFlagRequired("gcp-project")

	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(context.Background())
	return outBuf.String(), errBuf.String(), err
}

func TestHubSecretMigrate_DecodeAndVerifyWithLegacySessionSecret(t *testing.T) {
	const (
		hubID         = "hub-legacy-test"
		gcpProject    = "test-gcp-proj"
		sessionSecret = "test-only-migrate-session-secret-01"
		plaintext     = "super-secret-plaintext-token-998877"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	t.Setenv(sessionSecretEnv, sessionSecret)

	cipher := secret.NewLegacyValueCipher(sessionSecret)
	encrypted, err := cipher.Encrypt(plaintext)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(encrypted, "enc:v1:"))

	cs := openTestSecretStore(t, dbPath)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111101",
		Key:            "API_TOKEN",
		EncryptedValue: encrypted,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "API_TOKEN",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	require.NoError(t, err)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath)
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)

	// Verify DB row switched to Secret Manager reference and local value cleared.
	got, err := cs.GetSecret(context.Background(), "API_TOKEN", store.ScopeUser, "user-1")
	require.NoError(t, err)
	assert.Empty(t, got.EncryptedValue)
	require.NotEmpty(t, got.SecretRef)

	// Verify Secret Manager holds the decoded plaintext (not the enc:v1: envelope).
	smVal, ok := mock.latestValue(got.SecretRef)
	require.True(t, ok, "expected Secret Manager to hold %s", got.SecretRef)
	assert.Equal(t, plaintext, smVal)
	assert.GreaterOrEqual(t, mock.accessCount, 1, "expected read-back verification via AccessSecretVersion")

	// Verify output reports migration and leaks neither plaintext, ciphertext, nor session secret.
	assert.Contains(t, stdout, "MIGRATED  API_TOKEN")
	assert.Contains(t, stdout, "1 migrated")
	for _, sensitive := range []string{plaintext, encrypted, sessionSecret} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
	}
}

func TestHubSecretMigrate_DecodeWithKeyringFile(t *testing.T) {
	const (
		hubID      = "hub-keyring-test"
		gcpProject = "test-gcp-proj"
		plaintext  = "keyring-sealed-plaintext-value-445566"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	krPath := writeCmdKeyring(t, nil)

	k, err := keyring.LoadFile(krPath)
	require.NoError(t, err)
	cipher, err := secret.NewValueCipher(k)
	require.NoError(t, err)
	encrypted, err := cipher.Encrypt(plaintext)
	require.NoError(t, err)

	cs := openTestSecretStore(t, dbPath)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111102",
		Key:            "DB_PASSWORD",
		EncryptedValue: encrypted,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "DB_PASSWORD",
		Scope:          store.ScopeProject,
		ScopeID:        "proj-1",
	})
	require.NoError(t, err)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath, "--keyring-file", krPath)
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)

	got, err := cs.GetSecret(context.Background(), "DB_PASSWORD", store.ScopeProject, "proj-1")
	require.NoError(t, err)
	assert.Empty(t, got.EncryptedValue)
	require.NotEmpty(t, got.SecretRef)

	smVal, ok := mock.latestValue(got.SecretRef)
	require.True(t, ok)
	assert.Equal(t, plaintext, smVal)
	assert.GreaterOrEqual(t, mock.accessCount, 1)

	assert.Contains(t, stdout, "MIGRATED  DB_PASSWORD")
	for _, sensitive := range []string{plaintext, encrypted} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
	}
	assertNoCmdKRSecret(t, stdout)
	assertNoCmdKRSecret(t, stderr)
}

func TestHubSecretMigrate_ReadBackVerificationFailureLeavesRowUntouched(t *testing.T) {
	const (
		hubID         = "hub-verify-fail"
		gcpProject    = "test-gcp-proj"
		sessionSecret = "test-only-verify-session-secret"
		plaintext     = "secret-must-match-on-readback-112233"
		corrupted     = "corrupted-readback-payload-999999"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	t.Setenv(sessionSecretEnv, sessionSecret)

	cipher := secret.NewLegacyValueCipher(sessionSecret)
	encrypted, err := cipher.Encrypt(plaintext)
	require.NoError(t, err)

	cs := openTestSecretStore(t, dbPath)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111103",
		Key:            "WEBHOOK_SECRET",
		EncryptedValue: encrypted,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "WEBHOOK_SECRET",
		Scope:          store.ScopeUser,
		ScopeID:        "user-verify",
	})
	require.NoError(t, err)

	// Predict the Secret Manager resource path and force AccessSecretVersion
	// to return a different payload so read-back verification fails.
	smName := secret.NewGCPBackendWithClient(cs, mock, gcpProject, hubID).ExternalSecretName("WEBHOOK_SECRET", store.ScopeUser, "user-verify")
	fullPath := fmt.Sprintf("projects/%s/secrets/%s", gcpProject, smName)
	mock.accessData[fullPath] = []byte(corrupted)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath)
	require.ErrorIs(t, err, secret.ErrMigrationIncomplete)

	// DB row must remain untouched so a later run can retry.
	got, getErr := cs.GetSecret(context.Background(), "WEBHOOK_SECRET", store.ScopeUser, "user-verify")
	require.NoError(t, getErr)
	assert.Empty(t, got.SecretRef, "DB row must not be switched when read-back verification fails")
	assert.Equal(t, encrypted, got.EncryptedValue)

	assert.Contains(t, stdout, "UNVERIFIED  WEBHOOK_SECRET")
	assert.Contains(t, stdout, "1 unverified")
	for _, sensitive := range []string{plaintext, encrypted, corrupted, sessionSecret} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
		assert.NotContains(t, err.Error(), sensitive)
	}
}

func TestHubSecretMigrate_RepairsEncodedEnvelopeInSecretManager(t *testing.T) {
	const (
		hubID         = "hub-repair-test"
		gcpProject    = "test-gcp-proj"
		sessionSecret = "test-only-repair-session-secret"
		plaintext     = "repaired-plaintext-secret-776655"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	t.Setenv(sessionSecretEnv, sessionSecret)

	cipher := secret.NewLegacyValueCipher(sessionSecret)
	envelope, err := cipher.Encrypt(plaintext)
	require.NoError(t, err)

	// Simulate an earlier buggy migration: DB row already points at GCP SM,
	// and GCP SM holds the enc:v1: at-rest envelope instead of plaintext.
	cs := openTestSecretStore(t, dbPath)
	smName := secret.NewGCPBackendWithClient(cs, mock, gcpProject, hubID).ExternalSecretName("OLD_MIGRATED_KEY", store.ScopeUser, "user-repair")
	fullPath := fmt.Sprintf("projects/%s/secrets/%s", gcpProject, smName)
	mock.seed(t, gcpProject, smName, envelope)

	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:         "11111111-1111-4111-8111-111111111104",
		Key:        "OLD_MIGRATED_KEY",
		SecretRef:  "gcpsm:" + fullPath,
		SecretType: store.SecretTypeEnvironment,
		Target:     "OLD_MIGRATED_KEY",
		Scope:      store.ScopeUser,
		ScopeID:    "user-repair",
	})
	require.NoError(t, err)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath)
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)

	smVal, ok := mock.latestValue(fullPath)
	require.True(t, ok)
	assert.Equal(t, plaintext, smVal, "repaired secret in Secret Manager must hold decoded plaintext")
	assert.Contains(t, stdout, "REPAIRED  OLD_MIGRATED_KEY")
	assert.Contains(t, stdout, "1 repaired")
	for _, sensitive := range []string{plaintext, envelope, sessionSecret} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
	}
}

func TestHubSecretMigrate_FailingDecodeRowReportsIDOnlyAndRedactsValues(t *testing.T) {
	const (
		hubID         = "hub-decode-fail"
		gcpProject    = "test-gcp-proj"
		sessionSecret = "test-only-good-session-secret"
		wrongSecret   = "test-only-other-session-secret"
		goodPlaintext = "good-secret-value-12345"
		badPlaintext  = "undecodable-secret-value-67890"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	t.Setenv(sessionSecretEnv, sessionSecret)

	goodEnc, err := secret.NewLegacyValueCipher(sessionSecret).Encrypt(goodPlaintext)
	require.NoError(t, err)
	badEnc, err := secret.NewLegacyValueCipher(wrongSecret).Encrypt(badPlaintext)
	require.NoError(t, err)

	cs := openTestSecretStore(t, dbPath)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111105",
		Key:            "GOOD_KEY",
		EncryptedValue: goodEnc,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "GOOD_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	require.NoError(t, err)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111106",
		Key:            "BAD_DECODE_KEY",
		EncryptedValue: badEnc,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "BAD_DECODE_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-1",
	})
	require.NoError(t, err)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath)
	require.ErrorIs(t, err, secret.ErrMigrationIncomplete)

	// Good row was migrated and verified.
	gotGood, getErr := cs.GetSecret(context.Background(), "GOOD_KEY", store.ScopeUser, "user-1")
	require.NoError(t, getErr)
	require.NotEmpty(t, gotGood.SecretRef)
	smVal, ok := mock.latestValue(gotGood.SecretRef)
	require.True(t, ok)
	assert.Equal(t, goodPlaintext, smVal)

	// Failing row stayed untouched in the DB.
	gotBad, getErr := cs.GetSecret(context.Background(), "BAD_DECODE_KEY", store.ScopeUser, "user-1")
	require.NoError(t, getErr)
	assert.Empty(t, gotBad.SecretRef)
	assert.Equal(t, badEnc, gotBad.EncryptedValue)

	// Output reports the failing row by ID only; no secret values or keys leaked.
	assert.Contains(t, stdout, "SKIP-DECODE  row 11111111-1111-4111-8111-111111111106")
	assert.Contains(t, stdout, "1 migrated")
	assert.Contains(t, stdout, "1 decode failure(s)")
	assert.NotContains(t, stdout, "BAD_DECODE_KEY")
	for _, sensitive := range []string{goodPlaintext, goodEnc, badPlaintext, badEnc, sessionSecret, wrongSecret} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
		assert.NotContains(t, err.Error(), sensitive)
	}
}

func TestHubSecretMigrate_DryRunMakesNoWrites(t *testing.T) {
	const (
		hubID         = "hub-dryrun-test"
		gcpProject    = "test-gcp-proj"
		sessionSecret = "test-only-dryrun-session-secret"
		plaintext     = "dryrun-secret-value-54321"
	)
	dbPath, cfgPath, mock := secretMigrateTestEnv(t, hubID)
	t.Setenv(sessionSecretEnv, sessionSecret)

	encrypted, err := secret.NewLegacyValueCipher(sessionSecret).Encrypt(plaintext)
	require.NoError(t, err)

	cs := openTestSecretStore(t, dbPath)
	_, err = cs.UpsertSecret(context.Background(), &store.Secret{
		ID:             "11111111-1111-4111-8111-111111111107",
		Key:            "DRY_KEY",
		EncryptedValue: encrypted,
		SecretType:     store.SecretTypeEnvironment,
		Target:         "DRY_KEY",
		Scope:          store.ScopeUser,
		ScopeID:        "user-dry",
	})
	require.NoError(t, err)

	stdout, stderr, err := runHubSecretMigrateCLI(t, "--gcp-project", gcpProject, "--config", cfgPath, "--dry-run")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)

	assert.Equal(t, 0, mock.addCount, "dry-run must not write to Secret Manager")
	got, err := cs.GetSecret(context.Background(), "DRY_KEY", store.ScopeUser, "user-dry")
	require.NoError(t, err)
	assert.Empty(t, got.SecretRef)
	assert.Equal(t, encrypted, got.EncryptedValue)

	assert.Contains(t, stdout, "DRY RUN")
	assert.Contains(t, stdout, "WOULD MIGRATE  DRY_KEY")
	for _, sensitive := range []string{plaintext, encrypted, sessionSecret} {
		assert.NotContains(t, stdout, sensitive)
		assert.NotContains(t, stderr, sensitive)
	}
}

func TestOpenSecretMigrateStore_UnsupportedDriver(t *testing.T) {
	cfg := &config.GlobalConfig{Database: config.DatabaseConfig{Driver: "mysql", URL: "unused"}}
	_, err := openSecretMigrateStore(context.Background(), cfg, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mysql")
}

func TestOpenSecretMigrateStore_SQLiteDefaultAndExplicit(t *testing.T) {
	for _, driver := range []string{"", "sqlite"} {
		t.Run(fmt.Sprintf("driver=%q", driver), func(t *testing.T) {
			dbPath := "file:" + t.TempDir() + "/secret-migrate-test.db"
			cfg := &config.GlobalConfig{Database: config.DatabaseConfig{Driver: driver, URL: dbPath}}
			cs, err := openSecretMigrateStore(context.Background(), cfg, false)
			require.NoError(t, err)
			defer func() { _ = cs.Close() }()
			_, err = cs.ListSecrets(context.Background(), store.SecretFilter{})
			assert.NoError(t, err)
		})
	}
}

func TestOpenSecretMigrateStore_DryRunFailsOnMissingFile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "secret-migrate-dry-run-missing.db")
	cfg := &config.GlobalConfig{Database: config.DatabaseConfig{Driver: "sqlite", URL: "file:" + dbPath}}

	_, err := openSecretMigrateStore(context.Background(), cfg, true /* dryRun */)
	require.Error(t, err, "opening a nonexistent database read-only must fail, not silently create it")

	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Errorf("--dry-run must not create the database file; stat error: %v", statErr)
	}
}

func TestOpenSecretMigrateStore_DryRunReadsExistingWithoutWriting(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "secret-migrate-dry-run-existing.db")
	cfg := &config.GlobalConfig{Database: config.DatabaseConfig{Driver: "sqlite", URL: "file:" + dbPath}}

	seedCS, err := openSecretMigrateStore(context.Background(), cfg, false)
	require.NoError(t, err)
	require.NoError(t, seedCS.CreateSecret(context.Background(), &store.Secret{
		ID: tid("dry-run-existing"), Key: "API_KEY", Scope: "user", ScopeID: "user-1",
	}))
	require.NoError(t, seedCS.Close())

	cs, err := openSecretMigrateStore(context.Background(), cfg, true /* dryRun */)
	require.NoError(t, err, "dry-run must still be able to read an existing, already-migrated database")
	defer func() { _ = cs.Close() }()

	secrets, err := cs.ListSecrets(context.Background(), store.SecretFilter{})
	require.NoError(t, err)
	assert.Len(t, secrets, 1)

	err = cs.CreateSecret(context.Background(), &store.Secret{ID: tid("dry-run-write-attempt"), Key: "OTHER", Scope: "user", ScopeID: "user-1"})
	assert.Error(t, err, "a write through the --dry-run (read-only) connection must fail")
}

func TestCheckSecretMigrateHubIDAgainstExistingRecords_MismatchRefused(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)
	require.NoError(t, db.CreateSecret(ctx, &store.Secret{
		ID: tid("hub-scope-existing"), Key: hub.SecretKeyAgentSigningKey, Scope: store.ScopeHub, ScopeID: "old-hub-id",
	}))

	err := checkSecretMigrateHubIDAgainstExistingRecords(ctx, db, "new-hub-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "old-hub-id")
}

func TestCheckSecretMigrateHubIDAgainstExistingRecords_MatchAllowed(t *testing.T) {
	ctx := context.Background()
	db := newTestStore(t)
	require.NoError(t, db.CreateSecret(ctx, &store.Secret{
		ID: tid("hub-scope-existing-match"), Key: hub.SecretKeyAgentSigningKey, Scope: store.ScopeHub, ScopeID: "hub-1",
	}))

	assert.NoError(t, checkSecretMigrateHubIDAgainstExistingRecords(ctx, db, "hub-1"))
}

func TestCheckSecretMigrateHubIDAgainstExistingRecords_NoRecordsAllowed(t *testing.T) {
	db := newTestStore(t)
	assert.NoError(t, checkSecretMigrateHubIDAgainstExistingRecords(context.Background(), db, "any-hub-id"))
}
