/*
Copyright 2025 The Scion Authors.
*/

package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/autoexpose"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/conduit/sshd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/delegation"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/initenv"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/liveness"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/metadata"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/services"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/startuplistener"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/wakesock"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/fsutil"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

var (
	gracePeriod time.Duration
)

// telemetryStopBudget permits one safe 15-second metric write interval plus
// five seconds for the final export after the child has exited. The bound does
// not guarantee Cloud delivery when the backend is slower.
const telemetryStopBudget = 20 * time.Second

func stopTelemetryWithTimeout(stop func(context.Context) error, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return stop(ctx)
}

// initCmd represents the init command
var initCmd = &cobra.Command{
	Use:   "init [--] <command> [args...]",
	Short: "Run as container init (PID 1) and supervise child processes",
	Long: `The init command runs sciontool as the container's init process (PID 1).

It provides:
  - Zombie process reaping (critical for PID 1)
  - Signal forwarding to child processes
  - Graceful shutdown with configurable grace period
  - Child process exit code propagation

The command after -- is executed as the child process. If no command is
specified, sciontool will exit with an error.

Examples:
  sciontool init -- gemini
  sciontool init -- tmux new-session -A -s main
  sciontool init --grace-period=30s -- claude`,
	DisableFlagParsing: false,
	Run: func(cmd *cobra.Command, args []string) {
		exitCode := RunInit(args, InitRunOptions{})
		os.Exit(exitCode)
	},
}

// InitRunOptions configures a single invocation of RunInit. The zero value
// matches `sciontool init`'s historical CLI behaviour except where noted.
// These fields exist as a seam for an in-process caller that embeds RunInit
// instead of going through the `sciontool init` CLI path; substrate-serve
// (pkg/sciontool/substrate, cmd/sciontool/commands/substrate_serve.go) is
// the current example of such a caller and the only one that sets any of
// them today.
type InitRunOptions struct {
	// DisableTermSignalForwarding controls whether RunInit skips installing
	// its own SIGTERM/SIGINT handler that runs pre-stop hooks and gracefully
	// shuts down the child process. The zero value (false) matches
	// `sciontool init`'s (the CLI command's) historical behaviour — signal
	// forwarding on — without that command needing to set anything. A caller
	// that is itself PID 1 and owns SIGTERM handling for the whole process
	// sets this to true so the two handlers don't race on the same signal.
	DisableTermSignalForwarding bool

	// RequirePrivilegeDrop fails RunInit closed — refusing to start the
	// harness — when setupHostUser could not actually drop from root to
	// the scion user (e.g. the container's capability set lacks
	// CAP_SETUID/CAP_SETGID). It does not change setupHostUser's own
	// rootless fallback for any other caller; it only adds a check of that
	// fallback's result, for a caller whose runtime has no legitimate
	// "still UID 0" outcome.
	RequirePrivilegeDrop bool

	// DisablePortForwarding skips starting the hub port-forward tunnel
	// manager and the auto-expose port scanner. `sciontool init` (the CLI
	// command) always leaves this false — that behaviour is unchanged. A
	// caller whose network path can't route that traffic sets this to true.
	DisablePortForwarding bool

	// ExtraDeniedPorts lists additional loopback ports that must never be
	// forwarded over Conduit TCP/SSH or legacy port-forward tunnels, nor
	// auto-exposed (for example substrate-serve's own control server port).
	ExtraDeniedPorts []int

	// DisableConduit keeps the legacy port-forward tunnel even when the hub
	// advertises conduit (hub.conduit in SCION_HUB_EXPERIMENTS). The zero
	// value dials the conduit endpoint when, and only when, the hub
	// advertises it.
	DisableConduit bool

	// DisableReExec skips RunInit's environ-purge re-exec (see
	// reExecWithCleanEnv). That re-exec exists only to purge
	// /proc/1/environ, which the kernel fills from the execve(2)
	// environment and never updates afterward. An embedding caller that
	// receives its secrets in-process — substrate-serve gets them in the
	// bootstrap request body and applies them with os.Setenv — never had
	// them in the kernel's copy, so there is nothing to purge; re-execing
	// would instead replace that caller's own PID 1 with a fresh process
	// that has none of its in-memory state. A caller that set this after
	// receiving secrets through its OWN execve environment would leave them
	// readable in /proc/1/environ, so only an in-process caller may set it.
	// Staging still runs either way: the transport token file is written,
	// SCION_TRANSPORT_TOKEN is cleared and SCION_TRANSPORT_TOKEN_FILE is
	// set; only the re-exec is skipped. The zero value (false) keeps
	// `sciontool init`'s behaviour unchanged.
	DisableReExec bool

	// WorkingDir sets the harness child's working directory (threaded into
	// supervisor.Config.WorkingDir, which sets exec.Cmd.Dir — see that
	// field's doc comment). Empty (the zero value) leaves cmd.Dir unset, so
	// the child inherits this process's own current working directory —
	// RunInit's unconditional behaviour for `sciontool init`.
	//
	// Superseded outright by ResolveWorkingDir below when both are set: its
	// result is what reaches the harness, and this field is ignored. No
	// caller sets both today, so this precedence is a documented default for
	// a future caller rather than a path any current one exercises.
	WorkingDir string

	// ResolveWorkingDir, when non-nil, is called once by RunInit — directly
	// after gitCloneWorkspace and the post-pre-start-hook ownership fixup
	// have both run, and before anything else that starts a long-running
	// component on the harness's behalf (sidecar services, the hub secret
	// fetch) or before harnessSupervisorConfig builds the supervisor.Config
	// — to compute the harness child's working directory in place of the
	// static WorkingDir field above.
	//
	// The metadata server is not one of those components: it is network
	// setup, started before the clone so that CAP_NET_ADMIN can be dropped
	// before any workload-controlled step (see init_netadmin.go). It is
	// therefore already running when the resolver is called, and RunInit
	// stops it on every early return, including a resolver error.
	//
	// That placement is not incidental: a resolver that needs to know
	// whether a directory is actually usable (searchable by the scion
	// uid/gid) has to run after every step that can change that, and before
	// any step whose work would be wasted (and, on the fail-closed exit
	// path, left running) if the resolver then errors. A resolver called
	// before both has seen the workspace in whatever state the broker's
	// bind mount left it in, which can resolve to the wrong directory.
	//
	// nil (the zero value) for every caller that doesn't need dynamic
	// resolution: RunInit's behaviour is then exactly WorkingDir's own
	// zero-value contract above, unchanged.
	//
	// An error from ResolveWorkingDir fails RunInit closed with
	// exitCodeNoUsableHarnessCwd: the harness is never started, sidecar
	// services and the hub secret fetch never start either, the
	// already-running metadata server is stopped before RunInit returns,
	// and RunInit never falls back to WorkingDir's own zero-value "inherit
	// this process's cwd" behaviour or to "/".
	//
	// See pkg/sciontool/substrate / cmd/sciontool/commands/substrate_serve.go
	// for why substrate needs all four fields above and how it resolves
	// this one (also .design/kubernetes/substrate-runtime.md §§1, 5.6-5.7, 8).
	ResolveWorkingDir func() (string, error)

	// ShutdownCtx, when non-nil, lets an embedded caller (substrate-serve's
	// POST /scion/v1/prepare-snapshot) cancel a running RunInit cleanly so
	// the actor can be quiesced and snapshotted without reporting a "stopped"
	// phase overwrite to the Hub. A nil ShutdownCtx preserves RunInit's
	// existing behaviour unchanged.
	ShutdownCtx context.Context
}

// forwardsTermSignal reports whether RunInit should install its own
// SIGTERM/SIGINT handler, given DisableTermSignalForwarding. Kept as its own
// tiny method (rather than inlining the negation at the one call site) so
// the "zero-value InitRunOptions matches sciontool init's historical
// CLI behaviour" property has a single, directly unit-testable home.
func (opts InitRunOptions) forwardsTermSignal() bool {
	return !opts.DisableTermSignalForwarding
}

// errPrivilegeDropRequired is returned when RequirePrivilegeDrop is set and
// setupHostUser did not actually drop privileges. It is deliberately
// generic and secret-free: setupHostUser's own log lines (CAP_SETUID
// absent, SCION_HOST_UID/GID not set, etc.) carry the specific reason.
var errPrivilegeDropRequired = errors.New("privilege drop to the scion user did not happen; refusing to start the harness as root")

// requirePrivilegeDropOrFail implements RequirePrivilegeDrop's fail-closed
// check: substrate must never run the harness as root — see
// RequirePrivilegeDrop's own doc comment, and pkg/runtime/substrate_bootstrap.go's
// buildBootstrapEnv for why targetGID's clamp is still fail-closed even
// though only one UID/GID pairing can occur in practice today.
func requirePrivilegeDropOrFail(targetUID, targetGID int, requirePrivilegeDrop bool) error {
	if requirePrivilegeDrop && (targetUID <= 0 || targetGID <= 0) {
		return errPrivilegeDropRequired
	}
	return nil
}

// exitCodePrivilegeDropRequired is the exit code RunInit returns when
// requirePrivilegeDropOrFail trips — never returned for any other reason.
// It stays a distinct value (rather than a plain 1) purely so an operator
// reading a caller's own logged exit code can tell which failure this was.
// RunInit reports PhaseError to the Hub and to the local agent-info state
// before returning it, the same way the git-clone failure path does — see
// reportInitFailure's doc comment. See pkg/sciontool/substrate's
// StateInitFailed for why a caller embedding RunInit in a process that
// doesn't exit on failure needs this signal at all.
const exitCodePrivilegeDropRequired = 17

// exitCodeNoUsableHarnessCwd is the exit code RunInit returns when
// InitRunOptions.ResolveWorkingDir is set and returns an error — never for
// any other reason. It stays a distinct value, the same reasoning as
// exitCodePrivilegeDropRequired above. RunInit reports PhaseError the same
// way — via reportInitFailure — before returning it; see
// ResolveWorkingDir's doc comment for the fail-closed contract this
// enforces.
const exitCodeNoUsableHarnessCwd = 18

func init() {
	rootCmd.AddCommand(initCmd)

	initCmd.Flags().DurationVar(&gracePeriod, "grace-period", 10*time.Second,
		"Time to wait after SIGTERM before sending SIGKILL")

	// Override the default SCION_GRACE_PERIOD env var if set
	if envGrace := os.Getenv("SCION_GRACE_PERIOD"); envGrace != "" {
		if d, err := time.ParseDuration(envGrace); err == nil {
			gracePeriod = d
		}
	}
}

// resolveAgentHome resolves the scion user's home directory for agent state
// files (agent-info.json, hooks, etc.). Init runs as root (HOME=/root), but
// this must point at the scion user's home whenever a drop actually
// happened (or would have, in rootless mode) so status/hook files land
// where the agent process that reads them expects.
//
// Extracted from RunInit's body so the privilege-drop fail-closed path
// (which returns before RunInit's own agentHome resolution) and RunInit's
// normal continuation share one implementation instead of two copies that
// could drift apart.
func resolveAgentHome(targetUID int, rootless bool) string {
	agentHome := os.Getenv("HOME")
	if targetUID != 0 {
		if scionUser, err := lookupUserByID(strconv.Itoa(targetUID)); err == nil {
			agentHome = scionUser.HomeDir
		} else {
			log.Debug("Could not look up user for UID %d: %v", targetUID, err)
		}
	} else if rootless {
		if scionUser, err := scionUserLookup("scion"); err == nil {
			agentHome = scionUser.HomeDir
		} else {
			log.Debug("Could not look up scion user in rootless mode: %v", err)
		}
	}
	return agentHome
}

// newInitStatusHandler constructs a StatusHandler pointing at agentHome's
// agent-info.json with target ownership for root-phase writes.
func newInitStatusHandler(agentHome string, uid, gid int) *handlers.StatusHandler {
	statusHandler := handlers.NewStatusHandler()
	statusHandler.StatusPath = filepath.Join(agentHome, "agent-info.json")
	statusHandler.OwnerUID = uid
	statusHandler.OwnerGID = gid
	return statusHandler
}

// reportInitFailure reports a RunInit failure the same way the git-clone
// failure path does: local agent-info state to PhaseError with a
// message, plus a best-effort direct Hub report. For runtimes whose broker
// reads the container's agent-info.json as part of its own status
// heartbeat, that local write is a second, independent path to the same
// result if the direct Hub call fails or the Hub isn't configured; for a
// runtime whose broker has no such fallback, the direct Hub call is the
// only failure signal that reaches the Hub at all — see
// pkg/sciontool/substrate's StateInitFailed doc comment for why substrate
// is one. cause's message ends up in the Hub-visible message and possibly
// a caller's own exposed response, so callers must only pass fixed,
// secret-free errors (as errPrivilegeDropRequired and every caller below
// do) — never one built from raw command output or file contents.
//
// Shared by every RunInit failure path that needs to report before
// returning, rather than each constructing its own StatusHandler: every
// early-return path reports through this one function, so none can
// silently skip it. It is its own function, taking
// agentHome directly, so it's testable with a plain temp directory,
// independent of setupHostUser's real-environment-dependent agentHome
// resolution.
func reportInitFailure(agentHome string, cause error) {
	reportInitFailureWithExitCodeAndOwner(agentHome, 0, 0, cause, nil)
}

// reportInitFailureLocalOnly records an init failure in local agent-info.json
// without attempting a direct Hub HTTP report. Used when the Hub host itself
// cannot be resolved, where a direct Hub call would only stall on retries;
// the broker heartbeat relays agent-info.json to the Hub.
func reportInitFailureLocalOnly(agentHome string, uid, gid int, cause error) {
	statusHandler := newInitStatusHandler(agentHome, uid, gid)
	_ = statusHandler.UpdatePhaseAndMessage(state.PhaseError, "", cause.Error())
}

// reportInitFailureWithExitCodeAndOwner is reportInitFailure that also
// transfers ownership of agent-info.json (and its lock file) to uid:gid when
// running as root and sends the harness exit code to the Hub when exitCode is
// non-nil, as the crash report after the wait loop does (finalStatusUpdate).
// The immediate-exit path uses it, so a harness that dies inside
// childStartupCheckWindow is reported with its code like one that dies later.
func reportInitFailureWithExitCodeAndOwner(agentHome string, uid, gid int, cause error, exitCode *int) {
	statusHandler := newInitStatusHandler(agentHome, uid, gid)
	errMsg := cause.Error()
	_ = statusHandler.UpdatePhaseAndMessage(state.PhaseError, "", errMsg)
	if hubClient := hub.NewClient(); hubClient != nil && hubClient.IsConfigured() {
		hubCtx, hubCancel := context.WithTimeout(context.Background(), 10*time.Second)
		s := state.AgentState{Phase: state.PhaseError}
		update := hub.StatusUpdate{Phase: state.PhaseError, Status: s.DisplayStatus(), Message: errMsg, ExitCode: exitCode}
		if hubErr := hubClient.UpdateStatus(hubCtx, update); hubErr != nil {
			log.Error("Failed to report init failure to Hub: %v", hubErr)
		}
		hubCancel()
	} else {
		log.Info("Hub client not configured, init failure will be relayed via broker heartbeat")
	}
}

// resolveProjectHookPath returns the path RunInit checks to decide whether a
// project pre-start hook was staged (30-project-custom) and so must abort
// startup on failure. Extracted as its own pure function of agentHome and
// requirePrivilegeDrop — rather than left inline — so this join between
// InitRunOptions.RequirePrivilegeDrop and where bootstrap actually delivers
// the file can be pinned by a table-driven unit test without invoking
// RunInit itself (which, under RequirePrivilegeDrop: true, cannot reach this
// far in a test environment lacking a real CAP_SETUID/CAP_SETGID privilege
// drop — see requirePrivilegeDropOrFail).
//
// In privilege-drop-enforced mode, a broker-delivered $HOME/.scion/hooks/
// tree is redirected to the root-owned hooks.EnforcedHooksDir instead of
// being chowned to the workload like the rest of the composed home — see
// EnforcedHooksDir's own doc comment (pkg/sciontool/hooks) — so the staged
// file, if any, lives there instead of under agentHome.
func resolveProjectHookPath(agentHome string, requirePrivilegeDrop bool) string {
	dir := filepath.Join(agentHome, ".scion", "hooks", "pre-start.d")
	if requirePrivilegeDrop {
		dir = filepath.Join(hooks.EnforcedHooksDir, "pre-start.d")
	}
	return filepath.Join(dir, "30-project-custom")
}

// harnessSupervisorConfig builds the supervisor.Config for the harness
// child process from RunInit's inputs. It is a pure function of its
// arguments — it reads no globals and has no side effects — so the join
// between InitRunOptions.WorkingDir and supervisor.Config.WorkingDir can be
// pinned by a table-driven unit test without invoking RunInit itself.
func harnessSupervisorConfig(opts InitRunOptions, gracePeriod time.Duration, targetUID, targetGID int, rootless bool, envOverlay map[string]string, nativeTelemetryPolicy string, secretOverrides map[string]string) supervisor.Config {
	return supervisor.Config{
		GracePeriod:           gracePeriod,
		UID:                   targetUID,
		GID:                   targetGID,
		Username:              "scion",
		Rootless:              rootless,
		EnvOverlay:            envOverlay,
		NativeTelemetryPolicy: nativeTelemetryPolicy,
		SecretOverrides:       secretOverrides,
		WorkingDir:            opts.WorkingDir,
		RequirePrivilegeDrop:  opts.RequirePrivilegeDrop,
	}
}

// newLifecycleManager builds and wires the *hooks.LifecycleManager RunInit
// uses, from its own resolved workload identity and options, and reports
// the value the caller should pass to hub.EnforceTokenFileOwnerChecks —
// both derive from the identical requirePrivilegeDrop input, returned
// together so a test can assert every part of "turn on enforced mode" in
// one place instead of trusting several independent call sites to agree.
//
// Privilege-drop-enforced mode (see InitRunOptions.RequirePrivilegeDrop)
// makes hook script execution a function of each script's own fstat'd
// ownership (DecideExecAsRoot) instead of always running as the calling
// process's credentials. targetUID/targetGID are the same identity
// setupHostUser resolved for the harness child process itself, and "scion"
// is the same literal harnessSupervisorConfig passes as
// supervisor.Config.Username.
func newLifecycleManager(agentHome string, targetUID, targetGID int, requirePrivilegeDrop bool) (*hooks.LifecycleManager, bool) {
	lifecycleManager := hooks.NewLifecycleManager()
	lifecycleManager.AgentHome = agentHome
	lifecycleManager.EnforcePrivilegeDrop = requirePrivilegeDrop
	lifecycleManager.WorkloadUID = targetUID
	lifecycleManager.WorkloadGID = targetGID
	lifecycleManager.WorkloadUsername = "scion"
	if requirePrivilegeDrop {
		// The dedicated, root-owned directory broker-delivered hook content
		// is redirected into instead of being chowned to the workload — see
		// EnforcedHooksDir's own doc comment (pkg/sciontool/hooks).
		// Registered before $HOME/.scion/hooks below so trusted,
		// broker-delivered content still runs before anything staged
		// per-agent, matching the system-then-per-agent ordering
		// AddHooksDir's own doc comment describes.
		lifecycleManager.AddHooksDir(hooks.EnforcedHooksDir)
	}
	// Register the per-agent hooks directory so container-script harnesses
	// (whose pre-start wrapper is staged at $HOME/.scion/hooks/pre-start.d/)
	// participate in the standard hook discovery alongside system hooks. In
	// enforced mode this directory does not carry broker-delivered
	// content (redirected above), but stays registered and subject to the
	// same ownership check: anything the workload itself later plants here
	// (e.g. a session-end script) is workload-owned by construction — the
	// home directory chown (supervisor.Supervisor.Run) — and so always
	// runs dropped, never as root.
	lifecycleManager.AddHooksDir(filepath.Join(agentHome, ".scion", "hooks"))
	return lifecycleManager, requirePrivilegeDrop
}

// runNewLifecycleManager and runEnforceTokenFileOwnerChecks are RunInit's own
// seams onto newLifecycleManager and hub.EnforceTokenFileOwnerChecks: a test
// substitutes both to pin the exact arguments RunInit's call site passes —
// agentHome, targetUID, targetGID, and opts.RequirePrivilegeDrop into the
// former, and the FORMER's OWN SECOND RETURN VALUE (not a separately
// re-derived RequirePrivilegeDrop) into the latter — without needing a real
// enforced-mode call site's own argument-threading with a non-root test
// process. Production code always leaves both at their default; only a test
// replaces them.
var runNewLifecycleManager = newLifecycleManager

// harnessSecretsRoot is the in-memory volume RunInit writes staged harness
// secrets below (hooks.DefaultHarnessDirsRoot). Only a test changes it.
var harnessSecretsRoot = hooks.DefaultHarnessDirsRoot
var runEnforceTokenFileOwnerChecks = hub.EnforceTokenFileOwnerChecks

