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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/net/http/httpguts"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerconvert"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hostlimits"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/logqueryhttp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/versionskew"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/mcpserver"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dbmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/dispatchmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/hubexport"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/hubmetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/hubtracing"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/reapermetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/ssemetrics"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	scionplugin "github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin/grpcbroker"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	cloudrunruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime/cloudrun"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secretmigration"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth/adcsource"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/asyncwrite"
	"github.com/GoogleCloudPlatform/scion/pkg/util/cloudrunenv"
	gcputil "github.com/GoogleCloudPlatform/scion/pkg/util/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/web"
	"github.com/knadh/koanf/v2"
	"github.com/spf13/cobra"
)

// isRootWorkingDir reports whether wd is the filesystem root. A daemon
// supervisor started without an explicit working directory (for example a
// systemd unit with no WorkingDirectory=) leaves its child process here,
// which is rarely a sane base for cwd-derived path resolution. On Windows
// os.Getwd always returns a volume-qualified path (C:\ or \\server\share\),
// never a bare separator, so this never matches there and the fallback
// below is a no-op on that platform.
func isRootWorkingDir(wd string) bool {
	return wd == string(filepath.Separator)
}

// chdirHomeIfAtFilesystemRoot changes the process's working directory to the
// user's home directory when (and only when) the current working directory
// is the filesystem root ("/"). It is called after logging, config loading,
// and the global-directory setup above it in runServerStart have already
// run, so it does not affect any of those -- only the cwd-dependent
// resolution later in runServerStart (from the FindProjectRoot check right
// below its call site onward) and in code called after it. This is
// therefore not a substitute for --global, which sets the project path
// before those earlier steps run; it only catches the narrower case of a
// daemon supervisor that left the process at "/" (for example a systemd
// unit with no WorkingDirectory=) for whatever runs afterward.
//
// It is a best-effort fallback, not a hard requirement: a failure to read
// $HOME or to chdir into it is logged, not fatal, so it can never turn a
// previously-working invocation into a startup failure.
func chdirHomeIfAtFilesystemRoot() {
	wd, err := os.Getwd()
	if err != nil || !isRootWorkingDir(wd) {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		log.Printf("Working directory was %s; could not determine home directory: %v", wd, err)
		return
	}
	if err := os.Chdir(home); err != nil {
		log.Printf("Working directory was %s; failed to change to home directory %s: %v", wd, home, err)
		return
	}
	log.Printf("Working directory was %s; changed to home directory %s", wd, home)
}

// pinProcessUTC is util.PinProcessUTC; a var so the cmd test binary can
// disable it (see TestMain in main_test.go). Running the real pin inside a
// test would race goroutines leaked by earlier tests (both read and write
// time.Local) and would silently switch every later test in the binary to
// UTC regardless of TZ, masking real timezone bugs. Placement of every call
// to this seam is enforced by the AST test in pin_process_utc_test.go, not
// by this comment.
var pinProcessUTC = util.PinProcessUTC

// Seams for tests that drive runServerStart up to a failed hub
// initialization. Production uses the real functions.
var (
	initServerLoggingFn = initServerLogging
	initHubServerFn     = initHubServer
	// initPluginManagerFn is the first step after the server secret env
	// scrub that can start a child process (plugins); a test observes the
	// process env there (TestRunServerStart_ScrubsSecretEnvBeforeFirstChild).
	initPluginManagerFn = initPluginManager
)

// absolutizeServerConfigPath resolves a relative --config once, against the
// directory `scion server start` was run from. It runs before the server
// changes directory (with --global, or when started from /) and before a
// background start hands the path to the daemon child, which runs in the
// global directory. Every later use then names the file the hub loaded: the
// settings save's legacy server.yaml check, settings reloads, the bootstrap
// reads, and the restart and status paths, which read the path back from
// the saved daemon args (serverConfigPathFromArgs). An empty path stays
// empty.
func absolutizeServerConfigPath() error {
	if serverConfigPath == "" {
		return nil
	}
	abs, err := filepath.Abs(serverConfigPath)
	if err != nil {
		return fmt.Errorf("resolving the --config path: %w", err)
	}
	serverConfigPath = abs
	return nil
}

func runServerStart(cmd *cobra.Command, args []string) error {
	// Pin the process to UTC before anything else runs (log timestamps, cron
	// parsing, ent's Default(time.Now), etc. all read time.Local).
	pinProcessUTC()

	// Resolve a relative --config before anything reads it and before the
	// server changes directory.
	if err := absolutizeServerConfigPath(); err != nil {
		return err
	}

	// 1. Initialize logging
	logCleanups, requestLogger, messageLogger, artifactLogger, err := initServerLoggingFn(cmd)
	if err != nil {
		return err
	}
	// The log cleanups (OTel, Cloud Logging flush) run once: deferred here,
	// or earlier on the graceful shutdown's early exit (awaitServerExit),
	// which ends the process without returning (ptone/scion#5054).
	flushLogs := onceCleanups(logCleanups)
	defer flushLogs()

	// 2. Load & reconcile config
	cfg, err := loadAndReconcileConfig(cmd)
	if err != nil {
		return err
	}
	if err := validateServerRole(serverRole); err != nil {
		return err
	}
	if serverRole == serverRoleRelay {
		// A separate conduit relay: no hub, Runtime Broker or web.
		if err := validateRelayRoleFlags(cmd.Flags()); err != nil {
			return err
		}
		applyServerLogLevelSetting(cfg.LogLevel)
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		return runRelayRole(ctx, cfg)
	}
	// Server secrets are now in memory; remove them from the process env
	// before anything below can start a child process. Two earlier
	// spawns remain: on macOS the container runtime probe during logging
	// setup, and the legacy settings migration's git ls-files during
	// config load (pkg/config gitTracked), which runs with these names
	// filtered out of its env.
	scrubServerSecretEnv()
	// The server keyring (server.keyring_file) is read once, here, in the
	// server process before any child starts, and validated before any
	// listener opens (ptone/scion#1530 §2). The relay role returned above
	// and never reads it.
	if err := loadServerKeyring(cfg); err != nil {
		return err
	}
	// Apply server.log_level (settings or SCION_SERVER_LOGLEVEL) at setting
	// precedence. The level filter and the cloud, request and message
	// handlers built by initServerLogging follow the shared level state, so
	// this takes effect for every later record.
	applyServerLogLevelSetting(cfg.LogLevel)
	logWorkstationRequestLogNotice(slog.Default(), hostedMode, requestLogger)
	if enableHub {
		warnRetiredServerSettings(slog.Default(), serverConfigPath)
		if err := resolveHubProjectStorage(cfg); err != nil {
			return err
		}
	}

	// 3. Resolve admin mode settings (file tier uses settings.yaml; DB tier
	// applies the maintenance section from the operational settings snapshot).
	adminMode := cfg.AdminMode
	maintenanceMessage := cfg.MaintenanceMessage

	// 4. Ensure global directory exists
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("failed to get global directory: %w", err)
	}
	if _, err := os.Stat(globalDir); os.IsNotExist(err) {
		log.Println("Initializing global scion directory...")
		initOpts := config.InitMachineOpts{SkipRuntimeCheck: hostedMode}
		if err := config.InitGlobal(harness.EmbedOnlyHarnesses(), initOpts); err != nil {
			return fmt.Errorf("failed to initialize global config: %w", err)
		}
	} else if !hostedMode {
		// In workstation mode, refresh the default template and harness-configs
		// from the binary's embeds. Hosted mode bootstraps directly into the Hub
		// via BootstrapBundledResources, bypassing local ~/.scion materialization.
		if err := config.UpdateDefaultTemplates(true, harness.EmbedOnlyHarnesses()); err != nil {
			log.Printf("Warning: failed to refresh default templates: %v", err)
		}
	} else {
		// In hosted mode, materialize any missing harness configs from the
		// binary's embedded catalog. This ensures newly added harness configs
		// from binary updates are available on disk without a full InitGlobal.
		// Force=false refreshes config.yaml, provisioner-owned files, and
		// unmodified bundled files tracked by .scion-seed-manifest.json while
		// preserving local edits and operator files.
		if err := config.MaterializeBundledHarnessConfigs(globalDir, config.MaterializeOptions{Force: false}); err != nil {
			log.Printf("Warning: failed to materialize missing harness configs: %v", err)
		}
	}

	// When --global is set, change to the home directory so the server
	// operates from the global project context regardless of where it was launched.
	if globalMode {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("failed to get home directory: %w", err)
		}
		if err := os.Chdir(home); err != nil {
			return fmt.Errorf("failed to change to home directory: %w", err)
		}
		log.Printf("Global mode: changed working directory to %s", home)
	} else {
		chdirHomeIfAtFilesystemRoot()
	}

	// Warn if running from within a project directory instead of the global (~/.scion) context.
	if projectDir, ok := config.FindProjectRoot(); ok {
		if projectDir != globalDir {
			parentDir := filepath.Dir(projectDir)
			fmt.Fprint(os.Stderr, util.ColorFor(os.Stderr, fmt.Sprintf("\n%s%s WARNING: Server is running from a project directory context (%s)%s\n",
				util.Bold, util.Yellow, parentDir, util.Reset)))
			fmt.Fprint(os.Stderr, util.ColorFor(os.Stderr, fmt.Sprintf("%s%s          Startup settings come from ~/.scion, but templates and some settings read while the server runs may still come from this project.%s\n",
				util.Bold, util.Yellow, util.Reset)))
			fmt.Fprint(os.Stderr, util.ColorFor(os.Stderr, fmt.Sprintf("%s%s          For machine-wide operation, run the server from outside any project directory.%s\n\n",
				util.Bold, util.Yellow, util.Reset)))
		}
	}

	// 4b. Workstation mode: a co-located broker (hub or web enabled) starts
	// even when image_registry is not yet configured so the onboarding wizard
	// can save it via PUT /api/v1/system/registry and live-update the running
	// broker via the co-located settings overlay without requiring a restart.
	// A broker-only workstation server has no wizard to set the registry
	// later, so it fails fast here; hosted mode keeps failing fast at broker
	// start (step 13).
	//
	// The env and file check reads the global settings only, never a project
	// found from the working directory (ptone/scion#5362).
	requireServerImageRegistry := func() error { return requireImageRegistryForBrokerAt(globalDir) }
	if !hostedMode {
		if err := workstationBrokerRegistryCheck(cfg.RuntimeBroker.Enabled, enableHub || enableWeb, requireServerImageRegistry); err != nil {
			return err
		}
	}

	// 5. Check if at least one server is enabled
	if !enableHub && !cfg.RuntimeBroker.Enabled && !enableWeb && !cfg.MCP.Enabled {
		return fmt.Errorf("no server components enabled; use --enable-hub, --enable-runtime-broker, --enable-web, or --enable-mcp")
	}
	standaloneMCPCfg, err := resolveStandaloneMCPStartup(cfg, enableHub)
	if err != nil {
		return err
	}

	validateHostedBasic(cfg)
	if err := validateHostedHAPreflight(cfg); err != nil {
		return err
	}
	if err := validateServerPreflight(cfg); err != nil {
		return err
	}
	if err := validateBrokerStateDir(cfg); err != nil {
		return err
	}
	if _, err := cfg.RuntimeBroker.InitFirewall.Normalize(); err != nil {
		return fmt.Errorf("invalid server.broker.init_firewall: %w", err)
	}
	if _, err := config.ResolveConduitDeliverRuntimes(cfg.RuntimeBroker.ConduitDeliverRuntimes); err != nil {
		return fmt.Errorf("invalid server.broker.conduit_deliver_runtimes: %w", err)
	}
	if _, err := cfg.Hub.InitFirewall.Normalize(); err != nil {
		return fmt.Errorf("invalid server.hub.init_firewall: %w", err)
	}

	// 5b. The convert host lock (convert-apply design section 4.7): a
	// process that hosts the Runtime Broker refuses to start while a
	// 'runtime-broker convert' operation holds the lock or left a step
	// "started". The take is a refusing try-lock, never a wait. It holds
	// the lock from here until its broker listener is bound (step 13),
	// then releases it, so a convert that starts later finds the running
	// server. On a failed start the deferred release frees it.
	var convertLock *brokerconvert.HostLock
	if cfg.RuntimeBroker.Enabled {
		if convertLock, err = acquireConvertStartLock(globalDir); err != nil {
			return err
		}
		defer convertLock.Release()
	}

	// 6. Check ports
	if err := checkServerPorts(cfg); err != nil {
		return err
	}
	// A standalone Hub API (web disabled) refuses dev auth on a
	// non-loopback host; the web path does the same in webStartupPreflight.
	if err := hubAPIStartupPreflight(cfg, enableHub, enableWeb); err != nil {
		return err
	}
	// The web server's listener checks (dev auth bind, then the web base
	// URL; ptone/scion#5364) run here, before the store, dev auth and the
	// hub are initialised. The base URL is resolved once, here.
	var webBase resolvedWebBaseURL
	if enableWeb {
		webBase, err = webStartupPreflight(cfg, currentServerEndpointMode(), globalSettingsFileLabel())
		if err != nil {
			return err
		}
	}

	// Log server mode
	if hostedMode {
		log.Println("Server mode: hosted")
	} else {
		log.Printf("Server mode: workstation (binding to %s)", cfg.Hub.Host)
	}
	if enableDebug {
		slog.Debug("Debug logging enabled")
		logOAuthDebug(cfg)
	}

	// 7. Setup graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One graceful shutdown for the whole process (ptone/scion#5054):
	// components register pre-cancel steps on it (shutdownSeq.addStep)
	// instead of subscribing to signals themselves. The signal handler
	// lives until this function returns (signalsCtx), so a second signal
	// can force the shutdown during the teardown. The returned done
	// channel is for tests only: do not wait on it here (architect ruling
	// R11b).
	shutdownSeq := newServerShutdownSequence(cancel, shutdownClock)
	signalsCtx, stopSignals := context.WithCancel(context.Background())
	defer stopSignals()
	_ = installServerShutdownSignals(signalsCtx, signal.Notify, shutdownSeq)
	// The whole-process shutdown budget (shutdown_grace when set, else
	// none: each phase keeps its own bound) and its phase deadlines; see
	// cmd/server_shutdown.go for the order.
	shutdownPlan := serverShutdownPlan{q: shutdownSeq, budget: serverShutdownBudgetFor(cfg)}
	shutdownSeq.addStep(shutdownPhaseMark, func() {
		log.Printf("Shutdown lame-duck window: %s", shutdownPlan.budget.effectiveLameDuck())
	})
	// With the budget set, the process exits within the grace whatever
	// close is still running.
	shutdownPlan.armExitWatchdog(signalsCtx.Done())
	// The hub front waits for the co-located broker, embedded MCP listener,
	// and bounded lame-duck window before closing its listener and tearing
	// down the Hub (hub.ShutdownHooks.BeforeHTTPDrain).
	brokerStop := newColocatedBrokerStop()
	mcpStop := newEmbeddedMCPStop()
	brokerBeforeDrain := brokerStop.beforeHTTPDrain(shutdownClock, brokerStopWaitFallback, shutdownPlan.brokerContext)
	frontShutdownHooks := hub.ShutdownHooks{
		Context:          shutdownPlan.teardownContext,
		HTTPDrainContext: shutdownPlan.httpDrainContext,
		BeforeHTTPDrain:  composeBeforeHTTPDrain(brokerBeforeDrain, mcpStop, shutdownPlan.httpDrainContext, shutdownPlan.waitLameDuck),
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Server boot hook: warn about legacy environment variables scion no
	// longer reads, before project discovery and storage init. This is the
	// server-boot half of the legacy-migration hook points;
	// the CLI equivalent is Execute()/rootCmd.PersistentPreRunE in
	// cmd/root.go (skipped for the "start" command under "server" or
	// "runtime-broker" — this hook reports instead), and the broker
	// equivalent is pkg/runtimebroker/server.go:(*Server).Start. This hook
	// and the broker's share config's process-wide sync.Once
	// (WarnRemovedLegacyEnvOnce), so a combined `--enable-hub
	// --enable-runtime-broker` process reports once, not twice; the CLI
	// hook is skipped for this command and plays no part in that dedup.
	// Unconditional (not gated on enableHub): a
	// `--enable-web`-only process still boots via this same command and
	// must still report, since the CLI hook is skipped for the whole
	// `server start` invocation regardless of which components it enables.
	// On-disk layout migration is expected to run at this same hook point.
	config.WarnRemovedLegacyEnvOnce(os.Getenv, config.NewSlogReporter())
	// Legacy settings and marker key migration (as projects load) reports
	// through slog here too. This is already the default, but set it
	// explicitly so all three boot hooks (CLI, hub, broker) are visible at
	// their call sites.
	config.SetProjectMigrationReporter(config.NewSlogReporter())
	// Migrate the global ~/.scion layout before project discovery and
	// storage init scan it (step 8 below and beyond).
	config.MigrateLegacyGlobalLayoutOnce(globalDir, config.NewSlogReporter())

	// 8. Initialize store
	if err := validateTestModeRequiresHub(enableHub); err != nil {
		return err
	}
	if err := validateTestModeHubIDPinned(cfg); err != nil {
		return err
	}
	var s store.Store
	var entClient *ent.Client
	if enableHub {
		// Before the database is opened: the boot-failure guard must know
		// that this update target may have migrated the schema.
		installRoot := maintenanceInstallRoot()
		markUpdateStateBooting(installRoot)
		// Before the plugin manager loads plugins: after a boot-failure
		// guard rollback, the plugins of the restored release.
		reconcilePluginsAfterRollback(installRoot)
		// The previous builds a successful update kept until its restart.
		removeAppliedPluginStaging()
		s, entClient, err = initStore(ctx, cfg)
		if err != nil {
			// A stop during the migrations is a clean exit, not a failed
			// start (startupShutdownErr); likewise for the other
			// context-taking startup steps below.
			return shutdownSeq.startupErr(ctx, err)
		}
		if closer, ok := s.(io.Closer); ok {
			defer func() { _ = closer.Close() }()
		}
	}

	// Load the global settings early so both Hub and Broker can use the
	// legacy hub.endpoint fallback.
	brokerSettings, brokerDefaultProfile := loadServerSettings()
	if brokerSettings.Hub == nil {
		brokerSettings.Hub = &config.HubClientConfig{}
	}

	// 9. Initialize dev auth. On a hosted server dev auth is allowed only
	// on a test hub whose test mode startup gate passes, decided here,
	// before the dev token exists.
	if err := validateHostedDevAuthTestHub(cfg, hostedMode, cfg.Auth.Enabled, s != nil, testInfraMarkerReader(ctx, entClient)); err != nil {
		return err
	}
	var devAuthToken string
	if cfg.Auth.Enabled {
		devAuthToken, err = initDevAuth(cfg, globalDir)
		if err != nil {
			return err
		}
	}

	// 10. Resolve hub endpoint: the operator endpoint (environment, flags,
	// settings.yaml and fallbacks), then the endpoint in effect, which a
	// server.hub.public_url saved in the settings database can replace
	// unless an operator setting pins it (ptone/scion#3905). Resolved before
	// the hub is constructed so every derivation sees the same value.
	operatorEndpoint, operatorEndpointSrc := resolveServerHubEndpoint(cfg, brokerSettings)
	hubEndpoints, err := resolveHubEndpoints(ctx, s, operatorHubEndpoint{URL: operatorEndpoint, Source: operatorEndpointSrc})
	if err != nil {
		return shutdownSeq.startupErr(ctx, err)
	}
	hubEndpoint, hubEndpointSrc := effectiveHubEndpoint(hubEndpoints, operatorEndpointSrc)

	// Parse admin emails
	adminEmailList := parseAdminEmails(cfg)

	// Initialize secret backend before plugin manager so that boot-time
	// inline-secret migration can write to the backend before
	// ResolvePluginConfig strips inline secrets.
	var secretBackend secret.SecretBackend
	if enableHub && s != nil {
		// The one shared encryption object (ptone/scion#1530 §5), built
		// before the backend and plugin boot path: the local backend and
		// the hub hold the same pointer.
		if err := buildServerValueCipher(); err != nil {
			return err
		}
		hubID := cfg.Hub.ResolveHubID()
		var sbErr error
		secretBackend, sbErr = secret.NewBackend(ctx, cfg.Secrets.Backend, s, secret.GCPBackendConfig{
			ProjectID:            cfg.Secrets.GCPProjectID,
			CredentialsJSON:      cfg.Secrets.GCPCredentials,
			ReplicationLocations: cfg.Secrets.GCPReplicationLocations,
		}, hubID, serverValueCipher)
		if sbErr != nil {
			log.Printf("Warning: failed to initialize secret backend: %v", sbErr)
		}
		if gcpBackend, ok := secretBackend.(*secret.GCPBackend); ok {
			gcpBackend.SetHubName(cfg.Hub.ResolveHubName())
		}
		if sbErr == nil && entClient != nil {
			runWithAdvisoryLock(ctx, s, store.LockPluginSecretsMigration, "retire variable secret leftovers", func() {
				if err := entc.MigrateRetireVariableSecretTypeLeftovers(ctx, entClient, secretBackend); err != nil {
					log.Printf("Warning: failed to clean up retired variable secrets: %v", err)
				}
			})
		}
	}

	// 10b. Initialize plugin manager
	pluginMgr := initPluginManagerFn(ctx, secretBackend, s)
	defer pluginMgr.Shutdown()
	// From the shutdown signal on, plugin process exits are expected: the
	// service manager's SIGTERM can reach the plugins before Shutdown
	// above runs (ptone/scion#4869).
	stopPluginShutdownMark := context.AfterFunc(ctx, pluginMgr.BeginShutdown)
	defer stopPluginShutdownMark()
	// The graceful shutdown's mark comes before cancel (after the conduit
	// drain), so plugin exits are expected from the mark on
	// (ptone/scion#5054); the AfterFunc above covers the other returns.
	shutdownSeq.addStep(shutdownPhaseMark, pluginMgr.BeginShutdown)

	// 11. Start Hub
	var hubSrv *hub.Server
	var hubDBRec dbmetrics.Recorder
	var desktopAdapter *desktops.LocalBrokerAdapter
	if enableHub {
		desktopAdapter = desktops.NewLocalBrokerAdapter()

		var hubInitErr error
		hubSrv, hubInitErr = initHubServerFn(withDesktopBrokerAdapter(ctx, desktopAdapter), cfg, s, entClient, hubEndpoints, devAuthToken, adminEmailList, adminMode, maintenanceMessage, requestLogger, messageLogger, artifactLogger, globalDir, pluginMgr, secretBackend)
		if hubInitErr != nil {
			if shutdownSeq.startupErr(ctx, hubInitErr) == nil {
				return nil
			}
			// Return rather than log.Fatalf so the deferred cleanups (store
			// close, plugin shutdown, log flush including Cloud Logging) run.
			// Startup stays fail-closed: nothing is serving yet. The exit
			// status is still 1 (exitCodeFor).
			log.Printf("Hub server failed to start: %v", hubInitErr)
			return fmt.Errorf("hub server failed to start: %w", hubInitErr)
		}

		// Flush telemetry providers before the store closes on exit.
		exit := &hubExitSequence{}
		defer exit.run()

		// Close the decision-log audit writer on EVERY return from here on
		// (architect ruling R5), including the startup-failure returns in
		// steps 11-13 that can happen after the Hub API (step 11) or the
		// web server (step 12) is already serving. Bounded by the writer's
		// own drain timeout; idempotent with the step-16 close in
		// awaitServerExit and with Server.Shutdown's close. Defers run LIFO:
		// this runs before exit.run (registered just above, so telemetry
		// flushes after the writer's final counts) and before the log
		// cleanups deferred at step 1.
		defer func() {
			closeCtx, cancelClose := context.WithTimeout(context.Background(), asyncwrite.DefaultDrainTimeout)
			defer cancelClose()
			_ = hubSrv.CloseAuditWriter(closeCtx)
		}()

		// /healthz cloud_logging: present only when initServerLogging
		// configured a Cloud Logging handler (P2).
		wireCloudLoggingHealth(hubSrv, serverCloudWriter())

		// The co-located broker registers (startRuntimeBroker, step 13)
		// only after the Hub API is serving. Mark it as expected now, under
		// the same condition startRuntimeBroker registers it, so gates that
		// depend on the embedded broker ID (hub-default GCP passthrough)
		// wait for registration instead of misclassifying the broker.
		if colocatedBrokerRegisters(cfg, s) {
			hubSrv.ExpectEmbeddedBroker()
		}

		// The agent dispatcher is configured in step 14, after the HTTP
		// listener binds and any co-located broker registers. Mark it as
		// initializing now so /readyz stays 503 and message dispatch routes
		// wait (bounded) until SetDispatcher completes.
		hub.ExpectDispatcher(hubSrv)

		// The artifact and web chat stores initialize in step 14, after the
		// HTTP listener starts. Mark them as initializing now whenever the
		// store exposes a raw SQL handle so /readyz stays 503 until
		// SetArtifactStore and SetWebChatStore complete (ptone/scion#5712).
		if rawSQLDB(s) != nil {
			hubSrv.ExpectArtifactStore()
			hub.ExpectWebChatStore(hubSrv)
		}

		// Metrics and traces share one resolved identity. initHubServerFn
		// has applied the operational settings, so the hub name is the
		// applied one (ptone/scion#4903).
		telemetryID := newHubTelemetryIdentity(hubSrv)

		// Decide the hub's own exporters once, from the observability
		// switches and the export project (ptone/scion#4914). Each
		// exporter logs one line saying whether it runs and why.
		obs := hubObservabilityExport(cfg, hubSrv)

		// Wire hub OTel tracing export to Cloud Trace.
		if obs.Tracing.Enabled {
			tp, tpErr := hubtracing.NewTracerProvider(ctx, obs.Tracing.Project.ID, telemetryID.tracingOptions()...)
			if tpErr != nil {
				obs.Tracing = obs.Tracing.Failed(tpErr)
			} else {
				exit.addFlush(tp.Shutdown)
			}
		}
		log.Print(obs.Tracing.LogLine())

		// Wire hub OTel metrics export to Cloud Monitoring and/or operator OTLP.
		otlpEndpointConfigured := hubmetrics.HasOTLPEndpointEnv()
		if otlpEndpointConfigured {
			obs.OTLPMetrics = &hubexport.OTLPMetricsStatus{
				Configured: true,
				Endpoint:   strings.TrimSpace(os.Getenv("SCION_OTEL_ENDPOINT")),
			}
		}
		if obs.Metrics.Enabled || otlpEndpointConfigured {
			gcpMetricsProjectID := ""
			if obs.Metrics.Enabled {
				gcpMetricsProjectID = obs.Metrics.Project.ID
			}
			mp, mpErr := hubmetrics.NewMeterProvider(ctx, gcpMetricsProjectID, telemetryID.metricsOptions()...)
			if mpErr != nil {
				var partialErr *hubmetrics.PartialError
				if errors.As(mpErr, &partialErr) && mp != nil {
					if partialErr.GCPErr != nil && obs.Metrics.Enabled {
						obs.Metrics = obs.Metrics.Failed(partialErr.GCPErr)
					}
					if obs.OTLPMetrics != nil {
						if partialErr.OTLPErr != nil {
							obs.OTLPMetrics.Enabled = false
							obs.OTLPMetrics.Reason = fmt.Sprintf("exporter could not be created: %v", partialErr.OTLPErr)
						} else {
							obs.OTLPMetrics.Enabled = true
							obs.OTLPMetrics.Reason = "SCION_OTEL_ENDPOINT configured"
						}
					}
				} else {
					if obs.Metrics.Enabled {
						obs.Metrics = obs.Metrics.Failed(mpErr)
					}
					if obs.OTLPMetrics != nil {
						obs.OTLPMetrics.Enabled = false
						obs.OTLPMetrics.Reason = fmt.Sprintf("exporter could not be created: %v", mpErr)
					}
					log.Printf("WARNING: hub metrics/OTLP configured but no exporter started; Hub usage OTel re-emission and container suppression are inactive")
					mp = nil
				}
			} else if obs.OTLPMetrics != nil {
				obs.OTLPMetrics.Enabled = true
				obs.OTLPMetrics.Reason = "SCION_OTEL_ENDPOINT configured"
			}
			if mp != nil {
				exit.addFlush(mp.Shutdown)
				lifecycleMeterProvider = mp

				hubDBRec = wireHubCoreMetrics(hubSrv, mp)
				attachTxDiagRecorder(entClient, hubDBRec)

				if hubSrv.GetBrokerAuthService() != nil {
					otelMetrics, otelAuthErr := hub.NewOTelMetricsRecorder(mp)
					if otelAuthErr != nil {
						log.Printf("WARNING: hub auth metrics OTel export disabled: %v", otelAuthErr)
					} else {
						hubSrv.SetMetrics(otelMetrics)
					}
				}

				otelGCP, otelGCPErr := hub.NewOTelGCPTokenMetrics(mp)
				if otelGCPErr != nil {
					log.Printf("WARNING: hub GCP token metrics OTel export disabled: %v", otelGCPErr)
				} else {
					hubSrv.SetGCPTokenMetrics(otelGCP)
				}

				otelExtBearer, otelExtBearerErr := hub.NewOTelExternalBearerMetrics(mp, hubSrv.ExternalBearerSnapshotMetrics())
				if otelExtBearerErr != nil {
					log.Printf("WARNING: hub external-bearer metrics OTel export disabled: %v", otelExtBearerErr)
				} else {
					hubSrv.SetExternalBearerMetrics(otelExtBearer)
					hubSrv.SetGoogleValidatorCacheMetrics(otelExtBearer)
					hubSrv.SetGEExchangeMetrics(otelExtBearer)
				}
			}
		}
		log.Print(obs.Metrics.LogLine())
		if obs.OTLPMetrics != nil {
			log.Print(obs.OTLPMetrics.LogLine())
		}
		hubSrv.SetObservabilityExportStatus(obs)
		wireLifecycleEventsSink(hubSrv, cfg, devAuthToken != "")

		if err := startHubCommandBusAndConduit(ctx, shutdownSeq, cfg, hubSrv, hubEndpoints.For(hub.HubEndpointForConduitCheck), frontShutdownHooks, &wg, errCh); err != nil {
			return shutdownSeq.startupErr(ctx, err)
		}

		if !enableWeb {
			// Hub runs its own HTTP server (standalone mode).
			eventPub, err := newEventPublisher(ctx, cfg, hubDBRec)
			if err != nil {
				return shutdownSeq.startupErr(ctx, err)
			}
			hubSrv.SetEventPublisher(eventPub)
			startSettingsPropagation(ctx, hubSrv, eventPub)

			log.Printf("Starting Hub API server on %s:%d", cfg.Hub.Host, cfg.Hub.Port)
			// An update target counts as healthy (update-state verified)
			// only once its listener is bound.
			hubSrv.SetOnListening(hubSrv.MarkUpdateStateVerified)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := hubSrv.Start(ctx); err != nil {
					errCh <- fmt.Errorf("hub server error: %w", err)
				}
			}()
		} else {
			// Combined mode: Hub API is mounted on the Web server.
			// Background services (scheduler, notification dispatcher) are
			// started after initWebServer sets the ChannelEventPublisher.
			// The web server runs the hub's background teardown after
			// its own HTTP drain (WebServer.Shutdown, mounted by
			// MountHubAPI); the audit writer closes after every server
			// has drained (awaitServerExit).
			log.Printf("Hub API will be mounted on Web server (port %d)", webPort)
		}

		// 11b. Start embedded MCP server listener if configured (server.mcp.enabled / --enable-mcp).
		if ops := hubSrv.GetOperationalSettings(); ops != nil {
			applyStartupMCPLayer1(cfg, ops.Snapshot(), cmd.Flags().Changed("enable-mcp"))
		}
		if cfg.MCP.Enabled {
			if err := startEmbeddedMCPServer(ctx, shutdownSeq, shutdownPlan.httpDrainContext, mcpStop, cfg, hubSrv, &wg, errCh); err != nil {
				return shutdownSeq.startupErr(ctx, err)
			}
		}
	} else if cfg.MCP.Enabled {
		// 11c. Start standalone MCP server listener against server.mcp.hub_endpoint.
		if err := startStandaloneMCPServer(ctx, shutdownSeq, shutdownPlan.httpDrainContext, cfg, standaloneMCPCfg, &wg, errCh); err != nil {
			return shutdownSeq.startupErr(ctx, err)
		}
	}

	// 12. Start Web
	var webSrv *hub.WebServer
	if enableWeb {
		webSrv, err = initWebServer(ctx, cfg, hubSrv, devAuthToken, webBase, adminMode, maintenanceMessage, requestLogger, hubDBRec, globalDir)
		if err != nil {
			return shutdownSeq.startupErr(ctx, err)
		}
		shutdownSeq.addStep(shutdownPhaseMark, webSrv.BeginShutdown)
		webSrv.SetShutdownHooks(frontShutdownHooks)

		// In combined mode, start Hub background services now that the
		// ChannelEventPublisher has been wired by initWebServer.
		if enableHub && hubSrv != nil {
			hubSrv.StartBackgroundServices(ctx)
		}

		if !web.AssetsEmbedded && webAssetsDir == "" {
			slog.Warn("This binary was built without web assets. The web UI will not be available. Run 'make all' (or 'make web && make build') to rebuild with web assets included, or use --web-assets-dir.")
		} else if web.AssetsEmbedded && webAssetsDir == "" {
			sub, err := fs.Sub(web.ClientAssets, "dist/client")
			if err != nil {
				slog.Error("Failed to create sub-filesystem from embedded assets. The web UI will not be available. Run 'make web && make build' to rebuild with web assets included, or use --web-assets-dir.", "error", err)
			} else if _, err := fs.Stat(sub, "assets/main.js"); err != nil {
				slog.Warn("Embedded web assets are incomplete (main.js missing). The web UI will not be available. Run 'make all' (or 'make web && make build') to rebuild with web assets included, or use --web-assets-dir.")
			}
		}
		log.Printf("Starting Web Frontend on %s:%d", cfg.Hub.Host, webPort)
		if enableHub && hubSrv != nil {
			// Combined mode: the web listener serves the hub API, so the
			// update target is verified once it is bound.
			webSrv.SetOnListening(hubSrv.MarkUpdateStateVerified)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := webSrv.Start(ctx); err != nil {
				errCh <- fmt.Errorf("web server error: %w", err)
			}
		}()
	}

	// 13. Start Broker
	// On a Cloud Run service host, warn once that async launches need CPU
	// allocated outside requests (ptone/scion#4763). No-op elsewhere.
	cloudrunruntime.WarnCPUAllocationIfNeeded(slog.Default(), os.Getenv, cfg.RuntimeBroker.Enabled)
	if cfg.RuntimeBroker.Enabled {
		if hostedMode || (!enableHub && !enableWeb) {
			if err := requireServerImageRegistry(); err != nil {
				return err
			}
		}
		// The broker's goroutines join brokerWG, so the hub front can
		// wait for them (brokerStop) before closing its listener; the
		// server WaitGroup waits for brokerWG.
		var brokerWG sync.WaitGroup
		brokerStop.markStarted()
		brokerErr := startRuntimeBroker(ctx, cmd, cfg, hubSrv, webSrv, desktopAdapter, s, hubEndpoint, hubEndpointSrc, devAuthToken, brokerSettings, brokerDefaultProfile, globalDir, requestLogger, messageLogger, &brokerWG, errCh, shutdownPlan.brokerContext)
		wg.Add(1)
		go func() {
			defer wg.Done()
			brokerWG.Wait()
			brokerStop.markStopped()
		}()
		if brokerErr != nil {
			return shutdownSeq.startupErr(ctx, brokerErr)
		}
	}
	// The convert host lock taken at step 5b is released once every broker
	// listener this process started is bound (its own Listening signal);
	// without a broker there is nothing to wait for.
	if convertLock != nil {
		go releaseConvertLockWhenListening(ctx, convertLock, brokerListeners.snapshot())
	}
	// Phase 2 item 5: one, centralized call site for the shared_dir_storage
	// startup summary, gated by sharedDirStorageStartupLogWanted so a
	// hub-only process, a broker-only
	// process, and a combined hub+broker process all log it exactly once
	// (logSharedDirStorageStartupOnce's own sync.Once is what makes it
	// "exactly once", not this condition).
	if sharedDirStorageStartupLogWanted(cfg.RuntimeBroker.Enabled, enableHub) {
		logSharedDirStorageStartupOnce()
	}

	// 13b. Re-check image status for all active harness configs now that
	// the local image checker has been registered by startRuntimeBroker.
	if enableHub && hubSrv != nil {
		go hubSrv.RecheckAllImageStatuses(ctx)
	}

	// 14. Set up dispatcher, message broker, and notification dispatcher.
	// This must happen after the ChannelEventPublisher is set (step 11/12)
	// so that StartMessageBroker and StartNotificationDispatcher can
	// create their proxies with the real event publisher.
	if enableHub && hubSrv != nil {
		dispatcher := hubSrv.CreateAuthenticatedDispatcher()
		hubSrv.SetDispatcher(dispatcher)
		log.Printf("Agent dispatcher configured (HTTP-based)")

		warnShadowedBrokerEnv(ctx, dispatcher)

		// Initialize web chat store and attachment store. These only need a
		// DB handle, not the message broker, so they live outside the broker
		// gate to work on single-node instances without broker plugins.
		var webStore hub.WebChatStore
		if rawDB := rawSQLDB(s); rawDB != nil {
			// Artifact store: creates the artifact_* tables (outside
			// the Ent migration graph, design D3) on every start,
			// whether or not artifacts are enabled.
			as := artifacts.NewStore(rawDB, cfg.Database.Driver)
			if err := as.Init(ctx); err != nil {
				hubSrv.ArtifactStoreInitFailed()
				log.Printf("Warning: failed to initialize artifact store: %v", err)
			} else {
				hubSrv.SetArtifactStore(as)
				log.Printf("Artifact store initialized")
			}

			searchOpts, closeSearch := webChatSearchOptions(cfg)
			ws := hub.NewWebChatStore(rawDB, cfg.Database.Driver, searchOpts...)
			if err := ws.Init(); err != nil {
				closeSearch()
				hub.WebChatStoreInitFailed(hubSrv)
				log.Printf("Warning: failed to initialize webchat store: %v", err)
			} else {
				defer closeSearch()
				webStore = ws
				hubSrv.SetWebChatStore(webStore)
				log.Printf("Web chat store initialized")
				startChatSearchTrigramIndexBuilder(ctx, cfg, rawDB)

				// Chat message retention purges the web chat tables
				// and messages in one transaction on this same DB, so
				// it is wired only once the webchat tables exist.
				if crp, ok := s.(interface {
					ChatRetention() store.ChatRetentionStore
				}); ok {
					hubSrv.SetChatRetentionStore(crp.ChatRetention())
					// Preview and manual runs a restart interrupted
					// would otherwise stay "running" forever.
					hubSrv.ReconcileInterruptedChatRetentionRuns(context.Background())
				}
				if drp, ok := s.(interface {
					DecisionRetention() store.DecisionRetentionStore
				}); ok {
					hubSrv.SetDecisionRetentionStore(drp.DecisionRetention())
					// Sweep, preview and manual runs a crash/restart interrupted
					// would otherwise stay "running" forever if the job is
					// subsequently disabled or idle.
					hubSrv.ReconcileInterruptedDecisionRetentionRuns(context.Background())
				}

				// W7: Initialize local-disk attachment store.
				globalDir, err := config.GetGlobalDir()
				if err != nil {
					log.Printf("Warning: could not determine global dir, attachments disabled: %v", err)
				} else {
					attachDir := filepath.Join(globalDir, "attachments")
					attachStore, err := hub.NewLocalDiskAttachmentStoreWithLimit(attachDir, func() int64 {
						return hubSrv.ResolvedUploads().EffectiveMaxAttachmentSize()
					})
					if err != nil {
						log.Printf("Warning: failed to initialize attachment store: %v", err)
					} else {
						hubSrv.SetAttachmentStore(attachStore)
						log.Printf("Attachment store initialized: dir=%s", attachDir)
					}
				}
			}
		}

		// Initialize message broker from versioned settings.
		// Uses FanOutBroker to support multiple simultaneous broker plugins.
		if vs, err := loadServerVersionedSettings(); err == nil && vs.Server != nil {
			// Auto-enable message broker when broker plugins are configured
			// but message_broker.enabled was not explicitly set (#472).
			if vs.Server.Plugins != nil && len(vs.Server.Plugins.Broker) > 0 {
				if vs.Server.MessageBroker == nil {
					vs.Server.MessageBroker = &config.V1MessageBrokerConfig{}
				}
				if !vs.Server.MessageBroker.Enabled {
					vs.Server.MessageBroker.Enabled = true
					log.Printf("Auto-enabled message broker for configured broker plugin(s)")
				}
			}

			// Reconcile: ensure every configured broker plugin is listed in
			// message_broker.types (in-memory AND on disk). Covers both empty
			// and partially-populated type lists.
			if vs.Server.Plugins != nil && vs.Server.MessageBroker != nil && len(vs.Server.Plugins.Broker) > 0 {
				typesSet := make(map[string]bool, len(vs.Server.MessageBroker.Types))
				for _, t := range vs.Server.MessageBroker.Types {
					typesSet[t] = true
				}
				for name, entry := range vs.Server.Plugins.Broker {
					if entry.Disabled {
						continue
					}
					if !typesSet[name] {
						vs.Server.MessageBroker.Types = append(vs.Server.MessageBroker.Types, name)
						if err := config.AddPluginToMessageBrokerTypes(name); err != nil {
							log.Printf("Warning: failed to persist %s to message_broker.types: %v", name, err)
						} else {
							log.Printf("NOTICE: auto-added %q to message_broker.types (was configured but missing)", name)
						}
					}
				}
			}

			// Warn on plugin-not-in-types
			if vs.Server.Plugins != nil && vs.Server.MessageBroker != nil &&
				vs.Server.MessageBroker.Enabled && len(vs.Server.MessageBroker.Types) > 0 {
				typesSet := make(map[string]bool, len(vs.Server.MessageBroker.Types))
				for _, t := range vs.Server.MessageBroker.Types {
					typesSet[t] = true
				}
				for name, entry := range vs.Server.Plugins.Broker {
					if entry.Disabled {
						continue
					}
					if !typesSet[name] {
						log.Printf("WARNING: Broker plugin %q is loaded but not listed in message_broker.types — it will NOT participate in message routing", name)
					}
				}
			}

			if vs.Server.MessageBroker != nil && vs.Server.MessageBroker.Enabled {
				var namedBuses []eventbus.NamedEventBus

				// InProcessEventBus is always present for local pub/sub routing.
				inproc := eventbus.NewInProcessEventBus(logging.Subsystem("hub.eventbus.inprocess"))
				namedBuses = append(namedBuses, eventbus.NamedEventBus{Name: "inprocess", Bus: inproc})

				// Resolve the list of plugin broker types.
				brokerTypes := vs.Server.MessageBroker.Types
				if len(brokerTypes) == 0 && vs.Server.MessageBroker.Type != "" && vs.Server.MessageBroker.Type != "inprocess" {
					brokerTypes = []string{vs.Server.MessageBroker.Type}
				}

				for _, bt := range brokerTypes {
					if !pluginMgr.HasPlugin(scionplugin.PluginTypeBroker, bt) {
						log.Printf("Warning: broker plugin %q not loaded, skipping", bt)
						continue
					}
					b, pluginErr := pluginMgr.GetBroker(bt)
					if pluginErr != nil {
						log.Printf("Warning: failed to get broker plugin %q: %v", bt, pluginErr)
						continue
					}

					// Inject hub credentials into hub-managed, non-HA broker plugins.
					// Self-managed plugins handle their own credential lifecycle;
					// HA integrations pull credentials from env/Secret Manager.
					if !pluginMgr.IsSelfManaged(scionplugin.PluginTypeBroker, bt) &&
						pluginMgr.GetDeploymentMode(scionplugin.PluginTypeBroker, bt) != scionplugin.DeploymentModeHA &&
						hubSrv != nil && s != nil {
						if hubSrv.GetBrokerAuthService() != nil {
							brokerID, secretKey, secretErr := provisionInProcessPluginBrokerSecret(ctx, s, hubSrv, bt)
							if secretErr != nil {
								log.Printf("Warning: failed to provision secret for broker plugin %q: %v", bt, secretErr)
							} else {
								pluginHubURL, pluginPublicURL := hubSrv.PluginHubURLs()
								if pluginHubURL == "" {
									log.Printf("Warning: resolved empty hub_url for broker plugin %q; Hub API calls from the plugin will fail until a Hub URL is configured", bt)
								}
								hubCreds := map[string]string{
									"hmac_key":    secretKey,
									"broker_id":   brokerID,
									"plugin_name": bt,
									scionplugin.ConfigKeyHubInboundConversation: "1",
								}
								if pluginHubURL != "" {
									hubCreds["hub_url"] = pluginHubURL
								}
								if pluginPublicURL != "" {
									hubCreds["public_url"] = pluginPublicURL
								}
								// Inject project slug map so hub-managed plugins can resolve
								// human-readable project names without user-level API access.
								if projects, listErr := s.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{Limit: 500}); listErr == nil {
									slugMap := make(map[string]string, len(projects.Items))
									for _, p := range projects.Items {
										if p.Slug != "" {
											slugMap[p.ID] = p.Slug
										} else {
											slugMap[p.ID] = p.Name
										}
									}
									if jsonBytes, jsonErr := json.Marshal(slugMap); jsonErr == nil {
										hubCreds["project_slug_map"] = string(jsonBytes)
									}
								}
								// Inject transport auth config so plugins can authenticate
								// with IAP-protected hub endpoints. The hub's resolved values
								// are used, the same ones a plugin restart reconstructs.
								if mode, audience := hubSrv.PluginTransportAuth(); mode != "" {
									hubCreds["transport_mode"] = mode
									if audience != "" {
										hubCreds["transport_audience"] = audience
									}
								}
								injectPluginDatabaseCreds(hubCreds, cfg.Database)
								// Inject chat integration secrets from the secret backend.
								// Pass the plugin's merged config so secrets are only injected
								// when not already set by file or inline config.
								brokerCfg := pluginMgr.GetPluginConfig(scionplugin.PluginTypeBroker, bt)
								injectPluginSecrets(ctx, secretBackend, bt, brokerCfg, hubCreds)
								if cfgErr := pluginMgr.ConfigureBroker(bt, hubCreds); cfgErr != nil {
									log.Printf("Warning: failed to inject hub credentials into broker plugin %q: %v", bt, cfgErr)
								} else {
									log.Printf("Injected hub credentials into broker plugin %q (broker_id=%s)", bt, brokerID)
								}
							}
						}
					}

					observer := isObserverBroker(pluginMgr, bt)
					channelID := pluginChannelID(pluginMgr, bt)
					surface := pluginMgr.GetPluginSurface(scionplugin.PluginTypeBroker, bt)
					namedBuses = append(namedBuses, eventbus.NamedEventBus{
						Name: bt, Bus: b, Observer: observer, ChannelID: channelID, Surface: surface,
					})
					log.Printf("Message broker spoke added: name=%s channel_id=%s surface=%s observer=%v", bt, channelID, surface, observer)
				}

				// Register the native web channel spoke if web chat store is
				// available. The spoke follows the same contract as every plugin
				// adapter: Subscribe discards the handler (F7/F8, #944), Publish
				// does real work (webchat_* state). Observer: true so a
				// state-write failure degrades the thread rail rather than
				// failing the user's message.
				if webStore != nil {
					webSpoke := hub.NewWebChannelBus(logging.Subsystem("hub.eventbus.web"), webStore)
					namedBuses = append(namedBuses, eventbus.NamedEventBus{
						Name:      "web",
						ChannelID: "web",
						Bus:       webSpoke,
						Observer:  true,
					})
					log.Printf("Message broker spoke added: name=web channel_id=web observer=true")
				}

				fanout := eventbus.NewFanOutEventBus(namedBuses, logging.Subsystem("hub.eventbus.fanout"))
				hubSrv.StartMessageBroker(fanout)
				log.Printf("Message broker started: fan-out with %d spoke(s)", len(namedBuses))

				// Wire the broker proxy as the host callbacks target for broker plugins.
				if proxy := hubSrv.GetMessageBrokerProxy(); proxy != nil {
					pluginMgr.SetBrokerHostCallbacks(proxy)
				}
			}
		} else if err != nil {
			log.Printf("Warning: failed to load settings; message broker is not started: %v", err)
		}

		// Prune stale integration records (runtime_brokers rows with
		// scion.io/plugin) once on startup: any record not reported by a live
		// hub instance, not loaded locally, not configured in
		// server.plugins.broker, and without a valid executable binary on disk
		// is removed so doctor/health summary no longer shows orphaned entries.
		if vs, vsErr := loadServerVersionedSettings(); vsErr == nil {
			configuredPlugins := make(map[string]bool)
			if vs != nil && vs.Server != nil && vs.Server.Plugins != nil {
				for name := range vs.Server.Plugins.Broker {
					configuredPlugins[name] = true
				}
			}
			if pluginsDir, dirErr := scionplugin.DefaultPluginsDir(); dirErr != nil {
				log.Printf("Warning: skipping stale integration record prune: failed to resolve plugins directory: %v", dirErr)
			} else if pruned, pruneErr := hubSrv.PruneStalePluginRecords(ctx, configuredPlugins, pluginsDir); pruneErr != nil {
				log.Printf("Warning: stale integration record prune encountered errors: %v", pruneErr)
			} else if len(pruned) > 0 {
				log.Printf("Pruned %d stale integration record(s): %v", len(pruned), pruned)
			}
		} else {
			log.Printf("Warning: skipping stale integration record prune: failed to load settings: %v", vsErr)
		}

		// Watch the broker plugin sessions: a lost session is respawned
		// (hub-managed) or re-dialled (self-managed) with backoff, and the
		// plugin's fan-out spoke is then replaced (hooks wired by
		// SetPluginManager).
		pluginMgr.StartSupervisor(ctx)

		hubSrv.StartNotificationDispatcher()
		hubSrv.InitPresenceManager()
		hubSrv.StartPresenceSweep(ctx)
	}

	// 14a. Test admin tier broker check: once the co-located broker (step
	// 13) and the hub's in-process plugin broker records (step 14) are
	// known, no other runtime broker may be registered and active.
	// Registration and broker authentication of any other broker are
	// refused from hub construction on, so this closes the startup window.
	if enableHub && hubSrv != nil {
		if err := hubSrv.VerifyTestAdminBrokerSet(ctx); err != nil {
			return err
		}
	}

	// 15. Print startup banner
	if !hostedMode {
		logWorkstationReadyBanner(cfg, globalDir, enableWeb, webPort, devAuthToken)
	}

	// 16. Wait for either an error or context cancellation
	var closeAudit func(context.Context) error
	if hubSrv != nil {
		closeAudit = hubSrv.CloseAuditWriter
	}
	return awaitServerExit(ctx, errCh, cancel, wg.Wait, closeAudit, shutdownPlan.exitSignal(signalsCtx.Done()), shutdownPlan.exitCloseContext, flushLogs)
}

