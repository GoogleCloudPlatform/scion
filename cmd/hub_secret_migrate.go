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

package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/spf13/cobra"
)

var (
	migrateProject                   string
	migrateCredentials               string
	migrateDryRun                    bool
	migrateHubID                     string
	migrateTimeout                   time.Duration
	migrateConfigPath                string
	migrateKeyringFile               string
	migrateKeyringAllowWorldReadable bool
)

// secretMigrateNewGCPBackend is secret.NewGCPBackend; overridden in tests to
// inject a fake SMClient-backed GCPBackend without contacting GCP.
var secretMigrateNewGCPBackend = secret.NewGCPBackend

var hubSecretMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Migrate database-stored secrets to GCP Secret Manager",
	Long: `Migrate database-stored secrets from the Hub database into GCP Secret Manager
using the same verified migration as the Hub's secret-hub-id-migration
maintenance migration (ptone/scion#7633).

For each secret in the Hub database:
  1. Loads the Hub's local value cipher from server.keyring_file (--keyring-file)
     or the legacy session secret in the environment (SCION_SERVER_SESSION_SECRET).
  2. For rows without a Secret Manager reference, decodes the stored at-rest value,
     writes the decoded value to GCP Secret Manager, reads it back to verify, and
     conditionally switches the database row to the Secret Manager reference.
  3. For rows that already reference Secret Manager, reads the Secret Manager value
     back to verify it is readable; if it holds a local at-rest envelope written by
     an earlier run, decodes it under the local cipher, writes the decoded value
     back, and verifies it.
  4. Leaves any row that fails decode, write, read-back verification, or conditional
     update untouched in the database and exits non-zero so a later run can retry.
     Secret values are never written to logs or error messages.

Hub ID is resolved the same way the running Hub server resolves it at startup
(--hub-id, then --config's server.hub.hub_id, then the server's environment/
hostname fallback). Pass --config if the server uses a non-default configuration
file, or --hub-id explicitly.

Examples:
  # Preview what would be migrated or repaired without making changes
  scion hub secret migrate --gcp-project=my-project --dry-run

  # Migrate secrets to GCP Secret Manager
  scion hub secret migrate --gcp-project=my-project`,
	Args: gcpProjectArgs(cobra.ArbitraryArgs),
	RunE: runSecretMigrate,
}

func init() {
	hubSecretCmd.AddCommand(hubSecretMigrateCmd)

	hubSecretMigrateCmd.Flags().StringVar(&migrateProject, "gcp-project", "", "GCP project ID (required)")
	hubSecretMigrateCmd.Flags().StringVar(&migrateCredentials, "credentials", "", "Path to GCP credentials JSON file")
	hubSecretMigrateCmd.Flags().BoolVar(&migrateDryRun, "dry-run", false, "Show what would be migrated without making changes")
	hubSecretMigrateCmd.Flags().StringVar(&migrateHubID, "hub-id", "", "Hub instance ID for secret namespacing (defaults to the resolved server hub ID)")
	hubSecretMigrateCmd.Flags().DurationVar(&migrateTimeout, "timeout", 5*time.Minute, "Maximum time to run before aborting (increase for a large number of secrets)")
	hubSecretMigrateCmd.Flags().StringVarP(&migrateConfigPath, "config", "c", "", "Path to server configuration file (must match the one the running hub server uses)")
	hubSecretMigrateCmd.Flags().StringVar(&migrateKeyringFile, "keyring-file", "", "Keyring file path (overrides server.keyring_file)")
	hubSecretMigrateCmd.Flags().BoolVar(&migrateKeyringAllowWorldReadable, "keyring-file-allow-world-readable", false,
		"Admit a world-readable keyring file (overrides server.keyring_file_allow_world_readable)")

	_ = hubSecretMigrateCmd.MarkFlagRequired("gcp-project")
}