// RunInit runs the sciontool init logic: it sets up the container user,
// clones the workspace, runs lifecycle hooks, launches the child process
// under supervision, and reports status/heartbeats to the Hub until the
// child exits. It returns the process's intended exit code and never calls
// os.Exit itself, so it is safe to call in-process from other entry points
// (see InitRunOptions.DisableTermSignalForwarding for the substrate-serve case).
//
// This is the exact logic `sciontool init -- <cmd>` runs; it is exported
// so other subcommands can reuse it instead of forking a copy.
func RunInit(args []string, opts InitRunOptions) int {
	resetInitStartupWarnings()
	// initStart times sciontool init's own startup sequence, for start-time
	// attribution (dispatch -> pod ready -> init -> harness). See the
	// elapsed_ms log lines below.
	initStart := time.Now()

	// Start the reaper goroutine for zombie process cleanup.
	// This is critical when running as PID 1 in a container.
	startReaper()

	// Ensure any out-of-band staged environment secrets file is unlinked on
	// fatal early exits before takeStagedEnvSecrets consumes it. Disarmed
	// right before an environ-purge re-exec (so the new PID 1 image can read
	// it) and once takeStagedEnvSecrets takes ownership of unlinking.
	earlyStagedEnvDir := os.Getenv(stagedsecrets.EnvSecretsDirEnv)
	cleanupStagedEnvFile := earlyStagedEnvDir != ""
	defer func() {
		if cleanupStagedEnvFile {
			if err := stagedsecrets.DiscardEnvSecrets(earlyStagedEnvDir); err != nil {
				log.Warn("Failed to clean up staged environment secrets file on early exit: %v", err)
			}
		}
	}()

	// Extract the child command (everything after --)
	childArgs := extractChildCommand(args)
	if len(childArgs) == 0 {
		fmt.Fprintln(os.Stderr, "Error: no command specified after --")
		fmt.Fprintln(os.Stderr, "Usage: sciontool init [--] <command> [args...]")
		return 1
	}

	// Log startup
	log.Info("sciontool init starting as PID %d (uid=%d, gid=%d, euid=%d, egid=%d)", os.Getpid(), os.Getuid(), os.Getgid(), os.Geteuid(), os.Getegid())
	log.Info("Child command: %v", childArgs)
	log.Info("Grace period: %s", gracePeriod)

	var startCmdErr error
	childArgs, startCmdErr = resolveStartCmdFileArgs(childArgs, os.Getenv)
	if startCmdErr != nil {
		log.Error("Failed to read start command file: %v", startCmdErr)
		return 1
	}

	// The operating mode is logged once the hub client is built (see
	// logHubOperatingMode), so a hub endpoint without a usable client is
	// reported as such rather than as hub-connected.

	// nfs shared-dir writers: clear the umask's group bits (022 -> 002) when
	// the runtime granted shared-dir groups (SCION_SUPPLEMENTAL_GIDS checked
	// against this process's own groups), so new files stay group-writable
	// where the export cannot hold the leaf's default ACL (ptone/scion#3155).
	// Every child started below inherits it: harness, services, lifecycle
	// hooks, the provision wrapper and the substrate exec endpoint. This
	// must run BEFORE setupHostUser: its rootless keep-id early drop calls
	// setgroups([scion]), after which the granted groups (and so this
	// decision) are no longer visible.
	if applied, previous, current := suppgroups.ApplySharedDirUmask(); applied {
		log.Info("nfs shared-dir groups granted: umask %04o (was %04o)", current, previous)
	}

	// Keep Substrate's explicit --require-privilege-drop flag distinct from
	// hardened Docker's root-drop enforcement: both enforce full privilege
	// drop across user setup, lifecycle hooks ($HOME/.scion/hooks), sidecar
	// services, symlink-safe root helpers, Conduit PTY/exec, and the harness
	// supervisor, while Substrate-only behaviors (redirecting the project
	// pre-start hook path to hooks.EnforcedHooksDir and hub token-file owner
	// checks) stay scoped to substratePrivilegeDrop so hardened Docker keeps
	// its standard $HOME/.scion/hooks/pre-start.d/30-project-custom abort-on-
	// failure policy and host/staged token compatibility.
	substratePrivilegeDrop := opts.RequirePrivilegeDrop
	hardenedActive := applyHardenedContainerSudoHardening()
	if hardenedActive {
		defer func() { _ = os.Unsetenv(envpolicy.HardenedEnvVar) }()
	}
	hardenedDockerDrop := hardenedActive && runInitGeteuid() == 0
	enforcePrivilegeDrop := substratePrivilegeDrop || hardenedDockerDrop
	opts.RequirePrivilegeDrop = enforcePrivilegeDrop

	// Set up scion user UID/GID to match host user
	targetUID, targetGID, rootless := runSetupHostUser(enforcePrivilegeDrop)
	euid, egid := runInitGeteuid(), runInitGetegid()
	log.Info("setupHostUser result: targetUID=%d, targetGID=%d, rootless=%v (now euid=%d, egid=%d)", targetUID, targetGID, rootless, euid, egid)

	// Bind targetUID/targetGID into RunInit's failure-reporting helpers so every
	// early-exit status write in RunInit chowns agent-info.json (and its lock
	// file) to the workload user instead of leaving root-owned files in $HOME.
	reportInitFailure := func(home string, cause error) {
		reportInitFailureWithExitCodeAndOwner(home, targetUID, targetGID, cause, nil)
	}
	reportInitFailureWithExitCode := func(home string, cause error, exitCode *int) {
		reportInitFailureWithExitCodeAndOwner(home, targetUID, targetGID, cause, exitCode)
	}

	// Fail closed rather than start the harness as root (see
	// InitRunOptions.RequirePrivilegeDrop's doc comment, plus hardened
	// container mode when PID 1 is root). No secrets in this error:
	// setupHostUser's own preceding log lines carry the specific reason
	// (missing capability, unmapped UID, etc.).
	if err := requirePrivilegeDropOrFail(targetUID, targetGID, enforcePrivilegeDrop); err != nil {
		log.Error("%v", err)
		// Report the failure the same way the git-clone failure path below
		// does (local agent-info state to PhaseError, plus a best-effort
		// direct Hub report), instead of only logging it — see
		// exitCodePrivilegeDropRequired's doc comment for why this is
		// defence in depth rather than the primary fail-closed mechanism.
		reportInitFailure(resolveAgentHome(targetUID, rootless), err)
		return exitCodePrivilegeDropRequired
	}

	// Under a rootful runtime with host UID/GID provided, a failed realignment
	// must stop init with a clear error naming the expected and actual UID/GID
	// instead of continuing with a mismatched identity (ptone/scion#4403).
	hostUID, hostGID := os.Getenv("SCION_HOST_UID"), os.Getenv("SCION_HOST_GID")
	if err := rootfulHostUIDRealignmentError(hostUID, hostGID, targetUID, targetGID, rootless, euid, egid); err != nil {
		log.Error("%v", err)
		reportInitFailure(resolveAgentHome(targetUID, rootless), err)
		return 1
	}
	if msg := hostUIDMismatchWarning(hostUID, hostGID, targetUID, targetGID, rootless, euid, egid); msg != "" {
		log.Warn("%s", msg)
	}

	// Chown the log file so the scion user can write to it even if it was created by root
	if targetUID != 0 {
		if err := log.Chown(targetUID, targetGID); err != nil {
			log.Error("Failed to chown log file: %v", err)
		}
	}

	// Resolve the scion user's home directory early. Init runs as root
	// (HOME=/root), but agent-info.json and other agent state files live
	// in the scion user's home directory. This must happen before the
	// StatusHandler is created so it writes to the correct path.
	agentHome := resolveAgentHome(targetUID, rootless)

	// Evaluate the shell execution-container isolation predicate once from
	// PID 1's broker-set environment and pass it explicitly to every step below.
	shellIsolation := isShellExecContainer(os.Getenv)
	if shellIsolation {
		log.Info("Shell execution container detected: enabling workload isolation")
	}

	// Refuse, before any credential below is written or staged, a start
	// whose required metadata protection cannot be set up in this
	// container (see metadataProtectionPreflight). The config is read once
	// here and reused for the metadata server start below; nothing in
	// between changes the variables it reads.
	metaCfg := metadata.ConfigFromEnv()
	if err := metadataProtectionPreflight(metaCfg); err != nil {
		reportInitFailure(agentHome, err)
		return 1
	}

	// Move the bootstrap transport credential out of the environment and
	// into the transport token file before anything else can inherit it.
	// Child processes read the file (via SCION_TRANSPORT_TOKEN_FILE), which
	// the refresh loop keeps current; the env value is only valid for about
	// an hour. When staged secrets are also present, the single re-exec
	// below restarts init with the cleaned environment for both.
	var transportCleared bool
	if shellIsolation {
		transportCleared = stageTransportTokenWithPolicy(0, 0, true)
		if !transportCleared && os.Getenv(transportauth.EnvTransportToken) != "" {
			err := fmt.Errorf("failed to stage bootstrap transport token under shell isolation; refusing to leave credential in environment")
			log.Error("%v", err)
			reportInitFailure(agentHome, err)
			return 1
		}
	} else {
		transportCleared = stageTransportToken(targetUID, targetGID)
	}

	// Stage secrets from the SCION_STAGED_SECRETS env var. The broker
	// serializes file secrets into this single base64 blob
	// instead of bind-mounting them from the host filesystem. We decode and
	// write them before anything else so they are available to hooks and
	// the harness. This must happen before telemetry pipeline initialization
	// because the GCP credentials file (pointed to by SCION_OTEL_GCP_CREDENTIALS)
	// must exist on disk when the telemetry pipeline starts.
	//
	// The in-memory harness directories, when the runtime names them, are
	// created for the workload user first (a no-op unless init runs as
	// root), so staged harness secrets and the harness outputs never fall
	// back to the home.
	if err := prepareHarnessMemDirs(); err != nil {
		log.Error("Failed to prepare the in-memory harness directories: %v", err)
		reportInitFailure(agentHome, err)
		return 1
	}
	// resolvedAuthNonceThisPass is the nonce of the resolved-auth carry
	// file this pass wrote, for the path without a re-exec.
	resolvedAuthNonceThisPass := ""
	if encoded := os.Getenv(stagedsecrets.EnvVar); encoded != "" {
		// Only this pass may set the staged-token and resolved-auth
		// markers; ones inherited from the environment are dropped before
		// anything is staged.
		_ = os.Unsetenv(envHubTokenStaged)
		_ = os.Unsetenv(envResolvedAuthStaged)
		staged, err := stagedsecrets.Decode(encoded)
		if err != nil {
			log.Error("Failed to decode staged secrets: %v", err)
			// Structural (base64/JSON) decode errors, never secret content —
			// same reasoning as the git-clone failure message below.
			reportInitFailure(agentHome, fmt.Errorf("failed to decode staged secrets: %w", err))
			return 1
		}
		writeReport, err := stagedsecrets.WriteWithReport(agentHome, staged)
		if err != nil {
			// On runtimes whose hub credential travels in the staged blob
			// (Cloud Run), stage it best-effort before reporting the failure so
			// reportInitFailure can reach the Hub instead of exiting with an
			// unconfigured client. Running stageHubToken only on failure here
			// keeps normal staging below so a FileSecret can never overwrite
			// the hub credential file.
			if staged.HubToken != "" {
				var tokErr error
				if shellIsolation {
					tokErr = stageHubTokenForShell(staged.HubToken)
				} else {
					_, tokErr = stageHubToken(staged.HubToken, targetUID, targetGID)
				}
				if tokErr != nil {
					log.Warn("Could not stage hub credential before reporting secret-staging failure: %v", tokErr)
				}
				staged.HubToken = ""
			}
			log.Error("Failed to write staged secrets: %v", err)
			reportInitFailure(agentHome, fmt.Errorf("failed to write staged secrets: %w", err))
			return 1
		}
		for _, kept := range writeReport.Kept {
			log.Info("Kept existing refreshed secret file (name=%s, target=%s)", kept.Name, kept.Target)
		}
		if !shellIsolation {
			seedAuthRefreshState(agentHome, staged, targetUID, targetGID)
		}
		// A runtime whose instance cannot see the broker-written token file
		// (Cloud Run) stages the hub-issued credential instead. It is
		// written to the canonical token file (handoff path under shell
		// isolation, unlinking any pre-existing handoff first and owned by
		// 0:0, before the environ-purge re-exec; after re-exec
		// setupShellIsolatedTokenStore takes and unlinks it), and a marker
		// (not the credential) survives the re-exec below so this init
		// removes the file again at exit. The errors name the step and path only.
		if staged.HubToken != "" {
			var kept bool
			if shellIsolation {
				err = stageHubTokenForShell(staged.HubToken)
			} else {
				kept, err = stageHubToken(staged.HubToken, targetUID, targetGID)
			}
			staged.HubToken = ""
			if err != nil {
				log.Error("Failed to write the staged hub credential: %v", err)
				reportInitFailure(agentHome, fmt.Errorf("failed to write the staged hub credential: %w", err))
				return 1
			}
			if kept {
				log.Info("Kept the existing hub credential file: it was issued after the staged one")
			} else {
				log.Info("Wrote the staged hub credential to the agent token file")
			}
			if err := os.Setenv(envHubTokenStaged, "1"); err != nil {
				log.Warn("Could not mark the hub credential file as staged; it will not be removed at exit: %v", err)
			}
		}
		// A runtime whose instance home is on shared storage (Cloud Run)
		// stages the harness bundle's secrets in the blob. They are written
		// only into the in-memory directory SCION_HARNESS_SECRETS_DIR names,
		// never into the home; with no such directory the start fails.
		// Errors name the step and file names only.
		harnessSecretCount := len(staged.HarnessSecrets)
		if err := stagedsecrets.WriteHarnessSecrets(harnessSecretsRoot, os.Getenv(hooks.HarnessSecretsDirEnv), staged.HarnessSecrets); err != nil {
			staged.HarnessSecrets = nil
			log.Error("Failed to write the staged harness secrets: %v", err)
			reportInitFailure(agentHome, fmt.Errorf("failed to write the staged harness secrets: %w", err))
			return 1
		}
		staged.HarnessSecrets = nil
		// A runtime that delivers the instance environment in plain form
		// (Cloud Run) stages its resolved-auth entries that are not
		// discovery settings. They reach the harness launch below only
		// through a file on the in-memory volume (never this process's
		// environment, the home or shared storage); with no in-memory
		// harness directory the start fails. Counts only are logged.
		// The marker carries this pass's nonce (never a credential), which
		// the carry file also holds; it survives the re-exec below, so the
		// next pass reads this carry file and no other.
		resolvedAuthCount := len(staged.ResolvedAuthEnv)
		if resolvedAuthCount > 0 {
			nonce, err := stagedsecrets.NewResolvedAuthNonce()
			if err == nil {
				err = stagedsecrets.WriteResolvedAuthEnv(resolvedAuthEnvRoot, os.Getenv(hooks.HarnessSecretsDirEnv), nonce, staged.ResolvedAuthEnv)
			}
			if err == nil {
				err = os.Setenv(envResolvedAuthStaged, nonce)
			}
			if err != nil {
				staged.ResolvedAuthEnv = nil
				log.Error("Failed to stage the resolved-auth environment entries: %v", err)
				reportInitFailure(agentHome, fmt.Errorf("failed to stage the resolved-auth environment entries: %w", err))
				return 1
			}
			resolvedAuthNonceThisPass = nonce
		}
		staged.ResolvedAuthEnv = nil
		_ = os.Unsetenv(stagedsecrets.EnvVar)
		log.Info("Staged %d file secret(s), %d harness secret(s) and %d resolved-auth env entr(ies)",
			len(staged.FileSecrets), harnessSecretCount, resolvedAuthCount)

		// Re-exec to purge SCION_STAGED_SECRETS from /proc/1/environ.
		//
		// os.Unsetenv removes the variable from Go's in-process copy, but
		// /proc/<pid>/environ is populated by the kernel from the execve(2)
		// environment and is never updated afterward. In rootless and keep-id
		// modes the child process shares a UID with PID 1 and can read
		// /proc/1/environ, exposing the raw secret blob for the lifetime of
		// the container.
		//
		// Re-execing with the cleaned os.Environ() causes a fresh execve(2),
		// which replaces the kernel's copy. On the second exec the env var is
		// absent, so the if-block above is skipped and init continues normally.
		//
		// All setup that ran before this point (StartReaper, setupHostUser,
		// log.Chown) is either superseded by the new process image or
		// idempotent on the second pass.
		//
		// See: miller79/scion#7
		//
		// Skipped for an embedded caller (see InitRunOptions.DisableReExec).
		if !opts.DisableReExec {
			cleanupStagedEnvFile = false
			if err := reExecWithCleanEnv(); err != nil {
				cleanupStagedEnvFile = true
				log.Error("Re-exec to clear /proc environ failed: %v (secret remains in /proc)", err)
				// Fall through — child-process inheritance is still blocked by
				// os.Unsetenv, so this degrades to the pre-fix behavior.
			}
		} else {
			log.Info("RunInit embedded: skipping environ-purge re-exec")
		}
	} else if transportCleared {
		// Only the staging pass above arms the staged-token and
		// resolved-auth markers; this re-exec carries neither.
		_ = os.Unsetenv(envHubTokenStaged)
		_ = os.Unsetenv(envResolvedAuthStaged)
		// Restart init with the cleaned environment, as above. On the
		// second pass the env var is absent and the file already exists,
		// so this branch is not taken again. Skipped for an embedded
		// caller (see InitRunOptions.DisableReExec).
		if !opts.DisableReExec {
			cleanupStagedEnvFile = false
			if err := reExecWithCleanEnv(); err != nil {
				cleanupStagedEnvFile = true
				log.Error("Re-exec with cleaned environment failed: %v", err)
			}
		} else {
			log.Info("RunInit embedded: skipping environ-purge re-exec")
		}
	}

	// Load and unset the runtime-provided withheld-key marker and hardened
	// mode marker after the environ-purge re-exec block (so both markers
	// survive re-exec on hub-connected starts) and before any hook, scion-env
	// write, startup child, sidecar service, or workload runs.
	initEnvPolicy := initenv.Load()
	_ = os.Unsetenv(envpolicy.HardenedEnvVar)

	// The resolved-auth entries the staging pass carried across the re-exec
	// are read and their file removed now, before anything else runs; they
	// go to the harness child's environment only (supervisor AuthEnv). A
	// carry file without the marker was not written by this init and is
	// removed unread.
	resolvedAuthNonce := resolvedAuthNonceThisPass
	if resolvedAuthNonce == "" {
		resolvedAuthNonce = os.Getenv(envResolvedAuthStaged)
	}
	_ = os.Unsetenv(envResolvedAuthStaged)
	resolvedAuthEnv, err := takeResolvedAuthEnv(resolvedAuthEnvRoot, resolvedAuthNonce)
	if err != nil {
		log.Error("Failed to read the staged resolved-auth environment entries: %v", err)
		reportInitFailure(agentHome, fmt.Errorf("failed to read the staged resolved-auth environment entries: %w", err))
		return 1
	}

	// Environment-type resolved secrets staged out-of-band by local container
	// runtimes (Docker, Podman, Apple Container) arrive in SCION_STAGED_ENV_DIR
	// so secret values never enter argv or container Config.Env. Read and
	// immediately unlink the file now (after any environ-purge re-exec and
	// before hooks, sidecar services, or the harness start), clear the path
	// variable, and pass the entries explicitly to PID 1 consumers that need
	// them (telemetry config, init firewall, git clone/GitHub App) and to the
	// harness supervisor without placing them into PID 1's os.Environ().
	stagedEnvDir := os.Getenv(stagedsecrets.EnvSecretsDirEnv)
	_ = os.Unsetenv(stagedsecrets.EnvSecretsDirEnv)
	stagedEnvSecrets, err := takeStagedEnvSecrets(stagedEnvDir)
	cleanupStagedEnvFile = false
	if err != nil {
		log.Error("Failed to read the staged environment secrets: %v", err)
		reportInitFailure(agentHome, fmt.Errorf("failed to read the staged environment secrets: %w", err))
		return 1
	}
	if tok, ok := stagedEnvSecrets["GITHUB_TOKEN"]; ok {
		initEnvPolicy.StagedGitToken = tok
		initEnvPolicy.StagedGitTokenSet = true
	}

	// In shell execution containers, isolate the runtime agent token before
	// any hub.NewClient() call (including telemetry/trajectory) and before any
	// workload process starts: configure /run/sciontool/auth/scion-token
	// (root-init) or memory-only (rootless / unwritable /run), take and unlink
	// the handoff file, and remove any stale .tmp file. Fails closed if the
	// handoff cannot be unlinked.
	if shellIsolation {
		if err := setupShellIsolatedTokenStore(targetUID, rootless); err != nil {
			log.Error("Failed to isolate runtime token: %v", err)
			reportInitFailure(agentHome, err)
			return 1
		}
	}

	// The token file this init staged from the runtime's payload is removed
	// as init returns, after the final hub reports (deferred calls run after
	// every return path below), but only when the agent's final outcome is
	// clean (stagedTokenCleanExit, set once the exit is classified, or when
	// the child exits 0 within the immediate-exit check). After a
	// crash, a limits stop or an init failure the platform restarts the
	// container with the same payload, so the file, which the refresh loop
	// keeps current, is kept for stageHubToken's iat rule. A file the broker
	// bind-mounted or copied in (docker, Kubernetes) is never staged and
	// stays as before.
	stagedTokenCleanExit := false
	if os.Getenv(envHubTokenStaged) == "1" {
		_ = os.Unsetenv(envHubTokenStaged)
		defer func() { finishStagedHubToken(stagedTokenCleanExit) }()
	}

	// Open the startup listener when the runtime asked for one (only the
	// cloudrun Instances runtime does, for its TCP startup probe). This runs
	// after the re-exec above so it opens once, and before the slower setup
	// below so the probe sees the port early. A bind failure is logged and
	// init carries on: the probe then fails and the platform restart makes
	// the problem visible.
	//
	// Declaring the listener port as the container port makes the platform
	// pass it in PORT. The listener holds that port for the life of init,
	// so PORT is dropped from what the harness, hooks and services inherit;
	// a workload that honours PORT then falls back to its own default
	// instead of failing to bind.
	if ln, err := startuplistener.Start(os.Getenv); err != nil {
		log.Error("%v", err)
	} else if ln != nil {
		port := os.Getenv(startuplistener.EnvPort)
		log.Info("Startup listener open on port %s", port)
		defer func() { _ = ln.Close() }()
		if os.Getenv("PORT") == port {
			_ = os.Unsetenv("PORT")
			log.Info("Dropped PORT=%s from the child environment (the startup listener holds it)", port)
		}
	}

	// Start telemetry pipeline if configured. This must happen after
	// staged secrets are written so that the GCP credentials file
	// referenced by SCION_OTEL_GCP_CREDENTIALS exists on disk, and passes
	// stagedEnvSecrets explicitly so telemetry env secrets (e.g.
	// SCION_OTEL_HEADERS) take effect without entering PID 1's os.Environ().
	var telemetryPipeline *telemetry.Pipeline
	telemetryCtx := context.Background()
	if pipeline := telemetry.NewWithEnv(stagedEnvSecrets); pipeline != nil {
		// Usage analytics outbox: the agent home, owned by the agent user
		// (init runs as root; hooks write the same outbox as that user).
		pipeline.SetAnalyticsOutbox(agentHome, targetUID, targetGID)
		pipeline.SetHubIDResolver(newAnalyticsHubIDResolver(hub.NewClient))
		var telemetryCancel context.CancelFunc
		telemetryCtx, telemetryCancel = context.WithCancel(context.Background())
		if err := startTelemetryWithUsageIngest(telemetryCtx, pipeline, hub.NewClient); err != nil {
			log.Error("Failed to start telemetry: %v", err)
			telemetryCancel()
			// Continue anyway - telemetry failure shouldn't block agent
		} else {
			telemetryPipeline = pipeline
			log.Info("Telemetry pipeline started")
			defer func() {
				if err := stopTelemetryWithTimeout(telemetryPipeline.Stop, telemetryStopBudget); err != nil {
					log.Error("Failed to stop telemetry: %v", err)
				}
				telemetryCancel()
			}()
		}
	}

	// Natively derived usage also feeds the session metrics state, so
	// session reports include model calls and tokens. A nil pipeline is a
	// no-op.
	runWireSessionUsage(telemetryPipeline, agentHome)

	// Start Track 2 raw trajectory shipper (self-gating against the Hub: backs
	// off cleanly on 404 when tokenomics.trajectory_capture is off).
	var harnessVersionFn func() string
	if telemetryPipeline != nil {
		harnessVersionFn = func() string {
			return telemetryPipeline.UsageDiagnostics().HarnessVersion
		}
	}
	trajectoryCtx, trajectoryCancel := context.WithCancel(context.Background())
	trajectoryRunner := startTrajectoryRunner(trajectoryCtx, agentHome, targetUID, targetGID, hub.NewClient, harnessVersionFn)
	defer func() {
		if trajectoryRunner != nil {
			trajectoryRunner.PreStop(context.Background())
		}
		trajectoryCancel()
	}()

	// Initialize lifecycle hooks manager. newLifecycleManager also reports
	// the value this run wants hub.EnforceTokenFileOwnerChecks called with —
	// both come from the identical requirePrivilegeDrop input, bundled into
	// one seam so a test can assert every part of "turn on enforced mode"
	// together, rather than trusting two independent call sites to stay in
	// sync. Still runs before any ReadTokenFile/ChownTokenFile call in the
	// rest of RunInit — see EnforceTokenFileOwnerChecks's own doc comment
	// for why every other caller leaves this at its default.
	lifecycleManager, enforceTokenOwnerChecks := runNewLifecycleManager(agentHome, targetUID, targetGID, enforcePrivilegeDrop)
	if lifecycleManager != nil {
		lifecycleManager.Withheld = initEnvPolicy.Withheld
	}
	if hardenedDockerDrop && !substratePrivilegeDrop {
		// Token-file owner checks are Substrate-specific (see
		// hub.EnforceTokenFileOwnerChecks); hardened Docker stages/mounts
		// tokens under standard Docker ownership and must keep them off.
		enforceTokenOwnerChecks = false
	}
	runEnforceTokenFileOwnerChecks(enforceTokenOwnerChecks)

	// Register status and logging handlers for lifecycle events
	// These handlers update agent-info.json and agent.log on container lifecycle events
	statusHandler := newInitStatusHandler(agentHome, targetUID, targetGID)
	loggingHandler := handlers.NewLoggingHandler()

	for _, eventName := range []string{hooks.EventPreStart, hooks.EventPostStart, hooks.EventPreStop, hooks.EventSessionEnd} {
		lifecycleManager.RegisterHandler(eventName, statusHandler.Handle)
		lifecycleManager.RegisterHandler(eventName, loggingHandler.Handle)
	}

	// Create telemetry handler for lifecycle-event spans and metrics.
	// Harness hook events are handled by separate `sciontool hook`
	// processes (hook.go), which also report session metrics to the Hub.
	// This handler sees only lifecycle events, which carry no session ID or
	// counts, so it does not report session metrics.
	var lifecycleProviders *telemetry.Providers
	if telemetryPipeline != nil && telemetryPipeline.Config() != nil {
		redactor := telemetry.NewRedactor(telemetryPipeline.Config().Redaction)

		// Create real providers for span + log export (batch mode for long-lived init)
		provCtx := context.Background()
		var provErr error
		lifecycleProviders, provErr = telemetry.NewProviders(provCtx, telemetryPipeline.Config(), true)
		if provErr != nil {
			log.Error("Failed to create lifecycle telemetry providers: %v", provErr)
		}

		registerLifecycleTelemetryHandler(lifecycleManager, lifecycleProviders, redactor)
		log.Info("Telemetry handler initialized for hook-to-span conversion")
	}
	if lifecycleProviders != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := lifecycleProviders.Shutdown(shutdownCtx); err != nil {
				log.Error("Failed to shutdown lifecycle telemetry providers: %v", err)
			}
		}()
	}

	// Detect whether a container-script harness has staged a manifest that
	// requires pre-start provisioning. When required, pre-start hook failures
	// must abort startup rather than silently launching a misconfigured child.
	harnessReq, harnessReqErr := hooks.LoadHarnessManifestRequirement(agentHome)
	if harnessReqErr != nil {
		log.Error("Failed to load harness manifest: %v", harnessReqErr)
		// Fatal: the staged manifest cannot be interpreted, or names a
		// provisioner that cannot run (legacy "builtin").
		reportInitFailure(agentHome, fmt.Errorf("failed to load harness manifest: %w", harnessReqErr))
		return 1
	}

	// Detect whether a project pre-start hook was staged by the broker.
	// The presence of this file means the operator explicitly configured a hook
	// and startup should be aborted if it fails (abort-on-failure policy).
	// Only Substrate redirects broker-staged hooks into hooks.EnforcedHooksDir;
	// hardened Docker stages 30-project-custom under $HOME/.scion/hooks/pre-start.d.
	projectHookPath := resolveProjectHookPath(agentHome, substratePrivilegeDrop)
	_, projectHookStatErr := os.Stat(projectHookPath)
	projectHookStaged := projectHookStatErr == nil

	// Opt-in egress firewall. When the runtime owns network-namespace setup
	// (SCION_METADATA_INTERCEPTION_SOURCE=runtime), the short-lived
	// netns-setup container runs init-firewall.sh before installing the
	// metadata redirect rules, so init skips it here. Otherwise it runs
	// before the metadata server start because the script resets the nat
	// and filter tables.
	runtimeManagedInterception := metaCfg != nil &&
		metaCfg.InterceptionRequired &&
		metaCfg.InterceptionSource == metadata.InterceptionSourceRuntime
	legacyInContainerInterception := metaCfg != nil &&
		metaCfg.InterceptionRequired &&
		metaCfg.InterceptionSource == ""
	if legacyInContainerInterception {
		log.Warn("Runtime-managed metadata interception marker (%s=%s) is absent; using legacy in-container setup (upgrade broker to a build that supports runtime-managed interception)",
			metadata.InterceptionSourceEnvVar, metadata.InterceptionSourceRuntime)
	}
	var firewallInstalled bool
	if !runtimeManagedInterception {
		warnIgnoredFirewallPolicyEnv()
		var fwErr error
		firewallInstalled, fwErr = setupInitFirewallWithEnv(firewallpolicy.Policy{}, stagedEnvSecrets)
		if fwErr != nil {
			reportInitFailure(agentHome, fwErr)
			removeTransportTokenOnRefusal()
			stagedTokenCleanExit = true
			return 1
		}
	}

	// Initialize hubClient early so the metadata server's fetch callbacks
	// can use it without data races or startup race conditions.
	hubClient := hub.NewClient()
	logHubOperatingMode(hubClient)
	if hubClient != nil && hubClient.IsConfigured() {
		resolveCtx, resolveCancel := context.WithTimeout(context.Background(), hubResolveTimeout)
		resolveErr := checkHubHostResolvable(resolveCtx, hubClient.HubURL())
		resolveCancel()
		if resolveErr != nil {
			log.Error("%v", resolveErr)
			reportInitFailureLocalOnly(agentHome, targetUID, targetGID, resolveErr)
			return 1
		}
	}

	// Start GCP metadata server if configured. This runs before the git
	// clone, pre-start hooks, sidecar services and the harness, so that
	// the CAP_NET_ADMIN drop below happens before any of them start (see
	// init_netadmin.go for the full ordering).
	var metadataServer *metadata.Server
	if metaCfg != nil {
		// Wire up dynamic token retrieval so the metadata server always
		// uses the latest agent token after refresh, not the startup value.
		metaCfg.TokenFunc = func() string {
			return hub.ReadTokenFile()
		}
		// Delegate GCP token fetching to the hub client so the metadata
		// server uses the correct auth headers (X-Scion-Agent-Token) and
		// OIDC transport layer. hubClient is created just above, before
		// the server starts, so the closures always see it.
		metaCfg.FetchGCPToken = func(ctx context.Context, scopes []string) (*metadata.GCPAccessTokenResponse, error) {
			hc := hubClient
			if hc == nil || !hc.IsConfigured() {
				return nil, fmt.Errorf("hub client not initialized")
			}
			hubResp, err := hc.FetchGCPToken(ctx, scopes)
			if err != nil {
				return nil, err
			}
			return &metadata.GCPAccessTokenResponse{
				AccessToken: hubResp.AccessToken,
				ExpiresIn:   hubResp.ExpiresIn,
				TokenType:   hubResp.TokenType,
			}, nil
		}
		metaCfg.FetchGCPIdentityToken = func(ctx context.Context, audience string) (string, error) {
			hc := hubClient
			if hc == nil || !hc.IsConfigured() {
				return "", fmt.Errorf("hub client not initialized")
			}
			return hc.FetchGCPIdentityToken(ctx, audience)
		}
		metadataServer = metadata.New(*metaCfg)
		// Nothing long-running may outlive an early return (a failed
		// start or drop, a clone, pre-start, overlay or working-directory
		// failure): stop the server on every return path. Stop is
		// idempotent, so the normal-shutdown stop below is unaffected.
		defer runMetadataServerStop(metadataServer)
		metaCtx := context.Background()
		if err := runMetadataServerStart(metaCtx, metadataServer); err != nil {
			if metaCfg.StartFailureIsFatal(err) {
				// Fail closed: the harness must not run in block or assign
				// mode without the metadata server and, where the runtime
				// granted it, the interception. This is the late backstop
				// behind metadataProtectionPreflight: it runs after staging,
				// so the transport token file goes too, and the staged hub
				// credential (if this init staged it) through the deferred
				// finishStagedHubToken. File-secret targets and the
				// harness-secrets dir stay; see removeTransportTokenOnRefusal.
				log.Error("Failed to start metadata server (mode=%s); not starting the harness: %v", metaCfg.Mode, err)
				reportInitFailure(agentHome, fmt.Errorf("GCP metadata server could not start in %s mode: %w", metaCfg.Mode, err))
				removeTransportTokenOnRefusal()
				stagedTokenCleanExit = true
				return 1
			}
			log.Warn("Metadata server not started (mode=%s, host networking); continuing: %v", metaCfg.Mode, err)
		} else {
			log.Info("GCP metadata server started (mode=%s, port=%d)", metaCfg.Mode, metaCfg.Port)
			if runtimeManagedInterception {
				if err := runWaitForRedirect(metaCtx, metadataServer.ProbePath(), metadataServer.ProbeToken()); err != nil {
					log.Error("Metadata redirect verification failed (mode=%s); not starting the harness: %v", metaCfg.Mode, err)
					reportInitFailure(agentHome, err)
					removeTransportTokenOnRefusal()
					stagedTokenCleanExit = true
					return 1
				}
				if err := runVerifyIPv6Blocked(metaCtx); err != nil {
					log.Error("IPv6 metadata verification failed (mode=%s); not starting the harness: %v", metaCfg.Mode, err)
					reportInitFailure(agentHome, err)
					removeTransportTokenOnRefusal()
					stagedTokenCleanExit = true
					return 1
				}
			} else if legacyInContainerInterception {
				if err := runInstallInterceptionRules(metaCfg.Mode, metaCfg.Port); err != nil {
					log.Error("Legacy in-container metadata interception setup failed (mode=%s); not starting the harness: %v", metaCfg.Mode, err)
					reportInitFailure(agentHome, errMetadataProtectionUnavailable)
					removeTransportTokenOnRefusal()
					stagedTokenCleanExit = true
					return 1
				}
				legacyProbeCtx, legacyProbeCancel := context.WithTimeout(metaCtx, legacyRedirectProbeDeadline)
				probeErr := runWaitForRedirect(legacyProbeCtx, metadataServer.ProbePath(), metadataServer.ProbeToken())
				legacyProbeCancel()
				if probeErr != nil {
					log.Error("Legacy in-container metadata redirect verification failed (mode=%s); not starting the harness: %v", metaCfg.Mode, probeErr)
					reportInitFailure(agentHome, probeErr)
					removeTransportTokenOnRefusal()
					stagedTokenCleanExit = true
					return 1
				}
				if err := runVerifyIPv6Blocked(metaCtx); err != nil {
					log.Error("Legacy in-container IPv6 metadata verification failed (mode=%s); not starting the harness: %v", metaCfg.Mode, err)
					reportInitFailure(agentHome, err)
					removeTransportTokenOnRefusal()
					stagedTokenCleanExit = true
					return 1
				}
			}
		}
	}

	// Network setup is complete: drop CAP_NET_ADMIN if present before
	// anything else starts (clone, pre-start hooks, services, the harness).
	// The drop is required (fatal on failure) when init itself installed the
	// opt-in firewall or legacy in-container metadata interception rules;
	// otherwise it runs as best-effort hardening.
	required := firewallInstalled || legacyInContainerInterception
	if metadataServer != nil || firewallInstalled {
		if err := dropNetAdmin(required); err != nil {
			reportInitFailure(agentHome, err)
			removeTransportTokenOnRefusal()
			stagedTokenCleanExit = true
			return 1
		}
	}

	// Configure scoped git safe.directory entries in the agent's global
	// ~/.gitconfig so git works in project-storage trees and worktrees owned
	// by another UID (ptone/scion#6656). Runs before runGitCloneWorkspace so
	// clone-time git commands also trust the workspace when it is owned by
	// another UID.
	if err := runConfigureGitSafeDirectories(agentHome, targetUID, targetGID, opts.RequirePrivilegeDrop, initEnvPolicy); err != nil {
		log.Error("Failed to configure git safe.directory: %v", err)
	}

	// Clone git workspace BEFORE pre-start hooks so that provisioners
	// (e.g. antigravity) see the populated workspace rather than an empty
	// one.  The clone depends only on environment variables and agent
	// config — not on anything produced by pre-start hooks.  Running it
	// first also prevents provisioner-created files (e.g. .agents/) from
	// causing inspectEmptyWorkspace to return false and skipping the clone.
	// See: https://github.com/ptone/scion/issues/739
	// Copy project SSH git key files from a read-only host-tmpfs bind mount
	// (Docker/Podman) into the container's in-memory tmpfs (/run/scion/mem)
	// before any git clone or global gitconfig reconciliation. Readers use only
	// the /run/scion/mem copy.
	if srcDir := os.Getenv(stagedsecrets.GitSSHSourceDirEnv); srcDir != "" {
		if err := stageGitSSHFromSourceMount(harnessSecretsRoot, srcDir, os.Getenv(stagedsecrets.GitSSHDirEnv)); err != nil {
			log.Error("Failed to stage project SSH git key into in-memory tmpfs: %v", err)
			reportInitFailure(agentHome, fmt.Errorf("failed to stage project SSH git key: %w", err))
			return 1
		}
		_ = os.Unsetenv(stagedsecrets.GitSSHSourceDirEnv)
	}

	// Reconcile global $HOME/.gitconfig core.sshCommand before runGitCloneWorkspace
	// when no staged key is present so a stale entry from an earlier keyed start
	// cannot affect an unkeyed restart's clone. When a staged key is present,
	// global configuration runs after runGitCloneWorkspace below so an unbound
	// initial clone on a fresh home does not inherit it.
	if _, _, _, hasStagedSSH := stagedGitSSHPaths(os.Getenv(stagedsecrets.GitSSHDirEnv)); !hasStagedSSH {
		if err := configureGitSSHWithPolicy(agentHome, targetUID, targetGID, opts.RequirePrivilegeDrop, initEnvPolicy); err != nil {
			log.Error("Refusing git SSH reconciliation: %v", err)
		}
	}

	cloneStepStart := time.Now()
	cloneErr := runGitCloneWorkspace(targetUID, targetGID, agentHome, opts.RequirePrivilegeDrop, initEnvPolicy)
	slog.Info("sciontool init: clone step complete", "elapsed_ms", time.Since(cloneStepStart).Milliseconds(), "ok", cloneErr == nil)
	if err := cloneErr; err != nil {
		log.Error("Git clone failed: %v", err)

		// Update local agent-info.json to error state so local status readers
		// and the broker heartbeat see the failure and error message.
		errMsg := fmt.Sprintf("git clone failed: %v", err)
		_ = statusHandler.UpdatePhaseAndMessage(state.PhaseError, "", errMsg)

		// Report error to Hub directly so the agent doesn't stay stuck in "cloning" state.
		// This is best-effort; the broker heartbeat will also pick up the error from
		// agent-info.json as a fallback if this call fails (e.g. network unreachable).
		if hubClient := hub.NewClient(); hubClient != nil && hubClient.IsConfigured() {
			hubCtx, hubCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if hubErr := hubClient.ReportState(hubCtx, state.PhaseError, "", errMsg); hubErr != nil {
				log.Error("Failed to report clone error to Hub: %v", hubErr)
			}
			hubCancel()
		} else {
			log.Info("Hub client not configured, clone error will be relayed via broker heartbeat")
		}
		return 1
	}

	// Run pre-start hooks (after setup, before child process)
	log.Info("Running pre-start hooks...")
	preStartStart := time.Now()
	preStartErr := lifecycleManager.RunPreStart()
	slog.Info("sciontool init: pre-start hooks complete", "elapsed_ms", time.Since(preStartStart).Milliseconds(), "ok", preStartErr == nil)
	if err := preStartErr; err != nil {
		log.Error("Pre-start hooks failed: %v", err)
		if harnessReq.Required || projectHookStaged {
			// On restart, check for an existing env overlay from a previous
			// successful run. If it exists, we can fall through and let
			// LoadEnvOverlay use the existing file instead of aborting.
			// This makes restarts resilient to transient provisioner failures
			// while still requiring success on first creation.
			var fallbackExists bool
			if harnessReq.EnvOverlayPath != "" {
				existingOverlay, _, pathErr := harnessReq.ResolveEnvOverlay(agentHome)
				if pathErr != nil {
					log.Error("Cannot locate previous env overlay: %v", pathErr)
				} else if _, statErr := os.Stat(existingOverlay); statErr == nil {
					log.Warn("Pre-start provisioning failed but previous env overlay exists at %s, using fallback", existingOverlay)
					fallbackExists = true
				}
			}
			if !fallbackExists {
				log.Error("Pre-start provisioning is required; aborting startup")
				// Local state and the Hub, like the clone failure: a
				// runtime whose broker cannot read agent-info.json
				// would otherwise never see the reason. The error is
				// bounded and its provisioner detail sanitized
				// (hooks.HarnessProvisionFailureDetail).
				reportInitFailure(agentHome, fmt.Errorf("pre-start hook failed: %w", err))
				return 1
			}
		}
		// Continue anyway — non-required harness hooks failing shouldn't prevent startup
	}

	// After pre-start hooks, fix up ownership of any files provisioners
	// created as root. Provisioning runs before privilege drop, so scripts
	// may write files owned by root:root into the bind-mounted workspace
	// or the agent home directory. The non-root broker cannot delete
	// root-owned files later, so we chown them now — skipping the walk
	// when no pre-start hook ran as root on this start.
	runPostPreStartOwnershipFixup(targetUID, targetGID, agentHome, opts.RequirePrivilegeDrop, lifecycleManager.PreStartRanAsRoot())

	// Resolve the harness working directory now — after runGitCloneWorkspace
	// and the post-pre-start-hook ownership fixup above have both run, and
	// before anything that starts a long-running component on the harness's
	// behalf (sidecar services, the hub secret fetch; the metadata server is
	// network setup and already running, see init_netadmin.go) or builds
	// the supervisor.Config — so a resolver that depends on the
	// workspace being present and searchable by the scion uid
	// (substrate-serve's, in particular) sees it in its final state rather
	// than whatever the broker's bind mount left it in, and a resolver
	// failure exits before any of those start. See
	// InitRunOptions.ResolveWorkingDir's doc comment for why this placement
	// matters and what nil means for every other caller. ResolveWorkingDir's
	// result supersedes opts.WorkingDir outright when both are set — see
	// that field's own doc comment for why no caller does today.
	if opts.ResolveWorkingDir != nil {
		workingDir, err := opts.ResolveWorkingDir()
		if err != nil {
			log.Error("%v", err)
			// Wrapped with a fixed prefix, like every other reportInitFailure
			// call site below, rather than passed through directly: err's
			// own text is bounded (ResolveWorkingDir's implementations only
			// ever name candidate paths and uids tried — see
			// resolveSubstrateHarnessCwd's doc comment), but reportInitFailure's
			// own contract is "callers only pass fixed, secret-free errors",
			// and passing a resolver's own err straight through reads like an
			// exception to that rule rather than an instance of it.
			reportInitFailure(agentHome, fmt.Errorf("failed to resolve harness working directory: %w", err))
			return exitCodeNoUsableHarnessCwd
		}
		opts.WorkingDir = workingDir
	}
	// Mirror the harness child's own resolved cwd into the lifecycle
	// manager now that it is final, so a dropped post-start/pre-stop/
	// session-end hook (executeScriptEnforced) gets the same cwd the
	// harness process itself runs in — "env and cwd handled the same way as
	// the harness process". A pre-start hook runs before this line, so a
	// dropped pre-start hook's cwd is whatever init's own cwd already is,
	// same as this field's zero-value contract.
	lifecycleManager.WorkloadWorkingDir = opts.WorkingDir

	// Load and validate the env overlay produced by the pre-start
	// provisioner, and hand its usage-source selection to the
	// already-running telemetry pipeline.
	harnessEnvOverlay, nativeTelemetryPolicy, overlayErr := loadHarnessEnvOverlay(telemetryCtx, harnessReq, agentHome, telemetryPipeline)
	if overlayErr != nil {
		reportInitFailure(agentHome, overlayErr)
		return 1
	}
	// Report the settled usage-source decision for Hub meter_health
	// supported_signals; only SCION_USAGE_SOURCE is read from the overlay.
	telemetryPipeline.SettleUsageSource(harnessEnvOverlay, nativeTelemetryPolicy)

	// Configure git credentials for shared-workspace projects (git-workspace hybrid).
	// The workspace is pre-cloned on the host; agents need credentials to push/pull.
	if resolveIsSharedGitWorkspace() {
		if err := configureSharedWorkspaceGitWithPolicy(agentHome, targetUID, targetGID, opts.RequirePrivilegeDrop, initEnvPolicy); err != nil {
			log.Error("Refusing shared workspace git configuration: %v", err)
		}
	}

	// Reconcile global $HOME/.gitconfig core.sshCommand on every start: write it
	// when staged project SSH git key files exist, or unset a stale Scion-managed
	// entry when no key is staged (preserving user-configured values).
	if err := configureGitSSHWithPolicy(agentHome, targetUID, targetGID, opts.RequirePrivilegeDrop, initEnvPolicy); err != nil {
		log.Error("Refusing git SSH configuration: %v", err)
	}

	// Ensure fallback git user.name and user.email in <agentHome>/.gitconfig
	// across all workspace modes without clobbering existing config or explicit
	// GIT_AUTHOR_* / GIT_COMMITTER_* env vars. Skipped in interactive shell
	// execution containers.
	if !shellIsolation {
		if err := configureGitIdentityWithPolicy(agentHome, targetUID, targetGID, opts.RequirePrivilegeDrop, initEnvPolicy); err != nil {
			log.Error("Refusing git identity configuration: %v", err)
		}
	}

	if shellIsolation {
		// In shell execution containers, remove any stale ~/.scion/scion-env
		// (so .zshrc never re-injects stripped SCION_* control vars) and seed
		// ~/.scion/context.yaml if absent so `scion hub auth login` / `scion login`
		// discovers the Hub with zero flags. Both run before sup.Run.
		if err := removeEnvFileNoFollow(agentHome); err != nil {
			log.Error("Failed to remove stale scion-env file (interactive zsh sessions may re-source SCION_* control variables from ~/.scion/scion-env): %v", err)
		}
		if err := seedShellCLIContext(agentHome, targetUID, targetGID, os.Getenv); err != nil {
			log.Error("Failed to seed CLI context: %v", err)
		}
	} else {
		// Write critical environment variables to a shell-sourceable file so that
		// processes launched by harnesses (which may re-exec with a filtered env)
		// can recover the full SCION environment. The file is sourced by .bashrc/.zshrc.
		writeEnvFile(agentHome, targetUID, targetGID)
	}

	// For execution containers (SCION_HARNESS=shell), write a one-screen MOTD
	// and login-shell profile snippet so first attach displays usage, S9
	// credential guidance, registration command, and home-persistence status.
	writeExecContainerMOTD()

	// Seed system ffmpeg symlinks from the base image into Playwright's default
	// persistent home registry (~/.cache/ms-playwright) when the seed directory
	// is present, keeping runtime browser downloads persistent across restarts.
	runSeedPlaywrightFfmpegCache(agentHome, playwrightFfmpegSeedDir, targetUID, targetGID)

	// Read and start sidecar services
	var svcManager *services.Manager
	// Workaround: Claude Code creates a dangling symlink at
	// ~/.claude/debug/latest that causes apple-container removal to hang.
	// Pre-create the directory as read-only (0555) so no symlinks can be
	// created inside it. We use chmod rather than chown because chown is
	// silently a no-op on VirtioFS mounts used by the Apple VZ runtime.
	if isClaude(childArgs) {
		debugDir := filepath.Join(agentHome, ".claude", "debug")
		runBlockClaudeDebugSymlink(debugDir, opts.RequirePrivilegeDrop)
	}

	servicesPath := filepath.Join(agentHome, ".scion", "scion-services.yaml")
	log.Debug("Looking for services config at: %s", servicesPath)
	if data, err := runReadServicesYAML(servicesPath, opts.RequirePrivilegeDrop); err == nil {
		var specs []api.ServiceSpec
		if err := yaml.Unmarshal(data, &specs); err != nil {
			log.Error("Failed to parse scion-services.yaml: %v", err)
		} else {
			// Authoritative gate for the service-Name-as-path-component
			// content-trust class: reject anything that isn't safe to use
			// as a single path component BEFORE any consumer of Name
			// (openLogs' log-path builder, but also every log tag this
			// package emits) ever sees it. See ValidateServiceName's own
			// doc comment for the exact rule and why this runs
			// unconditionally, on every runtime. An invalid Name drops
			// only that one service (logged, name quoted/capped/escaped —
			// never emit a raw workload-chosen string into the log) —
			// every other valid service still gets its own chance to
			// start, consistent with the per-service drop behaviour
			// openLogs failures already have.
			specs = validateServiceSpecs(specs)
			if len(specs) > 0 {
				log.Info("Starting %d sidecar service(s)...", len(specs))
				svcManager = services.New(gracePeriod)
				svcManager.SetWorkloadIsolation(shellIsolation)
				svcCtx := context.Background()
				servicesStart := time.Now()
				svcErr := runServicesStart(svcCtx, svcManager, specs, targetUID, targetGID, "scion", opts.RequirePrivilegeDrop)
				slog.Info("sciontool init: sidecar services started", "elapsed_ms", time.Since(servicesStart).Milliseconds(),
					"count", len(specs), "ok", svcErr == nil)
				if err := svcErr; err != nil {
					log.Error("Failed to start services: %v", err)
					// Continue — service failure shouldn't block harness
				}
			}
		}
	}

	// Publish what this process knows about its own agent credential for
	// sciontool doctor. The first write happens here, before the child
	// starts, so doctor never reads a state left by an earlier run as
	// this one's. Only published when init runs as root.
	credStateCtx, credStateCancel := context.WithCancel(context.Background())
	_, stopCredState := hub.PublishCredentialStateWithStop(credStateCtx, hubClient)
	defer func() {
		credStateCancel()
		stopCredState()
	}()

	if metadataServer != nil {
		// Remove pre-existing gcloud configuration state so that gcloud
		// re-initializes and discovers the emulated metadata server via
		// GCE_METADATA_ROOT. gcloud only checks for the metadata server
		// during its first-run configuration detection.
		// We preserve application_default_credentials.json which may be
		// bind-mounted as a secret (gcloud-adc).
		runCleanGcloudConfigForMetadata(filepath.Join(agentHome, ".config", "gcloud"), opts.RequirePrivilegeDrop)
	}

	// Pre-flight checks: verify key paths are accessible before launching child
	if rootless {
		if _, err := os.Stat(agentHome); err != nil {
			log.Error("Pre-flight: agent home %s is not accessible: %v", agentHome, err)
		} else if f, err := os.CreateTemp(agentHome, ".scion-preflight-*"); err != nil {
			log.Error("Pre-flight: cannot write to agent home %s: %v (uid=%d)", agentHome, err, os.Geteuid())
		} else {
			_ = os.Remove(f.Name())
			_ = f.Close()
			log.Debug("Pre-flight: agent home %s is writable (uid=%d)", agentHome, os.Geteuid())
		}
		if _, err := exec.LookPath("tmux"); err != nil {
			log.Error("Pre-flight: tmux not found on PATH: %v", err)
		}
	}

	// Fetch secrets from the hub if SCION_SECRET_KEYS is set (#127, P2d).
	// Absent or empty is the normal case today and is a clean no-op.
	var secretOverrides map[string]string
	if secretKeysRaw := os.Getenv("SCION_SECRET_KEYS"); secretKeysRaw != "" {
		keys := splitSecretKeys(secretKeysRaw)
		if len(keys) > 0 && hubClient != nil && hubClient.IsConfigured() {
			secretFetchStart := time.Now()
			secretOverrides = runFetchSecretOverrides(hubClient, keys)
			slog.Info("sciontool init: secret fetch complete", "elapsed_ms", time.Since(secretFetchStart).Milliseconds(), "count", len(keys))
		} else if len(keys) > 0 {
			log.Error("SCION_SECRET_KEYS is set but hub client is not configured — cannot fetch secrets")
		}
	}

	// Before the harness starts, drop the session-metrics tombstone the
	// previous shutdown may have left, so a resumed session is counted.
	runClearSessionTombstoneAtStartup(agentHome)

	// A harness whose usage source is native holds its session reports at
	// session-end, so late native usage is added first; send them once
	// they are due. Stopped before the shutdown backstop below, which
	// sends what is still held.
	stopHeldReportSender := runStartHeldReportSender(agentHome, harnessEnvOverlay, hub.NewClient)
	defer stopHeldReportSender()

	// Start the local Unix-socket status coalescer so rapid active-work hook
	// transitions (thinking, executing, working) are debounced before POSTing
	// to the Hub. Hooks fall back to direct POST if the socket is unavailable.
	var statusRelay *statusrelay.Relay
	if hubClient != nil && hubClient.IsConfigured() {
		var relayOwner *wakesock.Owner
		if targetUID > 0 {
			relayOwner = &wakesock.Owner{UID: targetUID, GID: targetGID}
		}
		if r, err := statusrelay.New(statusrelay.Config{
			SocketPath: statusrelay.SocketPath(agentHome),
			Owner:      relayOwner,
			Sender:     hubClient.UpdateStatus,
		}); err != nil {
			log.Error("Failed to create status relay: %v", err)
		} else if err := r.Start(context.Background()); err != nil {
			log.Warn("Status relay unavailable (hooks will fall back to direct Hub POST): %v", err)
		} else {
			statusRelay = r
			defer func() {
				flushCtx, flushCancel := context.WithTimeout(context.Background(), statusrelay.DefaultFlushTimeout)
				defer flushCancel()
				if err := statusRelay.Stop(flushCtx); err != nil {
					log.Debug("Status relay stop error: %v", err)
				}
			}()
		}
	}

	// Detect effective container CPU/memory limits from Linux cgroups, set
	// unset GOMAXPROCS/GOMEMLIMIT so child processes (harness, builds, tests,
	// SSH sessions) size themselves to the cgroup rather than the host, and
	// format the startup banner line.
	resourceBanner := detectAndApplyResourceLimits()

	// Create supervisor with configuration
	config := harnessSupervisorConfig(opts, gracePeriod, targetUID, targetGID, rootless, harnessEnvOverlay, nativeTelemetryPolicy, secretOverrides)
	config.AuthEnv = resolvedAuthEnv
	config.EnvSecrets = stagedEnvSecrets
	config.WorkloadIsolation = shellIsolation
	sup := supervisor.New(config)

	// Create a cancellable context for graceful shutdown. When ShutdownCtx is
	// supplied by an embedded caller (e.g. substrate-serve's prepare-snapshot),
	// cancelling it drives a clean supervisor teardown without reporting a
	// final "stopped" status to the Hub.
	parentCtx := context.Background()
	if opts.ShutdownCtx != nil {
		parentCtx = opts.ShutdownCtx
	}
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Set up signal handling with pre-stop hook for graceful shutdown.
	// requestedShutdown tracks whether the process received an intentional
	// SIGTERM/SIGINT so classifyExit can distinguish a clean stop from a crash.
	var requestedShutdown atomic.Bool
	isShutdownRequested := func() bool {
		return requestedShutdown.Load() || (opts.ShutdownCtx != nil && opts.ShutdownCtx.Err() != nil)
	}
	// Start Layer 2 auth-refresh watcher if any file secrets opted into CAS
	// write-back. Runs lightly in the background while the supervised harness
	// is alive, plus one best-effort 5s check during graceful pre-stop.
	var authWatcher *authRefreshWatcher
	if hubClient != nil && hubClient.IsConfigured() && !shellIsolation {
		authWatcher = newAuthRefreshWatcher(agentHome, hubClient, targetUID, targetGID)
	}
	stopAuthWatcher := authWatcher.Start(ctx)
	defer stopAuthWatcher()

	if opts.forwardsTermSignal() {
		sigHandler := supervisor.NewSignalHandler(sup, cancel).
			WithPreStopHook(func() error {
				requestedShutdown.Store(true)
				if authWatcher != nil {
					preStopCtx, preStopCancel := context.WithTimeout(context.Background(), authRefreshPreStopTimeout)
					authWatcher.CheckOnce(preStopCtx)
					preStopCancel()
				}
				log.Info("Running pre-stop hooks...")
				return lifecycleManager.RunPreStop()
			})
		sigHandler.Start()
		defer sigHandler.Stop()
	} else {
		// DisableTermSignalForwarding (substrate-serve): the caller owns
		// SIGTERM handling for the whole process, so RunInit must not also
		// listen for it here — doing so would shut down the child out from
		// under the caller's own signal handling. See
		// InitRunOptions.DisableTermSignalForwarding.
		log.Info("Termination-signal forwarding disabled for this init run; the child will not be stopped on SIGTERM/SIGINT by this code path")
	}

	// Validate SCION_MAX_DURATION strictly before launching the child process so
	// invalid, negative, or whitespace-padded values fail closed rather than
	// silently running without a duration limit.
	maxDurStr := os.Getenv("SCION_MAX_DURATION")
	maxDur, hasMaxDur, err := maxDurationLimit(maxDurStr)
	if err != nil {
		log.Error("Invalid SCION_MAX_DURATION %q: %v", maxDurStr, err)
		return 1
	}

	// Run the child process under supervision
	// We use a goroutine to allow post-start hooks to run after process starts
	exitChan := make(chan struct {
		code int
		err  error
	}, 1)

	// Start a new harness-readiness run before tmux starts: drop the previous
	// run's files and record a fresh nonce and the ready spec the broker
	// passed in. The agent runtime waits on these before pasting a buffered
	// message. Failure only means the runtime falls back to its session-age
	// check, so it is not fatal.
	readySpec := hooks.LoadReadySpec(os.Getenv)
	readyNonce, err := writeInitRunFile(readySpec)
	if err != nil {
		log.Warn("Harness readiness: writing init-run file: %v", err)
		readyNonce = ""
	}
	statusHandler.InitRunID = readyNonce
	readyMode := state.ReadyModeForStrategy(readySpec.Strategy)
	removeStaleHarnessExitFiles()

	// Best-effort tmux first-line startup banners: resource limits and
	// trajectory capture notice. Check injectable shape before contacting the
	// Hub and before taking harnessLaunchedAt so Hub latency is not counted as
	// harness launch time.
	childArgs = injectTmuxResourceBanner(childArgs, resourceBanner)
	childArgs = maybeInjectTmuxTrajectoryNotice(ctx, hubClient, childArgs, trajectoryNoticeFetchTimeout)

	harnessLaunchedAt := time.Now()

	// The conduit SSH server and its host key are prepared, and the first
	// host key report attempted (bounded), before the harness starts.
	var conduitSSH *sshd.Config
	if hubClient != nil && hubClient.IsConfigured() && !opts.DisablePortForwarding {
		conduitSSH = prepareConduitSSHWithDeniedPorts(hubClient, !opts.DisableConduit,
			conduitPTYUser(targetUID, targetGID, rootless, opts.RequirePrivilegeDrop),
			sshSessionEnv(config), os.Getenv, opts.ExtraDeniedPorts)
	}

	// since_init_ms (not elapsed_ms, unlike the other sciontool init: lines
	// above): this is the time since process start, the same quantity as
	// startup_ms below, not the duration of a single step. Naming it
	// differently keeps a step-line summation from silently double-counting
	// it.
	slog.Info("sciontool init: launching harness", "since_init_ms", time.Since(initStart).Milliseconds())
	supChildArgs := childArgs
	var lateHandoffPending string
	if shellIsolation {
		if beforeVerifyHandoffAbsentForTest != nil {
			beforeVerifyHandoffAbsentForTest()
		}
		var reconcileErr error
		lateHandoffPending, reconcileErr = reconcileShellHandoffBeforeSupervisorRun(hubClient)
		if reconcileErr != nil {
			log.Error("Refusing to start workload: %v", reconcileErr)
			reportInitFailure(agentHome, reconcileErr)
			return 1
		}
		supChildArgs = resolveShellStartCmdArgs(childArgs, os.Getenv)
		if hasUnresolvedScionEnvRef(supChildArgs) {
			log.Error("Unresolved $SCION_ or ${SCION_ reference remains in child argv under shell workload isolation; SCION_* variables are stripped so tmux or the workload may not start")
		}
	}
	if beforeSupervisorRunForTest != nil {
		beforeSupervisorRunForTest(config)
	}
	if opts.ShutdownCtx != nil && opts.ShutdownCtx.Err() != nil {
		log.Info("Init shutdown requested before harness launch; exiting cleanly")
		if svcManager != nil {
			svcShutdownCtx, svcShutdownCancel := context.WithTimeout(context.Background(), gracePeriod)
			_ = runServicesShutdown(svcShutdownCtx, svcManager)
			svcShutdownCancel()
		}
		stagedTokenCleanExit = true
		return 0
	}
	go func() {
		code, err := sup.Run(ctx, supChildArgs)
		exitChan <- struct {
			code int
			err  error
		}{code, err}
	}()

	// Heartbeat and token refresh control variables - declared here so they're accessible during shutdown and auth reset
	var heartbeatCancel context.CancelFunc
	var heartbeatDone <-chan struct{}
	var tokenRefreshCancel context.CancelFunc
	var tokenRefreshDone <-chan struct{}
	var ghTokenRefreshCancel context.CancelFunc
	var ghTokenRefreshDone <-chan struct{}
	var delegationHelper *delegation.Helper
	var readyWatchCancel context.CancelFunc
	var readyWatchDone chan struct{}

	// Wait a moment for process to start, then run post-start hooks
	// Use a short timeout to detect immediate startup failures
	log.Debug("Waiting for child process startup (%v check)...", childStartupCheckWindow)
	select {
	case result := <-exitChan:
		observeChildStartupPath(true)
		if opts.ShutdownCtx != nil && opts.ShutdownCtx.Err() != nil {
			if svcManager != nil {
				svcShutdownCtx, svcShutdownCancel := context.WithTimeout(context.Background(), gracePeriod)
				_ = runServicesShutdown(svcShutdownCtx, svcManager)
				svcShutdownCancel()
			}
			stagedTokenCleanExit = true
			return 0
		}
		// Child exited immediately - likely a startup error
		if result.err != nil {
			log.Error("Child exited immediately with error: %v (uid=%d, gid=%d)", result.err, os.Geteuid(), os.Getegid())
			reportInitFailure(agentHome, fmt.Errorf("child process failed to start: %w", result.err))
			return 1
		}
		log.Info("Child exited immediately with code %d (uid=%d, gid=%d)", result.code, os.Geteuid(), os.Getegid())
		// tmux exits 0 once the agent window's session ends, so the child's
		// code says nothing about the harness: take the harness's own code
		// from the wrapper's file, and treat a missing file from the
		// wrapper as the harness never starting.
		harnessCode := readHarnessExitCode()
		outcome, crashed := classifyImmediateExit(result.code, harnessCode,
			childRecordsHarnessExitCode(childArgs, os.Getenv), readHarnessTail(), isShutdownRequested())
		if crashed {
			log.Error("Harness exited immediately: %s", outcome.message)
			reportInitFailureWithExitCode(agentHome, errors.New(outcome.message), &outcome.exitCode)
			return outcome.exitCode
		}
		// An immediate exit 0 is as clean as one after the wait loop, so a
		// token file this init staged is removed on both paths alike.
		code := initExitCode(outcome, result.code)
		stagedTokenCleanExit = code == 0
		return code
	case <-time.After(childStartupCheckWindow):
		observeChildStartupPath(false)
		// Process appears to be running, execute post-start hooks
		log.Info("Running post-start hooks...")
		if err := lifecycleManager.RunPostStart(); err != nil {
			log.Error("Post-start hooks failed: %v", err)
			// Continue anyway
		}

		// Report running status to Hub if in hosted mode
		log.Debug("Hub client check: client=%v, configured=%v", hubClient != nil, hubClient != nil && hubClient.IsConfigured())
		log.Debug("Hub env: SCION_HUB_ENDPOINT=%q, SCION_HUB_URL=%q, token_file=%v, SCION_AGENT_ID=%q",
			os.Getenv("SCION_HUB_ENDPOINT"), os.Getenv("SCION_HUB_URL"), hub.ReadTokenFile() != "", os.Getenv("SCION_AGENT_ID"))
		if hubClient != nil && hubClient.IsConfigured() {
			hubCtx, hubCancel := context.WithTimeout(context.Background(), 10*time.Second)
			startedAtStr := time.Now().UTC().Format(time.RFC3339)
			if err := hubClient.UpdateStatus(hubCtx, buildInitStartupStatusUpdate(initStart, startedAtStr)); err != nil {
				log.Error("Failed to report running status to Hub: %v", err)
			} else {
				log.Info("Reported running status to Hub (startedAt=%s)", startedAtStr)
			}
			hubCancel()
		}

		// Start the readiness watcher after the initializing report has
		// returned, so a ready marker that already exists tells the
		// watcher the hook may have reported before it (see
		// watchHarnessReady). It never blocks init.
		readyCfg := readyWatchConfig{
			Nonce:                      readyNonce,
			Mode:                       readyMode,
			Strategy:                   readySpec.Strategy,
			HasInitialTask:             os.Getenv(envInitialTask) == "1",
			SessionStartStallDetection: hubExperimentEnabled(os.Getenv, experimentSessionStartStallDetection),
			Start:                      harnessLaunchedAt,
			Settle:                     readySpec.Settle,
			Deadline:                   readySpec.Timeout,
			MarkerTime:                 harnessReadyMarkerTime,
			LocalActivity:              statusHandler.CurrentActivity,
			ReplaceLocal:               statusHandler.ReplaceActivityIf,
			CapturePaneTail: func(ctx context.Context) string {
				return harnessPaneTail(ctx, captureHarnessPane, targetUID, targetGID)
			},
		}
		if hubClient != nil && hubClient.IsConfigured() {
			readyCfg.Report = func(ctx context.Context, activity state.Activity, message string) error {
				as := state.AgentState{Phase: state.PhaseRunning, Activity: activity}
				return hubClient.UpdateStatus(ctx, hub.StatusUpdate{
					Phase:    state.PhaseRunning,
					Activity: activity,
					Status:   as.DisplayStatus(),
					Message:  message,
				})
			}
			readyCfg.ReportReadinessFailed = func(ctx context.Context, reason, message string) error {
				as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityInitializing}
				return hubClient.UpdateStatus(ctx, hub.StatusUpdate{
					Phase:           state.PhaseRunning,
					Activity:        state.ActivityInitializing,
					Status:          as.DisplayStatus(),
					ReadinessFailed: true,
					ReadinessReason: reason,
					Message:         message,
				})
			}
		}
		// The harness_error watchdogs (init_harness_watchdog.go) start
		// once the harness is ready, in the watcher's goroutine, so the
		// shutdown path below stops them with it.
		// The heartbeat's live-work samples, shared with the API-error
		// watchdog (ptone/scion#7855): live work means the turn is not
		// over, so a swallowed API error is not yet a harness error.
		liveWork := newLiveWorkRecorder()
		watchdogCfg := newHarnessWatchdogConfig(harnessWatchdogDeps{
			LaunchedAt:          harnessLaunchedAt,
			AgentHome:           agentHome,
			StatusHandler:       statusHandler,
			HubClient:           hubClient,
			StatusRelay:         statusRelay,
			Pipeline:            telemetryPipeline,
			TargetUID:           targetUID,
			TargetGID:           targetGID,
			CapturePane:         captureHarnessPane,
			CapturePaneSnapshot: captureHarnessPaneSnapshot,
			TurnEventsPath:      turnEventsFilePath,
			PendingErrorPath:    pendingHarnessErrorFilePath,
			LiveWork:            liveWork.Live,
		})
		var readyWatchCtx context.Context
		readyWatchCtx, readyWatchCancel = context.WithCancel(context.Background())
		readyWatchDone = make(chan struct{})
		go func() {
			defer close(readyWatchDone)
			readiness := watchHarnessReady(readyWatchCtx, readyCfg)
			runHarnessErrorWatchdogs(readyWatchCtx, watchdogCfg, readiness, time.Now())
		}()

		if hubClient != nil && hubClient.IsConfigured() {
			var execLiveWork atomic.Pointer[func() *liveness.LiveWork]
			ptyUser := conduitPTYUser(targetUID, targetGID, rootless, opts.RequirePrivilegeDrop)
			// Start heartbeat loop in background
			var heartbeatCtx context.Context
			heartbeatCtx, heartbeatCancel = context.WithCancel(context.Background())
			sampleLiveWork := livenessProvider(liveness.NewSampler(liveness.Config{
				AgentUID:         livenessAgentUID(targetUID),
				HarnessRootDepth: livenessHarnessRootDepth(os.Getenv),
				CheckAttached:    livenessAttachedChecker(os.Getenv, livenessAgentUID(targetUID), livenessAgentGID(targetGID)),
				CheckExec: func() *liveness.LiveWork {
					if fn := execLiveWork.Load(); fn != nil && *fn != nil {
						return (*fn)()
					}
					return nil
				},
			}), statusHandler.CurrentActivitySince)
			if bgWake := newBGWakeWatcherForInit(bgWakeInitDeps{
				Getenv:         os.Getenv,
				LookPath:       exec.LookPath,
				ChildArgs:      childArgs,
				PTYUser:        ptyUser,
				AgentHome:      agentHome,
				StatusHandler:  statusHandler,
				TurnEventsPath: turnEventsFilePath,
			}); bgWake != nil {
				sampleLiveWork = bgWake.wrap(heartbeatCtx, sampleLiveWork, statusHandler.CurrentActivitySince)
				log.Info("Enabled background-exit wake watcher for blocked agent")
			}
			heartbeatDone = hubClient.StartHeartbeat(heartbeatCtx, &hub.HeartbeatConfig{
				Interval: hub.DefaultHeartbeatInterval,
				Timeout:  hub.DefaultHeartbeatTimeout,
				OnError: func(err error) {
					log.Error("Heartbeat failed: %v", err)
				},
				OnSuccess: func() {
					log.Debug("Heartbeat sent successfully")
				},
				// Live work (ptone/scion#7855, ptone/scion#9282): the Hub keeps
				// an agent with active/uncollected Conduit exec work, an
				// attached terminal, a tool call in flight, or CPU work from
				// being auto-suspended.
				LiveWork: liveWork.record(sampleLiveWork),
			})
			log.Info("Started Hub heartbeat loop (interval: %s)", hub.DefaultHeartbeatInterval)

			// Skip both the port-forward tunnel manager and auto-expose when
			// the caller sets InitRunOptions.DisablePortForwarding — see that
			// field's doc comment for why substrate-serve is the one caller
			// that does.
			if opts.DisablePortForwarding {
				log.Info("port forwarding disabled: skipping port-forward tunnel manager and auto-expose")
			} else {
				execOpts := conduitExecOptions(os.Getenv, ptyUser, harnessShellEnv(config))
				if execOpts != nil {
					execOpts.OnLiveWork = func(fn func() *liveness.LiveWork) { execLiveWork.Store(&fn) }
				}
				deliverLookPath := exec.LookPath
				if opts.RequirePrivilegeDrop {
					deliverLookPath = rootexec.Resolve
				}
				go newPortForwardingWithDeniedPorts(hubClient, opts.DisableConduit, ptyUser, conduitSSH,
					conduitDeliverOptions(os.Getenv, deliverLookPath, childArgs, ptyUser, agentHome),
					execOpts,
					os.Getenv, opts.ExtraDeniedPorts).run(ctx)

				// Auto-expose: detect and register listening ports (skipped in shell
				// execution containers: the Hub refuses port exposure and capped
				// shell tokens lack RegisterPort scope).
				if !shellIsolation {
					if autoExposeCfg := autoexpose.ConfigFromEnv(); autoExposeCfg.Enabled && hubClient != nil {
						if len(opts.ExtraDeniedPorts) > 0 {
							autoExposeCfg.DeniedPorts = mergeDeniedPorts(autoExposeCfg.DeniedPorts, opts.ExtraDeniedPorts)
						}
						reconciler := autoexpose.NewReconciler(hubClient, autoExposeCfg)
						reconciler.SetMessageClient(&hubMessageAdapter{client: hubClient})
						go reconciler.Run(ctx)
						log.Info("Started auto-expose port scanner (interval: %s, mode: %s)", autoExposeCfg.Interval, autoExposeCfg.FilterMode)
					}
				}
			}

			// Read the agent token from the active token store. In non-isolated
			// mode (canonical ~/.scion/scion-token), init runs as root and
			// chowns the file to the scion user via a symlink-safe fd chain.
			// In shell isolated mode the token lives in /run/sciontool/auth/scion-token
			// (0600 root:root) or memory only, so ChownTokenFile is skipped and
			// refresh persists with ChownUID=0, ChownGID=0.
			token := hub.ReadTokenFile()
			chownTokenFileForStartup(shellIsolation, token, targetUID, targetGID)

			tokenChownUID, tokenChownGID := targetUID, targetGID
			if shellIsolation {
				tokenChownUID, tokenChownGID = 0, 0
			}

			// Start token refresh loop if token has an expiry
			if tokenExpiry, err := hub.ParseTokenExpiry(token); err != nil {
				log.Debug("Could not parse token expiry, skipping token refresh: %v", err)
			} else {
				// Schedule refresh 2 hours before expiry
				refreshAt := tokenExpiry.Add(-2 * time.Hour)
				if refreshAt.Before(time.Now()) {
					// Token is already within the refresh window or expired —
					// refresh immediately in both cases. On resume the persisted
					// token may have expired while the agent was stopped; always
					// starting the refresh loop lets StartTokenRefresh retry with
					// backoff and fire OnAuthLost if recovery fails, instead of
					// silently giving up.
					refreshAt = time.Now()
					if time.Now().Before(tokenExpiry) {
						log.Info("Token within refresh window, refreshing immediately (expires: %s)", tokenExpiry.Format(time.RFC3339))
					} else {
						log.Error("AUTH_EXPIRED: Agent token has expired at %s - attempting refresh", tokenExpiry.Format(time.RFC3339))
					}
				} else {
					log.Info("Token refresh scheduled at %s (token expires: %s)",
						refreshAt.Format(time.RFC3339), tokenExpiry.Format(time.RFC3339))
				}

				var tokenRefreshCtx context.Context
				tokenRefreshCtx, tokenRefreshCancel = context.WithCancel(context.Background())
				tokenRefreshDone = hubClient.StartTokenRefresh(tokenRefreshCtx, &hub.TokenRefreshConfig{
					RefreshAt: refreshAt,
					ChownUID:  tokenChownUID,
					ChownGID:  tokenChownGID,
					OnRefreshed: func(newExpiry time.Time) {
						log.Info("Token refreshed successfully, new expiry: %s", newExpiry.Format(time.RFC3339))
					},
					OnError: func(err error) {
						log.Error("Token refresh failed: %v", err)
					},
					OnAuthLost: func() {
						log.Error("AUTH_LOST: Agent token has expired and could not be refreshed - hub communication is no longer possible")
						log.Error("AUTH_LOST: Agent limits (max-duration, max-turns, max-model-calls) are enforced locally and remain active")
					},
				})
			}

			// Serve the delegation socket, through which processes in the
			// agent make hub requests with a delegation grant. Skipped in shell
			// execution containers so the workload has no hub-identity surface.
			if !shellIsolation {
				delegationHelper = startDelegationHelper(hubClient, targetUID, targetGID)
			}
		} else {
			log.Debug("Hub client not configured - skipping status report")
		}

		// Warn if user-provided GITHUB_TOKEN overlaps with GitHub App
		if util.ParseBoolEnv(hub.EnvUserGitHubToken, false) {
			log.Info("User-provided GITHUB_TOKEN detected alongside GitHub App installation")
			log.Info("The user's GITHUB_TOKEN will be used for gh CLI; GitHub App tokens will be used for git credential helper")
		}

		// Start GitHub App token refresh loop if enabled
		if hub.IsGitHubAppEnabled() && hubClient != nil && hubClient.IsConfigured() {
			tokenPath := hub.GitHubTokenPath()

			// Write the initial token to the token file so consumers can read it.
			// Init runs as root, so chown the file to the scion user so the
			// credential helper (which runs as the scion user) can read it.
			initialToken := initEnvPolicy.ResolveGitToken(os.Getenv)
			if initialToken != "" {
				// Ownership is applied by WriteGitHubTokenFile itself
				// (fchown on the open fd, before the rename onto the final
				// path), not by a separate path-based os.Chown afterwards.
				if err := hub.WriteGitHubTokenFile(tokenPath, initialToken, targetUID, targetGID); err != nil {
					log.Error("Failed to write initial GitHub token file: %v", err)
				} else {
					log.Info("Wrote initial GitHub token to %s", tokenPath)
				}
			}

			// Parse initial token expiry to schedule first refresh
			expiryStr := os.Getenv(hub.EnvGitHubTokenExpiry)
			if expiryStr != "" {
				ghTokenExpiry, err := time.Parse("2006-01-02T15:04:05Z", expiryStr)
				if err != nil {
					ghTokenExpiry, err = time.Parse(time.RFC3339, expiryStr)
				}
				if err != nil {
					log.Error("Failed to parse GitHub token expiry %q: %v", expiryStr, err)
				} else {
					// Write the initial expiry so the credential helper can
					// detect stale tokens even before the first refresh
					// cycle. Ownership is applied on the fd, as above.
					if err := hub.WriteGitHubTokenExpiry(tokenPath, ghTokenExpiry, targetUID, targetGID); err != nil {
						log.Error("Failed to write initial GitHub token expiry file: %v", err)
					}
					// Schedule first refresh 10 minutes before expiry (tokens last 1 hour)
					ghRefreshAt := ghTokenExpiry.Add(-10 * time.Minute)
					if ghRefreshAt.Before(time.Now()) {
						if time.Now().Before(ghTokenExpiry) {
							ghRefreshAt = time.Now()
							log.Info("GitHub token within refresh window, refreshing immediately (expires: %s)", ghTokenExpiry.Format(time.RFC3339))
						} else {
							log.Error("GitHub token already expired at %s", ghTokenExpiry.Format(time.RFC3339))
							ghRefreshAt = time.Time{}
						}
					} else {
						log.Info("GitHub token refresh scheduled at %s (expires: %s)",
							ghRefreshAt.Format(time.RFC3339), ghTokenExpiry.Format(time.RFC3339))
					}

					if !ghRefreshAt.IsZero() {
						var ghTokenRefreshCtx context.Context
						ghTokenRefreshCtx, ghTokenRefreshCancel = context.WithCancel(context.Background())
						ghTokenRefreshDone = hubClient.StartGitHubTokenRefresh(ghTokenRefreshCtx, &hub.GitHubTokenRefreshConfig{
							RefreshAt: ghRefreshAt,
							TokenPath: tokenPath,
							ChownUID:  targetUID,
							ChownGID:  targetGID,
							OnRefreshed: func(newToken string, newExpiry time.Time) {
								log.Info("GitHub token refreshed, new expiry: %s", newExpiry.Format(time.RFC3339))
								if !shellIsolation {
									writeEnvFile(agentHome, targetUID, targetGID)
								}
							},
							OnError: func(err error) {
								log.Error("GitHub token refresh failed: %v", err)
							},
						})
					}
				}
			} else {
				log.Debug("No GitHub token expiry set, skipping GitHub token refresh loop")
			}
		}
	}

	// Set up SIGUSR1 handler for limits-exceeded signaling from hook processes.
	// When a hook handler detects a limit is exceeded, it sends SIGUSR1 to PID 1.
	usr1Chan := make(chan os.Signal, 1)
	signal.Notify(usr1Chan, syscall.SIGUSR1)
	defer signal.Stop(usr1Chan)

	// Set up SIGUSR2 handler for auth reset. When the broker writes a fresh
	// token to ~/.scion/scion-token and sends SIGUSR2, init re-reads the
	// token, updates the hub client, and restarts the token refresh loop.
	usr2Chan := make(chan os.Signal, 1)
	signal.Notify(usr2Chan, syscall.SIGUSR2)
	defer signal.Stop(usr2Chan)

	// Set up duration timer if max_duration is configured
	var durationTimer <-chan time.Time
	if hasMaxDur {
		t := time.NewTimer(maxDur)
		defer t.Stop()
		durationTimer = t.C
		log.Info("Duration limit set: %s", maxDur)
	}

	// Initialize agent-limits.json for turn and model call tracking
	maxTurns := handlers.ParseEnvInt("SCION_MAX_TURNS")
	maxModelCalls := handlers.ParseEnvInt("SCION_MAX_MODEL_CALLS")
	if maxTurns > 0 || maxModelCalls > 0 {
		limitsPath := filepath.Join(agentHome, "agent-limits.json")
		// InitLimitsFile chowns the file itself (fchown on the temp file's
		// fd, before the rename) when targetUID > 0, so hook processes
		// running as the dropped-privilege scion user can read/write it.
		if err := handlers.InitLimitsFile(limitsPath, maxTurns, maxModelCalls, targetUID, targetGID); err != nil {
			log.Error("Failed to initialize agent-limits.json: %v", err)
		} else {
			log.Info("Limits initialized: max_turns=%d, max_model_calls=%d", maxTurns, maxModelCalls)
		}
		// Remove stale trigger file from a previous run
		_ = os.Remove(limitsTriggerPath)
	}

	// Watch for limits-exceeded trigger file (works across UID boundaries).
	// This supplements SIGUSR1 which may fail when hooks run as non-root.
	triggerChan := make(chan struct{}, 1)
	triggerCtx, triggerCancel := context.WithCancel(context.Background())
	defer triggerCancel()
	if maxTurns > 0 || maxModelCalls > 0 {
		go watchLimitsTriggerFile(triggerCtx, triggerChan)
	}

	// Reset path shared by SIGUSR2 and the credential file watcher. Both
	// run it on this goroutine (the wait loop below), one at a time.
	authReset := &authResetter{
		hubClient:          hubClient,
		metadataServer:     metadataServer,
		tokenRefreshCancel: &tokenRefreshCancel,
		tokenRefreshDone:   &tokenRefreshDone,
		statusHandler:      statusHandler,
		targetUID:          targetUID,
		targetGID:          targetGID,
		isolated:           shellIsolation,
		pendingCandidate:   lateHandoffPending,
		now:                time.Now,
	}

	// Watch the credential file, so a credential written there is adopted
	// even when the reset signal does not arrive (for example, the writer
	// may not be allowed to signal PID 1).
	credFileChan := make(chan struct{}, 1)
	credWatchCtx, credWatchCancel := context.WithCancel(context.Background())
	defer credWatchCancel()
	if hubClient != nil && hubClient.IsConfigured() {
		authReset.watcher = startCredentialFileWatch(credWatchCtx, hubClient, hub.TokenWatchConfig{Notify: credFileChan})
		if shellIsolation && authReset.watcher != nil {
			// A reset-auth handoff written between the pre-sup.Run reconcile
			// and watcher startup must be reported on the first interval rather
			// than recorded as already seen and left on disk.
			authReset.watcher.RecheckAgent()
			authReset.watcher.RecheckTransport()
		}
		if lateHandoffPending != "" && authReset.watcher != nil {
			authReset.watcher.RetryPendingAfter(hub.TokenFingerprint(lateHandoffPending), 0)
		}
	}

	// Wait for child to exit, duration limit, SIGUSR1, SIGUSR2, credential
	// file change, or trigger file. The loop allows SIGUSR2 and credential
	// file changes (auth reset) to be handled without terminating.
	var result struct {
		code int
		err  error
	}
	limitsExceeded := false

