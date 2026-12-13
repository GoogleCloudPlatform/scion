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
	"log"
	"log/slog"
	"strings"
	"time"

	policytroubleshooteriam "cloud.google.com/go/policytroubleshooter/iam/apiv3"
	"google.golang.org/api/option"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const gcpAmbientIdentityEnvVar = "SCION_SERVER_HUB_GCPAMBIENTIDENTITY"

// gcpAmbientIdentityDecision is the startup policy decision for probing
// ambient GCP Application Default Credentials for Hub GCP agent identity
// features (token generation, service-account minting, and Policy
// Troubleshooter actAs checks).
type gcpAmbientIdentityDecision struct {
	Enabled      bool
	AutoDetected bool
	Reason       string
}

// resolveGCPAmbientIdentity decides whether the Hub probes ambient GCP
// credentials at startup for GCP agent identity features.
//
// Precedence:
//  1. Explicit server.hub.gcp_ambient_identity (true or false) wins in every mode.
//  2. When unset: off on workstation hubs (!hostedMode) and test-class hubs
//     (server.hub.class: test); on (auto-detected) on other hosted hubs.
func resolveGCPAmbientIdentity(hostedMode bool, hubClass string, configured *bool) gcpAmbientIdentityDecision {
	if configured != nil {
		if *configured {
			return gcpAmbientIdentityDecision{
				Enabled: true,
				Reason:  fmt.Sprintf("explicitly enabled by %s=true", config.HubGCPAmbientIdentityKey),
			}
		}
		return gcpAmbientIdentityDecision{
			Enabled: false,
			Reason:  fmt.Sprintf("explicitly disabled by %s=false", config.HubGCPAmbientIdentityKey),
		}
	}
	if !hostedMode {
		return gcpAmbientIdentityDecision{
			Enabled: false,
			Reason:  fmt.Sprintf("default off in workstation mode (set %s: true or %s=true to enable)", config.HubGCPAmbientIdentityKey, gcpAmbientIdentityEnvVar),
		}
	}
	if config.IsTestHubClass(hubClass) {
		return gcpAmbientIdentityDecision{
			Enabled: false,
			Reason:  fmt.Sprintf("default off for test-class hub (set %s: true or %s=true to enable)", config.HubGCPAmbientIdentityKey, gcpAmbientIdentityEnvVar),
		}
	}
	return gcpAmbientIdentityDecision{
		Enabled:      true,
		AutoDetected: true,
		Reason:       fmt.Sprintf("auto-detected in hosted mode (%s unset)", config.HubGCPAmbientIdentityKey),
	}
}

type gcpIdentityHubTarget interface {
	SetGCPTokenGenerator(hub.GCPTokenGenerator)
	SetGCPServiceAccountAdmin(hub.GCPServiceAccountAdmin)
	SetGCPProjectID(string)
	SetSAAssignChecker(store.CallerPermissionChecker)
	SetHookIdentityChecker(store.CallerPermissionChecker)
	SetSAProjectAccessProbe(hub.SAProjectAccessProbe, string)
	DenyUnknownFailOpen() bool
	NoteSAAssignCheckCall(error)
}

type gcpIdentityInitDeps struct {
	newTokenGenerator      func(ctx context.Context) (hub.GCPTokenGenerator, error)
	newAdminClient         func(ctx context.Context) (hub.GCPServiceAccountAdmin, error)
	resolveProjectID       func(configured string) (string, error)
	initPolicyTroubleshoot func(ctx context.Context, target gcpIdentityHubTarget, projectID, hubSAEmail string) error
	logger                 *slog.Logger
}

func defaultGCPIdentityInitDeps() gcpIdentityInitDeps {
	return gcpIdentityInitDeps{
		newTokenGenerator: func(ctx context.Context) (hub.GCPTokenGenerator, error) {
			return hub.NewIAMTokenGenerator(ctx, "")
		},
		newAdminClient: func(ctx context.Context) (hub.GCPServiceAccountAdmin, error) {
			return hub.NewIAMAdminClient(ctx)
		},
		resolveProjectID: hub.ResolveGCPProjectID,
		initPolicyTroubleshoot: func(ctx context.Context, target gcpIdentityHubTarget, ptProjectID, hubSAEmail string) error {
			ptClient, ptErr := policytroubleshooteriam.NewPolicyTroubleshooterClient(ctx,
				option.WithQuotaProject(ptProjectID),
			)
			if ptErr != nil {
				return ptErr
			}
			checker := hub.NewPolicyTroubleshooterChecker(ptClient, hubSAEmail, target.DenyUnknownFailOpen())
			// Follow reloads of the deny-unknown fallback policy.
			checker.SetDenyUnknownPolicySource(target.DenyUnknownFailOpen)
			// Report real API calls, not cached results, to the admin
			// diagnostic for the assignment check.
			checker.SetCallObserver(target.NoteSAAssignCheckCall)
			cached := hub.NewCachedCallerPermissionChecker(checker,
				60*time.Second, // allowTTL
				10*time.Second, // denyTTL
			)
			target.SetSAAssignChecker(cached)
			target.SetHookIdentityChecker(cached)
			// Registration and verification warn when the hub's identity
			// cannot read IAM policy in an account's GCP project other
			// than this one; the assignment check would fail there.
			target.SetSAProjectAccessProbe(hub.NewPTProjectAccessProbe(ptClient), ptProjectID)
			return nil
		},
	}
}