func runSecretMigrate(cmd *cobra.Command, _ []string) error {
	// Offline hub-store writer: opens the hub database directly
	// (openSecretMigrateStore below) and writes rows, so it is pinned like the
	// other offline store-writing subcommands.
	pinProcessUTC()

	if migrateProject == "" {
		return newUsageError("--gcp-project flag is required")
	}

	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(baseCtx, migrateTimeout)
	defer cancel()

	cfg, err := config.LoadGlobalConfig(migrateConfigPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	flags := cmd.Flags()
	if f := flags.Lookup("keyring-file"); f != nil && f.Changed {
		cfg.KeyringFile = migrateKeyringFile
	}
	if f := flags.Lookup("keyring-file-allow-world-readable"); f != nil && f.Changed {
		cfg.KeyringFileAllowWorldReadable = migrateKeyringAllowWorldReadable
	}

	k, err := loadKeyringFromConfig(cfg)
	if err != nil {
		return err
	}
	cipher, err := buildLocalValueCipher(k)
	if err != nil {
		return err
	}

	db, err := openSecretMigrateStore(ctx, cfg, migrateDryRun)
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	credentialsJSON := ""
	if migrateCredentials != "" {
		data, err := os.ReadFile(migrateCredentials)
		if err != nil {
			return fmt.Errorf("failed to read credentials file: %w", err)
		}
		credentialsJSON = string(data)
	}

	hubID, err := resolveSecretMigrateHubID(migrateHubID, cfg, migrateDryRun)
	if err != nil {
		return err
	}
	if hubID == "" {
		return fmt.Errorf("resolved hub ID is empty; pass --hub-id explicitly or configure server.hub.hub_id")
	}
	if migrateHubID == "" {
		if err := checkSecretMigrateHubIDAgainstExistingRecords(ctx, db, hubID); err != nil {
			return err
		}
	}
	printSecretMigrateHubID(cmd, hubID, secret.SecretNamePrefixForHubID(hubID))

	gcpBackend, err := secretMigrateNewGCPBackend(ctx, db, secret.GCPBackendConfig{
		ProjectID:       migrateProject,
		CredentialsJSON: credentialsJSON,
	}, hubID)
	if err != nil {
		return fmt.Errorf("failed to create GCP backend: %w", err)
	}

	_, err = secret.MigrateLocalToGCP(ctx, db, cipher, gcpBackend, migrateDryRun, cmd.OutOrStdout())
	return err
}

// printSecretMigrateHubID writes the resolved hub ID/prefix line to the
// command's own output writer (cmd.OutOrStdout()).
func printSecretMigrateHubID(cmd *cobra.Command, hubID, prefix string) {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Using hub ID: %s (prefix: %s)\n", hubID, prefix)
}

// resolveSecretMigrateHubID resolves the hub ID from an explicit flag value,
// then settings server.hub.hub_id, then the server's environment/hostname
// fallback (read-only under dryRun so --dry-run never writes ~/.scion/hub-id).
func resolveSecretMigrateHubID(flagHubID string, cfg *config.GlobalConfig, dryRun bool) (string, error) {
	if flagHubID != "" {
		return flagHubID, nil
	}
	if cfg != nil && cfg.Hub.HubID != "" {
		return cfg.Hub.HubID, nil
	}
	if !dryRun {
		if cfg != nil {
			return cfg.Hub.ResolveHubID(), nil
		}
		return config.ResolveHubIDFromEnv(), nil
	}
	id, ok := config.ResolveHubIDFromEnvReadOnly()
	if !ok {
		return "", fmt.Errorf("cannot resolve a hub ID without writing to disk for --dry-run (no server.hub.hub_id configured, no SCION_SERVER_HUB_HUBID or K_SERVICE set, and no persisted ~/.scion/hub-id yet); pass --hub-id explicitly")
	}
	return id, nil
}

// checkSecretMigrateHubIDAgainstExistingRecords refuses to proceed with a
// resolved hub ID that disagrees with an existing hub-scope secret record's
// ScopeID, unless the operator passed --hub-id explicitly.
func checkSecretMigrateHubIDAgainstExistingRecords(ctx context.Context, db store.SecretStore, hubID string) error {
	records, err := db.ListSecrets(ctx, store.SecretFilter{Scope: store.ScopeHub})
	if err != nil {
		return fmt.Errorf("failed to check existing hub-scope secret records: %w", err)
	}
	for _, r := range records {
		if r.ScopeID != "" && r.ScopeID != hubID {
			return fmt.Errorf("resolved hub ID %q does not match existing hub-scope secret record %q's scope ID %q; pass --hub-id explicitly if this is intentional (e.g. a deliberate hub rename)", hubID, r.Key, r.ScopeID)
		}
	}
	return nil
}

// stripDSNQueryParam removes every occurrence of a "key=..." query parameter
// from a "file:"-style sqlite DSN, leaving other parameters and their order
// intact.
func stripDSNQueryParam(dsn, key string) string {
	idx := strings.Index(dsn, "?")
	if idx < 0 {
		return dsn
	}
	base, query := dsn[:idx], dsn[idx+1:]
	var kept []string
	for _, p := range strings.Split(query, "&") {
		if p == "" || p == key || strings.HasPrefix(p, key+"=") {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return base
	}
	return base + "?" + strings.Join(kept, "&")
}

// openSecretMigrateStore opens the Hub database using the driver configured in
// server settings (sqlite or postgres), mirroring openRecoveryStore in
// cmd/server_recover_authz.go. Under --dry-run, sqlite is opened read-only
// (mode=ro) and postgres uses OpenPostgresReadOnly so --dry-run never writes.
func openSecretMigrateStore(ctx context.Context, cfg *config.GlobalConfig, dryRun bool) (*entadapter.CompositeStore, error) {
	switch strings.ToLower(cfg.Database.Driver) {
	case "sqlite", "":
		dsn := cfg.Database.URL
		if !strings.HasPrefix(dsn, "file:") {
			dsn = "file:" + dsn
		}
		if dryRun {
			roDSN := stripDSNQueryParam(dsn, "mode")
			if strings.Contains(roDSN, "?") {
				roDSN += "&mode=ro"
			} else {
				roDSN += "?mode=ro"
			}
			ec, err := entc.OpenSQLiteReadOnly(roDSN)
			if err != nil {
				return nil, fmt.Errorf("failed to open sqlite database read-only: %w", err)
			}
			return entadapter.NewCompositeStore(ec), nil
		}
		if !strings.Contains(dsn, "cache=") {
			if strings.Contains(dsn, "?") {
				dsn += "&cache=shared"
			} else {
				dsn += "?cache=shared"
			}
		}
		ec, err := entc.OpenSQLite(dsn, entc.PoolConfig{})
		if err != nil {
			return nil, fmt.Errorf("failed to open sqlite database: %w", err)
		}
		cs := entadapter.NewCompositeStore(ec)
		if err := migrateHubStore(ctx, cs, cfg.Database.AllowShadowedSchema); err != nil {
			_ = cs.Close()
			return nil, fmt.Errorf("failed to run database migration: %w", err)
		}
		return cs, nil
	case "postgres":
		if dryRun {
			ec, err := entc.OpenPostgresReadOnly(cfg.Database.URL, entc.PoolConfig{})
			if err != nil {
				return nil, fmt.Errorf("failed to open postgres database read-only: %w", err)
			}
			return entadapter.NewCompositeStore(ec), nil
		}
		ec, err := entc.OpenPostgres(cfg.Database.URL, entc.PoolConfig{})
		if err != nil {
			return nil, fmt.Errorf("failed to open postgres database: %w", err)
		}
		cs := entadapter.NewCompositeStore(ec)
		if err := migrateHubStore(ctx, cs, cfg.Database.AllowShadowedSchema); err != nil {
			_ = cs.Close()
			return nil, fmt.Errorf("failed to run database migration: %w", err)
		}
		return cs, nil
	default:
		return nil, fmt.Errorf("unsupported database driver %q", cfg.Database.Driver)
	}
}