waitLoop:
	for {
		select {
		case r := <-exitChan:
			result = r
			break waitLoop
		case <-durationTimer:
			limitsExceeded = true
			handleLimitsExceeded(sup, statusHandler, "duration", fmt.Sprintf("max_duration of %s exceeded", maxDurStr))
			result = <-exitChan
			break waitLoop
		case <-usr1Chan:
			// SIGUSR1 received from hook handler - limits already set in agent-info.json
			limitsExceeded = true
			log.TaggedInfo("LIMITS_EXCEEDED", "Received SIGUSR1: limit exceeded, initiating shutdown")
			if err := sup.Signal(syscall.SIGTERM); err != nil {
				log.Error("Failed to send SIGTERM to child: %v", err)
			}
			runReportHookLimitsExceeded(handlers.NewHubHandler(), limitsTriggerPath)
			result = <-exitChan
			break waitLoop
		case <-usr2Chan:
			// SIGUSR2: auth reset — re-read token file and restart refresh loop.
			authReset.reset(authResetSignal)
			// Continue waiting — this is non-terminal.
		case <-credFileChan:
			// The credential file changed: adopt a valid new credential
			// through the same reset path. Non-terminal.
			authReset.reset(authResetFileChange)
		case <-triggerChan:
			// Trigger file detected from hook handler - limits already set in agent-info.json
			limitsExceeded = true
			log.TaggedInfo("LIMITS_EXCEEDED", "Trigger file detected: limit exceeded, initiating shutdown")
			if err := sup.Signal(syscall.SIGTERM); err != nil {
				log.Error("Failed to send SIGTERM to child: %v", err)
			}
			runReportHookLimitsExceeded(handlers.NewHubHandler(), limitsTriggerPath)
			result = <-exitChan
			break waitLoop
		}
	}

	// Stop the readiness watcher and the harness_error watchdogs first so
	// they cannot report working or harness_error after the harness has
	// exited.
	if readyWatchCancel != nil {
		readyWatchCancel()
		<-readyWatchDone
		log.Debug("Harness readiness watcher stopped")
	}

	// Stop token refresh loops and heartbeat before reporting shutdown status to prevent races
	if ghTokenRefreshCancel != nil {
		ghTokenRefreshCancel()
		<-ghTokenRefreshDone
		log.Debug("GitHub token refresh loop stopped")
	}
	if tokenRefreshCancel != nil {
		tokenRefreshCancel()
		<-tokenRefreshDone
		log.Debug("Token refresh loop stopped")
	}
	if delegationHelper != nil {
		if err := delegationHelper.Close(); err != nil {
			log.Debug("Delegation helper stop: %v", err)
		}
		log.Debug("Delegation helper stopped")
	}
	if heartbeatCancel != nil {
		heartbeatCancel()
		<-heartbeatDone
		log.Debug("Heartbeat loop stopped")
	}

	// The supervised child has exited. On a natural exit the harness has
	// too. On a stop it may not have: the child is the tmux client, which
	// alone receives the SIGTERM, and the harness keeps running under the
	// tmux server (its own session) until this process exits, so its hooks
	// may still fire. Determine the final exit code and whether this was a
	// crash; the session-metrics backstop below needs it, and it is a local
	// read only. Also recognize ExitCodeLimitsExceeded from the child process itself
	// (e.g., the harness detected limits before the supervisor signal).
	if !limitsExceeded && result.code == handlers.ExitCodeLimitsExceeded {
		limitsExceeded = true
	}

	// The harness runs as a tmux grandchild, so the supervised child's exit
	// code (result.code) reflects sh/tmux, not the harness itself. The tmux
	// agent-window wrapper records the harness's real exit code to a fixed
	// file; prefer it when present. If absent (e.g. the container was SIGKILLed
	// or OOM-killed before the harness could write), fall back to result.code.
	harnessCode := readHarnessExitCode()
	if harnessCode != nil {
		log.Info("Recovered harness exit code %d from %s", *harnessCode, harnessExitCodePath)
	}

	outcome := classifyExit(result.code, result.err, harnessCode, limitsExceeded, isShutdownRequested(), readHarnessTail())
	finalCode := outcome.exitCode
	snapshotQuiesce := opts.ShutdownCtx != nil && opts.ShutdownCtx.Err() != nil
	// Clean for the staged token file also requires that the child exited 0
	// or that a stop/snapshot-quiesce was requested (RunInit then exits 0,
	// see initExitCode): when the harness exit-code file says 0 but the child
	// exits non-zero, the container exits non-zero and is restarted with the
	// same payload, so the file is kept.
	stagedTokenCleanExit = snapshotQuiesce || (finalCode == 0 && !outcome.isCrash && !outcome.limitsExceeded && result.err == nil &&
		(result.code == 0 || outcome.signaled))
	limitsExceeded = outcome.limitsExceeded

	// Report a session whose session-end hook has not run (the agent is
	// being stopped, or the harness has no session-end hook). The session
	// is tombstoned, so hook events that still arrive from a running
	// harness, a late session-end included, are ignored rather than
	// reported again; the report may miss those last events. Once the wait
	// loop has ended, this is the first Hub call: it runs before the slower
	// steps below, so it fits inside the runtime's stop grace period. (On
	// the hook-triggered limit paths, trigger file and SIGUSR1, the wait
	// loop has already made the limits_exceeded report; init started that
	// shutdown itself, so no stop grace period was running.) It is bounded
	// (2s lock wait plus shutdownSessionReportTimeout) and deliberately
	// runs ahead of the stopping and final status reports.
	stopHeldReportSender()
	runFlushSQLiteUsageBeforeBackstop(telemetryPipeline)
	if !snapshotQuiesce {
		runReportOpenSessionAtShutdown(agentHome, outcome, hub.NewClient)
	}

	// Run the bounded Final=true trajectory flush after the supervised wait
	// loop and open-session report (before stopping/final status reports) so
	// SIGTERM delivery is not delayed and the flush stays inside the stop
	// budget. On the stop path, a harness running under tmux may still be
	// winding down and any SessionEnd arriving after PreStop closes the wake
	// listener is caught by the next resume_catchup. The deferred PreStop
	// remains as an idempotent fallback for early-exit paths.
	if trajectoryRunner != nil {
		trajectoryRunner.PreStop(context.Background())
	}

	// Clean up the GitHub token file on exit
	if hub.IsGitHubAppEnabled() {
		tokenPath := hub.GitHubTokenPath()
		if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
			log.Error("Failed to clean up GitHub token file: %v", err)
		} else {
			log.Debug("Cleaned up GitHub token file: %s", tokenPath)
		}
	}

	// Flush and stop the status relay before reporting stopping/stopped to
	// the Hub so any pending active-work transition is delivered in order
	// and no debounced update can fire after shutdown begins.
	if statusRelay != nil {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), statusrelay.DefaultFlushTimeout)
		if err := statusRelay.Stop(flushCtx); err != nil {
			log.Debug("Status relay shutdown flush error: %v", err)
		}
		flushCancel()
	}

	// Report shutting down to Hub if in hosted mode, unless this exit is a
	// snapshot-preparation quiesce driven by ShutdownCtx (where the Hub/broker
	// owns the transition to suspended).
	if !snapshotQuiesce {
		runReportStoppingToHub()
	}

	// Stop metadata server
	if metadataServer != nil {
		runMetadataServerStop(metadataServer)
		log.Info("GCP metadata server stopped")
	}

	// Stop sidecar services before session-end hooks
	if svcManager != nil {
		log.Info("Stopping sidecar services...")
		svcShutdownCtx, svcShutdownCancel := context.WithTimeout(context.Background(), gracePeriod)
		if err := runServicesShutdown(svcShutdownCtx, svcManager); err != nil {
			log.Error("Failed to stop services: %v", err)
		}
		svcShutdownCancel()
	}

	// Run session-end hooks (graceful shutdown), skipped during
	// snapshot-preparation quiesce so workload hooks cannot mutate state or
	// spawn detached processes immediately before scrubbing.
	if !snapshotQuiesce {
		log.Info("Running session-end hooks...")
		if err := lifecycleManager.RunSessionEnd(); err != nil {
			log.Error("Session-end hooks failed: %v", err)
		}
	}

	// Update local agent-info.json BEFORE the Hub report so the broker
	// heartbeat can relay crash/limits state even if the Hub call is slow
	// or fails entirely. Skipped during snapshot-preparation quiesce so a
	// quiesce-killed harness exit code is never recorded as a crash.
	if !snapshotQuiesce {
		if outcome.isCrash {
			// HYBRID mapping: an unexpected non-zero exit becomes PhaseError with
			// the activity cleared (crash detail lives in the message + exitCode).
			// `crashed` activity is only valid on PhaseStopped per state validation.
			_ = statusHandler.UpdatePhaseAndMessage(state.PhaseError, "", outcome.message)
		} else if limitsExceeded {
			_ = statusHandler.UpdatePhaseAndMessage(state.PhaseStopped, state.ActivityLimitsExceeded, "limits exceeded")
		}
	}

	// Report final status to Hub, distinguishing clean stop from crash.
	// Skip during snapshot-preparation quiesce so we do not race with the
	// Hub/broker transitioning the agent to suspended.
	if !snapshotQuiesce {
		if hubClient := hub.NewClient(); hubClient != nil && hubClient.IsConfigured() {
			hubCtx, hubCancel := context.WithTimeout(context.Background(), 5*time.Second)
			hubErr := hubClient.UpdateStatus(hubCtx, finalStatusUpdate(outcome))
			if hubErr != nil {
				log.Error("Failed to report final status to Hub: %v", hubErr)
			} else {
				log.Info("Reported final status to Hub (exitCode=%d, crash=%v)", finalCode, outcome.isCrash)
			}
			hubCancel()
		}
	}

	// Intentional snapshot-preparation quiesce always exits cleanly (code 0)
	// even if terminating tmux caused the harness to write a non-zero exit
	// code before ShutdownCtx unwound RunInit.
	if snapshotQuiesce {
		log.Info("Snapshot-preparation quiesce complete")
		return 0
	}

	if limitsExceeded {
		log.Info("Exiting with code %d (limits exceeded)", handlers.ExitCodeLimitsExceeded)
		return handlers.ExitCodeLimitsExceeded
	}

	if outcome.isCrash {
		// Propagate the authoritative crash code (which may have come from the
		// harness exit-code file rather than the supervised child) so the
		// container's exit status reflects the real failure.
		log.Error("Agent crashed with exit code %d", finalCode)
		return finalCode
	}

	if result.err != nil {
		log.Error("Supervisor error: %v", result.err)
		reportInitFailure(agentHome, fmt.Errorf("supervisor error: %w", result.err))
		return 1
	}

	log.Info("Child exited with code %d", result.code)
	return initExitCode(outcome, result.code)
}