// initHubGCPIdentity initializes the Hub's GCP agent identity clients (IAM
// token generator, IAM service-account admin for minting, and Policy
// Troubleshooter for actAs checks) according to resolveGCPAmbientIdentity.
//
// When disabled, no Application Default Credentials or GCE metadata server
// lookups are performed. When auto-detected in hosted mode and at least one
// capability succeeds using ambient credentials, a prominent startup warning
// is logged.
func initHubGCPIdentity(ctx context.Context, target gcpIdentityHubTarget, cfg *config.GlobalConfig, hostedMode bool, deps gcpIdentityInitDeps) {
	logger := deps.logger
	if logger == nil {
		logger = slog.Default()
	}

	decision := resolveGCPAmbientIdentity(hostedMode, cfg.Hub.HubClass, cfg.Hub.GCPAmbientIdentity)
	if !decision.Enabled {
		log.Printf("Ambient GCP identity disabled (%s); skipping GCP token generator, service account minting, and Policy Troubleshooter initialization", decision.Reason)
		return
	}

	var enabledCapabilities []string
	var hubSAEmail string
	var resolvedProjectID string

	// Initialize GCP token generator for agent identity impersonation.
	// This uses Application Default Credentials; on GCE/Cloud Run the Hub's
	// own SA is auto-detected. Non-fatal if GCP is not available.
	gcpGen, gcpErr := deps.newTokenGenerator(ctx)
	if gcpErr != nil {
		log.Printf("GCP token generator not available (agent GCP identity disabled): %v", gcpErr)
	} else {
		target.SetGCPTokenGenerator(hub.NewCachedGCPTokenGenerator(gcpGen))
		enabledCapabilities = append(enabledCapabilities, "token_generation")
		hubSAEmail = gcpGen.ServiceAccountEmail()
		if hubSAEmail != "" {
			log.Printf("GCP token generator configured (hub SA: %s)", hubSAEmail)
		} else {
			log.Printf("GCP token generator configured (hub SA: unknown - not running on GCE)")
		}
	}

	// Initialize GCP IAM admin client for minting service accounts.
	// Non-fatal if GCP is not available — minting will be disabled.
	gcpAdmin, adminErr := deps.newAdminClient(ctx)
	if adminErr != nil {
		log.Printf("GCP IAM admin not available (service account minting disabled): %v", adminErr)
	} else {
		// Resolve project ID for minting
		if projectID, err := deps.resolveProjectID(cfg.Hub.GCPProjectID); err != nil {
			log.Printf("GCP project ID not available (service account minting disabled): %v", err)
		} else {
			target.SetGCPServiceAccountAdmin(gcpAdmin)
			target.SetGCPProjectID(projectID)
			resolvedProjectID = projectID
			enabledCapabilities = append(enabledCapabilities, "service_account_minting")
			log.Printf("GCP service account minting configured (project: %s)", projectID)
		}
	}

	// Initialize Policy Troubleshooter checker for actAs checks.
	// Non-fatal if the PT API is not available — the existing disabled checker
	// remains in place and denies when mode is "enforce" (fail-closed by
	// construction). Requires a GCP project ID for quota/billing context and
	// the GCP token generator for diagnostic messages.
	ptProjectID, ptProjErr := deps.resolveProjectID(cfg.Hub.GCPProjectID)
	if ptProjErr != nil {
		log.Printf("Policy Troubleshooter: no GCP project ID available (actAs check will be unavailable): %v", ptProjErr)
	} else if ptErr := deps.initPolicyTroubleshoot(ctx, target, ptProjectID, hubSAEmail); ptErr != nil {
		log.Printf("Policy Troubleshooter not available (actAs check will be unavailable; ensure Policy Troubleshooter API is enabled and Hub SA has serviceUsage.serviceUsageConsumer role): %v", ptErr)
	} else {
		if resolvedProjectID == "" {
			resolvedProjectID = ptProjectID
		}
		enabledCapabilities = append(enabledCapabilities, "policy_troubleshooter")
		// Both surfaces share one checker instance and one cache.
		log.Printf("Policy Troubleshooter checker configured for actAs checks (quota project: %s)", ptProjectID)
	}

	if decision.AutoDetected && len(enabledCapabilities) > 0 {
		logger.Warn(
			"WARNING: ambient GCP credentials were auto-detected and enabled for Hub GCP agent identity; "+
				"set "+config.HubGCPAmbientIdentityKey+"=true ("+gcpAmbientIdentityEnvVar+"=true) to opt in explicitly "+
				"or "+config.HubGCPAmbientIdentityKey+"=false ("+gcpAmbientIdentityEnvVar+"=false) to disable",
			"capabilities", strings.Join(enabledCapabilities, ","),
			"hub_sa", hubSAEmail,
			"gcp_project_id", resolvedProjectID,
			"setting", config.HubGCPAmbientIdentityKey,
			"env_var", gcpAmbientIdentityEnvVar,
		)
	}
}
