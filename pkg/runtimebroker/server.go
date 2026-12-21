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

// Package runtimebroker provides the Scion Runtime Broker API server.
// The Runtime Broker API exposes agent lifecycle management over HTTP,
// allowing the Scion Hub to remotely manage agents on this compute node.
package runtimebroker

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/singleflight"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/appcache"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/gcp"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth/adcsource"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"k8s.io/client-go/kubernetes"
)

// ServerConfig holds configuration for the Runtime Broker API server.
type ServerConfig struct {
	// DeleteClock, for tests only, replaces time.Now as the clock the delete
	// notAfter check reads (see delete_not_after.go). nil means time.Now.
	DeleteClock func() time.Time

	// Port is the HTTP port to listen on.
	Port int
	// Host is the address to bind to (e.g., "0.0.0.0" or "127.0.0.1").
	Host string
	// ReadTimeout is the maximum duration for reading the entire request.
	ReadTimeout time.Duration
	// WriteTimeout is the maximum duration before timing out writes.
	WriteTimeout time.Duration

	// HubEndpoint is the Hub API endpoint for reporting (optional).
	HubEndpoint string
	// ContainerHubEndpoint overrides HubEndpoint when injecting the Hub URL
	// into agent containers. Used for local development where containers
	// need a bridge address (e.g. host.containers.internal) instead of localhost.
	ContainerHubEndpoint string
	// ContainerHubEndpointConfigured reports that ContainerHubEndpoint was set
	// explicitly (server.broker.container_hub_endpoint) rather than computed
	// at server start-up. A configured value also replaces a non-loopback
	// agent Hub endpoint for docker and podman agents; a computed one only
	// replaces a loopback endpoint.
	ContainerHubEndpointConfigured bool
	// ColocatedPublicHubEndpoint is the co-located hub's public URL when this
	// host does not serve it, so containers cannot reach it (e.g. a Cloud Run
	// URL derived from the IAP audience on a single-node VM). On the docker
	// and podman runtimes, an agent hub endpoint equal to it is replaced by
	// that runtime's ColocatedRuntimeHubEndpoints entry. Empty disables the
	// rewrite.
	ColocatedPublicHubEndpoint string
	// ColocatedRuntimeHubEndpoints maps a dispatch runtime ("docker",
	// "podman") to the URL that replaces ColocatedPublicHubEndpoint for its
	// agents. It is independent of the broker's default runtime, so a
	// kubernetes-default broker still rewrites agents dispatched through a
	// docker profile. A runtime without an entry keeps the public URL.
	ColocatedRuntimeHubEndpoints map[string]string
	// HubListenPort is the port the co-located hub HTTP server is listening
	// on (e.g. 8080 for the combined web+API server). Used by cloudrun-sandbox
	// to construct the link-local hub endpoint for sandboxes. Zero means the
	// hub listen port is not known (remote broker, non-colocated mode).
	HubListenPort int

	// BrokerID is a unique identifier for this runtime broker.
	BrokerID string
	// BrokerName is a human-readable name for this runtime broker.
	BrokerName string

	// CORS settings
	CORSEnabled        bool
	CORSAllowedOrigins []string
	CORSAllowedMethods []string
	CORSAllowedHeaders []string
	CORSMaxAge         int

	// Debug enables verbose debug logging.
	Debug bool
	// SlowRequestThreshold is the duration after which an HTTP request is
	// logged as slow. Zero uses logging.DefaultSlowRequestThreshold.
	SlowRequestThreshold time.Duration

	// Hub integration settings
	// HubEnabled indicates whether this Runtime Broker should connect to a Hub
	// for template hydration and other centralized services.
	HubEnabled bool
	// HubToken is an operator-configured bearer token for the Hub API. It is
	// not the dev token: in dev-auth mode the broker authenticates with the
	// dev token through DevAuthHubOptions, which sends it only to a loopback
	// hub (a HubToken that is the dev token gets the same rule).
	HubToken string
	// HostCredentials makes a co-located broker eligible to give its agents
	// the host's harness-declared credential files. The caller sets it only
	// in workstation mode with dev auth enabled
	// (config.HostCredentialsEligible). Each start additionally requires a
	// verified co-located hub connection on a loopback endpoint and the
	// use_host_credentials setting, re-read per start
	// (colocatedHostCredentials).
	HostCredentials bool
	// WorkstationMode is set when this broker runs inside a workstation-mode
	// server (not hosted mode). Only then may a worktree-per-agent dispatch
	// for a linked checkout use a local worktree of that checkout
	// (resolveLinkedCheckout).
	WorkstationMode bool

	// Template cache settings
	// TemplateCacheDir is the directory for caching templates fetched from the Hub.
	// Defaults to ~/.scion/cache/templates if not specified.
	TemplateCacheDir string
	// TemplateCacheMaxSize is the maximum size of the template cache in bytes.
	// Defaults to 100MB if not specified.
	TemplateCacheMaxSize int64

	// AppCacheDir is the directory for caching immutable Scion Application
	// snapshots (defaults to ~/.scion/cache/apps).
	AppCacheDir string
	// AppCacheMaxSize is the maximum size of the app snapshot cache in bytes
	// (defaults to 2 GiB).
	AppCacheMaxSize int64

	// Broker credentials settings
	// BrokerCredentialsPath is the path to the broker credentials file.
	// If set, HMAC authentication will be used instead of bearer tokens.
	// Defaults to ~/.scion/broker-credentials.json if not specified.
	BrokerCredentialsPath string

	// InMemoryCredentials allows injecting credentials directly without a file.
	// Used for co-located Hub+RuntimeBroker mode where credentials are generated
	// in-memory and shared between the Hub and RuntimeBroker in the same process.
	// Takes precedence over BrokerCredentialsPath if set.
	InMemoryCredentials *brokercredentials.BrokerCredentials

	// BrokerAuthEnabled enables HMAC verification for incoming requests from the Hub.
	BrokerAuthEnabled bool
	// BrokerAuthStrictMode, when true, requires all requests to be authenticated.
	// When false (default), unauthenticated requests are allowed for transition periods.
	BrokerAuthStrictMode bool

	// Heartbeat settings
	// HeartbeatEnabled enables periodic heartbeats to the Hub.
	HeartbeatEnabled bool
	// HeartbeatInterval is the time between heartbeats.
	// Defaults to 30 seconds if not specified.
	HeartbeatInterval time.Duration

	// Control channel settings
	// ControlChannelEnabled enables the WebSocket control channel to the Hub.
	// This allows NAT traversal for brokers behind firewalls.
	ControlChannelEnabled bool

	// Workspace sync settings
	// StorageBucket is the GCS bucket name for workspace storage.
	// Used when workspace sync requests, or a create request carrying a
	// workspace upload, don't specify a bucket.
	StorageBucket string
	// WorktreeBase is the base directory for agent worktrees.
	// Used as a fallback when resolving workspace paths.
	WorktreeBase string

	// ForceRuntime overrides profile resolution and forces the specified runtime.
	// Used in tests to ensure mock runtime is always used.
	ForceRuntime string

	// StateDir is the directory for broker runtime state (pending env-gather,
	// dispatch attempts). Defaults to ~/.scion/runtime-broker-state/<broker-id>.
	StateDir string

	// AllowContainerScriptHarnesses controls whether the broker will dispatch
	// agents whose resolved harness-config declares a provisioner block.
	// Provisioners execute scripts inside the agent container with access to
	// projected secrets. Defaults to true; set false to block such dispatches.
	AllowContainerScriptHarnesses bool

	// InitFirewall holds the broker operator's normalized egress firewall
	// policy (server.broker.init_firewall), applied when an agent opts into
	// SCION_INIT_FIREWALL on a runtime-managed netns-setup path.
	InitFirewall firewallpolicy.Policy

	// ConduitDeliverRuntimes lists the runtime names whose agents may deliver
	// messages over Conduit when the hub enables hub.conduit_deliver
	// (server.broker.conduit_deliver_runtimes). Nil uses the default set
	// (cloudrun, kubernetes, docker); an explicit non-nil empty slice disables
	// Conduit delivery on all runtimes. Brokers connected to several hubs
	// always use exec regardless of this setting.
	ConduitDeliverRuntimes []string

	// NFSConfig holds NFS workspace storage settings for this broker. The
	// server command sets it from server.workspace_storage when the backend
	// is "nfs" (see brokerNFSConfig in cmd). When non-nil with shares
	// configured, the broker constructs an NFSMountReconciler that mounts
	// each share at <MountRoot>/<share.ID> in the background at startup,
	// reports per-share state in /healthz, and re-checks the shares before
	// NFS-backed agent dispatches. Nil leaves all NFS handling off.
	NFSConfig *config.V1NFSConfig

	// StorageOverridesCheck, when set, reports whether the settings this
	// broker starts agents with still carry a removed per-runtime or
	// per-profile storage override (config.RemovedStorageOverridesError):
	// /healthz then shows storage_overrides and the broker is degraded
	// (ptone/scion#6371). The process keeps serving; agent starts of the
	// affected profiles are refused. Nil disables the check.
	StorageOverridesCheck func() error

	// WorkspaceStorageBackend is the configured server.workspace_storage
	// backend name ("" means "local"). It is reported to the hub, with
	// NFSConfig's first share, as the broker's workspace storage descriptor
	// (see BuildWorkspaceStorageDescriptor).
	WorkspaceStorageBackend string

	// StorageLayout is the broker's projectfs Layout, built at startup from
	// the same server.project_storage struct the hub builds its own from
	// (config.ResolveProjectStorage, config.ProjectStorageLayout). Its
	// Homes is reported in the workspace storage descriptor, so the hub
	// can refuse shared-mode dispatch to a broker whose layout disagrees
	// with its own (projectfs.Layout.DescriptorDiff).
	StorageLayout projectfs.Layout

	// StorageError, when set, is why the broker's project storage settings
	// are unusable (an invalid server.project_storage block, reported with
	// the fields at fault). The broker then has no storage: StorageLayout
	// is the zero Layout, every agent start (create, start, restart) is
	// refused with this error, the workspace storage descriptor is marked
	// invalid and health is degraded. Stop, delete, logs and status keep
	// working, so existing agents can still be managed.
	StorageError error

	// DefaultProfile is the broker's default (active) profile name from its
	// settings (active_profile), reported to the hub on every heartbeat. A
	// pointer to "" reports that the settings name no active profile; nil
	// (settings failed to load) omits it, so the hub keeps its value.
	DefaultProfile *string

	// NFSMountChecker overrides the mount layer the NFS reconciler uses.
	// Nil selects ExecMountChecker (mount(8)/umount(8)); tests set a fake.
	NFSMountChecker MountChecker

	// NFSHostMounter, when set, is the host's single NFS mount owner: a
	// host-bind instance registers its requirement with it and uses
	// its shared reconciler instead of building and running its own; a
	// Kubernetes or Cloud Run instance keeps its own verify-only check.
	NFSHostMounter *HostNFSMounter

	// SharedCaches, when set, are a flat host's caches: the server uses
	// its own partition of the file caches and the host's GitHub
	// resolution cache instead of opening its own, and never closes the
	// shared one (the host does).
	SharedCaches *SharedCaches

	// WorkspaceLocks coordinates operations on shared local paths with
	// every other Runtime Broker server of the process. The flat
	// host passes one service to all its instances; nil gives this server
	// its own.
	WorkspaceLocks *WorkspaceLocks

	// FlatInstance, when set, makes this server host exactly one flat Runtime
	// Broker instance bound to one runtime target (see FlatInstanceConfig).
	// Nil keeps the legacy, profile-resolving Runtime Broker.
	FlatInstance *FlatInstanceConfig

	// ColocatedStorage is the storage backend of a Hub running co-located in the
	// same process. When set and backed by the local filesystem, the broker
	// resolves resources for the co-located connection by reading directly from
	// disk instead of hydrating over HTTP. Leave nil for remote-only brokers or
	// when the co-located Hub uses a non-local backend.
	ColocatedStorage storage.Storage

	// ColocatedHubID is the co-located Hub's instance ID, which namespaces
	// its storage paths. It selects the template directories of
	// ColocatedStorage that are accepted as template hydration roots.
	ColocatedHubID string

	// ColocatedConduitHost is the HTTP Host header value (host or host:port)
	// the co-located broker presents when dialing its local Hub's Conduit
	// WebSocket endpoint over loopback. In external relay mode, the Hub's
	// Conduit ingress proxy forwards Host verbatim to the relay, whose
	// admission enforces Host binding against the Hub's Public and Operator
	// endpoints (design §3.9). Setting this keeps the TCP dial on loopback
	// while presenting a valid Hub host. Empty uses the dial URL's host.
	ColocatedConduitHost string
}

// DefaultWriteTimeout is the broker HTTP server's default write timeout. A
// broker handler can take as long as the hub's hub-to-broker request limit
// (180s, ptone/scion#6829) before it answers, and the handlers do not extend
// their own write deadline, so the default leaves 30s of margin above that
// limit: otherwise a direct-HTTP answer after 120s would be cut off before
// the hub gives up.
const DefaultWriteTimeout = 210 * time.Second

// DefaultServerConfig returns the default server configuration.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		Port:                 9800,
		Host:                 "0.0.0.0",
		ReadTimeout:          30 * time.Second,
		WriteTimeout:         DefaultWriteTimeout,
		CORSEnabled:          false, // off by default: nothing calls the broker from a browser (opt in with server.broker.cors)
		CORSAllowedOrigins:   []string{},
		CORSAllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		CORSAllowedHeaders:   config.DefaultBrokerCORSAllowedHeaders(),
		CORSMaxAge:           3600,
		BrokerAuthEnabled:    true,
		BrokerAuthStrictMode: true,
	}
}