// initExitCode is the process exit code RunInit returns once classifyExit has
// ruled out a crash, limits and a supervisor error. A requested stop exits 0:
// a child killed by the stop signal reports -1, which os.Exit would turn into
// 255 and leave the container at Exited (255) after a clean stop. Otherwise
// the child's own code is kept, so a child that exits non-zero while the
// harness exit-code file says 0 still exits non-zero (and keeps its staged
// token file, see stagedTokenCleanExit).
func initExitCode(outcome exitOutcome, childCode int) int {
	if outcome.signaled {
		return 0
	}
	return childCode
}

// loadHarnessEnvOverlay loads the env overlay produced by the pre-start
// provisioner, validates and strips the native telemetry policy marker, and
// hands the overlay's usage-source selection to the already-running telemetry
// pipeline. It returns the overlay for the harness child and the policy.
//
// from_file references are resolved to in-memory values so secrets are not
// written back to logs or persistent JSON. A non-nil error is fatal and is
// secret-free, so RunInit passes it to reportInitFailure: either the overlay
// is malformed or references missing files for a required container-script
// harness (the child would otherwise launch without its credentials), or the
// policy marker is invalid. A load failure for a non-required harness is
// logged and the child launches without an overlay.
func loadHarnessEnvOverlay(ctx context.Context, harnessReq hooks.HarnessManifestRequirement, agentHome string, pipeline *telemetry.Pipeline) (map[string]string, string, error) {
	if harnessReq.EnvOverlayPath == "" {
		return nil, "", nil
	}
	overlayPath, allowedRoots, err := harnessReq.ResolveEnvOverlay(agentHome)
	var overlay map[string]string
	if err == nil {
		overlay, err = hooks.LoadEnvOverlay(overlayPath, allowedRoots)
	}
	if err != nil {
		log.Error("Failed to load harness env overlay %s: %v", overlayPath, err)
		if harnessReq.Required {
			return nil, "", fmt.Errorf("invalid harness env overlay: %w", err)
		}
		return nil, "", nil
	}
	if len(overlay) == 0 {
		return nil, "", nil
	}
	var nativeTelemetryPolicy string
	if policy, ok := overlay[hooks.NativeTelemetryPolicyKey]; ok {
		if !hooks.ValidNativeTelemetryPolicy(policy) {
			log.Error("Invalid native telemetry policy marker")
			return nil, "", errors.New("invalid native telemetry policy marker in harness env overlay")
		}
		nativeTelemetryPolicy = policy
		delete(overlay, hooks.NativeTelemetryPolicyKey)
	}
	if pipeline != nil {
		pipeline.SetNativeMeteringOnly(nativeTelemetryPolicy == hooks.NativeTelemetryPolicyMetering)
	}
	log.Info("Loaded %d env overlay entries from %s", len(overlay), overlayPath)
	activateOverlayUsageSource(ctx, pipeline, overlay, nativeTelemetryPolicy)
	return overlay, nativeTelemetryPolicy, nil
}

// activateOverlayUsageSource hands the provisioner's usage-source selection
// to the already-running telemetry pipeline (ptone/scion#3391). The pipeline
// starts before the pre-start provisioner runs, so Start cannot see a
// SCION_USAGE_SOURCE that only the generated env overlay declares. Only the
// single SCION_USAGE_SOURCE value is passed, never the rest of the overlay,
// and Pipeline.ActivateUsageSource accepts only "native" and "sqlite_native"
// while keeping runtime environment precedence. A disabled native telemetry
// policy never activates "native" usage. When the overlay selects a
// pipeline-side usage source but it is not activated, the reason is logged so
// operators can tell why usage is absent.
func activateOverlayUsageSource(ctx context.Context, pipeline *telemetry.Pipeline, overlay map[string]string, nativeTelemetryPolicy string) {
	source, ok := overlay["SCION_USAGE_SOURCE"]
	if !ok || (source != telemetry.UsageSourceNative && source != telemetrycontract.UsageSourceSQLiteNative) {
		return
	}
	if source == telemetry.UsageSourceNative && nativeTelemetryPolicy == "disabled" {
		log.Info("Native usage derivation not activated: native telemetry policy is disabled")
		return
	}
	if pipeline == nil {
		log.Info("Usage source %q not activated: telemetry is not running", source)
		return
	}
	outcome, err := pipeline.ActivateUsageSource(ctx, source)
	if err != nil {
		log.Error("Failed to activate usage source %q from harness env overlay: %v", source, err)
		return
	}
	if outcome == telemetry.UsageActivated {
		log.Info("Activated %s usage collection from harness env overlay", source)
		return
	}
	log.Info("Usage source %q not activated: %s", source, outcome)
}

func registerLifecycleTelemetryHandler(manager *hooks.LifecycleManager, providers *telemetry.Providers, redactor *telemetry.Redactor) *handlers.TelemetryHandler {
	var tp trace.TracerProvider
	var lp otellog.LoggerProvider
	var mp metric.MeterProvider
	if providers != nil {
		tp = providers.TracerProvider
		lp = providers.LoggerProvider
		mp = providers.MeterProvider
	}
	handler := handlers.NewLifecycleTelemetryHandler(tp, lp, redactor, mp)
	for _, eventName := range []string{hooks.EventPreStart, hooks.EventPostStart, hooks.EventPreStop, hooks.EventSessionEnd} {
		manager.RegisterHandler(eventName, handler.Handle)
	}
	return handler
}

// reportStoppingToHub reports the stopping phase to the Hub, if one is
// configured, with a 5s bound.
func reportStoppingToHub() {
	if hubClient := hub.NewClient(); hubClient != nil && hubClient.IsConfigured() {
		hubCtx, hubCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := hubClient.ReportState(hubCtx, state.PhaseStopping, "", "Agent shutting down"); err != nil {
			log.Error("Failed to report shutdown status to Hub: %v", err)
		}
		hubCancel()
	}
}

// RunInit's shutdown sequence calls the stopping report and the sidecar
// shutdown through these seams so a test can pin the order of the shutdown
// steps; production never reassigns them.
var (
	runReportStoppingToHub = reportStoppingToHub
	runServicesShutdown    = func(ctx context.Context, m *services.Manager) error { return m.Shutdown(ctx) }
)

// livenessProvider returns the heartbeat's live-work callback: it samples
// with the activity agent-info.json records and when that activity began,
// which the tool-call tier needs. The sampler only reads agent-info.json.
func livenessProvider(s *liveness.Sampler, activity func() (state.Activity, time.Time)) func() *liveness.LiveWork {
	return func() *liveness.LiveWork {
		act, since := activity()
		return s.Sample(time.Now(), act, since)
	}
}

// livenessAgentUID is the UID the agent's processes run as, for the
// liveness sampler: targetUID when init drops privileges to it, otherwise
// init's own UID, which the harness then inherits (rootless or no host
// user; see setupHostUser).
func livenessAgentUID(targetUID int) int {
	if targetUID > 0 {
		return targetUID
	}
	return os.Getuid()
}

// livenessAgentGID is the GID the agent's processes run as, paired with
// livenessAgentUID for running tmux list-clients under the agent credential.
func livenessAgentGID(targetGID int) int {
	if targetGID > 0 {
		return targetGID
	}
	return os.Getgid()
}

// livenessAttachedChecker returns the attached-terminal liveness checker for
// idle-strategy execution containers only, or nil for every other harness
// (ptone/scion#8812 §3.3). Keyed on the broker-written SCION_HARNESS_READY
// signal (ReadyStrategyIdle) rather than SCION_HARNESS so start env cannot
// switch it off.
func livenessAttachedChecker(getenv func(string) string, uid, gid int) func() bool {
	if !state.ReadySpecIsIdle(getenv) && !state.IsShellHarnessEnv(getenv) {
		return nil
	}
	return liveness.TmuxAttachedChecker("scion", uid, gid)
}

// livenessHarnessRootDepth reads the liveness harness root depth from
// state.LivenessHarnessRootDepthEnv, falling back to
// state.LivenessHarnessRootDepthHintEnv when unset: unset means 1, and an
// unparsable value is logged and treated as 1 (the sampler also clamps the
// range).
func livenessHarnessRootDepth(getenv func(string) string) int {
	envName := state.LivenessHarnessRootDepthEnv
	raw := getenv(envName)
	if raw == "" {
		envName = state.LivenessHarnessRootDepthHintEnv
		raw = getenv(envName)
	}
	if raw == "" {
		return 1
	}
	depth, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		log.Warn("Liveness: ignoring %s=%q (not an integer); using 1", envName, raw)
		return 1
	}
	return depth
}

// harnessExitCodePath is the harness exit-code file readHarnessExitCode
// reads. It is a variable only so a RunInit test can point it at a temp
// file instead of the host's fixed path; production never changes it.
var harnessExitCodePath = state.HarnessExitCodeFile

// harnessExitCodeMaxBytes bounds the read in readHarnessExitCode: the file
// only ever holds a small decimal exit code, so any read this long has
// already found something other than what the harness wrapper writes.
const harnessExitCodeMaxBytes = 32

// readHarnessExitCode reads and parses the harness exit-code file written by
// the tmux agent-window wrapper. Returns nil if the file is missing or
// unparseable (e.g. the container was SIGKILLed/OOM-killed before the
// harness could write), and also — without blocking and without reading —
// if any component of the path is a symlink or the leaf isn't a regular
// file: this process runs as root, and the workload owns the directory
// this path lives in, so a FIFO planted here must not be able to make
// root's shutdown path hang forever, and a symlink at the leaf or at an
// intermediate directory component must not be able to make it parse an
// unrelated file's contents as an exit code. O_NONBLOCK is what keeps a
// FIFO's open() itself from blocking on a reader when there is no writer.
func readHarnessExitCode() *int {
	dirFd, leaf, err := dirfd.OpenParentNoFollow(harnessExitCodePath)
	if err != nil {
		return nil
	}
	defer func() { _ = syscall.Close(dirFd) }()

	f, err := dirfd.OpenAt(dirFd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}

	data, err := io.ReadAll(io.LimitReader(f, harnessExitCodeMaxBytes))
	if err != nil {
		return nil
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return nil
	}
	return &code
}

// harnessTailPath is the pane-tail file the tmux agent-window wrapper writes
// before the exit-code file (state.HarnessTailFile). Like
// harnessExitCodePath it is a variable only so tests can use a temp file.
var harnessTailPath = state.HarnessTailFile

// harnessTailMaxBytes bounds the read in readHarnessTail. The wrapper
// captures 40 joined pane lines; a larger file is not read at all.
const harnessTailMaxBytes = 1 << 20

// harnessTailLines is how many of the last non-empty pane lines a crash
// reason carries.
const harnessTailLines = 5

// readHarnessTail returns the last harnessTailLines non-empty lines of the
// pane-tail file, joined with " | ", or "" if the file is missing, too
// large or not a single-link regular file. The read refuses symlinks at
// every path component and never blocks on a FIFO, for the same reasons
// as readHarnessExitCode. The text is raw harness output: callers redact
// it (handlers.FormatHarnessTailReason) before it leaves the process.
//
// For execution containers (broker-written ReadyStrategyIdle or
// HarnessDeliveryDisabled), pane output is never read or published so
// credentials displayed in the interactive shell cannot leave the container
// via crash/status reasons (ptone/scion#8812 §3.4 I1).
func readHarnessTail() string {
	if state.ReadySpecIsIdle(os.Getenv) || state.HarnessDeliveryDisabled(os.Getenv) || state.IsShellHarnessEnv(os.Getenv) {
		return ""
	}
	data, err := dirfd.ReadFileNoFollow(harnessTailPath, harnessTailMaxBytes)
	if err != nil {
		return ""
	}
	return lastNonEmptyLines(string(data), harnessTailLines)
}

// removeStaleHarnessExitFiles removes the exit-code and pane-tail files a
// previous harness run in this container left behind (a restarted
// container keeps /tmp), so a reader after this run never takes the old
// run's code or output for its own, and a missing exit-code file reliably
// means this run's harness never recorded one. os.Remove does not follow a
// symlink at the leaf.
func removeStaleHarnessExitFiles() {
	for _, p := range []string{harnessExitCodePath, harnessTailPath} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warn("Could not remove stale harness file %s: %v", p, err)
		}
	}
}

// errHarnessNotStarted is the supervisor error classifyExit receives when the
// child exited within childStartupCheckWindow without the harness recording
// an exit code: the tmux agent window never ran the harness wrapper (tmux
// failed, or the session ended before the harness started).
var errHarnessNotStarted = errors.New("the harness did not start: no harness exit code was recorded")

// maxStartCmdFileSize bounds the size of the agent-private start command file
// read by sciontool init.
const maxStartCmdFileSize = 4 * 1024 * 1024

// resolveStartCmdFileArgs expands the start-command file handoff shape
// `["sh", <path>]` (where <path> matches SCION_START_CMD) by reading the
// agent-private start command file without following symlinks and returning
// `["sh", "-c", <content>]`. That keeps the command text out of SCION_START_CMD
// while letting downstream init checks (isClaude, childRunsScionTmux,
// childRecordsHarnessExitCode, resource/trajectory banners) inspect the
// resolved tmux command directly.
func resolveStartCmdFileArgs(childArgs []string, getenv func(string) string) ([]string, error) {
	if getenv == nil || len(childArgs) != 2 || childArgs[0] != "sh" {
		return childArgs, nil
	}
	startCmdPath := getenv(state.StartCmdEnvVar)
	if startCmdPath == "" || childArgs[1] != startCmdPath {
		return childArgs, nil
	}
	data, err := dirfd.ReadFileNoFollow(startCmdPath, maxStartCmdFileSize)
	if err != nil {
		return nil, fmt.Errorf("read %s (%s): %w", state.StartCmdEnvVar, startCmdPath, err)
	}
	cmd := strings.TrimRight(string(data), "\r\n")
	if cmd == "" {
		return nil, fmt.Errorf("%s file %s is empty", state.StartCmdEnvVar, startCmdPath)
	}
	return []string{"sh", "-c", cmd}, nil
}

// childRecordsHarnessExitCode reports whether the supervised child is the
// tmux agent-window wrapper that writes harnessExitCodePath, so a missing
// file means the harness never ran. The runtimes pass the wrapper in the
// child's arguments, or via the SCION_START_CMD file when a FUSE mount step
// runs first; any other child (a plain command) never writes the file.
func childRecordsHarnessExitCode(childArgs []string, getenv func(string) string) bool {
	for _, a := range childArgs {
		if strings.Contains(a, harnessExitCodePath) {
			return true
		}
	}
	if getenv == nil {
		return false
	}
	startCmd := getenv(state.StartCmdEnvVar)
	if startCmd == "" {
		return false
	}
	if strings.Contains(startCmd, harnessExitCodePath) {
		return true
	}
	if filepath.IsAbs(startCmd) {
		if data, err := dirfd.ReadFileNoFollow(startCmd, maxStartCmdFileSize); err == nil {
			return strings.Contains(string(data), harnessExitCodePath)
		}
	}
	return false
}

// classifyImmediateExit classifies a child that exited within
// childStartupCheckWindow with no supervisor error. It reports a crash when
// the harness recorded a non-zero exit code, when the child exited non-zero
// with no harness code, or when the child is the harness wrapper and no
// harness code was recorded at all; the outcome then carries the harness's
// code rather than tmux's. Otherwise crashed is false and initExitCode
// preserves the child's code or normalizes an intentional signal exit.
func classifyImmediateExit(childCode int, harnessCode *int, wrapped bool, harnessTail string, requestedShutdown bool) (exitOutcome, bool) {
	switch {
	case harnessCode != nil && (*harnessCode != 0 || requestedShutdown):
		outcome := classifyExit(childCode, nil, harnessCode, false, requestedShutdown, harnessTail)
		return outcome, outcome.isCrash
	case harnessCode == nil && (childCode != 0 || wrapped):
		var supErr error
		if wrapped {
			supErr = errHarnessNotStarted
		}
		outcome := classifyExit(childCode, supErr, nil, false, requestedShutdown, "")
		return outcome, outcome.isCrash
	}
	return exitOutcome{}, false
}

// exitOutcome captures the classified result of a supervised agent exit.
type exitOutcome struct {
	exitCode       int
	limitsExceeded bool
	isCrash        bool
	message        string
	// signaled is true when init received SIGTERM/SIGINT before the child
	// exited and the outcome is neither a crash nor a limits stop.
	signaled bool
}

// finalStatusUpdate is the final status report sent to the Hub for a
// classified exit: a crash (phase error), a limits stop, or a plain stop,
// which carries exit reason "signaled" when the stop followed a
// termination signal.
func finalStatusUpdate(outcome exitOutcome) hub.StatusUpdate {
	switch {
	case outcome.isCrash:
		s := state.AgentState{Phase: state.PhaseError}
		return hub.StatusUpdate{
			Phase:    state.PhaseError,
			Activity: "",
			Status:   s.DisplayStatus(),
			Message:  outcome.message,
			ExitCode: &outcome.exitCode,
		}
	case outcome.limitsExceeded:
		s := state.AgentState{Phase: state.PhaseStopped, Activity: state.ActivityLimitsExceeded}
		return hub.StatusUpdate{
			Phase:    state.PhaseStopped,
			Activity: state.ActivityLimitsExceeded,
			Status:   s.DisplayStatus(),
			Message:  "Agent stopped: limits exceeded",
			ExitCode: &outcome.exitCode,
		}
	}
	s := state.AgentState{Phase: state.PhaseStopped}
	u := hub.StatusUpdate{
		Phase:   state.PhaseStopped,
		Status:  s.DisplayStatus(),
		Message: "Agent stopped",
	}
	if outcome.signaled {
		u.ExitReason = string(state.ExitReasonSignaled)
	}
	return u
}

// classifyExit applies the HYBRID exit mapping. It is a pure function so it can
// be unit-tested independently of the supervisor/hub machinery.
//
//   - limitsExceeded                  → stopped + limits_exceeded (handled by caller)
//   - clean exit (code 0, no error)   → stopped
//   - requestedShutdown + signal code → stopped (intentional shutdown)
//   - requestedShutdown + clean exit  → stopped, marked signaled
//   - unexpected non-zero exit/error  → error (crash), restartable
//
// harnessCode, when non-nil, is the authoritative harness exit code recovered
// from the exit-code file and overrides the supervised child's code for the
// crash decision. supervisorErr is the supervisor's own error (a synthetic
// failure not reflected in supervisedCode). requestedShutdown is true when
// init received SIGTERM/SIGINT, indicating the container was intentionally
// stopped — a signal-killed child (exit code -1) is expected, not a crash.
//
// harnessTail is the harness's last output (readHarnessTail); a crash with
// a harness exit code appends it, redacted, as
// "Agent crashed with exit code N: <tail>", with the oldest output cut
// first so the whole reason fits the 300-rune cap. supervisorErr
// errHarnessNotStarted (no harness code recorded) is reported as the
// harness not starting, with the child's code or 1.
func classifyExit(supervisedCode int, supervisorErr error, harnessCode *int, limitsExceeded bool, requestedShutdown bool, harnessTail string) exitOutcome {
	if !limitsExceeded && supervisedCode == handlers.ExitCodeLimitsExceeded {
		limitsExceeded = true
	}

	// Choose the authoritative exit code: prefer the harness file, then the
	// supervised child code.
	finalCode := supervisedCode
	if harnessCode != nil {
		finalCode = *harnessCode
	}

	if limitsExceeded {
		return exitOutcome{exitCode: handlers.ExitCodeLimitsExceeded, limitsExceeded: true}
	}

	// Go reports -1 for a signal-killed child; a shell wrapper can instead
	// return 128 plus the signal number. Both are expected on shutdown.
	if requestedShutdown && (finalCode == -1 || state.IsGracefulStopExitCode(finalCode)) {
		return exitOutcome{exitCode: 0, signaled: true}
	}

	if harnessCode == nil && errors.Is(supervisorErr, errHarnessNotStarted) {
		if finalCode == 0 {
			finalCode = 1
		}
		msg := fmt.Sprintf("Agent failed to start (exit code %d): %v", finalCode, supervisorErr)
		return exitOutcome{exitCode: finalCode, isCrash: true, message: msg}
	}

	// A supervisor error with a zero exit code is itself a failure.
	supervisorFailed := supervisorErr != nil && finalCode == 0
	if supervisorFailed {
		finalCode = 1
	}

	isCrash := finalCode != 0
	if !isCrash {
		return exitOutcome{exitCode: 0, signaled: requestedShutdown}
	}

	var msg string
	if supervisorFailed {
		msg = fmt.Sprintf("Agent crashed (supervisor error: %v)", supervisorErr)
	} else {
		msg = fmt.Sprintf("Agent crashed with exit code %d", finalCode)
		if harnessCode != nil && strings.TrimSpace(harnessTail) != "" {
			msg = handlers.FormatHarnessTailReason(msg, harnessTail)
		}
	}
	return exitOutcome{exitCode: finalCode, isCrash: true, message: msg}
}

// handleLimitsExceeded is called when a limit is exceeded (duration timer or SIGUSR1).
// It updates the agent status, logs the event, reports to the Hub, and sends SIGTERM
// to the child process to initiate graceful shutdown.
func handleLimitsExceeded(sup *supervisor.Supervisor, statusHandler *handlers.StatusHandler, limitType, message string) {
	// 1. Update agent-info.json to LIMITS_EXCEEDED (sticky)
	if statusHandler == nil {
		statusHandler = handlers.NewStatusHandler()
	}
	if err := statusHandler.UpdateActivity(state.ActivityLimitsExceeded, ""); err != nil {
		log.Error("Failed to set limits_exceeded status: %v", err)
	}

	// 2. Log the event
	log.TaggedInfo("LIMITS_EXCEEDED", "Agent stopped: %s", message)

	// 3. Report to Hub if configured
	hubHandler := handlers.NewHubHandler()
	if hubHandler != nil {
		if err := hubHandler.ReportLimitsExceeded(message); err != nil {
			log.Error("Failed to report limits_exceeded to Hub: %v", err)
		}
	}

	// 4. Send SIGTERM to child process
	if err := sup.Signal(syscall.SIGTERM); err != nil {
		log.Error("Failed to send SIGTERM to child: %v", err)
	}
}

// limitsTriggerPath is the trigger file init watches for, removes at startup
// and passes to reportHookLimitsExceeded: handlers.LimitsTriggerFile, the
// path the hook processes write. It and runReportHookLimitsExceeded are
// variables only so a RunInit test can use a temp file (a fixed /tmp path
// could be acted on by a real init on the same host) and record the
// report; production never reassigns them.
var (
	limitsTriggerPath           = handlers.LimitsTriggerFile
	runReportHookLimitsExceeded = reportHookLimitsExceeded
)

// reportHookLimitsExceeded reports to the Hub a limit that a hook process
// detected and signalled (trigger file or SIGUSR1). The hook no longer makes
// this call itself: it runs under the harness's hook timeout, while init is
// long-lived. The message is the one the hook wrote to triggerPath. The
// caller sends SIGTERM to the child first, so a slow Hub does not delay
// shutdown. hubHandler may be nil (Hub not configured).
func reportHookLimitsExceeded(hubHandler *handlers.HubHandler, triggerPath string) {
	if hubHandler == nil {
		return
	}
	message := handlers.ReadLimitsTriggerMessage(triggerPath)
	if err := hubHandler.ReportLimitsExceeded(message); err != nil {
		log.Error("Failed to report limits_exceeded to Hub: %v", err)
	}
}

// authResetSource is what triggered an auth reset.
type authResetSource int

const (
	// authResetSignal is SIGUSR2 from the reset-auth writer.
	authResetSignal authResetSource = iota
	// authResetFileChange is the credential file watcher.
	authResetFileChange
)

func (s authResetSource) String() string {
	if s == authResetFileChange {
		return "credential file change"
	}
	return "reset signal"
}

