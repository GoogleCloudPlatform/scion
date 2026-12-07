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
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
)

var (
	adminPromoteEmail  string
	adminPromoteDB     string
	adminPromoteConfig string
)

// adminCmd is the top-level command group for administrative operations.
var adminCmd = &cobra.Command{
	Use:   "admin",
	Short: "Administrative and break-glass Hub operations",
	Long: `Administrative operations for managing a Scion Hub and emergency recovery.

Subcommands either call the running Hub's administrative API with a
session-authenticated Hub admin identity (for example 'scion admin system-one')
or, for break-glass recovery such as 'scion admin promote', connect directly to
the database when normal admin access is unavailable.`,
}

// adminPromoteCmd promotes a user to admin role via direct database access.
var adminPromoteCmd = &cobra.Command{
	Use:   "promote",
	Short: "Promote a user to admin role (break-glass)",
	Long: `Promote an existing user to admin role by connecting directly to the database.

This is a break-glass recovery command for situations where all admin users
have been removed or an organization has lost admin access. The command
bypasses the running server and modifies the database directly.

The user must already exist in the database. This command will not create
new users.

Examples:
  # Promote a user using config-derived database connection
  scion admin promote --email user@example.com

  # Promote a user with explicit database URL
  scion admin promote --email user@example.com --db postgres://user:pass@host:5432/db

  # Promote a user with a specific config file
  scion admin promote --email user@example.com --config /path/to/server.yaml`,
	RunE: runAdminPromote,
}

func init() {
	adminCmd.AddCommand(adminPromoteCmd)
	rootCmd.AddCommand(adminCmd)

	adminPromoteCmd.Flags().StringVar(&adminPromoteEmail, "email", "", "Email address of the user to promote (required)")
	adminPromoteCmd.Flags().StringVar(&adminPromoteDB, "db", "", "Database URL/path (overrides config)")
	adminPromoteCmd.Flags().StringVar(&adminPromoteConfig, "config", "", "Path to server configuration file")

	_ = adminPromoteCmd.MarkFlagRequired("email")
}

func runAdminPromote(cmd *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()

	out := cmd.OutOrStdout()

	email := strings.TrimSpace(strings.ToLower(adminPromoteEmail))
	if email == "" {
		return newUsageError("--email is required")
	}

	s, err := openAdminRecoveryStore(ctx, adminPromoteConfig, adminPromoteDB, out)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	return promoteUserToAdmin(ctx, s, email, out)
}