// Server is the Runtime Broker API HTTP server.
type Server struct {
	config  ServerConfig
	manager agent.Manager
	runtime scionrt.Runtime

	// runtimeRecord is the build record of runtime (Kubernetes placement
	// defaults, ptone/scion#5085). It is replaced together with runtime and
	// read only through defaultPair, never on its own.
	runtimeRecord config.RuntimeBuildRecord

	httpServer *http.Server
	mux        *http.ServeMux
	mu         sync.RWMutex
	appCacheMu sync.Mutex
	appCache   *appcache.Cache
	startTime  time.Time
	// listening is closed once Start's listener is bound (Listening).
	listening listenSignal
	// servicesStarted is set once startServices begins (Started).
	servicesStarted bool

	// workspaceDownload replaces gcp.SyncFromGCS for the GCS workspace
	// bootstrap (create-time and handleWorkspaceApply) when set (see
	// SetWorkspaceDownloader).
	workspaceDownload func(ctx context.Context, bucket, prefix, localPath string) error
	// signedDownload overrides the signed-URL workspace download's object
	// client, page source and timing (tests only; zero values mean the
	// defaults, see signedDownloadSettings).
	signedDownload signedDownloadSettings
	// signedUpload overrides the signed-URL workspace upload's object client,
	// batch requester and timing (tests only; zero values mean the defaults).
	signedUpload signedUploadSettings

	// moveBundle overrides the move-bundle export/import endpoints' object
	// client, Hub URL fetchers, scratch dir and timing (tests only; zero
	// values mean the defaults).
	moveBundle     moveBundleSettings
	moveBundleJobs atomic.Pointer[moveBundleJobRegistry]
	moveBundleOnce sync.Once

	// unverifiedMounts tracks running legacy containers held unverified after
	// a startup/sweep volume check found a missing host bind source
	// (ptone/scion#7171).
	unverifiedMounts     atomic.Pointer[unverifiedMountRegistry]
	unverifiedMountsOnce sync.Once

	mcpAuth     *MCPAuthManager
	mcpAuthOnce sync.Once

	version string

	// Project delete step, like workspaceDownload: replaces its real
	// implementation when set (see the setter in workspace_handlers.go),
	// per Server, so tests can fake it without racing parallel tests.
	// Guarded by mu.
	projectPathAbs func(path string) (string, error)
	// projectConfigsRemove, when set (tests), replaces
	// removeProjectConfigsSubtree for a project delete's project-configs
	// entry (removeProjectConfigs).
	projectConfigsRemove func(globalDir, path string) error

	// Hub connections (replaces single hubClient, heartbeat, controlChannel, etc.)
	hubConnections map[string]*HubConnection // keyed by connection name
	hubMu          sync.RWMutex

	// Shared template cache (content-addressed, hub-neutral)
	cache *templatecache.Cache

	// Shared harness-config cache (content-addressed). Partitioned from the
	// template cache by directory so the two kinds never share eviction
	// accounting or collide on identical-content hashes.
	hcCache *templatecache.Cache

	// Shared skill cache (content-addressed). Independent from templates and
	// harness-configs so skill eviction doesn't affect other resource kinds.
	skCache *templatecache.Cache

	// Shared GitHub resolution cache (singleton per broker instance).
	// Caches GitHub API resolution results to avoid redundant API calls.
	ghResolutionCache *agent.GitHubResolutionCache

	// Multi-key auth middleware. authMiddlewareMu serializes
	// buildAuthMiddleware, the only writer of the field below. Lock order: a
	// connection's lifecycleMu, then authMiddlewareMu, then hubMu, then a
	// connection's mu. HubConnection.start also takes hubMu directly, via
	// the heartbeat's project filter (lifecycleMu before hubMu). Requests
	// read the field with an atomic load (loadBrokerMiddleware) and take no
	// lock, so they never wait on a rebuild.
	authMiddlewareMu     sync.Mutex
	brokerAuthMiddleware atomic.Pointer[MultiKeyBrokerAuthMiddleware]

	// Credential watching (watches MultiStore directory)
	multiCredStore  *brokercredentials.MultiStore
	credLastScan    time.Time
	credWatcherStop chan struct{}

	// pendingResume holds deferred wake-on-message resume instructions keyed
	// by agentID + "\x00" + projectID until the waking message arrives or the
	// TTL expires.
	pendingResume    *pendingResumeRegistry
	pendingResumeTTL time.Duration // zero uses ReadySpec-derived TTL (override in tests)

	// shutdownContext, when set (SetShutdownContext), returns the context
	// Start passes to Shutdown once its ctx ends (ptone/scion#5054).
	shutdownContext func() (context.Context, context.CancelFunc)

	// launchRegistry is this replica's local bookkeeping for in-flight async
	// launches (design t1-async-create-v11.md §3.8.1, §7 P1b-1). It is an
	// optimisation only -- correctness comes from the Hub's answers.
	launchRegistry *launchRegistry
	// startsInFlight tracks the starts running on the start, restart and
	// synchronous create handlers (start_tracker.go). The heartbeat reports
	// them, stop waits for its agent's, and Shutdown waits for all.
	startsInFlight *startTracker
	// runtimeStartEvidence is broker-process state bound to a dispatch and run.
	runtimeStartEvidence failedStartTracker
	// retainedPurges keeps a purge of an agent's retained files and a
	// start, restart or create of the same agent from overlapping
	// (retained_purge_guard.go, ptone/scion#4744).
	retainedPurges *retainedPurgeGuard
	// switchedRuntimeMu guards switchedRuntimes, which tracks managers outside
	// an agent's recorded/own runtime restriction that a failed start or
	// restart targeted and may have left a container on (ptone/scion#2936).
	switchedRuntimeMu sync.Mutex
	switchedRuntimes  map[launchKey][]agent.Manager
	// launchInstanceID identifies this broker process as a launch owner
	// (design §3.2's LaunchInstanceID / launch_owner), generated once here at
	// startup.
	launchInstanceID string
	// launchJournal persists this process's in-flight async launches so a
	// restarted process can report and clean them up (launch_journal.go,
	// launch_recovery.go; design wave 3 §1 C-a). Nil (disabled) without a
	// state dir.
	launchJournal *launchJournal
	// launchDrain is the shutdown drain and recovery state
	// (launch_drain.go; design wave 3 §1 C-c, C-e).
	launchDrain launchDrainState

	// launchTimingOverride replaces the launch sender's default retry
	// backoffs (and, when its keepaliveInterval is positive, the per-launch
	// keepalive interval) for every sender built on this server (see
	// newLaunchSender). Nil in production; only tests set it.
	launchTimingOverride *launchTimings

	// launchRecoveryTTL, when positive, replaces recoveryTerminalTTL for
	// boot recovery's sends. Zero in production; only tests set it.
	launchRecoveryTTL time.Duration

	// agentFilesLockWait, when positive, replaces the 60s a launch's file
	// clean-up waits for the agent's workspace lock. Zero in production;
	// only tests set it.
	agentFilesLockWait time.Duration

	// createSupersedeWait overrides defaultCreateSupersedeWait when
	// positive (see beginCreateRegistration). Zero in production.
	createSupersedeWait time.Duration

	// syncStartMaxDuration overrides defaultSyncStartMaxDuration when
	// positive (see syncStart.bind). Zero in production.
	syncStartMaxDuration time.Duration

	stateDir string

	// inbox holds the attachment delivery state (ptone/scion#4596): the
	// spool root downloads are verified in, and the last inbox prune per
	// agent.
	inbox inboxState

	// ownership is a flat instance's durable ownership record store
	// (ownership.go); nil for a legacy Runtime Broker.
	ownership *OwnershipStore
	// cloudRunIdentityResolves counts resolveCloudRunIdentity calls, so a
	// test can show that a refusal returned before any identity work.
	cloudRunIdentityResolves callCounter
	// ownedStarts maps a run ID to its in-flight ownership mirror
	// (installOwnedStart / completeOwnedStart).
	ownedStarts sync.Map
	// ownedHolds counts the in-flight holds on each owned run
	// (holdOwnedRun), guarded by ownedHoldsMu.
	ownedHoldsMu sync.Mutex
	ownedHolds   map[ownedRunKey]int
	// unmirroredUIDs holds the object UIDs from the journals of this
	// instance's launches whose ownership recording failed; launch cleanup
	// may delete them although the record may lack them (launchHandleOwned).
	// The value is the creating run, kept for diagnosis only: ownership is
	// decided by the UID, which is immutable and unique on every runtime a
	// flat instance can use (each must confirm absence by identity).
	unmirroredUIDs sync.Map
	// ownershipSetupErr refuses a flat instance whose manager could not be
	// owner-scoped (startServices).
	ownershipSetupErr error
	// stateDirSetupErr refuses to start a server whose broker ID cannot
	// name its default state directory (DefaultStateDir; startServices).
	stateDirSetupErr error
	// controlPathSetupErr refuses to start a server whose layout roots
	// reach Runtime Broker control paths (checkLayoutRoots).
	controlPathSetupErr error

	// auxiliaryRuntimes holds runtime+manager pairs for non-default runtimes
	// created via profile resolution (e.g. kubernetes when default is docker).
	// Used by LookupContainerID/LookupAgent as a fallback when the default
	// manager can't find an agent.
	//
	// Keyed by auxiliaryRuntimeIdentity (a per-instance key, not the runtime
	// type); read through sortedAuxiliaryRuntimes or
	// findAuxiliaryRuntimeByType rather than indexing by type.
	auxiliaryRuntimes   map[string]auxiliaryRuntime
	auxiliaryRuntimesMu sync.RWMutex

	// auxDiscoveryDone is closed when the background auxiliary runtime
	// discovery pass (startAuxiliaryRuntimeDiscovery) has finished, nil
	// when none was started; auxDiscoveryCancel stops the running pass
	// (Shutdown); auxDiscoveryStopped, set by Shutdown, keeps a later start
	// from starting a pass. All three are guarded by auxDiscoveryMu.
	auxDiscoveryMu      sync.Mutex
	auxDiscoveryDone    chan struct{}
	auxDiscoveryCancel  context.CancelFunc
	auxDiscoveryStopped bool

	// auxCheckTimeout, when positive, overrides auxProfileCheckTimeout for
	// this server; afterAuxDiscovery, when set, replaces recoverLaunches at
	// the end of the pass; afterLateAuxResult, when set, is called when
	// applyLateAuxResult returns. All for tests.
	auxCheckTimeout    time.Duration
	afterAuxDiscovery  func()
	afterLateAuxResult func()

	// onHubConnectionsStarted, when set (tests only), is called right after
	// startServices has started every hub connection.
	onHubConnectionsStarted func()

	// profileRuntimeUnavailable holds the profile settings whose runtime was
	// found not available, reported as profile_runtime.<name> self-health checks
	// (profileRuntimeHealthChecks). Guarded by profileRuntimeHealthMu.
	profileRuntimeHealthMu    sync.Mutex
	profileRuntimeUnavailable map[string]string // auxProfileKey -> profile name

	// resolveAuxiliaryRuntime resolves the runtime.Runtime for a project path
	// and profile name when discovering or creating auxiliary runtimes, and
	// in resolveManagerForOpts when settings resolve to something other than
	// the broker's default runtime. It is a field (defaulting to
	// agent.ResolveRuntimeWithRecord, set in New) rather than a direct call,
	// so tests can substitute a stub that does not require live
	// cluster/network access — resolving a real Kubernetes runtime calls
	// Verify() against the API server. It returns the runtime's build
	// record with it.
	resolveAuxiliaryRuntime func(projectPath, agentName, profileFlag string) (scionrt.Runtime, config.RuntimeBuildRecord)

	// saDiscoveryCache holds the background ServiceAccount annotation
	// discovery results behind the heartbeat's service account report
	// (sa_mappings_report.go), created on first use by saDiscovery. Tests
	// may set it before first use. saDiscoveryClients keeps the Kubernetes
	// client built for a profile with no live runtime, keyed by
	// (runtime type, kubeconfig, context).
	saDiscoveryCache *saDiscoveryCache
	// loadMappingSettings, when set before the server starts, replaces the
	// settings loader of the heartbeat's service account report
	// (loadHeartbeatMappingSettings). Tests use it.
	loadMappingSettings  func() (*config.VersionedSettings, error)
	saDiscoveryOnce      sync.Once
	saDiscoveryClients   map[string]kubernetes.Interface
	saDiscoveryClientsMu sync.Mutex

	// harvestEngine performs bounded pre_delete and pre_reset trajectory +
	// usage harvests (Tokenomics P6.1; post_exit deferred to a follow-up).
	// When nil, harvest seams lazily construct a default engine if any
	// HubConnection is configured.
	harvestEngineMu sync.RWMutex
	harvestEngine   *harvest.Engine
	// newDiscoveryClient, when set, replaces the Kubernetes client builder
	// of saDiscoveryClientset (kubeconfig path, context, timeout). Tests
	// use it.
	newDiscoveryClient func(kubeconfig, context string, timeout time.Duration) (kubernetes.Interface, error)

	// loadSettings, when non-nil, replaces config.LoadEffectiveSettings in
	// resolveManagerForOptsStrict (handlers.go). nil, the default, uses the
	// real loader; tests set it per fixture to exercise each settings
	// outcome.
	loadSettings func(projectDir string) (*config.VersionedSettings, []string, error)

	// assignKSAClientset, when non-nil, replaces assignDiscoveryClientset in
	// resolveKubernetesAssignIdentity: it returns the Kubernetes client used
	// to discover an annotated ServiceAccount for a GCP identity "assign"
	// dispatch on the dispatch's resolved manager. Tests set it to a fake
	// clientset.
	assignKSAClientset func(mgr agent.Manager) (kubernetes.Interface, error)

	// agentOwnRuntimes memoises the runtime an existing agent's saved
	// profile resolves to (see ensureAgentOwnRuntime), keyed by project dir
	// and profile; agentOwnRuntimeGroup collapses concurrent resolutions of
	// one key into a single call. Failed runtime resolutions are not stored.
	agentOwnRuntimes     sync.Map
	agentOwnRuntimeGroup singleflight.Group
	// savedProfileFailures memoises a saved profile that does not resolve in
	// the loaded profile catalog, keyed by project dir and profile, and
	// savedProfileWarned records, per project dir, agent and profile, the
	// catalog whose failure was last logged at warn level (see
	// ensureAgentOwnRuntime).
	savedProfileFailures sync.Map
	savedProfileWarned   sync.Map
	// resolveProfileRuntime, when set, replaces VersionedSettings.ResolveRuntime
	// in ensureAgentOwnRuntime. Tests set it to count resolutions.
	resolveProfileRuntime func(vs *config.VersionedSettings, profile string) (config.V1RuntimeConfig, string, error)

	// workspaceLocks serializes operations on shared local paths (worktree
	// provisioning, project and agent file cleanup) with every server of
	// the process that shares it (workspace_locks.go).
	workspaceLocks     *WorkspaceLocks
	workspaceLocksOnce sync.Once

	// flatK8sIdentity is a flat instance's own Kubernetes GCP identity
	// policy, snapshotted when the server is built (flat_k8s_identity.go).
	flatK8sIdentity flatKubernetesIdentityPolicy

	// flatCloudRunIdentity is a flat instance's own Cloud Run GCP identity
	// policy, snapshotted when the server is built (flat_cloudrun_identity.go).
	flatCloudRunIdentity flatCloudRunIdentityPolicy

	// flatPolicy is a flat instance's settings policy (its runtime_target
	// defaults), snapshotted when the server is built and attached to
	// every request it serves (flat_instance.go).
	flatPolicy *config.FlatInstancePolicy

	// presentationSeq is the process-wide sequence of a flat instance's
	// presentation reports: every heartbeat service this server builds (one
	// per hub connection, rebuilt on re-initialisation) takes the next
	// value, so the sequence grows for the process life under one epoch
	// (the start time) and a rebuilt service is never fenced out by its own
	// earlier reports.
	presentationSeq atomic.Int64

	// NFS mount reconciler (nil when backend != "nfs")
	nfsMountReconciler *NFSMountReconciler
	// storageOverrides caches the StorageOverridesCheck result for /healthz.
	storageOverrides storageOverridesCache
	// layoutReport and layoutDegraded cache the broker's on-disk layout audit
	// result (pkg/brokerlayout) for /healthz and launch-time re-check.
	layoutReport       atomic.Pointer[brokerlayout.Report]
	layoutDegraded     atomic.Bool
	layoutRepairMuOnce sync.Once
	layoutRepairMu     chan struct{}
	// nfsHostOwned is set when nfsMountReconciler is the host mounter's:
	// the host runs its loop, this server never does.
	nfsHostOwned bool
	// hostSetupErr refuses an instance whose host-level setup failed (an
	// NFS requirement incompatible with another instance's).
	hostSetupErr error
	// exportIDs reads (or creates) the export identity marker reported in
	// the workspace storage descriptor.
	exportIDs exportIDProbe
	// NFS reconcile loop state (all unused when nfsMountReconciler is nil).
	// nfsStartupReconcileDone is closed once the loop's first pass has
	// finished; nfsReconcileStopped is closed when the loop exits.
	nfsStartupReconcileDone chan struct{}
	nfsReconcileStopped     chan struct{}
	nfsReconcileOnce        sync.Once
	// sharedDirsMigrateOnce, sharedDirsMigrateCancel, sharedDirsMigrateNotify,
	// and sharedDirsMigrateDone manage the background node-local shared-dir
	// migration loop (startSharedDirsMigrationHook).
	sharedDirsMigrateOnce     sync.Once
	sharedDirsMigrateCancel   context.CancelFunc
	sharedDirsMigrateNotify   chan struct{}
	sharedDirsMigrateDone     chan struct{}
	sharedDirsMigrateInterval time.Duration
	nfsReconcileCancel        context.CancelFunc
	// controlPathSweepOnce and controlPathSweepCancel run and stop the
	// running-agent control-path sweep (startControlPathSweep).
	controlPathSweepOnce   sync.Once
	controlPathSweepCancel context.CancelFunc
	// durationBackstopSweepOnce and durationBackstopSweepCancel run and stop
	// the background durationBackstopSweeper (ptone/scion#9372).
	durationBackstopSweepOnce   sync.Once
	durationBackstopSweepCancel context.CancelFunc
	// templateGCSweepOnce and templateGCSweepCancel run and stop the
	// background templateGCSweeper for runtimes implementing
	// runtime.TemplateGarbageCollector (e.g. Substrate ActorTemplate GC).
	templateGCSweepOnce   sync.Once
	templateGCSweepCancel context.CancelFunc
	// shareHealth is the project storage share's visibility on a shared
	// Layout, re-checked by startShareHealthLoop (share_health.go).
	shareHealth shareHealthState
	// nfsReconcileInterval overrides DefaultNFSReconcileInterval (tests).
	nfsReconcileInterval time.Duration

	// Dedicated request logger (nil = disabled)
	requestLogger *slog.Logger

	// Dedicated message logger for message audit trail (nil = uses messageLog fallback)
	dedicatedMessageLog *slog.Logger

	// Subsystem loggers for handler methods
	agentLifecycleLog *slog.Logger
	messageLog        *slog.Logger
	envSecretLog      *slog.Logger
}

// auxiliaryRuntime pairs a runtime with its manager for non-default
// runtimes, and with the runtime's build record (the zero value when the
// runtime was built without one).
type auxiliaryRuntime struct {
	Runtime scionrt.Runtime
	Manager agent.Manager
	Record  config.RuntimeBuildRecord
}

// New creates a new Runtime Broker API server. rec is rt's build record;
// a flat host instance passes the zero value.
func New(cfg ServerConfig, mgr agent.Manager, rt scionrt.Runtime, rec config.RuntimeBuildRecord) *Server {
	// Enable util debug logging when broker debug mode is on,
	// so that debug messages from pkg/agent (which use util.Debugf)
	// are visible in the broker's logs.
	if cfg.Debug {
		util.EnableDebug()
	}

	srv := &Server{
		config:            cfg,
		manager:           mgr,
		runtime:           rt,
		runtimeRecord:     rec,
		mux:               http.NewServeMux(),
		startTime:         time.Now(),
		version:           version.Short(),
		hubConnections:    make(map[string]*HubConnection),
		auxiliaryRuntimes: make(map[string]auxiliaryRuntime),

		// Defaults to the real profile-resolution path; tests substitute a
		// stub that does not require live cluster/network access (see
		// discoverAuxiliaryRuntimesForProjects and resolveManagerForOpts).
		resolveAuxiliaryRuntime: agent.ResolveRuntimeWithRecord,
		launchRegistry:          newLaunchRegistry(),
		startsInFlight:          newStartTracker(),
		retainedPurges:          newRetainedPurgeGuard(),
		pendingResume:           newPendingResumeRegistry(),
		launchInstanceID:        uuid.NewString(),

		// Subsystem loggers
		agentLifecycleLog: logging.Subsystem("broker.agent-lifecycle"),
		messageLog:        logging.Subsystem("broker.messages"),
		envSecretLog:      logging.Subsystem("broker.env-secrets"),
	}
	// A flat instance's own loggers carry its identity, so several
	// instances in one process log distinguishably without changing the
	// process-wide default logger.
	if fi := srv.flatInstance(); fi != nil {
		attrs := []any{slog.String(logging.AttrBrokerID, fi.Identity.RuntimeBrokerID), slog.String("instance", fi.Instance.Key)}
		srv.agentLifecycleLog = srv.agentLifecycleLog.With(attrs...)
		srv.messageLog = srv.messageLog.With(attrs...)
		srv.envSecretLog = srv.envSecretLog.With(attrs...)
	}

	srv.workspaceLocks = cfg.WorkspaceLocks
	if srv.workspaceLocks == nil {
		srv.workspaceLocks = NewWorkspaceLocks()
	}
	srv.stateDir = cfg.StateDir
	if srv.stateDir == "" {
		if dir, err := DefaultStateDir(cfg.BrokerID); errors.Is(err, brokercredentials.ErrBrokerIDNotPathElement) {
			srv.stateDirSetupErr = fmt.Errorf("runtime broker state directory: %w", err)
			slog.Error("Runtime Broker will not start", "error", srv.stateDirSetupErr)
		} else if err != nil {
			slog.Warn("Failed to resolve user home directory for state dir", "error", err)
		} else {
			srv.stateDir = dir
		}
	}
	// The state directory, a configured credentials file and a co-located
	// Hub's database are Runtime Broker control paths no agent may mount,
	// wherever they are configured (brokercontrol).
	registerControlPaths(cfg.BrokerID, srv.stateDir, cfg.BrokerCredentialsPath)
	if err := checkLayoutRoots(cfg); err != nil {
		srv.controlPathSetupErr = fmt.Errorf("runtime broker layout: %w", err)
		slog.Error("Runtime Broker will not start", "error", srv.controlPathSetupErr)
	}
	if fi := srv.flatInstance(); fi != nil {
		srv.flatK8sIdentity = newFlatKubernetesIdentityPolicy(fi)
		srv.flatCloudRunIdentity = newFlatCloudRunIdentityPolicy(fi)
		srv.flatPolicy = config.NewFlatInstancePolicy(fi.Instance)
	}
	if fi := srv.flatInstance(); fi != nil {
		// Fail closed: without an exact absence check a deleted agent's
		// record and slug could never be finished (a delete request is not
		// confirmed absence).
		if _, ok := rt.(scionrt.ResourceAbsenceChecker); !ok {
			srv.ownershipSetupErr = fmt.Errorf("flat Runtime Broker %s: its runtime (%T) cannot confirm that a deleted object is gone, so it cannot serve as a flat instance", fi.Identity.RuntimeBrokerID, rt)
			slog.Error("Flat Runtime Broker instance will not serve", "error", srv.ownershipSetupErr)
		}
	}
	if fi := srv.flatInstance(); fi != nil && srv.stateDir == "" {
		// Fail closed: without a state root there are no ownership records.
		srv.ownershipSetupErr = fmt.Errorf("flat Runtime Broker %s: no state directory for its ownership records", fi.Identity.RuntimeBrokerID)
		slog.Error("Flat Runtime Broker instance will not serve", "error", srv.ownershipSetupErr)
	}
	if fi := srv.flatInstance(); fi != nil && srv.stateDir != "" {
		// A flat instance owns only what its records and its reserved
		// label say it owns (ptone/scion#3274).
		srv.ownership = NewOwnershipStore(srv.stateDir, fi.Identity.RuntimeBrokerID)
		srv.ownership.SetConflicting(fi.ConflictingOwnershipKeys)
		srv.workspaceLocks.registerWorkspaceUser(srv, &workspaceUser{
			instance:            fi.Identity.RuntimeBrokerID,
			projectInUse:        srv.ownership.HasLiveAgents,
			slugReservation:     srv.ownership.SlugReservation,
			inspectableRuntimes: srv.sweptRuntimes,
		})
		if am, ok := mgr.(ownerScopedManager); !ok {
			// Fail closed: a manager that cannot be restricted to this
			// instance's objects would serve every instance's agents.
			srv.ownershipSetupErr = fmt.Errorf("flat Runtime Broker %s: its agent manager (%T) cannot be restricted to this instance's objects", fi.Identity.RuntimeBrokerID, mgr)
			slog.Error("Flat Runtime Broker instance will not serve", "error", srv.ownershipSetupErr)
		} else {
			am.SetOwner(agent.OwnerScope{RuntimeBrokerID: fi.Identity.RuntimeBrokerID,
				FileAgentOwned: srv.fileAgentOwned, EntryUnresolved: srv.ownership.ConflictingLabels,
				EntryPathTrusted: srv.trustedEntryProjectPath, LaunchHandleOwned: srv.launchHandleOwned,
				WorkspaceLock: srv.locks().Lock})
		}
	}
	srv.launchJournal = newLaunchJournal(srv.stateDir, srv.launchInstanceID, srv.agentLifecycleLog)
	// Remove attachment spools a crash left behind, before any message is
	// accepted (ptone/scion#4596).
	srv.initInboxSpool()

	// A host-bind instance of a host with a single NFS mount owner uses
	// that owner's reconciler (registered requirement, shared status, one
	// mounter); everything else builds its own below.
	hostNFS := cfg.NFSHostMounter != nil && cfg.NFSConfig != nil && len(cfg.NFSConfig.Shares) > 0 &&
		rt != nil && !NFSWarnOnlyRuntime(rt.Name())
	if hostNFS && srv.ownershipSetupErr != nil {
		// The instance refuses at StartServices, after the host mounter
		// has started; its requirement must not reach the union, which
		// cannot shrink once the mounter runs. It builds no reconciler
		// either.
		slog.Warn("Runtime Broker instance cannot serve; its NFS mount requirement is not registered", "error", srv.ownershipSetupErr)
	} else if hostNFS {
		key := cfg.BrokerID
		if fi := srv.flatInstance(); fi != nil {
			key = fi.Instance.Key
		}
		r, err := cfg.NFSHostMounter.Register(key, rt.Name(), cfg.NFSConfig)
		if err != nil {
			srv.hostSetupErr = err
			slog.Error("Runtime Broker instance will not serve", "error", err)
		} else if r != nil {
			srv.nfsMountReconciler = r
			srv.nfsHostOwned = true
			done := make(chan struct{})
			srv.nfsStartupReconcileDone = done
			go func() { <-cfg.NFSHostMounter.FirstPassDone(); close(done) }()
		}
	}

	// Initialize NFS mount reconciler when NFS storage is configured.
	// This only constructs the reconciler; its loop is started in Start().
	if !hostNFS && cfg.NFSConfig != nil && len(cfg.NFSConfig.Shares) > 0 {
		nfsLog := logging.Subsystem("broker.nfs-mount")
		checker := cfg.NFSMountChecker
		if checker == nil {
			checker = NewExecMountChecker(nfsLog)
		}
		srv.nfsMountReconciler = NewNFSMountReconciler(cfg.NFSConfig, checker, nfsLog)
		// On Kubernetes and Cloud Run the platform mounts the export into
		// the agent, so the broker never mounts it; it only verifies.
		if rt != nil && NFSWarnOnlyRuntime(rt.Name()) {
			srv.nfsMountReconciler.SetVerifyOnly(fmt.Sprintf(
				"the broker's default runtime is %s, so the broker does not mount it", rt.Name()))
		}
		srv.nfsStartupReconcileDone = make(chan struct{})
		srv.nfsReconcileStopped = make(chan struct{})
		slog.Info("NFS mount reconciler initialized",
			"shares", len(cfg.NFSConfig.Shares),
			"mountRoot", cfg.NFSConfig.MountRoot,
			"autoMount", cfg.NFSConfig.AutoMount,
			"brokerMounts", srv.nfsMountReconciler.MountsShares())
		if srv.nfsMountReconciler.MountsShares() {
			if err := srv.nfsMountReconciler.mountPrivilegeError(); err != nil {
				slog.Warn("server.workspace_storage.nfs.auto_mount is on but the broker cannot mount; shares are checked only",
					"reason", err)
			}
		}
	}

	// Initialize Hub integration if enabled. A flat instance that may not be
	// hosted here (no Hub in the same process) sets up no Hub connection at
	// all; Start refuses it.
	if cfg.HubEnabled && (cfg.HubEndpoint != "" || cfg.InMemoryCredentials != nil || srv.flatInstance().remoteActivated()) && srv.flatHostingError() == nil {
		if err := srv.initHubIntegration(); err != nil {
			slog.Warn("Failed to initialize Hub integration", "error", err)
		}
	}

	srv.registerRoutes()

	return srv
}