// serverShutdown is the run-once graceful shutdown that
// installServerShutdownSignals publishes once the process is subscribed to
// SIGINT and SIGTERM (runServerStart step 7). Nil until then. The foreground
// broker's SIGTERM handler calls it directly (see handleBrokerSIGTERM).
var serverShutdown atomic.Pointer[func(os.Signal)]

// installServerShutdownSignals is step 7 of runServerStart, the process's
// one SIGINT/SIGTERM handler (ptone/scion#5054): the first signal (Ctrl+C,
// systemd, Kubernetes, container stop) begins q, the single graceful
// shutdown, which logs "Received signal ...", runs q's pre-cancel steps
// (mark shutting down, then the conduit drain) and cancels the server
// context. No other component subscribes to these signals, so nothing
// cancels before the steps have run. A second signal from outside the
// process on this subscription forces the shutdown (q.force): cancel at
// once and stop waiting for the servers, so an interactive Ctrl+C never
// waits out a drain. Neither the foreground broker's direct call
// (serverShutdown) nor a SIGINT the process sent itself (interruptSelf)
// counts toward that. Orchestrators that escalate to
// SIGKILL after their grace period still terminate the process
// immediately. notify is signal.Notify in production and injectable in
// tests.
//
// ctx is the handler's lifetime: runServerStart passes one that ends when
// it returns (not the server context, which the shutdown itself cancels),
// so a second signal is handled for the whole teardown. A signal arriving
// after ctx ends is swallowed by the subscription, which is never stopped,
// unless the foreground broker's SIGTERM handler calls the published
// shutdown, which then does nothing more than a no-op begin.
// The returned done channel is closed as the goroutine's last action; it
// exists for tests, and production must not wait on it.
//
// The run-once shutdown is published in serverShutdown strictly after
// notify returns, so a caller that finds it unpublished knows the server
// may not be subscribed yet.
func installServerShutdownSignals(ctx context.Context, notify func(chan<- os.Signal, ...os.Signal), q *serverShutdownSequence) (done <-chan struct{}) {
	shutdown := func(sig os.Signal) { q.begin(sig) }

	sigCh := make(chan os.Signal, 1)
	notify(sigCh, os.Interrupt, syscall.SIGTERM)

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		// received counts the signals from outside the process seen on
		// this subscription. The first begins the shutdown (or finds it
		// already begun by the foreground broker's direct call for the
		// same SIGTERM); only a second one forces it. A SIGINT the
		// process sent itself is never counted.
		received := 0
		for {
			select {
			case sig := <-sigCh:
				self := sig == os.Interrupt && consumeSelfInterrupt()
				if !self {
					received++
				}
				if q.claim() {
					// The steps run off this goroutine, so a second
					// signal can force the shutdown while they run.
					go q.run(sig)
					continue
				}
				if received >= 2 {
					q.force(sig)
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	serverShutdown.Store(&shutdown)
	return exited
}

// awaitServerExit is step 16 of runServerStart. On cancellation it calls
// wait (production: the server WaitGroup's Wait; each server's Start
// returns only after its shutdown and HTTP drain), then closes the hub
// audit writer, so records
// emitted by draining requests are written; this runs before
// runServerStart's deferred log cleanups. On a server error it cancels and
// closes the writer without waiting: requests still draining then have
// their audit records counted as closed. closeAudit may be nil (no hub);
// the close is bounded by the writer's own drain timeout.
//
// exit (may be nil) ends the wait early (ptone/scion#5054): it is closed
// when a second signal forces the shutdown, or at exitWaitEnd (after the
// teardown deadline's unwind/flush window) of the shutdown budget
// (server.hub.conduit.shutdown_grace). The servers
// are then still running, so the store and the other deferred closes must
// not run under them: awaitServerExit closes the audit writer, then
// flushes the logs (flushLogs, may be nil), both within exitClose's bound,
// and ends the process (exitProcess) with exitCodeUnfinishedShutdown.
func awaitServerExit(ctx context.Context, errCh <-chan error, cancel context.CancelFunc, wait func(), closeAudit func(context.Context) error, exit <-chan struct{}, exitClose func() (context.Context, context.CancelFunc), flushLogs func()) error {
	select {
	case err := <-errCh:
		cancel()
		if closeAudit != nil {
			_ = closeAudit(context.Background())
		}
		return err
	case <-ctx.Done():
		waited := make(chan struct{})
		go func() {
			wait()
			close(waited)
		}()
		select {
		case <-waited:
		case <-exit:
			log.Printf("Exiting before the servers stopped (shutdown forced or its budget used up)")
			closeCtx, cancelClose := exitClose()
			flushed := make(chan struct{})
			go func() {
				defer close(flushed)
				if closeAudit != nil {
					_ = closeAudit(closeCtx)
				}
				if flushLogs != nil {
					flushLogs()
				}
			}()
			select {
			case <-flushed:
			case <-closeCtx.Done():
			}
			cancelClose()
			exitProcess(exitCodeUnfinishedShutdown)
			return nil // reached only when exitProcess is a test fake
		}
		if closeAudit != nil {
			_ = closeAudit(context.Background())
		}
		return nil
	}
}

// brokerEnvShadowWarner is the single method warnShadowedBrokerEnv needs. It
// exists so the boot wiring can be exercised without standing up a hub.Server.
type brokerEnvShadowWarner interface {
	WarnOutrankedBrokerEnvKeys(context.Context) error
}

// warnShadowedBrokerEnv runs the one-shot boot check for runtime_broker-scoped
// env vars that a higher-precedence scope now overrides. It is the operator-
// facing half of demoting runtime_broker to the weakest env storage scope: the
// hub cannot tell a deliberately pinned broker value from an accidental one, so
// it must not migrate them, and naming them once at boot is the only warning
// available.
//
// It runs SYNCHRONOUSLY, and that is the point. Behind a goroutine it would
// reproduce the exact defect it exists to report: if ctx were cancelled between
// here and the point the queries ran, no warning would ever be emitted and the
// diff would still look done. A handful of small SELECTs on a path that runs
// once per process is not worth that trade.
//
// The failure branch says DID NOT RUN rather than "failed", because from the
// operator's side those are one event: no list of shadowed keys was produced.
// The absence of warnings below must not be read as "nothing is shadowed".
func warnShadowedBrokerEnv(ctx context.Context, w brokerEnvShadowWarner) {
	if w == nil {
		return
	}
	if err := w.WarnOutrankedBrokerEnvKeys(ctx); err != nil {
		slog.Warn("Broker env shadow check DID NOT RUN. Treat the absence of shadowed-key warnings as unknown, not as none.",
			"error", err)
	}
}

// initServerLogging initializes all logging subsystems and returns cleanup functions.
func initServerLogging(cmd *cobra.Command) (cleanups []func(), requestLogger, messageLogger, artifactLogger *slog.Logger, err error) {
	useGCP := parseBoolEnv("SCION_LOG_GCP")
	if cloudrunenv.IsService() {
		useGCP = true
	}
	if !hostedMode && os.Getenv("SCION_LOG_GCP") == "" {
		useGCP = false
	}

	component := "scion-server"
	if enableHub && !enableRuntimeBroker {
		component = "scion-hub"
	} else if !enableHub && enableRuntimeBroker {
		component = "scion-broker"
	}

	hubName := resolveHubNameFromEnv()
	hubID := resolveHubIDFromEnv()

	// Initialize OTel logging
	ctx := context.Background()
	logProvider, logCleanup, otelErr := logging.InitOTelLogging(ctx, logging.OTelConfig{ServiceName: component})
	if logCleanup != nil {
		cleanups = append(cleanups, logCleanup)
	}

	// Initialize direct Cloud Logging with circuit breaker protection.
	// If Cloud Logging becomes unavailable (e.g. during a metadata
	// service outage), the circuit breaker opens and the hub falls back to
	// local-only logging automatically.
	// Check env var first (SCION_CLOUD_LOGGING), then fall back to settings.
	// When the env var is set (even to "false"), it takes precedence over
	// the settings value. Only consult settings when the env var is unset.
	var cloudLoggingEnabled bool
	if os.Getenv(logging.EnvCloudLogging) != "" {
		cloudLoggingEnabled = logging.IsCloudLoggingEnabled()
	} else {
		// The global settings, whether or not --global is given.
		if vs, err := loadServerVersionedSettings(); err == nil && vs.Telemetry != nil && vs.Telemetry.Cloud != nil && vs.Telemetry.Cloud.CloudLogging != nil {
			cloudLoggingEnabled = *vs.Telemetry.Cloud.CloudLogging
		}
	}
	var cloudHandler slog.Handler
	var cloudErr error
	if cloudLoggingEnabled {
		logLevel := logging.ResolveLogLeveler(enableDebug)
		logCfg := logging.CloudLoggingConfig{
			Component: component,
			HubName:   hubName,
			HubID:     hubID,
		}
		var ch *logging.CloudHandler
		var cloudLogCleanup func()
		ch, cloudLogCleanup, cloudErr = logging.NewCloudHandler(ctx, logCfg, logLevel)
		if cloudErr == nil {
			// Wrap with resilient handler for circuit breaker protection.
			resilientHandler, resilientCleanup := logging.NewResilientCloudHandler(
				ch, logging.ResilientCloudHandlerConfig{},
			)
			cloudHandler = resilientHandler
			lifecycleCloudHandler = resilientHandler
			cleanups = append(cleanups, cloudLogCleanup)
			cleanups = append(cleanups, resilientCleanup)
		}
	}

	// Install the structured slog default (which also bridges standard-library
	// log output via slog.SetDefault) before emitting the first startup log
	// lines so early logs reach structured stdout and Cloud Logging.
	logging.SetupWithOTel(component, hubName, enableDebug, useGCP, logProvider, cloudHandler)
	if otelErr != nil {
		log.Printf("Warning: failed to initialize OTel logging: %v", otelErr)
	}
	if cloudErr != nil {
		log.Printf("Warning: failed to initialize Cloud Logging: %v", cloudErr)
	} else if cloudHandler != nil {
		log.Printf("Cloud Logging enabled with circuit breaker (logId=%s, project=%s)", logging.FormatLogID(), logging.FormatProjectID())
	}

	// Initialize request logger
	reqLogCfg := logging.RequestLoggerConfig{
		FilePath:   os.Getenv(logging.EnvRequestLogPath),
		Component:  component,
		HubName:    hubName,
		HubID:      hubID,
		UseGCP:     useGCP,
		Foreground: serverStartForeground,
		Level:      logging.ResolveLogLeveler(enableDebug),
	}
	if ch, ok := cloudHandler.(*logging.ResilientCloudHandler); ok && ch != nil {
		reqLogCfg.CloudClient = ch.Client()
		reqLogCfg.CircuitOpen = ch.CircuitOpen
		reqLogCfg.ProjectID = logging.FormatProjectID()
	}
	requestLogger, reqLogCleanup, reqErr := logging.NewRequestLogger(reqLogCfg)
	if reqErr != nil {
		slog.Warn("Failed to initialize request logger", "error", reqErr)
		requestLogger = slog.New(slog.DiscardHandler)
	}
	if reqLogCleanup != nil {
		cleanups = append(cleanups, reqLogCleanup)
	}

	// Initialize message logger
	msgLogCfg := logging.MessageLoggerConfig{
		Component:    component,
		HubName:      hubName,
		HubID:        hubID,
		UseGCP:       useGCP,
		Level:        logging.ResolveLogLeveler(enableDebug),
		OTelProvider: logProvider,
	}
	if ch, ok := cloudHandler.(*logging.ResilientCloudHandler); ok && ch != nil {
		msgLogCfg.CloudClient = ch.Client()
		msgLogCfg.CircuitOpen = ch.CircuitOpen
	}
	messageLogger, msgLogCleanup, msgErr := logging.NewMessageLogger(msgLogCfg)
	if msgErr != nil {
		slog.Warn("Failed to initialize message logger", "error", msgErr)
		messageLogger = nil
	}
	if msgLogCleanup != nil {
		cleanups = append(cleanups, msgLogCleanup)
	}

	// Initialize the artifact decision logger (hub only; the broker serves
	// no artifacts).
	if enableHub {
		artLogCfg := logging.ArtifactLoggerConfig{
			Component:    component,
			HubName:      hubName,
			HubID:        hubID,
			UseGCP:       useGCP,
			Level:        logging.ResolveLogLeveler(enableDebug),
			OTelProvider: logProvider,
		}
		if ch, ok := cloudHandler.(*logging.ResilientCloudHandler); ok && ch != nil {
			artLogCfg.CloudClient = ch.Client()
			artLogCfg.CircuitOpen = ch.CircuitOpen
		}
		var artLogCleanup func()
		var artErr error
		artifactLogger, artLogCleanup, artErr = logging.NewArtifactLogger(artLogCfg)
		if artErr != nil {
			slog.Warn("Failed to initialize artifact logger", "error", artErr)
			artifactLogger = nil
		}
		if artLogCleanup != nil {
			cleanups = append(cleanups, artLogCleanup)
		}
	}

	// Default-off Voice diagnostics on their own logName.
	if enableHub {
		if cleanup := startLiveDiagnostics(ctx, newLiveDiagnosticsCloudSink); cleanup != nil {
			cleanups = append(cleanups, cleanup)
		}
	}

	return cleanups, requestLogger, messageLogger, artifactLogger, nil
}

// applyServerLogLevelSetting applies the server.log_level setting to the
// shared level state and logs the resolved level and its source. Precedence
// is the --debug flag, then SCION_LOG_LEVEL (or SCION_DEBUG), then
// server.log_level, then the default (info).
func applyServerLogLevelSetting(level string) {
	logging.ApplyLogLevelSetting("server.log_level", level)
	logging.LogResolvedLevel(slog.Default())
}

// logWorkstationRequestLogNotice emits a single startup notice in workstation
// mode when HTTP request logging is inactive (neither SCION_SERVER_REQUEST_LOG_PATH
// nor Cloud Logging is enabled). Hosted hubs are unchanged.
func logWorkstationRequestLogNotice(logger *slog.Logger, hosted bool, requestLogger *slog.Logger) {
	if logger == nil || hosted || logging.IsRequestLoggerEnabled(requestLogger) {
		return
	}
	logger.Info("HTTP request logging is off; set SCION_SERVER_REQUEST_LOG_PATH=<path> to write JSON request logs to a file",
		"env_var", logging.EnvRequestLogPath)
}

// applyServerListenHosts applies the listen-host rules for the hub/web
// listener (cfg.Hub.Host) and the runtime broker listener
// (cfg.RuntimeBroker.Host). hostSet and host are the --host flag state.
//
//   - --host sets only the hub and web listen address, in every mode.
//   - Workstation mode: the hub defaults to loopback when --host is not set.
//     The co-located broker stays on loopback unless the broker host is set
//     explicitly (server.broker.host); --host does not move it.
//   - Hosted mode: a standalone broker (broker enabled, hub disabled) defaults
//     to loopback when --host is not set, so that `scion broker register` can
//     reach it locally before HMAC keys exist. Otherwise the broker keeps its
//     configured host.
func applyServerListenHosts(cfg *config.GlobalConfig, hosted, hostSet bool, host string, hubEnabled bool) {
	if !hosted {
		if !hostSet {
			cfg.Hub.Host = "127.0.0.1"
		}
		if !brokerHostExplicit(cfg) {
			cfg.RuntimeBroker.Host = "127.0.0.1"
		}
	} else if !hostSet && cfg.RuntimeBroker.Enabled && !hubEnabled {
		cfg.RuntimeBroker.Host = "127.0.0.1"
	}
	if hostSet {
		cfg.Hub.Host = host
	}
}

// brokerHostExplicit reports whether the loaded settings set the broker host
// to something other than the built-in default. The loaded config does not
// record which keys came from a file or the environment, so a value equal to
// the default (config.DefaultBrokerHost) cannot be told apart from an unset
// one and counts as not explicit.
func brokerHostExplicit(cfg *config.GlobalConfig) bool {
	h := cfg.RuntimeBroker.Host
	return h != "" && h != config.DefaultBrokerHost
}

// resolveHubProjectStorage resolves the hub's one storage block,
// server.project_storage (config.ResolveGlobalProjectStorage: read as
// written, or synthesized from server.workspace_storage,
// server.shared_dir_storage and server.home_storage with a warning), and
// stores it in cfg.EffectiveProjectStorage. It fails hub startup when the
// block cannot be used: an unknown backend, nfs without shares, a volume
// backend without volume_name, an invalid subpath_root, the new block set
// together with an old one, or a synthesis that would move data off a
// shared export. Without it the hub would quietly fall back to ephemeral
// local project paths and only readiness would notice. A broker-only
// process never calls this: it only logs startup warnings
// (brokerNFSConfig, brokerWorkspaceStorageWarning).
func resolveHubProjectStorage(cfg *config.GlobalConfig) error {
	if cfg == nil {
		return nil
	}
	if err := config.CheckGlobalStorageBlocksLoaded(cfg); err != nil {
		return fmt.Errorf("invalid project storage settings: %w", err)
	}
	ps, warnings, err := config.ResolveGlobalProjectStorage(cfg)
	if err != nil {
		// The wrapped error already names the key (for example
		// server.project_storage.nfs.uid), so do not repeat it here.
		return fmt.Errorf("invalid project storage settings: %w", err)
	}
	// The hub serves files from its own mount of a shared backend: its
	// Layout must build, with an absolute host base, or the hub does not
	// start (rather than refusing every shared-dir request and shared-mode
	// dispatch later).
	if err := config.ValidateHubProjectStorageLayout(ps); err != nil {
		return fmt.Errorf("invalid project storage settings: %w", err)
	}
	for _, w := range warnings {
		slog.Warn(w)
	}
	cfg.EffectiveProjectStorage = ps
	cfg.EffectiveProjectStorageWarnings = warnings
	// Removed per-runtime/per-profile storage overrides in the settings
	// file are reported (ERROR, degraded health, admin settings), never a
	// refused start (ptone/scion#6371).
	cfg.RemovedStorageOverridesFileError = hubRemovedStorageOverridesFileError(log.Printf)
	return nil
}

// warnRetiredServerSettings logs one warning for each retired server setting
// still set in the server config or environment. The loader ignores them, so
// without this a hub would silently change behaviour after an upgrade
// (ptone/scion#4991).
func warnRetiredServerSettings(logger *slog.Logger, configPath string) {
	for _, w := range config.RetiredServerSettingWarnings(configPath) {
		logger.Warn(w)
	}
}

// loadAndReconcileConfig loads the server configuration file and reconciles
// it with command-line flags and workstation defaults.
func loadAndReconcileConfig(cmd *cobra.Command) (*config.GlobalConfig, error) {
	// An unparseable SCION_SERVER_* / SCION_SEED_* value fails startup with
	// an error naming the variable, rather than being ignored or falling
	// back to a default (ptone/scion#3911).
	if err := config.ValidateServerEnv(os.Environ(), opsettings.IsLayer1Key); err != nil {
		return nil, err
	}
	// Legacy spellings of a setting still work for one more release; name
	// each one set, and any that another spelling overrides. Once per start.
	config.WarnDeprecatedServerEnvAliases(slog.Default(), os.Environ(), opsettings.IsLayer1Key)
	cfg, err := config.LoadGlobalConfig(serverConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Reject an unknown server.mode (settings.yaml or SCION_SERVER_MODE)
	// rather than silently treating it as workstation.
	if err := config.ValidateServerMode(cfg.Mode); err != nil {
		return nil, err
	}

	// Check if hosted mode is set in config
	if !cmd.Flags().Changed("hosted") && !cmd.Flags().Changed("production") {
		if cfg.Mode == "hosted" || cfg.Mode == "production" {
			hostedMode = true
		}
	}

	if err := validateDebugEndpoints(hostedMode, enableDebugEndpoints); err != nil {
		return nil, err
	}
	if err := validateTestLogin(hostedMode, enableTestLogin, cfg.Hub.HubClass, cfg.Auth.Mode); err != nil {
		return nil, err
	}
	// Test mode: the flag-only checks (removed flags, G3, G5) run before
	// anything else is reconciled; the full gate runs at hub construction.
	if err := validateTestModeFlagsEarly(cmd); err != nil {
		return nil, err
	}

	// Apply workstation defaults
	if !hostedMode {
		applyWorkstationDefaults(cmd)
		cfg.RuntimeBroker.Enabled = enableRuntimeBroker
		cfg.Auth.Enabled = enableDevAuth
		if !cmd.Flags().Changed("storage-bucket") && !cmd.Flags().Changed("storage-provider") {
			cfg.Storage.Provider = "local"
		}
		cfg.Secrets.Backend = "local"
	}

	// Reject Layer-1 SCION_SERVER_* variables on hub-enabled processes before
	// opening the database or binding listeners; log one WARN on broker-only
	// and --role relay processes (accepting SCION_SERVER_HUB_ENDPOINT on
	// broker-only processes).
	if err := checkLayer1ServerEnv(slog.Default(), os.Environ(), serverRole, enableHub); err != nil {
		return nil, err
	}

	// Override with command-line flags
	if cmd.Flags().Changed("port") {
		cfg.Hub.Port = hubPort
	}
	if cmd.Flags().Changed("db") {
		cfg.Database.URL = dbURL
	}
	if cmd.Flags().Changed("enable-runtime-broker") {
		cfg.RuntimeBroker.Enabled = enableRuntimeBroker
	}
	if cmd.Flags().Changed("enable-mcp") {
		cfg.MCP.Enabled = enableMCP
	}
	if cmd.Flags().Changed("runtime-broker-port") {
		cfg.RuntimeBroker.Port = runtimeBrokerPort
	}
	if cmd.Flags().Changed("dev-auth") {
		cfg.Auth.Enabled = enableDevAuth
	}
	if cmd.Flags().Changed("storage-provider") {
		cfg.Storage.Provider = storageProvider
	}
	if cmd.Flags().Changed("storage-bucket") {
		cfg.Storage.Bucket = storageBucket
	}
	if cmd.Flags().Changed("storage-dir") {
		cfg.Storage.LocalPath = storageDir
	}
	applyKeyringFlagOverrides(cmd.Flags(), cfg)
	applyConduitFlagOverrides(cmd, cfg)

	// cfg.Auth.Enabled is final here (settings, environment, --dev-auth).
	if err := validateHostedDevAuth(hostedMode, cfg.Auth.Enabled, testModeRequested()); err != nil {
		return nil, err
	}

	applyServerListenHosts(cfg, hostedMode, cmd.Flags().Changed("host"), hubHost, enableHub)

	// Fallback to legacy environment variable
	if cfg.Storage.Bucket == "" && hostedMode {
		if val := os.Getenv("SCION_HUB_STORAGE_BUCKET"); val != "" {
			cfg.Storage.Bucket = val
		}
	}

	// Resolve the effective storage provider once, after all overrides and
	// fallbacks, before syncing package-level state from cfg.
	if resolved := resolveStorageProvider(cfg.Storage); resolved != "" {
		cfg.Storage.Provider = string(resolved)
	}

	// Update local variables from cfg
	storageProvider = cfg.Storage.Provider
	storageBucket = cfg.Storage.Bucket
	storageDir = cfg.Storage.LocalPath

	return cfg, nil
}

func hostedHAGuardsRequired(cfg *config.GlobalConfig) bool {
	return hostedMode && enableHub && cfg != nil && isHADeployment(cfg)
}

// isHADeployment returns true when the configuration indicates a multi-instance
// (Cloud Run / HA) deployment rather than a single-instance VM.
func isHADeployment(cfg *config.GlobalConfig) bool {
	if cloudrunenv.IsService() {
		return true
	}
	if cfg.Hub.HA {
		return true
	}
	if storage.IsRemoteObjectProvider(resolveStorageProvider(cfg.Storage)) && cfg.Auth.Mode == "proxy" {
		return true
	}
	return false
}

// validateDebugEndpoints refuses --enable-debug-endpoints in hosted mode.
// Diagnostic endpoints are for local development only.
func validateDebugEndpoints(hosted, enabled bool) error {
	if hosted && enabled {
		return fmt.Errorf("--enable-debug-endpoints is not allowed in hosted mode; diagnostic endpoints are for local development only")
	}
	return nil
}

// validateTestLogin refuses --enable-test-login in proxy auth mode (even on a
// test hub) and in hosted mode unless the hub is declared a test hub
// (server.hub.class: test). The test-login endpoint signs anyone in without
// authentication, so on a production hub or behind an authenticating front
// proxy it is not allowed. Hosted-mode non-proxy test hubs (the web e2e
// harness, the perf benchmarks) set the class to keep using it.
func validateTestLogin(hosted, enabled bool, hubClass, authMode string) error {
	if !enabled {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(authMode), "proxy") {
		return fmt.Errorf("--enable-test-login is not allowed in proxy auth mode (server.auth.mode=proxy); the test-login endpoint bypasses proxy authentication")
	}
	if hosted && !config.IsTestHubClass(hubClass) {
		return fmt.Errorf("--enable-test-login is not allowed in hosted mode unless %s is %q; the test-login endpoint bypasses authentication", config.HubClassKey, config.HubClassTest)
	}
	return nil
}

// validateHostedDevAuth refuses dev auth in hosted mode. Dev auth is a
// single-user workstation mechanism; a hosted server must authenticate users
// with OAuth or an authenticating proxy, whatever host it listens on. The
// one exception is a designated test hub: when --test-mode requests a level
// (testModeRequested), the decision is left to validateHostedDevAuthTestHub,
// which allows dev auth only when the test mode startup gate passes.
func validateHostedDevAuth(hosted, devAuthEnabled, testModeRequested bool) error {
	if hosted && devAuthEnabled && !testModeRequested {
		return hostedDevAuthRefusal()
	}
	return nil
}

// hostedDevAuthRefusal is the error that refuses dev auth in hosted mode.
func hostedDevAuthRefusal() error {
	return fmt.Errorf("dev auth is not allowed in hosted mode; it is for single-user workstation servers only. " +
		"Disable it (--dev-auth=false, or server.auth.dev_mode: false / SCION_SERVER_AUTH_DEVMODE=false) " +
		"and configure OAuth or proxy authentication")
}

// scheduleMinIntervalSetting resolves server.hub.schedules.min_interval
// (validated by validateServerPreflight; the default otherwise).
func scheduleMinIntervalSetting(cfg *config.GlobalConfig) time.Duration {
	d, err := cfg.Hub.Schedules.MinIntervalDuration()
	if err != nil {
		return config.DefaultScheduleMinInterval
	}
	return d
}

// scheduleMaxActivePerProjectSetting resolves
// server.hub.schedules.max_active_per_project (validated by
// validateServerPreflight; the default otherwise).
func scheduleMaxActivePerProjectSetting(cfg *config.GlobalConfig) int {
	n, err := cfg.Hub.Schedules.MaxActivePerProjectValue()
	if err != nil {
		return config.DefaultScheduleMaxActivePerProject
	}
	return n
}

// validateHostedBasic runs lightweight checks that apply to all --hosted
// deployments (both single-instance VMs and Cloud Run HA). The session
// secret backs hub JWT signing and web sessions only, so a broker-only
// process (runtime-broker start) does not warn about it (#3605).
func validateHostedBasic(cfg *config.GlobalConfig) {
	if !hostedMode || cfg == nil || (!enableHub && !enableWeb) {
		return
	}
	if enableHub && strings.EqualFold(cfg.Database.Driver, "postgres") && !isHADeployment(cfg) && cfg.Hub.IsHubIDUnconfigured() {
		log.Println("Warning: " + singleNodePostgresUnpinnedHubIDWarning)
	}
	// A keyring file supplies durable keys to every replica: no session
	// secret is expected.
	if serverKeyringFromFile() != nil {
		return
	}
	if strings.TrimSpace(resolveSessionSecret()) == "" {
		log.Println("Warning: " + hostedNoSessionSecretWarning)
	}
}

// validateHostedHAPreflight fails startup closed when a hosted multi-instance
// deployment is configured in a way that is not HA-safe.  It has two parts:
// universal HA consistency checks that apply to every multi-instance
// deployment regardless of auth mode, and IAP checks that apply only when IAP
// is the auth frontend (auth.mode=proxy).
func validateHostedHAPreflight(cfg *config.GlobalConfig) error {
	if !hostedHAGuardsRequired(cfg) {
		return nil
	}
	errs, _ := validateHostedHAPreflightCore(cfg, hostedHASigningKeyPresent, true, true)
	if len(errs) > 0 {
		return errs[0].err
	}
	return nil
}

// validateHostedHAPreflightCore runs the hosted-HA consistency and IAP checks.
// When mutate is true (server start), it normalizes IAP audiences in place;
// when logWarnings is true, it logs the bootstrap placeholder audience warning.
// In read-only preflight mode (mutate=false, logWarnings=false), it collects
// every failing gate in order without mutating cfg or logging directly.
func validateHostedHAPreflightCore(cfg *config.GlobalConfig, signingKeyCheck func() error, mutate, logWarnings bool) ([]startupPreflightError, string) {
	var errs []startupPreflightError
	var placeholderAudience string

	// --- Universal HA consistency checks (all auth modes) ---

	// Require an explicitly configured hub_id so object-storage prefixes, secret scopes,
	// and DB lookups stay pinned and portable across deployments. On Cloud Run,
	// config.ResolveHubIDFromEnv derives a hash of K_SERVICE — shared across
	// instances of one service, but implicit, tied to the service name, and not
	// portable across renames, redeployments, or other deployments. On other
	// multi-instance runtimes without K_SERVICE (such as GKE), the fallback
	// derives from the host.
	if cfg.Hub.IsHubIDUnconfigured() {
		errs = append(errs, startupPreflightError{
			code:        "ha_hub_id_missing",
			err:         fmt.Errorf("hosted HA deployment requires an explicit server.hub.hub_id; a derived hub ID is implicit, tied to the service name (or host), and not portable across renames or redeployments, risking mismatched object-storage prefixes and secret scopes"),
			safeMessage: "hosted HA deployment requires an explicit server.hub.hub_id",
			remediation: "set server.hub.hub_id or SCION_SERVER_HUB_HUBID",
		})
	}

	if !strings.EqualFold(cfg.Database.Driver, "postgres") {
		errs = append(errs, startupPreflightError{
			code:        "ha_database_driver",
			err:         fmt.Errorf("hosted HA deployment requires server.database.driver=postgres; got %q (single-instance VM deployments do not require Postgres)", cfg.Database.Driver),
			safeMessage: "hosted HA deployment requires server.database.driver=postgres",
			remediation: "set server.database.driver to postgres and configure server.database.url",
		})
	}
	if strings.TrimSpace(cfg.Database.URL) == "" {
		errs = append(errs, startupPreflightError{
			code:        "ha_postgres_url_missing",
			err:         fmt.Errorf("hosted HA deployment requires server.database.url for Postgres"),
			safeMessage: "hosted HA deployment requires server.database.url for Postgres",
			remediation: "set server.database.url or SCION_SERVER_DATABASE_URL",
		})
	}

	if !storage.IsRemoteObjectProvider(resolveStorageProvider(cfg.Storage)) || strings.TrimSpace(cfg.Storage.Bucket) == "" {
		errs = append(errs, startupPreflightError{
			code:        "ha_storage_remote_required",
			err:         fmt.Errorf("hosted HA deployment requires a remote object storage provider (server.storage.provider=gcs or s3) and server.storage.bucket; local storage is not HA-safe"),
			safeMessage: "hosted HA deployment requires a remote object storage provider (server.storage.provider=gcs or s3) and server.storage.bucket",
			remediation: "set server.storage.provider to gcs or s3 and configure server.storage.bucket",
		})
	}

	if signingKeyCheck != nil {
		if err := signingKeyCheck(); err != nil {
			errs = append(errs, startupPreflightError{
				code:        "ha_signing_key_missing",
				err:         err,
				safeMessage: "hosted HA deployment requires a durable signing key or session secret",
				remediation: "set SCION_SERVER_SESSION_SECRET (--session-secret) or configure server.keyring_file",
			})
		}
	}

	// --- IAP-specific validation (proxy mode only) ---
	// When auth.mode is not "proxy", the hub handles authentication directly
	// (OAuth/OIDC). Cross-replica session consistency is provided by the
	// shared session secret (checked above) and stateless encrypted cookies.
	// No IAP infrastructure config is needed, so IAP is not required for HA.
	if cfg.Auth.Mode == "proxy" {
		if cfg.Auth.Proxy == nil || cfg.Auth.Proxy.Provider != "iap" {
			provider := ""
			if cfg.Auth.Proxy != nil {
				provider = cfg.Auth.Proxy.Provider
			}
			errs = append(errs, startupPreflightError{
				code:        "ha_iap_provider",
				err:         fmt.Errorf("hosted HA deployment requires server.auth.proxy.provider=iap; got %q", provider),
				safeMessage: "hosted HA deployment requires server.auth.proxy.provider=iap",
				remediation: "set server.auth.proxy.provider to iap",
			})
		} else if cfg.Auth.Proxy.IAP == nil || strings.TrimSpace(cfg.Auth.Proxy.IAP.Audience) == "" {
			errs = append(errs, startupPreflightError{
				code:        "ha_iap_audience_missing",
				err:         fmt.Errorf("hosted HA deployment requires server.auth.proxy.iap.audience"),
				safeMessage: "hosted HA deployment requires server.auth.proxy.iap.audience",
				remediation: "set server.auth.proxy.iap.audience to the Cloud Run or GCLB IAP audience",
			})
		} else {
			proxyAudience := strings.TrimRight(strings.TrimSpace(cfg.Auth.Proxy.IAP.Audience), "/")
			if !isSupportedIAPAudience(proxyAudience) {
				errs = append(errs, startupPreflightError{
					code:        "ha_iap_audience_invalid",
					err:         fmt.Errorf("hosted HA deployment requires a supported IAP audience: Cloud Run (/projects/<number>/locations/<region>/services/<service>) or GCLB (/projects/<number>/global/backendServices/<id>); got %q", proxyAudience),
					safeMessage: "server.auth.proxy.iap.audience is not a supported Cloud Run or GCLB IAP audience",
					remediation: "set server.auth.proxy.iap.audience to a valid Cloud Run or GCLB IAP audience path",
				})
			} else {
				if mutate {
					// Normalize the audience in-place so downstream consumers (IAP JWT
					// validation, endpoint derivation) see the trimmed value.  Without this
					// a trailing slash would pass preflight but cause a runtime audience
					// mismatch in IAP token verification.
					cfg.Auth.Proxy.IAP.Audience = proxyAudience
				}
				// The GKE + GCLB bootstrap flow deliberately allows a placeholder audience
				// on the first deploy, because the backend-service ID only exists once the
				// ingress has reconciled.  Preflight stays non-fatal for that case, but an
				// operator who never completes the follow-up upgrade would otherwise get a
				// hub that looks healthy and 401s every real request.
				if isLikelyPlaceholderAudience(proxyAudience) {
					placeholderAudience = proxyAudience
					if logWarnings {
						log.Printf("WARNING: IAP audience %q looks like a bootstrap placeholder. "+
							"IAP token validation will FAIL on real requests until a valid "+
							"backend-service audience is configured. After your ingress "+
							"reconciles, update auth.proxy.iap.audience with the real "+
							"backend-service ID and restart.", proxyAudience)
					}
				}
			}
		}

		if cfg.Auth.Transport == nil {
			errs = append(errs, startupPreflightError{
				code:        "ha_iap_transport_missing",
				err:         fmt.Errorf("hosted HA deployment requires server.auth.transport; do not use server.transport"),
				safeMessage: "hosted HA deployment requires server.auth.transport",
				remediation: "configure server.auth.transport with mode=iap",
			})
		} else {
			if cfg.Auth.Transport.Mode != "iap" {
				errs = append(errs, startupPreflightError{
					code:        "ha_iap_transport_mode",
					err:         fmt.Errorf("hosted HA deployment requires server.auth.transport.mode=iap; got %q", cfg.Auth.Transport.Mode),
					safeMessage: "hosted HA deployment requires server.auth.transport.mode=iap",
					remediation: "set server.auth.transport.mode to iap",
				})
			}
			transportAudience := strings.TrimRight(strings.TrimSpace(cfg.Auth.Transport.OIDCAudience), "/")
			if transportAudience == "" {
				errs = append(errs, startupPreflightError{
					code:        "ha_iap_transport_audience_missing",
					err:         fmt.Errorf("hosted HA deployment requires server.auth.transport.oidc_audience"),
					safeMessage: "hosted HA deployment requires server.auth.transport.oidc_audience",
					remediation: "set server.auth.transport.oidc_audience",
				})
			} else if mutate {
				// Normalize in-place so downstream consumers (token minting,
				// validation) see the trimmed value — matching the proxy audience
				// normalization above.
				cfg.Auth.Transport.OIDCAudience = transportAudience
			}
			// Note: transport.oidc_audience and proxy.iap.audience are intentionally
			// allowed to differ. proxy.iap.audience is the IAP audience resource path
			// (Cloud Run or GCLB) used for validating incoming IAP-signed JWTs, while
			// transport.oidc_audience is the audience minted into OIDC tokens for
			// dispatched agents (typically the IAP OAuth client ID). IAP requires
			// the OAuth client ID format for token validation, not the resource path.
			if strings.TrimSpace(cfg.Auth.Transport.PlatformAuthSA) == "" {
				errs = append(errs, startupPreflightError{
					code:        "ha_iap_platform_auth_sa_missing",
					err:         fmt.Errorf("hosted HA deployment requires server.auth.transport.platform_auth_sa"),
					safeMessage: "hosted HA deployment requires server.auth.transport.platform_auth_sa",
					remediation: "set server.auth.transport.platform_auth_sa",
				})
			}
		}
	}

	return errs, placeholderAudience
}

// validateServerPreflight validates settings that matter only when this
// process runs the Hub, normalizing them in place on success. A broker-only
// process (enableHub == false) never installs a dispatcher and never reads
// these settings, so it skips the check rather than refusing to start over a
// value it will never use.
func validateServerPreflight(cfg *config.GlobalConfig) error {
	if !enableHub || cfg == nil {
		return nil
	}
	errs := validateServerPreflightCore(cfg, sessionSecretValue(), serverSigningRingFromFile(), true, true)
	if len(errs) > 0 {
		return errs[0].err
	}
	return nil
}

// validateServerPreflightCore runs the Hub-wide startup setting validations.
// When mutate is true (server start), it normalizes validated fields in place
// and stops at the first error (matching legacy startup semantics); when mutate
// is false (read-only preflight), it never modifies cfg and collects all errors.
func validateServerPreflightCore(cfg *config.GlobalConfig, sessionSecret string, signingRing *keyring.SigningRing, mutate, logWarnings bool) []startupPreflightError {
	var errs []startupPreflightError
	record := func(code string, err error, safeMessage, remediation string) bool {
		if err == nil {
			return false
		}
		errs = append(errs, startupPreflightError{
			code:        code,
			err:         err,
			safeMessage: safeMessage,
			remediation: remediation,
		})
		return mutate
	}

	if strings.EqualFold(cfg.Database.Driver, "postgres") && strings.TrimSpace(cfg.Database.URL) == "" {
		if record("postgres_url_missing",
			fmt.Errorf("server.database.driver=postgres requires a non-empty server.database.url"),
			"server.database.driver=postgres requires a non-empty server.database.url",
			"set server.database.url or SCION_SERVER_DATABASE_URL") {
			return errs
		}
	}
	normalized, err := config.ValidateAgentEndpoint(cfg.Hub.AgentEndpoint)
	if record("agent_endpoint", err, "server.hub.agent_endpoint is invalid", "fix server.hub.agent_endpoint") {
		return errs
	}
	if err == nil && mutate {
		cfg.Hub.AgentEndpoint = normalized
	}
	agentEndpointForCheck := cfg.Hub.AgentEndpoint
	if err == nil {
		agentEndpointForCheck = normalized
	}

	internalURL, err := config.ValidateHubInternalURL(cfg.Hub.InternalURL)
	if record("hub_internal_url", err, "server.hub.internal_url is invalid", "fix server.hub.internal_url") {
		return errs
	}
	if err == nil && mutate {
		cfg.Hub.InternalURL = internalURL
	}

	publicIngressURL, err := config.ValidatePublicIngressURL(cfg.Hub.PublicIngress.URL)
	if record("public_ingress_url", err, config.HubPublicIngressURLKey+" is invalid", "fix "+config.HubPublicIngressURLKey) {
		return errs
	}
	if err == nil && mutate {
		cfg.Hub.PublicIngress.URL = publicIngressURL
	}
	publicIngressForCheck := cfg.Hub.PublicIngress.URL
	if err == nil {
		publicIngressForCheck = publicIngressURL
	}

	if record("public_ingress_categories", config.ValidatePublicIngressDisabledCategories(cfg.Hub.PublicIngress.DisabledCategories),
		"server.hub.public_ingress.disabled_categories is invalid",
		"fix server.hub.public_ingress.disabled_categories") {
		return errs
	}
	if publicIngressForCheck != "" {
		if config.ContentURLSameHost(publicIngressForCheck, cfg.Hub.Endpoint) {
			if record("public_ingress_host",
				fmt.Errorf("%s: must not share a host name with %s", config.HubPublicIngressURLKey, config.PublicURLKey),
				config.HubPublicIngressURLKey+" must not share a host name with "+config.PublicURLKey,
				"configure distinct host names for "+config.HubPublicIngressURLKey+" and "+config.PublicURLKey) {
				return errs
			}
		}
		if config.ContentURLSameHost(publicIngressForCheck, cfg.Hub.ContentURL) {
			if record("public_ingress_host",
				fmt.Errorf("%s: must not share a host name with %s", config.HubPublicIngressURLKey, config.ContentURLKey),
				config.HubPublicIngressURLKey+" must not share a host name with "+config.ContentURLKey,
				"configure distinct host names for "+config.HubPublicIngressURLKey+" and "+config.ContentURLKey) {
				return errs
			}
		}
		if config.ContentURLSameHost(publicIngressForCheck, agentEndpointForCheck) {
			if record("public_ingress_host",
				fmt.Errorf("%s: must not share a host name with server.hub.agent_endpoint", config.HubPublicIngressURLKey),
				config.HubPublicIngressURLKey+" must not share a host name with server.hub.agent_endpoint",
				"configure distinct host names for "+config.HubPublicIngressURLKey+" and server.hub.agent_endpoint") {
				return errs
			}
		}
	}

	allowedImportSources, err := config.NormalizeAllowedImportSources(cfg.Hub.AllowedImportSources)
	if record("allowed_import_sources", err, "server.hub.allowed_import_sources is invalid", "fix server.hub.allowed_import_sources") {
		return errs
	}
	if err == nil && mutate {
		cfg.Hub.AllowedImportSources = allowedImportSources
	}

	allowedCloneHosts, err := config.NormalizeAllowedCloneHosts(cfg.Hub.AllowedCloneHosts)
	if record("allowed_clone_hosts", err, "server.hub.allowed_clone_hosts is invalid", "fix server.hub.allowed_clone_hosts") {
		return errs
	}
	if err == nil && mutate {
		cfg.Hub.AllowedCloneHosts = allowedCloneHosts
	}

	if record("conduit_config", cfg.Hub.Conduit.Validate(), "server.hub.conduit configuration is invalid", "fix server.hub.conduit settings") {
		return errs
	}
	if logWarnings {
		warnConduitTargetStreamDeadlines(cfg.Hub.Conduit)
	}
	if record("port_proxy_config", cfg.Hub.PortProxy.Validate(), "server.hub.port_proxy configuration is invalid", "fix server.hub.port_proxy settings") {
		return errs
	}
	if record("system_one_config", cfg.Hub.SystemOne.Validate(), "server.hub.system_one configuration is invalid", "fix server.hub.system_one settings") {
		return errs
	}
	if record("schedules_config", cfg.Hub.Schedules.Validate(), "server.hub.schedules configuration is invalid", "fix server.hub.schedules settings") {
		return errs
	}
	if record("default_message_mode", config.ValidateDefaultMessageMode(cfg.Hub.DefaultMessageMode), "server.hub.default_message_mode is invalid", "fix server.hub.default_message_mode") {
		return errs
	}
	if digestsFile := resolveImageDigestsFile(cfg); digestsFile != "" {
		_, err := versionskew.LoadDigestManifest(digestsFile)
		if record("image_digests_file", err, "image digest manifest is invalid", "fix SCION_IMAGE_DIGESTS_FILE or server.hub.image_digests_file") {
			return errs
		}
	}
	if record("uploads_config", cfg.Hub.Uploads.Validate(), "server.hub.uploads configuration is invalid", "fix server.hub.uploads settings") {
		return errs
	}
	if record("project_bundles_config", cfg.Hub.ProjectBundles.Validate(), "server.hub.project_bundles configuration is invalid", "fix server.hub.project_bundles settings") {
		return errs
	}
	if record("long_lived_request", validateLongLivedRequestSettings(cfg), "long-lived request timeout configuration is invalid", "fix server.hub.platform_request_timeout") {
		return errs
	}
	if logWarnings {
		warnUndeclaredPlatformTimeout(cfg, os.Getenv, nil)
	}
	if record("relay_config", cfg.Relay.Validate(), "server.relay configuration is invalid", "fix server.relay settings") {
		return errs
	}
	if record("conduit_peer_secret", validateConduitPeerSecret(cfg.Hub.Conduit, false, sessionSecret, signingRing),
		"server.hub.conduit.peer_secret is invalid",
		"fix server.hub.conduit.peer_secret so it meets length and separation requirements") {
		return errs
	}
	if _, err := hub.ParseAgentRunScope(cfg.Auth.AgentRunScope, cfg.Auth.AgentRunScopeLegacyUntil); record("agent_run_scope", err, "server.auth.agent_run_scope is invalid", "fix server.auth.agent_run_scope") {
		return errs
	}
	// server.trusted_proxies decides whose X-Forwarded-Proto the hub-broker
	// transport policy trusts; an invalid or catch-all entry refuses
	// startup instead of being dropped.
	if _, err := config.ParseTrustedProxies(cfg.TrustedProxies); err != nil {
		if record("trusted_proxies", fmt.Errorf("refusing to start the hub: %w", err),
			"server.trusted_proxies contains an invalid or disallowed entry",
			"fix server.trusted_proxies") {
			return errs
		}
	}
	return errs
}

// portProxyResponseHeaderTimeoutSetting returns the configured bound on
// the wait for an agent port's response headers (default 60s).
// validateServerPreflight has already rejected a malformed or
// out-of-range value.
func portProxyResponseHeaderTimeoutSetting(cfg *config.GlobalConfig) time.Duration {
	d, err := cfg.Hub.PortProxy.ResponseHeaderTimeoutDuration()
	if err != nil {
		return config.PortProxyDefaultResponseHeaderTimeout
	}
	return d
}

// portViewTTLSetting returns the configured lifetime of a page view link
// (default 2h). validateServerPreflight has already rejected a malformed
// or out-of-range value.
func portViewTTLSetting(cfg *config.GlobalConfig) time.Duration {
	d, err := cfg.Hub.PortProxy.ViewTTLDuration()
	if err != nil {
		return config.PortProxyDefaultViewTTL
	}
	return d
}

// agentRunScopeSetting returns the parsed agent run-scope setting.
// validateServerPreflight has already rejected an invalid value, so an
// error here falls back to the default (off).
func agentRunScopeSetting(cfg *config.GlobalConfig) hub.AgentRunScope {
	s, err := hub.ParseAgentRunScope(cfg.Auth.AgentRunScope, cfg.Auth.AgentRunScopeLegacyUntil)
	if err != nil {
		return hub.AgentRunScope{}
	}
	return s
}

// isSupportedIAPAudience returns true when audience is a recognised IAP
// audience path.  Two formats are accepted:
//
//   - Cloud Run:  /projects/<number>/locations/<region>/services/<service>
//   - GCLB:       /projects/<number>/global/backendServices/<id>
//
// Everything else is rejected (fail-closed).
func isSupportedIAPAudience(audience string) bool {
	parts := strings.Split(strings.TrimSpace(audience), "/")
	// Cloud Run format: 7 parts ["", "projects", <n>, "locations", <r>, "services", <s>]
	if len(parts) == 7 &&
		parts[0] == "" &&
		parts[1] == "projects" && parts[2] != "" &&
		parts[3] == "locations" && parts[4] != "" &&
		parts[5] == "services" && parts[6] != "" {
		return true
	}
	// GCLB backend-service format: 6 parts ["", "projects", <n>, "global", "backendServices", <id>]
	if len(parts) == 6 &&
		parts[0] == "" &&
		parts[1] == "projects" && parts[2] != "" &&
		parts[3] == "global" &&
		parts[4] == "backendServices" && parts[5] != "" {
		return true
	}
	return false
}

// isLikelyPlaceholderAudience returns true when a GCLB audience looks
// synthetic — e.g. all-zero project numbers, backend-service ID "0", or other
// patterns that indicate a bootstrap placeholder rather than a real
// backend-service audience.
//
// Only the GCLB format is inspected.  Cloud Run audiences are knowable before
// the first deploy, so they never need a placeholder.
func isLikelyPlaceholderAudience(audience string) bool {
	parts := strings.Split(strings.TrimSpace(audience), "/")
	if len(parts) != 6 || parts[4] != "backendServices" {
		return false
	}
	projectNumber := parts[2]
	backendServiceID := parts[5]

	// Backend-service ID "0" (or any all-zeros string) is the canonical placeholder.
	if backendServiceID != "" && strings.Trim(backendServiceID, "0") == "" {
		return true
	}
	// An all-zeros project number (any length) is synthetic.
	if projectNumber != "" && strings.Trim(projectNumber, "0") == "" {
		return true
	}
	// Well-known dummy project numbers.
	if projectNumber == "123456789" {
		return true
	}
	return false
}

// checkServerPorts checks that required server ports are available.
func checkServerPorts(cfg *config.GlobalConfig) error {
	if enableHub && !enableWeb {
		status := checkPort(cfg.Hub.Host, cfg.Hub.Port)
		if status.inUse {
			if status.isScionServer {
				return fmt.Errorf("a scion server is already running on port %d\nUse 'scion server status' to check or 'scion server stop' to stop it", cfg.Hub.Port)
			}
			return fmt.Errorf("hub port %d is already in use by another process", cfg.Hub.Port)
		}
	}
	if cfg.RuntimeBroker.Enabled {
		if err := checkBrokerPort(cfg); err != nil {
			return err
		}
	}
	if enableWeb {
		webHost := cfg.Hub.Host
		if webHost == "" {
			webHost = "0.0.0.0"
		}
		status := checkPort(webHost, webPort)
		if status.inUse {
			if status.isScionServer {
				return fmt.Errorf("a scion server is already running on port %d\nUse 'scion server status' to check or 'scion server stop' to stop it", webPort)
			}
			return fmt.Errorf("web frontend port %d is already in use by another process", webPort)
		}
	}
	if cfg.MCP.Enabled {
		mcpHost := cfg.MCP.Host
		if mcpHost == "" {
			mcpHost = cfg.Hub.Host
		}
		if mcpHost == "" {
			mcpHost = "0.0.0.0"
		}
		mcpPort := cfg.MCP.Port
		if mcpPort == 0 {
			mcpPort = mcpserver.DefaultPort
		}
		status := checkPort(mcpHost, mcpPort)
		if status.inUse {
			if status.isScionServer {
				return fmt.Errorf("a scion server is already running on port %d\nUse 'scion server status' to check or 'scion server stop' to stop it", mcpPort)
			}
			return fmt.Errorf("MCP server port %d is already in use by another process", mcpPort)
		}
	}
	return nil
}

// standaloneMCPStartupConfig holds the validated Hub endpoint and the
// process-level transport auth source resolved once at startup for standalone
// MCP mode so startStandaloneMCPServer does not re-resolve it.
type standaloneMCPStartupConfig struct {
	hubEndpoint       string
	transportAuthSrc  transportauth.TokenSource
	transportAuthMode transportauth.HeaderMode
}

// resolveStandaloneMCPStartup validates MCP listener configuration at startup
// and, in standalone mode (without --enable-hub), resolves the process-level
// transport auth source once. In embedded mode (--enable-hub),
// server.mcp.hub_endpoint is ignored and nil is returned.
func resolveStandaloneMCPStartup(cfg *config.GlobalConfig, hubEnabled bool) (*standaloneMCPStartupConfig, error) {
	if cfg == nil || !cfg.MCP.Enabled || hubEnabled {
		return nil, nil
	}
	rawEndpoint := strings.TrimSpace(cfg.MCP.HubEndpoint)
	if rawEndpoint == "" {
		return nil, fmt.Errorf("--enable-mcp (server.mcp.enabled) without --enable-hub requires %s", config.MCPHubEndpointKey)
	}
	hubEndpoint, err := config.ValidateMCPHubEndpoint(rawEndpoint)
	if err != nil {
		return nil, err
	}
	taSrc, taMode, err := mcpserver.ResolveStandaloneTransportAuth()
	if err != nil {
		return nil, err
	}
	return &standaloneMCPStartupConfig{
		hubEndpoint:       hubEndpoint,
		transportAuthSrc:  taSrc,
		transportAuthMode: taMode,
	}, nil
}

// validateMCPStartup validates MCP listener configuration at startup.
func validateMCPStartup(cfg *config.GlobalConfig, hubEnabled bool) error {
	_, err := resolveStandaloneMCPStartup(cfg, hubEnabled)
	return err
}

// applyStartupMCPLayer1 applies the merged DB > bootstrap Layer-1 MCP listener
// settings from the initial OperationalSettings snapshot onto cfg.MCP before
// launching the embedded MCP listener. Because snap already merges DB over
// bootstrap (settings.yaml), every Layer-1 field is assigned unconditionally so
// clearing a value in DB overrides a non-empty file value. An explicit
// --enable-mcp CLI flag retains precedence over the stored enabled boolean.
func applyStartupMCPLayer1(cfg *config.GlobalConfig, snap hub.Layer1Snapshot, enableMCPFlagSet bool) {
	if cfg == nil {
		return
	}
	if !enableMCPFlagSet {
		if snap.MCPEnabled != nil {
			cfg.MCP.Enabled = *snap.MCPEnabled
		} else {
			cfg.MCP.Enabled = false
		}
	}
	cfg.MCP.Path = snap.MCPPath
	cfg.MCP.PublicURL = snap.MCPPublicURL
	cfg.MCP.AllowedOrigins = append([]string(nil), snap.MCPAllowedOrigins...)
	if snap.MCPMaxStreamsPerPrincipal != nil {
		cfg.MCP.MaxStreamsPerPrincipal = *snap.MCPMaxStreamsPerPrincipal
	} else {
		cfg.MCP.MaxStreamsPerPrincipal = 0
	}
	if snap.MCPStreamWait == "" {
		cfg.MCP.StreamWait = 0
	} else if d, err := time.ParseDuration(snap.MCPStreamWait); err == nil && d > 0 && d <= config.MaxMCPStreamWait {
		cfg.MCP.StreamWait = d
	}
}

func mcpListenParams(cfg *config.GlobalConfig) (host string, port int, path string) {
	host = cfg.MCP.Host
	if host == "" {
		host = cfg.Hub.Host
	}
	port = cfg.MCP.Port
	if port == 0 {
		port = mcpserver.DefaultPort
	}
	path = cfg.MCP.Path
	if path == "" {
		path = mcpserver.DefaultPath
	}
	return host, port, path
}

func launchMCPServer(
	ctx context.Context,
	shutdownSeq *serverShutdownSequence,
	httpDrainCtx func(context.Context) (context.Context, context.CancelFunc),
	mcpStop *embeddedMCPStop,
	cfg *config.GlobalConfig,
	backend mcpserver.HubBackend,
	healthProbe func(context.Context) error,
	hubEndpoint string,
	webBaseURL string,
	wg *sync.WaitGroup,
	errCh chan<- error,
) error {
	mcpHost, mcpPort, mcpPath := mcpListenParams(cfg)
	mcpPublicURL := cfg.MCP.PublicURL
	if hubEndpoint != "" {
		if envPublicURL := strings.TrimSpace(os.Getenv(mcpPublicURLEnvVar)); envPublicURL != "" {
			mcpPublicURL = envPublicURL
		}
	}
	ver := version.Short()

	// Wire the configured OTel MeterProvider into both embedded and standalone
	// MCP listeners so pre-dispatch front-door refusal counters export when
	// metrics are enabled. When metrics export is off (including standalone
	// mode without a Hub meter provider), lifecycleMeterProvider is nil and
	// mcpserver falls back to a no-op OTel provider while keeping exact
	// in-process counts and sanitized rate-limited logs.
	mcpSrv, err := mcpserver.New(mcpserver.Options{
		Host:                   mcpHost,
		Port:                   mcpPort,
		Path:                   mcpPath,
		PublicURL:              mcpPublicURL,
		WebBaseURL:             webBaseURL,
		AllowedOrigins:         cfg.MCP.AllowedOrigins,
		MaxStreamsPerPrincipal: cfg.MCP.MaxStreamsPerPrincipal,
		StreamWait:             cfg.MCP.StreamWait,
		ShutdownContext:        httpDrainCtx,
		Version:                ver,
		Backend:                backend,
		HubHealthProbe:         healthProbe,
		Logger:                 slog.Default().With("component", "mcp"),
		MeterProvider:          lifecycleMeterProvider,
	})
	if err != nil {
		return fmt.Errorf("initializing MCP server: %w", err)
	}

	shutdownSeq.addStep(shutdownPhaseMark, mcpSrv.BeginShutdown)

	modeLabel := "MCP server"
	extra := ""
	if hubEndpoint != "" {
		modeLabel = "standalone MCP server"
		extra = fmt.Sprintf(", hub_endpoint=%s", hubEndpoint)
	}
	if mcpPublicURL != "" {
		log.Printf("Starting %s on %s:%d (path=%s%s, public_url=%s)", modeLabel, mcpHost, mcpPort, mcpPath, extra, mcpPublicURL)
	} else {
		log.Printf("Starting %s on %s:%d (path=%s%s)", modeLabel, mcpHost, mcpPort, mcpPath, extra)
	}

	if mcpStop != nil {
		mcpStop.markStarted()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if mcpStop != nil {
			defer mcpStop.markStopped()
		}
		if err := mcpSrv.Start(ctx); err != nil {
			errCh <- fmt.Errorf("mcp server error: %w", err)
		}
	}()
	return nil
}

// startEmbeddedMCPServer builds and starts the embedded MCP HTTP listener
// backed by an in-process RoundTripper into hubSrv.Handler(), registering its
// BeginShutdown hook in shutdownPhaseMark and draining within httpDrainCtx
// before Hub teardown completes.
func startEmbeddedMCPServer(
	ctx context.Context,
	shutdownSeq *serverShutdownSequence,
	httpDrainCtx func(context.Context) (context.Context, context.CancelFunc),
	mcpStop *embeddedMCPStop,
	cfg *config.GlobalConfig,
	hubSrv *hub.Server,
	wg *sync.WaitGroup,
	errCh chan<- error,
) error {
	if cfg == nil || !cfg.MCP.Enabled {
		return nil
	}
	backend := mcpserver.NewBackend(mcpserver.BackendOptions{
		HubBaseURL: "http://in-process",
		Transport: &mcpserver.InProcessTransport{
			Handler: hubSrv.Handler(),
		},
		Version: version.Short(),
		ExperimentChecker: func(_ context.Context, _ mcpserver.Credential, name string) (bool, error) {
			return hubSrv.ExperimentEnabled(name), nil
		},
		DisableTransportAuth: true,
	})
	var webBaseURL string
	if hubSrv != nil {
		webBaseURL = hubSrv.HubEndpoints().Public
	}
	return launchMCPServer(ctx, shutdownSeq, httpDrainCtx, mcpStop, cfg, backend, nil, "", webBaseURL, wg, errCh)
}

// startStandaloneMCPServer builds and starts the standalone MCP HTTP listener
// backed by a network RoundTripper pointing at server.mcp.hub_endpoint, with
// a single shared transportauth.TokenSource (for SCION_TRANSPORT_MODE=iap|
// cloudrun_invoker), cached remote experiment probing, and Hub /healthz
// readiness monitoring.
func startStandaloneMCPServer(
	ctx context.Context,
	shutdownSeq *serverShutdownSequence,
	httpDrainCtx func(context.Context) (context.Context, context.CancelFunc),
	cfg *config.GlobalConfig,
	startupCfg *standaloneMCPStartupConfig,
	wg *sync.WaitGroup,
	errCh chan<- error,
) error {
	if cfg == nil || !cfg.MCP.Enabled {
		return nil
	}
	if startupCfg == nil {
		var err error
		startupCfg, err = resolveStandaloneMCPStartup(cfg, false)
		if err != nil {
			return err
		}
	}
	warnIfPlaintextNonLoopbackHubEndpoint(startupCfg.hubEndpoint, log.Printf)

	backendOpts := mcpserver.BackendOptions{
		HubBaseURL:           startupCfg.hubEndpoint,
		Version:              version.Short(),
		DisableTransportAuth: false,
		TransportAuthSource:  startupCfg.transportAuthSrc,
		TransportAuthMode:    startupCfg.transportAuthMode,
	}
	return launchMCPServer(ctx, shutdownSeq, httpDrainCtx, nil, cfg, mcpserver.NewBackend(backendOpts), mcpserver.NewHubHealthProbe(backendOpts), startupCfg.hubEndpoint, "", wg, errCh)
}

// isNonLoopbackHTTPURL reports whether rawURL uses plaintext http:// to a
// non-loopback host.
func isNonLoopbackHTTPURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" || strings.EqualFold(host, "localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return false
	}
	return true
}

func warnIfPlaintextNonLoopbackHubEndpoint(hubEndpoint string, warnf func(string, ...any)) {
	if warnf != nil && isNonLoopbackHTTPURL(hubEndpoint) {
		warnf("WARNING: standalone MCP %s %q uses plaintext http:// to a non-loopback host; caller credentials will be sent unencrypted unless protected by a service mesh or mTLS", config.MCPHubEndpointKey, hubEndpoint)
	}
}

// checkBrokerPort checks that the runtime broker's port is free.
func checkBrokerPort(cfg *config.GlobalConfig) error {
	status := checkPort(cfg.RuntimeBroker.Host, cfg.RuntimeBroker.Port)
	if status.inUse {
		if status.isScionServer {
			return fmt.Errorf("a scion server is already running on port %d\nUse 'scion server status' to check or 'scion server stop' to stop it", cfg.RuntimeBroker.Port)
		}
		return fmt.Errorf("runtime broker port %d is already in use by another process", cfg.RuntimeBroker.Port)
	}
	return nil
}

// initStore initializes the database store. The provided context is used for
// schema migration and the initial health-check ping so that a Ctrl+C during
// startup cancels those operations gracefully.
func initStore(ctx context.Context, cfg *config.GlobalConfig) (store.Store, *ent.Client, error) {
	connMaxLifetime, err := cfg.Database.ConnMaxLifetimeDuration()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid database pool config: %w", err)
	}
	connMaxIdleTime, err := cfg.Database.ConnMaxIdleTimeDuration()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid database pool config: %w", err)
	}

	// The connection pool config is shared across backends. For SQLite,
	// MaxOpenConns is forced to 1 by applyDatabasePoolDefaults to serialize
	// writes; for Postgres it carries the larger pool sizing (default 10/5/30m
	// lifetime, 5m idle) since Postgres handles concurrent connections natively.
	pool := entc.PoolConfig{
		MaxOpenConns:    cfg.Database.MaxOpenConns,
		MaxIdleConns:    cfg.Database.MaxIdleConns,
		ConnMaxLifetime: connMaxLifetime,
		ConnMaxIdleTime: connMaxIdleTime,
	}
	diag, err := txDiagConfig(cfg.Database.TxDiagnostics)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid database config: %w", err)
	}
	pool.Diag = diag

	var entClient *ent.Client
	switch cfg.Database.Driver {
	case "sqlite":
		// Migration α: upgrade a legacy raw-SQL hub.db (the former
		// pkg/store/sqlite schema) to the consolidated Ent schema before opening
		// it. Detection is conservative and the whole step is a no-op for an
		// already-Ent file, so it is safe to run on every boot.
		if err := maybeMigrateLegacySQLite(ctx, cfg.Database.URL); err != nil {
			return nil, nil, err
		}

		// All Hub state lives in a single Ent-backed SQLite database.
		// Guard against a double "file:" prefix when the operator already
		// supplies "file:/path/hub.db" in their config.
		sqliteDSN := cfg.Database.URL
		if !strings.HasPrefix(sqliteDSN, "file:") {
			sqliteDSN = "file:" + sqliteDSN
		}
		if !strings.Contains(sqliteDSN, "?") {
			sqliteDSN += "?cache=shared"
		} else if !strings.Contains(sqliteDSN, "cache=") {
			sqliteDSN += "&cache=shared"
		}
		entClient, err = entc.OpenSQLite(sqliteDSN, pool)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to open database: %w", err)
		}
	case "postgres":
		// Postgres uses the pgx stdlib driver. The URL is a standard
		// connection string (e.g. "postgres://user:pass@host:5432/db?sslmode=require").
		entClient, err = entc.OpenPostgres(cfg.Database.URL, pool)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to open database: %w", err)
		}
	default:
		return nil, nil, fmt.Errorf("unsupported database driver: %s", cfg.Database.Driver)
	}

	s := entadapter.NewCompositeStore(entClient)

	// Repair SQLite tables whose timestamps the driver cannot scan BEFORE
	// migrateStore: Migrate reads tables through ent and fails, fatally, on
	// such rows, so this cannot move into runBootDataMigrations. It uses raw
	// SQL only, snapshots the database before writing, and is a no-op on
	// Postgres and on a store with nothing to repair.
	snaps := &startupSnapshots{tsRepair: repairUnreadableTimestamps(ctx, s)}

	// On Postgres, refuse to migrate when the search_path would build a
	// fresh table set that shadows existing hub tables in a later schema,
	// unless server.database.allow_shadowed_schema is set. Only hub startup
	// enables this check.
	s.EnableSchemaShadowGuard(cfg.Database.AllowShadowedSchema)
	s.SetRelayRole(cfg.Database.RelayRole)

	// On SQLite, snapshot the database when the migration (after
	// PreMigrate) is about to apply declared ON DELETE actions to orphaned
	// rows. A snapshot that is needed but fails stops startup before the
	// reconcile changes any rows. The snapshot's path is recorded so the
	// prune below keeps it.
	s.SetBeforeFKReconcile(func(ctx context.Context, db *sql.DB, groups []entc.FKRepairGroup) error {
		return snapshotBeforeFKReconcileRecord(ctx, db, groups, snaps.recordFK)
	})

	// Migrate runs Ent's schema migration and seeds built-in maintenance
	// operations (parity with the former raw-SQL store). After it succeeds,
	// the repair snapshots unused for 7 days are removed; see
	// migrateThenPrune.
	if err := migrateThenPrune(ctx, s, func(ctx context.Context) error { return migrateStore(ctx, s) }, snaps); err != nil {
		_ = s.Close()
		return nil, nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	runBootDataMigrations(ctx, s)

	if err := s.Ping(ctx); err != nil {
		_ = s.Close()
		return nil, nil, fmt.Errorf("database ping failed: %w", err)
	}

	return s, entClient, nil
}