// openAdminRecoveryStore loads server config, applies any --db override, logs
// the redacted database target, and opens a direct store connection for
// break-glass admin recovery commands.
func openAdminRecoveryStore(ctx context.Context, configPath, dbOverride string, out io.Writer) (store.Store, error) {
	cfg, err := config.LoadGlobalConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	if dbOverride != "" {
		if strings.HasPrefix(dbOverride, "postgres://") || strings.HasPrefix(dbOverride, "postgresql://") || strings.Contains(dbOverride, "host=") {
			cfg.Database.Driver = "postgres"
		} else {
			cfg.Database.Driver = "sqlite"
		}
		cfg.Database.URL = dbOverride
	}

	if cfg.Database.URL == "" {
		return nil, fmt.Errorf("no database URL configured; provide --db flag or ensure server config exists")
	}

	_, _ = fmt.Fprintf(out, "Database: %s (%s)\n", cfg.Database.Driver, config.RedactDatabaseURL(cfg.Database.Driver, cfg.Database.URL))

	s, err := openRecoveryStore(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	return s, nil
}

// promoteUserToAdmin promotes the existing user with email to admin: it sets
// the role and creates a protected (admin-api) system super-admin role binding
// in one transaction. When the user is already an admin without a protected
// admin-api binding (e.g. only a system-reconcile binding from admin_emails),
// it replaces that binding with a protected admin-api binding so future
// restarts will not demote them. A hub test identity is refused.
func promoteUserToAdmin(ctx context.Context, s store.Store, email string, out io.Writer) error {
	// Look up the user by email
	user, err := s.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("user with email %q not found in the database; the user must already exist", email)
		}
		return fmt.Errorf("failed to look up user: %w", err)
	}

	// A hub test identity is never promoted: its role is fixed at issuance.
	if !user.IsHumanKind() || store.IsReservedTestIdentityEmail(user.Email) {
		return fmt.Errorf("user %q is a hub test identity; test identities cannot be promoted to admin", email)
	}

	// Invited users receive their hub role at first sign-in.
	if user.Status == store.UserStatusInvited {
		return fmt.Errorf("user %q has not signed in yet; hub roles are assigned when the user first signs in", email)
	}

	// Get super-admin role definition
	rd, err := s.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		return fmt.Errorf("failed to retrieve super-admin role definition: %w", err)
	}

	// Promote to admin (or upgrade an unprotected admin binding to a protected
	// admin-api binding) atomically in one transaction.
	previousRole := user.Role
	alreadyProtected := false
	convertedProtected := false
	err = s.WithTx(ctx, func(tx store.Store) error {
		txUser, err := tx.GetUser(ctx, user.ID)
		if err != nil {
			return fmt.Errorf("failed to re-read user: %w", err)
		}
		if txUser == nil {
			return fmt.Errorf("user %q not found", email)
		}
		if !txUser.IsHumanKind() || store.IsReservedTestIdentityEmail(txUser.Email) {
			return fmt.Errorf("user %q is a hub test identity; test identities cannot be promoted to admin", email)
		}
		if txUser.Status == store.UserStatusInvited {
			return fmt.Errorf("user %q has not signed in yet; hub roles are assigned when the user first signs in", email)
		}

		bindings, err := tx.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, txUser.ID)
		if err != nil {
			return fmt.Errorf("failed to list user role bindings: %w", err)
		}
		hasProtected := false
		var unprotectedIDs []string
		for _, rb := range bindings {
			if rb.RoleDefinitionID == rd.ID && rb.ScopeType == store.RoleScopeSystem && rb.ScopeID == "" {
				if rb.CreatedBy == store.AdminAPICreatedBy {
					hasProtected = true
				} else {
					unprotectedIDs = append(unprotectedIDs, rb.ID)
				}
			}
		}

		previousRole = txUser.Role
		if txUser.Role == store.UserRoleAdmin && hasProtected {
			alreadyProtected = true
			return nil
		}

		if txUser.Role != store.UserRoleAdmin {
			txUser.Role = store.UserRoleAdmin
			if err := tx.UpdateUser(ctx, txUser); err != nil {
				return fmt.Errorf("failed to update user role: %w", err)
			}
		} else {
			convertedProtected = true
		}

		for _, rbID := range unprotectedIDs {
			if err := tx.DeleteRoleBinding(ctx, rbID); err != nil {
				return fmt.Errorf("failed to replace existing super-admin role binding: %w", err)
			}
		}
		if !hasProtected {
			_, err = tx.CreateRoleBinding(ctx, &store.RoleBinding{
				RoleDefinitionID: rd.ID,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      txUser.ID,
				ScopeType:        store.RoleScopeSystem,
				ScopeID:          "",
				CreatedBy:        store.AdminAPICreatedBy,
			})
			if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
				return fmt.Errorf("failed to create super-admin role binding: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	switch {
	case alreadyProtected:
		_, _ = fmt.Fprintf(out, "User %q (%s) is already an admin with a protected binding. No action taken.\n", email, user.ID)
	case convertedProtected:
		_, _ = fmt.Fprintf(out, "User %q (%s) is already an admin; converted to a protected admin binding.\n", email, user.ID)
	default:
		_, _ = fmt.Fprintf(out, "Successfully promoted user %q (%s) from %q to %q.\n", email, user.ID, previousRole, store.UserRoleAdmin)
	}
	return nil
}