// DefaultStateDir is a Runtime Broker's state root when ServerConfig.StateDir
// is not set: ~/.scion/runtime-broker-state/<brokerID> ("default" when the
// ID is empty). An ID that is not a single path element is an error
// (brokercredentials.ErrBrokerIDNotPathElement).
func DefaultStateDir(brokerID string) (string, error) {
	if brokerID == "" {
		brokerID = "default"
	}
	if err := brokercredentials.ValidateBrokerIDPathElement(brokerID); err != nil {
		return "", err
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".scion", "runtime-broker-state", brokerID), nil
}

// RuntimeName returns the name of the currently active container runtime.
func (s *Server) RuntimeName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtime.Name()
}

// RuntimeIdentity returns the canonical identity of the currently active
// container runtime, including disambiguating policy fields such as Docker
// hardened mode, Kubernetes context/namespace/allowed_namespaces, and
// Substrate endpoint.
func (s *Server) RuntimeIdentity() string {
	s.mu.RLock()
	rt := s.runtime
	s.mu.RUnlock()
	return RuntimeIdentityOf(rt)
}

// RuntimeIdentityOf returns the canonical identity of rt, matching
// Server.RuntimeIdentity.
func RuntimeIdentityOf(rt scionrt.Runtime) string {
	if rt == nil {
		return ""
	}
	return auxiliaryRuntimeIdentity(rt)
}

// defaultPair returns one consistent snapshot of the broker's default
// manager, runtime and the runtime's build record, read under s.mu:
// SwapRuntime replaces all three together while requests are in flight. A
// caller that uses more than one takes one snapshot and uses it throughout,
// so it never pairs the old manager or record with the new runtime. Callers
// must not hold s.mu.
func (s *Server) defaultPair() (agent.Manager, scionrt.Runtime, config.RuntimeBuildRecord) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.manager, s.runtime, s.runtimeRecord
}

// currentManager returns the broker's default manager, read under s.mu
// (see defaultPair). Callers must not hold s.mu.
func (s *Server) currentManager() agent.Manager {
	mgr, _, _ := s.defaultPair()
	return mgr
}

// currentRuntime returns the broker's default runtime, read under s.mu
// (see defaultPair). Callers must not hold s.mu.
func (s *Server) currentRuntime() scionrt.Runtime {
	_, rt, _ := s.defaultPair()
	return rt
}

// SwapRuntime replaces the broker's container runtime and agent manager.
// This is called when the co-located hub detects a runtime configuration
// change (e.g. during onboarding) so the broker picks up the new engine
// without requiring a full server restart. Running heartbeat services are
// updated to use the new manager so they don't continue shelling out to
// the old (possibly missing) runtime binary. rec is rt's build record; it
// replaces the old runtime's record in the same critical section.
func (s *Server) SwapRuntime(rt scionrt.Runtime, rec config.RuntimeBuildRecord) {
	s.mu.Lock()
	old := s.runtime.Name()
	s.runtime = rt
	s.runtimeRecord = rec
	newMgr := agent.NewManager(rt)
	s.manager = newMgr
	s.mu.Unlock()

	// Propagate the new manager to all running heartbeat services so they
	// use the detected runtime binary instead of the stale one.
	s.hubMu.RLock()
	for _, conn := range s.hubConnections {
		conn.mu.RLock()
		hb := conn.Heartbeat
		conn.mu.RUnlock()
		if hb != nil {
			hb.SwapManager(newMgr)
			hb.SetDefaultRuntime(rt)
		}
	}
	s.hubMu.RUnlock()

	slog.Info("Runtime broker swapped container runtime",
		"old", old,
		"new", rt.Name(),
	)
}

// initHubIntegration opens the broker caches and the hub connections.
func (s *Server) initHubIntegration() error {
	if sc := s.config.SharedCaches; sc != nil {
		// A flat host's instance: its own partition of the file caches and
		// the host's shared GitHub resolution cache.
		fc, err := sc.forInstance(s.config.BrokerID)
		if err != nil {
			return fmt.Errorf("failed to open the instance's broker caches: %w", err)
		}
		s.cache, s.hcCache, s.skCache, s.ghResolutionCache = fc.templates, fc.harnessConfigs, fc.skills, sc.GitHub
		return s.initHubConnections()
	}
	cacheDir := s.config.TemplateCacheDir
	if cacheDir == "" {
		var err error
		if cacheDir, err = defaultTemplateCacheDir(); err != nil {
			return err
		}
	}
	// The template cache, and the harness-config and skill caches in
	// sibling directories so the content-addressed stores stay independent.
	fc, err := openFileCaches(cacheDir, s.config.TemplateCacheMaxSize)
	if err != nil {
		return err
	}
	s.cache, s.hcCache, s.skCache = fc.templates, fc.harnessConfigs, fc.skills
	// Hydrated templates are written below the template cache directory;
	// a template lookup accepts an absolute template directory only there.
	config.AddTemplateHydrationRoot(cacheDir)
	// The GitHub resolution cache holds resolution metadata, not file
	// content; nil is safe (resolution then runs uncached).
	s.ghResolutionCache = openGitHubResolutionCache()

	maxSize := s.config.TemplateCacheMaxSize
	if maxSize <= 0 {
		maxSize = templatecache.DefaultMaxSize
	}
	slog.Info("Broker caches initialized", "cache", cacheDir, "max_size_mb", maxSize/(1024*1024))
	return s.initHubConnections()
}

// initHubConnections sets up the hub connections (after the caches).
func (s *Server) initHubConnections() error {
	// 2. Initialize hub connections map (already done in New)

	// 3. Handle InMemoryCredentials -> "local" connection (co-located mode)
	if s.config.InMemoryCredentials != nil {
		creds := s.config.InMemoryCredentials
		if creds.Name == "" {
			creds.Name = "local"
		}
		conn, err := s.createHubConnection(creds.Name, creds)
		if err != nil {
			slog.Warn("Failed to create local hub connection", "error", err)
		} else {
			// Mark as co-located so heartbeat is handled by the internal DB loop
			// instead of the HTTP heartbeat service.
			conn.IsColocated = true

			// When the co-located Hub's storage backend is the local filesystem,
			// resolve resources by reading directly from disk — the backend IS
			// the source of truth, so no signed-URL/HTTP download or cache is
			// needed. A non-local co-located backend (e.g. GCS) hydrates through
			// the cache like any other broker.
			if stor := s.config.ColocatedStorage; stor != nil && stor.Provider() == storage.ProviderLocal {
				conn.LocalStorage = stor
				s.registerColocatedTemplateRoots(stor)
			}

			s.hubMu.Lock()
			s.hubConnections[creds.Name] = conn
			s.hubMu.Unlock()
			slog.Info("Created local hub connection (co-located mode)", "name", creds.Name, "brokerID", creds.BrokerID)
		}
	}

	// A flat instance is served only through the embedded registration's
	// in-memory credentials: it never loads the legacy multi-store,
	// broker-credentials.json or a config-derived connection, so the
	// steps below are skipped and no credential watcher is started.
	if s.isFlat() {
		// A validated remote activation connects only with the instance's
		// own credentials (contract R10).
		for i := range s.flatInstance().RemoteCredentials {
			c := s.flatInstance().RemoteCredentials[i]
			if c.Name == "" {
				c.Name = brokercredentials.DeriveHubName(c.HubEndpoint)
			}
			if _, exists := s.hubConnections[c.Name]; exists {
				continue
			}
			conn, err := s.createHubConnection(c.Name, &c)
			if err != nil {
				slog.Warn("Failed to create hub connection from instance credentials", "name", c.Name, "error", err)
				continue
			}
			s.hubMu.Lock()
			s.hubConnections[c.Name] = conn
			s.hubMu.Unlock()
		}
		s.buildAuthMiddleware()
		slog.Info("Hub integration initialized for flat Runtime Broker instance",
			"connections", len(s.hubConnections),
			"runtimeBrokerID", s.flatInstance().Identity.RuntimeBrokerID)
		return nil
	}

	// 4. Load MultiStore credentials
	s.multiCredStore = brokercredentials.NewMultiStore("")
	multiCreds, err := s.multiCredStore.List()
	if err != nil {
		slog.Warn("Failed to list multi-store credentials", "error", err)
	}

	for i := range multiCreds {
		c := &multiCreds[i]
		// Skip if already handled by InMemoryCredentials
		if _, exists := s.hubConnections[c.Name]; exists {
			continue
		}
		conn, err := s.createHubConnection(c.Name, c)
		if err != nil {
			slog.Warn("Failed to create hub connection", "name", c.Name, "error", err)
			continue
		}
		s.hubMu.Lock()
		s.hubConnections[c.Name] = conn
		s.hubMu.Unlock()
		slog.Info("Created hub connection from multi-store", "name", c.Name, "brokerID", c.BrokerID)
	}

	// 5. Legacy fallback: if no connections yet (except possibly "local"),
	// try loading from the legacy single-file Store
	if len(s.hubConnections) == 0 || (len(s.hubConnections) == 1 && s.config.InMemoryCredentials != nil) {
		s.tryLegacyCredentials()
	}

	// If we still have no connections, try creating one from config (bearer/dev-auth)
	if len(s.hubConnections) == 0 && s.config.HubEndpoint != "" {
		conn, err := s.createHubConnectionFromConfig()
		if err != nil {
			slog.Warn("Failed to create hub connection from config", "error", err)
		} else {
			name := brokercredentials.DeriveHubName(s.config.HubEndpoint)
			if name == "" {
				name = "default"
			}
			s.hubMu.Lock()
			s.hubConnections[name] = conn
			s.hubMu.Unlock()
		}
	}

	// 6. Build multi-key auth middleware from all connections' secret keys
	s.buildAuthMiddleware()

	// Update BrokerID from first connection if not already set
	if s.config.BrokerID == "" {
		s.hubMu.RLock()
		for _, conn := range s.hubConnections {
			if conn.BrokerID != "" {
				s.config.BrokerID = conn.BrokerID
				break
			}
		}
		s.hubMu.RUnlock()
	}

	slog.Info("Hub integration initialized",
		"connections", len(s.hubConnections),
		"shared_caches", s.config.SharedCaches != nil,
	)

	return nil
}

// registerColocatedTemplateRoots registers, as template hydration roots, the
// template directories of a co-located local storage backend, from which
// resolveLocalResource reads templates. Only the template subtrees are
// registered: the backend also holds agent workspace uploads, which must
// never be accepted as an absolute template directory.
func (s *Server) registerColocatedTemplateRoots(stor storage.Storage) {
	fsr, ok := stor.(localObjectResolver)
	if !ok {
		return
	}
	for _, p := range storage.ResourceRootPaths(s.config.ColocatedHubID, storage.ResourceKindTemplate) {
		config.AddTemplateHydrationRoot(fsr.ObjectFSPath(p))
	}
}

// createHubConnection creates a HubConnection from credentials.
func (s *Server) createHubConnection(name string, creds *brokercredentials.BrokerCredentials) (*HubConnection, error) {
	// Decode secret key
	var secretKey []byte
	if creds.SecretKey != "" {
		var err error
		secretKey, err = base64.StdEncoding.DecodeString(creds.SecretKey)
		if err != nil {
			return nil, fmt.Errorf("failed to decode secret key: %w", err)
		}
	}

	// Determine hub endpoint
	hubEndpoint := creds.HubEndpoint
	if hubEndpoint == "" {
		hubEndpoint = s.config.HubEndpoint
	}
	// No client is built for a hub this broker would reach unencrypted over
	// the network: the connection carries the broker's credentials and,
	// through the control channel and conduit, agent secrets.
	if err := config.CheckHubTransport(hubEndpoint); err != nil {
		return nil, fmt.Errorf("hub connection %q: %w", name, err)
	}

	// Build hub client options
	opts := buildHubClientOpts(creds, secretKey, hubEndpoint)

	// Resolve transport auth once and share between REST client and control channel
	var transportSrc transportauth.TokenSource
	var transportMode transportauth.HeaderMode
	src, mode, err := transportauth.ResolveBrokerTransport(creds.TransportMode, creds.TransportAudience, adcsource.New)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve transport auth: %w", err)
	}
	if src != nil {
		transportSrc = src
		transportMode = mode
		opts = append(opts, hubclient.WithTransportAuth(src, mode))
		slog.Info("Hub connection using transport auth", "name", name, "mode", creds.TransportMode)
	}

	client, err := hubclient.New(hubEndpoint, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Hub client: %w", err)
	}

	// Create hydrator + harness-config resolver using shared caches
	var hydrator *templatecache.Hydrator
	if s.cache != nil {
		hydrator = templatecache.NewHydrator(s.cache, client)
	}
	var hcResolver *templatecache.Resolver
	if s.hcCache != nil {
		hcResolver = templatecache.NewHarnessConfigResolver(s.hcCache, client)
	}

	conn := &HubConnection{
		Name:            name,
		HubEndpoint:     hubEndpoint,
		BrokerID:        creds.BrokerID,
		AuthMode:        creds.AuthMode,
		Credentials:     creds,
		SecretKey:       secretKey,
		TransportSource: transportSrc,
		TransportMode:   transportMode,
		HubClient:       client,
		Hydrator:        hydrator,
		HCResolver:      hcResolver,
		Status:          ConnectionStatusDisconnected,
	}

	return conn, nil
}

// createHubConnectionFromConfig creates a HubConnection from server config
// (bearer token or dev-auth), without file-based credentials. HubToken is an
// operator-configured bearer and is sent as configured. The server's dev
// token reaches the hub only through DevAuthHubOptions (loopback hubs only);
// a HubToken that is the dev token gets the same loopback rule.
func (s *Server) createHubConnectionFromConfig() (*HubConnection, error) {
	// The same transport rule as createHubConnection: the configured bearer
	// token is never sent unencrypted to a network host.
	if err := config.CheckHubTransport(s.config.HubEndpoint); err != nil {
		return nil, fmt.Errorf("hub connection from config: %w", err)
	}
	var opts []hubclient.Option

	switch {
	case s.config.HubToken != "" && isDevAuthToken(s.config.HubToken):
		if devTokenAllowedFor(s.config.HubEndpoint, "config") {
			opts = append(opts, hubclient.WithBearerToken(s.config.HubToken))
			slog.Info("Hub client using dev token authentication")
		}
	case s.config.HubToken != "":
		opts = append(opts, hubclient.WithBearerToken(s.config.HubToken))
		slog.Info("Hub client using bearer token authentication")
	default:
		opts = append(opts, DevAuthHubOptions(s.config.HubEndpoint, "config")...)
	}

	// Resolve transport auth once from env and share between REST client and control channel
	var transportSrc transportauth.TokenSource
	var transportMode transportauth.HeaderMode
	if src, err := transportauth.FromEnv(); src != nil && err == nil {
		transportSrc = src
		transportMode = transportauth.ModeFromEnv()
		opts = append(opts, hubclient.WithTransportAuth(src, transportMode))
	}

	client, err := hubclient.New(s.config.HubEndpoint, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Hub client: %w", err)
	}

	var hydrator *templatecache.Hydrator
	if s.cache != nil {
		hydrator = templatecache.NewHydrator(s.cache, client)
	}
	var hcResolver *templatecache.Resolver
	if s.hcCache != nil {
		hcResolver = templatecache.NewHarnessConfigResolver(s.hcCache, client)
	}

	conn := &HubConnection{
		Name:            "default",
		HubEndpoint:     s.config.HubEndpoint,
		BrokerID:        s.config.BrokerID,
		TransportSource: transportSrc,
		TransportMode:   transportMode,
		HubClient:       client,
		Hydrator:        hydrator,
		HCResolver:      hcResolver,
		Status:          ConnectionStatusDisconnected,
	}

	return conn, nil
}