// authResetter holds the state an auth reset replaces: the shared hub
// client's credential and the token refresh loop.
type authResetter struct {
	hubClient          *hub.Client
	metadataServer     *metadata.Server
	tokenRefreshCancel *context.CancelFunc
	tokenRefreshDone   *<-chan struct{}
	statusHandler      *handlers.StatusHandler
	targetUID          int
	targetGID          int
	// isolated enables shell runtime token isolation: candidates are taken
	// (read + unconditionally unlinked) from the handoff path, adopted tokens
	// are persisted to the runtime store with uid=gid=0, and refused
	// candidates leave the runtime store untouched.
	isolated bool
	// watcher is told about refused credentials; nil when not watching.
	watcher *hub.TokenFileWatcher
	now     func() time.Time
	// checkTimeout bounds each hub check of a credential; zero uses
	// credentialCheckTimeout.
	checkTimeout time.Duration

	// The credential file value whose hub check last could not complete,
	// how many times in a row, and whether that was logged.
	uncheckedFP       hub.Fingerprint
	uncheckedAttempts int
	uncheckedLogged   bool

	// pendingCandidate holds the last taken-but-unadopted handoff token in
	// PID 1 memory when isolated is true (never written back to the handoff
	// path). If the watcher took and unlinked a candidate that could not yet
	// be confirmed by the hub (503/network error or 401 before the transport
	// token landed), a subsequent SIGUSR2 or due retry falls back to it.
	pendingCandidate string
}

func (r *authResetter) tokenChownOwner() (int, int) {
	if r.isolated {
		return 0, 0
	}
	return r.targetUID, r.targetGID
}

const (
	// credentialCheckTimeout bounds a hub check of a credential.
	credentialCheckTimeout = 5 * time.Second
	// credentialRecheckBase and credentialRecheckMax pace re-checks of a
	// credential file value whose hub check could not complete: 5s, 10s,
	// 20s, 40s, then every 60s. Each value is paced on its own; a new
	// value is checked at once.
	credentialRecheckBase = 5 * time.Second
	credentialRecheckMax  = 60 * time.Second
)

// recheckDelay is the wait before re-checking a value whose hub check could
// not complete attempts times in a row.
func recheckDelay(attempts int) time.Duration {
	d := credentialRecheckBase
	for i := 1; i < attempts && d < credentialRecheckMax; i++ {
		d *= 2
	}
	return min(d, credentialRecheckMax)
}

// startCredentialFileWatch starts a watcher on the credential and transport
// token files that notifies cfg.Notify on a change, until ctx ends. It
// records the transport token file's current content as known first, so
// only a later write by another process counts as a transport change, and
// checks the current credential with the hub once in the background, so
// its issue time is known when a newer credential arrives. That check is
// not retried and changes nothing if it does not succeed.
func startCredentialFileWatch(ctx context.Context, hubClient *hub.Client, cfg hub.TokenWatchConfig) *hub.TokenFileWatcher {
	if !hub.IsIsolatedTokenStore() {
		hubClient.NoteTransportTokenFile()
	}
	w := hub.NewTokenFileWatcher(cfg)
	w.Run(ctx)
	current := hubClient.GetToken()
	go func() {
		checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
		defer cancel()
		_ = hubClient.CheckCurrentCredentialAccepted(checkCtx, current)
	}()
	log.Info("Watching the credential file for changes (every %s)", hub.DefaultTokenWatchInterval)
	return w
}

// reset re-reads the credential file and, if it holds a credential this
// agent can adopt, puts it in the shared hub client and restarts the token
// refresh loop. The wait loop calls it for both SIGUSR2 and credential file
// changes, on one goroutine, so two resets never run at once. Everything is
// checked before anything is stopped or replaced, so a credential that is
// not adopted leaves the working credential and the refresh loop untouched.
//
// Both sources require a complete, unexpired credential whose subject is
// this agent. For a file change, in addition:
//   - a credential equal to the current one is a silent no-op (this process
//     writes the file after each refresh);
//   - it must be issued after the newest credential the hub has accepted
//     from this client (hub.Client.VerifiedIssuedAt);
//   - the hub must accept it (hub.Client.CheckCredentialAccepted). If the
//     hub cannot be asked, the current credential is kept and the same value
//     is checked again later, with a growing delay.
//
// The signal path adopts without asking the hub, so an operator reset
// works even when the hub cannot be reached; the adopted credential is
// checked afterwards, and only an accepted one moves the verified issue
// time. Credential values are never logged; log lines name a credential by
// its jti or a short fingerprint.
func (r *authResetter) reset(source authResetSource) {
	if source == authResetSignal {
		log.TaggedInfo("AUTH_RESET", "Auth reset requested (SIGUSR2)")
	}

	hubClient := r.hubClient
	if hubClient == nil {
		if source == authResetSignal {
			log.Error("AUTH_RESET: Hub client is not configured, cannot reset auth")
		}
		return
	}

	var newToken string
	if r.isolated {
		taken, takeErr := hub.TakeHandoffToken()
		if r.watcher != nil {
			// The handoff file has been unlinked; clear last-seen state so any
			// subsequent broker write to the handoff path is reported again.
			r.watcher.RecheckAgent()
		}
		if takeErr != nil {
			if errors.Is(takeErr, os.ErrNotExist) {
				if r.pendingCandidate != "" {
					newToken = r.pendingCandidate
				} else if source == authResetFileChange {
					r.adoptTransportIfChanged(source)
					return
				}
			} else {
				log.Error("AUTH_RESET: Failed to take handoff credential (%s): %v", source, takeErr)
				r.uncheckedFP, r.uncheckedAttempts, r.uncheckedLogged = hub.Fingerprint{}, 0, false
				r.pendingCandidate = ""
				if source == authResetFileChange {
					r.adoptTransportIfChanged(source)
				}
				return
			}
		} else {
			newToken = taken
			// A newer handoff file supersedes any older pending candidate.
			r.pendingCandidate = ""
		}
	} else {
		newToken = hub.ReadTokenFile()
	}
	fp := hub.TokenFingerprint(newToken)
	info, err := hub.ValidateCandidateToken(newToken, hubClient.AgentID(), r.now())
	if source == authResetFileChange {
		if newToken != "" && fp == hubClient.CredentialInfo().Fingerprint {
			// The agent credential is the one in use; only the transport
			// token file may have changed.
			r.pendingCandidate = ""
			r.adoptTransportIfChanged(source)
			return
		}
		if err == nil {
			if anchor := hubClient.VerifiedIssuedAt(); !anchor.IsZero() && !info.IssuedAt.After(anchor) {
				err = hub.ErrCandidateOlder
			}
		}
		if err == nil {
			err = r.checkWithHub(newToken, false)
			if errors.Is(err, hub.ErrCandidateUnchecked) {
				if r.isolated {
					r.pendingCandidate = newToken
				}
				r.recheckLater(fp, info)
				r.adoptTransportIfChanged(source)
				return
			}
		}
	}
	if err != nil {
		// err is a fixed hub.ErrCandidate* value; it never quotes the file.
		log.Error("AUTH_RESET: Not adopting the credential file (%s): %v", source, err)
		r.uncheckedFP, r.uncheckedAttempts, r.uncheckedLogged = hub.Fingerprint{}, 0, false
		if r.isolated {
			// Keep a locally valid candidate that the hub refused (e.g. 401
			// before the transport token landed) or rejected as older so a
			// subsequent SIGUSR2 can adopt it under signal rules without
			// writing anything back to the handoff path.
			if source == authResetFileChange && (errors.Is(err, hub.ErrCandidateRefused) || errors.Is(err, hub.ErrCandidateOlder)) {
				r.pendingCandidate = newToken
			} else {
				r.pendingCandidate = ""
			}
		}
		if r.watcher != nil && !r.isolated {
			r.watcher.Refused(fp)
		}
		if source == authResetFileChange {
			r.adoptTransportIfChanged(source)
		}
		return
	}
	r.uncheckedFP, r.uncheckedAttempts, r.uncheckedLogged = hub.Fingerprint{}, 0, false
	r.pendingCandidate = ""
	log.TaggedInfo("AUTH_RESET", "Adopting credential %s (%s)", info.LogID(), source)

	// Cancel the existing token refresh loop if running.
	if *r.tokenRefreshCancel != nil {
		(*r.tokenRefreshCancel)()
		if *r.tokenRefreshDone != nil {
			<-*r.tokenRefreshDone
		}
	}

	// Update the hub client's in-memory token. This also wakes every loop
	// that is waiting after the hub refused the previous credential.
	hubClient.SetToken(newToken)

	chownUID, chownGID := r.tokenChownOwner()
	if r.isolated {
		// Persist only an adopted credential to the runtime store (file mode
		// 0600 root:root, or memory-only). Refused candidates never reach here.
		if err := hub.WriteTokenFile(newToken, chownUID, chownGID); err != nil {
			log.Error("AUTH_RESET: Failed to persist adopted credential to runtime store: %v", err)
		}
	}

	// Reset-auth may also have written a fresh transport token. Adopt it so
	// this process uses it immediately; in isolated mode it is taken from the
	// handoff path and stored at /run/sciontool/auth/transport-token (0600
	// root:root) or in memory only (chownUID=chownGID=0).
	if adopted, err := hubClient.AdoptTransportTokenFile(chownUID, chownGID); err != nil {
		log.Error("AUTH_RESET: Failed to adopt transport token file: %v", err)
	} else if adopted {
		log.TaggedInfo("AUTH_RESET", "Transport token reloaded")
	}

	// If the in-container metadata server entered the abandoned state after
	// exhausting automatic restarts, recover it now that fresh credentials are
	// in place. A healthy metadata server is left undisturbed.
	if r.metadataServer != nil {
		if err := runMetadataServerReset(r.metadataServer); err != nil {
			log.Error("AUTH_RESET: Failed to recover abandoned metadata server: %v", err)
		}
	}

	// Clear any AUTH_LOST message from agent-info.json.
	_ = r.statusHandler.SetMessage("")

	// Schedule refresh 2 hours before the new token's expiry; the expiry is
	// after now (validated above), so a short-lived token refreshes in a
	// minute.
	tokenExpiry := info.Expiry
	refreshAt := tokenExpiry.Add(-2 * time.Hour)
	if refreshAt.Before(r.now()) {
		refreshAt = r.now().Add(1 * time.Minute)
	}

	// Start a new token refresh loop.
	tokenRefreshCtx, cancel := context.WithCancel(context.Background())
	*r.tokenRefreshCancel = cancel
	statusHandler := r.statusHandler
	*r.tokenRefreshDone = hubClient.StartTokenRefresh(tokenRefreshCtx, &hub.TokenRefreshConfig{
		RefreshAt: refreshAt,
		ChownUID:  chownUID,
		ChownGID:  chownGID,
		OnRefreshed: func(newExpiry time.Time) {
			log.Info("Token refreshed successfully, new expiry: %s", newExpiry.Format(time.RFC3339))
		},
		OnError: func(err error) {
			log.Error("Token refresh failed: %v", err)
		},
		OnAuthLost: func() {
			log.Error("AUTH_LOST: Agent token has expired and could not be refreshed - hub communication is no longer possible")
			log.Error("AUTH_LOST: Agent limits (max-duration, max-turns, max-model-calls) are enforced locally and remain active")
			_ = statusHandler.SetMessage("AUTH_LOST: Hub token expired and could not be refreshed")
		},
	})

	log.TaggedInfo("AUTH_RESET", "Auth reset complete — new token expires %s, refresh at %s",
		tokenExpiry.Format(time.RFC3339), refreshAt.Format(time.RFC3339))

	// Send an immediate heartbeat with the new token.
	if hubClient.IsConfigured() {
		hubCtx, hubCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := hubClient.Heartbeat(hubCtx); err != nil {
			log.Error("AUTH_RESET: Post-reset heartbeat failed: %v", err)
		} else {
			log.Info("AUTH_RESET: Post-reset heartbeat sent successfully")
		}
		hubCancel()
	}

	// A credential adopted on the signal was not asked about first; check
	// it now, so that once the hub accepts it, a later credential file
	// value is compared against its issue time.
	if source == authResetSignal {
		if err := r.checkWithHub(newToken, true); err != nil {
			log.Info("AUTH_RESET: Adopted credential %s not confirmed by the hub yet: %v", info.LogID(), err)
		}
	}
}

// checkWithHub asks the hub whether it accepts token, within checkTimeout.
// With current, token is the credential just adopted, and an accepted
// answer counts only if it is still the in-memory credential.
func (r *authResetter) checkWithHub(token string, current bool) error {
	timeout := r.checkTimeout
	if timeout <= 0 {
		timeout = credentialCheckTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if current {
		return r.hubClient.CheckCurrentCredentialAccepted(ctx, token)
	}
	return r.hubClient.CheckCredentialAccepted(ctx, token)
}

// recheckLater keeps the current credential after the hub could not be
// asked about the file's value fp, and asks the watcher to report fp
// again after a delay that grows while the same value stays unconfirmed.
func (r *authResetter) recheckLater(fp hub.Fingerprint, info hub.TokenInfo) {
	if fp != r.uncheckedFP {
		r.uncheckedFP, r.uncheckedAttempts, r.uncheckedLogged = fp, 0, false
	}
	r.uncheckedAttempts++
	delay := recheckDelay(r.uncheckedAttempts)
	if !r.uncheckedLogged {
		log.Error("AUTH_RESET: Keeping the current credential: %v for %s; checking again in %s and later", hub.ErrCandidateUnchecked, info.LogID(), delay)
		r.uncheckedLogged = true
	}
	if r.watcher != nil {
		if r.isolated {
			r.watcher.RetryPendingAfter(fp, delay)
		} else {
			r.watcher.RetryAfter(fp, delay)
		}
	}
}

// adoptTransportIfChanged adopts the transport token file when another
// process wrote a new value there (reset-auth writes it after the agent
// credential, so it can land after the agent credential was adopted).
func (r *authResetter) adoptTransportIfChanged(source authResetSource) {
	if !r.isolated && !r.hubClient.TransportTokenFileChanged() {
		return
	}
	if r.isolated && !r.hubClient.HasHubProvidedTransport() {
		// No hub-provided transport configured: take and discard any transport
		// handoff so RecheckTransport does not re-report it every interval.
		if _, err := hub.TakeHandoffTransportToken(); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("AUTH_RESET: Ignored and removed transport handoff (%s): %v", source, err)
		}
		if r.watcher != nil {
			r.watcher.RecheckTransport()
		}
		return
	}
	chownUID, chownGID := r.tokenChownOwner()
	adopted, err := r.hubClient.AdoptTransportTokenFile(chownUID, chownGID)
	if r.isolated && r.watcher != nil {
		// The transport handoff file has been unlinked; clear last-seen state
		// so any subsequent broker write is reported again.
		r.watcher.RecheckTransport()
	}
	if err != nil {
		log.Error("AUTH_RESET: Failed to adopt transport token file (%s): %v", source, err)
	} else if adopted {
		log.TaggedInfo("AUTH_RESET", "Transport token reloaded (%s)", source)
		// A credential file value the hub refused may have been refused
		// for want of this transport token; let the watcher report it
		// again.
		if r.watcher != nil {
			if r.isolated && r.pendingCandidate != "" {
				r.watcher.RetryPendingAfter(hub.TokenFingerprint(r.pendingCandidate), 0)
			} else {
				r.watcher.RecheckAgent()
			}
		}
	}
}

// extractChildCommand extracts the command arguments.
// Cobra handles -- separator, so args contains everything after --.
func extractChildCommand(args []string) []string {
	return args
}

// reExecWithCleanEnv re-execs the current process so that the kernel's
// /proc/<pid>/environ reflects the current (cleaned) environment. This is
// the only reliable way to remove a variable from /proc/<pid>/environ
// because the kernel populates that file from the execve(2) arguments and
// never updates it afterward.
//
// Uses rootexec.SelfExe() ("/proc/self/exe"), never os.Executable(): this
// runs as root, and os.Executable() re-reads this binary's path from disk —
// if that path sits somewhere workload-writable on a given runtime, a
// binary planted there between process start and this call would be the
// one re-executed as root. "/proc/self/exe" is the kernel's own magic
// symlink to the already-running inode, so it always re-execs the exact
// image already in memory, regardless of what (if anything) now sits at
// its on-disk path — the same reasoning pkg/sciontool/substrate's runExec
// gives for resolving "sh" up front via rootexec.Resolve rather than
// leaving it for a shell to look up later.
//
// On success this function does not return (the process image is replaced).
// On failure it returns an error and the caller should continue — the
// in-process environment is already clean, only /proc exposure remains.
//
// There is no separate, skippable symlink-resolution step here —
// filepath.EvalSymlinks would be redundant: syscall.Exec passes the literal
// string "/proc/self/exe", and it is the KERNEL, not this process, that resolves
// that magic symlink to the running inode at the moment of the execve
// syscall itself — standard behavior on Linux >= 2.6, under any runtime that
// runs a real Linux kernel beneath its own hypervisor/sandbox layer.
//
// A package-level func var only so a test can observe whether RunInit
// reaches it without replacing the test binary's own process image; only
// tests reassign it (saving and restoring the original).
var reExecWithCleanEnv = func() error {
	log.Info("Re-execing init (pid %d) with cleaned environment", os.Getpid())
	return syscall.Exec(rootexec.SelfExe(), os.Args, os.Environ())
}

// stageTransportToken persists the bootstrap transport credential
// (SCION_TRANSPORT_TOKEN) to the transport token file, owned by uid:gid,
// then removes it from this process's environment and points children at
// the file via SCION_TRANSPORT_TOKEN_FILE. Child processes therefore no
// longer inherit the bootstrap-only value; they read the file, which the
// refresh loop keeps current.
//
// Returns true when the env var was removed. If the file cannot be
// written the env var is left in place so hub access keeps working until
// it expires.
func stageTransportToken(uid, gid int) bool {
	return stageTransportTokenWithPolicy(uid, gid, false)
}

// stageTransportTokenWithPolicy is stageTransportToken with an optional
// overwrite mode used under shellIsolation: when overwrite is true, any
// pre-existing handoff transport token file is unlinked (no-follow) first and
// the expires-later comparison is skipped so a workload-planted far-future
// file on a persistent home can never override the fresh bootstrap token.
func stageTransportTokenWithPolicy(uid, gid int, overwrite bool) bool {
	tok := os.Getenv(transportauth.EnvTransportToken)
	if tok == "" {
		// No hub-provided transport token this start. If none was staged
		// earlier in this process either (SCION_TRANSPORT_TOKEN_FILE survives
		// the re-exec), remove a file left in a persisted home by an earlier
		// configuration so it is never used.
		if os.Getenv(transportauth.EnvTransportTokenFile) == "" {
			if removed, err := hub.RemoveTransportTokenFile(); err != nil {
				log.Error("Failed to remove stale transport token file: %v", err)
			} else if removed {
				log.Info("Removed stale transport token file (no transport token provided)")
			}
		}
		return false
	}
	var (
		path string
		err  error
	)
	if overwrite {
		if _, rerr := hub.RemoveTransportTokenFile(); rerr != nil {
			log.Error("Failed to remove pre-existing handoff transport token file: %v", rerr)
		}
		path = hub.TransportTokenFilePath()
		err = hub.WriteTransportTokenFile(tok, uid, gid)
	} else {
		path, err = hub.SeedTransportTokenFile(tok, uid, gid)
	}
	if err != nil {
		log.Error("Failed to write transport token file; leaving bootstrap value in the environment: %v", err)
		return false
	}
	_ = os.Setenv(transportauth.EnvTransportTokenFile, path)
	_ = os.Unsetenv(transportauth.EnvTransportToken)
	// The injected expiry describes only the bootstrap value and goes stale
	// after the first refresh; nothing in the agent reads it.
	_ = os.Unsetenv(transportauth.EnvTransportTokenExpiry)
	log.Info("Transport credential moved to %s", path)
	return true
}

// setupHostUser modifies the scion user's UID/GID to match the host user.
// This is only done when running as root and SCION_HOST_UID/GID are set.
// Returns the target UID/GID for the child process (0 = no change) and a
// rootless flag. When rootless is true, the container is running in a rootless
// user namespace where UID 0 is the host user; the caller should set the
// child's environment (HOME, USER) to the scion user but skip privilege drop.
// watchLimitsTriggerFile polls for the limits-exceeded trigger file created by
// hook handlers. This works across UID boundaries (hooks run as scion user,
// init runs as root) where SIGUSR1 would fail with EPERM.
func watchLimitsTriggerFile(ctx context.Context, ch chan<- struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := os.Stat(limitsTriggerPath); err == nil {
				ch <- struct{}{}
				return
			}
		}
	}
}

// errRealUserLookupDisabledUnderTest is defaultScionUserLookup/
// defaultLookupUserByID's own error — see their doc comment for why this
// second, independent defense exists.
var errRealUserLookupDisabledUnderTest = errors.New("scionUserLookup/lookupUserByID: real user lookups are disabled under go test; a test that needs a resolved user must override the var itself (scoped with t.Cleanup)")

// defaultScionUserLookup is scionUserLookup's real, production value — but
// even this refuses to run under `go test` (testing.Testing()), the same
// pattern pkg/sciontool/hub's NewClient uses for its own non-localhost-hub
// guard. TestMain overriding the scionUserLookup var to a stub is the
// intended, primary defense (see scionUserLookup's own doc comment); this
// is what still catches a test-driven lookup if that override is ever
// accidentally removed, since nothing about a var default silently
// reverting to this function requires a test to have opted back into real
// lookups.
func defaultScionUserLookup(username string) (*user.User, error) {
	if testing.Testing() {
		return nil, errRealUserLookupDisabledUnderTest
	}
	return user.Lookup(username)
}

// defaultLookupUserByID is lookupUserByID's real, production value. Same
// two-layer reasoning as defaultScionUserLookup.
func defaultLookupUserByID(uid string) (*user.User, error) {
	if testing.Testing() {
		return nil, errRealUserLookupDisabledUnderTest
	}
	return user.LookupId(uid)
}

// scionUserLookup resolves the "scion" system user. It is a package var
// (rather than calling user.Lookup directly) both so adjustScionUser's
// requirePrivilegeDrop-gated fail-closed checks can be exercised in a unit
// test without needing a real "scion" user on the machine running the
// test — the same reasoning as requirePrivilegeDropOrFail's separation from
// setupHostUser — and, just as importantly, so a test binary that overrides
// this once (see the package's TestMain) can guarantee that no test-driven
// codepath ever resolves the *real* "scion" account's home directory. On a
// machine where "scion" happens to be a real system user (an actor
// container's own base image, or a dev container running as that user),
// letting resolveAgentHome/setupHostUser fall through to a real
// user.Lookup("scion") means a test can end up writing agent-info.json (or
// reading the Hub token file) at the real, live path — silently changing
// this agent's own reported status. Every "scion" lookup in this file goes
// through this var for that reason, not just the ones adjustScionUser uses.
//
// Its default value, defaultScionUserLookup, is itself gated on
// testing.Testing() — a second, independent defense for when TestMain's own
// override of this var is the thing that's missing (see that function's
// doc comment).
var scionUserLookup = defaultScionUserLookup

// lookupUserByID resolves a user by numeric UID. Same reasoning as
// scionUserLookup: resolveAgentHome's targetUID != 0 branch must be
// overridable so a test can never resolve a real account's home directory.
var lookupUserByID = defaultLookupUserByID

// runDirectSetUID is directSetUID's call site as a package var, for the same
// reason as scionUserLookup: adjustScionUser's control flow around a failed
// rewrite is unit-tested without ever touching real system files.
var runDirectSetUID = directSetUID

// startReaper is procreap.StartReaper's call site as a package var.
// StartReaper installs a process-wide SIGCHLD handler that Wait4(-1, ...)s
// any reapable child — including one a later exec.Command in the *same*
// test binary is still waiting on itself, which races os/exec's own
// wait() and fails it with ECHILD. RunInit (and substrate-serve's own
// startup) call this unconditionally because a real PID 1 needs it, but a
// test driving RunInit directly does not, and starting it there corrupts
// every other test in the same binary that shells out — stubbed to a
// no-op by TestMain for exactly that reason.
var startReaper = procreap.StartReaper

// runSetupHostUser is setupHostUser's own call site as a package var. A
// test driving RunInit end to end with RequirePrivilegeDrop: true cannot
// reach any of the enforced-mode-gated call sites downstream (writeEnvFile,
// blockClaudeDebugSymlink, runServicesStart, cleanGcloudConfigForMetadata,
// readServicesYAML) without first getting past requirePrivilegeDropOrFail's
// fail-closed check just below — which requires a non-zero targetUID, and
// the real setupHostUser only ever returns that as an actual root process
// (it returns 0 for a non-root test process; see its own doc comment).
// This lets a test return (1000, 1000, false) — "as if" a real
// privilege-drop had already succeeded — so it can drive every downstream
// enforced-mode call site's own argument-threading with a non-root test
// process. Production code always leaves this at its default; only a test
// replaces it.
var runSetupHostUser = setupHostUser

// runGitCloneWorkspace is gitCloneWorkspace's own call site as a package
// var, the same reason as startReaper above: a test driving RunInit needs to
// observe (and, for the ordering RunInit's InitRunOptions.ResolveWorkingDir
// depends on, control) when the workspace clone step runs, without shelling
// out to a real git process or depending on SCION_GIT_CLONE_URL pointing at
// a reachable remote. Production code always leaves this at its default;
// only a test replaces it.
var runGitCloneWorkspace = gitCloneWorkspaceWithPolicy

// runPostPreStartOwnershipFixup is postPreStartOwnershipFixup's call site as
// a package var, for the same reason as runGitCloneWorkspace above: the
// ordering contract InitRunOptions.ResolveWorkingDir depends on must observe
// that the resolver runs after this step, and the real step only does
// anything when the calling process is root. Production code always leaves
// this at its default; only a test replaces it.
var runPostPreStartOwnershipFixup = postPreStartOwnershipFixup

// postPreStartGeteuid is os.Geteuid's call site as a package var: it is a
// seam, because postPreStartOwnershipFixup's real euid check (below) makes
// the body — including the requirePrivilegeDrop value forwarded to
// chownTreeRootOwned — unreachable from a non-root test process, since every
// unit test runs as whatever non-root UID the test binary itself has.
// Production code always leaves this at its default; only a test replaces
// it to simulate euid 0 without actually running as root.
var postPreStartGeteuid = os.Geteuid

// runChownTreeRootOwned is chownTreeRootOwned's call site as a package var:
// this seam lets a test (with postPreStartGeteuid stubbed to report euid 0)
// capture the requirePrivilegeDrop value postPreStartOwnershipFixup forwards,
// without the test actually performing a real recursive chown. Production
// code always leaves this at its default; only a test replaces it.
var runChownTreeRootOwned = chownTreeRootOwned

// postPreStartOwnershipFixup chowns root-owned files that pre-start hooks
// (which run before the privilege drop) left in the workspace or agent home.
// When preStartRanAsRoot is false, the walk is skipped and logged.
func postPreStartOwnershipFixup(targetUID, targetGID int, agentHome string, requirePrivilegeDrop, preStartRanAsRoot bool) {
	if targetUID == 0 || postPreStartGeteuid() != 0 {
		return
	}
	if !preStartRanAsRoot {
		slog.Info("sciontool init: ownership fixup skipped", "reason", "no_root_pre_start_hook")
		return
	}
	workspacePath := os.Getenv("SCION_WORKSPACE_PATH")
	if workspacePath == "" {
		workspacePath = "/workspace"
	}
	start := time.Now()
	var totalWalked, totalChanged int
	for _, dir := range []string{workspacePath, agentHome} {
		if dir == "" {
			continue
		}
		walked, changed, err := runChownTreeRootOwned(dir, targetUID, targetGID, requirePrivilegeDrop)
		totalWalked += walked
		totalChanged += changed
		if err != nil {
			log.Error("Failed to chown %s after pre-start hooks: %v", dir, err)
		}
	}
	slog.Info("sciontool init: ownership fixup complete",
		"elapsed_ms", time.Since(start).Milliseconds(),
		"walked", totalWalked,
		"changed", totalChanged,
	)
}

// runServicesStart is (*services.Manager).Start's call site as a package
// var, the same reason as runGitCloneWorkspace above: the ordering contract
// InitRunOptions.ResolveWorkingDir depends on must observe (from a test) that
// the resolver runs before sidecar services start, without a test having to
// spawn a real sidecar process. Production code always leaves this at its
// default; only a test replaces it.
var runServicesStart = func(ctx context.Context, m *services.Manager, specs []api.ServiceSpec, uid, gid int, username string, requirePrivilegeDrop bool) error {
	return m.Start(ctx, specs, uid, gid, username, requirePrivilegeDrop)
}

// runBlockClaudeDebugSymlink, runCleanGcloudConfigForMetadata and
// runReadServicesYAML are blockClaudeDebugSymlink's, cleanGcloudConfigForMetadata's
// and readServicesYAML's own call sites as package vars, the same reason as
// runServicesStart above: a test driving RunInit needs to observe that each
// one receives the correct requirePrivilegeDrop argument (see
// runSetupHostUser's doc comment for why a non-root test can reach these
// call sites with RequirePrivilegeDrop: true at all). Production code
// always leaves these at their defaults; only a test replaces them.
var runBlockClaudeDebugSymlink = blockClaudeDebugSymlink
var runCleanGcloudConfigForMetadata = cleanGcloudConfigForMetadata
var runReadServicesYAML = readServicesYAML

// runMetadataServerStart is (*metadata.Server).Start's call site as a
// package var, the same reason as runServicesStart above: a test must be
// able to observe that the resolver runs before the metadata server starts
// without a test binding a real listener socket. Production code always
// leaves this at its default; only a test replaces it.
var runMetadataServerStart = func(ctx context.Context, s *metadata.Server) error {
	return s.Start(ctx)
}

// runMetadataServerReset is (*metadata.Server).ResetIfAbandoned's call site as
// a seam, matching runMetadataServerStart and runMetadataServerStop.
var runMetadataServerReset = func(s *metadata.Server) error {
	return s.ResetIfAbandoned()
}

// childStartupCheckWindow is how long RunInit waits after starting the
// child before treating it as running. A child that exits inside the
// window takes the immediate-exit path, which returns before the normal
// shutdown sequence. A package-level variable only so tests can choose
// the path deterministically.
var childStartupCheckWindow = 100 * time.Millisecond

// observeChildStartupPath is called with true on the immediate-exit path
// and false once the child is treated as running. A no-op seam so tests
// can assert which path RunInit took.
var observeChildStartupPath = func(immediate bool) {}

// runMetadataServerStop is (*metadata.Server).Stop's call site as a seam,
// so tests can observe that RunInit stops the server on every return path.
var runMetadataServerStop = func(s *metadata.Server) {
	s.Stop()
}

// runFetchSecretOverrides is fetchSecretOverrides's call site as a package
// var, the same reason as runServicesStart above: a test must be able to
// observe that the resolver runs before the hub secret fetch without a test
// making a real hub request. Production code always leaves this at its
// default; only a test replaces it.
var runFetchSecretOverrides = fetchSecretOverrides

// setupHostUserGetuid, setupHostUserHasCapSetUID and setupHostUserIsUIDMapped
// are os.Getuid's, hasCapSetUID's and isUIDMapped's call sites inside
// setupHostUser, as package vars: these are seams, because setupHostUser's
// real early-return checks (a non-root euid, an absent CAP_SETUID, an
// unmapped UID) make its adjustScionUser call unreachable from a non-root
// test process: a unit test binary is never root, never holds CAP_SETUID,
// and runs in a user namespace where the test's own arbitrary target UID is
// not mapped. Stubbing all three lets a test simulate "as if root, with the
// capability, with a mapped UID" and reach runAdjustScionUser below to
// capture the requirePrivilegeDrop value setupHostUser forwards to it.
// Production code always leaves these at their defaults; only a test
// replaces them.
var setupHostUserGetuid = os.Getuid
var setupHostUserHasCapSetUID = hasCapSetUID
var setupHostUserIsUIDMapped = isUIDMapped

// runInitGeteuid and runInitGetegid are os.Geteuid's and os.Getegid's call
// sites inside RunInit right after setupHostUser, as package vars: paired
// with setupHostUserGetuid above so a non-root unit test can exercise
// RunInit's rootful host-UID realignment check as if PID 1 started as root.
// Production code always leaves these at their defaults; only a test
// replaces them.
var runInitGeteuid = os.Geteuid
var runInitGetegid = os.Getegid

// runAdjustScionUser is adjustScionUser's call site inside setupHostUser, as
// a package var: this seam is paired with the three vars above so a test
// can reach this call and observe the requirePrivilegeDrop argument
// setupHostUser forwards to it without performing a real usermod/groupmod or
// /etc/passwd edit. Production code always leaves this at its default; only
// a test replaces it.
var runAdjustScionUser = adjustScionUser

