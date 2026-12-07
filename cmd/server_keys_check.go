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
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	keysCheckDB      string
	keysCheckNoStore bool
)

var serverKeysCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Validate the server keyring configuration without starting services",
	Long: `Validate the server keyring configuration as a starting Hub would,
without starting services: the keyring file path, its permissions and
schema, and this release's keyring limits.

When a Hub database is configured and present (or passed with --db), it is
opened read only to verify that the encryption keyring still includes every
reader key needed by stored secret values (and any database encryption
policy) while the stored-value backend migration (secret-hub-id-migration)
is not marked complete. Pass --no-store to validate the keyring file only.

Without a keyring file (legacy single-secret mode) there is no keyring file
to validate; if a database is checked, the stored-value migration reader-key
guard still applies.

Exit codes: 0 valid; 1 the operation failed (database open or read); 2 invalid
configuration or an unmet precondition.`,
	Args: cobra.NoArgs,
	RunE: runServerKeysCheck,
}

func init() {
	serverKeysCmd.AddCommand(serverKeysCheckCmd)
	addKeysCheckFlags(serverKeysCheckCmd.Flags())
}

// addKeysCheckFlags registers the check flags.
func addKeysCheckFlags(fs *pflag.FlagSet) {
	fs.StringVar(&keysCheckDB, "db", "", "Database DSN (overrides config/env)")
	fs.BoolVar(&keysCheckNoStore, "no-store", false, "Validate the keyring only; do not open the database")
}

func runServerKeysCheck(cmd *cobra.Command, _ []string) error {
	s, err := loadKeysSettings(cmd)
	if err != nil {
		return err
	}
	k, err := loadKeysKeyring(s)
	if err != nil {
		return err
	}
	c, err := keysValueCipher(k)
	if err != nil {
		return err
	}
	if !keysCheckNoStore {
		cs, err := openKeysCheckStore(s)
		if err != nil {
			return err
		}
		if cs != nil {
			defer func() { _ = cs.Close() }()
			guard, err := hub.CheckStoredValueMigrationReaderKeys(cmd.Context(), cs, c)
			if err != nil {
				return keysFailed(err)
			}
			if guard.Blocked {
				return keysInvalid(errors.New(guard.Message()))
			}
		}
	}
	out := cmd.OutOrStdout()
	if k == nil {
		_, _ = fmt.Fprintln(out, "No keyring file configured: legacy single-secret mode; nothing to validate.")
		return nil
	}
	_, _ = fmt.Fprintf(out, "Keyring file is valid: revision %q, signing active %q, encryption active %q.\n",
		k.Revision(), k.Signing().ActiveID(), k.Encryption().ActiveID())
	return nil
}

// openKeysCheckStore opens the Hub database read only for `scion server keys
// check` when a database is available: always when --db is passed or the
// driver is postgres, and for sqlite when the configured database file exists
// on disk (so offline / pre-bootstrap checks succeed without --no-store).
func openKeysCheckStore(s keysSettings) (*entadapter.CompositeStore, error) {
	driver, dsn, err := resolvePreflightDSN(false, "", keysCheckDB, s.cfg)
	if err != nil {
		return nil, keysInvalid(err)
	}
	if dsn == "" {
		return nil, nil
	}
	if keysCheckDB == "" && (strings.EqualFold(driver, "sqlite") || driver == "") {
		if _, err := os.Stat(sqliteDSNPath(dsn)); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	client, err := openPreflightClient(driver, dsn)
	if err != nil {
		return nil, keysFailed(fmt.Errorf("opening the database read only: %w", err))
	}
	return entadapter.NewCompositeStore(client), nil
}

func sqliteDSNPath(dsn string) string {
	p, isURI := strings.CutPrefix(dsn, "file:")
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if !isURI {
		return p
	}
	p = strings.TrimPrefix(p, "//")
	if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'a' && p[1] <= 'z') || (p[1] >= 'A' && p[1] <= 'Z')) && p[2] == ':' {
		p = p[1:]
	}
	return p
}