// tryLegacyCredentials attempts to load from legacy single-file Store
// and migrate to the MultiStore.
func (s *Server) tryLegacyCredentials() {
	credPath := s.config.BrokerCredentialsPath
	if credPath == "" {
		credPath = brokercredentials.DefaultPath()
	}

	legacyStore := brokercredentials.NewStore(credPath)
	if !legacyStore.Exists() {
		return
	}

	slog.Info("Found legacy credentials file, migrating to multi-store", "path", credPath)

	// Migrate
	if err := s.multiCredStore.MigrateFromLegacy(credPath); err != nil {
		slog.Warn("Failed to migrate legacy credentials", "error", err)

		// Still try to load directly
		creds, err := legacyStore.Load()
		if err != nil {
			slog.Warn("Failed to load legacy credentials", "error", err)
			return
		}

		name := brokercredentials.DeriveHubName(creds.HubEndpoint)
		if name == "" {
			name = "default"
		}
		creds.Name = name

		conn, err := s.createHubConnection(name, creds)
		if err != nil {
			slog.Warn("Failed to create hub connection from legacy credentials", "error", err)
			return
		}
		s.hubMu.Lock()
		s.hubConnections[name] = conn
		s.hubMu.Unlock()
		return
	}

	// Reload from multi-store after migration
	multiCreds, err := s.multiCredStore.List()
	if err != nil {
		slog.Warn("Failed to list credentials after migration", "error", err)
		return
	}

	for i := range multiCreds {
		c := &multiCreds[i]
		if _, exists := s.hubConnections[c.Name]; exists {
			continue
		}
		conn, err := s.createHubConnection(c.Name, c)
		if err != nil {
			slog.Warn("Failed to create hub connection after migration", "name", c.Name, "error", err)
			continue
		}
		s.hubMu.Lock()
		s.hubConnections[c.Name] = conn
		s.hubMu.Unlock()
		slog.Info("Created hub connection from migrated credentials", "name", c.Name, "brokerID", c.BrokerID)
	}
}

// buildAuthMiddleware creates or rebuilds the multi-key auth middleware
// from all hub connections' secret keys.
func (s *Server) buildAuthMiddleware() {
	// Runs from the credential watcher and from reinitialize goroutines;
	// one at a time, each from a fresh read, so an older read cannot
	// overwrite a newer one.
	s.authMiddlewareMu.Lock()
	defer s.authMiddlewareMu.Unlock()

	s.hubMu.RLock()
	var keys []secretKeyEntry
	for _, conn := range s.hubConnections {
		if secretKey := conn.snapshot().SecretKey; len(secretKey) > 0 {
			keys = append(keys, secretKeyEntry{
				hubName:   conn.Name,
				secretKey: secretKey,
			})
		}
	}
	s.hubMu.RUnlock()

	if !s.config.BrokerAuthEnabled {
		s.brokerAuthMiddleware.Store(nil)
		return
	}

	mw := s.brokerAuthMiddleware.Load()
	if mw == nil {
		// Never set up: leave it unset until there is something to set
		// it up with. Once set up, it stays in place even if every
		// connection's settings are removed later, so handlers already
		// built keep using it.
		if len(keys) == 0 {
			return
		}
		mw = NewMultiKeyBrokerAuthMiddleware(
			true,
			5*time.Minute,
			!s.config.BrokerAuthStrictMode,
		)
		if s.config.BrokerAuthStrictMode {
			slog.Info("Broker auth middleware enabled (strict mode)", "key_count", len(keys))
		} else {
			slog.Info("Broker auth middleware enabled (permissive mode)", "key_count", len(keys))
		}
	}

	mw.UpdateKeys(keys)
	s.brokerAuthMiddleware.Store(mw)
}

// UpdateLocalBrokerSecret atomically swaps the in-memory "local" co-located
// Hub connection's HMAC secret for both outbound signing (HubClient, hydrator,
// and any active control channel/heartbeat/conduit services) and inbound
// MultiKeyBrokerAuthMiddleware verification without restarting the server.
// Secret bytes are never logged.
func (s *Server) UpdateLocalBrokerSecret(secretKeyB64 string) error {
	if secretKeyB64 == "" {
		return errors.New("secret key is required")
	}
	secretKey, err := base64.StdEncoding.DecodeString(secretKeyB64)
	if err != nil {
		return fmt.Errorf("failed to decode secret key: %w", err)
	}
	if len(secretKey) == 0 {
		return errors.New("secret key is empty")
	}

	s.hubMu.RLock()
	conn := s.hubConnections["local"]
	s.hubMu.RUnlock()
	if conn == nil {
		return errors.New("local hub connection not initialized")
	}

	conn.lifecycleMu.Lock()
	defer conn.lifecycleMu.Unlock()

	conn.mu.RLock()
	closed := conn.closed
	oldCreds := conn.Credentials
	oldSecret := conn.SecretKey
	hubEndpoint := conn.HubEndpoint
	brokerID := conn.BrokerID
	authMode := conn.AuthMode
	transportSrc := conn.TransportSource
	transportMode := conn.TransportMode
	startCtx := conn.startCtx
	wasRunning := conn.ControlChannel != nil || conn.ccCancel != nil || conn.Heartbeat != nil || conn.conduitCancel != nil
	conn.mu.RUnlock()

	if closed {
		return nil
	}
	if subtle.ConstantTimeCompare(oldSecret, secretKey) == 1 {
		return nil
	}

	var newCreds brokercredentials.BrokerCredentials
	if oldCreds != nil {
		newCreds = *oldCreds
	} else {
		newCreds = brokercredentials.BrokerCredentials{
			Name:        conn.Name,
			BrokerID:    brokerID,
			HubEndpoint: hubEndpoint,
			AuthMode:    authMode,
		}
	}
	newCreds.SecretKey = secretKeyB64
	if newCreds.Name == "" {
		newCreds.Name = "local"
	}

	opts := buildHubClientOpts(&newCreds, secretKey, hubEndpoint)
	if transportSrc != nil {
		opts = append(opts, hubclient.WithTransportAuth(transportSrc, transportMode))
	}
	client, err := hubclient.New(hubEndpoint, opts...)
	if err != nil {
		return fmt.Errorf("failed to create Hub client: %w", err)
	}

	var hydrator *templatecache.Hydrator
	if s.cache != nil {
		hydrator = templatecache.NewHydrator(s.cache, client)
	}
	var hcResolver *templatecache.Resolver
	if s.hcCache != nil {
		hcResolver = templatecache.NewHarnessConfigResolver(s.hcCache, client)
	}

	if wasRunning {
		conn.stop()
	}

	conn.mu.Lock()
	conn.Credentials = &newCreds
	conn.SecretKey = secretKey
	conn.HubClient = client
	if hydrator != nil {
		conn.Hydrator = hydrator
	}
	if hcResolver != nil {
		conn.HCResolver = hcResolver
	}
	conn.mu.Unlock()

	s.buildAuthMiddleware()

	if wasRunning {
		restartCtx := startCtx
		if restartCtx == nil {
			restartCtx = context.Background()
		}
		if restartCtx.Err() == nil {
			if err := conn.start(restartCtx, s); err != nil {
				return fmt.Errorf("failed to restart local hub connection services: %w", err)
			}
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" || strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authKeyCount() int {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	count := 0
	for _, conn := range s.hubConnections {
		if len(conn.snapshot().SecretKey) > 0 {
			count++
		}
	}
	return count
}

func (s *Server) validateBrokerAuthStartup() error {
	strictAuthConfigured := s.config.BrokerAuthEnabled && s.config.BrokerAuthStrictMode
	hasKeys := s.authKeyCount() > 0
	loopbackOnly := isLoopbackHost(s.config.Host)

	// Hub-connected brokers without keys are in a "pending registration" state.
	// They must be allowed to start so that `scion broker register` can reach
	// the local health endpoint and complete the HMAC key exchange.
	// The credential watcher will pick up keys once registration finishes.
	if s.config.HubEnabled && !hasKeys {
		if !loopbackOnly {
			return fmt.Errorf("runtime broker API bound to %q in hub mode requires HMAC auth keys; register first on loopback or provide credentials", s.config.Host)
		}
		slog.Warn("Runtime Broker starting in hub mode without HMAC keys — pending registration; only health endpoints are served until keys are loaded",
			"host", s.config.Host,
			"hint", "run 'scion runtime-broker register' to complete setup",
		)
		s.warnCORSWildcard()
		return nil
	}

	// Non-loopback listeners must not run without strict broker auth and keys.
	if !loopbackOnly && (!strictAuthConfigured || !hasKeys) {
		return fmt.Errorf("runtime broker API bound to %q requires strict broker auth with valid HMAC keys", s.config.Host)
	}

	// Loopback-only listeners may start without keys or strict auth, but emit
	// a warning. With broker auth enabled and no keys, the auth gate serves
	// only the health endpoints.
	switch {
	case loopbackOnly && s.config.BrokerAuthEnabled && !hasKeys:
		slog.Warn("Runtime Broker has no HMAC keys; only health endpoints are served until keys are loaded",
			"host", s.config.Host,
			"brokerAuthStrictMode", s.config.BrokerAuthStrictMode,
		)
	case loopbackOnly && (!strictAuthConfigured || !hasKeys):
		slog.Warn("Runtime Broker API is loopback-only and running without strict broker auth",
			"host", s.config.Host,
			"brokerAuthEnabled", s.config.BrokerAuthEnabled,
			"brokerAuthStrictMode", s.config.BrokerAuthStrictMode,
			"authKeys", s.authKeyCount(),
		)
	}

	s.warnCORSWildcard()
	return nil
}

// warnCORSWildcard logs a warning when the broker's CORS settings allow
// every origin. CORS is off by default; a wildcard is only ever set
// explicitly by the operator.
func (s *Server) warnCORSWildcard() {
	if !s.config.CORSEnabled {
		return
	}
	for _, o := range s.config.CORSAllowedOrigins {
		if o == "*" {
			slog.Warn("Runtime Broker CORS allows every origin (server.broker.cors.allowed_origins contains \"*\"); list the origins that need cross-origin access instead",
				"host", s.config.Host)
			return
		}
	}
}

// SetWorkspaceDownloader replaces the GCS download used to bootstrap an
// agent workspace from a hub workspace upload. nil restores the default.
// This is useful for testing.
func (s *Server) SetWorkspaceDownloader(fn func(ctx context.Context, bucket, prefix, localPath string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaceDownload = fn
}

// workspaceDownloader returns the GCS workspace bootstrap download.
func (s *Server) workspaceDownloader() func(ctx context.Context, bucket, prefix, localPath string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.workspaceDownload != nil {
		return s.workspaceDownload
	}
	return gcp.SyncFromGCS
}

// SetRequestLogger sets the dedicated request logger.
func (s *Server) SetRequestLogger(l *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestLogger = l
}

// SetMessageLogger sets the dedicated message audit logger.
func (s *Server) SetMessageLogger(l *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dedicatedMessageLog = l
}

// SetHubClient sets the Hub client for template hydration.
// This is useful for testing or when the client is configured externally.
func (s *Server) SetHubClient(client hubclient.Client) {
	s.hubMu.Lock()
	defer s.hubMu.Unlock()

	// Update or create the "default" connection
	conn, ok := s.hubConnections["default"]
	if !ok {
		conn = &HubConnection{
			Name:   "default",
			Status: ConnectionStatusDisconnected,
		}
		s.hubConnections["default"] = conn
	}
	conn.HubClient = client
	if s.cache != nil {
		conn.Hydrator = templatecache.NewHydrator(s.cache, client)
	}
	if s.hcCache != nil {
		conn.HCResolver = templatecache.NewHarnessConfigResolver(s.hcCache, client)
	}
}

// SetTemplateCache sets the template cache.
// This is useful for testing or when the cache is configured externally.
func (s *Server) SetTemplateCache(cache *templatecache.Cache) {
	s.cache = cache
	if cache != nil {
		// Templates hydrated into this cache are accepted as absolute
		// template directories (config.AddTemplateHydrationRoot).
		config.AddTemplateHydrationRoot(cache.Dir())
	}
	s.hubMu.Lock()
	defer s.hubMu.Unlock()
	for _, conn := range s.hubConnections {
		if conn.HubClient != nil {
			conn.Hydrator = templatecache.NewHydrator(cache, conn.HubClient)
			if s.hcCache != nil {
				conn.HCResolver = templatecache.NewHarnessConfigResolver(s.hcCache, conn.HubClient)
			}
		}
	}
}

// GetHydrator returns the template hydrator from the first available connection.
func (s *Server) GetHydrator() *templatecache.Hydrator {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	for _, conn := range s.hubConnections {
		if conn.Hydrator != nil {
			return conn.Hydrator
		}
	}
	return nil
}

// Listening returns a channel that is closed once Start has bound its HTTP
// listener. It is never closed when the bind fails. A server start uses it
// to release the 'runtime-broker convert' host lock only after the
// broker's own listener is up.
func (s *Server) Listening() <-chan struct{} { return s.listening.ch() }

// Start starts the broker's services and its own HTTP listener, and blocks
// until ctx is done (then shuts down) or the listener fails.
func (s *Server) Start(ctx context.Context) error {
	if err := s.startServices(ctx, true); err != nil {
		return err
	}

	addr := s.httpServer.Addr
	if addr == "" {
		addr = ":http"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = s.Shutdown(context.Background())
		return err
	}
	s.listening.mark()

	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.mu.RLock()
		shutdownContext := s.shutdownContext
		s.mu.RUnlock()
		sctx, cancel := context.Background(), context.CancelFunc(func() {})
		if shutdownContext != nil {
			sctx, cancel = shutdownContext()
		}
		defer cancel()
		return s.Shutdown(sctx)
	}
}

// SetShutdownContext sets the function that returns the context Start
// passes to Shutdown once its ctx ends, so the process can bound the
// broker's shutdown by its own shutdown budget (ptone/scion#5054);
// Shutdown's ShutdownDeadline still applies within it. Nil (the default):
// context.Background(). Call it before Start.
func (s *Server) SetShutdownContext(fn func() (context.Context, context.CancelFunc)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdownContext = fn
}

// Started reports whether the server's services were started.
func (s *Server) Started() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.servicesStarted
}

// StartServices starts everything Start does except the HTTP listener: hub
// connections (control channel, heartbeat), NFS checks and the credential
// watcher. It returns once they are started. A host that owns the listener
// (several Runtime Broker instances in one process) serves Handler itself
// and calls Shutdown when done.
func (s *Server) StartServices(ctx context.Context) error {
	return s.startServices(ctx, false)
}

// warnIfVersionUnknown logs a warning when the broker binary carries no usable
// build version ("", "unknown", or "dev"), because the hub will flag it with
// broker_version_unknown rather than being able to verify version parity.
func (s *Server) warnIfVersionUnknown() {
	if s.version == "" || s.version == "unknown" || s.version == "dev" {
		slog.Warn("Runtime Broker binary has no build version; the hub will report its version as unknown",
			"version", s.version,
			"hint", "rebuild with -buildvcs=true or -ldflags -X github.com/GoogleCloudPlatform/scion/pkg/version.Commit=<sha>",
		)
	}
}

// startServices is Start without serving; withListener also builds the
// server's own http.Server.
func (s *Server) startServices(ctx context.Context, withListener bool) error {
	// A flat instance is served only co-located with its Hub or after the
	// host validated its remote activation
	// (flat_runtime_broker_remote_unsupported otherwise); refuse before
	// serving, connecting or accepting any dispatch.
	if err := s.flatHostingError(); err != nil {
		return err
	}
	if s.ownershipSetupErr != nil {
		return s.ownershipSetupErr
	}
	if s.stateDirSetupErr != nil {
		return s.stateDirSetupErr
	}
	if s.controlPathSetupErr != nil {
		return s.controlPathSetupErr
	}
	if s.hostSetupErr != nil {
		return s.hostSetupErr
	}

	s.sweepMoveBundleScratch()

	// Sweep any stale host-side SSH git temp key directories left behind by a
	// previous crashed broker process (best-effort; counts only).
	if removed, failed := util.SweepStaleHostGitSSHDirs(util.DefaultStaleHostGitSSHDirAge); removed > 0 || failed > 0 {
		slog.Info("swept stale host git ssh temp directories", "removed", removed, "failed", failed)
	}

	// Reconcile persisted app snapshot leases against live runtime containers
	// so leases for containers that no longer exist are dropped (design §4.5).
	s.reconcileAppSnapshotLeases(ctx)

	s.mu.Lock()
	s.startTime = time.Now()
	s.servicesStarted = true
	if err := s.validateBrokerAuthStartup(); err != nil {
		s.mu.Unlock()
		return err
	}

	if withListener {
		s.httpServer = &http.Server{
			Addr:         fmt.Sprintf("%s:%d", s.config.Host, s.config.Port),
			Handler:      s.applyMiddleware(s.mux),
			ReadTimeout:  s.config.ReadTimeout,
			WriteTimeout: s.config.WriteTimeout,
		}
	}
	s.mu.Unlock()

	slog.Info("Runtime Broker API server starting",
		"host", s.config.Host,
		"port", s.config.Port,
	)
	s.warnIfVersionUnknown()
	if s.config.Debug {
		slog.Debug("Broker details",
			"brokerID", s.config.BrokerID,
			"brokerName", s.config.BrokerName,
			"hub_endpoint", s.config.HubEndpoint,
			"hub_connections", len(s.hubConnections),
		)
	}

	// Runtime broker boot hook: warn about legacy environment variables
	// scion no longer reads, before scanning projects/. This is the
	// broker-boot half of the legacy-migration hook points;
	// the CLI equivalent is Execute()/rootCmd.PersistentPreRunE in
	// cmd/root.go (skipped for "start" under the "server"/"runtime-broker"
	// subtree — this hook reports instead), and the hub equivalent is
	// cmd/server_foreground.go:runServerStart. Both this hook and the hub's
	// share config's process-wide sync.Once (WarnRemovedLegacyEnvOnce), so
	// a combined `--enable-hub --enable-runtime-broker` process reports
	// once, not twice. On-disk layout migration is expected to run at this
	// same hook point.
	config.WarnRemovedLegacyEnvOnce(os.Getenv, config.NewSlogReporter())
	// Legacy settings and marker key migration (as projects load) reports
	// through slog here too. This is already the default, but set it
	// explicitly so all three boot hooks (CLI, hub, broker) are visible at
	// their call sites.
	config.SetProjectMigrationReporter(config.NewSlogReporter())
	// Migrate the global ~/.scion layout before scanning projects/ below.
	if globalDir, err := config.GetGlobalDir(); err == nil {
		config.MigrateLegacyGlobalLayoutOnce(globalDir, config.NewSlogReporter())
		if err := s.scanBrokerLayoutAtStartup(globalDir); err != nil {
			return err
		}
	} else {
		slog.Warn("skipping legacy layout migration: could not resolve global directory", "error", err)
	}

	// Check (and, with nfs.auto_mount, mount) the configured NFS shares.
	// This runs in the background: an NFS mount or mountpoint check against
	// an unreachable server can block for minutes, and a failed mount must
	// not delay or stop the broker from serving projects that do not use
	// NFS. Until the first pass finishes, /healthz reports the shares as not
	// reconciled.
	s.startNFSReconcileLoop(ctx)
	s.startShareHealthLoop(ctx)

	// Re-check the binds of agents already running, now and periodically,
	// against the Runtime Broker control paths (controlPathSweeper).
	s.startControlPathSweep(ctx)

	// Sweep all scion-managed runtimes every 60s for expired max_duration
	// deadlines (durationBackstopSweeper, ptone/scion#9372).
	s.startDurationBackstopSweep(ctx)

	// Periodically garbage-collect unused backend templates (such as
	// Substrate ActorTemplates) on runtimes implementing
	// runtime.TemplateGarbageCollector.
	s.startTemplateGCSweep(ctx)

	// Purge agent homes a home reset moved aside that an interrupted purge
	// left behind (background, once per process; ptone/scion#7757).
	go func() {
		if globalDir, err := config.GetGlobalDir(); err == nil {
			agent.PurgeResetHomeResidueUnder(globalDir, s.agentLifecycleLog)
		}
	}()

	// Start all hub connections' services. Start is called without
	// s.hubMu held: it takes the connection's lifecycle lock and, inside,
	// s.hubMu itself.
	for _, conn := range s.hubConnectionList() {
		if err := conn.Start(ctx, s); err != nil {
			slog.Error("Failed to start hub connection", "name", conn.Name, "error", err)
		}
	}

	if s.onHubConnectionsStarted != nil {
		s.onHubConnectionsStarted()
	}

	// Log a summary of all hub connections
	s.logHubConnections()

	// Start credential watcher for dynamic reload
	if s.config.HubEnabled && s.multiCredStore != nil {
		s.startCredentialWatcher(ctx)
	}

	// Discover auxiliary runtimes (e.g. Kubernetes) from project settings
	// so that agents running on non-default runtimes can be found after
	// a broker restart, then report and clean up the async launches a
	// previous process of this broker left in its journal (design wave 3
	// §1 C-c), which need the discovered managers. Both run in the
	// background AFTER the hub connections start: a profile whose runtime
	// is slow or unreachable must not delay the control channel
	// (ptone/scion#7010; see startAuxiliaryRuntimeDiscovery). A flat
	// instance serves only its single target and never resolves profiles,
	// so it has no auxiliary runtimes and recovers its launches here.
	if s.isFlat() {
		s.recoverLaunches()
	} else {
		s.startAuxiliaryRuntimeDiscovery(ctx)
	}

	// Move shared dirs this broker kept node-local onto the shared tree
	// its Layout now places them on (background, with retry while running
	// containers bind a legacy source). Started after
	// startAuxiliaryRuntimeDiscovery so the initial pass can wait briefly for
	// auxiliary runtimes before inspecting container bind mounts.
	s.startSharedDirsMigrationHook(ctx)

	return nil
}

// startNFSReconcileLoop starts the NFS reconciler's background loop (see
// NFSMountReconciler.Run). It is a no-op when NFS is not configured, and
// starts at most one loop per Server. The loop stops when ctx is cancelled
// or Shutdown is called.
func (s *Server) startNFSReconcileLoop(ctx context.Context) {
	if s.nfsMountReconciler == nil || s.nfsHostOwned {
		return // none, or the host mounter runs it
	}
	s.nfsReconcileOnce.Do(func() {
		loopCtx, cancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.nfsReconcileCancel = cancel
		s.mu.Unlock()
		go func() {
			defer close(s.nfsReconcileStopped)
			s.nfsMountReconciler.Run(loopCtx, s.nfsReconcileInterval, func() {
				s.logNFSStartupResult()
				close(s.nfsStartupReconcileDone)
			})
		}()
	})
}

// logNFSStartupResult logs the outcome of the first reconcile pass. Failures
// are recorded per share (surfaced in /healthz and by scion doctor) and
// never stop the broker.
func (s *Server) logNFSStartupResult() {
	r := s.nfsMountReconciler
	if r.IsHealthy() {
		slog.Info("NFS mounts checked at startup",
			"status", r.HealthCheckString(), "autoMount", r.AutoMount())
		return
	}
	if r.UnhealthyAdvisoryOnly() {
		slog.Warn("NFS mount-table check failed at startup; advisory on this broker, which does not mount the share, and the share directory is visible",
			"detail", r.HealthCheckString(), "autoMount", r.AutoMount())
		return
	}
	slog.Error("NFS mounts unhealthy at startup; the broker keeps serving",
		"detail", r.HealthCheckString(), "autoMount", r.AutoMount())
}

// ghResolutionCacheCloseTimeout bounds how long Shutdown waits for
// background refreshes of the GitHub resolution cache before writing it to
// disk (see GitHubResolutionCache.Close).
const ghResolutionCacheCloseTimeout = 10 * time.Second

// Shutdown gracefully shuts down the server.
func (s *Server) Shutdown(ctx context.Context) error {
	// Stop the background auxiliary runtime discovery pass, bounded: it
	// registers nothing more and skips launch recovery (ptone/scion#7010).
	s.stopAuxiliaryRuntimeDiscovery()

	// Stop the heartbeat service account report's background discovery.
	s.saDiscovery().stop()

	// Cancel any in-flight move-bundle export/import jobs.
	if reg := s.moveBundleJobs.Load(); reg != nil {
		reg.cancelAll()
	}

	// Stop any pending wake-resume TTL fallback timers.
	s.pendingResume.close()

	// Close the resolution cache: wait, within a bound, for background
	// refreshes still running, then write any entries still waiting for
	// their delayed write. Deferred so it runs on every return path, and
	// after the HTTP server has drained, when in-flight requests have
	// finished adding to it.
	//
	// parentCtx keeps the caller's ctx: ctx is reassigned below to the
	// drain timeout, whose cancel runs before this deferred func, so a
	// bound derived from it would already be cancelled here.
	parentCtx := ctx
	defer func() {
		if s.ghResolutionCache == nil || s.config.SharedCaches != nil {
			return // none, or the host's, which the host closes
		}
		closeCtx, cancel := context.WithTimeout(parentCtx, ghResolutionCacheCloseTimeout)
		defer cancel()
		if err := s.ghResolutionCache.Close(closeCtx); err != nil {
			slog.Warn("GitHub resolution cache closed before background refreshes finished", "error", err)
		}
	}()

	// Stop credential watcher
	s.mu.RLock()
	srv := s.httpServer
	credWatcherStop := s.credWatcherStop
	s.mu.RUnlock()

	if credWatcherStop != nil {
		slog.Info("Stopping credential watcher...")
		close(credWatcherStop)
	}

	// Stop the NFS reconcile loop. Cancelling its context kills a mount
	// command in progress (its whole process group), so the loop ends
	// promptly; it is not waited for.
	s.mu.RLock()
	nfsCancel := s.nfsReconcileCancel
	s.mu.RUnlock()
	if nfsCancel != nil {
		nfsCancel()
	}
	s.mu.RLock()
	sweepCancel := s.controlPathSweepCancel
	backstopCancel := s.durationBackstopSweepCancel
	templateGCCancel := s.templateGCSweepCancel
	s.mu.RUnlock()
	if sweepCancel != nil {
		sweepCancel()
	}
	if backstopCancel != nil {
		backstopCancel()
	}
	if templateGCCancel != nil {
		templateGCCancel()
	}
	s.stopSharedDirsMigrationHook()
	s.stopShareHealthLoop()

	// Cancel every start still running on a start, restart or create
	// handler and wait for Run's deferred cleanup, before the hub
	// connections and the HTTP server drain, so no start outlives the
	// starts this process last reported in flight.
	// One deadline covers both this wait and the HTTP drain below.
	ctx, cancel := context.WithTimeout(ctx, shutdownDeadline)
	defer cancel()
	// First refuse new creates, starts and restarts and report the async
	// launches in flight as broker_restarted, within launchDrainMax of the
	// same deadline (design wave 3 §1 C-e). What is not delivered by then
	// stays in the launch journal for the next boot.
	s.DrainLaunches(ctx, launchDrainMax)
	defer s.launchJournal.Close()
	if !s.startsInFlight.cancelAllAndWait(ctx) {
		s.agentLifecycleLog.Warn("Shutdown proceeding before every cancelled start finished its cleanup")
	}

	// Stop all hub connections for good, without s.hubMu held (see
	// Start). A Start or reinitialize still queued on a connection does
	// nothing once it is closed.
	for _, conn := range s.hubConnectionList() {
		conn.close()
	}

	if srv == nil {
		return nil
	}

	slog.Info("Runtime Broker API server shutting down...")

	return srv.Shutdown(ctx)
}

// hubConnectionList returns the current hub connections, read under
// s.hubMu, so callers can run lifecycle operations without holding it.
func (s *Server) hubConnectionList() []*HubConnection {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	conns := make([]*HubConnection, 0, len(s.hubConnections))
	for _, conn := range s.hubConnections {
		conns = append(conns, conn)
	}
	return conns
}

// Handler returns the HTTP handler for the server.
// This is useful for testing without starting a listener.
func (s *Server) Handler() http.Handler {
	return s.applyMiddleware(s.mux)
}

// PrefixedHandler serves this server's routes under prefix (for example
// "/instances/<runtimeBrokerID>"), for a host that runs several Runtime
// Broker instances behind one listener (ptone/scion#3273). The broker
// authentication verifies the request signature over the full, prefixed
// path the Hub signed; only then is the prefix removed and the request
// handled exactly as Handler would handle the unprefixed path. The health
// endpoints under the prefix stay unauthenticated. A path outside the prefix
// is 404.
func (s *Server) PrefixedHandler(prefix string) http.Handler {
	prefix = strings.TrimSuffix(prefix, "/")
	inner := http.StripPrefix(prefix, s.innerMiddleware(s.mux))
	authenticated := s.outerMiddleware(inner)
	health := otelhttp.NewHandler(inner, "broker")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
			http.NotFound(w, r)
			return
		}
		if rest == "/healthz" || rest == "/readyz" {
			health.ServeHTTP(w, r)
			return
		}
		authenticated.ServeHTTP(w, r)
	})
}