// setupHostUser realigns the container's "scion" user to SCION_HOST_UID/GID
// so the harness (and, for substrate, runExec's own credential drop) can
// drop privileges from root to it. requirePrivilegeDrop is RunInit's own
// InitRunOptions.RequirePrivilegeDrop, threaded through so the stricter
// fail-closed checks in adjustScionUser only apply under it — see
// adjustScionUser's doc comment for why this must not change any other
// runtime's return value.
func setupHostUser(requirePrivilegeDrop bool) (int, int, bool) {
	// Only run privilege operations if we're root. When running under
	// --userns=keep-id (rootless Podman), PID 1 starts as the scion user
	// (UID 1000) rather than root. In that case, no usermod/groupmod/chown
	// is needed — the UID already matches the scion user and bind-mounted
	// files have correct host ownership via the keep-id mapping. We return
	// rootless=true so the supervisor sets HOME/USER/LOGNAME without
	// attempting a credential drop.
	if setupHostUserGetuid() != 0 {
		if scionUser, err := scionUserLookup("scion"); err == nil {
			scionUID, _ := strconv.Atoi(scionUser.Uid)
			if os.Getuid() == scionUID {
				log.Info("Already running as scion user (UID %d) in rootless mode, skipping privilege operations", scionUID)
				return 0, 0, true
			}
		}
		log.Debug("Not running as root, skipping user setup")
		return 0, 0, false
	}

	// Safety net: detect restricted capability environments (e.g. gVisor
	// sandboxes on Cloud Run) where CAP_SETUID is absent. In these
	// environments, setuid/setgid syscalls return EPERM. Fall back to
	// rootless-equivalent mode: no privilege drop, no usermod.
	if !setupHostUserHasCapSetUID() {
		log.Info("Running as root but CAP_SETUID is absent (restricted sandbox); " +
			"skipping privilege operations — process will remain UID 0")
		return 0, 0, true
	}

	hostUID := os.Getenv("SCION_HOST_UID")
	hostGID := os.Getenv("SCION_HOST_GID")

	if hostUID == "" || hostGID == "" {
		log.Debug("SCION_HOST_UID/GID not set, skipping user setup")
		return 0, 0, false // Continue as root
	}

	// refuseZero == requirePrivilegeDrop: outside RequirePrivilegeDrop, a
	// SCION_HOST_UID/GID of 0 keeps the pre-existing behavior of proceeding
	// as root rather than refusing outright; under RequirePrivilegeDrop it
	// is refused, since the whole point of the mode is to never regain root.
	// Either way, an out-of-range or non-numeric value is refused.
	validUID, err := rootexec.ValidWorkloadID(hostUID, requirePrivilegeDrop)
	if err != nil {
		log.Error("Invalid SCION_HOST_UID: %v", err)
		return 0, 0, false
	}
	validGID, err := rootexec.ValidWorkloadID(hostGID, requirePrivilegeDrop)
	if err != nil {
		log.Error("Invalid SCION_HOST_GID: %v", err)
		return 0, 0, false
	}
	uid, gid := int(validUID), int(validGID)

	// Check if the runtime signaled a keep-id user namespace mapping via
	// SCION_KEEPID_UID (e.g. --userns=keep-id:uid=1000,gid=1000). In this
	// case, container UID 1000 (scion) already maps to the host user's UID,
	// so bind-mount ownership is correct without remapping.
	// However, PID 1 is still UID 0 (from the Dockerfile), which maps to a
	// subordinate UID in the nested namespace — NOT the host user. Container
	// UID 0 therefore cannot write to the bind-mounted /home/scion (owned by
	// the host user). We must drop privileges to the scion user early so
	// that init's own writes (agent-info.json, scion-env, etc.) succeed.
	//
	// Note: We cannot derive this from /proc/self/uid_map because rootless
	// Podman uses nested namespaces — the uid_map shows the mapping to the
	// immediate parent namespace, not the host.
	if keepIDStr := os.Getenv("SCION_KEEPID_UID"); keepIDStr != "" {
		log.Debug("Keep-id env detected: SCION_KEEPID_UID=%s, current euid=%d, egid=%d", keepIDStr, os.Geteuid(), os.Getegid())
		keepIDUID, parseErr := strconv.Atoi(keepIDStr)
		if parseErr == nil {
			if scionUser, err := scionUserLookup("scion"); err == nil {
				scionUID, _ := strconv.Atoi(scionUser.Uid)
				scionGID, _ := strconv.Atoi(scionUser.Gid)
				log.Debug("Keep-id: scion user lookup: UID=%d, GID=%d, keepIDUID=%d", scionUID, scionGID, keepIDUID)
				if keepIDUID == scionUID {
					log.Info("Keep-id mode: host user mapped to scion (container UID %d); performing early privilege drop", scionUID)
					if err := syscall.Setgroups([]int{scionGID}); err != nil {
						log.Error("Failed to setgroups([%d]): %v", scionGID, err)
					}
					if err := syscall.Setgid(scionGID); err != nil {
						log.Error("Failed to setgid(%d): %v — continuing as root, writes to /home/scion may fail", scionGID, err)
					}
					if err := syscall.Setuid(scionUID); err != nil {
						log.Error("Failed to setuid(%d): %v — continuing as root, writes to /home/scion may fail", scionUID, err)
					}
					log.Info("Keep-id privilege drop complete: now euid=%d, egid=%d", os.Geteuid(), os.Getegid())
					return 0, 0, true
				}
			} else {
				log.Error("Keep-id: failed to look up scion user: %v", err)
			}
		} else {
			log.Error("Keep-id: failed to parse SCION_KEEPID_UID=%q: %v", keepIDStr, parseErr)
		}
	}

	// Check if the target UID is mapped in the current user namespace.
	// In rootless Podman without keep-id, the host user's UID is mapped to
	// container UID 0, and only a limited range of subordinate UIDs are
	// available. If the target UID falls outside any mapped range, chown
	// and credential-based exec would fail with EINVAL. In this case, skip
	// remapping and run as container root (which IS the host user).
	if !setupHostUserIsUIDMapped(uid) {
		log.Info("UID %d is not mapped in the container user namespace (rootless container); skipping user remapping", uid)
		return 0, 0, true
	}

	return runAdjustScionUser(uid, gid, hostUID, hostGID, requirePrivilegeDrop)
}

// rootfulHostUIDRealignmentError returns an error when init is running as
// root under a rootful runtime (euid == 0 and !rootless), the runtime
// provided SCION_HOST_UID and SCION_HOST_GID, and setupHostUser's resolved
// identity (targetUID/targetGID, or euid/egid when targetUID == 0 and no
// privilege drop happens) does not match them (ptone/scion#4403).
//
// Sandboxed, rootless, and user-namespace setups (rootless == true),
// non-root containers (euid != 0), and setups where SCION_HOST_UID or
// SCION_HOST_GID is unset return nil so they are unaffected. When hostUID
// and hostGID are both "0" and init remains uid 0/gid 0, the expected and
// actual IDs match so this also returns nil.
func rootfulHostUIDRealignmentError(hostUID, hostGID string, targetUID, targetGID int, rootless bool, euid, egid int) error {
	if euid != 0 || rootless || hostUID == "" || hostGID == "" {
		return nil
	}
	uid, gid, how := targetUID, targetGID, ""
	if targetUID == 0 {
		uid, gid, how = euid, egid, ", no privilege drop"
	}
	if hostUID == strconv.Itoa(uid) && hostGID == strconv.Itoa(gid) {
		return nil
	}
	return fmt.Errorf("host uid/gid realignment failed under rootful runtime: expected uid %s (gid %s), actual uid %d (gid %d%s)",
		hostUID, hostGID, uid, gid, how)
}

// hostUIDMismatchWarning returns a warning when the uid and gid the harness
// will run as (setupHostUser's targetUID and targetGID, or init's own euid
// and egid when targetUID is 0 and so no privilege drop happens) differ
// from the SCION_HOST_UID and SCION_HOST_GID the agent runtime passed, or
// "" when they match or there is nothing to compare (no ids passed, or a
// rootless container, where the user namespace maps the ids). With a
// mismatch, the files the harness writes in the agent home are not owned
// by the uid the agent runtime expects, and the runtime has to repair
// their ownership before it can restart or resume the agent
// (ptone/scion#4330).
func hostUIDMismatchWarning(hostUID, hostGID string, targetUID, targetGID int, rootless bool, euid, egid int) string {
	if hostUID == "" || hostGID == "" || rootless {
		return ""
	}
	uid, gid, how := targetUID, targetGID, ""
	if targetUID == 0 {
		uid, gid, how = euid, egid, ", no privilege drop"
	}
	if hostUID == strconv.Itoa(uid) && hostGID == strconv.Itoa(gid) {
		return ""
	}
	runAs := fmt.Sprintf("uid %d (gid %d%s)", uid, gid, how)
	return fmt.Sprintf("uid mismatch: the harness will run as %s, but the agent runtime passed uid %s (gid %s); "+
		"files the harness writes in the agent home will not be owned by the agent runtime's uid, "+
		"so restarting or resuming this agent needs an ownership repair of the agent home",
		runAs, hostUID, hostGID)
}

// adjustScionUser realigns the "scion" user to (uid, gid) — matching an
// existing entry, or editing /etc/passwd and /etc/group via usermod/groupmod
// or a direct sed fallback — and returns setupHostUser's (targetUID,
// targetGID, rootless) result.
//
// Split out from setupHostUser so it's testable without needing to be root
// or pass the capability/env preconditions above it in setupHostUser (same
// reasoning as requirePrivilegeDropOrFail).
//
// setupHostUser only reaches adjustScionUser under a rootful runtime with
// SCION_HOST_UID/GID provided (not non-root, not CAP_SETUID-absent
// sandboxes, not keep-id, not unmapped rootless namespaces). A missing
// "scion" user, a directSetUID rewrite that matches nothing, or a
// post-adjust verify that cannot confirm the target UID/GID all return
// (0, 0, false), so RunInit fails closed via requirePrivilegeDropOrFail
// (substrate) or rootfulHostUIDRealignmentError (rootful runtimes,
// ptone/scion#4403). requirePrivilegeDrop is still forwarded to
// runDirectSetUID to gate its homeDir non-directory/symlink refusal.
func adjustScionUser(uid, gid int, hostUID, hostGID string, requirePrivilegeDrop bool) (int, int, bool) {
	// Skip if UID/GID already match (1001 is the default)
	currentInfo, lookupErr := scionUserLookup("scion")
	if currentInfo != nil {
		currentUID, _ := strconv.Atoi(currentInfo.Uid)
		currentGID, _ := strconv.Atoi(currentInfo.Gid)
		log.Debug("Current scion user: UID=%d, GID=%d (Target: UID=%d, GID=%d)", currentUID, currentGID, uid, gid)
		if currentUID == uid && currentGID == gid {
			log.Debug("scion user already has correct UID/GID")
			return uid, gid, false
		}
	} else {
		log.Error("scion user not found in system: %v", lookupErr)
		return 0, 0, false
	}

	log.Info("Adjusting scion user to UID=%d, GID=%d", uid, gid)

	if useDirectPasswdEdit() {
		log.Info("Using direct /etc/passwd edit (avoiding slow usermod on this runtime)")
		if err := runDirectSetUID("scion", hostUID, hostGID, requirePrivilegeDrop); err != nil {
			log.Error("Direct passwd/group edit failed: %v", err)
			return 0, 0, false
		}
	} else {
		if testing.Testing() && os.Geteuid() == 0 {
			panic("adjustScionUser: refusing to run real groupmod/usermod as root under go test")
		}
		// groupmod and usermod run as root, so both are resolved through
		// rootexec's fixed search path (never the inherited $PATH) and run
		// with its fixed environment. A resolve failure is handled exactly
		// like the command itself failing, so a missing binary takes the
		// same path it always has.

		// Modify group first (if different from current)
		groupmodPath, err := rootexec.Resolve("groupmod")
		if err == nil {
			groupmodCmd := exec.Command(groupmodPath, "-o", "-g", hostGID, "scion")
			groupmodCmd.Env = rootexec.Env()
			err = procreap.RunManaged(groupmodCmd)
		}
		if err != nil {
			log.Error("Failed to modify scion group to %s: %v", hostGID, err)
		}

		// Modify user UID and primary group
		usermodPath, err := rootexec.Resolve("usermod")
		if err == nil {
			usermodCmd := exec.Command(usermodPath, "-o", "-u", hostUID, "-g", hostGID, "scion")
			usermodCmd.Env = rootexec.Env()
			err = procreap.RunManaged(usermodCmd)
		}
		if err != nil {
			// usermod can fail with exit code 12 on runtimes where the home
			// directory is a mount point (e.g. Apple Virtualization / VirtioFS)
			// because it tries a recursive chown that the filesystem rejects.
			// Fall back to direct /etc/passwd editing which skips recursive chown.
			log.Info("usermod failed (exit: %v), falling back to direct passwd edit", err)
			if err := runDirectSetUID("scion", hostUID, hostGID, requirePrivilegeDrop); err != nil {
				log.Error("Direct passwd/group fallback also failed: %v", err)
				return 0, 0, false
			}
		}
	}

	// Verify the change actually landed.
	updatedInfo, verifyErr := scionUserLookup("scion")
	if verifyErr == nil {
		log.Info("Successfully adjusted scion user: UID=%s, GID=%s", updatedInfo.Uid, updatedInfo.Gid)
	} else {
		log.Error("Failed to verify scion user after adjustment: %v", verifyErr)
	}
	if !verifiedUserMatches(updatedInfo, verifyErr, uid, gid) {
		log.Error("Post-adjust verify failed: scion user does not show UID=%d GID=%d", uid, gid)
		return 0, 0, false
	}

	return uid, gid, false
}

// verifiedUserMatches reports whether a scionUserLookup("scion") result
// (post-adjustment) actually shows the target uid/gid — used by
// adjustScionUser's requirePrivilegeDrop-gated verify step.
func verifiedUserMatches(u *user.User, lookupErr error, uid, gid int) bool {
	if lookupErr != nil || u == nil {
		return false
	}
	gotUID, errU := strconv.Atoi(u.Uid)
	gotGID, errG := strconv.Atoi(u.Gid)
	return errU == nil && errG == nil && gotUID == uid && gotGID == gid
}

// useDirectPasswdEdit returns true when usermod should be avoided in favor of
// direct /etc/passwd and /etc/group editing. This is needed on runtimes like
// Podman where usermod's recursive chown is extremely slow due to fuse-overlayfs.
func useDirectPasswdEdit() bool {
	// Podman sets container=podman in the environment
	if os.Getenv("container") == "podman" {
		log.Debug("Detected Podman runtime (container=podman), using direct passwd edit")
		return true
	}
	// Allow explicit opt-in via SCION_ALT_USERMOD
	if os.Getenv("SCION_ALT_USERMOD") != "" {
		log.Debug("SCION_ALT_USERMOD set, using direct passwd edit")
		return true
	}
	return false
}

// errPasswdEntryNotRewritten is returned by directSetUID when username has
// no entry in the target file at all: sed's substitute command exits 0
// whether or not any line matched, so without an explicit pre-check, a
// missing user silently produces no error, and the (uid, gid) the caller
// believes it just set were never written anywhere on disk — the harness
// would then run under a raw UID with no passwd entry at all. Wrapped with
// the file path via %w so errors.Is still matches it after fmt.Errorf.
var errPasswdEntryNotRewritten = errors.New("no matching entry found to rewrite")

// directSetUID modifies /etc/passwd and /etc/group directly to change a user's
// UID and GID without the recursive chown that usermod performs. This also
// chowns the user's home directory and its immediate contents so ownership is
// correct. The home directory should only contain skeleton files from useradd,
// so this is fast even on fuse-overlayfs.
func directSetUID(username, newUID, newGID string, requirePrivilegeDrop bool) error {
	if testing.Testing() {
		panic("directSetUID: refusing to edit real /etc/group, /etc/passwd, or /home under go test; call directSetUIDAt with temp paths or stub runDirectSetUID")
	}
	return directSetUIDAt(username, newUID, newGID, "/etc/group", "/etc/passwd", fmt.Sprintf("/home/%s", username), requirePrivilegeDrop)
}

// directSetUIDAtChownAt performs every real chown directSetUIDAt issues —
// Fchownat(dirFd, name, uid, gid, flags) — including the home directory fd
// itself (name="." and flags=0, an ordinary, portable relative-path lookup
// that resolves back to the same already-open directory, used identically
// on every platform) and, via chownHomeEntryNoFollow, each entry inside it:
// on GOOS=linux relative to that entry's own already-open O_PATH fd with
// name="" and flags=AT_EMPTY_PATH, elsewhere relative to the home
// directory's fd with the entry's name and flags=AT_SYMLINK_NOFOLLOW (see
// init_setuid_linux.go and init_setuid_other.go for why they differ — in
// short, AT_EMPTY_PATH is a Linux-specific kernel feature golang.org/x/sys/
// unix does not expose on every platform this binary builds for).
// Indirected through a package var, not called as unix.Fchownat directly, so
// a test can record whether and how it was called instead of inferring it
// from a filesystem timestamp: ctime's field name is platform-specific
// (Ctim on linux, Ctimespec on darwin), and its coarse, tick-based
// granularity means a self-chown run immediately after mkdir often leaves
// it unchanged even on linux, so a ctime-based detector is both
// non-portable and flaky. The default value is unix.Fchownat itself, so
// production behaviour is a real fd-relative, no-follow chown.
var directSetUIDAtChownAt = unix.Fchownat

// homeEntryChownTestHook, when non-nil, is invoked by chownHomeEntryNoFollow
// (on either platform) with an entry's name immediately before it attempts
// that entry's real chown — not called at all when the entry is skipped
// (the hardlinked-regular-file guard, or an open/stat failure). This exists
// because on GOOS=linux the real directSetUIDAtChownAt call for an entry
// carries an empty name (the per-entry O_PATH fd plus AT_EMPTY_PATH), so a
// test recording that call's raw arguments cannot otherwise tell which
// entry a given call was for. Always nil in production; unexported — this
// package's own tests are the only thing that may set it.
var homeEntryChownTestHook func(name string)

// directSetUIDAt is directSetUID with its file paths as parameters, so a
// test can exercise the "no entry to rewrite" detection against a temp file
// instead of the real /etc/group and /etc/passwd.
//
// requirePrivilegeDrop gates what happens when homeDir itself cannot be
// opened as a plain, non-symlink directory (O_DIRECTORY|O_NOFOLLOW): under
// enforcement this refuses outright, before touching anything; otherwise it
// logs and simply skips the chown pass, matching this function's existing
// best-effort (log-and-continue) treatment of every other chown failure here.
func directSetUIDAt(username, newUID, newGID, groupPath, passwdPath, homeDir string, requirePrivilegeDrop bool) error {
	// Recorded up front but only acted on at the end: every side effect
	// below runs unconditionally, regardless of whether username has a
	// passwd entry to rewrite.
	hasEntry := passwdEntryExists(passwdPath, username)

	// Update /etc/group's GID field, unconditional and best-effort: sed
	// -i's substitute exits 0 whether or not anything matched, and a
	// primary group not literally named after username (e.g. useradd -g
	// users scion) is a legitimate case for this to silently no-op on.
	//
	// sed runs as root, so it is resolved through rootexec's fixed search
	// path (never the inherited $PATH) and run with its fixed environment.
	sedPath, err := rootexec.Resolve("sed")
	if err != nil {
		return fmt.Errorf("sed %s: %w", groupPath, err)
	}
	groupSed := exec.Command(sedPath, "-i", "-E",
		fmt.Sprintf(`s/^(%s:x:)[0-9]+:/\1%s:/`, username, newGID),
		groupPath)
	groupSed.Env = rootexec.Env()
	if out, err := procreap.CombinedOutputManaged(groupSed); err != nil {
		return fmt.Errorf("sed %s: %w (output: %s)", groupPath, err, string(out))
	}

	// Update /etc/passwd's UID/GID fields, unconditional and best-effort
	// for the same reason as the group sed above.
	passwdSed := exec.Command(sedPath, "-i", "-E",
		fmt.Sprintf(`s/^(%s:x:)[0-9]+:[0-9]+:/\1%s:%s:/`, username, newUID, newGID),
		passwdPath)
	passwdSed.Env = rootexec.Env()
	if out, err := procreap.CombinedOutputManaged(passwdSed); err != nil {
		return fmt.Errorf("sed %s: %w (output: %s)", passwdPath, err, string(out))
	}

	// Chown the home directory and its immediate contents, unconditionally
	// — including when hasEntry is false. Not a recursive walk: the home
	// dir should only hold skeleton files from /etc/skel at this point, so
	// a shallow chown is enough and stays fast on fuse-overlayfs.
	//
	// homeDir itself is opened O_DIRECTORY|O_NOFOLLOW first: a symlink
	// planted there (or anything that isn't a plain directory) is refused
	// rather than followed, which a path-based os.Chown/os.ReadDir pair
	// would otherwise do — chowning whatever the symlink points at (e.g.
	// "/etc") to the workload's own uid before this process has dropped
	// privilege. Every entry inside is then chowned via
	// chownHomeEntryNoFollow, so a symlink among the (expected to be
	// skeleton-only) entries has its own link chowned, never its target —
	// see that function's doc comment (init_setuid_linux.go /
	// init_setuid_other.go) for the per-platform mechanism, the
	// hardlinked-regular-file guard, and why they differ.
	uid := mustAtoi(newUID)
	gid := mustAtoi(newGID)
	homeFd, homeErr := unix.Open(homeDir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	switch {
	case homeErr != nil && requirePrivilegeDrop:
		return fmt.Errorf("%s: refusing to chown (not a plain directory, or a symlink): %w", homeDir, homeErr)
	case homeErr != nil:
		log.Warn("%s is a symlink or not a plain directory; skipping ownership chown pass: %v", homeDir, homeErr)
	default:
		homeDirFile := os.NewFile(uintptr(homeFd), homeDir)
		defer func() { _ = homeDirFile.Close() }()

		if err := directSetUIDAtChownAt(int(homeDirFile.Fd()), ".", uid, gid, 0); err != nil {
			log.Debug("Failed to chown home directory %s: %v", homeDir, err)
		}
		names, err := homeDirFile.Readdirnames(-1)
		if err == nil {
			for _, name := range names {
				chownHomeEntryNoFollow(int(homeDirFile.Fd()), homeDir, name, uid, gid, requirePrivilegeDrop)
			}
		}
	}

	// Only now — after every side effect above has run unconditionally —
	// report whether there was anything to rewrite: substrate's
	// requirePrivilegeDrop=true caller fails closed on this, every other
	// caller absorbs it (see errPasswdEntryNotRewritten's own doc comment).
	if !hasEntry {
		return fmt.Errorf("%s: %w", passwdPath, errPasswdEntryNotRewritten)
	}
	return nil
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// passwdEntryExists reports whether path (an /etc/passwd-formatted file)
// has a line for username, matching the exact "username:x:" prefix the
// passwd sed substitution above anchors on — not just "username:", which a
// "scion:*:" or "scion:!:" line (a locked/disabled account, still a valid
// passwd entry) would also match while the sed itself matches nothing.
// Returns false (not an error) if the file can't be read, since that's
// just as much "nothing to rewrite" as the entry being absent. A TOCTOU
// window between this read and the sed -i below is negligible: only root
// in the actor writes these files, and only before the harness starts.
func passwdEntryExists(path, username string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	prefix := username + ":x:"
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// isUIDMapped checks whether uid is a valid container UID by reading
// /proc/self/uid_map. In a non-namespaced process the map covers the full
// 32-bit range so every UID is valid. In a rootless container only a small
// subset of UIDs are mapped; using an unmapped UID in chown or
// syscall.Credential causes EINVAL.
func isUIDMapped(uid int) bool {
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		// Cannot determine mapping; assume mapped (safe for rootful).
		return true
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		insideStart, err1 := strconv.Atoi(fields[0])
		count, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		if uid >= insideStart && uid < insideStart+count {
			return true
		}
	}
	return false
}

// errGitCloneWorkspacePrivilegeDropRequired is returned when
// gitCloneWorkspace's requirePrivilegeDrop guard trips: RequirePrivilegeDrop
// is set but uid/gid are not both usable to run git as the workload. A
// sentinel (rather than a bare fmt.Errorf) so a caller — or a test proving
// this guard actually fires, not just that some error came back — can
// check for it with errors.Is instead of matching on message text.
var errGitCloneWorkspacePrivilegeDropRequired = errors.New(
	"gitCloneWorkspace: privilege drop required but uid/gid were not both set; refusing to run git as root")

// resolveGitCheckoutWorkers returns the parallel checkout worker count
// passed via `git -c checkout.workers=<N>` when gitCloneWorkspace populates
// or switches branches (provision.DefaultGitCheckoutWorkers, overridden by
// provision.EnvGitCheckoutWorkers). Passing it via `-c` rather than
// `git config` keeps .git/config clean under pkg/util/git_config_policy.go.
func resolveGitCheckoutWorkers() int {
	raw := os.Getenv(provision.EnvGitCheckoutWorkers)
	n, ok := provision.ParseGitCheckoutWorkers(raw)
	if !ok {
		log.Warn("%s is not a valid integer in 0..%d (%q), defaulting to %d",
			provision.EnvGitCheckoutWorkers, provision.MaxGitCheckoutWorkers, raw, n)
	}
	return n
}

// gitCloneWorkspace clones a git repository into /workspace when SCION_GIT_CLONE_URL
// is set. This supports hub-first git projects where the repository must be cloned
// before the harness starts. When uid > 0, all git commands run as the specified
// user so that the resulting files are owned by the scion user rather than root.
// agentHome is the scion user's home directory, used to write the credential
// helper to the correct .gitconfig (not root's HOME).
// Returns nil if no clone URL is configured (non-git workspace).
//
// requirePrivilegeDrop is the caller's own opts.RequirePrivilegeDrop: when
// set, every git command below must run under configureGitCommand's
// Credential, never under this process's own (root) identity, so this
// refuses outright — before running any git command at all — if uid/gid do
// not both pass the same predicate configureGitCommand's Credential block
// uses, mirroring supervisor.Supervisor.Run's own ErrPrivilegeDropRequired.
// In practice RunInit's own requirePrivilegeDropOrFail already refuses to
// reach this code at all under those conditions, so this is
// belt-and-suspenders against a future caller that calls it directly.
func gitCloneWorkspace(uid, gid int, agentHome string, requirePrivilegeDrop bool) error {
	return gitCloneWorkspaceWithPolicy(uid, gid, agentHome, requirePrivilegeDrop, initenv.Policy{})
}

// gitCloneDegradedNote holds a user-facing note set when
// gitCloneWorkspaceWithPolicy degrades gracefully in a shell execution
// container (e.g., private repository clone failed for lack of credentials).
// Reset on each call to gitCloneWorkspaceWithPolicy and read by
// writeExecContainerMOTD so the note is shown in the container MOTD.
var gitCloneDegradedNote atomic.Pointer[string]

func setGitCloneDegradedNote(note string) {
	if note == "" {
		gitCloneDegradedNote.Store(nil)
		return
	}
	gitCloneDegradedNote.Store(&note)
}

func getGitCloneDegradedNote() string {
	if p := gitCloneDegradedNote.Load(); p != nil {
		return *p
	}
	return ""
}

const shellCloneDegradedMOTDNote = "NOTE: Repo clone skipped (auth required; origin is set).\n  Run: gh auth login   then   git fetch / git pull"

// isPartialCloneFilterUnsupported reports whether git fetch stderr indicates
// that the remote server rejected or does not support --filter=blob:none
// (for example uploadpack.allowFilter=false or an older git server).
func isPartialCloneFilterUnsupported(stderr string) bool {
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "filter") {
		return false
	}
	return strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "not recognized") ||
		strings.Contains(lower, "filtering not") ||
		strings.Contains(lower, "does not support") ||
		strings.Contains(lower, "unsupported")
}

// isShellCloneCredentialFailure reports whether git fetch stderr in a shell
// execution container indicates the repository could not be cloned due to
// missing or rejected credentials (including 404/Repository not found and
// permission denied when no credentials were supplied, since private repos
// often hide existence from unauthenticated requests).
func isShellCloneCredentialFailure(sanitizedStderr string, hasCredentials bool) bool {
	if isAuthError(sanitizedStderr) {
		return true
	}
	if !hasCredentials {
		if util.ClassifyGitError(sanitizedStderr).Kind == util.GitErrNotFound {
			return true
		}
		if strings.Contains(strings.ToLower(sanitizedStderr), "permission denied") {
			return true
		}
	}
	return false
}

