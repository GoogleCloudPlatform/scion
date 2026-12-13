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
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
)

// serverStartupConfigCheckName is the preflight registry name for the shared
// read-only Hub startup-config validation check.
const serverStartupConfigCheckName = "server.startup_config"

const (
	serverStartupConfigCheckTimeout = 10 * time.Second
	conduitExperimentName           = "hub.conduit"
)

// startupPreflightError is one blocking error from a shared startup validator.
type startupPreflightError struct {
	code        string
	err         error
	safeMessage string // fixed message without config values, used when withholding error text
	remediation string
}

// startupPreflightOptions configures a read-only startup-config preflight run.
type startupPreflightOptions struct {
	hosted          bool
	conduitExplicit *bool // optional DB override for hub.conduit (nil when DB is not inspected)
	withholdValues  bool  // true in --colocated-broker-id executor runs
	// secretsScrubbed is true when invoked as a child of a running Hub whose
	// startup scrubbed server secret environment variables via
	// scrubServerSecretEnv(). In that environment, absent env-supplied secrets
	// (session secret, keyring file env, Conduit peer secret env) are expected
	// and must not be reported as missing.
	secretsScrubbed bool
	sessionSecret   string
	sessionSet      bool // when true, use sessionSecret instead of reading env/flags
}

// validateStartupConfigForPreflight validates cfg as a Hub startup config
// without mutating cfg, process globals, files, or any database. Blocking
// startup failures are returned with SeverityBlock and BlocksStartup=true;
// non-blocking advisories are returned with SeverityWarn.
func validateStartupConfigForPreflight(cfg *config.GlobalConfig, hosted bool) []preflight.Finding {
	return validateStartupConfigWithOptions(cfg, startupPreflightOptions{hosted: hosted})
}