// getAuxiliaryManagers returns the managers for all registered auxiliary runtimes.
func (s *Server) getAuxiliaryManagers() []agent.Manager {
	entries := s.sortedAuxiliaryRuntimes()
	managers := make([]agent.Manager, 0, len(entries))
	for _, aux := range entries {
		managers = append(managers, aux.Manager)
	}
	return managers
}

// namedAuxiliaryRuntime pairs an auxiliaryRuntime with the identity key it is
// stored under, for callers (logging, debugging) that want both.
type namedAuxiliaryRuntime struct {
	identity string
	auxiliaryRuntime
}

// sortedAuxiliaryRuntimes returns a snapshot of the currently registered
// auxiliary runtimes ordered by identity key. More than one auxiliary
// runtime of the same type can be registered (see
// auxiliaryRuntimeIdentity), so first-match-wins consumers (LookupAgent,
// resolveAgentRuntimeTarget, and LookupContainerID via auxListAgentsSorted,
// which sorts the same keys) need a deterministic iteration order — the
// same pattern resolveDeleteTarget already used for its manager list —
// rather than depending on Go's randomized map order.
func (s *Server) sortedAuxiliaryRuntimes() []namedAuxiliaryRuntime {
	s.auxiliaryRuntimesMu.RLock()
	defer s.auxiliaryRuntimesMu.RUnlock()

	keys := make([]string, 0, len(s.auxiliaryRuntimes))
	for k := range s.auxiliaryRuntimes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	entries := make([]namedAuxiliaryRuntime, 0, len(keys))
	for _, k := range keys {
		entries = append(entries, namedAuxiliaryRuntime{identity: k, auxiliaryRuntime: s.auxiliaryRuntimes[k]})
	}
	return entries
}

// discoverAuxiliaryRuntimes scans project settings for runtime profiles that
// resolve to a runtime different from the broker's default. Any discovered
// non-default runtimes are registered as auxiliary runtimes so that agents
// running on them (e.g. Kubernetes pods) can be found after a broker restart.
//
// Linked projects elsewhere on disk are not scanned here; their runtime
// profiles are registered on first use, so the running-agent control-path
// sweep (controlPathSweeper) reaches their agents only from then on. Scanning
// the project dirs this broker has local agent state for is a follow-up (see
// the Limitations in the Volume Source Restrictions reference).
func (s *Server) discoverAuxiliaryRuntimes(ctx context.Context) {
	// Collect project paths to scan
	var projectPaths []string

	// Hub-managed projects: ~/.scion/projects/<slug>/.scion/
	globalDir, err := config.GetGlobalDir()
	if err == nil {
		projectsDir := filepath.Join(globalDir, "projects")
		entries, err := os.ReadDir(projectsDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				scionDir := filepath.Join(projectsDir, e.Name(), ".scion")
				if _, err := os.Stat(scionDir); err == nil {
					projectPaths = append(projectPaths, scionDir)
				}
			}
		}
	}

	// Hub-managed projects on shared project storage that this broker has
	// agent state for (sharedProjectsWithLocalAgents).
	projectPaths = append(projectPaths, s.sharedProjectsWithLocalAgents()...)

	// Current project dir
	if pd, _ := config.GetResolvedProjectDir(""); pd != "" {
		projectPaths = append(projectPaths, pd)
	}

	s.discoverAuxiliaryRuntimesForProjectsCtx(ctx, projectPaths)
}

// logUnresolvedAuxiliaryProfile reports a settings profile whose runtime
// could not be built during auxiliary runtime discovery
// (ptone/scion#3605). For the active profile that is a warning. Any other
// profile (for example a Kubernetes profile on a host without cluster
// access) is reported at Info with a hint: it only matters if agents use it.
func logUnresolvedAuxiliaryProfile(profileName, activeProfile string, resolved scionrt.Runtime) {
	var cause error
	if er, ok := resolved.(*scionrt.ErrorRuntime); ok {
		cause = er.Err
	}
	if profileName == activeProfile {
		slog.Warn("Failed to resolve the runtime of the active profile", "profile", profileName, "error", cause)
		return
	}
	slog.Info("Runtime of a non-active profile is not available on this broker; agents that use it are not found until it resolves",
		"profile", profileName, "error", cause,
		"hint", "fix the profile's runtime configuration if agents use it, or remove the profile")
}

// discoverAuxiliaryRuntimesForProjects scans the given project settings
// directories for runtime profiles that resolve to a runtime different from
// the broker's default, and registers each distinct resolved runtime once.
//
// De-duplication is keyed by the resolved runtime's IDENTITY (see
// auxiliaryRuntimeIdentity), not by its TYPE: two profiles that resolve to
// different Kubernetes clusters/contexts/namespaces are distinct runtimes and
// must both be registered, while two profiles that resolve to the same
// underlying runtime must be registered once. Keying by type alone would
// register only one of several distinct same-type runtimes, chosen by map
// iteration order. See ptone/scion#2260.
//
// Iteration over profile names is sorted so registration does not depend on
// map order.
//
// Split out from discoverAuxiliaryRuntimes so tests can exercise resolution,
// de-duplication and registration directly, without depending on the
// broker's on-disk project discovery.
func (s *Server) discoverAuxiliaryRuntimesForProjects(projectPaths []string) {
	s.discoverAuxiliaryRuntimesForProjectsCtx(context.Background(), projectPaths)
}

// discoverAuxiliaryRuntimesForProjectsCtx is discoverAuxiliaryRuntimesForProjects
// on ctx: once ctx is done (the server is stopping) it stops waiting for
// checks and registers nothing more.
func (s *Server) discoverAuxiliaryRuntimesForProjectsCtx(ctx context.Context, projectPaths []string) {
	defRT := s.currentRuntime()
	// Compared against every resolved profile below so that a profile
	// pointing at the broker's own runtime instance — not merely the same
	// TYPE as the broker's default — is recognized and skipped. A broker
	// whose default is Kubernetes must still register a profile aimed at a
	// different cluster/context/namespace as an auxiliary runtime; comparing
	// types alone would wrongly treat it as "the default" and drop it.
	defaultIdentity := auxiliaryRuntimeIdentity(defRT)

	cands := collectAuxProfileCandidates(projectPaths)
	results := s.checkAuxProfileCandidates(ctx, cands, defaultIdentity)
	if ctx.Err() != nil {
		return
	}

	// Results are applied in candidate order (projects in the given order,
	// profile names sorted), as when the checks ran one by one, so the
	// sorted-first profile still wins a collapsed identity among the checks
	// that finished in time; a timed-out check is skipped here and a later
	// candidate of the same identity registers instead.
	discoveredIdentities := make(map[string]bool)
	for i, c := range cands {
		r := results[i]
		if r.timedOut || r.rt == nil {
			// Reported when the check timed out (checkAuxProfileCandidates),
			// before any late result could clear it; nil: stopped.
			continue
		}
		if r.rt.Name() == "error" {
			// Only the project's active profile is reported on a fast
			// failure; a non-active one (for example a built-in profile on a
			// broker without cluster access) keeps the Info line only
			// (ptone/scion#3605).
			s.setProfileRuntimeUnavailable(c.key, c.profile, c.profile == c.activeProfile)
			logUnresolvedAuxiliaryProfile(c.profile, c.activeProfile, r.rt)
			continue
		}
		s.setProfileRuntimeUnavailable(c.key, c.profile, false)

		identity := auxiliaryRuntimeIdentity(r.rt)
		if identity == defaultIdentity || discoveredIdentities[identity] {
			continue
		}
		discoveredIdentities[identity] = true

		mgr := agent.NewManager(r.rt)
		s.auxiliaryRuntimesMu.Lock()
		s.auxiliaryRuntimes[identity] = auxiliaryRuntime{Runtime: r.rt, Manager: mgr, Record: r.rec}
		s.auxiliaryRuntimesMu.Unlock()

		slog.Info("Discovered auxiliary runtime from project settings",
			"runtime", r.rt.Name(), "identity", identity, "profile", c.profile)
	}
}

// auxProfileCandidate is one profile runtime check of a discovery pass.
type auxProfileCandidate struct {
	projectPath   string
	profile       string
	activeProfile string
	key           string // auxProfileKey
}

// collectAuxProfileCandidates lists the profiles of the given project
// settings directories whose runtime entry exists, projects in the given
// order and profile names sorted. A profile whose resolved settings
// (name, runtime type and runtime config: auxProfileKey) equal an earlier
// candidate's is checked once, with the FIRST project's path: one stale
// profile shared by several projects costs one check per pass, not one per
// project. This assumes equal runtime settings resolve to the same runtime
// in every project, which holds while no runtime config value is resolved
// relative to the project. The candidate counts as the active profile when
// it is active in any of those projects.
func collectAuxProfileCandidates(projectPaths []string) []auxProfileCandidate {
	var cands []auxProfileCandidate
	seen := make(map[string]int)
	for _, gp := range projectPaths {
		vs, _, _ := config.LoadEffectiveSettings(gp)
		if vs == nil {
			continue
		}

		profileNames := make([]string, 0, len(vs.Profiles))
		for profileName := range vs.Profiles {
			profileNames = append(profileNames, profileName)
		}
		sort.Strings(profileNames)

		for _, profileName := range profileNames {
			// Only used here to skip profiles whose runtime entry doesn't
			// exist at all, and to recognise the same profile settings in
			// another project; the default/de-dup comparisons are by
			// resolved IDENTITY, not by this settings-level type string,
			// so settings spellings that alias one runtime type (e.g. "k8s"
			// and "kubernetes") don't register twice.
			rtConfig, runtimeType, err := vs.ResolveRuntime(profileName)
			if err != nil {
				continue
			}
			key := auxProfileKey(profileName, runtimeType, rtConfig, gp)
			if i, ok := seen[key]; ok {
				if profileName == vs.ActiveProfile {
					cands[i].activeProfile = profileName
				}
				continue
			}
			seen[key] = len(cands)
			cands = append(cands, auxProfileCandidate{projectPath: gp, profile: profileName, activeProfile: vs.ActiveProfile, key: key})
		}
	}
	return cands
}

// auxCheckResult is the outcome of one profile runtime check.
type auxCheckResult struct {
	rt       scionrt.Runtime
	rec      config.RuntimeBuildRecord
	timedOut bool
}