// txDiagConfig returns the transaction diagnostics config for the hub
// store's pool, or nil when tx_diagnostics.enabled is false (the pool then
// opens exactly as without diagnostics).
func txDiagConfig(c config.TxDiagnosticsConfig) (*txdiag.Config, error) {
	s, err := c.Settings()
	if err != nil {
		return nil, err
	}
	if !s.Enabled {
		return nil, nil
	}
	return &txdiag.Config{
		HoldWarnThreshold:     s.HoldWarnThreshold,
		LockWaitWarnThreshold: s.LockWaitWarnThreshold,
		WarnInterval:          s.WarnInterval,
		Logger:                logging.Subsystem("hub.db"),
	}, nil
}

// attachTxDiagRecorder hands the hub DB metrics recorder to the store's
// transaction diagnostics, when both exist. The Monitor itself is owned by
// the store's connection pool and closes with it.
func attachTxDiagRecorder(client *ent.Client, rec dbmetrics.Recorder) {
	mon, ok := entc.DiagMonitor(client)
	if !ok {
		return
	}
	if tr, ok := rec.(txdiag.Recorder); ok {
		mon.SetRecorder(tr)
	}
}

// migrateStore runs the schema migration and seed data. On Postgres it is
// serialized across Hub replicas by the store.LockSchemaMigration advisory
// lock; see CompositeStore.MigrateWithSchemaLock, which owns the locked path
// so its Postgres integration test exercises the same code
// (ptone/scion#1078).
func migrateStore(ctx context.Context, s *entadapter.CompositeStore) error {
	return s.MigrateWithSchemaLock(ctx)
}

