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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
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
	// (openMigrateNamesStore below) and writes rows, so it is pinned like the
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

	db, err := openMigrateNamesStore(ctx, cfg, migrateDryRun)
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
		if err := checkMigrateNamesHubIDAgainstExistingRecords(ctx, db, hubID); err != nil {
			return err
		}
	}
	printMigrateNamesHubID(cmd, hubID, secret.SecretNamePrefixForHubID(hubID))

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