// checkAuxProfileCandidates resolves every candidate's runtime,
// auxDiscoveryConcurrency at a time, each bounded by the check timeout, and
// returns the results in candidate order. A check that times out releases
// its worker slot at once, is reported unavailable (and logged at Warn),
// and is returned timedOut; its resolution keeps running and, if it later
// succeeds, is registered by applyLateAuxResult. Once ctx is done no more
// checks start, and the ones in flight are abandoned unreported (nil rt).
func (s *Server) checkAuxProfileCandidates(ctx context.Context, cands []auxProfileCandidate, defaultIdentity string) []auxCheckResult {
	resolver := s.resolveAuxiliaryRuntime
	if resolver == nil {
		resolver = agent.ResolveRuntimeWithRecord
	}
	timeout := s.auxProfileTimeout()
	results := make([]auxCheckResult, len(cands))
	sem := make(chan struct{}, auxDiscoveryConcurrency)
	var wg sync.WaitGroup
	for i, c := range cands {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int, c auxProfileCandidate) {
			defer wg.Done()
			defer func() { <-sem }()
			done := make(chan auxCheckResult, 1)
			go func() {
				rt, rec := resolver(c.projectPath, "", c.profile)
				done <- auxCheckResult{rt: rt, rec: rec}
			}()
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case r := <-done:
				results[i] = r
			case <-timer.C:
				results[i] = auxCheckResult{timedOut: true}
				// Report first, then hand the result over: a late success
				// clears the report, and must not be overwritten by it.
				s.setProfileRuntimeUnavailable(c.key, c.profile, true)
				logAuxProfileCheckTimedOut(c.profile, timeout)
				go func() { s.applyLateAuxResult(ctx, c, <-done, defaultIdentity) }()
			case <-ctx.Done():
				go func() { <-done }()
			}
		}(i, c)
	}
	wg.Wait()
	return results
}

// applyLateAuxResult handles a profile runtime check that finished after
// the pass stopped waiting for it. Unless ctx is done (the server is
// stopping), a runtime that resolved is registered under
// auxiliaryRuntimesMu, the same lock and map every other registration uses,
// unless its identity is the default's or is already registered, and the
// profile's unavailable state is cleared. A failed one stays reported.
func (s *Server) applyLateAuxResult(ctx context.Context, c auxProfileCandidate, r auxCheckResult, defaultIdentity string) {
	if s.afterLateAuxResult != nil {
		defer s.afterLateAuxResult()
	}
	if ctx.Err() != nil || r.rt == nil || r.rt.Name() == "error" {
		return
	}
	s.setProfileRuntimeUnavailable(c.key, c.profile, false)
	identity := auxiliaryRuntimeIdentity(r.rt)
	if identity == defaultIdentity {
		return
	}
	s.auxiliaryRuntimesMu.Lock()
	_, exists := s.auxiliaryRuntimes[identity]
	if !exists {
		s.auxiliaryRuntimes[identity] = auxiliaryRuntime{Runtime: r.rt, Manager: agent.NewManager(r.rt), Record: r.rec}
	}
	s.auxiliaryRuntimesMu.Unlock()
	if !exists {
		slog.Info("Discovered auxiliary runtime from project settings after its check timed out",
			"runtime", r.rt.Name(), "identity", identity, "profile", c.profile)
	}
}

// auxiliaryRuntimeIdentity returns a key that identifies a specific resolved
// runtime INSTANCE, not merely its type. It is used to de-duplicate
// discovered auxiliary runtimes, as the key under which they are stored in
// Server.auxiliaryRuntimes, and to compare a resolved profile against the
// broker's own default runtime — so that two distinct instances of the same
// runtime type (e.g. Kubernetes pointed at different clusters/contexts/
// namespaces) are tracked and addressed separately, while two profiles that
// resolve to the same instance collapse to one entry.
//
// The type component always comes from rt.Name() — the runtime's own
// canonical name — never from a settings-level type string: two settings
// spellings that alias one runtime type (e.g. "k8s" and "kubernetes", both
// accepted by runtime.GetRuntime) must produce the same identity.
//
// Extra fields are appended only for a runtime type with per-instance config
// that both (a) varies between two profiles of the same type on one broker
// process and (b) is actually consumed by the runtime, so it genuinely
// distinguishes one reachable target from another: Kubernetes (context,
// namespace) and Substrate (api_endpoint). Every other type keeps the bare
// type-name identity today:
//
//   - Docker/Podman: Host is assigned onto DockerRuntime/PodmanRuntime from
//     settings, but neither runtime reads it back (no -H/--host flag, no
//     DOCKER_HOST/CONTAINER_HOST wiring) — every instance talks to the same
//     local daemon regardless of Host, so Host cannot distinguish one from
//     another. It also isn't normalized (an empty host, "unix:///var/run/
//     docker.sock" and "/var/run/docker.sock" would otherwise be three
//     identities for one daemon). If per-host Docker/Podman is wanted later,
//     it belongs with the change that wires Host into the command actually
//     run, together with socket-spelling normalization.
//   - Cloud Run: ProjectID/Location are resolved lazily from GCE metadata
//     when auto-detected, so an unresolved instance and the same instance
//     after its first API call would otherwise produce two identities for
//     one target, and reading them here would be unsynchronized with
//     CloudRunRuntime's own resolution: that path holds a mutex while it
//     writes ProjectID/Location, and this identity function does not take
//     that lock. Project/region disambiguation for Cloud Run is a follow-up,
//     not made here.
//   - Apple container, Cloud Run Sandbox: no per-instance config exists at
//     all today.
//
// canonicalAllowedNamespaces returns a sorted, deduplicated slice of trimmed
// non-empty namespace names for comparing and keying Kubernetes runtime
// identities.
func canonicalAllowedNamespaces(namespaces []string) []string {
	if len(namespaces) == 0 {
		return nil
	}
	out := make([]string, 0, len(namespaces))
	for _, raw := range namespaces {
		if ns := strings.TrimSpace(raw); ns != "" {
			out = append(out, ns)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func auxiliaryRuntimeIdentity(rt scionrt.Runtime) string {
	switch r := rt.(type) {
	case *scionrt.DockerRuntime:
		if r.Hardened {
			return rt.Name() + "|hardened=true"
		}
		return rt.Name()
	case *scionrt.KubernetesRuntime:
		ctx := ""
		if r.Client != nil {
			ctx = r.Client.CurrentContext
		}
		id := fmt.Sprintf("%s|context=%s|namespace=%s", rt.Name(), ctx, r.DefaultNamespace)
		if r.ListAllNamespaces {
			id += "|list_all=true"
		}
		if allowed := canonicalAllowedNamespaces(r.AllowedNamespaces); len(allowed) > 0 {
			id += "|allowed=" + strings.Join(allowed, ",")
		}
		return id
	case *scionrt.SubstrateRuntime:
		if ep := r.APIEndpoint(); ep != "" {
			return fmt.Sprintf("%s|api=%s", rt.Name(), ep)
		}
		return rt.Name()
	default:
		return rt.Name()
	}
}

// canonicalRuntimeTypeName normalizes "k8s" to "kubernetes" for comparing a
// profile's declared type against a resolved runtime's Name(): "k8s" and
// "kubernetes" both resolve to the same KubernetesRuntime (see
// runtime.GetRuntime), but Name() always returns "kubernetes". Other
// settings-level aliases of "kubernetes" (e.g. "remote") are not normalized
// here, so a profile declared with one of those falls through to full
// resolution instead of being matched by this cheap comparison.
func canonicalRuntimeTypeName(runtimeType string) string {
	if runtimeType == "k8s" {
		return "kubernetes"
	}
	return runtimeType
}

// defaultRuntimeMatchesProfile reports whether a profile's settings-declared
// runtime type (and, for Kubernetes, target cluster/namespace; for Substrate,
// normalized api_endpoint) is the same as the broker's own default runtime —
// WITHOUT fully resolving the profile
// (runtime.GetRuntime, which for Kubernetes also calls Client.Verify(), a
// live API round trip). This lets resolveManagerForOpts return the shared
// manager for the common case (a start on the broker's own default) at the
// cost of a settings-string comparison, instead of paying a network call —
// and risking a start failing on a transient Verify error — for every single
// agent start.
//
// A false result does not mean "this is definitely a different runtime"; it
// means the cheap check could not prove a match, so the caller should fall
// back to fully resolving the profile for a conclusive answer.
func (s *Server) defaultRuntimeMatchesProfile(runtimeType, entryName string, rtConfig config.V1RuntimeConfig) bool {
	return runtimeMatchesProfile(s.currentRuntime(), runtimeType, entryName, rtConfig)
}

// runtimeMatchesProfile is defaultRuntimeMatchesProfile for a given
// runtime, so a caller that read the default runtime under s.mu can check
// its own snapshot.
func runtimeMatchesProfile(def scionrt.Runtime, runtimeType, entryName string, rtConfig config.V1RuntimeConfig) bool {
	if canonicalRuntimeTypeName(runtimeType) != def.Name() {
		return false
	}

	if defaultDocker, isDefaultDocker := def.(*scionrt.DockerRuntime); isDefaultDocker {
		// Resolve Docker hardening strictly from operator settings (never
		// trust project-merged rtConfig.Hardened) so a project-only Docker
		// alias or embedded default cannot short-circuit to an unhardened
		// default runtime when operator hardening applies. On error, refuse
		// the shortcut so full resolution fails closed.
		opHardened, err := scionrt.ResolveOperatorHardened(entryName)
		if err != nil {
			return false
		}
		return opHardened == defaultDocker.Hardened
	}

	if defaultSub, isDefaultSub := def.(*scionrt.SubstrateRuntime); isDefaultSub {
		if rtConfig.Substrate == nil {
			return defaultSub.APIEndpoint() == ""
		}
		return defaultSub.MatchesAPIEndpoint(rtConfig.Substrate.APIEndpoint)
	}

	defaultK8s, isDefaultK8s := def.(*scionrt.KubernetesRuntime)
	if !isDefaultK8s {
		// Every remaining runtime type uses the bare type-name identity
		// (see auxiliaryRuntimeIdentity): a type match is an identity match,
		// so there is nothing further to resolve.
		return true
	}
	if defaultK8s.Client == nil {
		return false
	}

	context := rtConfig.Context
	if context == "" {
		// An unset context targets the kubeconfig's current context. Resolve
		// it the same way runtime.GetRuntime does (k8s.NewClientWithContext),
		// but without the Verify() call that follows it there: building the
		// client only reads local kubeconfig/in-cluster files, it never
		// dials the cluster. A failure here is not conclusive — e.g. no
		// kubeconfig reachable from this process — so fall back to the full
		// resolution path rather than guessing.
		client, err := k8s.NewClientWithContext(os.Getenv("KUBECONFIG"), "")
		if err != nil {
			return false
		}
		context = client.CurrentContext
	}
	if context != defaultK8s.Client.CurrentContext {
		return false
	}

	namespace := rtConfig.Namespace
	if namespace == "" {
		namespace = scionrt.DefaultKubernetesNamespace()
	}
	if namespace != defaultK8s.DefaultNamespace {
		return false
	}
	if rtConfig.ListAllNamespaces != defaultK8s.ListAllNamespaces {
		return false
	}
	return slices.Equal(canonicalAllowedNamespaces(rtConfig.AllowedNamespaces), canonicalAllowedNamespaces(defaultK8s.AllowedNamespaces))
}

// ErrAgentListUnavailable wraps a runtime.List failure encountered while
// resolving an agent slug (e.g. LookupAgent, LookupContainerID). It is
// distinct from "no such agent": the container runtime itself failed to
// respond (e.g. an intermittent `docker ps` error), so the caller should
// treat this as retryable rather than reporting the agent as missing.
var ErrAgentListUnavailable = errors.New("agent runtime listing temporarily unavailable")

// ErrAgentNotFound marks a lookup result from LookupContainerID that must be
// treated the same as a genuine "no such agent": either the runtime listing
// succeeded but no agent matched the requested slug/project, or a matching
// agent record was found but carries no resolvable container id at all (no
// "scion.container.id" label, no ContainerID, no ID) — e.g. a malformed or
// partial runtime entry that carries no container id — nothing addressable
// to stop. In both cases there is nothing present to act on, so callers use
// errors.Is(err, ErrAgentNotFound) to fold this into the idempotent "not
// found" path (skip stop, proceed to start on restart) rather than
// aborting. This is distinct from any other lookup failure (a runtime
// listing error, an ambiguous match), which reflects a real problem
// resolving an agent that may well exist and must still be surfaced as an
// error rather than treated as "not found".
// ErrAgentNotFound aliases agent.ErrAgentNotFound so runtimebroker and agent
// lookups share a single typed sentinel.
var ErrAgentNotFound = agent.ErrAgentNotFound

// agentNotFoundError implements the existing "agent '<slug>' not found"
// message while allowing errors.Is(err, ErrAgentNotFound) to match it.
type agentNotFoundError struct{ slug string }

func (e *agentNotFoundError) Error() string {
	return fmt.Sprintf("agent '%s' not found", e.slug)
}

func (e *agentNotFoundError) Is(target error) bool {
	return target == ErrAgentNotFound
}

// LookupContainerID implements AgentLookup interface.
// It looks up an agent by slug and returns its container ID.
// projectID scopes the lookup to prevent cross-project collision.
// See lookupAgentTarget for the resolution rules and error types.
func (s *Server) LookupContainerID(ctx context.Context, slug, projectID string) (string, error) {
	containerID, _, _, err := s.lookupAgentTarget(ctx, slug, projectID)
	return containerID, err
}

// lookupAgentTarget resolves an agent slug to its container identifier
// (container ID for docker/podman, pod name for k8s, or whatever a runtime
// reports) and also returns the agent.Manager and scionrt.Runtime pair
// whose List call produced the match, so a caller that goes on to act on
// the target (e.g. Stop, Exec) sends the operation to the same runtime the
// identifier came from rather than to a manager or runtime re-derived by a
// second, independent lookup. The manager and runtime are paired at the
// stage that produced the match — the default runtime's own manager and
// runtime together when the default stage matches, or the single
// auxiliaryRuntime entry auxListAgentsSorted matched against — so there is
// no point at which one is resolved independently of the other.
//
// Resolution runs in two stages, each consulting the default runtime first
// and then every auxiliary runtime in sorted identity order (auxListAgentsSorted):
//
//  1. a project-scoped search (scion.name plus the project label);
//  2. only when projectID is set and stage 1 found nothing, a slug-only
//     search that accepts just containers carrying no project identity
//     whose recorded path identifies as projectID (pre-label containers —
//     see legacyAgentsInProject; the same rule delete applies).
//
// Errors:
//   - a default-runtime List failure, in either stage, wraps
//     ErrAgentListUnavailable;
//   - an auxiliary-runtime List failure is decisive only when no runtime
//     produced a match in that stage: a match found on another runtime is
//     authoritative over an error seen along the way, but "no match after a
//     failed List" wraps ErrAgentListUnavailable rather than claiming the
//     agent is absent, and ends the lookup without running the next stage;
//   - more than one matching entry returns uniqueAgentEntry's (unwrapped)
//     ambiguity error;
//   - no match at all, or a matched record carrying no container identifier
//     (nothing addressable to act on), satisfies errors.Is(err,
//     ErrAgentNotFound).
//
// Every error errs toward an explicit failure, never toward a false
// not-found or a wrong target.
func (s *Server) lookupAgentTarget(ctx context.Context, slug, projectID string) (string, agent.Manager, scionrt.Runtime, error) {
	m, err := s.lookupAgentMatch(ctx, slug, projectID)
	if err != nil {
		return "", nil, nil, err
	}
	return m.containerID, m.manager, m.runtime, nil
}

// agentMatch is the result of lookupAgentMatch: the container identifier,
// the manager and runtime that listed it, and the listed entry itself.
//
// matched reports that exactly one entry matched. It is also set alongside
// the ErrAgentNotFound returned for a matched entry that carries no
// container identifier: there is nothing to act on, but the entry's listed
// name and project path are still the agent's.
//
// record is runtime's build record, taken from the same holder as manager
// and runtime (a defaultPair snapshot, an auxiliary runtime, or the agent's
// own runtime); it is the zero value when runtime was paired with manager
// through runtimeOfManager.
type agentMatch struct {
	containerID string
	manager     agent.Manager
	runtime     scionrt.Runtime
	record      config.RuntimeBuildRecord
	entry       api.AgentInfo
	matched     bool
}

// lookupAgentMatch is lookupAgentTarget's search, returning the matched
// entry as well, so a caller that needs the agent's listed name or project
// path reads them from the same entry it acts on. Resolution order and
// errors are exactly lookupAgentTarget's.
func (s *Server) lookupAgentMatch(ctx context.Context, slug, projectID string) (agentMatch, error) {
	defMgr, defRT, defRec := s.defaultPair()
	if defMgr == nil {
		return agentMatch{}, fmt.Errorf("agent manager not available")
	}

	slug = strings.ToLower(slug)

	filter := scopedNameFilter(slug, projectID)

	// The agent's own runtime, when known (ensureAgentOwnRuntime), is the
	// only one searched; a failed List there is ErrAgentListUnavailable.
	if own := s.ownRuntimeFor(ctx); own != nil {
		agents, err := listInOwnRuntime(ctx, own, slug, projectID)
		if err != nil {
			return agentMatch{}, err
		}
		return agentMatchFrom(slug, agents, own.mgr, own.rt, own.record)
	}

	// A recorded runtime type (ptone/scion#2748) can exclude the default
	// runtime; auxListAgentsSorted applies the same restriction.
	useDefault := s.defaultRuntimeAllowed(ctx)
	var agents []api.AgentInfo
	var err error
	if useDefault {
		agents, err = defMgr.List(ctx, filter)
		if err != nil {
			return agentMatch{}, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
		}
		agents = agentsForProject(agents, projectID)
	}
	matchManager := defMgr
	matchRuntime := defRT
	matchRecord := defRec

	// Fall back to auxiliary runtimes (e.g. kubernetes when default is docker)
	if len(agents) == 0 {
		auxAgents, aux, auxErr := s.auxListAgentsSorted(ctx, slug, false, filter, func(a []api.AgentInfo) []api.AgentInfo { return agentsForProject(a, projectID) })
		if auxErr != nil {
			return agentMatch{}, auxErr
		}
		agents = auxAgents
		matchManager = aux.Manager
		matchRuntime = aux.Runtime
		matchRecord = aux.Record
	}

	// Backward compatibility: retry without project filter, but only accept
	// containers that carry no project identity and whose recorded path
	// identifies as projectID (legacyAgentsInProject). A container of a
	// different project must not match a project-scoped request, or same-slug
	// agents across projects would collide.
	if len(agents) == 0 && projectID != "" {
		fallbackFilter := map[string]string{"scion.name": slug}
		if useDefault {
			agents, err = defMgr.List(ctx, fallbackFilter)
			if err != nil {
				return agentMatch{}, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
			}
			agents = legacyAgentsInProject(agents, projectID)
		}
		matchManager = defMgr
		matchRuntime = defRT
		matchRecord = defRec
		if len(agents) == 0 {
			auxAgents, aux, auxErr := s.auxListAgentsSorted(ctx, slug, true, fallbackFilter, func(a []api.AgentInfo) []api.AgentInfo { return legacyAgentsInProject(a, projectID) })
			if auxErr != nil {
				return agentMatch{}, auxErr
			}
			agents = auxAgents
			matchManager = aux.Manager
			matchRuntime = aux.Runtime
			matchRecord = aux.Record
		}
	}

	return agentMatchFrom(slug, agents, matchManager, matchRuntime, matchRecord)
}

// lookupAgentMatchForRun is the lookup of a run-scoped stop
// (ptone/scion#2550). With a run it resolves exactly as a run-scoped
// delete does (resolveDeleteTarget): the same candidates
// (collectTargetCandidates: every runtime allManagers lists, the project
// scoping and legacy-path check of collectAgentCandidates, and the walk of
// the other runtimes when the agent's own runtime holds no container) and
// the same run filter (selectDeleteCandidates). So for the same project,
// name, run and runtime state, stop and delete pick the same entry, or
// both answer that another run holds the name:
//   - an entry labelled runID is the match;
//   - entries labelled with other runs are never the match; when only
//     they hold the name, the result is otherRunsHoldNameError naming their
//     run ("" for several), the run-mismatch answer;
//   - without an entry of runID, a legacy container with no run label
//     matches by name, and a file-only entry only while no other run holds
//     the name;
//   - nothing left is ErrAgentNotFound; more than one entry left is an
//     ambiguity error (fail closed);
//   - a runtime that could not be listed, with no single match found,
//     wraps ErrAgentListUnavailable rather than answering not found or
//     mismatch, as a delete answers errDeleteTargetUnknown.
//
// With an empty runID it is exactly lookupAgentMatch, so a stop naming no
// run (an older hub, or an agent with no run ID) behaves as before.
func (s *Server) lookupAgentMatchForRun(ctx context.Context, slug, projectID, runID string) (agentMatch, error) {
	if runID == "" {
		return s.lookupAgentMatch(ctx, slug, projectID)
	}
	if defMgr, _, _ := s.defaultPair(); defMgr == nil {
		return agentMatch{}, fmt.Errorf("agent manager not available")
	}
	slug = strings.ToLower(slug)
	cands, listErr := s.collectTargetCandidates(ctx, slug, projectID, "Agent stop")
	targets, mismatch, current := selectDeleteCandidates(cands, runID)
	// The order of the cases is resolveDeleteTarget's.
	switch {
	case mismatch && listErr != nil:
		return agentMatch{}, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, listErr)
	case mismatch:
		return agentMatch{}, &otherRunsHoldNameError{slug: slug, currentRunID: current}
	case len(targets) > 1:
		return agentMatch{}, fmt.Errorf("agent '%s' is ambiguous: %d agents match in project %q", slug, len(targets), projectID)
	case len(targets) == 1:
		c := targets[0]
		rt, rec := s.runtimeAndRecordOfManager(ctx, c.mgr)
		return agentMatchFrom(slug, []api.AgentInfo{c.entry}, c.mgr, rt, rec)
	case listErr != nil:
		return agentMatch{}, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, listErr)
	default:
		return agentMatch{}, &agentNotFoundError{slug: slug}
	}
}

// otherRunsHoldNameError is a run-scoped stop lookup's result when only
// entries labelled with runs other than the requested one hold the name
// (lookupAgentMatchForRun). Nothing of the requested run exists, so this is
// a run mismatch, as for a run-scoped delete. currentRunID is the run
// holding the name when all those container entries share one, else empty
// (otherRunContainerID).
type otherRunsHoldNameError struct {
	slug         string
	currentRunID string
}

func (e *otherRunsHoldNameError) Error() string {
	return fmt.Sprintf("agent '%s': every listed entry belongs to another run", e.slug)
}

// listInOwnRuntime lists agent slug in the agent's own runtime with the
// project scoping lookupAgentMatch and LookupAgent use: entries labelled for
// projectID, else (with a projectID) entries carrying no project identity
// whose recorded path identifies as projectID (legacyAgentsInProject). A
// failed List wraps ErrAgentListUnavailable.
func listInOwnRuntime(ctx context.Context, own *agentOwnRuntime, slug, projectID string) ([]api.AgentInfo, error) {
	agents, err := own.mgr.List(ctx, scopedNameFilter(slug, projectID))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
	}
	agents = agentsForProject(agents, projectID)
	if len(agents) == 0 && projectID != "" {
		agents, err = own.mgr.List(ctx, map[string]string{"scion.name": slug})
		if err != nil {
			return nil, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
		}
		agents = legacyAgentsInProject(agents, projectID)
	}
	return agents, nil
}