// runWithAdvisoryLock runs fn under a TryAdvisoryLock if the store implements
// AdvisoryLocker. On non-Postgres backends (SQLite) or when the store is nil,
// fn runs unconditionally — single-writer backends don't need coordination.
// This is the generic helper for boot-time migrations that must not race
// across replicas (audit finding C6).
//
// When the lock is held by another replica, fn is silently skipped. This is
// safe because all guarded boot migrations are idempotent: each one checks
// whether its work has already been done (e.g. MigrateStorageOnFirstBoot
// checks for existing namespaced objects, BootstrapBundledResources uses
// per-resource OverwritePolicy checks, secretmigration.MigratePluginSecrets
// checks for existing secret values)
// and no-ops if so. The winning replica does the work; the others skip it
// here and will see the completed state on their next access. Exception:
// the workstation resource bootstrap imports per-replica disk content; see
// bootstrapWorkstationResources.
func runWithAdvisoryLock(ctx context.Context, s store.Store, key store.AdvisoryLockKey, label string, fn func()) {
	if s == nil {
		fn()
		return
	}
	locker, ok := s.(store.AdvisoryLocker)
	if !ok {
		fn()
		return
	}
	acquired, release, err := locker.TryAdvisoryLock(ctx, key)
	if err != nil {
		slog.Error("Failed to acquire advisory lock", "label", label, "error", err)
		return
	}
	if !acquired {
		// release is safe to call even when not acquired (per AdvisoryLocker
		// contract), but we call it here explicitly before returning.
		_ = release()
		slog.Info("Advisory lock held by another replica, skipping", "label", label)
		return
	}
	defer func() { _ = release() }()
	fn()
}

// workstationResourceBootstrapper is the subset of *hub.Server used by the
// workstation (non-hosted) resource bootstrap; an interface so the lock
// routing can be unit-tested without a full hub.
type workstationResourceBootstrapper interface {
	BootstrapTemplatesFromDir(ctx context.Context, dir string) error
	BootstrapHarnessConfigsFromDir(ctx context.Context, dir string) error
}

// bootstrapWorkstationResources imports templates and harness-configs from
// the local ~/.scion directories into the hub (non-hosted mode). Both imports
// run under one advisory lock (ptone/scion#1079): ResourceStore.Bootstrap is
// GetBySlug-then-Create with no ErrAlreadyExists recovery, so two replicas
// sharing a Postgres store would race. The key is shared with the hosted
// bundled-resource bootstrap; the two branches are mutually exclusive.
//
// Caveats:
//   - In non-hosted mode each replica imports its OWN ~/.scion, so when the
//     lock is held the loser skips and the winner's disk content defines the
//     hub records.
//   - A lock-acquire error (Postgres only, e.g. pool exhaustion) skips the
//     import for this boot, logged at ERROR by runWithAdvisoryLock. Before
//     the lock the import always ran; this matches the hosted branch.
//   - On SQLite the lock is a no-op and both imports always run.
func bootstrapWorkstationResources(ctx context.Context, s store.Store, b workstationResourceBootstrapper, globalDir string) {
	runWithAdvisoryLock(ctx, s, store.LockBundledResources, "workstation resource bootstrap", func() {
		globalTemplatesDir := filepath.Join(globalDir, "templates")
		if err := b.BootstrapTemplatesFromDir(ctx, globalTemplatesDir); err != nil {
			log.Printf("Warning: template bootstrap failed: %v", err)
		}
		globalHarnessConfigsDir := filepath.Join(globalDir, "harness-configs")
		if err := b.BootstrapHarnessConfigsFromDir(ctx, globalHarnessConfigsDir); err != nil {
			log.Printf("Warning: harness config bootstrap failed: %v", err)
		}
	})
}

// maybeMigrateLegacySQLite detects a legacy raw-SQL hub.db at path and, unless
// the operator opted out with --no-auto-migrate, upgrades it in-process to the
// consolidated Ent schema (after taking an automatic backup). It is a no-op when
// the file is already the Ent schema, empty, or absent. The provided context
// allows the migration to be cancelled (e.g. Ctrl+C during first boot).
func maybeMigrateLegacySQLite(ctx context.Context, path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	legacy, err := entc.IsLegacyRawSQLSchema(path)
	if err != nil {
		return fmt.Errorf("detecting database schema: %w", err)
	}
	if !legacy {
		return nil
	}

	if noAutoMigrate {
		// The operator opted out, but the file is a legacy schema the Ent store
		// cannot open. Fail loudly with guidance rather than crash later.
		return fmt.Errorf("detected a legacy raw-SQL hub database at %s but --no-auto-migrate is set; "+
			"remove the flag to upgrade it in place (a backup is taken automatically), "+
			"or point --db at an already-migrated database", path)
	}

	log.Printf("Detected legacy raw-SQL hub database at %s. Backing up and migrating to the Ent schema...", path)
	report, err := entc.MigrateAlphaSQLite(ctx, path, entc.AlphaOptions{
		Logf: func(format string, args ...any) { log.Printf(format, args...) },
	})
	if err != nil {
		return fmt.Errorf("migrating legacy database (original left untouched): %w", err)
	}
	if report.Skipped {
		return nil
	}
	log.Printf("Migration α complete: %d tables, %d rows migrated. Backup: %s",
		len(report.Tables), report.TotalRows(), report.BackupPath)
	return nil
}

// initDevAuth initializes dev authentication and returns the token.
func initDevAuth(cfg *config.GlobalConfig, globalDir string) (string, error) {
	devAuthCfg := apiclient.DevAuthConfig{
		Enabled:   cfg.Auth.Enabled,
		Token:     cfg.Auth.Token,
		TokenFile: devTokenFilePath(cfg.Auth.TokenFile, globalDir),
	}

	devAuthToken, err := apiclient.InitDevAuth(devAuthCfg, globalDir)
	if err != nil {
		return "", fmt.Errorf("failed to initialize dev auth: %w", err)
	}

	_ = os.Setenv("SCION_DEV_TOKEN", devAuthToken)
	_ = os.Setenv("SCION_AUTH_TOKEN", devAuthToken)

	if cfg.Auth.Token != "" {
		// A token set in the settings has no file, so there is no command
		// to print: say where it is set, never its value.
		log.Printf("Developer token: %s", devTokenStartupHint(cfg, globalDir))
		log.Printf("To authenticate CLI commands, export that same value as SCION_DEV_TOKEN.")
	} else {
		log.Printf("To authenticate CLI commands, run:")
		log.Printf("  %s", devTokenStartupHint(cfg, globalDir))
	}

	return devAuthToken, nil
}

// logWorkstationReadyBanner logs the workstation-mode startup banner. The
// dev token line shows its file path, not its value.
func logWorkstationReadyBanner(cfg *config.GlobalConfig, globalDir string, webEnabled bool, port int, devAuthToken string) {
	log.Println("Scion server ready (workstation mode)")
	if webEnabled {
		displayHost := cfg.Hub.Host
		if displayHost == "0.0.0.0" || displayHost == "" {
			displayHost = "127.0.0.1"
		}
		log.Printf("Web UI: http://%s:%d", displayHost, port)
		if devAuthToken != "" {
			// The web UI signs a browser in only from a single-use link,
			// which is never written to this log.
			log.Printf("To sign in to the web UI, run: scion server open")
		}
	}
	if devAuthToken != "" {
		log.Printf("Developer token: %s", devTokenStartupHint(cfg, globalDir))
	}
}

// devTokenStartupHint returns what startup output shows for the dev token:
// the command that loads it from its file, so the output prints the dev
// token file path instead of its value. A token set directly in the server
// settings has no file, so the hint is a plain message naming where it is
// set (not a command).
func devTokenStartupHint(cfg *config.GlobalConfig, globalDir string) string {
	if cfg.Auth.Token != "" {
		return "set in the server settings (server.auth.dev_token, or the SCION_SERVER_AUTH_DEVTOKEN environment variable); the value is not printed"
	}
	return devTokenExportHint(devTokenFilePath(cfg.Auth.TokenFile, globalDir))
}

// devTokenFilePath returns the file the server keeps its dev token in: the
// configured token file, or <globalDir>/dev-token by default. A relative
// configured path is resolved against globalDir, so it names the same file
// however the server was started (foreground, background or --global) and
// whatever the working directory is.
func devTokenFilePath(configured, globalDir string) string {
	if configured == "" {
		return filepath.Join(globalDir, "dev-token")
	}
	if !filepath.IsAbs(configured) {
		return filepath.Join(globalDir, configured)
	}
	return configured
}

// devTokenExportHint returns the shell command that exports the dev token
// stored at path. The path is single-quoted, so it may contain spaces or
// shell metacharacters. The command substitution needs no outer double
// quotes (an assignment is not field-split), and leaving them out keeps the
// line free of characters the server's JSON log encoding would escape, so
// it can be copied from the log as is.
func devTokenExportHint(path string) string {
	return "export SCION_DEV_TOKEN=$(cat " + shellSingleQuote(path) + ")"
}

// shellSingleQuote quotes s for a POSIX shell: it is wrapped in single
// quotes, and each single quote inside it is written as an escaped quote
// between two quoted parts.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// loadServerSettings loads the settings the server's hub and broker use
// from the global settings directory only: the server never merges the
// settings of a project its working directory happens to be in. It falls
// back to empty settings (with a warning) when they fail to load. It also
// returns the default profile the broker reports on every heartbeat: the
// settings' active profile, or nil when they failed to load, so the
// heartbeat omits it and the hub keeps its value.
func loadServerSettings() (*config.Settings, *string) {
	var settings *config.Settings
	globalDir, err := config.GetGlobalDir()
	if err == nil {
		settings, err = config.LoadSettings(globalDir)
	}
	loaded := err == nil
	if err != nil {
		log.Printf("Warning: failed to load settings: %v", err)
		settings = &config.Settings{}
	}
	return settings, brokerHeartbeatDefaultProfile(settings, loaded)
}

// hubEndpointSource identifies which input resolveHubEndpointWithSource
// took the hub's public endpoint from. Callers that need to know whether
// the URL is really served by this host (rather than derived from IAP
// configuration) branch on it; the URL itself is the same either way.
type hubEndpointSource string

const (
	hubEndpointSourceNone           hubEndpointSource = ""
	hubEndpointSourceConfig         hubEndpointSource = "config"
	hubEndpointSourceBrokerSettings hubEndpointSource = "broker-settings"
	hubEndpointSourceBaseURLFlag    hubEndpointSource = "base-url-flag"
	hubEndpointSourceBaseURLEnv     hubEndpointSource = "base-url-env"
	hubEndpointSourceSettings       hubEndpointSource = "settings"
	// hubEndpointSourceIAPAudience means the URL was derived from the IAP
	// audience (a Cloud Run IAP front end). This host does not serve it,
	// so colocated agents must not be routed to it.
	hubEndpointSourceIAPAudience hubEndpointSource = "iap-audience"
	hubEndpointSourceLocalhost   hubEndpointSource = "localhost"
)

// operatorHubEndpoint is the hub's operator endpoint, as resolved by
// resolveHubEndpointWithSource, and where it came from. The settings
// database is never consulted for it (ptone/scion#3905).
type operatorHubEndpoint struct {
	URL    string
	Source hubEndpointSource
}

// sourceLabel names the source of the operator endpoint for logging and the
// admin settings view: "env", "flag" or "file" for an explicitly configured
// value, otherwise the fallback that produced it.
func (e operatorHubEndpoint) sourceLabel() string {
	switch e.Source {
	case hubEndpointSourceConfig:
		if os.Getenv(hubEndpointEnvVar) != "" {
			return "env"
		}
		return "file"
	case hubEndpointSourceBaseURLFlag:
		return "flag"
	case hubEndpointSourceBaseURLEnv:
		return "env"
	case hubEndpointSourceBrokerSettings, hubEndpointSourceSettings:
		return "settings"
	default:
		return string(e.Source)
	}
}

// hubEndpointEnvVar is the environment variable that sets
// server.hub.public_url (GlobalConfig hub.endpoint).
const hubEndpointEnvVar = "SCION_SERVER_HUB_ENDPOINT"

// mcpPublicURLEnvVar is the environment variable that sets
// server.mcp.public_url on DB-less standalone MCP processes (!hubEnabled).
const mcpPublicURLEnvVar = "SCION_SERVER_MCP_PUBLICURL"

// resolveHubEndpoints reads the server.hub.public_url saved in the settings
// database (hub processes only) and resolves the hub's endpoints from it and
// the operator endpoint (hub.ResolveHubEndpoints), logging the result.
func resolveHubEndpoints(ctx context.Context, s store.Store, operator operatorHubEndpoint) (hub.HubEndpoints, error) {
	base := hub.HubEndpoints{
		Operator:       operator.URL,
		OperatorSource: operator.sourceLabel(),
	}
	if !enableHub {
		base.Public, base.PublicSource = base.Operator, base.OperatorSource
		return base, nil
	}
	var dbValue string
	if st, ok := s.(store.HubSettingStore); ok {
		v, err := hub.StoredPublicURL(ctx, st)
		if err != nil {
			return hub.HubEndpoints{}, err
		}
		dbValue = v
	}
	return hub.ResolveHubEndpoints(base, dbValue, slog.Default()), nil
}

// effectiveHubEndpoint returns the hub endpoint in effect for the
// derivations made in this package (hub.HubEndpointForAgents decides), and
// the source to report for it. A value that differs from the operator
// endpoint came from the settings database and counts as explicitly
// configured.
func effectiveHubEndpoint(e hub.HubEndpoints, operatorSrc hubEndpointSource) (string, hubEndpointSource) {
	ep := e.For(hub.HubEndpointForAgents)
	if ep == e.Operator {
		return ep, operatorSrc
	}
	return ep, hubEndpointSourceConfig
}

// colocatedConduitHost returns the HTTP Host header value (host or host:port)
// of the Hub's configured Public or Operator endpoint for a co-located broker
// dialing the local Hub's Conduit WebSocket endpoint over loopback. In
// external relay mode, the Hub's Conduit ingress proxy forwards Host verbatim
// to the relay, whose admission checks req.Host against HubEndpoints().Public
// and HubEndpoints().Operator (design §3.9). Returns "" when neither endpoint
// has a usable host.
func colocatedConduitHost(eps hub.HubEndpoints) string {
	for _, ep := range []string{eps.Public, eps.Operator} {
		ep = strings.TrimSpace(ep)
		if ep == "" {
			continue
		}
		u, err := url.Parse(ep)
		if err != nil || u.Hostname() == "" {
			continue
		}
		return u.Host
	}
	return ""
}

// resolveHubEndpoint determines the Hub's public endpoint URL.
func resolveHubEndpoint(cfg *config.GlobalConfig, brokerSettings *config.Settings) string {
	endpoint, _ := resolveHubEndpointWithSource(cfg, brokerSettings)
	return endpoint
}

// serverConfiguredHubEndpoint is the server's own explicit
// server.hub.endpoint (SCION_SERVER_HUB_ENDPOINT when set), as loaded, with
// no derivation; "" for a nil config. Code outside the server's files reads
// the server's configured endpoint through it.
func serverConfiguredHubEndpoint(cfg *config.GlobalConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.Hub.Endpoint
}

// resolveHubEndpointWithSource determines the Hub's public endpoint URL and
// reports which input it came from.
func resolveHubEndpointWithSource(cfg *config.GlobalConfig, brokerSettings *config.Settings) (string, hubEndpointSource) {
	return resolveHubEndpointFrom(cfg, currentServerEndpointMode(), brokerSettings.GetHubEndpoint(), log.Printf)
}

// serverEndpointMode is the part of the server's mode that decides how its
// hub endpoints resolve. currentServerEndpointMode fills it from the
// 'server start' flags; 'scion doctor' builds it without them.
type serverEndpointMode struct {
	hubEnabled    bool
	brokerEnabled bool
	webEnabled    bool
	hosted        bool
	webPort       int
	baseURLFlag   string // --base-url
	debug         bool
}

// currentServerEndpointMode returns the mode of the running 'server start'.
func currentServerEndpointMode() serverEndpointMode {
	return serverEndpointMode{
		hubEnabled:    enableHub,
		brokerEnabled: enableRuntimeBroker,
		webEnabled:    enableWeb,
		hosted:        hostedMode,
		webPort:       webPort,
		baseURLFlag:   webBaseURL,
		debug:         enableDebug,
	}
}

// hubListenPort is the port the hub is served on in mode m: the web port
// when the web frontend is enabled, else the hub's own port, and 0 when the
// hub is not enabled. See resolveHubListenPort.
func (m serverEndpointMode) hubListenPort(cfg *config.GlobalConfig) int {
	if !m.hubEnabled {
		return 0
	}
	if m.webEnabled {
		return m.webPort
	}
	return cfg.Hub.Port
}

// resolveHubEndpointFrom is resolveHubEndpointWithSource for an explicit
// mode. legacyEndpoint is the settings hub.endpoint (which koanf also fills
// from SCION_HUB_ENDPOINT); passing "" resolves as if that fallback were
// gone. logf receives the resolution log lines; nil discards them.
//
// With the hub enabled the order is flag, then environment, then file
// (ptone/scion#5362): --base-url, SCION_SERVER_HUB_ENDPOINT,
// SCION_SERVER_BASE_URL, server.hub.public_url from settings.yaml, then the
// fallbacks. cfg.Hub.Endpoint holds SCION_SERVER_HUB_ENDPOINT when it is set
// (applied over the file value when the config loads), so the environment
// check reads the variable and takes the value from cfg. A server that runs
// only the Runtime Broker takes SCION_SERVER_HUB_ENDPOINT, then
// cfg.Hub.Endpoint, then legacyEndpoint.
func resolveHubEndpointFrom(cfg *config.GlobalConfig, m serverEndpointMode, legacyEndpoint string, logf func(string, ...any)) (string, hubEndpointSource) {
	if logf == nil {
		logf = func(string, ...any) {}
	}

	if !m.hubEnabled {
		if ep := os.Getenv(hubEndpointEnvVar); ep != "" {
			return ep, hubEndpointSourceConfig
		}
		if cfg.Hub.Endpoint != "" {
			return cfg.Hub.Endpoint, hubEndpointSourceConfig
		}
		hubEndpoint := legacyEndpoint
		if hubEndpoint != "" && m.debug {
			logf("Hub endpoint resolved from settings: %s", hubEndpoint)
		}
		if hubEndpoint == "" {
			return "", hubEndpointSourceNone
		}
		return hubEndpoint, hubEndpointSourceBrokerSettings
	}

	if m.baseURLFlag != "" {
		hubEndpoint := strings.TrimRight(m.baseURLFlag, "/")
		if m.debug {
			logf("Hub endpoint resolved from --base-url flag: %s", hubEndpoint)
		}
		return hubEndpoint, hubEndpointSourceBaseURLFlag
	}

	if baseURL := os.Getenv("SCION_SERVER_BASE_URL"); baseURL != "" {
		hubEndpoint := strings.TrimRight(baseURL, "/")
		if m.debug {
			logf("Hub endpoint resolved from SCION_SERVER_BASE_URL: %s", hubEndpoint)
		}
		return hubEndpoint, hubEndpointSourceBaseURLEnv
	}

	if cfg.Hub.Endpoint != "" {
		return cfg.Hub.Endpoint, hubEndpointSourceConfig
	}

	// Check settings (e.g. SCION_HUB_ENDPOINT env var) before falling back
	// to localhost. On combo servers the settings-level endpoint is typically
	// the public URL and should be used for agent dispatch.
	if hubEndpoint := legacyEndpoint; hubEndpoint != "" {
		if m.debug {
			logf("Hub endpoint resolved from settings (SCION_HUB_ENDPOINT): %s", hubEndpoint)
		}
		return hubEndpoint, hubEndpointSourceSettings
	}

	// In hosted mode with IAP authentication, derive the Cloud Run URL from
	// the IAP audience. This prevents the localhost:8080 fallback which is
	// unreachable from GKE-dispatched agents. GCLB/GKE audiences carry no
	// routing information and cannot be converted to a URL, so they fall
	// through to the HA warning below.
	if m.hosted && cfg.Auth.Proxy != nil && cfg.Auth.Proxy.IAP != nil && cfg.Auth.Proxy.IAP.Audience != "" {
		if cloudRunURL := iapAudienceToCloudRunURL(cfg.Auth.Proxy.IAP.Audience); cloudRunURL != "" {
			logf("Hub endpoint derived from IAP audience: %s", cloudRunURL)
			return cloudRunURL, hubEndpointSourceIAPAudience
		}
	}

	hubEndpoint := fmt.Sprintf("http://localhost:%d", m.hubListenPort(cfg))
	// Any hosted multi-instance deployment reaching this fallback has no
	// usable public URL: dispatched agents would resolve the loopback address
	// inside their own container. This is not specific to IAP — a GCLB
	// audience cannot be converted to a URL, and a hub doing its own
	// OAuth/OIDC has no audience to derive one from at all.
	if m.hosted && m.hubEnabled && isHADeployment(cfg) {
		logf("Warning: hosted HA deployment has no explicit hub base URL; falling back to %s, which is unreachable from dispatched agents. Set SCION_SERVER_BASE_URL or server.hub.public_url.", hubEndpoint)
	}
	if m.debug {
		logf("Auto-computed hub endpoint for combo mode: %s", hubEndpoint)
	}
	return hubEndpoint, hubEndpointSourceLocalhost
}

// iapAudienceToCloudRunURL converts a Cloud Run native IAP audience path
// (/projects/<number>/locations/<region>/services/<service>) to the
// corresponding Cloud Run service URL (https://<service>-<number>.<region>.run.app).
//
// NOTE: This produces legacy-format Cloud Run URLs (<service>-<number>.<region>.run.app).
// Newer Cloud Run services use the format <service>-<hash>-<region>.a.run.app where
// the hash cannot be derived from the project number. For those services, set
// SCION_SERVER_BASE_URL explicitly instead of relying on this derivation.
func iapAudienceToCloudRunURL(audience string) string {
	// Expected format: /projects/<project-number>/locations/<region>/services/<service>
	parts := strings.Split(strings.TrimRight(strings.TrimSpace(audience), "/"), "/")
	if len(parts) != 7 || parts[0] != "" || parts[1] != "projects" || parts[3] != "locations" || parts[5] != "services" {
		return ""
	}
	projectNumber := parts[2]
	region := parts[4]
	service := parts[6]
	if projectNumber == "" || region == "" || service == "" {
		return ""
	}
	return fmt.Sprintf("https://%s-%s.%s.run.app", service, projectNumber, region)
}

// parseAdminEmails parses admin emails from config or the --admin-emails seed
// flag (settings.yaml > --admin-emails, matching D4a seed precedence on file
// tier; on DB tier, OperationalSettings and ReconcileStartupAdminBindings are
// authoritative).
func parseAdminEmails(cfg *config.GlobalConfig) []string {
	var adminEmailList []string
	if cfg != nil && len(cfg.Hub.AdminEmails) > 0 {
		adminEmailList = cfg.Hub.AdminEmails
	} else {
		adminEmailList = splitCommaList(adminEmails)
	}
	// D11-fix: normalize (TrimSpace + ToLower, drop empties) so matchers
	// compare against the same normalization the user store applies.
	adminEmailList = config.SanitizeEmailList(adminEmailList)
	if len(adminEmailList) > 0 {
		log.Printf("Admin emails configured: %d", len(adminEmailList))
	}
	return adminEmailList
}

// resolveHubIDFromEnv resolves the hub instance ID from environment variables,
// falling back to the environment-aware default (K_SERVICE on Cloud Run,
// persisted hostname-derived ID on workstations). This is used during early
// logging init before the full config is loaded.
func resolveHubIDFromEnv() string {
	return config.ResolveHubIDFromEnv()
}

// warnNonConformingHubName logs a warning when a configured hub_name does
// not match the settings schema pattern. It is not fatal: the name still
// loads, but the admin server-config API rejects such a value if an admin
// tries to set it (an unchanged echo is accepted). It reports whether it
// warned.
func warnNonConformingHubName(name string) bool {
	if name == "" || config.HubNameMatchesSchema(name) {
		return false
	}
	slog.Warn("server.hub.hub_name does not match the settings schema pattern; it is used as is, but cannot be set to this value through the admin server-config API",
		"hub_name", name, "pattern", config.HubNamePattern)
	return true
}

// resolveHubNameFromEnv resolves the hub name (a lowercase DNS label matching
// config.HubNamePattern, used in log labels, telemetry and secret labels) for
// early logging init before the full config is loaded, using SCION_HUB_NAME
// (Layer-0 log label) and falling back to os.Hostname().
func resolveHubNameFromEnv() string {
	return config.ResolveHubNameOrDefault(os.Getenv("SCION_HUB_NAME"))
}

// resolveSessionSecret resolves the deployment-wide session secret from the
// --session-secret flag, falling back to the value scrubServerSecretEnv read
// at startup, then to the SCION_SERVER_SESSION_SECRET env var (then the
// deprecated SESSION_SECRET). The same value backs both the web session cookie
// store and the hub JWT signing keys so that all replicas behind the load
// balancer agree. With a keyring file it is "": every purpose takes its keys
// from the keyring's signing ring (ptone/scion#1530), and the legacy inputs
// are refused at startup.
func resolveSessionSecret() string {
	if serverKeyringFromFile() != nil {
		return ""
	}
	secret := webSessionSecret
	if secret == "" {
		secret = capturedSessionSecret
	}
	if secret == "" {
		secret = sessionSecretFromEnv()
	}
	if secret == "" && hostedMode {
		slog.Warn("No session secret configured in hosted mode! Replicas will not be able to share sessions or agree on JWT signing keys, leading to login loops.")
	}
	return secret
}

// sessionSecretValue is the configured session secret, or "": the
// --session-secret flag, else the value scrubServerSecretEnv read at
// startup, else SCION_SERVER_SESSION_SECRET, then SESSION_SECRET; "" with a
// keyring file (resolveSessionSecret). It only reads: no deprecation or
// hosted-mode warning (resolveSessionSecret adds the hosted-mode one).
func sessionSecretValue() string {
	if serverKeyringFromFile() != nil {
		return ""
	}
	if webSessionSecret != "" {
		return webSessionSecret
	}
	if capturedSessionSecret != "" {
		return capturedSessionSecret
	}
	if s := os.Getenv(sessionSecretEnv); s != "" {
		return s
	}
	return os.Getenv(legacySessionSecretEnv)
}

// hostedHALegacySecret reads the legacy session secret for the hosted HA
// present-key check (legacy mode only). A variable so tests can prove the
// keyring-mode path never reads it.
var hostedHALegacySecret = hostedHALegacySessionSecret

// hostedHALegacySessionSecret is the legacy session secret
// (resolveSessionSecret).
func hostedHALegacySessionSecret() string { return resolveSessionSecret() }

// hostedHAPresentKeyPurpose derives nothing; hostedHASigningKeyPresent uses
// it only to ask the ring for its active generation.
var hostedHAPresentKeyPurpose = keyring.NewPurpose("hosted_ha_present_key", func([]byte) []byte { return nil })

// hostedHASigningKeyPresent is the hosted HA present-key assertion: every
// replica must start with a durable signing key, never a keyless default.
// With a keyring file the key comes from its signing ring, which must have
// a usable active generation; the legacy session secret is not read. In
// legacy mode the session secret must be set. Errors name no key material.
func hostedHASigningKeyPresent() error {
	if k := serverKeyringFromFile(); k != nil {
		if _, err := k.Signing().Active(hostedHAPresentKeyPurpose, time.Time{}); err != nil {
			return fmt.Errorf("hosted HA deployment requires a durable signing key; the keyring file's signing ring has no usable active generation")
		}
		return nil
	}
	if strings.TrimSpace(hostedHALegacySecret()) == "" {
		return fmt.Errorf("hosted HA deployment requires a durable session/signing secret; set --session-secret or SCION_SERVER_SESSION_SECRET")
	}
	return nil
}

// hubObservabilityExport decides at startup whether the hub's own metrics
// and trace exporters run, and their export project (ptone/scion#4914).
// See decideHubObservabilityExport for the inputs.
func hubObservabilityExport(cfg *config.GlobalConfig, hubSrv *hub.Server) hubexport.Status {
	return decideHubObservabilityExport(cfg, hubSrv.GetOperationalSettings(), hubObservabilityInputs{
		getenv: os.Getenv,
		// Relies on the earlier Policy Troubleshooter probe in
		// initHubServer (ResolveGCPProjectID) for caching: the metadata
		// client caches OnGCE and a resolved project ID.
		metadata:   func() (string, error) { return hub.ResolveGCPProjectID("") },
		tracingEnv: parseBoolEnv(hubexport.TracingEnv),
	})
}

// hubObservabilityInputs are the process inputs of
// decideHubObservabilityExport, passed in so the selection is testable.
type hubObservabilityInputs struct {
	getenv     func(string) string
	metadata   func() (string, error)
	tracingEnv bool
}

// decideHubObservabilityExport selects the inputs of the export decision.
// The switches come from the Layer-1 snapshot, where a managed DB row wins
// over the settings file and the environment; a hub without the
// operational settings service (ops nil) reads them from the loaded
// config. The export project is server.hub.gcp_project_id, else the
// metadata-server project, resolved as for service-account minting
// (ResolveGCPProjectID, which skips the lookup off GCP).
func decideHubObservabilityExport(cfg *config.GlobalConfig, ops *hub.OperationalSettings, in hubObservabilityInputs) hubexport.Status {
	metrics, tracing := cfg.Hub.Observability.MetricsEnabled, cfg.Hub.Observability.TracingEnabled
	if ops != nil {
		snap := ops.Snapshot()
		metrics, tracing = snap.HubMetricsEnabled, snap.HubTracingEnabled
	}
	project := hubexport.ResolveProject(hubexport.ProjectInputs{
		Configured: cfg.Hub.GCPProjectID,
		EnvValue:   in.getenv(hubexport.ProjectIDEnv),
		Metadata:   in.metadata,
	})
	return hubexport.Status{
		Project: project,
		Metrics: hubexport.DecideMetrics(metrics, project),
		Tracing: hubexport.DecideTracing(tracing, in.tracingEnv, project),
	}
}

// parseBoolEnv reports whether the named environment variable is set to a
// truthy value, using util.LookupBoolEnv for the accepted spellings
// (whitespace-trimmed, case-insensitive strconv.ParseBool plus yes/y/on and
// no/n/off). Unset, empty, and unparseable values are false, but an
// unparseable non-empty value also logs a warning so a typo does not silently
// disable a feature the operator meant to turn on.
//
// The warning uses the stdlib logger because parseBoolEnv runs during
// initServerLogging, before the slog loggers are wired.
func parseBoolEnv(key string) bool {
	if v, ok := util.LookupBoolEnv(key); ok {
		return v
	}
	// ok is false for both unset/empty and garbage; warn only on garbage.
	if raw := os.Getenv(key); strings.TrimSpace(raw) != "" {
		log.Printf("WARNING: environment variable %s=%q is not a recognized boolean value; treating as false. "+
			"Accepted truthy values: true, 1, t, yes, y, on (case-insensitive, whitespace-trimmed).", key, raw)
	}
	return false
}

// newJWTProxyAuthenticator builds a hub.JWTProxyAuthenticator from
// auth.proxy.jwt config, shared by the hub and web server init paths so both
// authenticate identically (mirrors the IAP construction pattern).
//
// Validation happens eagerly here — at server startup — rather than being
// deferred to the first request, so a misconfigured algorithm, missing key
// source, or unreadable key file is reported immediately (load-bearing
// decision from the design doc).
func newJWTProxyAuthenticator(jwtCfg *config.JWTAuthConfig) (*hub.JWTProxyAuthenticator, error) {
	if jwtCfg == nil {
		return nil, fmt.Errorf("auth.proxy.jwt config required when provider=jwt")
	}
	if jwtCfg.Algorithm == "" {
		return nil, fmt.Errorf("auth.proxy.jwt.algorithm is required")
	}
	if !hub.IsAsymmetricJWTAlgorithm(jwtCfg.Algorithm) {
		return nil, fmt.Errorf("auth.proxy.jwt.algorithm %q is not a supported asymmetric algorithm (expected one of RS256, RS384, RS512, ES256, ES384, ES512, PS256, PS384, PS512)", jwtCfg.Algorithm)
	}

	claims := hub.JWTClaimMapping{}
	if jwtCfg.Claims != nil {
		claims = hub.JWTClaimMapping{
			Email:       jwtCfg.Claims.Email,
			Subject:     jwtCfg.Claims.Subject,
			DisplayName: jwtCfg.Claims.DisplayName,
			Domain:      jwtCfg.Claims.Domain,
		}
	}

	identityHeaders := make([]string, 0, len(jwtCfg.IdentityHeaders))
	for i, raw := range jwtCfg.IdentityHeaders {
		h := strings.TrimSpace(raw)
		if h == "" || !httpguts.ValidHeaderFieldName(h) {
			return nil, fmt.Errorf("auth.proxy.jwt.identity_headers[%d] %q is not a valid HTTP header name", i, raw)
		}
		identityHeaders = append(identityHeaders, h)
	}

	auth := &hub.JWTProxyAuthenticator{
		Header:          jwtCfg.Header,
		IdentityHeaders: identityHeaders,
		Algorithm:       jwtCfg.Algorithm,
		Issuer:          jwtCfg.Issuer,
		Audience:        jwtCfg.Audience,
		Claims:          claims,
	}

	// Exactly one key source must be configured.
	switch {
	case jwtCfg.PublicKeyFile != "" && jwtCfg.JWKSURL == "" && jwtCfg.JWKSFile == "":
		keySource, err := hub.NewStaticJWTKeySource(jwtCfg.PublicKeyFile)
		if err != nil {
			return nil, fmt.Errorf("auth.proxy.jwt.publicKeyFile: %w", err)
		}
		auth.KeySource = keySource
		return auth, nil
	case jwtCfg.JWKSURL != "" && jwtCfg.PublicKeyFile == "" && jwtCfg.JWKSFile == "":
		auth.KeySource = hub.NewJWKSURLKeySource(jwtCfg.JWKSURL)
		return auth, nil
	case jwtCfg.JWKSFile != "" && jwtCfg.PublicKeyFile == "" && jwtCfg.JWKSURL == "":
		keySource, err := hub.NewJWKSFileKeySource(jwtCfg.JWKSFile)
		if err != nil {
			return nil, fmt.Errorf("auth.proxy.jwt.jwksFile: %w", err)
		}
		auth.KeySource = keySource
		return auth, nil
	default:
		return nil, fmt.Errorf("auth.proxy.jwt: exactly one key source must be configured (publicKeyFile, jwksURL, or jwksFile)")
	}
}

// hubInitFirewallSetting returns the hub's normalized egress firewall policy
// from GlobalConfig, or an empty policy when unset. Startup preflight
// (runServerStart) and hub.New both reject invalid entries fatally.
func hubInitFirewallSetting(cfg *config.GlobalConfig) firewallpolicy.Policy {
	if cfg == nil || cfg.Hub.InitFirewall == nil {
		return firewallpolicy.Policy{}
	}
	pol, err := cfg.Hub.InitFirewall.Normalize()
	if err != nil {
		// Preserve the unvalidated values so hub.New also rejects them if
		// buildHubServerConfig is called without runServerStart preflight.
		return firewallpolicy.Policy{
			AllowDomains: append([]string(nil), cfg.Hub.InitFirewall.AllowDomains...),
			AllowSSH:     cfg.Hub.InitFirewall.AllowSSH,
		}
	}
	return pol
}