func validateStartupConfigWithOptions(cfg *config.GlobalConfig, opts startupPreflightOptions) []preflight.Finding {
	if cfg == nil {
		return nil
	}

	var findings []preflight.Finding
	addBlocking := func(code string, err error, safeMessage, remediation string) {
		msg := err.Error()
		if opts.withholdValues {
			slog.Warn("preflight: startup config check failed", "code", code, "error", err)
			msg = fmt.Sprintf("%s (%s)", safeMessage, withheldNote)
		}
		findings = append(findings, preflight.Finding{
			Check:         serverStartupConfigCheckName,
			Code:          serverStartupConfigCheckName + "." + code,
			Severity:      preflight.SeverityBlock,
			Message:       msg,
			Remediation:   remediation,
			BlocksStartup: true,
		})
	}
	addWarning := func(code, msg, remediation string) {
		findings = append(findings, preflight.Finding{
			Check:       serverStartupConfigCheckName,
			Code:        serverStartupConfigCheckName + "." + code,
			Severity:    preflight.SeverityWarn,
			Message:     msg,
			Remediation: remediation,
		})
	}

	// 1. Validate server.mode.
	if err := config.ValidateServerMode(cfg.Mode); err != nil {
		addBlocking("invalid_server_mode", err,
			"server.mode has an invalid value",
			"set server.mode to \"workstation\" or \"hosted\" (or unset it)")
	}

	// 2. Inspect keyring file and session secret read-only (never mutating global serverKeyring).
	sessionSecret := sessionSecretValue()
	if opts.sessionSet {
		sessionSecret = opts.sessionSecret
	}

	var (
		kr              *keyring.Keyring
		signingRing     *keyring.SigningRing
		keyringFailed   bool
		grantRingShared bool
	)
	if cfg.KeyringFile != "" {
		if cfg.KeyringFile != strings.TrimSpace(cfg.KeyringFile) {
			keyringFailed = true
			addBlocking("keyring_file",
				fmt.Errorf("%s has leading or trailing whitespace (or is only whitespace); set the exact path or unset it", config.KeyringFileKey),
				config.KeyringFileKey+" has leading or trailing whitespace",
				"set the exact path in "+config.KeyringFileKey+" or unset it")
		} else if serverKeyringFromFile() == nil && strings.TrimSpace(sessionSecret) != "" {
			keyringFailed = true
			addBlocking("keyring_legacy_conflict",
				fmt.Errorf("%s cannot be combined with a legacy session secret (--session-secret, %s or %s); remove the legacy secret: the keyring's %q entry replaces it",
					config.KeyringFileKey, sessionSecretEnv, legacySessionSecretEnv, keyring.LegacyID),
				config.KeyringFileKey+" cannot be combined with a legacy session secret",
				"remove SCION_SERVER_SESSION_SECRET / SESSION_SECRET when using "+config.KeyringFileKey)
		} else {
			k, err := loadServerKeyringFile(cfg.KeyringFile, keyring.LoadOptions{AllowWorldReadable: cfg.KeyringFileAllowWorldReadable})
			if err != nil {
				keyringFailed = true
				addBlocking("keyring_file",
					fmt.Errorf("%s: %w", config.KeyringFileKey, err),
					config.KeyringFileKey+" could not be loaded",
					"verify "+config.KeyringFileKey+" exists, is readable, and has valid permissions")
			} else if err := hub.CheckKeyringRelease(k); err != nil {
				keyringFailed = true
				addBlocking("keyring_file",
					fmt.Errorf("%s: %w", config.KeyringFileKey, err),
					config.KeyringFileKey+" is incompatible with this release",
					"update "+config.KeyringFileKey+" to match this release's keyring requirements")
			} else {
				kr = k
				signingRing = k.Signing()
				sessionSecret = ""
			}
		}
	} else if k := serverKeyringFromFile(); k != nil {
		kr = k
		signingRing = k.Signing()
	}

	if kr != nil {
		if c, err := secret.NewValueCipher(kr); err == nil && c.Enabled() {
			grantRingShared = true
		}
	} else if !keyringFailed {
		grantRingShared = secret.NewLegacyValueCipher(sessionSecret).Enabled()
	}

	envSecretUnavailable := opts.secretsScrubbed && kr == nil && cfg.KeyringFile == "" && strings.TrimSpace(sessionSecret) == ""

	signingKeyCheck := func() error {
		if keyringFailed {
			// Already reported as a blocking keyring_file finding above.
			return nil
		}
		if kr != nil {
			if _, err := kr.Signing().Active(hostedHAPresentKeyPurpose, time.Time{}); err != nil {
				return fmt.Errorf("hosted HA deployment requires a durable signing key; the keyring file's signing ring has no usable active generation")
			}
			return nil
		}
		if envSecretUnavailable {
			return nil
		}
		if strings.TrimSpace(sessionSecret) == "" {
			return fmt.Errorf("hosted HA deployment requires a durable session/signing secret; set --session-secret or SCION_SERVER_SESSION_SECRET")
		}
		return nil
	}

	// 3. Shared server preflight checks (read-only, no in-place mutation of cfg).
	postgresURLMissing := false
	for _, pe := range validateServerPreflightCore(cfg, sessionSecret, signingRing, false, false) {
		if pe.code == "postgres_url_missing" {
			postgresURLMissing = true
		}
		if pe.code == "conduit_peer_secret" && opts.secretsScrubbed && strings.TrimSpace(cfg.Hub.Conduit.PeerSecretValue()) == "" {
			continue
		}
		addBlocking(pe.code, pe.err, pe.safeMessage, pe.remediation)
	}

	// 4. Shared hosted HA preflight checks when hosted && isHADeployment(cfg).
	ha := opts.hosted && isHADeployment(cfg)
	if ha {
		haErrs, placeholderAudience := validateHostedHAPreflightCore(cfg, signingKeyCheck, false, false)
		for _, pe := range haErrs {
			if pe.code == "ha_postgres_url_missing" && postgresURLMissing {
				continue
			}
			addBlocking(pe.code, pe.err, pe.safeMessage, pe.remediation)
		}
		if placeholderAudience != "" {
			msg := fmt.Sprintf("IAP audience %q looks like a bootstrap placeholder; IAP token validation will fail on real requests until a valid backend-service audience is configured", placeholderAudience)
			if opts.withholdValues {
				msg = fmt.Sprintf("server.auth.proxy.iap.audience looks like a bootstrap placeholder (%s)", withheldNote)
			}
			addWarning("ha_iap_placeholder_audience", msg,
				"update server.auth.proxy.iap.audience with the real backend-service ID after ingress reconciles")
		}
	}

	// 5. Conduit HA startup readiness when hosted && isHADeployment(cfg) and hub.conduit is explicitly enabled.
	ep, epSource := resolveHubEndpointFrom(cfg, serverEndpointMode{hosted: opts.hosted, hubEnabled: true}, os.Getenv("SCION_HUB_ENDPOINT"), nil)
	seeded, seedErr := resolveStartupExperimentSeeds(cfg, os.Getenv(config.SeedExperimentsEnvVar), experiments.Default(), slog.Default())
	if seedErr != nil {
		addBlocking("experiments_seed", seedErr,
			"startup experiment seed configuration is invalid",
			"fix server.hub.experiments or "+config.SeedExperimentsEnvVar)
	}
	if ha {
		conduitExplicitOn := false
		if opts.conduitExplicit != nil {
			conduitExplicitOn = *opts.conduitExplicit
		} else if val, ok := seeded[conduitExperimentName]; ok {
			conduitExplicitOn = val
		}

		if cfg.Hub.Conduit.ExternalRelay() && !conduitExplicitOn {
			addBlocking("conduit_external_needs_experiment", errConduitExternalNeedsExperiment,
				"server.hub.conduit.relay_mode is external without hub.conduit enabled",
				"enable hub.conduit or remove server.hub.conduit.relay_mode")
		} else if conduitExplicitOn {
			if cfg.Hub.Conduit.ExternalRelay() {
				if strings.TrimSpace(cfg.Hub.Conduit.InternalListen) == "" {
					addBlocking("conduit_external_internal_listen", errConduitExternalNoInternalListen,
						"server.hub.conduit.internal_listen is required in external relay mode",
						"set server.hub.conduit.internal_listen")
				}
				if !opts.secretsScrubbed && strings.TrimSpace(cfg.Hub.Conduit.PeerSecretValue()) == "" {
					addBlocking("conduit_external_peer_secret",
						fmt.Errorf("server.hub.conduit.peer_secret is required when server.hub.conduit.relay_mode is external"),
						"server.hub.conduit.peer_secret is required in external relay mode",
						"set server.hub.conduit.peer_secret or SCION_SERVER_HUB_CONDUIT_PEERSECRET")
				}
				if cfg.Hub.Conduit.IngressValue() == config.ConduitIngressRedirect {
					addBlocking("conduit_external_ingress",
						fmt.Errorf("server.hub.conduit.ingress is redirect, which is not supported yet; use proxy"),
						"server.hub.conduit.ingress=redirect is not supported",
						"set server.hub.conduit.ingress to proxy")
				}
			} else {
				if !grantRingShared && !keyringFailed && !envSecretUnavailable {
					addBlocking("conduit_ha_no_at_rest_key", hub.ErrConduitNoAtRestKey,
						"hosted HA Conduit relay requires a shared at-rest encryption key",
						"set SCION_SERVER_SESSION_SECRET or configure server.keyring_file with an active encryption key")
				}
				if cloudrunenv.IsService() {
					addBlocking("conduit_ha_cloud_run", errConduitRelayOnCloudRun,
						"in-process Conduit relay is not supported on Cloud Run in hosted HA",
						"disable hub.conduit or use external relay mode")
				}
				if err := checkConduitAdvertiseHost(cfg.Hub.Conduit.InternalAdvertise, ep); err != nil {
					addBlocking("conduit_ha_advertise_host", err,
						"server.hub.conduit.internal_advertise uses a disallowed host in hosted HA",
						"set server.hub.conduit.internal_advertise to a direct per-node internal address")
				}
				if strings.TrimSpace(cfg.Hub.Conduit.InternalListen) == "" {
					addBlocking("conduit_ha_internal_listen",
						fmt.Errorf("hosted HA deployment with hub.conduit enabled requires server.hub.conduit.internal_listen so the relay owner-addressability self-check can pass"),
						"server.hub.conduit.internal_listen is required for Conduit in hosted HA",
						"set server.hub.conduit.internal_listen (and internal_advertise if needed), or disable hub.conduit")
				} else if err := config.CheckRelayInternalListen("server.hub.conduit.internal_listen", cfg.Hub.Conduit.InternalListen, cfg.Hub.Conduit.InternalTLS()); err != nil {
					addBlocking("conduit_ha_internal_listen_tls", err,
						"server.hub.conduit.internal_listen requires TLS for a non-loopback address",
						"configure server.hub.conduit.internal_tls_cert_file and internal_tls_key_file, or bind loopback")
				}
			}
		}
	}

	// 6. Non-blocking advisories.
	if strings.EqualFold(cfg.Database.Driver, "postgres") && !ha && cfg.Hub.IsHubIDUnconfigured() {
		addWarning("postgres_unpinned_hub_id",
			singleNodePostgresUnpinnedHubIDWarning,
			"set server.hub.hub_id (or SCION_SERVER_HUB_HUBID) to a stable identifier")
	}
	if opts.hosted && !ha && !opts.secretsScrubbed && kr == nil && cfg.KeyringFile == "" && strings.TrimSpace(sessionSecret) == "" {
		addWarning("hosted_no_signing_secret",
			hostedNoSessionSecretWarning,
			"set SCION_SERVER_SESSION_SECRET (--session-secret) or server.keyring_file")
	}
	if opts.hosted && epSource == hubEndpointSourceLocalhost {
		addWarning("hosted_localhost_endpoint",
			fmt.Sprintf("hosted deployment has no explicit hub base URL; falling back to %s, which is unreachable from dispatched agents", ep),
			"set SCION_SERVER_BASE_URL or server.hub.public_url")
	}

	return findings
}