// agentMatchFrom builds lookupAgentMatch's result from the entries the
// runtime behind matchManager/matchRuntime listed for slug. matchRecord is
// matchRuntime's build record from the same holder.
func agentMatchFrom(slug string, agents []api.AgentInfo, matchManager agent.Manager, matchRuntime scionrt.Runtime, matchRecord config.RuntimeBuildRecord) (agentMatch, error) {
	if len(agents) == 0 {
		return agentMatch{}, &agentNotFoundError{slug: slug}
	}

	entry, err := uniqueAgentEntry(slug, agents)
	if err != nil {
		return agentMatch{}, err
	}

	// Get container ID - prefer label, then ContainerID from runtime, then ID
	containerID := entry.Labels["scion.container.id"]
	if containerID == "" {
		containerID = entry.ContainerID
	}
	if containerID == "" {
		containerID = entry.ID
	}
	if containerID == "" {
		return agentMatch{manager: matchManager, runtime: matchRuntime, record: matchRecord, entry: entry, matched: true},
			fmt.Errorf("agent '%s' has no container ID: %w", slug, ErrAgentNotFound)
	}

	return agentMatch{containerID: containerID, manager: matchManager, runtime: matchRuntime, record: matchRecord, entry: entry, matched: true}, nil
}

// auxListAgentsSorted queries every currently registered auxiliary runtime
// with filter, in sorted identity order (the same order allManagers() uses),
// and returns the first non-empty match after filterAgents narrows it, together
// with the agent.Manager whose List call produced that match.
//
// A match is authoritative: once one auxiliary runtime's List call succeeds
// and filterAgents leaves at least one entry, the remaining auxiliary
// runtimes are not consulted at all, regardless of whether an earlier one
// in the sorted order failed to list. Only when no auxiliary runtime
// produces a match does a List error along the way turn into an
// ErrAgentListUnavailable-wrapped error — an error from a runtime that was
// never going to match must not block a genuine match found elsewhere, but
// a failed List on the one runtime that may hold the agent must not be
// misread as "not found" either. The fixed iteration order keeps the
// outcome the same from one call to the next instead of depending on Go's
// randomized map order.
//
// slug and fallback are used only for the debug line logged on a match.
//
// The returned auxiliaryRuntime is the holder registered for that auxiliary
// runtime identity, so its Manager, Runtime and Record always belong
// together: a caller never has to re-derive one from another, since they
// are paired at the moment the match is found, not looked up again
// afterward. With no match it is the zero value.
func (s *Server) auxListAgentsSorted(ctx context.Context, slug string, fallback bool, filter map[string]string, filterAgents func([]api.AgentInfo) []api.AgentInfo) ([]api.AgentInfo, auxiliaryRuntime, error) {
	var listErr error
	for _, aux := range s.sortedAuxiliaryRuntimesFor(ctx) {
		rtName := aux.identity
		auxAgents, auxErr := aux.Manager.List(ctx, filter)
		if auxErr != nil {
			if listErr == nil {
				listErr = fmt.Errorf("%w %q: %v", errAuxiliaryRuntimeList, rtName, auxErr)
			}
			continue
		}
		if matched := filterAgents(auxAgents); len(matched) > 0 {
			msg := "Agent found via auxiliary runtime"
			if fallback {
				msg += " (fallback)"
			}
			slog.Debug(msg, "slug", slug, "runtime", rtName)
			return matched, aux.auxiliaryRuntime, nil
		}
	}
	if listErr != nil {
		return nil, auxiliaryRuntime{}, fmt.Errorf("%w: %w", ErrAgentListUnavailable, listErr)
	}
	return nil, auxiliaryRuntime{}, nil
}

// errAuxiliaryRuntimeList marks an ErrAgentListUnavailable error that came
// from an auxiliary runtime's List call (the default runtime listed
// successfully), so a caller can treat it differently from a default-runtime
// failure.
var errAuxiliaryRuntimeList = errors.New("auxiliary runtime")

// LookupAgent implements AgentLookup interface.
// It looks up an agent by slug and returns detailed info including the runtime.
// projectID scopes the lookup to prevent cross-project collision.
func (s *Server) LookupAgent(ctx context.Context, slug, projectID string) (*AgentLookupResult, error) {
	defMgr, defRT, _ := s.defaultPair()
	if defMgr == nil {
		return nil, fmt.Errorf("agent manager not available")
	}

	slug = strings.ToLower(slug)
	filter := scopedNameFilter(slug, projectID)

	// The PTY attach paths reach here without handleAgentByID, so the
	// agent's own runtime is resolved here (see ensureAgentOwnRuntime),
	// with the hub's projectPath hint when the caller attached one
	// (withProjectPathHint). When known, it is the only runtime searched.
	if agentOwnRuntimeFrom(ctx) == nil {
		ctx = s.ensureAgentOwnRuntime(ctx, slug, projectID, projectPathHintFrom(ctx))
	}
	own := s.ownRuntimeFor(ctx)

	var agents []api.AgentInfo
	var err error
	if own != nil {
		agents, err = listInOwnRuntime(ctx, own, slug, projectID)
		if err != nil {
			return nil, err
		}
	} else {
		// Try default manager first
		agents, err = defMgr.List(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
		}
		agents = agentsForProject(agents, projectID)
	}

	runtimeName := defRT.Name()
	var matchedRuntime scionrt.Runtime
	if own != nil {
		runtimeName = own.rt.Name()
		matchedRuntime = own.rt
	}

	// listUnavailable tracks whether any consulted runtime's List call itself
	// failed (as opposed to succeeding with zero matches). A failure here must
	// not be indistinguishable from "no such agent": the caller (the PTY
	// stream classifier) needs to tell a genuinely missing agent (4404,
	// terminal) from a runtime that briefly could not answer (4503, retry).
	var listUnavailable bool

	// Fall back to auxiliary runtimes, in a deterministic (identity-sorted)
	// order: more than one auxiliary runtime can share a type, and in
	// pathological overlap cases (e.g. two Kubernetes namespace-scoped
	// entries plus one with ListAllNamespaces) more than one could plausibly
	// answer for the same slug.
	if len(agents) == 0 && own == nil {
		for _, aux := range s.sortedAuxiliaryRuntimes() {
			auxAgents, auxErr := aux.Manager.List(ctx, filter)
			if auxErr != nil {
				listUnavailable = true
				continue
			}
			auxAgents = agentsForProject(auxAgents, projectID)
			if len(auxAgents) > 0 {
				agents = auxAgents
				// runtimeName must stay a canonical runtime type (e.g.
				// "kubernetes"), not the aux map key: that key is a
				// per-instance identity (see auxiliaryRuntimeIdentity) so
				// distinct same-type runtimes can be tracked separately.
				runtimeName = aux.Runtime.Name()
				matchedRuntime = aux.Runtime
				slog.Debug("Agent found via auxiliary runtime", "slug", slug, "runtime", aux.identity)
				break
			}
		}
	}

	// Backward compatibility: retry without project filter, but only accept
	// containers that carry no project identity and whose recorded path
	// identifies as projectID (legacyAgentsInProject), as lookupAgentMatch
	// does. A container of a different project must not match a
	// project-scoped request, or same-slug agents across projects would collide.
	if len(agents) == 0 && projectID != "" && own == nil {
		fallbackFilter := map[string]string{"scion.name": slug}
		agents, err = defMgr.List(ctx, fallbackFilter)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to list agents: %w", ErrAgentListUnavailable, err)
		}
		agents = legacyAgentsInProject(agents, projectID)
		if len(agents) == 0 {
			for _, aux := range s.sortedAuxiliaryRuntimes() {
				auxAgents, auxErr := aux.Manager.List(ctx, fallbackFilter)
				if auxErr != nil {
					listUnavailable = true
					continue
				}
				auxAgents = legacyAgentsInProject(auxAgents, projectID)
				if len(auxAgents) > 0 {
					agents = auxAgents
					// See the identity note above: use the runtime's own
					// type, not the per-instance aux map key.
					runtimeName = aux.Runtime.Name()
					matchedRuntime = aux.Runtime
					slog.Debug("Agent found via auxiliary runtime (fallback)", "slug", slug, "runtime", aux.identity)
					break
				}
			}
		}
	}

	if len(agents) == 0 {
		if listUnavailable {
			return nil, fmt.Errorf("%w: an auxiliary runtime failed to list agents while resolving '%s'", ErrAgentListUnavailable, slug)
		}
		return nil, fmt.Errorf("agent '%s' not found", slug)
	}

	ag, err := uniqueAgentEntry(slug, agents)
	if err != nil {
		return nil, err
	}

	containerID := ag.Labels["scion.container.id"]
	if containerID == "" {
		containerID = ag.ContainerID
	}
	if containerID == "" {
		containerID = ag.ID
	}

	// Determine the exec user from the runtime that owns this agent.
	// resolvedRuntime is the same one that produced ag: nil matchedRuntime
	// means the primary defMgr/defRT pair matched.
	resolvedRuntime := matchedRuntime
	if resolvedRuntime == nil {
		resolvedRuntime = defRT
	}
	execUser := "scion"
	if resolvedRuntime != nil {
		execUser = resolvedRuntime.ExecUser()
	}

	// resolvedRuntime (computed above) is also the live instance that
	// actually produced this match: matchedRuntime is set on every
	// auxiliary-runtime match path above (including the no-project-label
	// fallback stage), and stays nil only when the match came from the
	// primary manager, in which case it's defRT. Callers use this to
	// ask capability questions (e.g. scionrt.HasAttachSupport) about the
	// runtime that actually owns the agent, not assume it is the broker's
	// default.
	result := &AgentLookupResult{
		ContainerID: containerID,
		RunID:       ag.RunID,
		AgentID:     ag.Labels["agent_id"],
		RuntimeName: runtimeName,
		ExecUser:    execUser,
		// Phase is deliberately re-read from the runtime directly
		// (rawRuntimePhase), not taken from ag.Phase above: ag came from
		// defMgr.List / aux.Manager.List, which is agent.Manager's merged
		// view (runtime status overlaid with agent-info.json). That overlay
		// can keep reporting a stale "stopped"/"error" phase for a
		// container that has since restarted or is still starting up (see
		// pkg/agent/list.go's own reconciliation comment). Callers that
		// need to know the container's actual state right now — like
		// classifyAttachEnd's stopped check — need the runtime's own
		// unmerged phase instead.
		Phase:   rawRuntimePhase(ctx, resolvedRuntime, slug, projectID, containerID),
		Runtime: resolvedRuntime,
	}

	// Include K8s metadata if available
	if ag.Kubernetes != nil {
		result.Namespace = ag.Kubernetes.Namespace
	}

	// For kubernetes agents, include the Go K8s client for direct API access
	// (avoids needing kubectl in PATH and reuses the broker's auth)
	if runtimeName == "kubernetes" || runtimeName == "k8s" {
		if k8sRT, ok := resolvedRuntime.(*scionrt.KubernetesRuntime); ok && k8sRT.Client != nil {
			result.K8sConfig = k8sRT.Client.Config
			result.K8sClientset = k8sRT.Client.Clientset
		}
	}

	return result, nil
}

// rawRuntimePhase best-effort re-resolves containerID's lifecycle phase
// directly from rt.List, bypassing agent.Manager's agent-info.json overlay
// entirely (unlike the ag.Phase LookupAgent's caller already has, which came
// from that merged view). It never errors: a failed list call, a nil
// runtime, or a containerID that no longer appears in the listing all return
// "", which runningResultFromPhase (pty_classifier.go) already treats as
// unknown rather than guessing running or stopped.
//
// When projectID is non-empty, the project-scoped filter (scopedNameFilter) is
// tried first before falling back to the broader name-only filter: runtimes
// that hide ambiguous unscoped slugs across projects (such as SubstrateRuntime,
// which omits all actors sharing a slug when no project scope is supplied)
// return empty on a name-only query even though containerID was uniquely
// resolved under projectID. Falling back to the name-only filter when the
// scoped list does not contain containerID preserves backward compatibility
// for legacy containers that carry no project label.
func rawRuntimePhase(ctx context.Context, rt scionrt.Runtime, slug, projectID, containerID string) string {
	if rt == nil || containerID == "" {
		return ""
	}
	matchContainer := func(agents []api.AgentInfo) (string, bool) {
		for _, a := range agents {
			id := a.Labels["scion.container.id"]
			if id == "" {
				id = a.ContainerID
			}
			if id == "" {
				id = a.ID
			}
			if id == containerID {
				return a.Phase, true
			}
		}
		return "", false
	}
	if projectID != "" {
		if agents, err := rt.List(ctx, scopedNameFilter(slug, projectID)); err == nil {
			if phase, ok := matchContainer(agents); ok {
				return phase
			}
		}
	}
	agents, err := rt.List(ctx, map[string]string{"scion.name": slug})
	if err != nil {
		return ""
	}
	phase, _ := matchContainer(agents)
	return phase
}

// scopedNameFilter builds the Runtime.List label filter for a slug lookup,
// including the project scope label when a project is known so that runtimes
// can narrow the listing themselves (ptone/scion#1819).
func scopedNameFilter(slug, projectID string) map[string]string {
	filter := map[string]string{"scion.name": slug}
	if projectID != "" {
		filter[projectkeys.LabelProjectID] = projectID
	}
	return filter
}

// uniqueAgentEntry returns the single runtime entry in agents, failing closed
// when more than one distinct container matches rather than acting on
// whichever entry the runtime happened to list first.
func uniqueAgentEntry(slug string, agents []api.AgentInfo) (api.AgentInfo, error) {
	distinct := dedupeAgentEntries(agents)
	if len(distinct) > 1 {
		return api.AgentInfo{}, fmt.Errorf("agent '%s' is ambiguous: %d containers match", slug, len(distinct))
	}
	return distinct[0], nil
}