// initHubServer creates and configures the Hub server.
// buildHubServerConfig builds the static portion of hub.ServerConfig from
// GlobalConfig and the caller's already-resolved values. It is a pure,
// side-effect-free copy — no I/O, no error return — so a config-copying
// regression (e.g. dropping a field like AgentEndpoint) shows up in a direct
// unit test instead of requiring a running Hub to notice the setting is
// silently ignored.
func buildHubServerConfig(cfg *config.GlobalConfig, hubEndpoint, devAuthToken string, adminEmailList []string, adminMode bool, maintenanceMessage string, secretBackend secret.SecretBackend) hub.ServerConfig {
	return hub.ServerConfig{
		StartupServerSettings:         config.ConvertGlobalToV1ServerConfig(cfg),
		HubID:                         cfg.Hub.ResolveHubID(),
		HubIDPinned:                   hubIDPinned(cfg),
		HubName:                       cfg.Hub.ResolveHubName(),
		DisableLegacyStorageFallback:  cfg.Hub.DisableLegacyStorageFallback,
		Port:                          cfg.Hub.Port,
		Host:                          cfg.Hub.Host,
		ReadTimeout:                   cfg.Hub.ReadTimeout,
		WriteTimeout:                  cfg.Hub.WriteTimeout,
		CORSEnabled:                   cfg.Hub.CORSEnabled,
		CORSAllowedOrigins:            cfg.Hub.CORSAllowedOrigins,
		CORSAllowedMethods:            cfg.Hub.CORSAllowedMethods,
		CORSAllowedHeaders:            cfg.Hub.CORSAllowedHeaders,
		CORSMaxAge:                    cfg.Hub.CORSMaxAge,
		AuthMode:                      cfg.Auth.Mode,
		DevAuthToken:                  devAuthToken,
		Debug:                         enableDebug,
		AuthorizedDomains:             cfg.Auth.AuthorizedDomains,
		AdminEmails:                   adminEmailList,
		UserAccessMode:                cfg.Auth.UserAccessMode,
		DefaultUserRole:               cfg.Auth.DefaultUserRole,
		HubEndpoint:                   hubEndpoint,
		AgentEndpoint:                 cfg.Hub.AgentEndpoint,
		InternalURL:                   cfg.Hub.InternalURL,
		PublicIngress:                 cfg.Hub.PublicIngress,
		AllowedImportSources:          cfg.Hub.AllowedImportSources,
		AllowedCloneHosts:             cfg.Hub.AllowedCloneHosts,
		ImportFetchMaxConcurrent:      cfg.Hub.ImportFetchMaxConcurrent,
		SlowRequestThreshold:          cfg.SlowRequestThreshold,
		SSEMaxConnectionAge:           sseMaxConnectionAgeSetting(cfg),
		StalledThreshold:              cfg.Hub.StalledThreshold,
		AutoSuspendIdle:               cfg.Hub.AutoSuspendIdle,
		IdleSuspendAfter:              cfg.Hub.IdleSuspendAfter,
		BackgroundLivenessCapLocal:    cfg.Hub.BackgroundLivenessCapLocal,
		BackgroundLivenessCapReserved: cfg.Hub.BackgroundLivenessCapReserved,
		MissingAgentGrace:             cfg.Hub.MissingAgentGrace,
		MessageReadyHold:              cfg.Hub.MessageReadyHold,
		SoftDeleteRetention:           cfg.Hub.SoftDeleteRetention,
		SoftDeleteRetainFiles:         cfg.Hub.SoftDeleteRetainFiles,
		AuditRetentionDays:            cfg.Hub.AuditRetentionDays,
		ChatSearchTimeout:             chatSearchTimeout(cfg),
		ChatSearchMaxConcurrent:       cfg.Hub.Chat.Search.MaxConcurrent,
		Uploads:                       cfg.Hub.Uploads,
		APIRateLimits:                 cfg.Hub.APIRateLimits,
		ProjectBundles:                cfg.Hub.ProjectBundles,
		DatabaseMaxOpenConns:          cfg.Database.MaxOpenConns,
		PerfTrace:                     cfg.Hub.PerfTrace,
		MCPEnabled:                    cfg.MCP.Enabled,
		MCPPublicURL:                  cfg.MCP.PublicURL,
		MCPPath:                       cfg.MCP.Path,
		MCPOAuthStaticClients:         cfg.MCP.OAuth.StaticClients,
		CSPReportRawSamples:           cfg.Hub.CSPReportRawSamples,
		MembershipSweepReportOnly:     cfg.Hub.MembershipSweepReportOnly,
		ScheduleMinInterval:           scheduleMinIntervalSetting(cfg),
		ScheduleMaxActivePerProject:   scheduleMaxActivePerProjectSetting(cfg),
		DefaultMessageMode:            cfg.Hub.DefaultMessageMode,
		LaunchTimeout:                 cfg.Hub.LaunchTimeout,
		LaunchKeepaliveSeconds:        cfg.Hub.LaunchKeepaliveSeconds,
		ConduitTCPAllowedPorts:        append([]int(nil), cfg.Hub.Conduit.TCPAllowedPorts...),
		ConduitPolicy:                 conduitPolicySetting(cfg),
		TrustedProxies:                append([]string(nil), cfg.TrustedProxies...),
		TransportTrustedProxies:       append([]string(nil), cfg.TrustedProxies...),
		TransportTrustedProxiesSet:    cfg.TrustedProxiesSet,
		ConduitGrantKeyActivation:     conduitGrantKeyActivationSetting(cfg),
		ConduitAuthzRecheckInterval:   conduitAuthzRecheckIntervalSetting(cfg),
		ConduitUserStreamAuthzMax:     conduitUserStreamAuthzMaxSetting(cfg),
		ConduitProxySessionMaxAge:     conduitProxySessionMaxAgeSetting(cfg),
		ConduitTargetStreamDeadlines:  cfg.Hub.Conduit.TargetStreamDeadlinesValue(),
		AgentRunScope:                 agentRunScopeSetting(cfg),
		InitFirewall:                  hubInitFirewallSetting(cfg),
		AdminMode:                     adminMode,
		MaintenanceMessage:            maintenanceMessage,
		SchedulerIntervalSeconds:      cfg.Scheduler.IntervalSeconds,
		SchedulerMaxConcurrency:       cfg.Scheduler.MaxConcurrency, // *int: nil = use default, *0 = unlimited
		MoveBundle:                    cfg.Reincarnate.MoveBundle,
		Workstation:                   !hostedMode,
		HA:                            hostedHAGuardsRequired(cfg),
		ConfigPath:                    serverConfigPath,
		StartClaim: hub.StartClaimSettings{
			LeaseTTL:              cfg.Hub.StartClaimLeaseTTL,
			MaxDuration:           cfg.Hub.StartMaxDuration,
			UnconfirmedHold:       cfg.Hub.StartUnconfirmedHold,
			CreateUnconfirmedHold: cfg.Hub.StartCreateUnconfirmedHold,
		},
		DevUserConfig: hub.DevUserConfig{
			Username:    cfg.Auth.Username,
			DisplayName: cfg.Auth.DisplayName,
			Email:       cfg.Auth.Email,
		},
		TelemetryDefault: cfg.TelemetryEnabled,
		TelemetryConfig:  config.ConvertV1TelemetryToAPI(cfg.TelemetryConfig),
		Branding:         cfg.Hub.Branding.Clone(),
		BrokerAuthConfig: hub.DefaultBrokerAuthConfig(),
		GitHubAppConfig: hub.GitHubAppServerConfig{
			AppID:                 cfg.GitHubApp.AppID,
			PrivateKeyPath:        cfg.GitHubApp.PrivateKeyPath,
			PrivateKey:            cfg.GitHubApp.PrivateKey,
			WebhookSecret:         cfg.GitHubApp.WebhookSecret,
			APIBaseURL:            cfg.GitHubApp.APIBaseURL,
			WebhooksEnabled:       cfg.GitHubApp.WebhooksEnabled,
			InstallationURL:       cfg.GitHubApp.InstallationURL,
			AppSlug:               cfg.GitHubApp.AppSlug,
			CommandMentionAliases: append([]string(nil), cfg.GitHubApp.CommandMentionAliases...),
		},
		JiraConfig: hub.JiraServerConfig{
			SiteURL:                    cfg.Jira.SiteURL,
			CloudID:                    cfg.Jira.CloudID,
			WebhooksEnabled:            cfg.Jira.WebhooksEnabled,
			MCPEnabled:                 cfg.Jira.MCPEnabled,
			MCPURL:                     cfg.Jira.MCPURL,
			APIBaseURL:                 cfg.Jira.APIBaseURL,
			AuthURL:                    cfg.Jira.AuthURL,
			AllowNonAtlassianEndpoints: cfg.Jira.AllowNonAtlassianEndpoints,
		},
		OAuthConfig: hub.OAuthConfig{
			Web: hub.OAuthClientConfig{
				Google: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.Web.Google.ClientID,
					ClientSecret: cfg.OAuth.Web.Google.ClientSecret,
				},
				GitHub: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.Web.GitHub.ClientID,
					ClientSecret: cfg.OAuth.Web.GitHub.ClientSecret,
				},
			},
			CLI: hub.OAuthClientConfig{
				Google: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.CLI.Google.ClientID,
					ClientSecret: cfg.OAuth.CLI.Google.ClientSecret,
				},
				GitHub: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.CLI.GitHub.ClientID,
					ClientSecret: cfg.OAuth.CLI.GitHub.ClientSecret,
				},
			},
			Device: hub.OAuthClientConfig{
				Google: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.Device.Google.ClientID,
					ClientSecret: cfg.OAuth.Device.Google.ClientSecret,
				},
				GitHub: hub.OAuthProviderConfig{
					ClientID:     cfg.OAuth.Device.GitHub.ClientID,
					ClientSecret: cfg.OAuth.Device.GitHub.ClientSecret,
				},
			},
		},
		MaintenanceConfig:       resolveMaintenanceConfig(cfg),
		NodeImageRegistry:       config.ImageRegistryFromEnv(),
		NodeImageTag:            config.ImageTagFromEnv(),
		ImageDigestsFile:        resolveImageDigestsFile(cfg),
		SecretBackend:           secretBackend,
		GCPIAMCheckMode:         cfg.Hub.GCPIAMCheckMode,
		GCPIAMDenyUnknownPolicy: cfg.Hub.GCPIAMDenyUnknownPolicy,
		GCPProjectID:            cfg.Hub.GCPProjectID,
		// Log query adapter, used while hub.log_query_http is on. Read from
		// the environment at startup, like the Cloud Logging settings.
		LogQueryAdapter: logqueryhttp.Config{
			URL:   os.Getenv("SCION_LOG_QUERY_URL"),
			Token: os.Getenv("SCION_LOG_QUERY_TOKEN"),
		},
		// Startup value for a hub without OperationalSettings; with them,
		// ApplySnapshot replaces it from the endpoints section.
		MonitoringDashboardURL: config.MonitoringDashboardURLOrEmpty(cfg.Hub.MonitoringDashboardURL),
		// Likewise the content host (server.hub.content_url); the hub
		// ignores, with a warning, a value that is invalid or on its own
		// host name (contentURLInEffect).
		ContentURL: cfg.Hub.ContentURL,
		// The override that lets it be on the hub's registrable domain.
		ContentURLAllowSameSite: cfg.Hub.ContentURLAllowSameSite,
		// Derive the agent/user JWT signing keys from the same shared session
		// secret the web cookie store uses, so every replica behind the load
		// balancer agrees on the signing key regardless of its host-derived
		// HubID. Without this, a JWT minted by one replica fails validation on
		// another (cross-replica "session_expired" login loop).
		SharedSigningSecret: resolveSessionSecret(),
		// The web session cookie key comes from the same secret
		// (initWebServer); its source label feeds the test admin gate (G7).
		WebSessionKeySource: webSessionKeySource(resolveSessionSecret()),
		// The server keyring file, or nil (legacy single-secret mode).
		Keyring: serverKeyringFromFile(),
		// The shared encryption object the local secret backend holds
		// (nil: the hub builds it from Keyring or SharedSigningSecret).
		ValueCipher: serverValueCipher,
		// A set server.keyring_file makes hub.New refuse to start without
		// the file keyring (never a fallback to legacy signing keys).
		KeyringConfigured: cfg.KeyringFile != "",
		// When SCION_REQUIRE_STABLE_SIGNING_KEY is truthy, the hub refuses to
		// start rather than silently mint a new signing key it cannot resolve
		// (which would invalidate every live token after, e.g., a redeploy onto a
		// new host that changed the HubID). Operators enabling this must supply a
		// session secret or pre-provision the signing keys.
		RequireStableSigningKey:          parseBoolEnv("SCION_REQUIRE_STABLE_SIGNING_KEY"),
		OIDCLogin:                        cfg.OIDCLogin,
		OIDCConfig:                       cfg.OIDC,
		Federation:                       cfg.Federation,
		ProjectStorageConfig:             cfg.EffectiveProjectStorage,
		ProjectStorageWarnings:           cfg.EffectiveProjectStorageWarnings,
		RemovedStorageOverridesFileError: cfg.RemovedStorageOverridesFileError,
		// nil (no server.native_chat section) means enabled — chat is default-on.
		NativeChatEnabled: cfg.NativeChat.EnabledSetting(),
		// server.hub.port_proxy.response_header_timeout (validated at startup).
		PortProxyResponseHeaderTimeout: portProxyResponseHeaderTimeoutSetting(cfg),
		// server.hub.port_proxy.view_ttl (validated at startup).
		PortViewTTL: portViewTTLSetting(cfg),
	}
}

// resolveTransportAudience returns the effective OIDC audience for
// auth.transport: the explicitly configured audience if set, otherwise the
// public hub endpoint when mode is cloudrun_invoker. hubEndpoint must be the
// resolved public endpoint (never server.hub.agent_endpoint): Cloud Run's own
// IAM check validates minted tokens against the Hub's public URL, and the
// agent-only override must not change what that check expects.
func resolveTransportAudience(oidcAudience, mode, hubEndpoint string) string {
	if oidcAudience != "" {
		return oidcAudience
	}
	if mode == "cloudrun_invoker" {
		return hubEndpoint
	}
	return ""
}

// wireHubCoreMetrics wires the Hub's db, broker-dispatch and launch-reaper
// metrics recorders to mp, returning the db recorder for callers that need
// to pass it along separately (event publisher / web server construction).
// Extracted from runServerStart's OTel-metrics block above so it can be
// exercised directly in a test with a ManualReader-backed MeterProvider (see
// server_foreground_metrics_test.go), rather than only indirectly through
// the whole runServerStart path.
func wireHubCoreMetrics(hubSrv *hub.Server, mp metric.MeterProvider) dbmetrics.Recorder {
	var hubDBRec dbmetrics.Recorder

	dbRec, dbErr := dbmetrics.New(mp)
	if dbErr != nil {
		log.Printf("WARNING: hub db metrics disabled: %v", dbErr)
	} else {
		hubDBRec = dbRec
		hubSrv.SetDBMetrics(dbRec)
	}

	dispRec, dispErr := dispatchmetrics.New(mp)
	if dispErr != nil {
		log.Printf("WARNING: hub dispatch metrics disabled: %v", dispErr)
	} else {
		hubSrv.SetDispatchMetrics(dispRec)
	}

	reaperRec, reaperErr := reapermetrics.New(mp)
	if reaperErr != nil {
		log.Printf("WARNING: hub launch reaper metrics disabled: %v", reaperErr)
	} else {
		hubSrv.SetReaperMetrics(reaperRec)
	}

	// Events streams and published events (ptone/scion#5228). The web
	// server's stream registry picks the recorder up in initWebServer.
	if sseRec, err := ssemetrics.New(mp); err != nil {
		log.Printf("WARNING: hub events stream metrics disabled: %v", err)
	} else {
		hubSrv.SetEventStreamMetrics(sseRec)
	}

	if authzRec, err := hub.NewOTelConduitStreamAuthzMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit stream authz metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitStreamAuthzMetrics(authzRec)
	}
	if refusedRec, err := hub.NewOTelConduitOpenRefusedMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit stream open refusal metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitOpenRefusedMetrics(refusedRec)
	}

	if err := hubSrv.RegisterConduitRelayReadinessGauge(mp); err != nil {
		log.Printf("WARNING: hub conduit relay readiness gauge disabled: %v", err)
	}
	if err := hubSrv.RegisterConduitAgentSessionsAdmitted(mp); err != nil {
		log.Printf("WARNING: hub conduit agent sessions admitted counter disabled: %v", err)
	}
	if err := hubSrv.RegisterBrokerPresenceMetrics(mp); err != nil {
		log.Printf("WARNING: hub broker presence metrics disabled: %v", err)
	}
	if err := hubSrv.RegisterTriggerInstallationRoleFallbackMetrics(mp); err != nil {
		log.Printf("WARNING: hub trigger installation role fallback metrics disabled: %v", err)
	}
	if err := hubSrv.RegisterRuntimeOrphanMetrics(mp); err != nil {
		log.Printf("WARNING: hub runtime orphan metrics disabled: %v", err)
	}
	if err := hubSrv.RegisterNeverSuspendMetrics(mp); err != nil {
		log.Printf("WARNING: hub never-suspend metrics disabled: %v", err)
	}
	if err := hubSrv.RegisterUsageOTelMetrics(
		mp,
		hub.WithUsageOTelActiveSink(true),
		hub.WithUsageOTelCardinality(hub.UsageOTelCardinalityFromEnv()),
	); err != nil {
		log.Printf("WARNING: hub usage OTel re-emission metrics disabled: %v", err)
	}

	if drainRec, err := hub.NewOTelConduitIngressDrainMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit ingress drain metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitIngressDrainMetrics(drainRec)
	}

	if searchRec, err := hub.NewOTelChatSearchMetrics(mp); err != nil {
		log.Printf("WARNING: hub chat search metrics disabled: %v", err)
	} else {
		hubSrv.SetChatSearchMetrics(searchRec)
	}

	if evalRec, err := hub.NewOTelSystemOneEvaluateMetrics(mp); err != nil {
		log.Printf("WARNING: hub system one evaluate metrics disabled: %v", err)
	} else {
		hubSrv.SetSystemOneEvaluateMetrics(evalRec)
	}

	if batchRec, err := hub.NewOTelSystemOneBatchMetrics(mp); err != nil {
		log.Printf("WARNING: hub system one batch metrics disabled: %v", err)
	} else {
		hubSrv.SetSystemOneBatchMetrics(batchRec)
	}

	if refreshRec, err := hub.NewOTelConduitAgentRefreshMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit agent refresh metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitAgentRefreshMetrics(refreshRec)
	}

	if brokerRPCRec, err := hub.NewOTelConduitBrokerRPCMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit broker rpc metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitBrokerRPCMetrics(brokerRPCRec)
	}

	if brokerIncRec, err := hub.NewOTelConduitBrokerIncarnationMetrics(mp); err != nil {
		log.Printf("WARNING: hub conduit broker incarnation metrics disabled: %v", err)
	} else {
		hubSrv.SetConduitBrokerIncarnationMetrics(brokerIncRec)
	}

	if conflictRec, err := hub.NewOTelQuotaScopeConflictMetrics(mp); err != nil {
		log.Printf("WARNING: hub quota scope conflict metrics disabled: %v", err)
	} else {
		hubSrv.SetQuotaScopeConflictMetrics(conflictRec)
	}

	if capacityRec, err := hub.NewOTelQuotaCapacityMetrics(mp); err != nil {
		log.Printf("WARNING: hub quota capacity metrics disabled: %v", err)
	} else {
		hubSrv.SetQuotaCapacityMetrics(capacityRec)
	}

	if budgetRec, err := hub.NewOTelTokenBudgetMetrics(mp); err != nil {
		log.Printf("WARNING: hub token budget metrics disabled: %v", err)
	} else {
		hubSrv.SetTokenBudgetMetrics(budgetRec)
	}

	if portProxyRec, err := hub.NewOTelPortProxyMetrics(mp); err != nil {
		log.Printf("WARNING: hub port proxy metrics disabled: %v", err)
	} else {
		hubSrv.SetPortProxyMetrics(portProxyRec)
	}

	if portViewRec, err := hub.NewOTelPortViewMetrics(mp); err != nil {
		log.Printf("WARNING: hub port view metrics disabled: %v", err)
	} else {
		hubSrv.SetPortViewMetrics(portViewRec)
	}

	if err := hubSrv.RegisterCSPReportMetrics(mp); err != nil {
		log.Printf("WARNING: hub browser policy report metrics disabled: %v", err)
	}

	runScopeRec, runScopeErr := hub.NewOTelAgentRunScopeMetrics(mp)
	if runScopeErr != nil {
		log.Printf("WARNING: hub agent run-scope metrics disabled: %v", runScopeErr)
	} else {
		hubSrv.SetAgentRunScopeMetrics(runScopeRec)
	}

	if legacyFallbackRec, err := hub.NewOTelLegacyAdoptedFallbackMetrics(mp); err != nil {
		log.Printf("WARNING: hub legacy adopted-agent fallback metrics disabled: %v", err)
	} else {
		hubSrv.SetLegacyAdoptedFallbackMetrics(legacyFallbackRec)
	}

	if uatIntrinsicRec, err := hub.NewOTelUATIntrinsicMetrics(mp); err != nil {
		log.Printf("WARNING: hub uat intrinsic metrics disabled: %v", err)
	} else {
		hubSrv.SetUATIntrinsicMetrics(uatIntrinsicRec)
	}

	if trajRepairRec, err := hub.NewOTelTrajectoryManifestRepairMetrics(mp); err != nil {
		log.Printf("WARNING: hub trajectory manifest repair metrics disabled: %v", err)
	} else {
		hubSrv.SetTrajectoryManifestRepairMetrics(trajRepairRec)
	}

	if ownerChainRec, err := hub.NewOTelOwnerMaterialChainMetrics(mp); err != nil {
		log.Printf("WARNING: hub owner material chain metrics disabled: %v", err)
	} else {
		hubSrv.SetOwnerMaterialChainMetrics(ownerChainRec)
	}

	if triggerRec, err := hub.NewOTelTriggerMetrics(mp, hubSrv.TriggerSnapshotMetrics()); err != nil {
		log.Printf("WARNING: hub trigger metrics disabled: %v", err)
	} else {
		hubSrv.SetTriggerMetrics(triggerRec)
	}

	// Decision logging (remaining-audit P1): the audit writer's
	// scion.logging.* series and the decision-log disposition counter.
	// The same instruments carry writer=cloud (P2): the Cloud Logging
	// counters are process atomics read at collection, so counts recorded
	// before this MeterProvider existed are exported too. Without a Cloud
	// handler they stay zero and export no series.
	if writeRec, err := logging.NewWriteMetrics(mp); err != nil {
		log.Printf("WARNING: hub audit log writer metrics disabled: %v", err)
	} else {
		hubSrv.SetAuditWriterMetrics(writeRec)
		writeRec.ObserveCloud(serverCloudWriter())
	}
	if decisionRec, err := hub.NewOTelDecisionAuditMetrics(mp); err != nil {
		log.Printf("WARNING: hub decision audit metrics disabled: %v", err)
	} else {
		hubSrv.SetDecisionAuditMetrics(decisionRec)
	}
	if mutationAuditRec, err := hub.NewOTelMutationAuditMetrics(mp); err != nil {
		log.Printf("WARNING: hub mutation audit metrics disabled: %v", err)
	} else {
		hub.SetMutationAuditMetrics(hubSrv, mutationAuditRec)
	}

	return hubDBRec
}

// serverCloudWriter returns the writer=cloud counters the server exports
// and reports on /healthz: logging.CloudWriter() in production. A var so
// cmd tests can substitute standalone counters instead of the process-wide
// ones.
var serverCloudWriter = logging.CloudWriter

// wireCloudLoggingHealth injects the cloud_logging /healthz provider when a
// Cloud Logging handler is configured (its circuit breaker registered with
// cs). Without one the key stays absent. The key is non-critical: it can
// only degrade /healthz.
func wireCloudLoggingHealth(hubSrv *hub.Server, cs *logging.CloudWriteStats) {
	if hubSrv == nil || cs == nil || !cs.Configured() {
		return
	}
	hubSrv.SetCloudLoggingHealth(func() string { return cs.HealthStatus(time.Now()) })
}

func logProxyTrustedProxiesHints(cfg *config.GlobalConfig) {
	if cfg == nil {
		return
	}
	if cfg.Auth.Mode == "proxy" && !cfg.TrustedProxiesSet && len(cfg.TrustedProxies) == 0 {
		slog.Info("auth.mode is proxy and server.trusted_proxies is not set: rate limits and audit records use the proxy's address; list the proxy's addresses in server.trusted_proxies.")
	}
	if cfg.Auth.Proxy != nil && cfg.Auth.Proxy.RequireTrustedProxyIP {
		slog.Warn("server.auth.proxy.require_trusted_proxy_ip is deprecated and has no effect; remove it from settings.")
	}
}

func initHubServer(ctx context.Context, cfg *config.GlobalConfig, s store.Store, entClient *ent.Client, endpoints hub.HubEndpoints, devAuthToken string, adminEmailList []string, adminMode bool, maintenanceMessage string, requestLogger, messageLogger, artifactLogger *slog.Logger, globalDir string, pluginMgr *scionplugin.Manager, secretBackend secret.SecretBackend) (*hub.Server, error) {
	// A serving hub always has a store: the auth middleware's per-request
	// user-row checks (account status, session generation) read it, and
	// are skipped without one.
	if s == nil {
		return nil, errors.New("hub server initialization failed: no store configured")
	}
	hubCfg := buildHubServerConfig(cfg, endpoints.Operator, devAuthToken, adminEmailList, adminMode, maintenanceMessage, secretBackend)
	if adapter := desktopBrokerAdapterFromContext(ctx); adapter != nil {
		hubCfg.DesktopBrokerAdapter = adapter
	}
	if _, ok := s.(store.HubSettingStore); ok {
		hubCfg.DeferAdminReconciliation = true
	}
	hubCfg.HubEndpoints = &endpoints
	hubCfg.MaintenanceConfig.Installer = detectUpdateInstaller(ctx, hubCfg.MaintenanceConfig)
	hubCfg.HubIDSource = resolveHubIDSource(hubCfg.HubIDPinned, hubCfg.HubID)
	warnNonConformingHubName(cfg.Hub.HubName)

	// In hosted mode every replica must share the same session secret for
	// cookies and JWT signing keys to work across the load balancer. Running
	// without one means each replica generates its own ephemeral key, which
	// breaks session persistence and causes login loops.
	if hostedMode && hubCfg.Keyring == nil && hubCfg.SharedSigningSecret == "" {
		log.Println("WARNING: hosted mode is enabled but no session secret is configured. " +
			"Set --session-secret or SCION_SERVER_SESSION_SECRET to avoid cross-replica session failures.")
	}

	// Derive TelemetryProjectID using a priority chain:
	// 1. Explicit telemetry.cloud.gcp_project_id setting (highest priority)
	// 2. Derived from scion-telemetry-gcp-credentials SA key JSON
	// 3. Existing GCPProjectID fallback (SA minting project, handled in server.go)
	if pid := telemetryGCPProjectFromSettings(cfg); pid != "" {
		hubCfg.TelemetryProjectID = pid
		log.Printf("Telemetry project ID from settings: %s", pid)
	}
	if hubCfg.TelemetryProjectID == "" && secretBackend != nil {
		if pid := telemetryGCPProjectFromSecret(ctx, secretBackend, cfg.Hub.ResolveHubID()); pid != "" {
			hubCfg.TelemetryProjectID = pid
			log.Printf("Telemetry project ID derived from SA credentials: %s", pid)
		}
	}

	// Construct proxy authenticator when auth mode is "proxy"
	if cfg.Auth.Mode == "proxy" && cfg.Auth.Proxy != nil {
		switch cfg.Auth.Proxy.Provider {
		case "iap":
			if cfg.Auth.Proxy.IAP == nil || cfg.Auth.Proxy.IAP.Audience == "" {
				return nil, fmt.Errorf("auth.proxy.iap.audience is required when auth.mode=proxy and provider=iap")
			}
			hubCfg.ProxyAuth = &hub.IAPAuthenticator{
				Audience: cfg.Auth.Proxy.IAP.Audience,
				Issuer:   cfg.Auth.Proxy.IAP.Issuer,
				JWKSURL:  cfg.Auth.Proxy.IAP.JWKSURL,
			}
			log.Printf("Proxy auth configured: provider=iap, audience=%s", cfg.Auth.Proxy.IAP.Audience)
		case "jwt":
			jwtAuth, err := newJWTProxyAuthenticator(cfg.Auth.Proxy.JWT)
			if err != nil {
				return nil, err
			}
			hubCfg.ProxyAuth = jwtAuth
			log.Printf("Proxy auth configured: provider=jwt, algorithm=%s", cfg.Auth.Proxy.JWT.Algorithm)
		case "header":
			return nil, fmt.Errorf(`auth.proxy.provider "header" is not supported; use "iap" or "jwt"`)
		default:
			return nil, fmt.Errorf("unsupported auth.proxy.provider: %q", cfg.Auth.Proxy.Provider)
		}
	}
	logProxyTrustedProxiesHints(cfg)

	// Proxy driver principals (auth.proxy.driverPrincipals, test identities
	// phase WS2): exact emails, proxy auth mode only. A non-empty list on a
	// hub that is not in proxy mode refuses startup; hub.New re-checks it.
	proxyDrivers, driversErr := config.ValidateProxyDriverConfig(cfg.Auth.Mode, cfg.Auth.Proxy.ProxyDriverPrincipals())
	if driversErr != nil {
		return nil, driversErr
	}
	hubCfg.ProxyDriverPrincipals = proxyDrivers
	if len(proxyDrivers) > 0 {
		log.Printf("Proxy driver principals configured: %d (test identity web session drivers; they never get a hub account)", len(proxyDrivers))
	}

	// Construct transport token minter when auth.transport is configured
	if cfg.Auth.Transport != nil && cfg.Auth.Transport.Mode != "" && cfg.Auth.Transport.Mode != "none" {
		if cfg.Auth.Transport.PlatformAuthSA == "" {
			return nil, fmt.Errorf("auth.transport.platformAuthSA is required when auth.transport.mode=%q", cfg.Auth.Transport.Mode)
		}
		audience := resolveTransportAudience(cfg.Auth.Transport.OIDCAudience, cfg.Auth.Transport.Mode, endpoints.For(hub.HubEndpointForTransportAudience))
		if audience == "" {
			return nil, fmt.Errorf("auth.transport.oidcAudience is required when auth.transport.mode=%q", cfg.Auth.Transport.Mode)
		}
		hubCfg.TransportMode = cfg.Auth.Transport.Mode
		hubCfg.TransportAudience = audience
		hubCfg.TransportMinter = hub.NewGCPTransportMinter(cfg.Auth.Transport.PlatformAuthSA, "")
		hubCfg.PlatformAuthSA = cfg.Auth.Transport.PlatformAuthSA
		log.Printf("Transport auth configured: mode=%s, audience=%s, sa=%s",
			cfg.Auth.Transport.Mode, audience, cfg.Auth.Transport.PlatformAuthSA)
	}

	// Hub-issued test identities (--test-mode, off by default): every
	// precondition of the requested level is checked here and any unmet one
	// refuses startup with a named error. hub.New re-checks the result and
	// verifies the signing key sources (G7) before capturing the immutable
	// gate, and writes the resolved level through the test admin audit
	// sink.
	testMode, err := resolveTestMode(testModeInputsFor(ctx, cfg, hubCfg, s != nil, entClient))
	if err != nil {
		return nil, err
	}
	// Dev auth on a hosted server needs a test hub (validateHostedDevAuthTestHub
	// decided it before the dev token was created); checked again here
	// against the full gate of the requested level.
	if hostedMode && cfg.Auth.Enabled && !testMode.EnableTestIdentities {
		return nil, hostedDevAuthRefusal()
	}
	hubCfg.EnableTestIdentities = testMode.EnableTestIdentities
	hubCfg.TestAdminGate = testMode.TestAdminGate
	hubCfg.TestMode = testMode.TestMode
	hubCfg.TestAdminWebSessions = testMode.TestAdminWebSessions
	hubCfg.OfflineAdminDelegations = testMode.OfflineAdminDelegations
	hubCfg.TestDecisionDismissMinAge = testMode.DecisionDismissMinAge
	if testMode.DecisionDismissMinAge > 0 {
		slog.Warn("Decision dismiss minimum age override is ENABLED (--test-decision-dismiss-min-age). Test hubs only; MUST NOT be enabled in production!",
			"decision_dismiss_min_age", testMode.DecisionDismissMinAge.String())
	}
	if testMode.EnableTestIdentities {
		slog.Warn("Test identity issuance is ENABLED (--test-mode). Holders of test_identity.issue can create short-lived synthetic users on this hub. Use on test hubs only; MUST NOT be enabled in production!",
			"test_mode", string(testMode.TestMode.Level), "preconditions", testMode.TestMode.Preconditions)
	}
	// Workload issuer allowlist (server.hub.test_identities.workload_issuers,
	// phase X2): startup config only. A malformed list or an admin-tier
	// entry refuses startup; hub.New re-checks it with the issuer audience
	// cross-checks.
	if issuers := cfg.Hub.TestIdentityWorkloadIssuers(); len(issuers) > 0 {
		if err := config.ValidateTestIdentityWorkloadIssuers(issuers); err != nil {
			return nil, err
		}
		hubCfg.TestIdentityWorkloadIssuers = issuers
		log.Printf("Test identity workload issuers configured: %d (accepted only with --test-mode=member or above)", len(issuers))
	}

	// Test identity web sessions (WS1): the hub-local key from the test
	// infrastructure marker. A missing or unusable key only leaves web
	// sessions unavailable; it never stops startup.
	hubCfg.TestIdentityWebSessionKey = loadTestIdentityWebSessionKey(ctx, entClient, hubCfg.HubID, hubCfg.EnableTestIdentities)

	hubSrv, err := hubNewFn(hubCfg, s)
	if err != nil {
		return nil, fmt.Errorf("hub server initialization failed: %w", err)
	}
	hubSrv.SetRequestLogger(requestLogger)
	hubSrv.SetPluginManager(pluginMgr)
	hubSrv.SetIntegrationHA(cfg.Database.Driver, entClient, cfg.Database.URL)
	hubSrv.SetPluginDBMaxOpenConns(cfg.Database.PluginMaxOpenConns)
	if messageLogger != nil {
		hubSrv.SetMessageLogger(messageLogger)
	}
	if artifactLogger != nil {
		hubSrv.SetArtifactLogger(artifactLogger)
	}

	// Load notification channels from versioned settings. With operational
	// settings (any DB driver), ApplySnapshot rebuilds the registry from the
	// notifications section at startup and on every change.
	if vs, err := loadServerVersionedSettings(); err == nil && vs.Server != nil && len(vs.Server.NotificationChannels) > 0 {
		registry := hub.NewChannelRegistryFromSettings(vs.Server.NotificationChannels)
		hubSrv.SetChannelRegistry(registry)
		log.Printf("Notification channels configured: %d channel(s) registered", registry.Len())
	} else if err != nil {
		log.Printf("Warning: failed to load settings; notification channels are not configured: %v", err)
	}

	// NOTE: Message broker initialization is deferred to the main startup
	// flow (after the event publisher is set) so that StartMessageBroker
	// can create its proxy with the ChannelEventPublisher.

	// Initialize storage
	if err := initHubStorage(ctx, hubSrv, cfg, globalDir); err != nil {
		return nil, err
	}

	// Hub ID was already resolved and set during initHubServer via ServerConfig.HubID
	hubID := hubSrv.HubID()
	log.Printf("Hub instance ID: %s", hubID)
	if hubID != "" && storageBucket != "" {
		slog.Info("storage: using hub-scoped object storage paths", "hub_id", hubID, "prefix", "hubs/"+hubID+"/")
	}
	if storageBucket != "" && cfg.Hub.IsHubIDUnconfigured() {
		slog.Warn("storage: hub_id was auto-generated from hostname; "+
			"set an explicit hub_id in settings for multi-hub deployments",
			"hub_id", hubID,
			"storage_bucket", storageBucket)
	}

	// Secret backend was initialized before hub.New() and passed via
	// ServerConfig.SecretBackend so that signing keys are loaded from it
	// during server creation. Log the configured backend here.
	if secretBackend != nil {
		log.Printf("Secret backend configured: %s", cfg.Secrets.Backend)
	}

	// Initialize GCP agent identity features (token generator, service-account
	// minting, Policy Troubleshooter) according to server.hub.gcp_ambient_identity
	// and the hub mode/class default.
	initHubGCPIdentity(ctx, hubSrv, cfg, hostedMode, defaultGCPIdentityInitDeps())

	log.Printf("Database: %s (%s)", cfg.Database.Driver, config.RedactDatabaseURL(cfg.Database.Driver, cfg.Database.URL))

	// Warn once (outside the settings retry loop below) about SCION_SERVER_*
	// and SCION_SEED_* names that no loader maps to a setting, so a
	// misspelled override is not silently ignored (ptone/scion#1081). Names
	// only, never values.
	config.WarnUnmatchedSettingsEnv(slog.Default(), os.Environ(), opsettings.IsLayer1Key)

	// --- Settings-DB Phase 3: OperationalSettings wiring (§3.9) ---
	// Driver-agnostic: initOperationalSettings handles both postgres (advisory
	// locking) and SQLite (single-writer) via the existing AdvisoryLocker branch.
	//
	// Runs before resource bootstrap and storage sync so startup resource
	// hashing (e.g. hub.content_hash_v2) honors stored experiment overrides,
	// and fail-closed startup checks abort before mutating storage or spawning
	// background sync goroutines.
	//
	// Fail-closed: if settings cannot be loaded the hub must not serve ordinary
	// traffic, because a DB-persisted admin_mode=true would be invisible to this
	// process. Retry with exponential backoff to tolerate transient DB issues,
	// then fail the hub startup if all attempts are exhausted.
	// NOTE: this call and its error-return chain (up to runServerStart) is what makes
	// settings init fail-closed. Do NOT revert to the old log-and-continue
	// pattern — that would let the server accept traffic without authoritative
	// settings, silently bypassing a DB-persisted admin_mode=true.
	// See TestInitOperationalSettings_FailClosed for the regression test.
	if err := initOperationalSettingsWithRetry(ctx, cfg, hubSrv, s, globalDir); err != nil {
		return nil, fmt.Errorf("operational settings init failed after retries (driver=%s): %w",
			cfg.Database.Driver, err)
	}
	// One-time audited startup backfill for pre-existing installation-token
	// dispatch_agent triggers with empty agentRole and legacy explicit roles
	// with empty agentRoleSource (ptone/scion#9837 §4.1, R1, N1).
	runTriggerInstallationRoleBackfill(ctx, s, hubSrv)
	// One-time marker-tracked boot migration adopting legacy TZ env values and
	// stripping leaked/secret/non-allowlisted env keys from agent AppliedConfig
	// and terminal reincarnation snapshots (ptone/scion#11174). Runs here
	// because secret-name matching requires an initialized SecretBackend.
	runAppliedConfigEnvCleanup(ctx, s, hubSrv)
	// Non-fatal startup check for stored operator pricing aliases that conflict
	// with newly bundled pricing snapshots (ptone/scion#10975).
	hubSrv.CheckPricingConfigStartup(ctx)
	// Test admin tier G8, second half: no federation in the stored
	// operational settings either.
	if err := hubSrv.VerifyTestAdminFederationOff(); err != nil {
		return nil, err
	}
	// A hub that starts without the offline hub-admin delegation setting
	// ends every offline hub-admin delegation and revokes the identities
	// they issued. Nothing listens yet; a failure refuses startup.
	if err := hubSrv.EndOfflineAdminDelegationsWhenOff(ctx); err != nil {
		return nil, err
	}
	// A keyring file needs the server.secret_rotation experiment, read
	// from the operational settings just loaded; nothing listens yet.
	if err := verifyKeyringExperiment(hubSrv); err != nil {
		return nil, err
	}

	if hostedMode {
		// Hosted mode: bootstrap bundled resources directly into the Hub from
		// the binary's embedded catalog. This removes the dependency on local
		// ~/.scion directories and ensures every replica converges on the same
		// DB + storage state. Advisory lock prevents concurrent replicas from
		// racing this bootstrap (audit finding C6).
		runWithAdvisoryLock(ctx, s, store.LockBundledResources, "bundled resource bootstrap", func() {
			if err := hubSrv.BootstrapBundledResources(ctx, hub.BootstrapOptions{
				RepairStorage:   true,
				OverwritePolicy: hub.OverwriteBuiltinManaged,
			}); err != nil {
				log.Printf("Warning: bundled resource bootstrap failed: %v", err)
			}
		})
	} else {
		// Workstation mode: import from local ~/.scion directories. These were
		// refreshed from embeds earlier in the startup sequence.
		bootstrapWorkstationResources(ctx, s, hubSrv, globalDir)
	}

	// On first boot with hub-namespaced paths, copy legacy GCS objects to
	// the hub-scoped prefix so that subsequent sync/dispatch uses the
	// namespaced paths. Runs synchronously before SyncAll* calls.
	// Advisory lock prevents concurrent replicas from racing (audit finding C6).
	runWithAdvisoryLock(ctx, s, store.LockStorageMigration, "storage migration", func() {
		hubSrv.MigrateStorageOnFirstBoot(ctx)
	})

	// Reconcile resource DB manifest hashes against actual GCS content.
	// In multi-hub mode a peer hub may have uploaded newer files; this ensures
	// the local DB reflects reality before any dispatch is attempted.
	go hubSrv.SyncAllHarnessConfigsFromStorage(ctx)
	go hubSrv.SyncAllTemplatesFromStorage(ctx)

	// ptone/scion#1316 fault 3: confirm the hub's own agent_defaults resolve
	// to registered resources now that bundled resources are seeded and
	// operational settings are loaded, so a misconfigured default is a
	// startup warning rather than a silent 502 at the first agent create.
	hubSrv.ValidateStartupDefaults(ctx)

	return hubSrv, nil
}