func gitCloneWorkspaceWithPolicy(uid, gid int, agentHome string, requirePrivilegeDrop bool, policy initenv.Policy) (retErr error) {
	setGitCloneDegradedNote("")

	cloneURL := os.Getenv("SCION_GIT_CLONE_URL")
	if cloneURL == "" {
		return nil
	}
	if requirePrivilegeDrop && (uid <= 0 || gid <= 0) {
		return fmt.Errorf("gitCloneWorkspace: uid=%d gid=%d: %w", uid, gid, errGitCloneWorkspacePrivilegeDropRequired)
	}

	workspacePath := os.Getenv("SCION_WORKSPACE_PATH")
	if workspacePath == "" {
		workspacePath = "/workspace"
	}

	skipPopulatedWorkspace := func() error {
		log.Info("Workspace already populated, skipping git clone")
		// The agent's .gitconfig outlives the clone: bring its credential
		// helper to the current binding on every start, so a helper an
		// earlier version wrote (unscoped, or scoped to a remote the hub no
		// longer offers the token to) does not survive a restart.
		reconcileUID, reconcileGID := cloneUserIDs(uid, gid)
		offerToken := provision.CloneTokenAllowed(os.Getenv(api.EnvGitTokenRemote), normalizeCloneURL(cloneURL))
		setupGitCmd := func(cmd *exec.Cmd) { configureGitCommandWithPolicy(cmd, reconcileUID, reconcileGID, agentHome, policy) }
		return reconcileCloneCredentialHelper(filepath.Join(agentHome, ".gitconfig"), setupGitCmd, offerToken)
	}

	// Check if workspace already has content (stop/start scenario).
	// Ignore marker-only directories (e.g. .scion/) that may have been
	// written during provisioning — they don't indicate a real clone.
	empty, _, err := inspectEmptyWorkspace(workspacePath)
	if err != nil {
		return fmt.Errorf("failed to inspect workspace %s before git clone: %w", workspacePath, err)
	}
	if !empty {
		return skipPopulatedWorkspace()
	}

	sparsePaths, err := api.ParseSparsePathsEnv(os.Getenv(api.EnvGitSparsePaths))
	if err != nil {
		return fmt.Errorf("gitCloneWorkspace: %s: %w", api.EnvGitSparsePaths, err)
	}

	if _, err := resolveGitForInit("git"); err != nil {
		return fmt.Errorf("failed to resolve a trusted git binary for workspace clone: %w", err)
	}

	// When uid is 0 (broker running as root or no host UID configured), fall
	// back to the scion user so that cloned files are owned by the container
	// user rather than root.
	uid, gid = cloneUserIDs(uid, gid)

	currentEUID := os.Geteuid()
	ensureWorkspaceOwnership(workspacePath, uid, gid, currentEUID, os.Chown)

	token := policy.ResolveGitToken(os.Getenv)
	branch := os.Getenv("SCION_GIT_BRANCH")
	if branch == "" {
		branch = "main"
	}
	depthStr := os.Getenv("SCION_GIT_DEPTH")
	if depthStr == "" {
		depthStr = "1" // default: shallow clone
	}
	depth, err := strconv.Atoi(depthStr)
	if err != nil {
		log.Warn("SCION_GIT_DEPTH is not a valid integer (%q), defaulting to 1", depthStr)
		depth = 1
		depthStr = "1"
	}
	checkoutWorkersArg := fmt.Sprintf("checkout.workers=%d", resolveGitCheckoutWorkers())
	agentName := os.Getenv("SCION_AGENT_NAME")

	// Report cloning status to Hub
	normalizedURL := util.NormalizeGitRemote(cloneURL)
	if hubClient := hub.NewClient(); hubClient != nil && hubClient.IsConfigured() {
		hubCtx, hubCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = hubClient.UpdateStatus(hubCtx, hub.StatusUpdate{
			Phase:   state.PhaseCloning,
			Status:  string(state.PhaseCloning),
			Message: "Cloning repository",
			Metadata: map[string]string{
				"repository": normalizedURL,
				"branch":     branch,
			},
		})
		hubCancel()
	}

	// The remote URL carries no credential; the token is supplied to the fetch
	// through a run-time credential helper (initTokenCredentialHelper) that reads
	// GITHUB_TOKEN from the environment, so it is never in a git argv or .git/config.
	cloneURLNoCredential := normalizeCloneURL(cloneURL)

	// Check whether a staged project SSH key is bound to this clone URL.
	// If bound, use it exclusively (D11: never offer an HTTPS token on an SSH
	// URL); if unbound or absent, clone anonymously as before.
	var cloneSSHCommand string
	if idPath, khPath, sshRemote, ok := stagedGitSSHPaths(os.Getenv(stagedsecrets.GitSSHDirEnv)); ok {
		if sshRemote != "" && provision.CloneSSHKeyBound(sshRemote, cloneURLNoCredential) {
			cloneSSHCommand = buildInContainerGitSSHCommand(idPath, khPath)
		} else {
			log.Info("Staged project SSH git key is not bound to clone URL; cloning without SSH key")
		}
	}

	// The git token is offered to this clone only when its URL names the
	// project's recorded remote (api.EnvGitTokenRemote, which the broker relays
	// from the hub's project record): https, the same host and owner/repo
	// (provision.CloneTokenAllowed). A clone URL from a label naming any other
	// host or repository, or no recorded remote at all, gets no credential
	// helper, on the fetch or in the agent's .gitconfig.
	offerToken := cloneSSHCommand == "" && provision.CloneTokenAllowed(os.Getenv(api.EnvGitTokenRemote), cloneURLNoCredential)
	if !offerToken && cloneSSHCommand == "" {
		log.Warn("the clone URL does not name the project's recorded git remote; cloning without a git credential")
	}

	// Helpers to configure git commands with a from-scratch startup child
	// environment. GITHUB_TOKEN is passed only to authenticating commands
	// (fetch, ls-remote) when offerToken is true.
	var authExtra []string
	if offerToken && token != "" {
		authExtra = []string{"GITHUB_TOKEN=" + token}
	}
	setupGitCmd := func(cmd *exec.Cmd) {
		configureGitCommandWithPolicy(cmd, uid, gid, agentHome, policy)
	}
	setupAuthGitCmd := func(cmd *exec.Cmd) {
		configureGitCommandWithPolicy(cmd, uid, gid, agentHome, policy, authExtra...)
	}

	// Determine the agent feature branch name early so we can try cloning it.
	agentBranch := os.Getenv("SCION_AGENT_BRANCH")

	// Re-check workspace emptiness and snapshot pre-existing marker entries
	// right before `git init` (after the up-to-10s Hub UpdateStatus RPC) so
	// any entries created during the status call are caught before `git init`
	// or `cleanFailedCloneAttempt`. Because `git` runs as an external
	// subprocess across the fetch/checkout duration, an open directory handle
	// (such as os.OpenRoot) cannot lock the workspace across git's execution;
	// this check protects against already-populated workspaces on restart
	// rather than serializing concurrent external writers.
	empty, preExisting, err := inspectEmptyWorkspace(workspacePath)
	if err != nil {
		return fmt.Errorf("failed to inspect workspace %s before git clone: %w", workspacePath, err)
	}
	if !empty {
		return skipPopulatedWorkspace()
	}

	// Initialize the workspace as a git repo. We use git-init + git-fetch
	// instead of git-clone because the workspace directory may already
	// contain bind-mounted directories (e.g. .scion-volumes/) from the
	// container runtime, and git-clone refuses to work in a non-empty dir.
	initCmd, err := newInitGitCommand("init", workspacePath)
	if err != nil {
		return fmt.Errorf("git init failed: %w", err)
	}
	setupGitCmd(initCmd)
	if out, err := procreap.CombinedOutputManaged(initCmd); err != nil {
		return fmt.Errorf("git init failed: %s", sanitizeGitOutput(string(out), token))
	}

	// Clean up everything this attempt wrote if the clone fails after init,
	// not just .git/: this prevents a credential-bearing remote URL from
	// persisting in .git/config when a subsequent fetch or checkout step
	// errors out (miller79/scion#65), and it restores the workspace to a
	// cloneable state for a retry. The latter matters even when git itself
	// never actually failed — a step like `git checkout` can succeed and
	// populate the working tree, but still be reported as an error because
	// its exec.Cmd.Wait lost the exit status to sciontool init's PID-1
	// zombie reaper racing it for the same PID. Leaving those checked-out
	// files behind (with .git removed) would make a retry's
	// inspectEmptyWorkspace() check see a "populated" workspace and skip
	// cloning into it entirely.
	defer func() {
		if retErr != nil {
			cleanFailedCloneAttempt(workspacePath, preExisting)
		}
	}()

	remoteCmd, err := newInitGitCommand("-C", workspacePath, "remote", "add", "origin", cloneURLNoCredential)
	if err != nil {
		return fmt.Errorf("git remote add failed: %w", err)
	}
	setupGitCmd(remoteCmd)
	if out, err := procreap.CombinedOutputManaged(remoteCmd); err != nil {
		return fmt.Errorf("git remote add failed: %s", sanitizeGitOutput(string(out), token))
	}

	if len(sparsePaths) > 0 {
		// Configure cone-mode sparse checkout before fetch/checkout so excluded
		// directories are never materialized and partial-clone blob fetches are
		// limited to the requested cone paths (plus root files per cone mode).
		// "--" terminates options so validated paths can never be parsed as flags.
		sparseArgs := append([]string{"-C", workspacePath, "sparse-checkout", "set", "--cone", "--"}, sparsePaths...)
		sparseCmd, err := newInitGitCommand(sparseArgs...)
		if err != nil {
			return fmt.Errorf("git sparse-checkout set failed: %w", err)
		}
		setupGitCmd(sparseCmd)
		if out, err := procreap.CombinedOutputManaged(sparseCmd); err != nil {
			return fmt.Errorf("git sparse-checkout set failed: %s", sanitizeGitOutput(string(out), token))
		}
	}

	appendAuthConfigArgs := func(args []string) []string {
		if cloneSSHCommand != "" {
			return append(args, "-c", "core.sshCommand="+cloneSSHCommand)
		}
		if offerToken {
			return append(args, "-c", scopedCredentialConfigArg(cloneURL))
		}
		return args
	}

	// useBlobFilter tracks whether to request --filter=blob:none on fetches.
	// If the remote server rejects partial-clone filters, we log a warning,
	// flip this to false, and retry without the filter while keeping cone-mode
	// sparse-checkout active on the working tree.
	useBlobFilter := len(sparsePaths) > 0

	// runFetch executes a single git fetch of branchToFetch from origin.
	runFetch := func(branchToFetch string, withDepth, withFilter bool) (string, bool) {
		// -c credential.<scheme>://<host>.helper=<run-time env-expansion helper>:
		// the helper is scoped to the clone URL's host, and the token is read from
		// GITHUB_TOKEN by the helper, never passed on the fetch argv. Installed
		// only when offerToken.
		fetchArgs := appendAuthConfigArgs(nil)
		fetchArgs = append(fetchArgs, "-C", workspacePath, "fetch")
		if withDepth && depth > 0 {
			fetchArgs = append(fetchArgs, "--depth", depthStr)
		}
		if withFilter {
			fetchArgs = append(fetchArgs, "--filter=blob:none")
		}
		// "--" terminates fetch options so a branch name cannot be parsed as a flag.
		fetchArgs = append(fetchArgs, "--", "origin", branchToFetch)
		fetchCmd, rerr := newInitGitCommand(fetchArgs...)
		if rerr != nil {
			return fmt.Sprintf("failed to resolve a trusted git binary: %v", rerr), false
		}
		setupAuthGitCmd(fetchCmd)
		var stderr bytes.Buffer
		fetchCmd.Stderr = &stderr
		if err := procreap.RunManaged(fetchCmd); err != nil {
			return sanitizeGitOutput(stderr.String(), token), false
		}
		return "", true
	}

	// fetchBranch attempts to fetch a single branch from origin.
	// When depth > 0, a shallow fetch is performed; depth 0 means full clone (no --depth flag).
	// When useBlobFilter is true, --filter=blob:none requests a blobless partial clone,
	// falling back to a non-filtered fetch if the remote rejects partial-clone filters.
	// Returns sanitized stderr and whether the fetch succeeded.
	fetchBranch := func(branchToFetch string) (string, bool) {
		errOut, ok := runFetch(branchToFetch, true, useBlobFilter)
		if !ok && useBlobFilter && isPartialCloneFilterUnsupported(errOut) {
			log.Warn("Remote rejected --filter=blob:none (%s); retrying fetch without partial-clone filter (sparse-checkout cone still applied)", strings.TrimSpace(errOut))
			useBlobFilter = false
			return runFetch(branchToFetch, true, false)
		}
		return errOut, ok
	}

	shellExec := isShellExecContainer(os.Getenv)
	hasCloneCredentials := cloneSSHCommand != "" || (offerToken && token != "")
	degradeShellClone := func(errOutput string) error {
		log.Warn("Git clone skipped in shell execution container (%s): %s. Initialized empty git repo at %s with remote 'origin' set to %s. Run 'gh auth login' inside the container, then 'git fetch' / 'git pull'.",
			normalizedURL, strings.TrimSpace(errOutput), workspacePath, cloneURLNoCredential)
		setGitCloneDegradedNote(shellCloneDegradedMOTDNote)
		if err := reconcileCloneCredentialHelper(filepath.Join(agentHome, ".gitconfig"), setupGitCmd, offerToken); err != nil {
			log.Warn("Failed to reconcile git credential helper after degraded clone: %v", err)
		}
		return nil
	}

	// Fetch strategy: if an agent branch is specified, try fetching that
	// branch first (it may already exist on origin). If that fails, fall
	// back to fetching the default branch (usually main).
	clonedBranch := ""
	if agentBranch != "" && agentBranch != branch {
		log.Info("Attempting to fetch repository %s (branch: %s, depth: %s)", normalizedURL, agentBranch, depthStr)
		errOutput, ok := fetchBranch(agentBranch)
		if ok {
			clonedBranch = agentBranch
			log.Info("Successfully fetched agent branch %s from origin", agentBranch)
		} else {
			if shellExec && isShellCloneCredentialFailure(errOutput, hasCloneCredentials) {
				return degradeShellClone(errOutput)
			}
			if isAuthError(errOutput) {
				return formatCloneErrorForURL(errOutput, cloneURLNoCredential, token)
			}
			log.Info("Agent branch %s not found on origin, falling back to %s", agentBranch, branch)
		}
	}

	if clonedBranch == "" {
		log.Info("Fetching repository %s (branch: %s, depth: %s)", normalizedURL, branch, depthStr)
		errOutput, ok := fetchBranch(branch)
		if ok {
			clonedBranch = branch
		} else if shellExec && isShellCloneCredentialFailure(errOutput, hasCloneCredentials) {
			return degradeShellClone(errOutput)
		} else if isAuthError(errOutput) {
			return formatCloneErrorForURL(errOutput, cloneURLNoCredential, token)
		} else {
			// The configured branch doesn't exist. Try to detect the
			// remote's default branch via ls-remote and fetch that instead.
			log.Info("Branch %s not found, detecting default branch from remote", branch)
			detected := detectDefaultBranchWithSSH(workspacePath, cloneSSHCommand, setupAuthGitCmd)
			if detected != "" && detected != branch {
				log.Info("Detected default branch: %s", detected)
				errOutput2, ok2 := fetchBranch(detected)
				if ok2 {
					clonedBranch = detected
				} else {
					if shellExec && isShellCloneCredentialFailure(errOutput2, hasCloneCredentials) {
						return degradeShellClone(errOutput2)
					}
					return formatCloneErrorForURL(errOutput2, cloneURLNoCredential, token)
				}
			} else {
				if shellExec && isShellCloneCredentialFailure(errOutput, hasCloneCredentials) {
					return degradeShellClone(errOutput)
				}
				return formatCloneErrorForURL(errOutput, cloneURLNoCredential, token)
			}
		}
	}

	// Check out the fetched branch to populate the working tree.
	// With sparsePaths (blobless partial clone), checkout lazily fetches blobs
	// for the cone paths from origin, so it needs the same scoped auth config.
	var checkoutArgs []string
	if len(sparsePaths) > 0 {
		checkoutArgs = appendAuthConfigArgs(checkoutArgs)
	}
	checkoutArgs = append(checkoutArgs, "-c", checkoutWorkersArg, "-C", workspacePath, "checkout", "-b", clonedBranch, "origin/"+clonedBranch)
	coCmd, err := newInitGitCommand(checkoutArgs...)
	if err != nil {
		return fmt.Errorf("git checkout failed: %w", err)
	}
	if len(sparsePaths) > 0 {
		setupAuthGitCmd(coCmd)
	} else {
		setupGitCmd(coCmd)
	}
	if out, err := procreap.CombinedOutputManaged(coCmd); err != nil {
		return fmt.Errorf("git checkout failed: %s", sanitizeGitOutput(string(out), token))
	}

	// Pin origin to the credential-free URL (defensive; the remote never carried a
	// credential, and ongoing auth is the credential helper configured below).
	sanitizeCmd, err := newInitGitCommand("-C", workspacePath, "remote", "set-url", "origin", normalizeCloneURL(cloneURL))
	if err != nil {
		log.Error("Failed to resolve git for remote URL sanitization: %v", err)
	} else {
		setupGitCmd(sanitizeCmd)
		if out, err := procreap.CombinedOutputManaged(sanitizeCmd); err != nil {
			log.Error("Failed to sanitize remote URL: %s %v", string(out), err)
		}
	}

	// Configure credential helper in the agent user's $HOME/.gitconfig (not
	// the workspace .git/config). This keeps credentials out of the workspace,
	// matching the pattern used by shared-workspace projects. We use the
	// resolved agentHome rather than os.Getenv("HOME") because init runs as
	// root (HOME=/root) but the harness runs as the scion user.
	gitconfigPath := filepath.Join(agentHome, ".gitconfig")

	// The helper is scoped to the recorded remote's host and written only
	// when offerToken; see reconcileCloneCredentialHelper, which also runs on
	// every later start of this workspace.
	if err := reconcileCloneCredentialHelper(gitconfigPath, setupGitCmd, offerToken); err != nil {
		return err
	}

	// Resolve the agent feature branch name.
	// Priority: SCION_AGENT_BRANCH env var (read earlier) > default "scion/<agentName>"
	branchName := agentBranch
	if branchName == "" {
		branchName = "scion/" + agentName
	}

	// If we already cloned the agent branch directly, we're on it — skip checkout.
	// Otherwise, try to check out the branch locally, fetch from origin, or create it.
	if clonedBranch != branchName {
		checked := false

		// 1. Try local checkout (works if branch matches the cloned branch).
		// With sparsePaths (blobless partial clone), checkout may trigger a
		// promisor lazy blob fetch against origin, so carry scoped auth config.
		var localCheckoutArgs []string
		if len(sparsePaths) > 0 {
			localCheckoutArgs = appendAuthConfigArgs(localCheckoutArgs)
		}
		localCheckoutArgs = append(localCheckoutArgs, "-c", checkoutWorkersArg, "-C", workspacePath, "checkout", branchName)
		checkoutCmd, err := newInitGitCommand(localCheckoutArgs...)
		if err == nil {
			if len(sparsePaths) > 0 {
				setupAuthGitCmd(checkoutCmd)
			} else {
				setupGitCmd(checkoutCmd)
			}
			if err := procreap.RunManaged(checkoutCmd); err == nil {
				checked = true
			}
		}

		// 2. Try fetching the branch from origin (shallow clone may not have it)
		if !checked {
			errOut, ok := runFetch(branchName, false, useBlobFilter)
			if !ok && useBlobFilter && isPartialCloneFilterUnsupported(errOut) {
				log.Warn("Remote rejected --filter=blob:none fetching %s (%s); retrying without partial-clone filter", branchName, strings.TrimSpace(errOut))
				useBlobFilter = false
				_, ok = runFetch(branchName, false, false)
			}
			if ok {
				// Branch exists on remote — check it out tracking origin
				var trackArgs []string
				if len(sparsePaths) > 0 {
					trackArgs = appendAuthConfigArgs(trackArgs)
				}
				trackArgs = append(trackArgs, "-c", checkoutWorkersArg, "-C", workspacePath, "checkout", "-b", branchName, "origin/"+branchName)
				trackCmd, err := newInitGitCommand(trackArgs...)
				if err == nil {
					if len(sparsePaths) > 0 {
						setupAuthGitCmd(trackCmd)
					} else {
						setupGitCmd(trackCmd)
					}
					if err := procreap.RunManaged(trackCmd); err == nil {
						checked = true
					}
				}
			}
		}

		// 3. Branch doesn't exist anywhere — create it
		if !checked {
			createCmd, err := newInitGitCommand("-c", checkoutWorkersArg, "-C", workspacePath, "checkout", "-b", branchName)
			if err != nil {
				return fmt.Errorf("failed to create branch %s: %w", branchName, err)
			}
			setupGitCmd(createCmd)
			if err := procreap.RunManaged(createCmd); err != nil {
				return fmt.Errorf("failed to create branch %s: %w", branchName, err)
			}
		}
	}

	log.Info("Git clone complete: %s on branch %s", normalizedURL, branchName)
	return nil
}

// isRootOwned is chownTreeRootOwned's default shouldChown filter: only
// entries whose current owning uid is 0 (root) are eligible.
func isRootOwned(entryUID uint32) bool { return entryUID == 0 }

// chownTreeRootOwnedFilter is chownTreeRootOwned's shouldChown call site as
// a package var, so a test can simulate "every entry looks root-owned" (and
// later "no entry does, because a real chown(2) already fixed them") without
// needing the test process to actually own root-owned files or hold
// CAP_CHOWN itself — the real chown(2) calls chownTreeRootOwned issues
// still run for real underneath. Production code always leaves this at its
// default, isRootOwned.
var chownTreeRootOwnedFilter = isRootOwned

// chownTreeRootOwned recursively chowns entries owned by root (UID 0) to
// the specified uid:gid; entries already owned by anyone else are left
// alone. It is called after pre-start hooks to fix up files created by
// provisioners running as root, which would otherwise be undeletable by the
// non-root broker, and — for substrate specifically — by fixupRootfsForScion.
// Returns the number of entries the walk visited in total
// and the number actually rechowned. A missing root (e.g. no /workspace) is
// a silent no-op — nil, 0, 0 — on both branches below.
//
// requirePrivilegeDrop is the caller's own opts.RequirePrivilegeDrop. The
// call from postPreStartOwnershipFixup runs on every runtime whenever the
// calling process is root, not just an enforced one, while sidecar
// services/pre-start-spawned processes may already be alive — but only an
// enforced caller has an actual, less-privileged workload user on the other
// side of that boundary to defend against, and only an enforced caller has
// an ancestor-path symlink threat model where a workload process can plant
// one. A legitimate unenforced setup can symlink an ancestor of $HOME or
// /workspace (e.g. from a bind-mounted host path), and refusing that would
// break it. So:
//   - requirePrivilegeDrop == false: the historical filepath.WalkDir +
//     os.Lchown(path) walk, unconditionally chowning the root filter admits
//     — this is byte-identical to the pre-existing behaviour, ancestor
//     symlinks and all.
//   - requirePrivilegeDrop == true: fsutil.CheckRoot refuses root outright
//     on its own path/name alone when it is a known critical system path or
//     looks like a filesystem root by content; fsutil.CheckMountSource
//     additionally refuses root when it is itself a mount point whose bind
//     source names a critical system directory (see that function's doc
//     comment for exactly what it does and does not detect). Checking
//     CheckRoot first means an already-invalid root is never checked
//     against the mount table at all. Then dirfd.ChownTreeNoFollow, the
//     same openat(O_NOFOLLOW) fd-relative walk supervisor.chownRecursive
//     uses, with its hard-link guard enabled — never a full-path os.Lchown,
//     which re-resolves every intermediate component on every call and can
//     be redirected by a symlink a scion-uid process swaps into one of them
//     mid-walk.
func chownTreeRootOwned(root string, uid, gid int, requirePrivilegeDrop bool) (walked, changed int, err error) {
	if !requirePrivilegeDrop {
		return chownTreeRootOwnedPathBased(root, uid, gid)
	}
	if err := fsutil.CheckRoot(root); err != nil {
		return 0, 0, err
	}
	if err := checkMountSource(root); err != nil {
		return 0, 0, err
	}
	// dirfd.ChownTreeNoFollow's own doc comment: only an error opening or
	// stat'ing root itself comes back as its own returned error; every
	// per-entry problem goes through onErr instead, so the walk always
	// completes and reports its full counts even when individual entries
	// fail. A real per-entry failure must still be reported here, not just
	// logged, so this collects every non-hard-link-guard error onErr sees
	// and joins them into the result below -- deciding from the root-only
	// err returned above first (never a joined error, so errors.Is on it
	// can never be satisfied by an unrelated entry also matching
	// os.ErrNotExist and masking a real failure alongside it) before even
	// looking at the collected per-entry errors.
	var entryErrs []error
	walked, changed, err = dirfd.ChownTreeNoFollow(root, uid, gid, chownTreeRootOwnedFilter, true, func(name string, cerr error) {
		if errors.Is(cerr, dirfd.ErrHardlinkedRegularFile) {
			log.Info("chownTreeRootOwned: WARN: skipping %s: %v", name, cerr)
			return
		}
		log.Error("chownTreeRootOwned: failed to chown %s: %v", name, cerr)
		// dirfd.ChownTreeNoFollow's onErr receives a bare errno-style error
		// with no path or name embedded (unlike the historical
		// filepath.WalkDir-based errors this replaces) -- wrap it with name
		// here, once, so an aggregate of several per-entry failures still
		// says which entries they came from instead of repeating the same
		// unattributed message once per failure.
		entryErrs = append(entryErrs, fmt.Errorf("%s: %w", name, cerr))
	})
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return walked, changed, err
	}
	if len(entryErrs) > 0 {
		return walked, changed, errors.Join(entryErrs...)
	}
	return walked, changed, nil
}

// chownTreeRootOwnedPathBased is chownTreeRootOwned's path-based
// implementation, used whenever requirePrivilegeDrop is false, for every
// caller including substrate's own fixupRootfsForScion: it walks with
// filepath.WalkDir and chowns each admitted entry with os.Lchown, reading
// ownership directly off info.Sys().(*syscall.Stat_t). Neither WalkDir nor
// Lchown follows a symlink AT the leaf, but both re-resolve every path
// component above the leaf on every call, so this is not used where
// requirePrivilegeDrop is true.
func chownTreeRootOwnedPathBased(root string, uid, gid int) (walked, changed int, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			// Skip permission errors on walk (e.g., lost+found).
			return nil
		}
		walked++
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !chownTreeRootOwnedFilter(stat.Uid) {
			return nil
		}
		if chErr := os.Lchown(path, uid, gid); chErr != nil {
			log.Error("chownTreeRootOwned: failed to chown %s: %v", path, chErr)
			return nil
		}
		changed++
		return nil
	})
	return walked, changed, err
}

// checkMountSource is fsutil.CheckMountSource, held behind a package
// variable so a test can stub it (to prove chownTreeRootOwned actually
// calls it) without needing a real mount to exercise. The production value
// is fixed; only tests reassign it, and always restore it afterward.
var checkMountSource = fsutil.CheckMountSource

func ensureWorkspaceOwnership(workspacePath string, uid, gid, currentEUID int, chown func(string, int, int) error) {
	// Only root can successfully chown a mounted workspace. In restricted
	// Kubernetes pods the init process may already be running as the scion
	// user, so attempting chown here just adds noise before git init.
	if uid <= 0 {
		return
	}
	if currentEUID != 0 {
		log.Info("Skipping workspace chown for %s; running as non-root UID=%d", workspacePath, currentEUID)
		return
	}
	if err := chown(workspacePath, uid, gid); err != nil {
		log.Error("Failed to chown workspace to UID=%d GID=%d: %v", uid, gid, err)
	}
}

// resolveIsSharedGitWorkspace returns true when the agent is in a shared-plain
// git workspace and should configure git credentials accordingly.
//
// SCION_WORKSPACE_MODE and SCION_WORKSPACE_GIT are the only inputs. When
// SCION_WORKSPACE_MODE is absent (for example, a broker that predates it), the
// workspace is not treated as a shared git workspace. The legacy
// SCION_SHARED_WORKSPACE var was removed (ptone/scion#575) and is ignored.
func resolveIsSharedGitWorkspace() bool {
	return os.Getenv("SCION_WORKSPACE_MODE") == "shared-plain" &&
		util.ParseBoolEnv("SCION_WORKSPACE_GIT", false)
}

// errSharedWorkspaceGitPrivilegeDropRequired is returned when
// RequirePrivilegeDrop is set but uid/gid are not both usable to run git as
// the workload, so an enforced runtime with no real workload identity to
// drop to never runs git config as root. gitCloneWorkspace has no
// equivalent guard of its own: it never receives RequirePrivilegeDrop at
// all, and falls back to the "scion" system user itself whenever uid is 0.
var errSharedWorkspaceGitPrivilegeDropRequired = errors.New(
	"configureSharedWorkspaceGit: privilege drop required but uid/gid were not both set; refusing to run git as root")

// configureSharedWorkspaceGit sets up git credentials for shared-workspace
// (git-workspace hybrid) projects. The workspace is a pre-cloned git repo
// shared by all agents; each agent gets its own credential helper in
// $HOME/.gitconfig so credentials don't pollute the shared workspace.
//
// When uid/gid are both usable, every `git config --file <gitconfigPath>`
// call below runs AS the workload, via configureGitCommand's
// SysProcAttr.Credential: git itself reads and rewrites gitconfigPath under
// the same identity that already owns agentHome and everything in it. A
// symlink at .gitconfig (the layout a dotfile manager such as chezmoi,
// stow, or dotbot commonly produces, or one pointed at a file outside
// agentHome entirely) is then exactly as safe — or unsafe — as if the
// workload had run `git config` itself: git writes through it in place, so
// the symlink survives, and if it targets something the workload identity
// cannot write (e.g. a root-owned file), the write fails with an ordinary
// permission error, leaving that target untouched. A planted symlink
// therefore gives the workload nothing it could not do by running git
// itself.
//
// When RequirePrivilegeDrop is set but uid/gid are not both usable, this
// refuses outright (errSharedWorkspaceGitPrivilegeDropRequired) rather than
// running git config as root against a directory the workload controls.
//
// Otherwise (rootless, where PID 1 already IS the workload's own uid with
// no separate root identity to protect against, or an unenforced runtime
// with no host UID configured at all) there is no workload identity
// distinct from the one already running this code, so git config runs
// directly against gitconfigPath under this process's own identity, no
// Credential override.
//
// Independently of which identity case above applies, gitconfigPath is
// stat'd (never opened) before every run: a FIFO planted there would make
// git's own open block forever with no writer, hanging RunInit, and stat —
// unlike open — never blocks on one. A hung startup is a concrete,
// self-contained failure mode any of those cases can hit, not a
// symlink-specific privilege question the uid separation above already
// answers.
func configureSharedWorkspaceGit(agentHome string, uid, gid int, requirePrivilegeDrop bool) error {
	return configureSharedWorkspaceGitWithPolicy(agentHome, uid, gid, requirePrivilegeDrop, initenv.Policy{})
}

func configureSharedWorkspaceGitWithPolicy(agentHome string, uid, gid int, requirePrivilegeDrop bool, policy initenv.Policy) error {
	log.Info("Configuring git credentials for shared workspace")

	gitconfigPath := filepath.Join(agentHome, ".gitconfig")

	if fi, err := os.Stat(gitconfigPath); err == nil && !fi.Mode().IsRegular() {
		log.Warn("Refusing existing %s: not a regular file (mode %v); leaving it untouched and skipping shared-workspace git configuration.", gitconfigPath, fi.Mode())
		return nil
	}

	// This switch deliberately follows the supervisor's own privilege-drop
	// decision (the Credential block in supervisor.Supervisor.Run: drop only
	// when UID > 0 && GID > 0, refuse with ErrPrivilegeDropRequired when
	// RequirePrivilegeDrop is set and it cannot drop), because the
	// harness that later reads this .gitconfig runs under exactly that
	// identity. A uid>0 with gid==0 in unenforced mode is therefore NOT a
	// distinct workload: the supervisor skips the drop, the harness runs as
	// this process (root), and root writing its own credential.helper and
	// identity here is what lets it push. Skipping the write in that case
	// would protect nothing and break git for the harness. See
	// TestConfigureSharedWorkspaceGit_FollowsSupervisorDropDecision.
	var configureCmd func(cmd *exec.Cmd)
	switch {
	case suppgroups.ShouldDropPrivileges(uid, gid):
		configureCmd = func(cmd *exec.Cmd) { configureGitCommandWithPolicy(cmd, uid, gid, agentHome, policy) }
	case requirePrivilegeDrop:
		return errSharedWorkspaceGitPrivilegeDropRequired
	default:
		configureCmd = func(cmd *exec.Cmd) { cmd.Env = policy.StartupChildEnv("/root") }
	}

	// gitConfig runs `git config --file gitconfigPath args...` and returns its
	// failure, after logging it. With absentOK, a run that exits 5
	// (`--unset-all` of a key that is not set) is not a failure.
	gitConfig := func(absentOK bool, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd, rerr := newInitGitCommandContext(ctx, append([]string{"config", "--file", gitconfigPath}, args...)...)
		if rerr != nil {
			log.Error("Failed to resolve a trusted git binary: %v", rerr)
			if gitConfigFailureHook != nil {
				gitConfigFailureHook(args, rerr)
			}
			return rerr
		}
		configureCmd(cmd)
		if out, cerr := procreap.CombinedOutputManaged(cmd); cerr != nil {
			var exitErr *exec.ExitError
			if absentOK && errors.As(cerr, &exitErr) && exitErr.ExitCode() == 5 {
				return nil
			}
			log.Error("Failed to run git config %v: %s %v", args, string(out), cerr)
			if gitConfigFailureHook != nil {
				gitConfigFailureHook(args, cerr)
			}
			return cerr
		}
		return nil
	}
	runGitConfig := func(args ...string) { _ = gitConfig(false, args...) }

	// Configure credential helper using sciontool's credential-helper command,
	// which handles both GITHUB_TOKEN env var and GitHub App token refresh.
	var credentialHelper string
	if hub.IsGitHubAppEnabled() {
		// Use sciontool credential-helper for GitHub App token refresh
		credentialHelper = "!sciontool credential-helper"
	} else {
		// Simple credential helper using GITHUB_TOKEN env var
		credentialHelper = provision.GitTokenCredentialHelper
	}
	// The helper is scoped to the host of the project's recorded git remote
	// (api.EnvGitTokenRemote, which the broker relays from the hub's project
	// record): credential.https://<host>.helper. It is never scoped to the
	// clone-url label or the shared workspace's own origin, which agents can
	// write.
	//
	// Three-case skew-safe reconciliation (ptone/scion#6858):
	//   1. Valid scoped remote: strip unscoped and stale Scion helpers, write
	//      scoped helper + useHttpPath=true.
	//   2. Capable broker (or non-empty invalid remote) with no valid scope:
	//      fail closed — strip unscoped and Scion helpers, log WARN, record
	//      startup warning.
	//   3. Older broker (!git-token-remote) with unset SCION_GIT_TOKEN_REMOTE:
	//      non-destructive fallback — preserve existing git credential helpers,
	//      log WARN, record startup warning.
	brokerSupportsGitTokenRemote := api.HasEnvCapability(os.Getenv(api.EnvBrokerCapabilities), api.BrokerImageCapGitTokenRemote)
	tokenRemote := os.Getenv(api.EnvGitTokenRemote)
	scope, scoped := provision.TokenRemoteCredentialScope(tokenRemote)

	if !brokerSupportsGitTokenRemote && tokenRemote == "" {
		log.Warn(startupWarnGitCredPreserved)
		recordInitStartupWarning(startupWarnGitCredPreserved)
	} else {
		// A failed removal fails closed, as gitCloneWorkspace does: no helper
		// is written and the error is returned, because the unscoped helper
		// would still offer the token to every host.
		if err := gitConfig(true, "--unset-all", "credential.helper"); err != nil {
			return fmt.Errorf("failed to remove an unscoped git credential helper: %w", err)
		}
		// Strip stale Scion-managed scoped helpers.
		listCtx, listCancel := context.WithTimeout(context.Background(), 10*time.Second)
		listCmd, listErr := newInitGitCommandContext(listCtx, "config", "--file", gitconfigPath, "--null", "--get-regexp", `^credential\..+\.helper$`)
		if listErr != nil {
			listCancel()
			return fmt.Errorf("failed to resolve a trusted git binary: %w", listErr)
		}
		configureCmd(listCmd)
		out, outErr := procreap.OutputManaged(listCmd)
		listCancel()
		if outErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(outErr, &exitErr) || exitErr.ExitCode() != 1 {
				return fmt.Errorf("failed to list git credential helpers: %w", outErr)
			}
			out = nil
		}
		ours := []string{"!sciontool credential-helper", provision.GitTokenCredentialHelper}
		for _, entry := range strings.Split(string(out), "\x00") {
			key, value, ok := strings.Cut(entry, "\n")
			if !ok || !slices.Contains(ours, value) {
				continue
			}
			if err := gitConfig(true, "--unset-all", "--fixed-value", key, value); err != nil {
				return fmt.Errorf("failed to remove a scoped git credential helper: %w", err)
			}
			if usePathPrefix, trimmed := strings.CutSuffix(key, ".helper"); trimmed {
				if err := gitConfig(true, "--unset-all", usePathPrefix+".useHttpPath"); err != nil {
					return fmt.Errorf("failed to remove a scoped git credential useHttpPath: %w", err)
				}
			}
		}

		if scoped {
			runGitConfig("--replace-all", "credential."+scope+".helper", credentialHelper)
			runGitConfig("--replace-all", "credential."+scope+".useHttpPath", "true")
			log.Info("Configured scoped git credential helper for shared workspace (scope=%s)", scope)
		} else {
			log.Warn(startupWarnGitCredCleared)
			recordInitStartupWarning(startupWarnGitCredCleared)
		}
	}

	return nil
}

// gitConfigFailureHook is a test-only seam: production never assigns it, so
// it stays nil and configureSharedWorkspaceGit's runGitConfig only logs a
// failed `git config` call, as before. Tests set it to observe failures that
// runGitConfig otherwise has no way to report (it has no error return). It
// may be called from concurrent configureSharedWorkspaceGit calls, so a
// test's hook must be safe for concurrent use.
var gitConfigFailureHook func(args []string, err error)

// configureGitCommandGetuid is a test-only seam: production never reassigns
// it. Tests stub it to 0 to reach configureGitCommand's root-init branch
// without running as root.
var configureGitCommandGetuid = os.Getuid

// configureGitCommand points cmd's environment and (when this process is
// root and uid/gid name someone else) its Credential at the workload
// identity. It has no opinion on RequirePrivilegeDrop: a caller that needs
// to refuse outright when uid/gid<=0 must do so itself before calling this
// (see configureSharedWorkspaceGit's own guard) — this helper only ever
// sets Credential when it can, it never enforces that one was required.
// gitCloneWorkspace, this function's other caller, has no such guard: it
// never receives RequirePrivilegeDrop at all.
func configureGitCommand(cmd *exec.Cmd, uid, gid int) {
	configureGitCommandWithPolicy(cmd, uid, gid, "", initenv.Policy{})
}

func configureGitCommandWithPolicy(cmd *exec.Cmd, uid, gid int, agentHome string, policy initenv.Policy, extra ...string) {
	home := "/root"
	if uid > 0 && agentHome != "" {
		home = agentHome
	}
	cmd.Env = policy.StartupChildEnv(home, extra...)
	if !suppgroups.ShouldDropPrivileges(uid, gid) {
		return
	}

	currentUID := configureGitCommandGetuid()
	currentGID := os.Getgid()
	if currentUID == uid && currentGID == gid {
		return
	}
	if currentUID != 0 {
		return
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: uint32(uid),
			Gid: uint32(gid),
		},
	}
}

// isAuthError returns true if the git stderr output indicates an authentication
// or authorization failure (as opposed to a branch-not-found or network error).
func isAuthError(sanitizedStderr string) bool {
	return util.ClassifyGitError(sanitizedStderr).Kind == util.GitErrAuth
}

// formatCloneError builds a descriptive error from sanitized git stderr.
// Also includes host-aware user-facing guidance from the error classification.
func formatCloneError(sanitizedStderr, token string) error {
	return formatCloneErrorForURL(sanitizedStderr, "", token)
}

// formatCloneErrorForURL builds a descriptive error from sanitized git stderr
// and the clone URL being fetched so guidance names the actual remote host.
func formatCloneErrorForURL(sanitizedStderr, cloneURL, token string) error {
	gitErr := util.ClassifyGitErrorForURL(sanitizedStderr, cloneURL)
	if token == "" {
		return fmt.Errorf("git clone failed (%s): %s", gitErr.NoTokenGuidance(), sanitizedStderr)
	}
	if guidance := gitErr.UserGuidance(); guidance != "" {
		return fmt.Errorf("git clone failed (%s): %s", guidance, sanitizedStderr)
	}
	return fmt.Errorf("git clone failed (unclassified error): %s", sanitizedStderr)
}

// resolveGitForInit resolves the git binary for init's startup git commands.
// Production always uses rootexec.Resolve; tests override it to substitute a
// recording fake git binary without placing an executable in a root-owned
// directory under rootexec.SearchPath.
var resolveGitForInit = rootexec.Resolve

func newInitGitCommand(args ...string) (*exec.Cmd, error) {
	gitPath, err := resolveGitForInit("git")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(gitPath, args...)
	cmd.Env = rootexec.Env()
	return cmd, nil
}

func newInitGitCommandContext(ctx context.Context, args ...string) (*exec.Cmd, error) {
	gitPath, err := resolveGitForInit("git")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, gitPath, args...)
	cmd.Env = rootexec.Env()
	return cmd, nil
}

// detectDefaultBranch uses `git ls-remote --symref origin HEAD` to discover
// the remote's default branch. Returns the branch name (e.g. "master") or ""
// if detection fails.
func detectDefaultBranch(workspacePath string, setupGitCmd func(*exec.Cmd)) string {
	return detectDefaultBranchWithSSH(workspacePath, "", setupGitCmd)
}

func detectDefaultBranchWithSSH(workspacePath, sshCommand string, setupGitCmd func(*exec.Cmd)) string {
	var args []string
	if sshCommand != "" {
		args = append(args, "-c", "core.sshCommand="+sshCommand)
	}
	args = append(args, "-C", workspacePath, "ls-remote", "--symref", "origin", "HEAD")
	cmd, err := newInitGitCommand(args...)
	if err != nil {
		return ""
	}
	setupGitCmd(cmd)
	out, err := procreap.OutputManaged(cmd)
	if err != nil {
		return ""
	}
	// Output format: "ref: refs/heads/master\tHEAD\n..."
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ref: refs/heads/") {
			// Split on tab to separate "ref: refs/heads/branch" from "HEAD"
			ref := strings.SplitN(line, "\t", 2)[0]
			return strings.TrimPrefix(ref, "ref: refs/heads/")
		}
	}
	return ""
}

// sanitizeGitOutput replaces any occurrence of the token in git output with "***".
func sanitizeGitOutput(output, token string) string {
	if token == "" {
		return output
	}
	return strings.ReplaceAll(output, token, "***")
}

// normalizeCloneURL returns the clone URL with an https:// scheme, without any
// embedded credentials. The clone URL may arrive without a scheme if it was
// stored from raw user input (e.g. "github.com/org/repo" instead of
// "https://github.com/org/repo"). The token is supplied to git through a
// run-time credential helper that reads it from the environment
// (initTokenCredentialHelper), never embedded in the URL, so it never appears in
// a git argv (visible in the host process list) or in .git/config.
func normalizeCloneURL(cloneURL string) string {
	if !strings.Contains(cloneURL, "://") {
		return "https://" + cloneURL
	}
	return cloneURL
}

// initTokenCredentialHelper is the git credential helper the in-container clone
// uses to authenticate. It is a constant that reads the token from GITHUB_TOKEN
// at run time (the agent already holds it in its environment), so the token
// appears in no argv and no config value — the same shape as
// provision.GitTokenCredentialHelper.
const initTokenCredentialHelper = `!f() { echo username=oauth2; echo "password=${GITHUB_TOKEN}"; }; f`