const (
	singleNodePostgresUnpinnedHubIDWarning = "single-node PostgreSQL hub has no explicit server.hub.hub_id; using persisted hub-id file. Set server.hub.hub_id (or SCION_SERVER_HUB_HUBID) for GCS storage stability and to enable hub.lifecycle_events."
	hostedNoSessionSecretWarning           = "no session secret set; sessions will not survive restarts. Set --session-secret or SCION_SERVER_SESSION_SECRET for durable sessions."
)

// resolvePreflightHostedMode determines whether preflight should evaluate
// hosted startup rules: an explicit --hosted flag takes precedence; otherwise
// server.mode (settings.yaml or SCION_SERVER_MODE) selects hosted mode.
func resolvePreflightHostedMode(flagVal, flagChanged bool, cfg *config.GlobalConfig) bool {
	if flagChanged || flagVal {
		return flagVal
	}
	if cfg == nil {
		return false
	}
	return cfg.Mode == "hosted" || cfg.Mode == "production"
}

// readDBConduitOverride reads the stored hub.conduit experiment override from
// the read-only preflight DB snapshot, if present and well-formed.
func readDBConduitOverride(ctx context.Context, db preflight.ReadOnlyQueries) *bool {
	if db == nil {
		return nil
	}
	rows, err := db.HubSettings(ctx, []string{"experiments"})
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if row.Section != "experiments" {
			continue
		}
		parsed, malformed := opsettings.ParseExperimentsDoc(row.Value)
		if malformed {
			return nil
		}
		if val, ok := parsed.Overrides[conduitExperimentName]; ok {
			v := val
			return &v
		}
	}
	return nil
}