// settingsInitMaxRetries is the number of retry attempts for operational
// settings initialization before the hub gives up and refuses to start.
const settingsInitMaxRetries = 3

// initOperationalSettingsWithRetry wraps initOperationalSettings with
// exponential backoff. If all attempts fail, it returns the last error
// so the caller can abort hub startup (fail-closed). This ensures a
// DB-persisted admin_mode=true is never bypassed due to a transient
// boot-time failure loading settings.
func initOperationalSettingsWithRetry(ctx context.Context, cfg *config.GlobalConfig, hubSrv *hub.Server, s store.Store, globalDir string) error {
	var lastErr error
	for attempt := 0; attempt <= settingsInitMaxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 2 * time.Second
			slog.Warn("Retrying operational settings init",
				"attempt", attempt+1,
				"backoff", backoff,
				"prev_error", lastErr,
			)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return fmt.Errorf("context cancelled during settings init retry: %w", ctx.Err())
			}
		}
		lastErr = initOperationalSettings(ctx, cfg, hubSrv, s, globalDir)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

// initOperationalSettings sets up the OperationalSettings service (settings-db
// §3.9). It is driver-agnostic: postgres uses advisory locking, SQLite uses the
// single-writer no-op path. It:
//  1. Acquires advisory lock "hub_settings_seed"
//  2. If no _meta row exists, seeds sections from settings.yaml (file values only)
//  3. Releases the lock
//  4. Calls Refresh to load sections
//  5. Retires stored runtime-profile timezone values (hub.RetireProfileTimezones)
//  6. Applies the snapshot
//  7. Logs any env-overridden Layer-1 keys as a WARN
func initOperationalSettings(ctx context.Context, cfg *config.GlobalConfig, hubSrv *hub.Server, s store.Store, globalDir string) error {
	// The runtime-profile timezone was removed. Scan the settings file for
	// leftover profiles.<name>.timezone keys (a raw map walk; the struct
	// field is gone) so the seed material can drop them and the retirement
	// step below can report or migrate them.
	tzScan, err := config.ScanSettingsFileProfileTimezones(globalDir)
	if err != nil {
		slog.Warn("Could not scan the settings file for removed runtime-profile timezones", "file", tzScan.Path, "error", err)
	}

	settingStore, ok := s.(store.HubSettingStore)
	if !ok {
		log.Println("WARNING: store does not implement HubSettingStore; skipping operational settings init")
		_ = hub.RetireProfileTimezones(ctx, nil, hub.ProfileTimezoneRetireInput{File: tzScan}, slog.Default())
		return nil
	}

	// Build koanf instances.
	envKoanf := config.LoadEnvKoanf()
	// Seed material never carries SCION_SERVER_* or the removed profile
	// timezone key, so the every-boot sync only seeds from defaults,
	// SCION_SEED_*, --admin-emails (D4a), and settings.yaml.
	bootstrapKoanf := config.LoadServerSeedBootstrapKoanfWithAdminEmails(serverConfigPath, tzScan.ProfileTimezones, splitCommaList(adminEmails))

	// Resolve startup experiment override seeds (server.hub.experiments +
	// SCION_SEED_SERVER_HUB_EXPERIMENTS) before syncing hub_settings. Unknown
	// registered names warn and skip; malformed syntax or invalid booleans
	// fail startup.
	seededExperiments, err := resolveStartupExperimentSeeds(cfg, os.Getenv(config.SeedExperimentsEnvVar), experiments.Default(), slog.Default())
	if err != nil {
		return fmt.Errorf("resolving startup experiment seeds: %w", err)
	}

	// --- Every-boot re-sync under advisory lock ---
	// Seed configured startup experiment overrides (and in external relay mode,
	// hub.conduit=true) before writing the _meta bootstrap sentinel so a
	// concurrently starting --role relay never observes _meta present while
	// experiments is still absent.
	var beforeMeta func(context.Context) error
	if len(seededExperiments) > 0 || (cfg != nil && cfg.Hub.Conduit.ExternalRelay()) {
		beforeMeta = func(ctx context.Context) error {
			if len(seededExperiments) > 0 {
				if err := seedStartupExperiments(ctx, settingStore, seededExperiments); err != nil {
					return fmt.Errorf("seeding startup experiments: %w", err)
				}
			}
			if cfg != nil && cfg.Hub.Conduit.ExternalRelay() {
				if err := seedExternalRelayConduitExperiment(ctx, settingStore); err != nil {
					return fmt.Errorf("bootstrapping hub.conduit for external relay mode: %w", err)
				}
			}
			return nil
		}
	}
	locker, hasLocker := s.(store.AdvisoryLocker)
	if hasLocker {
		acquired, release, err := locker.TryAdvisoryLock(ctx, store.LockHubSettingsSeed)
		if err != nil {
			return fmt.Errorf("acquiring hub_settings_seed advisory lock: %w", err)
		}
		if acquired {
			syncErr := syncHubSettingsBeforeMeta(ctx, settingStore, hubSrv, bootstrapKoanf, beforeMeta)
			if rerr := release(); rerr != nil {
				slog.Error("Failed to release hub_settings_seed advisory lock", "error", rerr)
			}
			if syncErr != nil {
				return fmt.Errorf("syncing hub settings: %w", syncErr)
			}
		} else {
			log.Println("Hub settings seed lock held by another replica; skipping sync")
		}
	} else {
		if err := syncHubSettingsBeforeMeta(ctx, settingStore, hubSrv, bootstrapKoanf, beforeMeta); err != nil {
			return fmt.Errorf("syncing hub settings: %w", err)
		}
	}

	// Run startup experiment seeding (and external-relay hub.conduit bootstrap)
	// with CAS outside the advisory-lock skip path as well, so a second
	// replica never refreshes OperationalSettings ahead of the seed write.
	if len(seededExperiments) > 0 {
		if err := seedStartupExperiments(ctx, settingStore, seededExperiments); err != nil {
			return fmt.Errorf("seeding startup experiments: %w", err)
		}
	}
	// In external relay mode, bootstrap hub.conduit=true in the DB-only
	// experiments section when no explicit override has been recorded yet.
	// Without this, a fresh database deadlocks: startConduit refuses to start
	// the Hub before any HTTP listener binds while hub.conduit is false, and
	// --role relay refuses to start with ErrExperimentOff.
	if cfg != nil && cfg.Hub.Conduit.ExternalRelay() {
		if err := seedExternalRelayConduitExperiment(ctx, settingStore); err != nil {
			return fmt.Errorf("bootstrapping hub.conduit for external relay mode: %w", err)
		}
	}

	// --- Create OperationalSettings, Refresh, and apply ---
	ops := hub.NewOperationalSettings(settingStore, bootstrapKoanf, envKoanf)
	// The admin view shows a public URL from the file/default layers,
	// not a seed value (ptone/scion#4826).
	ops.SetUnseededBootstrap(config.LoadFileBootstrapKoanf(serverConfigPath))
	// It attributes a superseded key that only the coded defaults set to
	// them, not to settings.yaml (ptone/scion#4983).
	ops.SetAboveSeedBootstrap(config.LoadFileOnlyKoanf(serverConfigPath))

	changed, err := ops.Refresh(ctx)
	if err != nil {
		return fmt.Errorf("initial operational settings refresh: %w", err)
	}
	if len(changed) > 0 {
		log.Printf("Operational settings loaded from DB: %v", changed)
	}

	// Retire stored runtime-profile timezone values once settings are
	// loaded and seeded, before the snapshot is applied and before the
	// dispatcher is wired. Non-fatal: a failure leaves the values in place
	// (nothing reads them) and the next start retries.
	if err := hub.RetireProfileTimezones(ctx, ops, hub.ProfileTimezoneRetireInput{
		DBTier:      hubSrv.IsPostgres(),
		File:        tzScan,
		SettingsDir: globalDir,
	}, slog.Default()); err != nil {
		slog.Error("Retiring runtime-profile timezones failed; will retry at the next start", "error", err)
	}

	// Migrate any legacy plaintext notification channel secrets in
	// hub_settings["notifications"] into the Hub secret store before
	// ApplySnapshot builds the ChannelRegistry. Fail-closed and non-fatal:
	// if the secret backend is unavailable, hub_settings is left untouched
	// and the next start retries.
	if err := hub.MigrateNotificationChannelSecrets(ctx, ops, hubSrv, slog.Default()); err != nil {
		slog.Error("Migrating notification channel secrets failed; will retry at the next start", "error", err)
	}

	snap := ops.Snapshot()
	hub.ApplySnapshot(hubSrv, snap)
	hub.ApplyStartupMCPFromSnapshot(hubSrv, snap)
	hub.ApplyMaintenanceFromSnapshot(hubSrv, snap)

	hubSrv.SetOperationalSettings(ops)

	// Reconcile super-admin bindings and latch demotionSafe now that the
	// effective operational settings (including DB rows and SCION_SEED_*
	// values) have been applied, before any HTTP listener binds.
	hubSrv.ReconcileStartupAdminBindings(ctx)

	// One-time image_registry warnings (ptone/scion#3916): a maintenance
	// registry that no longer applies to agent images, and settings-file
	// values a saved hub value now beats.
	hubSrv.WarnMaintenanceImageRegistryDrift()
	hubSrv.WarnShadowedImageRegistries(flatInstanceImageRegistries())
	// image_tag (ptone/scion#6625): the resolved value and its source, once;
	// later changes are logged as they are applied. Warns when a value is
	// set while hub.image_tag_setting is off (it then also suppresses the
	// version default).
	hubSrv.LogImageTag()
	// Log the effective authorized_domains source and value once at startup.
	hubSrv.LogAuthorizedDomains(snap)
	// A saved authorized_domains that differs from the deployment value
	// (before ptone/scion#6000 a saved list was not enforced).
	hubSrv.WarnAuthorizedDomainsDrift(snap)
	// A stored content URL that is not in effect (ptone/scion#7107).
	hubSrv.WarnContentURLNotInEffect()
	// A configured public_ingress.url while hub.public_ingress is off (ptone/scion#11037).
	hubSrv.WarnPublicIngressNotInEffect()
	// A stored broker_policy.admin_managed_only=true while its experiment is
	// off (ptone/scion#7829).
	hubSrv.WarnBrokerPolicyExperimentMismatch()
	// Stored access constraints remain enforced while hub.access_constraints is
	// off (ptone/scion#9080).
	hubSrv.WarnStoredAccessConstraintsExperimentOff(ctx)

	return nil
}

// hubEnabledForRole reports whether this server process runs the Hub.
// Only serverRoleHub ("hub") with hubEnabled==true runs the Hub; broker-only
// processes and serverRoleRelay ("relay") do not.
func hubEnabledForRole(role string, hubEnabled bool) bool {
	return role == serverRoleHub && hubEnabled
}

// resolveImageDigestsFile returns the effective deploy-time image digest
// manifest path, giving SCION_IMAGE_DIGESTS_FILE precedence over
// server.hub.image_digests_file.
func resolveImageDigestsFile(cfg *config.GlobalConfig) string {
	if env := config.ImageDigestsFileFromEnv(); env != "" {
		return env
	}
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Hub.ImageDigestsFile)
}

// checkLayer1ServerEnv enforces the Layer-1 SCION_SERVER_* startup contract:
//   - On hub-enabled processes (hubEnabledForRole), any Layer-1 SCION_SERVER_*
//     variable fails startup with FormatLayer1EnvError.
//   - On broker-only and --role relay processes, startup proceeds with one WARN
//     naming the ignored variables (excluding SCION_SERVER_HUB_ENDPOINT on
//     broker-only processes, where it remains accepted as the Hub URL).
func checkLayer1ServerEnv(logger *slog.Logger, environ []string, role string, hubEnabled bool) error {
	violations := config.Layer1ServerEnv(environ, opsettings.IsLayer1Key, opsettings.IsSeedableKey)
	if len(violations) == 0 {
		return nil
	}
	if hubEnabledForRole(role, hubEnabled) {
		return config.FormatLayer1EnvError(violations)
	}
	if role != serverRoleRelay {
		filtered := violations[:0]
		for _, v := range violations {
			if strings.EqualFold(v.Name, hubEndpointEnvVar) || strings.EqualFold(v.Name, mcpPublicURLEnvVar) {
				continue
			}
			filtered = append(filtered, v)
		}
		violations = filtered
	}
	if len(violations) == 0 {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	names := make([]string, len(violations))
	for i, v := range violations {
		names[i] = v.Name
	}
	logger.Warn("Ignoring Layer-1 SCION_SERVER_* variables on non-hub process",
		"role", role,
		"env_vars", names,
	)
	return nil
}

// startSettingsPropagation wires the event publisher into the OperationalSettings
// service and starts the cross-replica propagation loop (design §3.6, Phase 4).
// When OperationalSettings is nil (init failed) this is a no-op. It runs on
// every driver: on SQLite the publisher is an in-process ChannelEventPublisher
// (single replica), so propagation is effectively local self-apply plus the
// poll backstop.
func startSettingsPropagation(ctx context.Context, hubSrv *hub.Server, eventPub hub.EventPublisher) {
	ops := hubSrv.GetOperationalSettings()
	if ops == nil {
		return // OperationalSettings unavailable — no propagation possible
	}
	ops.SetEventPublisher(eventPub)
	ops.StartPropagation(ctx, hubSrv)
	slog.Info("Settings change propagation started (subscribe + poll backstop)")
}

// syncHubSettings performs every-boot re-sync of hub_settings from bootstrap
// material. For each registered section:
//   - If the row is absent or origin=="seeded": write the bootstrap doc
//     (skip-write-on-equality to avoid revision bumps and event churn),
//     except that an absent catalog section (runtimes, profiles,
//     harness_configs) with an empty bootstrap doc stays absent.
//   - If origin=="managed": skip — admin owns this section.
//
// Also runs BackfillOrigin for pre-origin rows and writes the _meta sentinel.
func syncHubSettings(ctx context.Context, s store.HubSettingStore, bootstrapKoanf *koanf.Koanf) error {
	return syncHubSettingsBeforeMeta(ctx, s, nil, bootstrapKoanf, nil)
}

func syncHubSettingsBeforeMeta(ctx context.Context, s store.HubSettingStore, hubSrv *hub.Server, bootstrapKoanf *koanf.Koanf, beforeMeta func(context.Context) error) error {
	// Backfill origin for rows created before the origin column existed.
	if err := s.BackfillOrigin(ctx); err != nil {
		return fmt.Errorf("backfilling origin: %w", err)
	}

	log.Println("Syncing hub_settings from bootstrap material...")

	for _, sec := range opsettings.Registry {
		if len(sec.KoanfPaths) == 0 {
			continue
		}

		bootstrapDoc, err := opsettings.ExtractSectionFromKoanf(bootstrapKoanf, sec.Name)
		if err != nil {
			slog.Warn("Failed to extract section for sync; skipping", "section", sec.Name, "error", err)
			continue
		}

		existing, err := s.GetHubSetting(ctx, sec.Name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("checking section %q: %w", sec.Name, err)
		}

		// For DB-backed hubs, extract sensitive notification channel params
		// from bootstrap settings into the Hub secret store before syncing
		// hub_settings so plaintext secrets never land in the database.
		// Managed rows are never overwritten and do not touch SecretBackend.
		if sec.Name == "notifications" && hubSrv != nil && (existing == nil || existing.Origin != opsettings.OriginManaged) {
			var existingVal json.RawMessage
			if existing != nil {
				existingVal = existing.Value
			}
			extracted, extractErr := hub.ExtractNotificationChannelSeed(ctx, hubSrv, bootstrapDoc, existingVal, slog.Default())
			if extractErr != nil {
				slog.Error("Extracting notification channel secrets during seed failed; skipping notifications section sync so plaintext is not stored in hub_settings", "error", extractErr)
				continue
			}
			bootstrapDoc = extracted
		}

		// The decision is opsettings.SyncedSection, shared with the rebuild
		// preflight. BackfillOrigin has already run, so the stored origin is
		// the effective one and UpdatedBy is not passed.
		var row *opsettings.SectionRow
		if existing != nil {
			row = &opsettings.SectionRow{Origin: existing.Origin, Value: existing.Value}
		}
		doc, present := opsettings.SyncedSection(sec.Name, row, bootstrapDoc)

		if existing == nil {
			// An empty catalog section is left absent: an empty stored
			// runtimes, profiles or harness_configs map means "not managed
			// in the hub", and absent says so without a row
			// (ptone/scion#5007).
			if !present {
				slog.Debug("Empty catalog section not seeded", "section", sec.Name)
				continue
			}
			// No row — create with bootstrap material.
			if _, err := s.UpsertHubSetting(ctx, sec.Name, doc, "seed", -1, "seeded"); err != nil {
				return fmt.Errorf("seeding section %q: %w", sec.Name, err)
			}
			log.Printf("  Seeded section: %s (new)", sec.Name)
			continue
		}

		// Write only when SyncedSection's document differs from the row, so
		// the write set comes from the shared rule alone: a managed row's
		// document is its own value and is never rewritten. Compare
		// semantically (not byte-for-byte) because Postgres jsonb
		// re-serializes values, changing whitespace and key ordering.
		if jsonEqual(existing.Value, doc) {
			if existing.Origin == opsettings.OriginManaged {
				slog.Debug("Skipping managed section", "section", sec.Name)
			} else {
				slog.Debug("Seeded section unchanged; skipping write", "section", sec.Name)
			}
			continue
		}

		if _, err := s.UpsertHubSetting(ctx, sec.Name, doc, "seed", -1, "seeded"); err != nil {
			return fmt.Errorf("re-syncing section %q: %w", sec.Name, err)
		}
		log.Printf("  Re-synced section: %s (content changed)", sec.Name)
	}

	if beforeMeta != nil {
		if err := beforeMeta(ctx); err != nil {
			return err
		}
	}

	// Write/update _meta sentinel.
	metaDoc, _ := json.Marshal(map[string]interface{}{
		"synced_at":    time.Now().UTC().Format(time.RFC3339),
		"seed_version": "2",
	})
	if _, err := s.UpsertHubSetting(ctx, "_meta", metaDoc, "seed", -1, "seeded"); err != nil {
		return fmt.Errorf("writing _meta sentinel: %w", err)
	}

	log.Println("Hub settings sync complete")
	return nil
}

// resolveStartupExperimentSeeds parses, validates, and merges startup
// experiment override seeds from settings.yaml (server.hub.experiments) and
// SCION_SEED_SERVER_HUB_EXPERIMENTS (comma-separated name=bool).
//
// Precedence: env > settings.yaml. Unknown experiment names (valid pattern, not
// registered in reg) are logged as warnings and skipped so rolling upgrades and
// graduated flags do not break hub startup. Malformed syntax, invalid name
// patterns, or invalid booleans return an error and fail startup.
func resolveStartupExperimentSeeds(cfg *config.GlobalConfig, envRaw string, reg *experiments.Registry, logger *slog.Logger) (map[string]bool, error) {
	if logger == nil {
		logger = slog.Default()
	}
	var yamlRaw map[string]bool
	if cfg != nil {
		yamlRaw = cfg.Hub.Experiments
	}
	validYAML, unknownYAML, err := experiments.ValidateSeedOverrides(reg, yamlRaw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.HubExperimentsKey, err)
	}
	for _, name := range unknownYAML {
		logger.Warn("Ignoring unknown experiment in settings seed",
			"setting", config.HubExperimentsKey,
			"experiment", name)
	}

	envParsed, err := experiments.ParseSeedOverrides(envRaw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.SeedExperimentsEnvVar, err)
	}
	validEnv, unknownEnv, err := experiments.ValidateSeedOverrides(reg, envParsed)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.SeedExperimentsEnvVar, err)
	}
	for _, name := range unknownEnv {
		logger.Warn("Ignoring unknown experiment in environment seed",
			"env_var", config.SeedExperimentsEnvVar,
			"experiment", name)
	}

	return experiments.MergeSeedOverrides(validYAML, validEnv), nil
}

// seedStartupExperiments writes configured startup experiment overrides into
// the DB-only "experiments" hub_settings row using compare-and-swap:
//   - If the row is absent, creates it with origin "seeded" and updated_by "seed".
//   - If the row exists with origin "seeded", adds only keys absent from the
//     stored overrides map (preserving already-seeded entries).
//   - If the row exists with origin "managed" (admin-edited via API/UI) or is
//     malformed, leaves it untouched so seeding never fights admin changes or
//     bypasses fail-closed handling.
func seedStartupExperiments(ctx context.Context, s store.HubSettingStore, overrides map[string]bool) error {
	if len(overrides) == 0 {
		return nil
	}
	const (
		sectionName    = "experiments"
		maxCASAttempts = 5
	)
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		existing, err := s.GetHubSetting(ctx, sectionName)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("reading %q setting: %w", sectionName, err)
		}
		if existing == nil {
			doc, err := json.Marshal(opsettings.ExperimentsSettings{
				Overrides: overrides,
			})
			if err != nil {
				return fmt.Errorf("marshaling %q seed: %w", sectionName, err)
			}
			if errs := opsettings.Validate(sectionName, doc); len(errs) > 0 {
				return fmt.Errorf("validating %q seed: %v", sectionName, errs)
			}
			if _, err := s.UpsertHubSetting(ctx, sectionName, doc, "seed", 0, opsettings.OriginSeeded); err != nil {
				if errors.Is(err, store.ErrRevisionConflict) {
					continue
				}
				return fmt.Errorf("seeding %q: %w", sectionName, err)
			}
			names := make([]string, 0, len(overrides))
			for k := range overrides {
				names = append(names, k)
			}
			sort.Strings(names)
			log.Printf("  Seeded experiments: %s", strings.Join(names, ", "))
			return nil
		}

		parsed, malformed := opsettings.ParseExperimentsDoc(existing.Value)
		if malformed {
			return nil
		}
		// Never modify an admin-managed row (including pre-origin rows last
		// written by a non-seed actor).
		if existing.Origin == opsettings.OriginManaged || (existing.Origin == "" && existing.UpdatedBy != "" && existing.UpdatedBy != "seed") {
			return nil
		}

		merged := make(map[string]bool, len(parsed.Overrides)+len(overrides))
		for k, v := range parsed.Overrides {
			merged[k] = v
		}
		var added []string
		for k, v := range overrides {
			if _, present := merged[k]; !present {
				merged[k] = v
				added = append(added, k)
			}
		}
		if len(added) == 0 {
			return nil
		}
		sort.Strings(added)

		doc, err := json.Marshal(opsettings.ExperimentsSettings{Overrides: merged})
		if err != nil {
			return fmt.Errorf("marshaling merged %q seed: %w", sectionName, err)
		}
		if errs := opsettings.Validate(sectionName, doc); len(errs) > 0 {
			return fmt.Errorf("validating merged %q seed: %v", sectionName, errs)
		}
		if _, err := s.UpsertHubSetting(ctx, sectionName, doc, "seed", existing.Revision, opsettings.OriginSeeded); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				continue
			}
			return fmt.Errorf("updating %q seed: %w", sectionName, err)
		}
		log.Printf("  Seeded additional experiments: %s", strings.Join(added, ", "))
		return nil
	}
	return fmt.Errorf("seeding %q: %w", sectionName, store.ErrRevisionConflict)
}

// seedExternalRelayConduitExperiment ensures the "hub.conduit" experiment is
// enabled in hub_settings when server.hub.conduit.relay_mode is "external" and
// no explicit "hub.conduit" override (true or false) has been recorded yet.
//
// Why: "experiments" is DB-only (KoanfPaths nil) and although "hub.conduit"
// compiles to default-on, hosted HA deployments can override it to default-off
// via SetConduitDeploymentDefault when HA prerequisites are unmet
// (ptone/scion#9491, ptone/scion#9537). On a fresh database in
// external relay mode, both Hub (errConduitExternalNeedsExperiment) and
// --role relay (ErrExperimentOff) refuse to start before binding an HTTP
// listener if hub.conduit is off. Seeding hub.conduit=true only when absent
// breaks the fresh-DB deadlock while preserving explicit admin overrides
// ("hub.conduit": false) and leaving malformed documents untouched
// (fail-closed).
func seedExternalRelayConduitExperiment(ctx context.Context, s store.HubSettingStore) error {
	const (
		sectionName    = "experiments"
		conduitExpName = "hub.conduit"
		maxCASAttempts = 5
	)
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		existing, err := s.GetHubSetting(ctx, sectionName)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("reading %q setting: %w", sectionName, err)
		}
		if existing == nil {
			doc, err := json.Marshal(opsettings.ExperimentsSettings{
				Overrides: map[string]bool{conduitExpName: true},
			})
			if err != nil {
				return fmt.Errorf("marshaling %q seed: %w", sectionName, err)
			}
			if _, err := s.UpsertHubSetting(ctx, sectionName, doc, "seed", 0, opsettings.OriginSeeded); err != nil {
				if errors.Is(err, store.ErrRevisionConflict) {
					continue
				}
				return fmt.Errorf("seeding %q: %w", sectionName, err)
			}
			log.Println("  Seeded hub.conduit=true in experiments (server.hub.conduit.relay_mode is external)")
			return nil
		}

		parsed, malformed := opsettings.ParseExperimentsDoc(existing.Value)
		if malformed {
			return nil
		}
		if _, explicit := parsed.Overrides[conduitExpName]; explicit {
			return nil
		}

		merged := make(map[string]bool, len(parsed.Overrides)+1)
		for k, v := range parsed.Overrides {
			merged[k] = v
		}
		merged[conduitExpName] = true
		doc, err := json.Marshal(opsettings.ExperimentsSettings{Overrides: merged})
		if err != nil {
			return fmt.Errorf("marshaling merged %q setting: %w", sectionName, err)
		}
		if errs := opsettings.Validate(sectionName, doc); len(errs) > 0 {
			return nil
		}

		origin := existing.Origin
		if origin == "" {
			origin = opsettings.OriginSeeded
		}
		updatedBy := "seed"
		if existing.UpdatedBy != "" && origin == opsettings.OriginManaged {
			updatedBy = existing.UpdatedBy
		}
		if _, err := s.UpsertHubSetting(ctx, sectionName, doc, updatedBy, existing.Revision, origin); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				continue
			}
			return fmt.Errorf("updating %q: %w", sectionName, err)
		}
		log.Println("  Enabled hub.conduit=true in experiments (server.hub.conduit.relay_mode is external)")
		return nil
	}
	return fmt.Errorf("seeding %q: %w", sectionName, store.ErrRevisionConflict)
}

// jsonEqual compares two JSON documents semantically, ignoring whitespace
// and key ordering differences (as Postgres jsonb re-serializes values).
// Both inputs must come through json.Unmarshal so numeric types are
// consistently float64. If either path changes to produce integer types
// (e.g. a custom decoder), semantically equal values could compare unequal.
func jsonEqual(a, b json.RawMessage) bool {
	var aVal, bVal interface{}
	if err := json.Unmarshal(a, &aVal); err != nil {
		return bytes.Equal(a, b)
	}
	if err := json.Unmarshal(b, &bVal); err != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(aVal, bVal)
}

const (
	s3AccessKeySecretName = "S3_ACCESS_KEY_ID"
	s3SecretAccessKeyName = "S3_SECRET_ACCESS_KEY"
)

var errHalfConfiguredS3Credentials = errors.New("S3 static credentials in SecretBackend are half-configured: both S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set and non-empty")

func lookupHubSecretValue(ctx context.Context, sb secret.SecretBackend, hubID, name string) (string, bool, error) {
	sv, err := sb.Get(ctx, name, store.ScopeHub, hubID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	return sv.Value, true, nil
}

// resolveS3StorageCredentials resolves optional static S3 credentials from the
// Hub SecretBackend (store.ScopeHub). If both S3_ACCESS_KEY_ID and
// S3_SECRET_ACCESS_KEY are set and non-empty, they are returned. If only one is
// present (or either is blank), it fails closed with
// errHalfConfiguredS3Credentials rather than silently falling through to
// ambient IAM credentials. If neither is found, (nil, nil) is returned so the
// AWS SDK v2 default credential chain runs.
func resolveS3StorageCredentials(ctx context.Context, sb secret.SecretBackend, hubID string) (*storage.Credentials, error) {
	if sb == nil || hubID == "" {
		return nil, nil
	}
	accessKey, hasAccessKey, err := lookupHubSecretValue(ctx, sb, hubID, s3AccessKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve %s from SecretBackend: %w", s3AccessKeySecretName, err)
	}
	secretKey, hasSecretKey, err := lookupHubSecretValue(ctx, sb, hubID, s3SecretAccessKeyName)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve %s from SecretBackend: %w", s3SecretAccessKeyName, err)
	}
	if !hasAccessKey && !hasSecretKey {
		return nil, nil
	}
	if !hasAccessKey || !hasSecretKey || strings.TrimSpace(accessKey) == "" || strings.TrimSpace(secretKey) == "" {
		return nil, errHalfConfiguredS3Credentials
	}
	return &storage.Credentials{
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
	}, nil
}

// resolveStorageProvider returns the effective storage provider for sc.
// When a bucket is configured and the provider is unset or still at the
// default "local", it defaults to GCS.
func resolveStorageProvider(sc config.StorageConfig) storage.Provider {
	p := storage.ParseProvider(sc.Provider)
	if strings.TrimSpace(sc.Bucket) != "" && (p == "" || p == storage.ProviderLocal) {
		return storage.ProviderGCS
	}
	return p
}

// initHubStorage initializes the storage backend for the Hub server.
// In hosted mode with a bucket configured (or in hosted HA mode), remote
// storage failures fail closed rather than falling back to local storage.
// In non-hosted mode, if the configured remote provider fails or lacks a
// bucket, it logs a warning and falls back first to the explicitly configured
// local directory (--storage-dir / cfg.Storage.LocalPath), and then to
// ~/.scion/storage.
func initHubStorage(ctx context.Context, hubSrv *hub.Server, cfg *config.GlobalConfig, globalDir string) error {
	var sc config.StorageConfig
	var hubID string
	if hubSrv != nil {
		hubID = hubSrv.HubID()
	}
	if cfg != nil {
		sc = cfg.Storage
		if hubID == "" {
			hubID = cfg.Hub.ResolveHubID()
		}
	}
	if sc.Provider == "" {
		sc.Provider = storageProvider
	}
	if sc.Bucket == "" {
		sc.Bucket = storageBucket
	}
	if sc.LocalPath == "" {
		sc.LocalPath = storageDir
	}

	provider := resolveStorageProvider(sc)
	bucket := strings.TrimSpace(sc.Bucket)
	dir := sc.LocalPath
	region := sc.Region
	endpoint := sc.Endpoint
	forcePathStyle := sc.ForcePathStyle
	failClosed := hostedHAGuardsRequired(cfg) || (hostedMode && bucket != "")

	if storage.IsRemoteObjectProvider(provider) {
		if bucket == "" {
			err := fmt.Errorf("%s storage requires a bucket", provider)
			if failClosed {
				return fmt.Errorf("failed to initialize required %s storage: %w", provider, err)
			}
			log.Printf("Warning: %v, falling back to local", err)
		} else {
			log.Printf("Initializing %s storage with bucket: %s", provider, bucket)
			storageCfg := storage.Config{
				Provider:       provider,
				Bucket:         bucket,
				Region:         region,
				Endpoint:       endpoint,
				ForcePathStyle: forcePathStyle,
			}
			var credErr error
			if provider == storage.ProviderS3 {
				if hostedMode && endpoint != "" {
					if u, parseErr := url.Parse(endpoint); parseErr == nil && strings.EqualFold(u.Scheme, "http") {
						slog.Warn("storage: S3 endpoint uses unencrypted http:// in hosted mode",
							"provider", provider, "bucket", bucket, "endpoint_host", u.Host)
					}
				}
				var sb secret.SecretBackend
				if hubSrv != nil {
					sb = hubSrv.GetSecretBackend()
				}
				creds, err := resolveS3StorageCredentials(ctx, sb, hubID)
				if err != nil {
					if errors.Is(err, errHalfConfiguredS3Credentials) {
						return fmt.Errorf("failed to initialize %s storage: %w", provider, err)
					}
					credErr = err
				} else {
					storageCfg.Credentials = creds
				}
			}
			if credErr != nil {
				if failClosed {
					return fmt.Errorf("failed to initialize required %s storage: %w", provider, credErr)
				}
				log.Printf("Warning: failed to resolve %s storage credentials, falling back to local: %v", provider, credErr)
			} else {
				stor, err := storage.New(ctx, storageCfg)
				if err != nil {
					if failClosed {
						return fmt.Errorf("failed to initialize required %s storage: %w", provider, err)
					}
					log.Printf("Warning: failed to initialize %s storage, falling back to local: %v", provider, err)
				} else {
					hubSrv.SetStorage(stor)
					log.Printf("%s storage configured: %s://%s", provider, storage.URIScheme(provider), bucket)
					return nil
				}
			}
		}
	} else if provider != "" && provider != storage.ProviderLocal {
		err := fmt.Errorf("unsupported storage provider %q", provider)
		if failClosed {
			return fmt.Errorf("failed to initialize required storage: %w", err)
		}
		log.Printf("Warning: %v, falling back to local", err)
	}

	if failClosed && bucket != "" {
		return fmt.Errorf("refusing to fall back to local storage in hosted mode with bucket %q configured (provider=%q)", bucket, provider)
	}

	if dir != "" {
		if bucket != "" {
			slog.Warn("storage: bucket is configured but falling back to local storage",
				"bucket", bucket, "provider", provider, "local_path", dir)
			log.Printf("WARNING: storage bucket %q is configured (provider=%q), but falling back to local filesystem storage at: %s", bucket, provider, dir)
		}
		log.Printf("Initializing local storage at: %s", dir)
		storageCfg := storage.Config{
			Provider:  storage.ProviderLocal,
			LocalPath: dir,
		}
		stor, err := storage.New(ctx, storageCfg)
		if err != nil {
			log.Printf("Warning: failed to initialize local storage, falling back to default: %v", err)
		} else {
			hubSrv.SetStorage(stor)
			log.Printf("Local storage configured: %s", dir)
			return nil
		}
	}

	// Always set up a local filesystem fallback so that template bootstrap
	// and other storage-dependent features work even when no explicit
	// storage backend is configured (or the configured one failed).
	defaultStorageDir := filepath.Join(globalDir, "storage")
	if bucket != "" {
		slog.Warn("storage: bucket is configured but falling back to local storage",
			"bucket", bucket, "provider", provider, "local_path", defaultStorageDir)
		log.Printf("WARNING: storage bucket %q is configured (provider=%q), but falling back to local filesystem storage at: %s", bucket, provider, defaultStorageDir)
	} else if dir == "" {
		log.Printf("WARNING: No storage backend configured. Using local filesystem storage at: %s", defaultStorageDir)
		log.Printf("  For production use, configure --storage-bucket (remote object storage) or --storage-dir (explicit local path)")
	}
	storageCfg := storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: defaultStorageDir,
		Bucket:    "local",
	}
	stor, err := storage.New(ctx, storageCfg)
	if err != nil {
		log.Printf("Warning: failed to initialize local storage fallback: %v", err)
		return nil
	}
	hubSrv.SetStorage(stor)
	log.Printf("Local storage configured: %s", defaultStorageDir)
	return nil
}