// scopedCredentialConfigArg returns the `-c` config argument that installs
// initTokenCredentialHelper scoped to the clone URL's host
// (credential.<scheme>://<host>.helper), so the token is offered only to that
// host and not to any other endpoint a step might reach. It falls back to the
// unscoped key only if the URL has no parseable scheme and host.
func scopedCredentialConfigArg(cloneURL string) string {
	if u, err := url.Parse(normalizeCloneURL(cloneURL)); err == nil && u.Scheme != "" && u.Host != "" {
		return fmt.Sprintf("credential.%s://%s.helper=%s", u.Scheme, u.Host, initTokenCredentialHelper)
	}
	return "credential.helper=" + initTokenCredentialHelper
}

// isClaude returns true when the child command is for the Claude Code harness.
// It scans all arguments because the harness binary may not be the first
// argument (e.g. "tmux new-session -s scion claude --no-chrome ...").
// It also handles the case where the harness command is joined into a single
// string passed to tmux (e.g. "claude --no-chrome --dangerously-skip-permissions").
func isClaude(childArgs []string) bool {
	for _, arg := range childArgs {
		// Split on whitespace to handle joined command strings
		for _, word := range strings.Fields(arg) {
			base := filepath.Base(word)
			if base == "claude" || strings.HasPrefix(base, "claude-") {
				return true
			}
		}
	}
	return false
}

// blockClaudeDebugSymlink pre-creates debugDir ($HOME/.claude/debug) as
// read-only (0555) so Claude Code cannot later create a symlink inside it —
// see this function's call site for why that matters.
//
// requirePrivilegeDrop is RunInit's own opts.RequirePrivilegeDrop (true only
// for substrate). On every OTHER runtime this keeps the plain
// behaviour — os.MkdirAll followed by os.Chmod(debugDir, ...) — unchanged: a
// legitimate non-substrate setup may bind-mount or symlink .claude itself
// (e.g. from a host directory), and refusing that would break it, with no
// privilege boundary at stake to justify the change.
//
// On substrate this runs as root: os.MkdirAll silently succeeds (via
// os.Stat, which follows symlinks) if debugDir already exists as anything,
// including a symlink, and the os.Chmod that follows it then chmods
// whatever that symlink points at — so a scion-uid process (a sidecar
// service, or a process a pre-start hook spawned) that plants
// ~/.claude/debug as a symlink to an arbitrary root-owned directory before
// this runs gets that directory chmod'd to 0555 (world-readable) by root.
// dirfd.EnsureDirNoFollow refuses a symlinked leaf outright instead of
// creating/resolving through it, and the chmod that follows is fchmod on
// the fd EnsureDirNoFollow already resolved, never a path-based os.Chmod
// that could be redirected by anything changed afterward. A refusal is
// logged (path only) and this simply skips the chmod rather than failing
// init closed — a planted symlink must not be able to stop the workload
// from starting.
func blockClaudeDebugSymlink(debugDir string, requirePrivilegeDrop bool) {
	if !requirePrivilegeDrop {
		if err := os.MkdirAll(debugDir, 0755); err != nil {
			log.Error("Failed to create debug directory %s: %v", debugDir, err)
		} else if err := os.Chmod(debugDir, 0555); err != nil {
			log.Error("Failed to chmod debug directory %s: %v", debugDir, err)
		} else {
			log.Debug("Blocked debug symlink: set %s to read-only", debugDir)
		}
		return
	}

	// EnsureDirNoFollow only creates its own leaf (it requires the parent
	// chain to already exist, unlike os.MkdirAll) — this runs before the
	// harness itself has started, so $HOME/.claude may not exist yet.
	// Ensure it first, no-follow at every component just like the leaf
	// below, then close it: only the leaf (debugDir) needs to stay open for
	// the chmod.
	claudeDir, err := dirfd.EnsureDirNoFollow(filepath.Dir(debugDir), 0755)
	if err != nil {
		log.Error("Refusing debug directory %s: parent is not a plain directory", debugDir)
		return
	}
	_ = claudeDir.Close()

	d, err := dirfd.EnsureDirNoFollow(debugDir, 0755)
	if err != nil {
		// Refuse (e.g. a symlink or non-directory at debugDir) rather than
		// follow/create through it — but this hardening is a convenience
		// mitigation for a Claude Code quirk, not something the workload's
		// startup can be allowed to depend on: log and move on instead of
		// failing init closed.
		log.Error("Refusing debug directory %s: not a plain directory", debugDir)
		return
	}
	defer func() { _ = d.Close() }()
	if blockClaudeDebugAfterEnsureForTest != nil {
		blockClaudeDebugAfterEnsureForTest(debugDir)
	}
	if err := d.Chmod(0555); err != nil {
		log.Error("Failed to chmod debug directory %s: %v", debugDir, err)
		return
	}
	log.Debug("Blocked debug symlink: set %s to read-only", debugDir)
}

// blockClaudeDebugAfterEnsureForTest is a test-only seam: it fires after
// EnsureDirNoFollow(debugDir) has already returned its fd and before the
// chmod that follows. It lets a test simulate the workload swapping
// debugDir's own entry in its parent for a symlink to a victim directory in
// that exact window — the same style of deterministic race injection as
// writeEnvFileAfterWriteForTest — and prove the chmod that follows still
// lands on the fd EnsureDirNoFollow already resolved, never on whatever the
// entry becomes afterward. Always nil in production.
var blockClaudeDebugAfterEnsureForTest func(debugDir string)

// scionEnvVarPrefixes lists environment variable prefixes that are written
// to the scion-env file for shell sessions to source.
var scionEnvVarPrefixes = []string{
	"SCION_",
	"GITHUB_TOKEN",
	"GIT_AUTHOR_",
	"GIT_COMMITTER_",
}

// writeEnvFileAfterWriteForTest is a test-only seam (see its call site in
// writeEnvFile). Production code never sets it.
var writeEnvFileAfterWriteForTest func(scionDir string)

// scionDirOwnerUID is writeEnvFile's "who owns the already-open .scion dir
// fd" call site, factored out as a package var so a test can simulate a
// root-owned directory (uid 0) without needing the test process to actually
// be root — see writeEnvFile's chown-gating doc comment for why only that
// state should trigger a chown. Production code always leaves this at its
// real, fd-based syscall.Fstat implementation.
var scionDirOwnerUID = func(fd int) (uint32, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return 0, err
	}
	return st.Uid, nil
}

// validPOSIXEnvName matches valid POSIX shell variable identifiers.
var validPOSIXEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// posixShellSingleQuote wraps s in POSIX single quotes, escaping any embedded
// single quote as '\”. Inside single quotes, POSIX sh/bash/zsh perform no
// parameter expansion, command substitution, or backslash interpretation.
func posixShellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// formatEnvFileLines filters environ entries to scionEnvVarPrefixes, excludes
// SCION_START_CMD, rejects invalid POSIX variable names and NUL bytes, and
// formats each export using POSIX single-quoting.
func formatEnvFileLines(environ []string) []string {
	lines := []string{"# Auto-generated by sciontool init — do not edit"}
	for _, e := range environ {
		name, val, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		matched := false
		for _, prefix := range scionEnvVarPrefixes {
			if strings.HasPrefix(name, prefix) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if name == state.StartCmdEnvVar {
			continue
		}
		if !validPOSIXEnvName.MatchString(name) {
			continue
		}
		if strings.IndexByte(name, 0) >= 0 || strings.IndexByte(val, 0) >= 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("export %s=%s", name, posixShellSingleQuote(val)))
	}
	return lines
}

// writeEnvFile writes critical SCION_* environment variables to a shell-sourceable
// file at ~/.scion/scion-env. Some harnesses (e.g. Gemini CLI) re-exec with a
// filtered environment, losing env vars that were passed via docker run -e. This
// file is sourced by the agent's .bashrc so that tool-spawned shell processes
// recover the full environment.
func writeEnvFile(agentHome string, uid, gid int) {
	scionDir := filepath.Join(agentHome, ".scion")
	// EnsureDirNoFollow resolves and creates (if missing) .scion via
	// mkdirat, and returns an already-open O_NOFOLLOW fd for it. Chowning
	// through that fd below, rather than a separate path-based os.Chown
	// after the fact, is what makes this safe: a file descriptor stays
	// bound to the inode it was opened against no matter what the
	// workload — which owns $HOME and this call runs as root while it's
	// alive — does to the ".scion" directory entry afterwards (rename it
	// away, replace it with a symlink to any other directory, and so on).
	scionDirFile, err := dirfd.EnsureDirNoFollow(scionDir, 0755)
	if err != nil {
		log.Error("Failed to create .scion dir for env file: %v", err)
		return
	}
	defer func() { _ = scionDirFile.Close() }()

	lines := formatEnvFileLines(os.Environ())

	envPath := filepath.Join(scionDir, "scion-env")
	content := []byte(strings.Join(lines, "\n") + "\n")
	// Ownership of the file itself is applied by WriteFileNoFollowChown
	// (fchown on the open fd, before the rename onto the final path), not
	// by a separate path-based os.Chown call afterwards: this file lives
	// under $HOME/.scion, which the scion user owns and can replace with a
	// symlink between an old-style write+rename and a path-based chown.
	if err := hub.WriteFileNoFollowChown(envPath, content, 0644, uid, gid); err != nil {
		log.Error("Failed to write scion-env file: %v", err)
		return
	}

	// Test-only seam: lets a test simulate the workload swapping out
	// $HOME/.scion for a symlink in the window between the file write
	// completing and the directory chown below, without needing a real
	// inotify-driven race. Always nil in production.
	if writeEnvFileAfterWriteForTest != nil {
		writeEnvFileAfterWriteForTest(scionDir)
	}

	if uid > 0 {
		// Fstat the SAME held fd (never re-resolving the path) to check who
		// currently owns .scion before chowning it. writeEnvFile runs on
		// every refresh, not just the first time: once .scion is already
		// owned by the target uid (the normal steady-state case, after the
		// first run's chown already landed), re-chowning it to the same
		// value on every subsequent refresh is a pure no-op that still
		// costs a chown(2) syscall for nothing. Root-owned (uid 0) is the
		// only state this should actually act on — the first run, before
		// any chown has happened yet; any other owner is unexpected (never
		// legitimately produced by this function or EnsureDirNoFollow's own
		// mkdirat) and is left alone rather than blindly reassigned.
		st, serr := scionDirOwnerUID(int(scionDirFile.Fd()))
		if serr != nil {
			log.Error("Failed to stat %s: %v", scionDir, serr)
		} else if st == 0 {
			// fchown the same fd EnsureDirNoFollow resolved above — never a
			// path-based os.Chown, which would re-resolve ".scion" from
			// scratch and could be redirected to an arbitrary directory by
			// a symlink the workload swapped in after that resolution.
			if err := scionDirFile.Chown(uid, gid); err != nil {
				log.Error("Failed to chown %s: %v", scionDir, err)
			}
		}
	}

	log.Debug("Wrote %d env vars to %s", len(lines)-1, envPath)
}

// cloneUserIDs returns the identity gitCloneWorkspace runs git as: uid/gid,
// or the scion user when uid is 0 (broker running as root or no host UID
// configured), so that cloned files are owned by the container user rather
// than root. In a single-UID rootless user namespace where the scion UID is
// not mapped, keep uid=0/gid=0 (which maps directly to the host user) so
// chown and setuid do not fail with EINVAL.
func cloneUserIDs(uid, gid int) (int, int) {
	if uid != 0 {
		return uid, gid
	}
	if scionUser, err := scionUserLookup("scion"); err == nil {
		scionUID, _ := strconv.Atoi(scionUser.Uid)
		scionGID, _ := strconv.Atoi(scionUser.Gid)
		if !setupHostUserIsUIDMapped(scionUID) {
			log.Info("scion user UID=%d is not mapped in the container user namespace (rootless single-UID); keeping UID=0 for git clone", scionUID)
			return 0, 0
		}
		uid, gid = scionUID, scionGID
		log.Info("Falling back to scion user UID=%d GID=%d for git clone", uid, gid)
	}
	return uid, gid
}

// reconcileCloneCredentialHelper brings the git credential helper in a
// clone-per-agent agent's .gitconfig (gitconfigPath) to the current token
// binding. It runs on the first clone and on every later start of a
// populated workspace, because the .gitconfig outlives the clone:
//
//   - an unscoped credential.helper (an earlier version wrote one) is removed;
//   - a scoped credential.<url>.helper whose value is one of the helpers this
//     file writes is removed, so a helper written for a remote the hub no
//     longer offers the token to does not survive a restart;
//   - when offerToken, the helper is written again, scoped to the host of the
//     project's recorded git remote (credential.https://<host>.helper,
//     provision.TokenRemoteCredentialScope).
//
// A clone URL that does not name the recorded remote, or no recorded remote,
// ends with no helper, so fetches and pushes to that origin are never offered
// the token. Every git call runs a trusted git binary from rootexec's fixed
// search path (never $PATH), as configureSharedWorkspaceGit does, through
// setupGitCmd. Any failure is returned, so the caller fails closed.
const (
	startupWarnGitCredCleared   = "Git credential helper cleared: no authorized git token remote for this workspace"
	startupWarnGitCredPreserved = "Broker did not advertise git-token-remote and SCION_GIT_TOKEN_REMOTE is unset; preserved existing git credential config"
)

var (
	initStartupWarningsMu sync.Mutex
	initStartupWarnings   []string
)

func resetInitStartupWarnings() {
	initStartupWarningsMu.Lock()
	defer initStartupWarningsMu.Unlock()
	initStartupWarnings = nil
}

func recordInitStartupWarning(msg string) {
	if msg == "" {
		return
	}
	initStartupWarningsMu.Lock()
	defer initStartupWarningsMu.Unlock()
	if !slices.Contains(initStartupWarnings, msg) {
		initStartupWarnings = append(initStartupWarnings, msg)
	}
}

func getInitStartupWarnings() []string {
	initStartupWarningsMu.Lock()
	defer initStartupWarningsMu.Unlock()
	if len(initStartupWarnings) == 0 {
		return nil
	}
	out := make([]string, len(initStartupWarnings))
	copy(out, initStartupWarnings)
	return out
}

// buildInitStartupStatusUpdate constructs sciontool init's initial
// Phase=running, Activity=initializing status update, including image/sciontool
// provenance and any non-fatal startup warnings collected during init. Periodic
// heartbeats never call this and always omit ReportedRuntime and StartupWarnings.
func buildInitStartupStatusUpdate(initStart time.Time, startedAtStr string) hub.StatusUpdate {
	zeroCount := 0
	// The harness process is up but not yet known to read input:
	// report initializing; the readiness watcher started after this
	// report transitions to working once the harness is ready. Older hubs
	// store the activity as given, and the legacy Status stays "running".
	s := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityInitializing}
	// startup_ms (elapsed since sciontool init started) rides in Metadata
	// rather than a new StatusUpdate field: it is observability only, read
	// by the hub purely for a log line, never persisted to a column.
	startupMs := strconv.FormatInt(time.Since(initStart).Milliseconds(), 10)

	caps := api.RegisteredImageCapabilities()
	slices.Sort(caps)
	reported := &hub.AgentReportedRuntime{
		ImageVersion:     strings.TrimSpace(os.Getenv(api.EnvImageVersion)),
		ImageRevision:    strings.TrimSpace(os.Getenv(api.EnvImageRevision)),
		SciontoolVersion: strings.TrimSpace(version.Short()),
		Capabilities:     caps,
	}

	return hub.StatusUpdate{
		Phase:             state.PhaseRunning,
		Activity:          state.ActivityInitializing,
		Status:            s.DisplayStatus(),
		Message:           "Agent started",
		StartedAt:         startedAtStr,
		CurrentTurns:      &zeroCount,
		CurrentModelCalls: &zeroCount,
		Metadata:          map[string]string{"startup_ms": startupMs},
		ReportedRuntime:   reported,
		StartupWarnings:   getInitStartupWarnings(),
	}
}

func reconcileCloneCredentialHelper(gitconfigPath string, setupGitCmd func(*exec.Cmd), offerToken bool) error {
	brokerSupportsGitTokenRemote := api.HasEnvCapability(os.Getenv(api.EnvBrokerCapabilities), api.BrokerImageCapGitTokenRemote)
	tokenRemote := os.Getenv(api.EnvGitTokenRemote)
	scope, scoped := provision.TokenRemoteCredentialScope(tokenRemote)

	// Case 3: Older broker/hub omitted both git-token-remote capability and
	// SCION_GIT_TOKEN_REMOTE -> non-destructive fallback: preserve existing
	// working git credential config, log WARN, and record startup warning.
	if !brokerSupportsGitTokenRemote && tokenRemote == "" {
		log.Warn(startupWarnGitCredPreserved)
		recordInitStartupWarning(startupWarnGitCredPreserved)
		return nil
	}

	gitPath, err := rootexec.Resolve("git")
	if err != nil {
		return fmt.Errorf("failed to resolve a trusted git binary for the credential helper: %w", err)
	}
	// unset runs `git config --unset-all key [value-pattern]`; exit status 5
	// means the key is not set (or the file does not exist). It resolves git
	// itself so the exec site is provably routed through rootexec.Resolve
	// (the exec-site guard checks the smallest enclosing function).
	unset := func(args ...string) error {
		unsetGit, err := rootexec.Resolve("git")
		if err != nil {
			return err
		}
		cmd := exec.Command(unsetGit, append([]string{"config", "--file", gitconfigPath, "--unset-all"}, args...)...)
		cmd.Env = rootexec.Env()
		setupGitCmd(cmd)
		if err := procreap.RunManaged(cmd); err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 5 {
				return err
			}
		}
		return nil
	}
	if err := unset("credential.helper"); err != nil {
		return fmt.Errorf("failed to remove an unscoped git credential helper: %w", err)
	}

	ours := []string{"!sciontool credential-helper", provision.GitTokenCredentialHelper}
	listCmd := exec.Command(gitPath, "config", "--file", gitconfigPath, "--null", "--get-regexp", `^credential\..+\.helper$`)
	listCmd.Env = rootexec.Env()
	setupGitCmd(listCmd)
	out, err := procreap.OutputManaged(listCmd)
	if err != nil {
		var exitErr *exec.ExitError
		// Exit status 1: no key matches (or the file does not exist).
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return fmt.Errorf("failed to list git credential helpers: %w", err)
		}
		out = nil
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok || !slices.Contains(ours, value) {
			continue
		}
		if err := unset("--fixed-value", key, value); err != nil {
			return fmt.Errorf("failed to remove a scoped git credential helper: %w", err)
		}
		if usePathPrefix, trimmed := strings.CutSuffix(key, ".helper"); trimmed {
			if err := unset(usePathPrefix + ".useHttpPath"); err != nil {
				return fmt.Errorf("failed to remove a scoped git credential useHttpPath: %w", err)
			}
		}
	}

	if !offerToken || !scoped {
		// Case 2: Capable broker (or intermediate broker with mismatched/invalid
		// SCION_GIT_TOKEN_REMOTE) positively signalled no authorized token.
		log.Warn(startupWarnGitCredCleared)
		recordInitStartupWarning(startupWarnGitCredCleared)
		return nil
	}
	// Case 1: Valid scoped remote -> write scoped helper + useHttpPath=true.
	credentialHelper := provision.GitTokenCredentialHelper
	if hub.IsGitHubAppEnabled() {
		credentialHelper = "!sciontool credential-helper"
	}
	credCmd := exec.Command(gitPath, "config", "--file", gitconfigPath, "--replace-all", "credential."+scope+".helper", credentialHelper)
	credCmd.Env = rootexec.Env()
	setupGitCmd(credCmd)
	if err := procreap.RunManaged(credCmd); err != nil {
		return fmt.Errorf("failed to configure git credential helper: %w", err)
	}
	usePathCmd := exec.Command(gitPath, "config", "--file", gitconfigPath, "--replace-all", "credential."+scope+".useHttpPath", "true")
	usePathCmd.Env = rootexec.Env()
	setupGitCmd(usePathCmd)
	if err := procreap.RunManaged(usePathCmd); err != nil {
		return fmt.Errorf("failed to configure git credential useHttpPath: %w", err)
	}
	log.Info("Configured scoped git credential helper for clone workspace (scope=%s)", scope)
	return nil
}

// inspectEmptyWorkspace performs a single fail-closed read of path to report
// whether it does not exist or contains only provisioning marker entries (e.g.
// .scion/, .scion-volumes/, .agents/), and snapshots those pre-existing
// top-level entry names for cleanFailedCloneAttempt. A workspace with only
// marker directories is considered empty for git-clone purposes so that
// sciontool proceeds with cloning rather than skipping it. Any read error
// other than fs.ErrNotExist is returned so the caller fails closed rather than
// guessing emptiness or losing the pre-existing entry snapshot.
//
// When empty is true, preExisting is non-nil and contains every top-level
// entry name observed in path (empty when path does not exist or has no
// entries). When empty is false, preExisting is nil.
func inspectEmptyWorkspace(path string) (bool, map[string]struct{}, error) {
	existing := make(map[string]struct{})
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, existing, nil
		}
		return false, nil, err
	}
	// Filter out known marker entries that don't indicate a real workspace
	// (provisioning markers and shared-dir mount points; see
	// api.IsWorkspaceMarkerEntry).
	for _, e := range entries {
		name := e.Name()
		if !api.IsWorkspaceMarkerEntry(path, name) {
			log.Debug("Workspace not empty: found %q in %s", name, path)
			return false, nil, nil
		}
		existing[name] = struct{}{}
	}
	return true, existing, nil
}

// cleanFailedCloneAttempt restores workspacePath to a cloneable state after
// a failed clone attempt: it removes every top-level entry that is not in
// preExisting, i.e. everything this attempt created (.git, checked-out
// files, partial directories), while leaving anything that was already
// there (preExisting) untouched.
//
// This is needed because a clone step can partially populate the working
// tree and still be reported as a failure — most notably when a step like
// `git checkout` actually succeeds but its exec.Cmd.Wait loses the exit
// status to sciontool init's PID-1 zombie reaper racing it for the same
// PID. Without this, a subsequent retry's inspectEmptyWorkspace() check would
// see those leftover files, treat the workspace as already populated, and
// skip cloning into it — leaving a workspace with real file content but no
// usable .git.
func cleanFailedCloneAttempt(workspacePath string, preExisting map[string]struct{}) {
	entries, err := os.ReadDir(workspacePath)
	if err != nil {
		log.Error("Failed to list workspace %s for clone-failure cleanup: %v", workspacePath, err)
		return
	}
	for _, e := range entries {
		if _, existed := preExisting[e.Name()]; existed {
			continue
		}
		entryPath := filepath.Join(workspacePath, e.Name())
		if err := os.RemoveAll(entryPath); err != nil {
			log.Error("Failed to clean up %s after clone failure: %v", entryPath, err)
		}
	}
}

// hubMessageAdapter adapts the Hub client to the autoexpose.MessageClient interface
// so the reconciler can notify the agent about auto-exposed ports.
type hubMessageAdapter struct {
	client *hub.Client
}

func (a *hubMessageAdapter) SendSelfMessage(ctx context.Context, msg string, metadata map[string]string) error {
	if a.client == nil {
		return fmt.Errorf("hub client is nil")
	}
	recipient := "agent:" + a.client.AgentID()
	return a.client.SendSelfMessage(ctx, messages.NewSystemMessage("system", recipient, msg, metadata["system_category"]))
}

// splitSecretKeys parses the SCION_SECRET_KEYS comma-separated value into
// individual key names. Empty segments are silently dropped.
func splitSecretKeys(raw string) []string {
	parts := strings.Split(raw, ",")
	keys := make([]string, 0, len(parts))
	for _, p := range parts {
		k := strings.TrimSpace(p)
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// fetchSecretOverrides calls the hub's POST /api/v1/agent/secrets endpoint
// and returns the successfully fetched values as a key→value map suitable
// for supervisor.Config.SecretOverrides.
//
// Per-key statuses are logged but non-ok keys do NOT abort the agent. P4
// is the phase that decides failure policy for missing keys; P2d records
// the outcome and continues. Never logs a secret value — only key names
// and statuses. (#127, P2d)
func fetchSecretOverrides(client *hub.Client, keys []string) map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := client.FetchSecrets(ctx, keys)
	if err != nil {
		log.Error("Failed to fetch secrets from hub: %v", err)
		return nil
	}

	overrides := make(map[string]string, len(resp.Secrets))
	for _, s := range resp.Secrets {
		switch s.Status {
		case hub.SecretStatusOK:
			overrides[s.Key] = s.Value
			log.Info("Fetched secret %s: ok", s.Key)
		case hub.SecretStatusUnavailable:
			log.Error("Secret %s: entitled but unavailable — %s", s.Key, s.Error)
		case hub.SecretStatusAccessWithdrawn:
			log.Error("Secret %s: access withdrawn — %s", s.Key, s.Error)
		case hub.SecretStatusNotFound:
			log.Error("Secret %s: not found", s.Key)
		default:
			log.Error("Secret %s: unknown status %q — %s", s.Key, s.Status, s.Error)
		}
	}

	if len(overrides) > 0 {
		log.Info("Fetched %d of %d requested secret(s)", len(overrides), len(keys))
	} else if len(keys) > 0 {
		log.Error("No secrets were successfully fetched (%d requested)", len(keys))
	}

	return overrides
}

// gcloudConfigKeepFile is the one entry cleanGcloudConfigForMetadata never
// removes: it may be bind-mounted as a gcloud-adc secret, independent of the
// rest of gcloud's local config state.
const gcloudConfigKeepFile = "application_default_credentials.json"

// cleanGcloudConfigForMetadata removes gcloud configuration state files from
// the given directory while preserving application_default_credentials.json,
// which may be bind-mounted as a gcloud-adc secret. Clearing the config state
// forces gcloud to re-initialize and discover the emulated metadata server.
//
// requirePrivilegeDrop is RunInit's own opts.RequirePrivilegeDrop (true only
// for substrate). On every OTHER runtime this keeps the plain path-based
// behaviour (os.ReadDir + os.RemoveAll by joined path) —
// unchanged, because a legitimate non-substrate setup may bind-mount a
// symlink at gcloudDir itself (e.g. a host-mounted gcloud config directory)
// and refusing that would break it, with no privilege boundary at stake to
// justify the behaviour change.
//
// On substrate this runs as root, after sidecar services have already
// started (so a scion-uid process may already be alive), against a
// directory the scion user owns: a symlink planted there — deterministically
// before this runs, or swapped mid-walk once it's a real directory being
// emptied — must not let root delete or descend into an attacker-chosen
// target. dirfd.OpenDirNoFollow refuses (rather than follows) a symlinked
// gcloudDir outright, and dirfd.RemoveContentsNoFollow removes its contents
// via unlinkat relative to that held fd (recursing into subdirectories the
// same fd-relative way), never re-resolving a joined path string. A refusal
// here is logged (path only) and this simply skips the cleanup rather than
// failing init closed — a planted symlink must not be able to stop the
// workload from starting.
func cleanGcloudConfigForMetadata(gcloudDir string, requirePrivilegeDrop bool) {
	if !requirePrivilegeDrop {
		entries, err := os.ReadDir(gcloudDir)
		if err != nil {
			// Directory doesn't exist — nothing to clean.
			return
		}
		for _, e := range entries {
			if e.Name() == gcloudConfigKeepFile {
				continue
			}
			p := filepath.Join(gcloudDir, e.Name())
			if err := os.RemoveAll(p); err != nil {
				log.Debug("Could not remove gcloud config entry %s: %v", p, err)
			}
		}
		return
	}

	dir, err := dirfd.OpenDirNoFollow(gcloudDir)
	if err != nil {
		// errors.Is, not os.IsNotExist: OpenDirNoFollow's error is wrapped
		// with fmt.Errorf when a missing component is one of gcloudDir's
		// intermediate directories (e.g. $HOME/.config itself doesn't exist
		// yet) rather than gcloudDir's own leaf, and os.IsNotExist only
		// unwraps the specific *PathError/*LinkError/*SyscallError types,
		// not an arbitrary %w chain — it would otherwise misreport that
		// entirely ordinary case as a refused symlink.
		if !errors.Is(err, os.ErrNotExist) {
			// Refuse (e.g. a symlink or non-directory at gcloudDir) rather
			// than follow it — but this cleanup is a best-effort
			// convenience for gcloud auto-discovery, not something the
			// workload's startup can be allowed to depend on: log and move
			// on instead of failing init closed.
			log.Error("Refusing to clean gcloud config dir %s: not a plain directory", gcloudDir)
		}
		return
	}
	defer func() { _ = dir.Close() }()

	if _, err := dirfd.RemoveContentsNoFollow(dir, func(name string) bool { return name == gcloudConfigKeepFile }, func(name string, rerr error) {
		log.Debug("Could not remove gcloud config entry %s: %v", name, rerr)
	}); err != nil {
		log.Debug("Could not clean gcloud config dir %s: %v", gcloudDir, err)
	}
}

// readServicesYAML reads the sidecar-services config file at path.
// requirePrivilegeDrop is RunInit's own opts.RequirePrivilegeDrop (true only
// for substrate).
//
// On every OTHER runtime this keeps the plain behaviour —
// os.ReadFile(path), which follows a symlink at any component — unchanged:
// a legitimate non-substrate setup may symlink this file (e.g. from a
// mounted config directory), and refusing that would break it, with no
// privilege boundary at stake to justify the change.
//
// On substrate this reads as root, after pre-start hooks have already run
// as the workload user (which owns $HOME/.scion outright): a symlink
// planted at path must not let root read and act on an arbitrary file's
// content. dirfd.OpenParentNoFollow + O_NOFOLLOW refuses (rather than
// follows) a symlinked path, and the opened fd is fstat'd and refused
// unless it is a single-link regular file — a hardlink to an unrelated
// (possibly root-owned) file would otherwise pass a bare "is this a
// regular file" check. A refusal here is logged (path only) and reported
// as an error, which the caller already treats as "no services to start"
// rather than a fatal init error — a planted symlink must not be able to
// stop the workload from starting.
//
// This does NOT defend against the workload simply overwriting the file's
// CONTENT in place — no symlink needed, since it owns the containing
// directory outright, and pre-start hooks (which run as the workload user)
// complete before this is ever read. That is accepted rather than defended
// against for the SERVICE IDENTITY dimension: no service this file can
// describe ever runs above the workload's own uid. Manager.Start takes
// exactly one uid/gid pair for the whole batch of services, sourced from
// RunInit's own RequirePrivilegeDrop-enforced drop target
// (requirePrivilegeDropOrFail fails RunInit closed before this point if
// that target is uid 0 — see its own doc comment), never from any field
// the parsed YAML controls — the service spec type carries no uid/gid/user/
// capability field at all. So a rewritten file can only make root start
// additional processes running AS the workload — no privilege the workload
// does not already have as itself by just running its own code. The
// service NAME dimension (a workload-chosen Name used to build a log file
// path) is a separate, defended-against instance of the same content-trust
// class — see services.ValidateServiceName's doc comment.
//
// The enforced branch's read is bounded (servicesYAMLMaxBytes): without a
// bound, a workload-planted multi-GB regular file (still a single-link
// regular file, so it passes every check above) would make root's own init
// process read the whole thing into memory before the harness ever starts —
// a self-inflicted OOM, not a privilege issue, but cheap to close. The
// non-enforced branch is a plain, unbounded os.ReadFile call.
func readServicesYAML(path string, requirePrivilegeDrop bool) ([]byte, error) {
	if !requirePrivilegeDrop {
		return os.ReadFile(path)
	}

	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Error("Refusing to read %s: %v", path, err)
		}
		return nil, err
	}
	defer func() { _ = syscall.Close(dirFd) }()

	f, err := dirfd.OpenAt(dirFd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Error("Refusing to read %s: not a plain file", path)
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		log.Error("Refusing to read %s: not a single-link regular file", path)
		return nil, fmt.Errorf("refusing to read %s: not a single-link regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, servicesYAMLMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > servicesYAMLMaxBytes {
		log.Error("Refusing to read %s: exceeds %d bytes", path, servicesYAMLMaxBytes)
		return nil, fmt.Errorf("refusing to read %s: exceeds %d bytes", path, servicesYAMLMaxBytes)
	}
	return data, nil
}

// servicesYAMLMaxBytes bounds readServicesYAML's enforced-mode read. A
// legitimate scion-services.yaml describing even a large number of
// sidecars is a few kilobytes; 1 MiB is generous headroom with no
// legitimate case anywhere near it.
const servicesYAMLMaxBytes = 1 << 20

// validateServiceSpecs is the authoritative gate for the service-Name-as-
// path-component content-trust class (see services.ValidateServiceName's
// own doc comment for the exact rule): it runs immediately after
// scion-services.yaml is parsed, before any consumer of Name ever sees it,
// and drops any spec whose Name is invalid — logged, name
// quoted/capped/escaped via services.SafeNameForLog, never a raw
// workload-chosen string — while keeping every other valid spec, regardless
// of position, so one bad entry cannot take down the rest of the batch.
// Applies unconditionally, on every runtime: a legitimate Name is a plain
// identifier, so no valid caller is ever affected.
func validateServiceSpecs(specs []api.ServiceSpec) []api.ServiceSpec {
	valid := make([]api.ServiceSpec, 0, len(specs))
	for _, spec := range specs {
		if err := services.ValidateServiceName(spec.Name); err != nil {
			log.Error("Dropping service with invalid name %s: %v", services.SafeNameForLog(spec.Name), err)
			continue
		}
		valid = append(valid, spec)
	}
	return valid
}

// hasCapSetUID checks whether the current process has CAP_SETUID (bit 7)
// in its effective capability set by reading /proc/self/status.
// Returns true if the capability is present, false if absent or on error
// (safe default: assume restricted, skip privilege operations).
func hasCapSetUID() bool {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	return parseCapSetUID(string(data))
}

// parseCapSetUID parses the content of /proc/self/status and returns true
// if CAP_SETUID (bit 7) is present in the effective capability set.
func parseCapSetUID(statusContent string) bool {
	return parseCapBit(statusContent, 7) // CAP_SETUID = bit 7
}

// parseCapBit parses /proc/self/status content and returns whether the given
// bit is set in the effective capability set (CapEff). Shared by
// parseCapSetUID (above) and hasCapBit (substrate_privilege_drop.go) so they
// can never drift in how they read the file.
func parseCapBit(statusContent string, bit uint) bool {
	for _, line := range strings.Split(statusContent, "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			hexStr := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
			caps, err := strconv.ParseUint(hexStr, 16, 64)
			if err != nil {
				return false
			}
			return caps&(1<<bit) != 0
		}
	}
	return false
}

// maxDurationLimit strictly parses SCION_MAX_DURATION (an agent's max_duration)
// via api.ParseDuration and reports whether it sets a positive limit. Empty
// ("") and explicit zero ("0", "0s") return (0, false, nil); positive durations
// return (d, true, nil); negative, whitespace-padded, whitespace-only, and
// malformed values return a non-nil error.
func maxDurationLimit(s string) (time.Duration, bool, error) {
	d, err := api.ParseDuration(s)
	if err != nil {
		return 0, false, err
	}
	return d, d > 0, nil
}