// dedupeAgentEntries collapses entries that refer to the same backing
// container (the same container can be reported more than once, e.g. by a
// runtime that is registered both as default and auxiliary). Entries are
// keyed by operation ID (scionrt.AgentOperationID), so same-named
// Kubernetes pods in two namespaces stay distinct (and a lookup matching
// both is ambiguous) rather than collapsing to whichever was listed first;
// for other runtimes that is the container ID.
func dedupeAgentEntries(agents []api.AgentInfo) []api.AgentInfo {
	if len(agents) < 2 {
		return agents
	}
	seen := make(map[string]bool, len(agents))
	out := make([]api.AgentInfo, 0, len(agents))
	for _, a := range agents {
		key := scionrt.AgentOperationID(a)
		if key == "" {
			key = a.ID
		}
		if key == "" {
			key = "path:" + a.ProjectPath + "|" + a.Name
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

// agentsForProject keeps the entries positively identified as belonging to
// projectID: by the scion.project_id label, else by the ProjectID field
// (agentInProjectStrict). The field covers a runtime whose labels are
// stored under other keys, such as Cloud Run's GCP-sanitized
// scion_project_id (ptone/scion#5268); every other runtime sets both.
func agentsForProject(agents []api.AgentInfo, projectID string) []api.AgentInfo {
	if projectID == "" {
		return agents
	}
	filtered := make([]api.AgentInfo, 0, len(agents))
	for _, agent := range agents {
		if agentInProjectStrict(agent, projectID) {
			filtered = append(filtered, agent)
		}
	}
	return filtered
}

// RuntimeCommand implements AgentLookup interface.
// It returns the container runtime command (e.g., "docker", "podman", "container").
// The result reflects the currently detected runtime, which may change at any
// time via SwapRuntime, so callers should not cache the return value.
func (s *Server) RuntimeCommand() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.runtime == nil {
		slog.Warn("RuntimeCommand called before runtime detection completed, falling back to docker")
		return "docker"
	}
	return s.runtime.Name()
}

// startCredentialWatcher starts a goroutine that watches for credential file changes.
// When credentials change, it reinitializes hub connections as needed.
func (s *Server) startCredentialWatcher(ctx context.Context) {
	if s.multiCredStore == nil {
		slog.Warn("No multi-credential store configured, skipping watcher")
		return
	}

	s.credWatcherStop = make(chan struct{})
	go s.credentialWatchLoop(ctx)
	slog.Info("Credential watcher started", "check_interval", credentialWatchInterval.String())
}

const (
	// credentialWatchInterval is how often the credential watcher checks
	// for changed credentials and retries failed reinitializes.
	credentialWatchInterval = 10 * time.Second
	// reinitRetryMaxDelay caps the backoff between retries of a
	// credential set whose reinitialize keeps failing.
	reinitRetryMaxDelay = 5 * time.Minute
)

// credentialWatchLoop is the main credential watching loop.
func (s *Server) credentialWatchLoop(ctx context.Context) {
	ticker := time.NewTicker(credentialWatchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.credWatcherStop:
			return
		case <-ticker.C:
			if err := s.checkAndReloadCredentials(ctx); err != nil {
				slog.Error("Error checking credentials", "error", err)
			}
		}
	}
}

// checkAndReloadCredentials checks if multi-store credentials have changed and reloads if necessary.
func (s *Server) checkAndReloadCredentials(ctx context.Context) error {
	if s.multiCredStore == nil {
		return nil
	}

	creds, scanTime, changed, err := s.multiCredStore.LoadAllIfChanged(s.credLastScan)
	if err != nil {
		return fmt.Errorf("failed to check credentials: %w", err)
	}
	if !changed {
		// Retry credential sets whose reinitialize failed on an earlier
		// tick, once their backoff has passed; the file has not changed,
		// so nothing else would.
		for _, conn := range s.hubConnectionList() {
			if conn.retryFailedReinitialize() {
				slog.Debug("Retrying failed reinitialize of hub connection", "name", conn.Name)
				s.applyReinitializeAsync(ctx, conn)
			}
		}
		return nil
	}
	s.credLastScan = scanTime

	slog.Info("Credentials changed, reloading", "count", len(creds))

	// Build name -> creds map from new scan
	newCreds := make(map[string]*brokercredentials.BrokerCredentials)
	for i := range creds {
		newCreds[creds[i].Name] = &creds[i]
	}

	// Lifecycle operations (Start, Stop, Reinitialize) run outside s.hubMu:
	// they wait on the connection's lifecycle lock, and Start takes
	// s.hubMu itself.
	var removed, added []*HubConnection
	var reinit []*HubConnection

	s.hubMu.Lock()

	// Detect removals: connections that exist but are not in newCreds
	// (skip "local" connection which comes from InMemoryCredentials)
	for name, conn := range s.hubConnections {
		if name == "local" && s.config.InMemoryCredentials != nil {
			continue
		}
		if _, exists := newCreds[name]; !exists {
			slog.Info("Removing hub connection", "name", name)
			removed = append(removed, conn)
			delete(s.hubConnections, name)
		}
	}

	// Detect additions and modifications
	for name, c := range newCreds {
		existingConn, exists := s.hubConnections[name]
		if !exists {
			// New connection
			conn, err := s.createHubConnection(name, c)
			if err != nil {
				slog.Warn("Failed to create new hub connection", "name", name, "error", err)
				continue
			}
			s.hubConnections[name] = conn
			slog.Info("Added new hub connection", "name", name, "brokerID", c.BrokerID)

			added = append(added, conn)
		} else {
			// Check if credentials changed. Compare against the latest
			// requested credentials, which an earlier reload's
			// reinitialize may not have applied yet.
			existingCreds := existingConn.latestCredentials()
			if existingCreds == nil ||
				existingCreds.BrokerID != c.BrokerID ||
				existingCreds.SecretKey != c.SecretKey ||
				existingCreds.HubEndpoint != c.HubEndpoint {

				slog.Info("Reinitializing hub connection", "name", name)
				existingConn.requestReinitialize(c)
				reinit = append(reinit, existingConn)
			} else if existingConn.retryFailedReinitialize() {
				// Unchanged, but its last reinitialize failed and its
				// backoff has passed: retry it.
				slog.Debug("Retrying failed reinitialize of hub connection", "name", name)
				reinit = append(reinit, existingConn)
			}
		}
	}

	s.hubMu.Unlock()

	// A removed connection is closed, not just stopped, so that a Start
	// or reinitialize still queued on it cannot restart its services.
	for _, conn := range removed {
		conn.close()
	}
	// Start services for the new connections.
	for _, conn := range added {
		go func(conn *HubConnection) {
			if err := conn.Start(ctx, s); err != nil {
				slog.Error("Failed to start new hub connection", "name", conn.Name, "error", err)
			}
		}(conn)
	}
	for _, conn := range reinit {
		s.applyReinitializeAsync(ctx, conn)
	}

	// Rebuild for added and removed connections. Reinitialized connections
	// rebuild again once their reinitialize has finished (above).
	s.buildAuthMiddleware()

	return nil
}

// applyReinitializeAsync applies the connection's requested
// reinitialize on a new goroutine. A failed reinitialize is logged by
// applyRequestedReinitialize and retried on a later credential watcher
// tick, with backoff (see retryFailedReinitialize).
func (s *Server) applyReinitializeAsync(ctx context.Context, conn *HubConnection) {
	go func() {
		applied, _ := conn.applyRequestedReinitialize(ctx, s)
		if applied {
			// The new credentials are in place only now, so a
			// credential change takes effect here, after reinitialize.
			// Rebuild even if a later step of the reinitialize failed,
			// so what is in effect matches what the connection holds.
			s.buildAuthMiddleware()
		}
	}()
}

// buildProjectFilterForHub builds a project filter function for a specific hub endpoint.
// In multi-hub mode, each heartbeat should only report projects that belong to its hub.
// In single-hub mode or when only one connection exists, no filtering is applied.
func (s *Server) buildProjectFilterForHub(hubEndpoint string) func(string) bool {
	s.hubMu.RLock()
	connCount := len(s.hubConnections)
	s.hubMu.RUnlock()

	// Single-hub mode: no filtering needed
	if connCount <= 1 {
		return nil
	}

	// Multi-hub mode: build a filter from project settings
	// Scan projects and check which ones have their hub.endpoint matching this connection
	return func(projectID string) bool {
		// For now, try to find the project's settings to determine its hub endpoint.
		// This requires the agent manager to provide project paths.
		// As a simple implementation, we scan agents and check their project settings.
		mgr := s.currentManager()
		if mgr == nil {
			return true // Can't filter without a manager
		}

		agents, err := mgr.List(context.Background(), nil)
		if err != nil {
			return true // Allow on error
		}

		for _, ag := range agents {
			agProjectID := ag.ProjectID
			if agProjectID == "" {
				agProjectID = ag.Project
			}
			if agProjectID != projectID {
				continue
			}

			// Found an agent in this project, check its project path settings
			if ag.ProjectPath == "" {
				continue
			}

			projectSettings, err := config.LoadProjectSettingsFromDir(resolveProjectSettingsDir(ag.ProjectPath))
			if err != nil {
				continue
			}

			ep := projectSettings.GetHubEndpoint()
			if ep != "" {
				return ep == hubEndpoint
			}
		}

		// If we can't determine the project's hub, include it (safe default)
		return true
	}
}

// isMultiHubMode returns true if the broker is connected to more than one hub.
func (s *Server) isMultiHubMode() bool {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	return len(s.hubConnections) > 1
}

// isGlobalProject returns true if this is the global project.
// A request with a specific (non-empty, non-"global") ProjectID is never the
// global project, even when projectPath is empty (e.g. git-based projects where the
// broker resolves the workspace from a git remote rather than a local path).
func (s *Server) isGlobalProject(projectID, projectPath string) bool {
	return projectID == "global" || (projectID == "" && projectPath == "")
}

// resolveHubConnection resolves the hub connection for a request, routing to
// the correct connection based on the X-Scion-Hub-Connection header.
func (s *Server) resolveHubConnection(r *http.Request) *HubConnection {
	connName := r.Header.Get("X-Scion-Hub-Connection")
	if connName != "" {
		s.hubMu.RLock()
		conn, ok := s.hubConnections[connName]
		s.hubMu.RUnlock()
		if ok && conn.Hydrator != nil {
			return conn
		}
	}

	// Fallback: return first available connection with a hydrator
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	for _, conn := range s.hubConnections {
		if conn.Hydrator != nil {
			return conn
		}
	}
	return nil
}

// resolveHubNameForLaunch picks the hub connection name a launch's reports
// should target, following design t1-async-create-v11.md §3.8.5's routing
// order, stopping at the first that resolves to a connection with a
// HubClient: (1) the X-Scion-Hub-Connection header (set by the control
// channel, controlchannel.go); (2) the hub whose key authenticated the
// request (brokerauth.go's authenticatingHubConnFromContext); (3) the only
// connection. Returns "" when none of these resolve (e.g. more than one
// connection and neither 1 nor 2 identified one) — the sender then fans out
// to every connection with a HubClient (routing rule 4), exactly as
// reportMessageFailure does.
func (s *Server) resolveHubNameForLaunch(r *http.Request) string {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()

	if connName := r.Header.Get("X-Scion-Hub-Connection"); connName != "" {
		if conn, ok := s.hubConnections[connName]; ok && conn.HubClient != nil {
			return connName
		}
	}
	if connName := authenticatingHubConnFromContext(r.Context()); connName != "" {
		if conn, ok := s.hubConnections[connName]; ok && conn.HubClient != nil {
			return connName
		}
	}
	var only string
	count := 0
	for name, conn := range s.hubConnections {
		if conn.HubClient == nil {
			continue
		}
		only = name
		count++
		if count > 1 {
			return ""
		}
	}
	if count == 1 {
		return only
	}
	return ""
}

// resolveHubEndpointFromRequest returns the hub endpoint for the hub connection
// identified by the X-Scion-Hub-Connection header. This allows the broker to
// use the correct hub endpoint when dispatched by a remote hub, rather than
// falling back to its own config.HubEndpoint (which may point to a different hub).
func (s *Server) resolveHubEndpointFromRequest(r *http.Request) string {
	connName := r.Header.Get("X-Scion-Hub-Connection")
	if connName == "" {
		return ""
	}
	s.hubMu.RLock()
	conn, ok := s.hubConnections[connName]
	s.hubMu.RUnlock()
	if ok {
		return conn.snapshot().HubEndpoint
	}
	return ""
}

// logHubConnections logs a summary of all active hub connections.
func (s *Server) logHubConnections() {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()

	count := len(s.hubConnections)
	if count == 0 {
		slog.Info("No hub connections configured")
		return
	}

	for _, conn := range s.hubConnections {
		// Reinitialize writes these fields under conn.mu.
		snap := conn.snapshot()
		endpoint := snap.HubEndpoint
		authMode := snap.AuthMode
		hasHeartbeat := snap.Heartbeat != nil
		hasControlChannel := snap.HasControlChannel

		attrs := []slog.Attr{
			slog.String("name", conn.Name),
			slog.String("endpoint", endpoint),
			slog.String("status", string(conn.GetStatus())),
		}

		if authMode != "" {
			attrs = append(attrs, slog.String("auth", string(authMode)))
		}

		if conn.IsColocated {
			attrs = append(attrs, slog.Bool("colocated", true))
		}

		attrs = append(attrs,
			slog.Bool("heartbeat", hasHeartbeat),
			slog.Bool("control_channel", hasControlChannel),
		)

		slog.LogAttrs(context.Background(), slog.LevelInfo, "Hub connection active", attrs...)
	}

	mode := "single-hub"
	if count > 1 {
		mode = "multi-hub"
	}
	slog.Info("Hub connections summary", "total", count, "mode", mode)
}

// registerRoutes sets up all API routes.
func (s *Server) registerRoutes() {
	// Health endpoints
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/readyz", s.handleReadyz)

	// API v1 routes
	s.mux.HandleFunc("/api/v1/info", s.handleInfo)
	s.mux.HandleFunc("/api/v1/hub-connections", s.handleHubConnections)

	// Agent routes
	s.mux.HandleFunc("/api/v1/agents", s.handleAgents)
	s.mux.HandleFunc("/api/v1/agents/", s.handleAgentByID)

	// Project routes
	s.mux.HandleFunc("/api/v1/projects/", s.handleProjectBySlug)

	// Image state endpoints
	s.mux.HandleFunc("/api/v1/images/status", s.handleImageStatus)
	s.mux.HandleFunc("/api/v1/images/pull", s.handleImagePull)
	s.mux.HandleFunc("/api/v1/images/local", s.handleImageDeleteLocal)

	// Workspace sync routes (for Hub-initiated sync via control channel)
	s.mux.HandleFunc("/api/v1/workspace/upload", s.handleWorkspaceUpload)
	s.mux.HandleFunc("/api/v1/workspace/apply", s.handleWorkspaceApply)
}

// applyMiddleware wraps the handler with middleware.
func (s *Server) applyMiddleware(h http.Handler) http.Handler {
	return s.outerMiddleware(s.innerMiddleware(h))
}

// innerMiddleware is the middleware that runs after authentication:
// profile resolution, recovery, request logging and CORS.
func (s *Server) innerMiddleware(h http.Handler) http.Handler {
	// Apply middleware in reverse order (last applied runs first)
	h = s.profileResolutionMiddleware(h)
	h = s.recoveryMiddleware(h)
	if s.requestLogger != nil {
		h = logging.RequestLogMiddleware(s.requestLogger, "broker", logging.BrokerPathPatterns(), s.config.SlowRequestThreshold)(h)
	} else {
		h = s.loggingMiddleware(h)
	}
	if s.config.CORSEnabled {
		h = s.corsMiddleware(h)
	}
	return h
}

// outerMiddleware is broker authentication (when configured) inside OTel
// tracing.
func (s *Server) outerMiddleware(h http.Handler) http.Handler {
	// The handler is built once (and once per control channel), but
	// buildAuthMiddleware can set this component up after the handler is
	// built, so look it up per request instead of capturing it here.
	h = s.currentMiddlewareGate(h)

	// OTel HTTP tracing (outermost - wraps all middleware for full request lifecycle)
	h = otelhttp.NewHandler(h, "broker")

	return h
}

// currentMiddlewareGate passes each request through the component that
// buildAuthMiddleware has in place at the time. When broker auth is enabled
// but no hub keys are loaded yet (pending registration, or a credential
// that failed to load), only the health endpoints are served and every
// other request is refused, so the API is never served without auth. With
// broker auth disabled, requests go straight to next.
func (s *Server) currentMiddlewareGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mw := s.loadBrokerMiddleware(); mw != nil {
			mw.ServeWith(w, r, next)
			return
		}
		if s.config.BrokerAuthEnabled && !isHealthPath(r.URL.Path) {
			writeBrokerAuthUnavailable(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isHealthPath reports whether path is one of the broker's unauthenticated
// health endpoints.
func isHealthPath(path string) bool {
	return path == "/healthz" || path == "/readyz"
}

// writeBrokerAuthUnavailable answers a request that arrived while broker
// auth is enabled but no hub keys are loaded.
func writeBrokerAuthUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprint(w, `{"error":{"code":"broker_auth_unavailable","message":"no hub keys are loaded; only health endpoints are served until keys are loaded"}}`)
}

// loadBrokerMiddleware returns the middleware in place now, or nil.
func (s *Server) loadBrokerMiddleware() *MultiKeyBrokerAuthMiddleware {
	return s.brokerAuthMiddleware.Load()
}

// corsMiddleware adds CORS headers.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}

		// Check if origin is allowed
		allowed := false
		for _, o := range s.config.CORSAllowedOrigins {
			if o == "*" || o == origin {
				allowed = true
				break
			}
		}

		if allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", strings.Join(s.config.CORSAllowedMethods, ", "))
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(s.config.CORSAllowedHeaders, ", "))
			w.Header().Set("Access-Control-Max-Age", fmt.Sprintf("%d", s.config.CORSMaxAge))
		}

		// Handle preflight
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// loggingMiddleware logs requests.
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}

		// Extract contextual metadata for logging.
		traceID := logging.ExtractTraceIDFromHeaders(r)

		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("remote_addr", r.RemoteAddr),
		}
		if traceID != "" {
			attrs = append(attrs, slog.String(logging.AttrTraceID, traceID))
		}

		if s.config.Debug {
			slog.Debug("Incoming request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("query", r.URL.RawQuery),
			)
		}

		next.ServeHTTP(wrapped, r)

		duration := time.Since(start)
		level := slog.LevelInfo
		if wrapped.statusCode >= 500 {
			level = slog.LevelError
		} else if wrapped.statusCode >= 400 {
			level = slog.LevelWarn
		}

		slog.LogAttrs(r.Context(), level, "Request completed",
			append(attrs,
				slog.Int("status", wrapped.statusCode),
				slog.Duration("duration", duration),
			)...,
		)
	})
}

// recoveryMiddleware recovers from panics.
func (s *Server) recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				slog.Error("Panic recovered",
					slog.String("panic_type", fmt.Sprintf("%T", err)),
					slog.String("path", r.URL.Path),
				)
				InternalError(w)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// responseWriter wraps http.ResponseWriter to capture status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Helper functions

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(data)
}

// defaultMaxJSONBodyBytes bounds Runtime Broker JSON request bodies at
// apiclient.MaxSignedRequestBodyBytes (2 MiB), matching the HMAC middleware
// ceiling so unauthenticated/local requests cannot trigger unbounded reads.
const defaultMaxJSONBodyBytes int64 = apiclient.MaxSignedRequestBodyBytes

const defaultBodyTooLargeMsg = "request body exceeds maximum size"

func isMaxBytesError(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}

// readJSON reads JSON from request body with defaultMaxJSONBodyBytes enforced.
func readJSON(r *http.Request, v interface{}) error {
	return readJSONWithLimit(nil, r, defaultMaxJSONBodyBytes, v)
}

func readJSONWithLimit(w http.ResponseWriter, r *http.Request, maxBytes int64, v interface{}) error {
	if r.Body == nil {
		return fmt.Errorf("empty request body")
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxJSONBodyBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	return json.NewDecoder(r.Body).Decode(v)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := readJSONWithLimit(w, r, defaultMaxJSONBodyBytes, v); err != nil {
		if isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", defaultBodyTooLargeMsg, nil)
			return false
		}
		BadRequest(w, "Invalid request body: "+err.Error())
		return false
	}
	return true
}

// extractID extracts the ID from a URL path like "/api/v1/agents/{id}".
func extractID(r *http.Request, prefix string) string {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	path = strings.TrimPrefix(path, "/")
	// Remove any trailing path segments
	if idx := strings.Index(path, "/"); idx != -1 {
		path = path[:idx]
	}
	return path
}

// extractAction extracts the action from a URL path like "/api/v1/agents/{id}/start".
func extractAction(r *http.Request, prefix string) (id, action string) {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	path = strings.TrimPrefix(path, "/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 {
		return "", ""
	}
	id = parts[0]
	if len(parts) > 1 {
		action = parts[1]
	}
	return
}

// HubConnectionCount returns the number of Hub connections the server has
// (the connections its control channel and heartbeat run on).
func (s *Server) HubConnectionCount() int {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	return len(s.hubConnections)
}

// IsControlChannelConnected reports whether the broker has at least one live
// control-channel WebSocket. Returns true when no control channel is configured
// (e.g. Cloud Run stateless brokers) so callers can treat "no channel" as healthy.
func (s *Server) IsControlChannelConnected() bool {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()

	if len(s.hubConnections) == 0 {
		return !s.config.ControlChannelEnabled
	}

	for _, conn := range s.hubConnections {
		conn.mu.RLock()
		cc := conn.ControlChannel
		conn.mu.RUnlock()
		if cc != nil && cc.IsConnected() {
			return true
		}
	}
	return !s.config.ControlChannelEnabled
}