// newEventPublisher selects the event publisher backend based on the configured
// database driver. With Postgres it returns a PostgresEventPublisher
// (cross-replica LISTEN/NOTIFY); otherwise it returns the in-process
// ChannelEventPublisher. If the Postgres publisher cannot be started in hosted
// HA mode startup fails closed because in-process events cannot cross replicas.
func newEventPublisher(ctx context.Context, cfg *config.GlobalConfig, dbRec dbmetrics.Recorder) (hub.EventPublisher, error) {
	if strings.EqualFold(cfg.Database.Driver, "postgres") {
		if dbRec == nil {
			dbRec = dbmetrics.NewDisabled()
		}
		pub, err := startPostgresEventPublisher(ctx, cfg.Database.URL, dbRec, logging.Subsystem("hub.events"), hub.WithEventPoolMaxConns(cfg.Database.EventPoolMaxConns))
		if err != nil {
			if hostedHAGuardsRequired(cfg) {
				return nil, fmt.Errorf("failed to start required Postgres event publisher: %w", err)
			}
			log.Printf("WARNING: failed to start Postgres event publisher (%v); falling back to in-process events. Cross-replica SSE will not work.", err)
			return hub.NewChannelEventPublisher(), nil
		}
		log.Printf("Using Postgres LISTEN/NOTIFY event publisher")
		return pub, nil
	}
	return hub.NewChannelEventPublisher(), nil
}

// newCommandBus selects the command bus backend. With Postgres it returns a
// PostgresCommandBus (LISTEN/NOTIFY on scion_broker_cmd); otherwise it returns
// a no-op bus (single-process SQLite always owns all brokers locally).
//
// If the Postgres bus cannot start, the hub normally falls back to the
// no-op bus. In hosted HA with hub.conduit explicitly overridden on, that is
// a startup error instead (C8): cross-replica conduit routing and dispatch
// depend on the listener, so a replica without it must not serve. When
// hub.conduit is not an explicit override, startup falls back to the no-op
// bus and configureConduitDeploymentDefault sets the deployment default off.
func newCommandBus(ctx context.Context, cfg *config.GlobalConfig, hubSrv *hub.Server) (hub.CommandBus, error) {
	if !strings.EqualFold(cfg.Database.Driver, "postgres") {
		return hub.NoopCommandBus{}, nil
	}
	ownsLocally := func(brokerID string) bool {
		mgr := hubSrv.GetControlChannelManager()
		if mgr == nil {
			return false
		}
		return mgr.IsConnected(brokerID)
	}
	bus, err := startPostgresCommandBus(ctx, cfg.Database.URL, ownsLocally, hubSrv.EnqueueReconcileBroker, logging.Subsystem("hub.commandbus"), hub.WithCommandBusMaxConns(cfg.Database.CommandBusMaxConns))
	if err != nil {
		overrideVal, explicit, _ := hubSrv.ConduitOverrideState()
		if explicit && overrideVal && hostedHAGuardsRequired(cfg) {
			return nil, fmt.Errorf("postgres command bus startup failed (hosted HA with hub.conduit on): %w", err)
		}
		log.Printf("WARNING: failed to start Postgres command bus (%v); falling back to no-op. Cross-replica dispatch signals will not work.", err)
		return hub.NoopCommandBus{}, nil
	}
	log.Printf("Using Postgres command bus on channel scion_broker_cmd")
	return bus, nil
}

// startPostgresEventPublisher starts the Postgres event publisher (a test seam).
var startPostgresEventPublisher = func(ctx context.Context, dsn string, metrics dbmetrics.Recorder, logger *slog.Logger, opts ...hub.PostgresEventPublisherOption) (hub.EventPublisher, error) {
	return hub.NewPostgresEventPublisher(ctx, dsn, metrics, logger, opts...)
}

// injectPluginDatabaseCreds adds Postgres database wiring keys to hubCreds for
// hub-managed broker plugins. It is a no-op for SQLite.
func injectPluginDatabaseCreds(hubCreds map[string]string, db config.DatabaseConfig) {
	if db.Driver != "" && db.Driver != "sqlite" {
		hubCreds["database_driver"] = db.Driver
		hubCreds["database_url"] = db.URL
		if db.PluginMaxOpenConns > 0 {
			hubCreds["database_max_open_conns"] = strconv.Itoa(db.PluginMaxOpenConns)
		}
	}
}

// startPostgresCommandBus starts the Postgres command bus (a test seam).
var startPostgresCommandBus = func(ctx context.Context, dsn string, ownsLocally func(string) bool, reconcile func(context.Context, string), logger *slog.Logger, opts ...hub.PostgresCommandBusOption) (hub.CommandBus, error) {
	return hub.NewPostgresCommandBus(ctx, dsn, ownsLocally, reconcile, logger, opts...)
}

// hubNewFn constructs the hub.Server inside initHubServer (a test seam so
// startup-ordering tests can arm guards on ServerConfig before hub.New runs).
var hubNewFn = hub.New

// startHubCommandBusAndConduit runs the hub's command-bus, deployment-default,
// shutdown-mark, and Conduit startup sequence in the required order:
// newCommandBus → SetCommandBus → configureConduitDeploymentDefault →
// startConduit. Extracted from runServerStart so tests can drive the exact
// production sequence with the early-resolution guard armed.
func startHubCommandBusAndConduit(ctx context.Context, shutdownSeq *serverShutdownSequence, cfg *config.GlobalConfig, hubSrv *hub.Server, hubEndpoint string, frontShutdownHooks hub.ShutdownHooks, wg *sync.WaitGroup, errCh chan<- error) error {
	// Wire command bus for cross-node dispatch (B2-4).
	cmdBus, err := newCommandBus(ctx, cfg, hubSrv)
	if err != nil {
		return err
	}
	hubSrv.SetCommandBus(cmdBus)

	// Decide the hub.conduit deployment default once, after newCommandBus
	// and before startConduit (ptone/scion#9491).
	_, cmdBusNoop := cmdBus.(hub.NoopCommandBus)
	configureConduitDeploymentDefault(cfg, hubSrv, hubEndpoint, !cmdBusNoop)

	// Conduit relay (hub.conduit): after operational settings are
	// loaded (initHubServer) and before the background services start,
	// which register the registry singleton only when a relay runs.
	// Mark the hub shutting down first when the shutdown begins
	// (/readyz 503, new work refused, streams ended).
	shutdownSeq.addStep(shutdownPhaseMark, hubSrv.BeginShutdown)
	hubSrv.SetShutdownHooks(frontShutdownHooks)

	return startConduit(ctx, shutdownSeq, cfg, hubSrv, hubEndpoint, wg, errCh)
}

// initWebServer creates and configures the Web server. The provided context is
// threaded to the event publisher so that the Postgres LISTEN/NOTIFY goroutine
// is cancelled cleanly on shutdown, preventing connection leaks.
func initWebServer(ctx context.Context, cfg *config.GlobalConfig, hubSrv *hub.Server, devAuthToken string, base resolvedWebBaseURL, adminMode bool, maintenanceMessage string, requestLogger *slog.Logger, dbRec dbmetrics.Recorder, globalDir string) (*hub.WebServer, error) {
	webHost := webListenHost(cfg)

	// Refuse to start when dev auth is enabled on a non-loopback interface.
	// Dev auth signs browsers in as admin — exposing it on a public
	// address would create an unauthenticated admin endpoint. Startup runs
	// the same check earlier (webStartupPreflight); this one stays as
	// defense in depth.
	if devAuthToken != "" && !hub.IsLoopbackHost(webHost) {
		return nil, devAuthBindError(webHost)
	}

	// The web base URL was resolved once at startup (webStartupPreflight;
	// operator inputs only, never the settings database). The listener
	// check runs again here as defense in depth.
	if err := checkWebBaseURLListener(base, webHost, webPort); err != nil {
		return nil, err
	}
	baseURL := base.URL

	// Allow env var overrides for session/OAuth config
	sessionSecret := resolveSessionSecret()
	if sessionSecret == "" && serverKeyringFromFile() == nil && !hostedMode && globalDir != "" {
		var err error
		sessionSecret, err = ensureWorkstationSessionSecret(globalDir)
		if err != nil {
			return nil, err
		}
	}

	// Construct proxy authenticator for the web server when auth mode is "proxy".
	// This mirrors the construction in initHubServer — both need the same authenticator.
	var webProxyAuth hub.ProxyAuthenticator
	if cfg.Auth.Mode == "proxy" {
		if cfg.Auth.Proxy == nil {
			return nil, fmt.Errorf("auth.mode=proxy requires auth.proxy configuration")
		}
		switch cfg.Auth.Proxy.Provider {
		case "iap":
			if cfg.Auth.Proxy.IAP == nil || cfg.Auth.Proxy.IAP.Audience == "" {
				return nil, fmt.Errorf("auth.proxy.iap.audience is required when auth.mode=proxy and provider=iap")
			}
			webProxyAuth = &hub.IAPAuthenticator{
				Audience: cfg.Auth.Proxy.IAP.Audience,
				Issuer:   cfg.Auth.Proxy.IAP.Issuer,
				JWKSURL:  cfg.Auth.Proxy.IAP.JWKSURL,
			}
		case "jwt":
			jwtAuth, err := newJWTProxyAuthenticator(cfg.Auth.Proxy.JWT)
			if err != nil {
				return nil, err
			}
			webProxyAuth = jwtAuth
		case "header":
			return nil, fmt.Errorf(`auth.proxy.provider "header" is not supported; use "iap" or "jwt"`)
		default:
			return nil, fmt.Errorf("unsupported auth.proxy.provider: %q", cfg.Auth.Proxy.Provider)
		}
	}

	// Same configured platform/transport auth service account that guards
	// Server.provisionUser and GoogleIdentityResolver.Resolve (see
	// initHubServer): the web proxy-auth path does its own find-or-create and
	// needs the identical check.
	//
	// cfg.Auth is GlobalConfig.Auth, a DevAuthConfig value (not a pointer),
	// so cfg.Auth itself is never nil here or anywhere else in this file
	// (see, e.g., the unguarded cfg.Auth.Enabled / cfg.Auth.Mode reads
	// throughout initHubServer and initWebServer). Only its nested pointer
	// fields — Transport and Proxy — can be nil, which is what the checks
	// here and elsewhere in this file guard against.
	var webPlatformAuthSA string
	if cfg.Auth.Transport != nil {
		webPlatformAuthSA = cfg.Auth.Transport.PlatformAuthSA
	}

	// The same proxy driver principals the hub gets (WS2), checked the same
	// way, so the web server never runs with a list the hub would refuse.
	webProxyDrivers, webDriversErr := config.ValidateProxyDriverConfig(cfg.Auth.Mode, cfg.Auth.Proxy.ProxyDriverPrincipals())
	if webDriversErr != nil {
		return nil, webDriversErr
	}

	webCfg := hub.WebServerConfig{
		Port:                 webPort,
		Host:                 webHost,
		AssetsDir:            webAssetsDir,
		SessionSecret:        sessionSecret,
		SigningRing:          serverSigningRingFromFile(),
		BaseURL:              baseURL,
		DevAuthToken:         devAuthToken,
		AuthMode:             cfg.Auth.Mode,
		AdminMode:            adminMode,
		MaintenanceMessage:   maintenanceMessage,
		EnableTestLogin:      enableTestLogin,
		EnableDebugEndpoints: enableDebugEndpoints,
		ProxyAuthenticator:   webProxyAuth,
		PlatformAuthSA:       webPlatformAuthSA,
		SlowRequestThreshold: cfg.SlowRequestThreshold,
		PerfTrace:            cfg.Hub.PerfTrace,
		// Events stream bounds (ptone/scion#5230): the maximum age is
		// clamped to the declared platform request timeout here and
		// jittered per stream by the web server.
		SSEMaxConnectionAge:  sseMaxConnectionAgeSetting(cfg),
		SSEHeartbeatInterval: sseHeartbeatIntervalSetting(cfg),
		SSEMaxStreamsPerUser: sseMaxStreamsPerUserSetting(cfg),

		ProxyDriverPrincipals:    webProxyDrivers,
		ProxyDriverTokenAudience: cfg.Auth.Proxy.ProxyDriverTokenAudience(),
	}
	if enableDebugEndpoints {
		slog.Warn("Diagnostic endpoints are enabled (--enable-debug-endpoints). Use for local development only.")
	}
	if enableTestLogin {
		slog.Warn("Test login endpoint is enabled (--enable-test-login). This allows bypass of authentication and MUST NOT be used in production!")
	}
	webSrv := hub.NewWebServer(webCfg)
	webSrv.SetRequestLogger(requestLogger)

	// Create shared event publisher for real-time SSE
	eventPub, err := newEventPublisher(ctx, cfg, dbRec)
	if err != nil {
		return nil, err
	}
	webSrv.SetEventPublisher(eventPub)

	// Wire Hub services into WebServer if Hub is enabled
	if hubSrv != nil {
		hubSrv.SetEventPublisher(eventPub)
		startSettingsPropagation(ctx, hubSrv, eventPub)
		wireWebEventStreamMetrics(webSrv, hubSrv)
		webSrv.SetAccessSettingsProvider(hubSrv)
		webSrv.SetProfilingSettingsProvider(hubSrv)
		webSrv.SetBrandingSettingsProvider(hubSrv)
		webSrv.SetOAuthService(hubSrv.GetOAuthService())
		webSrv.SetStore(hubSrv.GetStore())
		webSrv.SetUserTokenService(hubSrv.GetUserTokenService())
		webSrv.SetMaintenanceState(hubSrv.GetMaintenanceState())
		webSrv.SetDemotionSafe(hubSrv.GetDemotionSafe())
		webSrv.SetAuthzService(hubSrv.GetAuthzService())
		webSrv.SetTestIdentityWebSessions(hubSrv)
		webSrv.SetViewAsMemberHub(hubSrv)
		webSrv.SetPresenceLogoutHub(hubSrv)
		webSrv.SetMultiIdentityHub(hubSrv)
		webSrv.MountHubAPI(hubSrv.Handler(), hubSrv.CleanupBackgroundResources)

		localHubSrv := hubSrv
		webSrv.SetHubHealthProvider(func(ctx context.Context) interface{} {
			return localHubSrv.GetHealthInfo(ctx)
		})
	}

	return webSrv, nil
}

// logSharedDirStorageStartup is the pure half of the Phase 2 item 5 startup
// summary: given the server section of the global settings, it warns about
// set-but-ignored fields of the deprecated server.shared_dir_storage.nfs
// block and logs exactly one line describing the broker's shared-dir
// Layout (config.SharedDirStorageLayout, the one every runtime places
// shared dirs on) when it is on a shared backend, via logf so it's
// testable without a real logger. The local backend logs nothing; a
// storage block that cannot be resolved logs one warning.
func logSharedDirStorageStartup(srv *config.V1ServerConfig, logf func(format string, args ...interface{})) {
	if srv == nil {
		return
	}
	if ignored := srv.SharedDirStorage.IgnoredNFSFields(); len(ignored) > 0 {
		logf("Warning: server.shared_dir_storage.nfs sets %s, which shared_dir_storage does not use (design deploy-config-explore §3.2.1)",
			strings.Join(ignored, ", "))
	}
	layout, split, err := config.SharedDirStorageLayout(srv)
	if err != nil {
		logf("Warning: shared-dir storage: %v", err)
		return
	}
	if !layout.Backend.Shared() {
		return
	}
	source := config.ProjectStorageKey
	if split {
		source = "server.shared_dir_storage (legacy split: workspaces are not on this share)"
	}
	logf("shared-dir storage layout: backend=%s host_base=%s subpath_root=%s claim=%q (from %s)",
		layout.Backend, layout.HostBase, layout.SubPathRoot, layout.Share.PVName, source)
}

var logSharedDirStorageStartupGuard sync.Once

// loadAndLogSharedDirStorageStartup is logSharedDirStorageStartupOnce's
// impure half, factored out so a test can call it directly -- as many times
// as it likes, with a captured logf -- without the once-per-process guard
// making every call after the first a no-op. It loads global settings the
// same env-free, global-only way the Start path does (config.LoadGlobalSettingsWithOverlay,
// never LoadEffectiveSettings, so this can never be influenced by a
// project's own settings.yaml) and forwards to logSharedDirStorageStartup
// and logHomeStorageStartup.
//
// A settings-load error here never fails startup, but if the file that
// failed to load plausibly configured shared-dir placement at all
// (config.SharedDirPlacementKeys), that is worth one warning line at
// startup -- the broker's Start path and the hub's resolvers both fail
// closed on this same condition once a request/agent-start actually needs
// it, so this is the heads-up an operator sees before that happens.
func loadAndLogSharedDirStorageStartup(logf func(format string, args ...interface{})) {
	globalSettings, _, gErr := config.LoadGlobalSettingsWithOverlay()
	if gErr != nil {
		if key := config.MentionedSharedDirPlacementKey(config.GlobalSettingsMentions); key != "" {
			logf("Warning: server.%s: global settings failed to load (%v); "+
				"shared-dir storage will not take effect until this is fixed", key, gErr)
		}
		return
	}
	if globalSettings == nil {
		return
	}
	logSharedDirStorageStartup(globalSettings.Server, logf)
	logHomeStorageStartup(globalSettings, logf)
	logK8sNFSVolumeStartup(globalSettings, logf)
}

// logK8sNFSVolumeStartup logs, when the default runtime is Kubernetes and
// project storage is nfs with no shares[0].pv_name, that agent pods mount
// the share inline (one NFS volume per directory, by server path, with no
// mount options), and that NFS homes are refused at agent start in that
// case. It checks configuration only and never fails startup.
func logK8sNFSVolumeStartup(gs *config.VersionedSettings, logf func(format string, args ...interface{})) {
	if gs == nil || gs.Server == nil {
		return
	}
	if _, rtType, err := gs.ResolveRuntime(""); err != nil || !kubernetesRuntimeType(rtType) {
		return
	}
	ps, _, err := config.ResolveProjectStorage(gs.Server)
	if err != nil {
		return
	}
	layout, err := config.ProjectStorageLayout(ps, config.DefaultVolumeMountBase)
	if err != nil || layout.Backend != projectfs.BackendNFS || layout.Share.PVName != "" {
		return
	}
	logf("k8s NFS volumes: inline, by server path; no mount options; set shares[0].pv_name to use an operator PV " +
		"(this broker must mount the export, writable, to create each directory before the pod starts)")
	if gs.ResolveHomeStorage().Backend == config.HomeStorageBackendNFS {
		logf("home_storage nfs: Kubernetes agent starts are refused while nfs.shares[0].pv_name is unset (inline pod volumes do not carry NFS homes yet)")
	}
}

// logHomeStorageStartup logs a warning for an invalid server.home_storage
// block or one whose waits do not fit the hub's start window, and one line
// when the global home storage is nfs. It checks configuration only; it
// never fails startup and never touches the export. A broker host mount
// needed by the broker leaf mode is checked when an agent using it starts,
// so a missing mount never affects startup or agents on other runtimes.
// The hub.k8s_nfs_home experiment is decided by the hub at each dispatch
// and is not shown here.
func logHomeStorageStartup(gs *config.VersionedSettings, logf func(format string, args ...interface{})) {
	if gs == nil || gs.Server == nil {
		return
	}
	if err := gs.Server.ValidateEffectiveHomeStorage(); err != nil {
		logf("Warning: %v", err)
		return
	}
	for _, w := range config.HomeStorageWindowWarnings(gs.Server.EffectiveHomeStorage()) {
		logf("Warning: %s", w)
	}
	if r := gs.ResolveHomeStorage(); r.Backend == config.HomeStorageBackendNFS {
		logf("home_storage: backend=nfs (from %s), leaf=%s (Kubernetes agents only)", r.BackendSource, r.Leaf)
	}
}

// logSharedDirStorageStartupOnce calls loadAndLogSharedDirStorageStartup
// exactly once per process, regardless of how many of the broker and
// hub-only startup paths call it.
func logSharedDirStorageStartupOnce() {
	logSharedDirStorageStartupGuard.Do(func() {
		loadAndLogSharedDirStorageStartup(log.Printf)
	})
}

// sharedDirStorageStartupLogWanted reports whether this process should emit
// the shared_dir_storage startup summary (Phase 2 item 5). NFS shared dirs
// matter independently to a runtime broker (it creates and
// mounts them) and to the hub (file browser, project deletion), so either
// one being enabled is reason enough to want the summary logged -- a
// hub-only process, a broker-only process, and a combined hub+broker
// process must all log it exactly once (logSharedDirStorageStartupOnce's
// sync.Once handles the "exactly once" part regardless of how many of these
// end up true in the same process).
func sharedDirStorageStartupLogWanted(brokerEnabled, hubEnabled bool) bool {
	return brokerEnabled || hubEnabled
}

// startRuntimeBroker initializes and starts the runtime broker server.
// colocatedBrokerRegisters reports whether this process registers a
// co-located (embedded) runtime broker with its own Hub. It is the single
// condition shared by the early hubSrv.ExpectEmbeddedBroker() call and the
// registration in startRuntimeBroker: if the two drifted, an expected
// registration that never runs would stall hub-default passthrough creates
// for the full wait, or a registration that was not expected would reopen the
// startup window.
func colocatedBrokerRegisters(cfg *config.GlobalConfig, s store.Store) bool {
	return enableHub && cfg.RuntimeBroker.Enabled && !simulateRemoteBroker && s != nil
}

// rawSQLDB returns the underlying *sql.DB exposed by s, or nil if the store
// does not provide one. Shared by the early hubSrv.ExpectArtifactStore() mark
// and step 14's artifact-store initialization so both use the exact same
// condition (ptone/scion#5712).
func rawSQLDB(s store.Store) *sql.DB {
	if dbProvider, ok := s.(interface{ DB() *sql.DB }); ok {
		return dbProvider.DB()
	}
	return nil
}

// refuseErrorRuntimeAtStartup returns a non-nil error when rt — the broker's
// own default runtime, as resolved once at startup by runtime.GetRuntime — is
// an *runtime.ErrorRuntime for a substrate default runtime that failed
// deterministic config validation, i.e. its error matches
// runtime.ErrSubstrateProfileInvalid. The scope is substrate only.
//
// GetRuntime never returns an error or nil: a construction or validation
// failure comes back as a Runtime whose every method returns the stored
// error. For a substrate profile, a config validation failure is a settings
// problem — a profile that fails ValidateOperatorOnlySubstrateProfile, or an
// operator-defined runtime block that fails NewSubstrateRuntime's config
// checks (required endpoints, substrate.Validate) — that a running broker
// can never recover from, and that also governs where the bootstrap payload
// and the actor's egress are sent. Refuse to start instead of coming up
// looking healthy; the operator fixes the settings and restarts.
//
// Every other *ErrorRuntime does not block startup: the broker starts
// degraded exactly as it always has, logging the "error" runtime name,
// because those failures can be transient or environmental. That includes a
// substrate runtime whose construct-time dependencies failed (building the
// Kubernetes client, or substrate.Dial's trust-bundle/CA load and API dial,
// e.g. on an API-server blip at boot) — refusing on those would turn a
// transient outage into a boot crash loop. It also includes, for example, a
// Kubernetes client that fails Verify at startup, or a missing container
// CLI. The broker starts degraded instead, but that degraded state is not
// self-healing: the default runtime is resolved once here and is not
// rebuilt until the broker process restarts. /healthz reports status
// "degraded" with checks["runtime"] = "unavailable" but still answers 200,
// so a liveness probe does not restart the broker; /readyz returns 503, and
// the Broker /healthz and /readyz uptime checks alert. Operators restart the
// broker to rebuild the runtime once the cause is fixed.
//
// Named profiles other than the default are unaffected: those are resolved
// lazily, per request, and this check only ever sees the one runtime
// GetRuntime(serverRuntimeProjectPath, "") resolves to at startup. A per-request profile whose
// construction fails is not memoized on the error, so it retries
// construction on the next request rather than staying degraded until a
// restart (see resolveManagerForOpts).
func refuseErrorRuntimeAtStartup(rt runtime.Runtime) error {
	er, ok := rt.(*runtime.ErrorRuntime)
	if !ok || !errors.Is(er.Err, runtime.ErrSubstrateProfileInvalid) {
		return nil
	}
	return fmt.Errorf("runtime broker: configured substrate runtime failed config validation: %w", er.Err)
}

// reloadColocatedBrokerRuntime re-resolves the co-located broker's default
// runtime from global settings (including any Hub DB settings overlay) and
// swaps rhSrv when the full runtime identity changed — including runtime type
// changes and Docker hardened-mode toggles.
func reloadColocatedBrokerRuntime(
	getRuntime func(projectPath, profileName string) (runtime.Runtime, config.RuntimeBuildRecord),
	rhSrv *runtimebroker.Server,
	hubSrv *hub.Server,
) bool {
	newRT, rec := getRuntime(serverRuntimeProjectPath, "")
	if runtimebroker.RuntimeIdentityOf(newRT) == rhSrv.RuntimeIdentity() {
		return false
	}
	rhSrv.SwapRuntime(newRT, rec)
	if hubSrv != nil {
		hubSrv.SetLocalImageChecker(newRT)
	}
	return true
}

// reconcileColocatedBrokerRuntimeOnBoot reconciles rhSrv's pre-overlay default
// runtime against the Hub DB settings overlay installed during startup.
//
// When the overlay triggers *config.ActiveProfileError (e.g. local
// active_profile does not match 2+ stored DB profiles), calling
// GetRuntimeWithRecord("", "") would fall through to "auto" and clobber a
// pre-overlay Kubernetes or Docker runtime. In that case we preserve currentRT
// unless it is an unhardened *runtime.DockerRuntime while operator settings
// enforce hardened Docker, in which case we upgrade it in place (or fail closed
// with an ErrorRuntime if operator settings cannot be loaded).
func reconcileColocatedBrokerRuntimeOnBoot(
	getRuntime func(projectPath, profileName string) (runtime.Runtime, config.RuntimeBuildRecord),
	currentRT runtime.Runtime,
	currentRec config.RuntimeBuildRecord,
	rhSrv *runtimebroker.Server,
	hubSrv *hub.Server,
) bool {
	vs, _, err := config.LoadGlobalSettingsWithOverlay()
	if err == nil && vs != nil {
		_, _, resErr := vs.ResolveRuntime("")
		var ape *config.ActiveProfileError
		if errors.As(resErr, &ape) {
			dr, ok := currentRT.(*runtime.DockerRuntime)
			if !ok || dr == nil || dr.Hardened {
				return false
			}
			hardened, herr := runtime.ResolveOperatorHardened("")
			if herr != nil {
				errRT := &runtime.ErrorRuntime{Err: herr}
				rhSrv.SwapRuntime(errRT, config.RuntimeBuildRecord{})
				if hubSrv != nil {
					hubSrv.SetLocalImageChecker(errRT)
				}
				return true
			}
			if !hardened {
				return false
			}
			upgraded := cloneHardenedDockerRuntime(dr)
			rhSrv.SwapRuntime(upgraded, currentRec)
			if hubSrv != nil {
				hubSrv.SetLocalImageChecker(upgraded)
			}
			return true
		}
	}
	return reloadColocatedBrokerRuntime(getRuntime, rhSrv, hubSrv)
}

func cloneHardenedDockerRuntime(dr *runtime.DockerRuntime) *runtime.DockerRuntime {
	upgraded := runtime.NewDockerRuntime()
	if dr.Command != "" {
		upgraded.Command = dr.Command
	}
	upgraded.Host = dr.Host
	upgraded.Hardened = true
	return upgraded
}

// resolveBrokerDefaultRuntime resolves the broker's default runtime and its
// build record with getRuntime (runtime.GetRuntimeWithRecord in
// production), applies refuseErrorRuntimeAtStartup, and logs the runtime
// the broker will use. It is the first step of startRuntimeBroker; the
// returned runtime is the one the broker's manager is built on, so the
// refusal cannot be skipped without also losing the runtime itself. A
// refused runtime returns a nil runtime and the zero record; otherwise the
// record is getRuntime's, unchanged.
func resolveBrokerDefaultRuntime(getRuntime func(projectPath, profileName string) (runtime.Runtime, config.RuntimeBuildRecord), logf func(format string, args ...interface{})) (runtime.Runtime, config.RuntimeBuildRecord, error) {
	rt, rec := getRuntime(serverRuntimeProjectPath, "")
	if err := refuseErrorRuntimeAtStartup(rt); err != nil {
		return nil, config.RuntimeBuildRecord{}, err
	}
	logf("Runtime broker using runtime: %s", rt.Name())
	return rt, rec, nil
}

func validateRuntimeBrokerStartupSettings(cfg *config.GlobalConfig, configPath, globalDir string) ([]config.V1RuntimeBrokerInstanceConfig, error) {
	flatInstances, err := loadServerRuntimeBrokerInstances(cfg, configPath)
	if err != nil {
		return nil, err
	}
	if len(flatInstances) == 0 {
		if err := config.ValidateNoUnconvertedHostedProfiles(globalDir); err != nil {
			return nil, err
		}
	}
	return flatInstances, nil
}

