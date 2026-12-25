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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorkstationSessionSecret_DoesNotAlterValueCipherOrStartupAudit verifies
// that persisting a workstation web session secret leaves serverValueCipher
// (modeDisabled without an explicit secret/keyring) and the Hub's startup
// encryption audit unchanged for existing hubs with both plaintext and
// previously-encrypted stored secrets.
func TestWorkstationSessionSecret_DoesNotAlterValueCipherOrStartupAudit(t *testing.T) {
	resetWorkstationSessionTestState(t)
	oldVC := serverValueCipher
	t.Cleanup(func() { serverValueCipher = oldVC })

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "hub.db")

	entClient, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = entClient.Close() })
	require.NoError(t, entc.AutoMigrate(ctx, entClient))
	st := entadapter.NewCompositeStore(entClient)

	// Seed an existing workstation hub database with:
	// 1. A plaintext secret (standard workstation hub prior to this change).
	_, err = st.UpsertSecret(ctx, &store.Secret{
		ID:             "00000000-0000-4000-8000-000000000001",
		Key:            "SYNTHETIC_PLAIN_SECRET",
		EncryptedValue: "synthetic-plaintext-value",
		Scope:          store.ScopeHub,
		ScopeID:        "workstation-hub-id",
	})
	require.NoError(t, err)

	// 2. A secret encrypted under a prior explicit session secret.
	priorEnc, err := secret.NewLegacyValueCipher("test-only-prior-explicit-secret").Encrypt("synthetic-prior-value")
	require.NoError(t, err)
	_, err = st.UpsertSecret(ctx, &store.Secret{
		ID:             "00000000-0000-4000-8000-000000000002",
		Key:            "SYNTHETIC_PRIOR_ENC_SECRET",
		EncryptedValue: priorEnc,
		Scope:          store.ScopeHub,
		ScopeID:        "workstation-hub-id",
	})
	require.NoError(t, err)

	// Baseline: buildServerValueCipher and hub.New before any session-secret file exists.
	require.NoError(t, buildServerValueCipher())
	require.NotNil(t, serverValueCipher)
	assert.False(t, serverValueCipher.Enabled(), "workstation without explicit secret uses disabled cipher")

	hubSrv1, err := hub.New(hub.ServerConfig{
		HubID:       "workstation-hub-id",
		ValueCipher: serverValueCipher,
	}, st)
	require.NoError(t, err)
	// Re-open once before creating session-secret so steady-state infrastructure
	// signing keys persisted on first boot are part of the baseline audit.
	hubSrvBaseline, err := hub.New(hub.ServerConfig{
		HubID:       "workstation-hub-id",
		ValueCipher: serverValueCipher,
	}, st)
	require.NoError(t, err)
	baselineAudit := hubSrvBaseline.EncryptionAudit()
	require.True(t, baselineAudit.Done)
	assert.GreaterOrEqual(t, baselineAudit.ByFormat["plaintext"], 1, "plaintext rows readable")
	assert.Zero(t, baselineAudit.ByFormat["v1"], "no v1 rows in workstation mode without explicit secret")
	assert.Empty(t, baselineAudit.BackupUnreadable, "infrastructure backups readable")
	require.Len(t, baselineAudit.Unreadable, 1, "prior enc:v1 row unreadable without its explicit secret")
	assert.Equal(t, "00000000-0000-4000-8000-000000000002", baselineAudit.Unreadable[0].ID)
	assert.Equal(t, "no_decryption_key", baselineAudit.Unreadable[0].Kind)

	// Start workstation web server: creates <globalDir>/session-secret.
	cfg := &config.GlobalConfig{}
	cfg.Hub.Host = "127.0.0.1"
	base := resolvedWebBaseURL{URL: "http://127.0.0.1:8080", Source: "default"}
	webSrv, err := initWebServer(ctx, cfg, hubSrv1, "scion_dev_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", base, false, "", nil, nil, dir)
	require.NoError(t, err)
	defer func() { _ = webSrv.Shutdown(context.Background()) }()

	raw, err := os.ReadFile(filepath.Join(dir, workstationSessionSecretFileName))
	require.NoError(t, err)
	require.NotEmpty(t, strings.TrimSpace(string(raw)))

	// Restart: buildServerValueCipher + hub.New with <globalDir>/session-secret already on disk.
	require.NoError(t, buildServerValueCipher())
	assert.False(t, serverValueCipher.Enabled(), "persisted web session-secret must not enable legacy value encryption")

	hubSrv2, err := hub.New(hub.ServerConfig{
		HubID:       "workstation-hub-id",
		ValueCipher: serverValueCipher,
	}, st)
	require.NoError(t, err)
	afterAudit := hubSrv2.EncryptionAudit()
	require.True(t, afterAudit.Done)
	assert.Equal(t, baselineAudit.ByFormat, afterAudit.ByFormat, "format counts must be unchanged")
	assert.Equal(t, baselineAudit.BackupUnreadable, afterAudit.BackupUnreadable, "backup unreadable list must be unchanged")
	assert.Equal(t, baselineAudit.Unreadable, afterAudit.Unreadable, "startup encryption audit result must be unchanged")
}