// serverStartupConfigCheck returns the preflight.Check that validates Hub
// startup configuration read-only. preloadedCfg is passed by full preflight
// (which already loaded cfg); nil in --settings-only mode.
func serverStartupConfigCheck(o preflightOptions, preloadedCfg *config.GlobalConfig) preflight.Check {
	return preflight.Check{
		Name:    serverStartupConfigCheckName,
		Timeout: serverStartupConfigCheckTimeout,
		Run: func(ctx context.Context, env preflight.Env) ([]preflight.Finding, error) {
			cfg := preloadedCfg
			if cfg == nil {
				var err error
				cfg, err = config.LoadGlobalConfig(env.ServerConfigPath)
				if err != nil {
					// In --settings-only mode, settings.transport_proxy already
					// reports config_not_loaded as a warning without failing;
					// log only the error type so no setting value leaks.
					slog.Warn("preflight: startup config check skipped because server config does not load", "error_type", fmt.Sprintf("%T", err))
					return nil, nil
				}
			}
			hosted := resolvePreflightHostedMode(o.hosted, o.hostedSet, cfg)
			conduitOverride := readDBConduitOverride(ctx, env.DB)
			return validateStartupConfigWithOptions(cfg, startupPreflightOptions{
				hosted:          hosted,
				conduitExplicit: conduitOverride,
				withholdValues:  o.executor,
				secretsScrubbed: o.executor,
			}), nil
		},
	}
}