func startRuntimeBroker(ctx context.Context, cmd *cobra.Command, cfg *config.GlobalConfig, hubSrv *hub.Server, webSrv *hub.WebServer, desktopAdapter *desktops.LocalBrokerAdapter, s store.Store, hubEndpoint string, hubEndpointSrc hubEndpointSource, devAuthToken string, brokerSettings *config.Settings, brokerDefaultProfile *string, globalDir string, requestLogger, messageLogger *slog.Logger, wg *sync.WaitGroup, errCh chan error, shutdownContext func() (context.Context, context.CancelFunc)) error {
	// Flat Runtime Broker instances (server.broker.instances), strictly
	// loaded. A process with instances hosts them through the flat host
	// (co-located with the Hub, or remote with instance-scoped credentials
	// validated on every start) and never the legacy identity.
	flatInstances, err := validateRuntimeBrokerStartupSettings(cfg, serverConfigPath, globalDir)
	if err != nil {
		return err
	}
	if len(flatInstances) > 0 {
		if warning := flatInstancesStateDirWarning(cfg); warning != "" {
			log.Printf("WARNING: %s", warning)
		}
		autoProvide := serverAutoProvide
		if enableHub && !cmd.Flags().Changed("auto-provide") {
			autoProvide = true
			if vs, _, vsErr := loadServerEffectiveSettings(); vsErr == nil && vs != nil && vs.Server != nil && vs.Server.Broker != nil && vs.Server.Broker.AutoProvide != nil {
				autoProvide = *vs.Server.Broker.AutoProvide
			}
		}
		return startFlatRuntimeBrokerHost(ctx, flatHostParams{
			cfg: cfg, hubSrv: hubSrv, webSrv: webSrv, desktopAdapter: desktopAdapter, store: s, instances: flatInstances,
			hubEndpoint: hubEndpoint, hubEndpointSrc: hubEndpointSrc,
			settings: brokerSettings, globalDir: globalDir, autoProvide: autoProvide,
			requestLogger: requestLogger, messageLogger: messageLogger, wg: wg, errCh: errCh,
			shutdownContext: shutdownContext,
		})
	}
	warnUnhostedFlatIdentities(globalDir)
	rt, rtRecord, err := resolveBrokerDefaultRuntime(runtime.GetRuntimeWithRecord, log.Printf)
	if err != nil {
		return err
	}
	statelessCloudRunBroker := enableHub && !simulateRemoteBroker && rt != nil && rt.Name() == "cloudrun"

	mgr := agent.NewManager(rt)
	settings := brokerSettings

	// Try loading versioned settings to get broker identity from server.broker
	versionedSettings, _, vsErr := loadServerEffectiveSettings()
	var vsBroker *config.V1BrokerConfig
	if vsErr != nil {
		log.Printf("Warning: failed to load settings; broker identity from server.broker is not applied: %v", vsErr)
	} else if versionedSettings != nil && versionedSettings.Server != nil {
		vsBroker = versionedSettings.Server.Broker
	}

	// Resolve broker ID
	defaultBrokerID := ""
	if statelessCloudRunBroker {
		var deriveErr error
		defaultBrokerID, deriveErr = deriveCloudRunLogicalBrokerID(versionedSettings, rt)
		if deriveErr != nil {
			return fmt.Errorf("stateless Cloud Run broker requires a derivable broker ID: %w", deriveErr)
		}
	}
	brokerID, err := resolveBrokerID(ctx, cfg, settings, vsBroker, globalDir, defaultBrokerID, s)
	if err != nil {
		return err
	}
	// Resolve broker name
	brokerName := resolveBrokerName(cfg, settings, vsBroker)

	// If no explicit name was configured and this is a co-located broker,
	// use a stable human-readable name instead of the hostname fallback.
	if enableHub && !simulateRemoteBroker {
		if hostname, err := os.Hostname(); err == nil && brokerName == hostname {
			brokerName = "Hosted Broker"
		}
	}

	// Enrich logger with broker_id
	slog.SetDefault(slog.Default().With(slog.String(logging.AttrBrokerID, brokerID)))

	// Resolve hub endpoint for the runtime broker
	hubEndpointForRH := resolveHubEndpointForBroker(cfg, settings)

	// Auto-provide defaults
	if enableHub && !cmd.Flags().Changed("auto-provide") {
		if vsBroker != nil && vsBroker.AutoProvide != nil {
			serverAutoProvide = *vsBroker.AutoProvide
		} else {
			serverAutoProvide = true
		}
	}

	// In co-located mode on any DB-backed Hub, install the global settings
	// overlay before broker registration so both registration and dispatch
	// see the Hub's stored runtimes, profiles, harness_configs and
	// image_registry (see installColocatedSettingsOverlay).
	// Ordering invariant: the broker's default runtime (rt, from
	// resolveBrokerDefaultRuntime) is resolved above, before the overlay
	// exists, so it comes from the settings file and startup never sees an
	// overlay-only active_profile error.
	overlayInstalled := installColocatedSettingsOverlay(cfg, hubSrv)

	// Co-located registration and credential generation
	var inMemoryCreds *brokercredentials.BrokerCredentials
	var colocatedBrokerRegistered bool
	if colocatedBrokerRegisters(cfg, s) {
		rhEndpoint := fmt.Sprintf("http://%s:%d", cfg.RuntimeBroker.Host, cfg.RuntimeBroker.Port)
		if cfg.RuntimeBroker.Host == "0.0.0.0" {
			rhEndpoint = fmt.Sprintf("http://localhost:%d", cfg.RuntimeBroker.Port)
		}
		warnColocatedBrokerEndpointTransport(rhEndpoint)

		regSettings, regProfileVS := loadColocatedBrokerRegistrationSettings(brokerSettings)
		effectiveID, regErr := registerGlobalProjectAndBrokerPresence(ctx, s, hubSrv.BrokerPresent, brokerID, brokerName, rhEndpoint, rt, serverAutoProvide, regSettings, loadBrokerRegistrationWorkspaceStorage(), regProfileVS)
		if regErr != nil {
			// ERROR, not a warning: the co-located broker is how this process
			// runs agents. Losing it silently left the Hub reporting healthy
			// with zero brokers while every agent create failed 422 (no
			// runtime broker available). EmbeddedBrokerRegistrationFailed
			// also feeds /healthz (GetHealthInfo) and the admin health
			// summary (see Server.checkColocatedBrokerHealth) so this state
			// is visible there too, not just in the boot log. /readyz is
			// intentionally not affected — see checkColocatedBrokerHealth.
			// There is no retry, so this does not self-heal: it persists
			// until the broker configuration is fixed and the process is
			// restarted.
			// broker_id is already attached by the slog.SetDefault(...With(...))
			// call above; do not pass it again here (duplicate key in JSON output).
			slog.Error("Co-located broker registration failed; the Hub has no embedded broker and agent dispatch will fail until the broker configuration is fixed and the server is restarted",
				"error", regErr)
			hubSrv.EmbeddedBrokerRegistrationFailed(regErr)
		} else {
			colocatedBrokerRegistered = true
			if effectiveID != brokerID {
				log.Printf("Broker ID updated from %s to %s (name-based dedup)", brokerID, effectiveID)
				if err := adoptDedupedBrokerID(globalDir, effectiveID, log.Printf); err != nil {
					return err
				}
				brokerID = effectiveID
			}
			log.Printf("Registered global project with runtime broker %s (endpoint: %s, autoProvide: %v)", brokerName, rhEndpoint, serverAutoProvide)
			// Record the reservations of the agents the co-located broker
			// still runs (its row may have been re-created); idempotent.
			hubSrv.BackfillBrokerOnRegistration(ctx, brokerID)
			if statelessCloudRunBroker {
				hubSrv.SetStatelessEmbeddedBrokerID(brokerID)
			} else {
				hubSrv.SetEmbeddedBrokerID(brokerID)
			}
			hubSrv.SetLocalImageChecker(rt)
		}

		// Generate or retrieve credentials for legacy single-broker co-located
		// mode (idempotent — ptone/scion#7625, ptone/scion#7626).
		// Intentionally retains GenerateAndStoreSecret rather than
		// ReplaceBrokerSecret: legacy co-located deployments (including Cloud Run
		// statelessEmbeddedBroker and multi-replica HA Hubs sharing one database)
		// run multiple server instances under one shared brokerID and must sign
		// with the same stored HMAC key until Phase 6 retires legacy hosting.
		if authSvc := hubSrv.GetBrokerAuthService(); authSvc != nil {
			secretKeyB64, secretErr := authSvc.GenerateAndStoreSecret(ctx, brokerID)
			if secretErr != nil {
				slog.Error("Co-located broker secret could not be generated or loaded; the broker API refuses every request except health checks until the server is restarted with a working secret",
					"error", secretErr)
			} else {
				log.Printf("Broker secret ready for co-located control channel (idempotent)")
				inMemoryCreds = &brokercredentials.BrokerCredentials{
					BrokerID:     brokerID,
					SecretKey:    secretKeyB64,
					HubEndpoint:  hubEndpointForRH,
					RegisteredAt: time.Now(),
				}
			}
		} else {
			slog.Error("Co-located broker credentials are unavailable (BrokerAuthService not available); the broker API refuses every request except health checks")
		}
	}

	// Auto-compute ContainerHubEndpoint (see computeContainerHubEndpoint).
	// We fall back to the legacy host.docker.internal (host networking) path
	// when the escape hatch SCION_FORCE_HOST_NETWORK is set or the Docker
	// daemon lacks host-gateway support.
	rtName := ""
	if rt != nil {
		rtName = rt.Name()
	}
	chRes := brokerContainerHubConfig(cfg, brokerContainerHubParams{
		RuntimeName:             rtName,
		BrokerHubEndpoint:       hubEndpointForRH,
		PublicHubEndpoint:       hubEndpoint,
		PublicHubEndpointSource: hubEndpointSrc,
		HostGatewayProbe:        func() bool { return runtime.DockerSupportsHostGateway(ctx, "") },
	}, log.Printf)
	containerHubEndpoint := chRes.Endpoint

	if rt != nil && rt.Name() == "container" && containerHubEndpoint != "" {
		exists, checkErr := runtime.AppleDNSRuleExists(ctx, runtime.AppleDNSHostname)
		if checkErr != nil {
			log.Printf("WARNING: could not check Apple Container DNS status: %v", checkErr)
		} else if exists {
			log.Printf("Apple Container DNS rule already configured: %s → %s", runtime.AppleDNSHostname, runtime.AppleDNSIP)
		} else {
			log.Printf("Apple Container runtime detected. To enable agent connectivity, run once:\n"+
				"  sudo container system dns create %s --localhost %s\n"+
				"  See: https://googlecloudplatform.github.io/scion/",
				runtime.AppleDNSHostname, runtime.AppleDNSIP)
		}
	}

	// NFS workspace storage: lets the broker check (and, with
	// server.workspace_storage.nfs.auto_mount, mount) the configured shares.
	// Nil when the backend is not nfs. Read from the broker's global
	// settings only, like shared_dir_storage: a project picked up from the
	// working directory does not decide what the broker mounts.
	var brokerNFS *config.V1NFSConfig
	var workspaceStorageBackend string
	brokerLayout := projectfs.Layout{Backend: projectfs.BackendLocal, Homes: projectfs.BackendLocal}
	var brokerStorageErr error
	if globalVS, _, gErr := config.LoadGlobalSettings(); gErr != nil {
		log.Printf("WARNING: NFS mount checks disabled: loading global settings: %v", gErr)
	} else {
		workspaceStorageBackend = brokerWorkspaceStorageBackend(globalVS)
		var layoutWarnings []string
		brokerLayout, layoutWarnings, brokerStorageErr = brokerStorageLayout(globalVS)
		for _, w := range layoutWarnings {
			log.Printf("WARNING: %s", w)
		}
		if brokerStorageErr != nil {
			log.Printf("WARNING: %s", brokerStorageUnavailableWarning(brokerStorageErr))
		}
		var nfsWarning string
		brokerNFS, nfsWarning = brokerNFSConfig(globalVS)
		if nfsWarning != "" {
			log.Printf("WARNING: %s", nfsWarning)
		}
		if warning := brokerWorkspaceStorageWarning(globalVS); warning != "" {
			log.Printf("WARNING: %s", warning)
		}
		if warning := runtime.CloudRunHomesWarningFor(rtName, globalVS.Server); warning != "" {
			log.Printf("WARNING: %s", warning)
		}
		_ = reportRemovedStorageOverridesIn(log.Printf, config.GlobalSettingsSource, globalVS)
	}
	if warning := brokerInotifyWarning(hostedMode, rt != nil && brokerAgentsShareHostUser(nil, rt.Name()), hostlimits.DefaultReader()); warning != "" {
		log.Printf("WARNING: %s", warning)
	}

	// The broker's state directory: <server.broker.state_dir>/<broker-id>,
	// or the default when the setting is empty (validated at preflight).
	rhStateDir, err := brokerStateDir(cfg.RuntimeBroker.StateDir, brokerID)
	if err != nil {
		return err
	}

	brokerInitFirewall, err := cfg.RuntimeBroker.InitFirewall.Normalize()
	if err != nil {
		return fmt.Errorf("invalid server.broker.init_firewall: %w", err)
	}
	conduitDeliverRuntimes, err := config.ResolveConduitDeliverRuntimes(cfg.RuntimeBroker.ConduitDeliverRuntimes)
	if err != nil {
		return fmt.Errorf("invalid server.broker.conduit_deliver_runtimes: %w", err)
	}

	// Create Runtime Broker server configuration
	rhCfg := runtimebroker.ServerConfig{
		Port:                          cfg.RuntimeBroker.Port,
		Host:                          cfg.RuntimeBroker.Host,
		ReadTimeout:                   cfg.RuntimeBroker.ReadTimeout,
		WriteTimeout:                  cfg.RuntimeBroker.WriteTimeout,
		HubEndpoint:                   hubEndpointForRH,
		BrokerID:                      brokerID,
		BrokerName:                    brokerName,
		CORSEnabled:                   cfg.RuntimeBroker.CORSEnabled,
		CORSAllowedOrigins:            cfg.RuntimeBroker.CORSAllowedOrigins,
		CORSAllowedMethods:            cfg.RuntimeBroker.CORSAllowedMethods,
		CORSAllowedHeaders:            cfg.RuntimeBroker.CORSAllowedHeaders,
		CORSMaxAge:                    cfg.RuntimeBroker.CORSMaxAge,
		AllowContainerScriptHarnesses: cfg.RuntimeBroker.AllowContainerScriptHarnesses,
		InitFirewall:                  brokerInitFirewall,
		ConduitDeliverRuntimes:        conduitDeliverRuntimes,
		StateDir:                      rhStateDir,
		NFSConfig:                     brokerNFS,
		StorageOverridesCheck:         brokerStorageOverridesCheck,
		StorageBucket:                 brokerStorageBucket(cfg.Storage),
		WorkspaceStorageBackend:       workspaceStorageBackend,
		StorageLayout:                 brokerLayout,
		StorageError:                  brokerStorageErr,
		DefaultProfile:                brokerDefaultProfile,
		Debug:                         enableDebug,
		SlowRequestThreshold:          cfg.SlowRequestThreshold,

		HubEnabled:           hubEndpointForRH != "",
		HostCredentials:      config.HostCredentialsEligible(hostedMode, devAuthToken != ""),
		WorkstationMode:      !hostedMode,
		TemplateCacheDir:     templateCacheDir,
		TemplateCacheMaxSize: templateCacheMax,
		AppCacheMaxSize:      cfg.RuntimeBroker.AppCacheMaxBytes,

		ControlChannelEnabled: hubEndpointForRH != "" && !statelessCloudRunBroker,
		HeartbeatEnabled:      hubEndpointForRH != "" && !statelessCloudRunBroker,

		InMemoryCredentials:  inMemoryCreds,
		BrokerAuthEnabled:    true,
		BrokerAuthStrictMode: true,
	}
	chRes.applyTo(&rhCfg)

	// In co-located mode, hand the broker the Hub's storage backend so that a
	// local filesystem backend is read directly (zero-copy) instead of being
	// hydrated over HTTP. A non-local backend is left for cache-based hydration.
	if inMemoryCreds != nil && hubSrv != nil {
		rhCfg.ColocatedStorage = hubSrv.GetStorage()
		rhCfg.ColocatedHubID = hubSrv.HubID()
		rhCfg.ColocatedConduitHost = colocatedConduitHost(hubSrv.HubEndpoints())
	}

	// Built-in profile retention (ptone/scion#5113): enabled only for the
	// legacy co-located broker, whose ID is known here (registered above).
	// A failed registration leaves it disabled: the overlay is unchanged.
	if overlayInstalled {
		enableColocatedProfileReferences(ctx, hubSrv)
	}
	// Kubernetes placement defaults: sibling runtime entries must agree.
	// Logged, never fatal; after the overlay install so it sees the stored
	// runtimes.
	checkPlacementSiblingsAtStartup(cfg, log.Printf)

	rhSrv := runtimebroker.New(rhCfg, mgr, rt, rtRecord)
	// The broker phase of the process's graceful shutdown bounds the
	// broker's own (ptone/scion#5054).
	rhSrv.SetShutdownContext(shutdownContext)
	rhSrv.SetRequestLogger(requestLogger)
	if messageLogger != nil {
		rhSrv.SetMessageLogger(messageLogger)
	}

	// Wire runtime reload so reloadSettings can swap the broker's container
	// engine without a full server restart (fixes onboarding wizard flow).
	if hubSrv != nil && colocatedBrokerRegistered {
		hubSrv.AddSharedDirInUseChecker(func(checkCtx context.Context, projectID, name, sourcePath string) ([]hub.SharedDirAffectedAgent, error) {
			bound, err := rhSrv.CheckSharedDirInUse(checkCtx, projectID, name, sourcePath)
			out := make([]hub.SharedDirAffectedAgent, len(bound))
			for i, a := range bound {
				out[i] = hub.SharedDirAffectedAgent{
					ID:          a.ID,
					Name:        a.Name,
					ContainerID: a.ContainerID,
					Runtime:     a.Runtime,
				}
			}
			return out, err
		})
		hubSrv.SetRuntimeReloadFunc(func() bool {
			return reloadColocatedBrokerRuntime(runtime.GetRuntimeWithRecord, rhSrv, hubSrv)
		})
	}
	if overlayInstalled {
		// Reconcile the broker's default runtime against the Hub DB settings
		// overlay installed above (resolveBrokerDefaultRuntime ran pre-overlay)
		// so DB-stored settings such as runtimes.docker.hardened: true take
		// effect immediately at boot without clobbering pre-overlay runtimes
		// when the overlay triggers an ActiveProfileError.
		reconcileColocatedBrokerRuntimeOnBoot(runtime.GetRuntimeWithRecord, rt, rtRecord, rhSrv, hubSrv)
	}

	if webSrv != nil {
		webSrv.SetBrokerHealthProvider(func(ctx context.Context) interface{} {
			return rhSrv.GetHealthInfo(ctx)
		})
	}

	if desktopAdapter != nil && colocatedBrokerRegistered {
		legacyDesktopMgr := registerLegacyAgentOnlyDesktopBroker(desktopAdapter, brokerID)
		if legacyDesktopMgr != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-ctx.Done()
				_ = legacyDesktopMgr.Shutdown()
			}()
		}
	}

	log.Printf("Starting Runtime Broker API server on %s:%d",
		cfg.RuntimeBroker.Host, cfg.RuntimeBroker.Port)

	brokerListeners.add(rhSrv.Listening())
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := rhSrv.Start(ctx); err != nil {
			errCh <- fmt.Errorf("runtime broker server error: %w", err)
		}
	}()

	// Start internal heartbeat loop for co-located operation.
	// Skip for stateless Cloud Run brokers — the Hub manages the
	// logical broker status directly and no container daemon is present.
	if colocatedBrokerRegistered && !statelessCloudRunBroker {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			prevOnline := rhSrv.IsControlChannelConnected()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					ccUp := rhSrv.IsControlChannelConnected()
					status := store.BrokerStatusOnline
					if !ccUp {
						status = store.BrokerStatusOffline
					}
					if ccUp != prevOnline {
						if ccUp {
							log.Printf("Co-located heartbeat: control channel restored, writing online for %s", brokerName)
						} else {
							log.Printf("Co-located heartbeat: control channel down, writing offline for %s", brokerName)
						}
						prevOnline = ccUp
					}
					if err := s.UpdateRuntimeBrokerHeartbeat(ctx, brokerID, status); err != nil {
						log.Printf("Warning: failed to update internal heartbeat for %s: %v", brokerName, err)
					}
				}
			}
		}()
	} else if simulateRemoteBroker && enableHub && cfg.RuntimeBroker.Enabled {
		log.Printf("Simulating remote broker: skipping automatic global project registration")
	}

	return nil
}

// pluginChannelID returns the channel identifier reported by a broker plugin
// via GetInfo().ChannelID. Returns "" if the plugin does not report one, in
// which case the bus Name is used for channel routing.
func pluginChannelID(pluginMgr *scionplugin.Manager, name string) string {
	raw, err := pluginMgr.Get(scionplugin.PluginTypeBroker, name)
	if err != nil {
		return ""
	}
	type infoer interface {
		GetInfo() (*scionplugin.PluginInfo, error)
	}
	rpc, ok := raw.(infoer)
	if !ok {
		return ""
	}
	info, err := rpc.GetInfo()
	if err != nil || info == nil {
		return ""
	}
	return info.ChannelID
}

// isObserverBroker determines whether a broker plugin should be treated as an
// observer (fire-and-forget on publish errors). It checks the plugin's
// capabilities first, then falls back to a name-based heuristic.
func isObserverBroker(pluginMgr *scionplugin.Manager, name string) bool {
	raw, err := pluginMgr.Get(scionplugin.PluginTypeBroker, name)
	if err == nil {
		type infoer interface {
			GetInfo() (*scionplugin.PluginInfo, error)
		}
		if rpc, ok := raw.(infoer); ok {
			if info, infoErr := rpc.GetInfo(); infoErr == nil && info != nil {
				for _, cap := range info.Capabilities {
					if strings.EqualFold(cap, "observer") {
						return true
					}
				}
				return false
			}
		}
	}
	// Heuristic fallback: names containing "log" or "debug" are observers.
	lower := strings.ToLower(name)
	return strings.Contains(lower, "log") || strings.Contains(lower, "debug")
}

// initPluginManager creates and loads a plugin manager from versioned settings.
// The secretBackend parameter (may be nil) enables one-shot migration of plugin
// secrets to the backend before ResolvePluginConfig strips them.
// The dataStore parameter (may be nil) is used to acquire an advisory lock
// around the plugin secrets migration to prevent races across replicas.
func initPluginManager(ctx context.Context, secretBackend secret.SecretBackend, dataStore store.Store) *scionplugin.Manager {
	logger := logging.Subsystem("plugin")
	mgr := scionplugin.NewManager(logger)
	grpcbroker.SetADCSourceConstructor(adcsource.New)
	mgr.NewGRPCBrokerAdapter = grpcbroker.NewAdapterFromEntry

	vs, err := loadServerVersionedSettings()
	if err != nil {
		log.Printf("Warning: failed to load settings; plugins are not loaded: %v", err)
		return mgr
	}
	if vs == nil || vs.Server == nil || vs.Server.Plugins == nil {
		return mgr
	}

	pluginsDir, err := scionplugin.DefaultPluginsDir()
	if err != nil {
		log.Printf("Warning: failed to resolve plugins directory: %v", err)
		return mgr
	}

	// Convert V1PluginsConfig to plugin.PluginsConfig
	pluginsCfg := scionplugin.PluginsConfig{
		Broker: make(map[string]scionplugin.PluginEntry),
	}
	// Migrate plugin secrets under advisory lock to prevent concurrent replicas
	// from racing the one-shot migration (audit finding C6). The numeric value of
	// LockPluginSecretsMigration (0x5C100011) is a persisted advisory-lock key and
	// must not change, or replicas on different versions will not exclude each other.
	if secretBackend != nil {
		runWithAdvisoryLock(ctx, dataStore, store.LockPluginSecretsMigration, "plugin secrets migration", func() {
			for name, entry := range vs.Server.Plugins.Broker {
				secretmigration.MigratePluginSecrets(ctx, secretBackend, name, entry.Config, entry.ConfigFile)
			}
		})
	}

	for name, entry := range vs.Server.Plugins.Broker {
		mergedConfig, mergeErr := config.ResolvePluginConfig(entry.ConfigFile, entry.Config)
		if mergeErr != nil {
			log.Printf("Warning: failed to load config file for plugin %q: %v", name, mergeErr)
			mergedConfig = stripSecretKeys(entry.Config)
		}
		if secretBackend != nil {
			mergedConfig = injectPluginSecretsIntoConfig(ctx, secretBackend, name, mergedConfig)
		}
		if entry.ConfigFile != "" {
			if mergedConfig == nil {
				mergedConfig = make(map[string]string)
			}
			mergedConfig["config_file"] = entry.ConfigFile
		}
		pluginsCfg.Broker[name] = scionplugin.PluginEntry{
			Path:          entry.Path,
			Config:        mergedConfig,
			ConfigFile:    entry.ConfigFile,
			SelfManaged:   entry.SelfManaged,
			Mode:          entry.Mode,
			Address:       entry.Address,
			TLSCertFile:   entry.TLSCertFile,
			TLSKeyFile:    entry.TLSKeyFile,
			TLSCAFile:     entry.TLSCAFile,
			TLSSkipVerify: entry.TLSSkipVerify,
			AuthType:      entry.AuthType,
			AuthAudience:  entry.AuthAudience,
			Surface:       entry.Surface,
			Disabled:      entry.Disabled,
			EnvAllowlist:  entry.EnvAllowlist,
		}
	}

	if err := mgr.LoadAll(pluginsCfg, pluginsDir); err != nil {
		log.Printf("Warning: plugin loading encountered errors: %v", err)
	}

	loaded := mgr.ListPlugins()
	if len(loaded) > 0 {
		log.Printf("Loaded %d plugin(s): %v", len(loaded), loaded)
	}

	return mgr
}

var cloudRunLogicalBrokerNamespace = uuid.MustParse("c10f7a0a-6f03-5f9f-8d52-1d98b0fdb001")

// resolveBrokerID determines the broker ID from various sources.
// It checks (in order): versioned settings, legacy settings, global config,
// deterministic Cloud Run ID, DB recovery (single embedded broker), and
// finally generates a new UUID as a last resort.
func resolveBrokerID(ctx context.Context, cfg *config.GlobalConfig, settings *config.Settings, vsBroker *config.V1BrokerConfig, globalDir, defaultBrokerID string, s store.Store) (string, error) {
	var brokerID string
	if vsBroker != nil && vsBroker.BrokerID != "" {
		brokerID = vsBroker.BrokerID
	} else if settings != nil && settings.Hub != nil {
		brokerID = settings.Hub.BrokerID
	}
	if brokerID == "" {
		brokerID = cfg.RuntimeBroker.BrokerID
	}
	if brokerID == "" && defaultBrokerID != "" {
		log.Printf("Using deterministic logical broker ID: %s", defaultBrokerID)
		brokerID = defaultBrokerID
	}

	// Recover from DB: if exactly one embedded broker exists, reuse its ID.
	if brokerID == "" && s != nil {
		embedded, err := s.FindEmbeddedBroker(ctx)
		if err != nil {
			log.Printf("Warning: failed to query database for broker ID recovery: %v", err)
		} else if embedded != nil {
			if brokerID, err = recoverEmbeddedBrokerID(globalDir, embedded.ID, log.Printf); err != nil {
				return "", err
			}
		}
	}

	if brokerID == "" {
		brokerID = api.NewUUID()
		if err := config.UpdateSetting(globalDir, "hub.brokerId", brokerID, true); err != nil {
			log.Printf("Warning: failed to persist broker ID to settings: %v", err)
		} else {
			log.Printf("Generated and persisted new broker ID: %s", brokerID)
		}
	}
	// Every source of the ID (configured, deterministic default, recovered,
	// generated) is checked before it is used.
	if err := brokercredentials.ValidateBrokerIDPathElement(brokerID); err != nil {
		return "", fmt.Errorf("broker ID: %w", err)
	}
	return brokerID, nil
}

func deriveCloudRunLogicalBrokerID(settings *config.VersionedSettings, rt runtime.Runtime) (string, error) {
	if settings == nil || rt == nil || rt.Name() != "cloudrun" {
		return "", fmt.Errorf("deriveCloudRunLogicalBrokerID requires cloudrun runtime (got settings=%v, rt=%v)", settings != nil, rt)
	}
	// Scan all profiles to find one backed by a cloudrun runtime with project+region.
	// This avoids requiring active_profile to point to the cloudrun profile, which
	// would make cloudrun the default dispatch profile — conflicting with k8s dispatch.
	// Sort profile names for deterministic iteration: if multiple cloudrun profiles
	// exist, the first alphabetically wins, producing a stable broker ID across restarts.
	profileNames := make([]string, 0, len(settings.Profiles))
	for profileName := range settings.Profiles {
		profileNames = append(profileNames, profileName)
	}
	sort.Strings(profileNames)
	for _, profileName := range profileNames {
		rtConfig, runtimeType, err := settings.ResolveRuntime(profileName)
		if err != nil {
			continue
		}
		projectID, location := resolveCloudRunProjectAndRegion(rtConfig, runtimeType)
		if projectID == "" || location == "" {
			continue
		}
		seed := fmt.Sprintf("cloudrun:%s:%s", projectID, location)
		return uuid.NewSHA1(cloudRunLogicalBrokerNamespace, []byte(seed)).String(), nil
	}
	// Fall back to resolving via active_profile for backward compatibility.
	rtConfig, runtimeType, err := settings.ResolveRuntime("")
	if err != nil {
		return "", fmt.Errorf("deriveCloudRunLogicalBrokerID: failed to resolve runtime: %w", err)
	}
	projectID, location := resolveCloudRunProjectAndRegion(rtConfig, runtimeType)
	if projectID == "" || location == "" {
		return "", fmt.Errorf("deriveCloudRunLogicalBrokerID: project (%q) and region (%q) must both be set in cloudrun runtime config (type: %q)", projectID, location, runtimeType)
	}
	seed := fmt.Sprintf("cloudrun:%s:%s", projectID, location)
	return uuid.NewSHA1(cloudRunLogicalBrokerNamespace, []byte(seed)).String(), nil
}

// resolveCloudRunProjectAndRegion extracts the GCP project ID and region from
// a V1RuntimeConfig for both "cloudrun" and "cloudrun-instances" runtime types.
// Returns empty strings when the runtime type is not a Cloud Run variant or
// when the required nested config is absent.
func resolveCloudRunProjectAndRegion(rtConfig config.V1RuntimeConfig, runtimeType string) (string, string) {
	switch runtimeType {
	case "cloudrun":
		if rtConfig.CloudRun == nil {
			return "", ""
		}
		return strings.TrimSpace(rtConfig.CloudRun.ProjectID), strings.TrimSpace(rtConfig.CloudRun.Location)
	case "cloudrun-instances":
		if rtConfig.CloudRunInstances == nil {
			return "", ""
		}
		return strings.TrimSpace(rtConfig.CloudRunInstances.ProjectID), strings.TrimSpace(rtConfig.CloudRunInstances.Region)
	default:
		return "", ""
	}
}

// resolveBrokerName determines the broker name from various sources.
func resolveBrokerName(cfg *config.GlobalConfig, settings *config.Settings, vsBroker *config.V1BrokerConfig) string {
	var brokerName string
	if vsBroker != nil && vsBroker.BrokerNickname != "" {
		brokerName = vsBroker.BrokerNickname
	} else if vsBroker != nil && vsBroker.BrokerName != "" {
		brokerName = vsBroker.BrokerName
	} else {
		brokerName = settings.Hub.BrokerNickname
	}
	if brokerName == "" {
		brokerName = cfg.RuntimeBroker.BrokerName
	}
	if brokerName == "" {
		if hostname, err := os.Hostname(); err == nil {
			brokerName = hostname
		} else {
			brokerName = "runtime-broker"
		}
	}
	return brokerName
}

// resolveHubListenPort returns the port the co-located hub HTTP server is
// listening on. In combined web+API mode (--enable-web) this is --web-port;
// in standalone hub mode it is --port. Returns 0 when the hub is not
// co-located (enableHub false).
//
// serverEndpointMode.hubListenPort is the single source of truth for the
// hub's listen port. Its callers: resolveBrokerHubEndpointFrom and the
// hub's localhost fallback in resolveHubEndpointFrom (which format it into a
// localhost URL), and, through this function, the broker config's
// HubListenPort (which cloudrunSandboxHubEndpoint uses to construct the
// link-local endpoint for sandboxes). Keeping the derivation there rather
// than duplicating it prevents one caller from drifting when the other is
// updated — a failure whose symptom is agents that start but never register.
func resolveHubListenPort(cfg *config.GlobalConfig) int {
	return currentServerEndpointMode().hubListenPort(cfg)
}

// resolveHubEndpointForBroker determines the Hub endpoint URL for the
// runtime broker's internal communication (heartbeat, control channel).
// In co-located mode (enableHub true), this always resolves to localhost
// so the broker never routes through the external public URL.
func resolveHubEndpointForBroker(cfg *config.GlobalConfig, settings *config.Settings) string {
	return resolveBrokerHubEndpointFrom(cfg, currentServerEndpointMode(), settings.GetHubEndpoint(), log.Printf)
}

// resolveBrokerHubEndpointFrom is resolveHubEndpointForBroker for an
// explicit mode. legacyEndpoint is the settings hub.endpoint; passing ""
// resolves as if that fallback were gone. logf may be nil.
func resolveBrokerHubEndpointFrom(cfg *config.GlobalConfig, m serverEndpointMode, legacyEndpoint string, logf func(string, ...any)) string {
	hubEndpointForRH := cfg.RuntimeBroker.HubEndpoint
	if hubEndpointForRH == "" && m.hubEnabled {
		hubEndpointForRH = fmt.Sprintf("http://localhost:%d", m.hubListenPort(cfg))
		if m.debug && logf != nil {
			logf("Co-located Hub detected: using %s for heartbeat and template hydration", hubEndpointForRH)
		}
	} else if hubEndpointForRH == "" {
		hubEndpointForRH = legacyEndpoint
	}
	return hubEndpointForRH
}

// resolveMaintenanceConfig builds the maintenance config from versioned settings
// and environment variables.
func resolveMaintenanceConfig(cfg *config.GlobalConfig) hub.MaintenanceConfig {
	mc := hub.MaintenanceConfig{
		ServiceName:        "scion-hub",
		BinaryDest:         "/usr/local/bin/scion",
		CheckIntervalHours: 6,
		GitHubRepo:         "GoogleCloudPlatform/scion",
	}

	// Pull from versioned settings if available.
	var maint *config.V1MaintenanceConfig
	if vs, err := loadServerVersionedSettings(); err == nil {
		// The maintenance build registry is resolved at build time
		// (hub.Server.maintenanceImageRegistry), not here.
		// Collect harness names from configured harness configs.
		for name := range vs.HarnessConfigs {
			mc.Harnesses = append(mc.Harnesses, name)
		}
		if mc.RepoPath == "" {
			mc.RepoPath = vs.WorkspacePath
		}

		// Read new binary auto-update fields from server.maintenance.
		if vs.Server != nil && vs.Server.Maintenance != nil {
			m := vs.Server.Maintenance
			maint = m
			if m.DeploymentTier != "" {
				mc.DeploymentTier = m.DeploymentTier
			}
			if m.ReleaseChannel != "" {
				mc.ReleaseChannel = m.ReleaseChannel
			}
			if m.UpdatePolicy != "" {
				mc.UpdatePolicy = m.UpdatePolicy
				mc.UpdatePolicyExplicit = true
			}
			if m.CheckIntervalHours > 0 {
				mc.CheckIntervalHours = m.CheckIntervalHours
			}
			if m.GitHubRepo != "" {
				mc.GitHubRepo = m.GitHubRepo
			}
		}
	} else {
		log.Printf("Warning: failed to load settings; maintenance settings from the settings file are not applied: %v", err)
	}

	// Environment variable overrides.
	// SCION_MAINTENANCE_IMAGE_REGISTRY applies to maintenance builds only
	// (ptone/scion#3916).
	if v := os.Getenv(config.EnvMaintenanceImageRegistry); v != "" {
		mc.ImageRegistryOverride = v
	}
	if v := os.Getenv("SCION_MAINTENANCE_IMAGE_TAG"); v != "" {
		mc.ImageTag = v
	}
	if v := os.Getenv("SCION_MAINTENANCE_RUNTIME"); v != "" {
		mc.RuntimeBin = v
	}
	if v := os.Getenv("SCION_MAINTENANCE_REPO_PATH"); v != "" {
		// Support "path@branch" syntax: /home/scion/scion@feature-branch
		if path, branch, ok := strings.Cut(v, "@"); ok {
			mc.RepoPath = path
			mc.RepoBranch = branch
		} else {
			mc.RepoPath = v
		}
	}
	if v := os.Getenv("SCION_MAINTENANCE_REPO_BRANCH"); v != "" {
		mc.RepoBranch = v
	}
	if v := os.Getenv("SCION_MAINTENANCE_BINARY_DEST"); v != "" {
		mc.BinaryDest = v
	}
	if v := os.Getenv("SCION_MAINTENANCE_SERVICE_NAME"); v != "" {
		mc.ServiceName = v
	}
	// SCION_MAINTENANCE_INSTALL_ROOT > server.maintenance.install_root >
	// /opt/scion.
	mc.InstallRoot = config.MaintenanceInstallRoot(maint)

	// Apply deployment tier defaults if not explicitly configured.
	if mc.DeploymentTier == "" {
		if mc.RepoPath != "" {
			mc.DeploymentTier = "source"
		} else {
			mc.DeploymentTier = "binary"
		}
	}

	// Apply update policy default based on deployment tier. Binary-tier
	// hubs only notify by default; an explicit "auto" is honoured.
	if mc.UpdatePolicy == "" {
		if mc.DeploymentTier == "binary" {
			mc.UpdatePolicy = "notify"
		} else {
			mc.UpdatePolicy = "disabled"
		}
	}

	// Enforce minimum check interval.
	if mc.CheckIntervalHours < 1 {
		mc.CheckIntervalHours = 1
	}

	return mc
}

// detectUpdateInstaller detects, once at startup, how this hub installs
// release binaries and restarts itself (symlink, sudo-install or
// unsupported), and logs the result. The update-binary operation, the
// auto-update policy and Restart Hub all use it.
func detectUpdateInstaller(ctx context.Context, mc hub.MaintenanceConfig) maintenance.Installer {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	inst := hub.DetectMaintenanceInstaller(dctx, mc)
	st := inst.Status()
	if st.Supported {
		slog.Info("Release update installer detected", "strategy", st.Strategy, "install_root", mc.InstallRoot)
	} else {
		slog.Info("Release self-update is not supported on this host", "strategy", st.Strategy,
			"install_root", mc.InstallRoot, "reason", st.Reason)
	}
	return inst
}

// requireImageRegistryForBroker checks that an image registry is available from
// at least one source before starting the runtime broker, when the broker's
// runtime relies on registry rewriting (AgentManager.Start -> RewriteImageRegistry).
// Without one, image pulls fail with opaque 404 errors at dispatch time; this
// check fails fast at startup with an actionable error instead. Runtimes that
// do not rely on registry rewriting (substrate, which requires digest-pinned
// images, and cloudrun-sandbox, which runs the launcher's omni-image) skip the
// requirement.
//
// Sources checked: the node env (SCION_IMAGE_REGISTRY) and image_registry in
// the settings file. SCION_MAINTENANCE_IMAGE_REGISTRY applies to maintenance
// builds only and is not a source. A workstation server also counts a saved
// hub value (deferred check in runServerForeground, step 8).
func requireImageRegistryForBroker() error {
	return requireImageRegistryForBrokerAt("")
}

// stripSecretKeys returns a copy of the config map with all secret config keys removed.
func stripSecretKeys(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		if !config.IsSecretConfigKey(k) {
			out[k] = v
		}
	}
	return out
}

// injectPluginSecrets loads chat integration secrets from the secret backend
// and injects them into the extra credentials map. Respects the fallback chain:
// if the plugin's merged config (file + inline) already has a value for a key,
// the secret backend is not consulted for that key.
func injectPluginSecrets(ctx context.Context, sb secret.SecretBackend, pluginName string, pluginConfig, creds map[string]string) {
	if sb == nil {
		return
	}

	mappings, ok := config.PluginSecretKeyMap[pluginName]
	if !ok {
		return
	}

	hubID := sb.HubID()
	for _, m := range mappings {
		if existing, ok := pluginConfig[m.ConfigKey]; ok && existing != "" {
			continue
		}
		sv, err := sb.Get(ctx, m.SecretKey, store.ScopeHub, hubID)
		if err != nil || sv == nil || sv.Value == "" {
			continue
		}
		creds[m.ConfigKey] = sv.Value
		slog.Info("Injected secret into broker plugin", "secret", m.SecretKey, "plugin", pluginName, "config_key", m.ConfigKey)
	}
}

// injectPluginSecretsIntoConfig loads secrets from the backend directly into
// the plugin's merged config map so they are available when LoadAll calls
// Configure. Without this, plugins that validate required keys (e.g.
// Telegram's bot_token) during Configure would fail because
// ResolvePluginConfig already stripped inline secrets.
func injectPluginSecretsIntoConfig(ctx context.Context, sb secret.SecretBackend, pluginName string, cfg map[string]string) map[string]string {
	if sb == nil {
		return cfg
	}

	mappings, ok := config.PluginSecretKeyMap[pluginName]
	if !ok {
		return cfg
	}

	hubID := sb.HubID()
	for _, m := range mappings {
		if cfg != nil {
			if existing, ok := cfg[m.ConfigKey]; ok && existing != "" {
				continue
			}
		}
		sv, err := sb.Get(ctx, m.SecretKey, store.ScopeHub, hubID)
		if err != nil || sv == nil || sv.Value == "" {
			continue
		}
		if cfg == nil {
			cfg = make(map[string]string)
		}
		cfg[m.ConfigKey] = sv.Value
	}
	return cfg
}

// telemetryGCPProjectFromSettings returns the explicit telemetry.cloud.gcp_project_id
// setting value, or "" if not configured.
func telemetryGCPProjectFromSettings(cfg *config.GlobalConfig) string {
	if cfg.TelemetryConfig == nil || cfg.TelemetryConfig.Cloud == nil {
		return ""
	}
	if cfg.TelemetryConfig.Cloud.GCPProjectID == nil {
		return ""
	}
	return *cfg.TelemetryConfig.Cloud.GCPProjectID
}

// telemetryGCPProjectFromSecret reads the scion-telemetry-gcp-credentials hub
// secret from a database-backed, agent-deliverable metadata record and extracts
// the project_id from the SA key JSON. Using GetMeta + FetchValues keeps the
// Hub database as the source of truth so a Secret Manager entry with no DB
// record — or a non-deliverable hub record that agents cannot use — does not
// cause the metrics dashboard to report telemetry export as configured.
func telemetryGCPProjectFromSecret(ctx context.Context, sb secret.SecretBackend, hubID string) string {
	if sb == nil {
		return ""
	}
	meta, err := sb.GetMeta(ctx, "scion-telemetry-gcp-credentials", secret.ScopeHub, hubID)
	if err != nil || meta == nil {
		return ""
	}
	if meta.SecretType != store.SecretTypeFile || !secret.HubSecretDeliverable(*meta) {
		return ""
	}
	results, err := sb.FetchValues(ctx, []secret.SecretMeta{*meta})
	if err != nil {
		return ""
	}
	res, ok := results[meta.ID]
	if !ok || res.Err != nil || res.Value == "" {
		return ""
	}
	return gcputil.ParseProjectID([]byte(res.Value))
}

// hubExitSequence flushes telemetry providers in reverse registration order.
type hubExitSequence struct {
	flushes []func(context.Context) error
}

func (h *hubExitSequence) addFlush(f func(context.Context) error) {
	h.flushes = append(h.flushes, f)
}

func (h *hubExitSequence) run() {
	for i := len(h.flushes) - 1; i >= 0; i-- {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := h.flushes[i](ctx); err != nil {
			log.Printf("WARNING: hub OTel flush on exit: %v", err)
		}
		cancel()
	}
}

// warnColocatedBrokerEndpointTransport logs, once at startup, that the hub
// will not use the co-located broker's direct HTTP endpoint when it is plain
// http on a non-loopback address (server.broker.host set to one): the
// hub-broker transport policy refuses it at dispatch (config.CheckHubTransport
// in the hub's broker HTTP transport), so only the control channel delivers
// to this broker.
func warnColocatedBrokerEndpointTransport(endpoint string) {
	if err := config.CheckHubTransport(endpoint); err != nil {
		slog.Warn("The co-located Runtime Broker's HTTP endpoint is not a loopback address; the hub will not send requests to it "+
			"and delivers to this broker only over its control channel. Leave server.broker.host unset (or 0.0.0.0) to keep the HTTP fallback",
			"endpoint", endpoint, "reason", err)
	}
}

// pluginBrokerUUIDNamespace is the fixed UUIDv5 namespace shared with the α
// migration and pkg/hub/handlers_integrations.go for deterministic plugin
// broker IDs.
var pluginBrokerUUIDNamespace = uuid.MustParse("5c104390-a1d0-5e9a-9b1e-5c104390a1d0")

const pluginBrokerLabelKey = "scion.io/plugin"

// provisionInProcessPluginBrokerSecret confirms or creates the Runtime Broker
// row for a Hub-managed subprocess message-broker plugin (DeploymentModePlugin)
// and retrieves or generates its shared HMAC secret via GenerateAndStoreSecret
// (ptone/scion#7625).
//
// Why GenerateAndStoreSecret is intentionally retained here (matching the
// other two audited GenerateAndStoreSecret callers — legacy co-located
// startRuntimeBroker and mid-session/self-managed getPluginHubCredsChecked):
//   - The caller gate (!IsSelfManaged && GetDeploymentMode != DeploymentModeHA)
//     selects DeploymentModePlugin (the default subprocess mode), which runs on
//     multi-replica Postgres Hubs as well as single-node SQLite Hubs. Each Hub
//     replica spawns its own plugin subprocess sharing the same deterministic
//     UUIDv5 brokerID, so calling ReplaceBrokerSecret on replica startup would
//     revoke the HMAC key actively held by peer replicas' plugin children.
//   - Pre-registered non-plugin row adoption at the deterministic UUIDv5 is
//     prevented by verifying existing.Labels["scion.io/plugin"] == pluginName
//     before RegisterInProcessPluginBroker or GenerateAndStoreSecret runs
//     (remote POST /api/v1/brokers strips scion.io/plugin), and row creation
//     clears any orphaned credentials via CreateRuntimeBrokerClearingCredentials.
func provisionInProcessPluginBrokerSecret(ctx context.Context, s store.Store, hubSrv *hub.Server, pluginName string) (string, string, error) {
	authSvc := hubSrv.GetBrokerAuthService()
	if authSvc == nil {
		return "", "", errors.New("broker authentication service is not available")
	}
	brokerID := uuid.NewSHA1(pluginBrokerUUIDNamespace, []byte("plugin-broker-"+pluginName)).String()
	existing, err := s.GetRuntimeBroker(ctx, brokerID)
	switch {
	case err == nil:
		if existing.Labels[pluginBrokerLabelKey] != pluginName {
			return "", "", fmt.Errorf("runtime broker %s does not carry %s=%q", brokerID, pluginBrokerLabelKey, pluginName)
		}
	case errors.Is(err, store.ErrNotFound):
		now := time.Now()
		pluginBroker := &store.RuntimeBroker{
			ID:              brokerID,
			Name:            "plugin-" + pluginName,
			Slug:            api.Slugify("plugin-" + pluginName),
			Version:         "0.1.0",
			Status:          store.BrokerStatusOnline,
			ConnectionState: "embedded",
			Labels:          map[string]string{pluginBrokerLabelKey: pluginName},
			Created:         now,
			Updated:         now,
		}
		if createErr := s.CreateRuntimeBrokerClearingCredentials(ctx, pluginBroker); createErr != nil {
			if !errors.Is(createErr, store.ErrAlreadyExists) {
				return "", "", fmt.Errorf("register broker entity: %w", createErr)
			}
			reread, rerr := s.GetRuntimeBroker(ctx, brokerID)
			if rerr != nil || reread.Labels[pluginBrokerLabelKey] != pluginName {
				return "", "", fmt.Errorf("runtime broker %s does not carry %s=%q", brokerID, pluginBrokerLabelKey, pluginName)
			}
		}
	default:
		return "", "", fmt.Errorf("look up broker entity: %w", err)
	}

	secretKey, err := authSvc.GenerateAndStoreSecret(ctx, brokerID)
	if err != nil {
		return "", "", err
	}
	// The hub provisions this record in-process: the test admin tier admits it
	// by this id, never by a stored attribute, only after the plugin-labelled
	// row and secret are confirmed.
	hubSrv.RegisterInProcessPluginBroker(brokerID)
	return brokerID, secretKey, nil
}
