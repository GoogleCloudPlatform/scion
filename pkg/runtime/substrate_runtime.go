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

// SubstrateRuntime implements runtime.Runtime for Agent Substrate
// (github.com/agent-substrate/substrate), a Kubernetes-hosted actor runtime.
// See deploy/substrate/README.md for the design this implements.
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/kubernetes"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Bounds not exposed as settings (TemplateReadyTimeout and TemplateGC* are
// configurable — substrate-runtime.md §2).
const (
	defaultActorRunningTimeout = 5 * time.Minute
	actorRunningPollInterval   = 2 * time.Second
	defaultHealthzTimeout      = 5 * time.Minute
	defaultExecTimeout         = 60 * time.Second
	minSubstrateExecTimeout    = 1 * time.Second
	maxSubstrateExecTimeout    = 10 * time.Minute // matches pkg/sciontool/substrate.maxExecTimeout (600s)
	// substrateBootstrapJWTExpirationSeconds is the lifetime requested from
	// ateapi's Control.MintActorJwt for POST /scion/v1/bootstrap. 300s (5 min)
	// is the minimum allowed by ateapi.proto (+k8s:minimum=300).
	substrateBootstrapJWTExpirationSeconds = int64(300)
)

// substrateAgentRecord holds the fields List, Run(Resume), and Delete need
// that ListActors/GetActor cannot return (Substrate actors carry no labels —
// substrate-runtime.md §4), synthesised from the broker's own record of what
// it passed to Run. Persisted alongside the control token and exec redaction
// secrets in a per-actor Kubernetes Secret (substrate_state_store.go) so
// restarts and multi-replica deployments preserve actor identity and control.
type substrateAgentRecord struct {
	Atespace      string            `json:"atespace,omitempty"`
	ActorName     string            `json:"actor_name,omitempty"`
	ContainerName string            `json:"container_name,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Template      string            `json:"template,omitempty"`
	HarnessConfig string            `json:"harness_config,omitempty"`
	Project       string            `json:"project,omitempty"`
	ProjectID     string            `json:"project_id,omitempty"`
	ProjectPath   string            `json:"project_path,omitempty"`
	Image         string            `json:"image,omitempty"`
}

// agentName returns the Scion agent slug (or container name when scion.name
// was not set by a direct runtime caller) recorded for this actor.
func (rec *substrateAgentRecord) agentName() string {
	if rec == nil {
		return ""
	}
	if name := rec.Labels["scion.name"]; name != "" {
		return name
	}
	return rec.ContainerName
}

// SubstrateRuntime implements runtime.Runtime for Agent Substrate.
type SubstrateRuntime struct {
	cfg          config.V1SubstrateConfig
	client       ateapipb.ControlClient
	conn         *grpc.ClientConn // non-nil only when this runtime opened it (nil for injected test clients)
	router       *substrate.RouterClient
	jwksProvider substrate.ActorJWKSProvider
	// k8sClient is not read by GetLogs — the dialer, JWKS client, and
	// stateStore receive their own clientset references directly at
	// construction. Retained so tests can inject a fake clientset and assert,
	// with a real client-go fake's Actions(), that GetLogs makes no Kubernetes
	// call.
	k8sClient kubernetes.Interface

	// stateStore persists per-actor records, control tokens, and exec
	// redaction secrets outside process memory (Kubernetes Secrets in
	// production). Nil in in-memory-only unit test fixtures.
	stateStore substrateStateStore
	// stateCache is nil in production so all SubstrateRuntime instances in
	// the broker process share the package-level maps (see
	// substrateAgentStateMu). Non-nil only in isolated multi-replica HA tests.
	stateCache *substrateAgentStateCache

	now   func() time.Time
	sleep func(time.Duration)

	// sleepCtx is the cancellable wait polling loops use between retries, so a
	// cancelled Run/Suspend/Resume context returns promptly instead of blocking
	// out a full poll interval.
	sleepCtx func(context.Context, time.Duration) error

	// healthzTimeout bounds how long Run waits for the control server to
	// report awaiting-bootstrap. A struct field (rather than always using
	// defaultHealthzTimeout directly) so tests can shrink it and exercise
	// the timeout path in well under defaultHealthzTimeout's 5 minutes.
	healthzTimeout time.Duration

	// newActorName mints a unique Substrate actor name for each fresh Run.
	// Defaults to newSubstrateActorName; overridable in tests to inject
	// deterministic names (e.g. exercising CreateActor AlreadyExists).
	newActorName func() string

	// digestResolver resolves registry-qualified image tags to immutable
	// sha256 digests when cfg.ImageDigestResolution is "" or "resolve".
	// Nil in NewSubstrateRuntimeForTest unless injected via
	// SetDigestResolverForTest so unit tests never contact external registries.
	digestResolver *substrate.DigestResolver
}

// substrateAgentStateMu guards substrateControlTokens, substrateAgentRecords,
// substrateExecSecrets, and substrateInFlightCreates, which are shared
// process-wide across every SubstrateRuntime instance regardless of which
// config produced it.
//
// Per-agent state must live at this scope, not on the SubstrateRuntime
// instance: the broker resolves substrate as an auxiliary runtime keyed
// only by Name() ("substrate") and holds exactly one such runtime at a
// time, while NewSubstrateRuntime's memoization below is keyed per
// V1SubstrateConfig — a config change (editing egress_allow,
// snapshot_storage, ...), or a second substrate profile with different
// settings, produces a genuinely different *SubstrateRuntime instance. If
// control tokens and agent records lived on that instance instead of here,
// an agent started under one config would become unreachable for
// exec/list-with-project-labels the moment the broker resolved a different
// config — the same class of problem the per-instance gRPC connection
// memoization below addresses (there, triggered by every `start`; here, by
// a config change): moving this state to the one thing every instance
// shares, the process, is what keeps it reachable regardless of which
// config resolved the runtime.
var (
	substrateAgentStateMu sync.Mutex
	// substrateControlTokens maps "<atespace>/<actor>" to the control_token
	// minted at bootstrap (substrate-runtime.md §4 step 8: "keep it in
	// memory, keyed by `<atespace>/<actor>`").
	substrateControlTokens = make(map[string]string)
	// substrateAgentRecords maps actor UID to the label/metadata record
	// synthesised at Run (substrate-runtime.md §4: keyed by actor UID).
	substrateAgentRecords = make(map[string]*substrateAgentRecord)
	// substrateExecSecrets maps "<atespace>/<actor>" (the same id
	// substrateControlTokens is keyed by, set and deleted alongside it) to
	// that actor's substrateSecretCandidates, captured once at Run. Exec and
	// ExecWithStdin have no RunConfig of their own to redact against — only
	// id — so this is what lets them run a doExec failure (which can embed
	// the command's own stderr, or an HTTP error body) through the same
	// redactEnvValues scrubbing Run's own errors get via SubstrateRuntime.redact,
	// instead of returning it to the caller unredacted.
	substrateExecSecrets = make(map[string]map[string]string)
	// substrateInFlightCreates tracks fresh Run calls currently creating an
	// actor before recordAgentState publishes the UID-keyed record, so two
	// concurrent starts for the same agent cannot race past
	// rejectLiveDuplicateActor and mint two live UUID actors.
	substrateInFlightCreates   = make(map[uint64]substrateInFlightCreate)
	substrateInFlightCreateSeq uint64
	// substrateActorEgressUIDs maps actor UID to the server-assigned UID of
	// its "default" EgressPolicy, recorded at CreateActorEgressPolicy so
	// DeleteResource can pass a UID precondition when deleting the policy.
	substrateActorEgressUIDs = make(map[string]string)
	// substratePreparedActors records actor UIDs whose control server has been
	// quiesced and reset to awaiting-bootstrap via /scion/v1/prepare-snapshot
	// immediately before suspending, so CreateTag does not need to wake them
	// again if they are already suspended in a clean taggable state.
	substratePreparedActors = make(map[string]bool)
)

type substrateInFlightCreate struct {
	atespace      string
	projectID     string
	slug          string
	containerName string
}

type substrateActorLockEntry struct {
	sem  chan struct{}
	refs int
}

var (
	substrateActorLocksMu sync.Mutex
	substrateActorLocks   = make(map[string]*substrateActorLockEntry)
)

// lockSubstrateActor serializes lifecycle mutations (Delete, Suspend, Resume,
// and Run's in-place runResume) on a single Substrate actor id
// ("<atespace>/<actor>"), preventing a stale Delete(run-1) from interleaving
// with an in-place runResume advancing the same actor UID from run-1 to run-2.
// Waiting respects ctx.Done() so a bounded caller (for example a timed delete)
// never pins a goroutine behind a multi-minute poll on the same actor.
//
// Lock ordering: callers always acquire a per-actor lock before
// substrateAgentStateMu (never the reverse), and substrateActorLocksMu is a
// leaf lock.
func lockSubstrateActor(ctx context.Context, id string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	substrateActorLocksMu.Lock()
	entry := substrateActorLocks[id]
	if entry == nil {
		entry = &substrateActorLockEntry{sem: make(chan struct{}, 1)}
		substrateActorLocks[id] = entry
	}
	entry.refs++
	substrateActorLocksMu.Unlock()

	releaseRef := func() {
		substrateActorLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 && substrateActorLocks[id] == entry {
			delete(substrateActorLocks, id)
		}
		substrateActorLocksMu.Unlock()
	}

	select {
	case entry.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.sem
				releaseRef()
			})
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

// substrateRuntimesMu and substrateRuntimes memoize SubstrateRuntime
// instances process-wide, keyed on a canonical encoding of the effective
// V1SubstrateConfig (substrateRuntimeCacheKey). This is about connections,
// not per-agent state (see substrateAgentStateMu above): each distinct
// config gets its own gRPC ClientConn, router client, and CA, since those
// legitimately differ per config, while per-agent state is shared by every
// instance regardless of config.
//
// This exists because the broker treats substrate as an auxiliary runtime,
// not its default one (substrate-runtime.md §2 never makes it the
// default): pkg/runtimebroker resolves a fresh Runtime from settings via
// GetRuntime on every `start` whose profile isn't the default, and would
// otherwise call NewSubstrateRuntime again each time. Without memoization,
// every call would dial a brand new gRPC ClientConn that is never closed,
// leaking one connection per agent start.
var (
	substrateRuntimesMu sync.Mutex
	substrateRuntimes   = make(map[string]*SubstrateRuntime)
)

// substrateRuntimeBuilder constructs a fresh *SubstrateRuntime for cfg
// (dialing ateapi and building a Kubernetes client). It is a package
// variable so tests can replace it with a fake and exercise the
// memoization/registry logic in NewSubstrateRuntime without real network or
// cluster access.
var substrateRuntimeBuilder = newSubstrateRuntimeFromConfig

// substrateRuntimeCacheKey returns a canonical, deterministic string key for
// cfg. encoding/json sorts map keys and has no other source of
// nondeterminism for this struct (all fields are booleans, strings, ints,
// string maps, slices, or nested egress rule structs), so two configs with the
// same field values always produce the same key regardless of construction order.
func substrateRuntimeCacheKey(cfg config.V1SubstrateConfig) (string, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("substrate: encode config for runtime memoization: %w", err)
	}
	return string(b), nil
}

// NewSubstrateRuntime returns the process-wide SubstrateRuntime for sc,
// building one on first use and reusing it on every subsequent call with an
// equal config (see substrateRuntimesMu). There is no auto-detect path for
// substrate (substrate-runtime.md §2): callers only reach this constructor when
// a profile explicitly selects it.
//
// Errors fall into two classes, and only the first matches
// ErrSubstrateProfileInvalid:
//   - deterministic config validation failures (a missing required endpoint,
//     or a block substrate.Validate rejects): the same settings fail the same
//     way on every attempt, so they are tagged with the sentinel;
//   - construct-time dependency failures from substrateRuntimeBuilder
//     (building the Kubernetes client, substrate.Dial's trust-bundle/CA load
//     and API dial): these can be transient, so they are returned untagged
//     and a broker whose default runtime hits one starts degraded rather
//     than refusing to start.
func NewSubstrateRuntime(sc *config.V1SubstrateConfig) (*SubstrateRuntime, error) {
	if sc == nil {
		sc = &config.V1SubstrateConfig{}
	}
	if sc.APIEndpoint == "" {
		return nil, substrateProfileInvalid(fmt.Errorf("substrate: runtimes.<name>.substrate.api_endpoint is required"))
	}
	if sc.RouterEndpoint == "" {
		return nil, substrateProfileInvalid(fmt.Errorf("substrate: runtimes.<name>.substrate.router_endpoint is required"))
	}
	if err := substrate.Validate(sc); err != nil {
		return nil, substrateProfileInvalid(err)
	}

	key, err := substrateRuntimeCacheKey(*sc)
	if err != nil {
		return nil, err
	}

	substrateRuntimesMu.Lock()
	defer substrateRuntimesMu.Unlock()

	if rt, ok := substrateRuntimes[key]; ok {
		return rt, nil
	}

	rt, err := substrateRuntimeBuilder(*sc)
	if err != nil {
		return nil, err
	}
	substrateRuntimes[key] = rt
	return rt, nil
}

// SetSubstrateRuntimeBuilderForTest overrides the process-wide constructor
// NewSubstrateRuntime uses to build a fresh *SubstrateRuntime for a config
// it hasn't seen before, for tests in other packages (e.g.
// pkg/runtimebroker) that need to exercise the real memoized-by-config
// resolution path — pkg/runtime/factory.go's "substrate" case calling
// NewSubstrateRuntime, exactly as pkg/agent.ResolveRuntimeWithRecord/GetRuntime do in
// production — without dialing real ateapi/Kubernetes.
//
// Also swaps substrateRuntimes (the memo NewSubstrateRuntime caches built
// instances in) for a fresh, empty map, and restores both the builder and
// the memo together in the returned func — mirroring
// resetSubstrateRuntimeRegistryForTest, this package's own in-package
// equivalent, which other packages cannot call since it is unexported.
// Without this, a fake instance built under a test's builder (e.g. one
// wired to an httptest server the test then closes) stays cached in the
// process-wide memo under its config's key after the test ends, and a
// later call with an equal config — in the same test's next iteration, a
// different test, or a shuffled run — gets that stale fake back instead of
// building a fresh one, hanging or failing against a server that no longer
// exists.
//
// Call the returned func (e.g. via t.Cleanup) to restore the previous
// builder and memo together.
func SetSubstrateRuntimeBuilderForTest(builder func(config.V1SubstrateConfig) (*SubstrateRuntime, error)) (restore func()) {
	substrateRuntimesMu.Lock()
	prevBuilder := substrateRuntimeBuilder
	prevRuntimes := substrateRuntimes
	substrateRuntimeBuilder = builder
	substrateRuntimes = make(map[string]*SubstrateRuntime)
	substrateRuntimesMu.Unlock()
	return func() {
		substrateRuntimesMu.Lock()
		substrateRuntimeBuilder = prevBuilder
		substrateRuntimes = prevRuntimes
		substrateRuntimesMu.Unlock()
	}
}

// WipeSubstrateAgentStateForTest clears the process-wide
// substrateControlTokens, substrateAgentRecords, substrateExecSecrets, and
// substrateInFlightCreates maps, for tests in other packages (e.g.
// pkg/runtimebroker) that need to simulate a runtime process
// restart against a *SubstrateRuntime built over a fake ateapi client. This
// is test-only support, exported (rather than kept package-private like
// this package's own equivalent used by substrate_restart_test.go) solely
// because pkg/runtimebroker cannot reach an unexported symbol here; nothing
// in production ever calls it — the real analog of "wipe" is simply a new
// broker process starting with empty maps. Call the returned func (e.g. via
// t.Cleanup) to restore the previous contents.
func WipeSubstrateAgentStateForTest() (restore func()) {
	substrateAgentStateMu.Lock()
	prevTokens, prevRecords, prevSecrets := substrateControlTokens, substrateAgentRecords, substrateExecSecrets
	prevInFlight, prevInFlightSeq := substrateInFlightCreates, substrateInFlightCreateSeq
	prevStaged, prevNextStage := substrateStagedExecSecrets, substrateNextStageID
	prevIDToUID, prevEgressUIDs, prevStoreKeys := substrateActorIDToUID, substrateActorEgressUIDs, substrateStoreKeyByID
	prevEntryGen, prevDeletedGen := substrateEntryGen, substrateDeletedGen
	prevGen, prevReads := substrateStateGen, substrateInFlightReads
	prevPrepared := substratePreparedActors
	substrateControlTokens = make(map[string]string)
	substrateAgentRecords = make(map[string]*substrateAgentRecord)
	substrateExecSecrets = make(map[string]map[string]string)
	substrateInFlightCreates = make(map[uint64]substrateInFlightCreate)
	substrateInFlightCreateSeq = 0
	substrateStagedExecSecrets = make(map[string]map[uint64]map[string]string)
	substrateNextStageID = 0
	substrateActorIDToUID = make(map[string]string)
	substrateActorEgressUIDs = make(map[string]string)
	substrateStoreKeyByID = make(map[string]string)
	substrateEntryGen = make(map[string]uint64)
	substrateDeletedGen = make(map[string]uint64)
	substrateStateGen = 0
	substrateInFlightReads = 0
	substratePreparedActors = make(map[string]bool)
	substrateAgentStateMu.Unlock()
	return func() {
		substrateAgentStateMu.Lock()
		substrateControlTokens, substrateAgentRecords, substrateExecSecrets = prevTokens, prevRecords, prevSecrets
		substrateInFlightCreates, substrateInFlightCreateSeq = prevInFlight, prevInFlightSeq
		substrateStagedExecSecrets, substrateNextStageID = prevStaged, prevNextStage
		substrateActorIDToUID, substrateActorEgressUIDs, substrateStoreKeyByID = prevIDToUID, prevEgressUIDs, prevStoreKeys
		substrateEntryGen, substrateDeletedGen = prevEntryGen, prevDeletedGen
		substrateStateGen, substrateInFlightReads = prevGen, prevReads
		substratePreparedActors = prevPrepared
		substrateAgentStateMu.Unlock()
	}
}

// newSubstrateRuntimeFromConfig builds a fresh SubstrateRuntime by dialing
// ateapi, building an in-cluster Kubernetes client, and loading persisted
// per-actor state from Kubernetes Secrets. This is substrateRuntimeBuilder's
// production implementation.
func newSubstrateRuntimeFromConfig(sc config.V1SubstrateConfig) (*SubstrateRuntime, error) {
	k8sClient, err := k8s.NewClientWithContext("", "")
	if err != nil {
		return nil, fmt.Errorf("substrate: build Kubernetes client: %w", err)
	}

	ctx := context.Background()
	conn, err := substrate.Dial(ctx, k8sClient.Clientset, substrate.DialerConfig{
		APIEndpoint:        sc.APIEndpoint,
		TokenAudience:      sc.TokenAudience,
		CAFile:             sc.CAFile,
		ClusterTrustBundle: sc.ClusterTrustBundle,
		ClientCertFile:     sc.APIClientCertFile,
	})
	if err != nil {
		return nil, err
	}
	routerTLS, err := substrate.NewRouterTLSSource(ctx, k8sClient.Clientset, &sc)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	var jwksProvider substrate.ActorJWKSProvider
	if substrate.EffectiveBootstrapAuth(sc) == config.SubstrateBootstrapAuthActorJWT {
		jwksProvider, err = substrate.NewActorJWKSClient(ctx, k8sClient.Clientset, &sc)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	var digestResolver *substrate.DigestResolver
	if sc.ImageDigestResolution != substrate.ImageDigestResolutionStrict {
		digestResolver = substrate.NewDigestResolver(sc)
	}

	stateNS := sc.StateNamespace
	if stateNS == "" {
		ns, nsErr := substrate.CurrentPodNamespace()
		if nsErr != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("substrate: determine state persistence namespace (set state_namespace or run in-cluster): %w", nsErr)
		}
		stateNS = ns
	}

	rt := &SubstrateRuntime{
		cfg:    sc,
		client: substrate.NewControlClient(conn),
		conn:   conn,
		router: substrate.NewRouterClientWithOptions(substrate.RouterOptions{
			Endpoint:        sc.RouterEndpoint,
			ConnectEndpoint: sc.RouterConnectEndpoint,
			TLS:             routerTLS,
		}),
		jwksProvider:   jwksProvider,
		k8sClient:      k8sClient.Clientset,
		stateStore:     newK8sSubstrateStateStore(k8sClient.Clientset, stateNS),
		now:            time.Now,
		sleepCtx:       sleepWithContext,
		healthzTimeout: defaultHealthzTimeout,
		digestResolver: digestResolver,
	}

	loadCtx, cancel := context.WithTimeout(ctx, substrateStateStartupTimeout)
	defer cancel()
	count, lerr := rt.syncAllStateFromStore(loadCtx)
	if lerr != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("substrate: load persisted actor state from namespace %q (ensure the broker ServiceAccount has Secrets RBAC): %w", stateNS, lerr)
	}
	runtimeLog().Info("substrate: loaded persisted actor state", "namespace", stateNS, "count", count)
	return rt, nil
}

// SetActorJWKSProviderForTest injects an ActorJWKSProvider into a
// SubstrateRuntime built for tests (via NewSubstrateRuntimeForTest) so callers
// can exercise the full MintActorJwt bootstrap path without a live OIDC server.
func (r *SubstrateRuntime) SetActorJWKSProviderForTest(p substrate.ActorJWKSProvider) {
	r.jwksProvider = p
}

// NewSubstrateRuntimeForTest builds a SubstrateRuntime with injected
// dependencies and no real network/cluster access, for unit tests. Exported
// so tests in other packages (e.g. pkg/agent, pkg/runtimebroker) can drive a
// real SubstrateRuntime — List/Delete/Run's actual logic, not a
// reimplementation of it — through a fake ateapipb.ControlClient and
// substrate.RouterClient, the same way this package's own tests do.
// When both k8sClient is non-nil and cfg.StateNamespace is non-empty,
// Kubernetes Secret state persistence is enabled against k8sClient in that
// namespace.
func NewSubstrateRuntimeForTest(client ateapipb.ControlClient, router *substrate.RouterClient, k8sClient kubernetes.Interface, cfg config.V1SubstrateConfig) *SubstrateRuntime {
	var stateStore substrateStateStore
	if k8sClient != nil && cfg.StateNamespace != "" {
		stateStore = newK8sSubstrateStateStore(k8sClient, cfg.StateNamespace)
	}
	return &SubstrateRuntime{
		cfg:            cfg,
		client:         client,
		router:         router,
		k8sClient:      k8sClient,
		stateStore:     stateStore,
		now:            time.Now,
		sleepCtx:       func(context.Context, time.Duration) error { return nil },
		healthzTimeout: defaultHealthzTimeout,
	}
}

// SetDigestResolverForTest attaches a DigestResolver to a test
// SubstrateRuntime so tests in pkg/runtime and pkg/runtimebroker can exercise
// tag-to-digest resolution against fake/httptest registries without real
// network calls.
func (r *SubstrateRuntime) SetDigestResolverForTest(resolver *substrate.DigestResolver) {
	r.digestResolver = resolver
}

func (r *SubstrateRuntime) Name() string { return "substrate" }

// APIEndpoint returns the normalized ateapi Control endpoint this runtime
// targets, used by the broker to distinguish multiple Substrate clusters in
// auxiliaryRuntimeIdentity, launch recovery, and template GC scheduling.
func (r *SubstrateRuntime) APIEndpoint() string {
	if r == nil {
		return ""
	}
	return normalizeSubstrateAPIEndpoint(r.cfg.APIEndpoint)
}

// MatchesAPIEndpoint reports whether endpoint normalizes to the same ateapi
// Control endpoint this runtime targets.
func (r *SubstrateRuntime) MatchesAPIEndpoint(endpoint string) bool {
	return r.APIEndpoint() == normalizeSubstrateAPIEndpoint(endpoint)
}

// PerProfileInstances implements PerProfileInstancesRuntime. Every substrate
// profile shares the runtime type "substrate", but each instance is bound to
// its own profile's V1SubstrateConfig (for example its own egress_allow), so
// a request naming a different substrate profile needs its own manager
// rather than the default runtime's.
func (r *SubstrateRuntime) PerProfileInstances() bool { return true }

var _ PerProfileInstancesRuntime = (*SubstrateRuntime)(nil)

// EgressPlaceholderEnv implements EgressPlaceholderEnvRuntime. Returns the
// non-secret placeholder env map configured across r.cfg.EgressRules so
// pkg/agent and pkg/runtimebroker can replace raw secrets prior to harness
// staging (ApplyAuthSettings) and satisfy auth preflight (CheckStagedAuth /
// env-gather) when secrets live solely in Substrate credential providers.
func (r *SubstrateRuntime) EgressPlaceholderEnv() map[string]string {
	return substrate.EgressPlaceholderEnv(r.cfg)
}

var _ EgressPlaceholderEnvRuntime = (*SubstrateRuntime)(nil)

// SupportsAttach implements AttachCapableRuntime. Substrate supports
// interactive PTY attach through the broker's DialPTY path (WebSocket to
// /scion/v1/pty on sciontool substrate-serve via atenet-router) and, when
// websocket_egress is enabled with hub.conduit, through Conduit PTY streams.
func (r *SubstrateRuntime) SupportsAttach() bool { return true }

var _ AttachCapableRuntime = (*SubstrateRuntime)(nil)

// SupportsEmptyPerAgentWorkspace reports false: Run never mounts
// RunConfig.Workspace (the actor's filesystem comes from its template), so
// it cannot give an agent the private agents/<slug>/workspace directory an
// empty-per-agent project (design #2703) requires. Opting out makes a
// broker whose default runtime is substrate stop advertising the mode, so
// the hub fails such creates closed with 412 instead of silently running
// the agent without its workspace.
func (r *SubstrateRuntime) SupportsEmptyPerAgentWorkspace() bool { return false }

var _ EmptyPerAgentCapableRuntime = (*SubstrateRuntime)(nil)

// HomeReadableByBroker implements BrokerReadableHomeRuntime: Substrate actors
// receive a one-way copy of the agent home at bootstrap and never mount the
// broker host's agent home directory. Returning false explicitly also ensures
// runtimebroker's log handler skips any stale broker-local agent.log and reads
// live logs from the actor's control server instead.
func (r *SubstrateRuntime) HomeReadableByBroker() bool { return false }

var _ BrokerReadableHomeRuntime = (*SubstrateRuntime)(nil)

// ExecUser returns "scion" — the tmux session runs under the scion user
// after sciontool init sets up the environment, same as every other
// runtime.
func (r *SubstrateRuntime) ExecUser() string { return "scion" }

// Run implements the 9 steps of substrate-runtime.md §4. On synchronous
// creates, any failure after CreateActor triggers best-effort UID-preconditioned
// cleanup (egress policy before actor); on async launches (OnResourceCreated
// set), Run leaves post-create cleanup to the broker's CleanupLaunch
// (DeleteResource) except for a 409 bootstrap hijack, which is deleted
// immediately as a precaution.
// errEmptyPerAgentSubstrate is returned by SubstrateRuntime.Run for an
// empty-per-agent agent (design #2703).
var errEmptyPerAgentSubstrate = errors.New("substrate: \"Empty directory per agent\" (empty-per-agent) workspaces are not supported on the substrate runtime, " +
	"which does not mount the agent's workspace directory; use a Docker, Podman, Apple or Kubernetes broker for this project")

func (r *SubstrateRuntime) Run(ctx context.Context, cfg RunConfig) (string, error) {
	if err := checkImageVolumeLaunch(cfg.Volumes, r.Name()); err != nil {
		return "", err
	}
	// Project SSH git keys cannot be delivered strictly in-memory on substrate
	// (bootstrap files are written to persistent actor storage). Fail fast with
	// a typed failure before any control-plane call or file write.
	if hasGitSSH(cfg.GitSSH) {
		return "", newGitSSHUnsupportedByRuntimeFailure("substrate")
	}
	// Checked before anything touches the control plane: substrate never
	// mounts RunConfig.Workspace, so it cannot give the agent its private
	// directory. SupportsEmptyPerAgentWorkspace=false keeps the hub from
	// dispatching here once the broker's heartbeat reports it; this covers
	// the window before that, as Cloud Run's rejectEmptyPerAgentOnCloudRun does.
	if isEmptyPerAgentRun(cfg) {
		return "", errEmptyPerAgentSubstrate
	}
	// Fail fast on a misconfigured substrate block (endpoints, egress_allow,
	// trust bundles, egress_rules) before touching the control plane at all.
	// NewSubstrateRuntime already validates this at construction time; this is
	// a defensive re-check in case a SubstrateRuntime was ever built by another
	// path (e.g. tests) that skipped it.
	if err := substrate.Validate(&r.cfg); err != nil {
		return "", err
	}
	if cfg.ProjectID == "" {
		// An empty ProjectID would hash to the same atespace for every
		// such agent (substrateAtespaceName has no other input), colliding
		// every caller that ever reaches Run without a real project
		// identity onto one shared atespace. Reject outright rather than
		// let that collision happen silently.
		return "", fmt.Errorf("substrate: RunConfig.ProjectID must not be empty")
	}

	atespace := substrateAtespaceName(cfg.ProjectID)
	hooks := cfg.launchHooks()

	// Resume: an actor that already exists (suspended, or still running)
	// is resumed in place, keeping its memory snapshot and /workspace,
	// instead of being re-created. pkg/agent's Start leaves a suspended
	// entry in place for exactly this branch.
	if cfg.Resume {
		resumedID, resumed, err := r.tryRunResume(ctx, cfg, atespace, hooks)
		if err != nil {
			return "", err
		}
		if resumed {
			return resumedID, nil
		}
		// No existing actor to resume; fall through to fresh start below.
	}

	// Pre-flight validation before reserving or touching the control plane
	// (atespace, template, or actor): validate resource limits, ensure/resolve
	// the digest-pinned image reference, and assemble start_cmd + bootstrap
	// files so deterministic client/config rejections fail fast with typed 4xx
	// errors and zero control-plane side effects.
	if _, err := substrateTemplateLimits(cfg.Resources); err != nil {
		return "", err
	}
	resolvedImage, err := r.resolveImageDigest(ctx, cfg.Image)
	if err != nil {
		return "", err
	}
	cfg.Image = resolvedImage

	startCmd, err := buildSubstrateStartCmd(cfg)
	if err != nil {
		return "", r.redact(cfg, err)
	}
	files, err := buildBootstrapFilesForSubstrate(cfg, r.cfg)
	if err != nil {
		return "", r.redact(cfg, err)
	}

	// Reserve this agent identity against concurrent fresh starts and refuse
	// to create a second actor if this broker still holds a live recorded
	// actor for the same agent in this project (for example when
	// AgentManager.Start's pre-clean List failed). Kept reserved until after
	// recordAgentState (or cleanup on failure) returns.
	releaseCreate, err := r.reserveFreshCreate(ctx, cfg, atespace)
	if err != nil {
		return "", err
	}
	defer releaseCreate()

	// Step 2: atespace.
	if err := r.ensureAtespace(ctx, atespace); err != nil {
		return "", r.redact(cfg, err)
	}

	// Step 3: resolve bootstrap auth material (OIDC JWKS when using actor_jwt)
	// and the ActorTemplate (plus optional source_tag).
	// When source_tag is configured (cfg.SourceTag overrides r.cfg.SourceTag),
	// verify the tag is completed and accessible (including cross-atespace
	// TAG_SCOPE_PUBLISHED tags) and resolve the tag's matching ActorTemplate
	// after verifying it matches Scion's security invariants. Otherwise create
	// or reuse the content-addressed template in the project's atespace and
	// wait for its blank golden snapshot. Pin the template in-flight until
	// CreateActor returns so a concurrent ActorTemplate GC sweep cannot delete
	// it between template resolution and CreateActor.
	bootstrapAuth, err := r.resolveBootstrapTemplateAuth(ctx)
	if err != nil {
		return "", r.redact(cfg, err)
	}
	sourceTagRaw := cfg.SourceTag
	if sourceTagRaw == "" {
		sourceTagRaw = r.cfg.SourceTag
	}
	var (
		actorTemplateRef *ateapipb.ObjectRef
		sourceTagRef     *ateapipb.ObjectRef
		releaseTemplate  = func(time.Time) {}
	)
	defer func() { releaseTemplate(r.nowNow()) }()
	if sourceTagRaw != "" {
		if api.IsBrokerModeFromContext(ctx) && !api.HubAgentDefaultsFromContext(ctx).ExperimentEnabled(experiments.SubstrateSnapshots) {
			return "", fmt.Errorf("substrate: source_tag is not enabled on the hub (experiment %s is off)", experiments.SubstrateSnapshots)
		}
		actorTemplateRef, sourceTagRef, err = r.resolveSourceTagForRun(ctx, cfg, atespace, sourceTagRaw, bootstrapAuth)
		if err != nil {
			return "", r.redact(cfg, err)
		}
		releaseTemplate = acquireSubstrateTemplateUse(r.APIEndpoint(), actorTemplateRef.GetAtespace(), actorTemplateRef.GetName(), r.nowNow())
	} else {
		templateName := substrateTemplateName(cfg.Image, r.cfg, cfg.Resources, bootstrapAuth)
		tmpl, err := buildActorTemplate(atespace, templateName, cfg.Image, r.cfg, cfg.Resources, bootstrapAuth)
		if err != nil {
			return "", err
		}
		releaseTemplate = acquireSubstrateTemplateUse(r.APIEndpoint(), atespace, templateName, r.nowNow())
		if err := ensureActorTemplate(ctx, r.client, atespace, templateName, tmpl, templateReadyTimeout(r.cfg), r.nowNow, r.sleepWithCtx, hooks); err != nil {
			var cpErr *templateCheckpointError
			if errors.As(err, &cpErr) {
				return "", cpErr.err
			}
			return "", r.redact(cfg, err)
		}
		actorTemplateRef = &ateapipb.ObjectRef{Atespace: atespace, Name: templateName}
	}

	// Step 4: checkpoint immediately before CreateActor, mint a unique
	// UUID-based actor name, create the actor, and report its server-assigned
	// UID to launchHooks.
	// Never reuse the agent slug or a prior actor name across deletions:
	// atenet-egress caches EgressPolicy keyed by (atespace, actor_name) for
	// --egress-policy-cache-ttl (default 10s), so reusing a deleted name can
	// inherit the deleted actor's cached policy
	// (agent-substrate/substrate#3267, #4022).
	if err := hooks.checkpoint(ctx, CheckpointStepActorCreate); err != nil {
		return "", err
	}
	actorName := r.mintActorName()
	id := atespace + "/" + actorName
	actor, err := r.client.CreateActor(ctx, &ateapipb.CreateActorRequest{
		Actor: &ateapipb.Actor{
			Metadata:      &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName},
			ActorTemplate: actorTemplateRef,
			SourceTag:     sourceTagRef,
		},
	})
	releaseTemplate(r.nowNow())
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			// Matches agent.isContainerNameInUseError's pattern-match on
			// the error text (pkg/agent/run.go), so the existing broker
			// handling for agent.ErrContainerNameInUse applies without
			// pkg/runtime depending on pkg/agent (which would cycle back).
			return "", fmt.Errorf("substrate: container name %q already in use in atespace %q", actorName, atespace)
		}
		return "", r.redact(cfg, fmt.Errorf("substrate: create actor %s: %w", id, err))
	}
	actorUID := actor.GetMetadata().GetUid()
	if actorUID != "" {
		hooks.created(api.ResourceHandle{
			Kind:      api.ResourceKindSubstrateActor,
			Namespace: atespace,
			Name:      actorName,
			UID:       actorUID,
		})
	}

	// Every step below cleans up the actor + policy (and any persisted state
	// Secret) on failure on the synchronous path. On an async launch
	// (hooks.active() && actorUID != ""), the broker's CleanupLaunch
	// (DeleteResource) owns deleting the reported handle after the Hub confirms
	// the launch outcome (RunConfig.OnResourceCreated).
	cleanup := func() {
		if hooks.active() && actorUID != "" {
			return
		}
		r.cleanupFailedActor(atespace, actorName, actorUID)
	}

	// Step 5: egress policy. (r.cfg was already validated at the top of
	// Run; r.cfg is immutable for the lifetime of this call, so revalidating
	// it here would only ever re-check the same result.)
	env := buildBootstrapEnvForSubstrate(cfg, r.cfg)
	policy, err := r.egressPolicy(cfg, env, atespace, actorName)
	if err != nil {
		cleanup()
		return "", r.redact(cfg, err)
	}
	createdEP, err := r.client.CreateActorEgressPolicy(ctx, policy)
	if err != nil {
		cleanup()
		return "", r.redact(cfg, fmt.Errorf("substrate: create egress policy for %s: %w", id, err))
	}
	r.recordActorEgressUID(actorUID, createdEP.GetMetadata().GetUid())

	// Step 6: resume, then wait RUNNING.
	hooks.progress(api.LaunchStepContainerStart)
	resumed, err := r.client.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		cleanup()
		return "", r.redact(cfg, fmt.Errorf("substrate: resume actor %s: %w", id, err))
	}
	if resumed.GetActor().GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		if err := r.waitRunning(ctx, atespace, actorName); err != nil {
			cleanup()
			return "", r.redact(cfg, err)
		}
	}

	// Step 7: wait for the control server to be awaiting bootstrap.
	hooks.progress(api.LaunchStepStartupGate)
	// When forked from a source_tag, fail fast if the restored memory snapshot
	// woke up already running or init-failed (i.e. tagged without running
	// prepare-snapshot first) instead of waiting out the full healthz timeout.
	if sourceTagRef != nil {
		hz, err := r.waitForAnyHealthz(ctx, atespace, actorName)
		if err != nil {
			cleanup()
			return "", r.redact(cfg, err)
		}
		if hz != healthzAwaitingBootstrap {
			cleanup()
			return "", r.redact(cfg, fmt.Errorf("substrate: actor %s forked from source_tag %s/%s woke in control-server state %q instead of %q; ensure the tag was created with snapshot-tag (prepare-snapshot) before suspending",
				id, sourceTagRef.GetAtespace(), sourceTagRef.GetName(), hz, healthzAwaitingBootstrap))
		}
	} else {
		if err := waitForHealthz(ctx, r.router, atespace, actorName, healthzAwaitingBootstrap, r.healthzTimeout, r.sleepWithCtx); err != nil {
			cleanup()
			return "", r.redact(cfg, err)
		}
	}

	// Step 8: bootstrap (startCmd and files were assembled pre-flight above).
	controlToken, err := generateControlToken()
	if err != nil {
		cleanup()
		return "", err
	}
	nonce, err := r.bootstrapNonce(ctx, atespace, actorName)
	if err != nil {
		cleanup()
		return "", redactBootstrapError(cfg, "", controlToken, err)
	}
	var kidMissingFromTemplate bool
	var missingKID string
	var jwksRefreshErr error
	if bootstrapAuth.Mode == config.SubstrateBootstrapAuthActorJWT && r.jwksProvider != nil {
		if kid := substrate.ExtractJWTHeaderKeyID(nonce); kid != "" && !substrate.JWKSContainsKeyID([]byte(bootstrapAuth.JWKSJSON), kid) {
			kidMissingFromTemplate = true
			missingKID = kid
			runtimeLog().Warn("substrate: minted actor JWT kid is not in the template JWKS; refreshing cached JWKS for subsequent launches",
				"atespace", atespace, "actor", actorName, "kid", kid)
			if _, _, rerr := r.jwksProvider.Refresh(ctx); rerr != nil {
				jwksRefreshErr = rerr
				runtimeLog().Warn("substrate: failed to refresh actor JWT JWKS after key-rotation signal",
					"atespace", atespace, "actor", actorName, "error", rerr)
			}
		}
	}
	// Persist the actor record, control token, and exec redaction secrets
	// BEFORE posting the one-shot bootstrap request so a broker crash
	// immediately after /scion/v1/bootstrap returns 200 can never orphan the
	// control token. If Save or postBootstrap fails, cleanup removes both the
	// actor and the Secret.
	nextState := r.buildActorState(id, actorUID, controlToken, cfg, false)
	if r.stateStore != nil {
		if _, err := r.savePersistedState(ctx, nextState); err != nil {
			cleanup()
			return "", redactBootstrapError(cfg, nonce, controlToken, err)
		}
	}
	if err := postBootstrap(ctx, r.router, atespace, actorName, nonce, bootstrapRequest{
		Env:                  env,
		Files:                files,
		StartCmd:             startCmd,
		ControlToken:         controlToken,
		EnablePortForwarding: r.cfg.WebSocketEgress,
	}, redactBootstrapSecrets(cfg, nonce, controlToken)); err != nil {
		if errors.Is(err, errBootstrapHijacked) {
			// Treat as a compromise indicator, not a retry: delete the
			// actor and its egress policy immediately (even on an async launch,
			// guarded by actorUID so another launch's actor is never touched;
			// CleanupLaunch tolerates NotFound) so nothing keeps running under
			// config it never should have received, and fail loudly. See
			// errBootstrapHijacked's doc comment for the threat model.
			runtimeLog().Error("substrate: bootstrap hijack detected, deleting actor as a precaution",
				"atespace", atespace, "actor", actorName)
			r.cleanupFailedActor(atespace, actorName, actorUID)
			return "", fmt.Errorf("substrate: actor %s was bootstrapped by another caller before this broker's request reached it; deleted as a precaution", id)
		}
		if errors.Is(err, errBootstrapUnauthorized) && kidMissingFromTemplate {
			cleanup()
			if jwksRefreshErr != nil {
				return "", redactBootstrapError(cfg, nonce, controlToken, fmt.Errorf(
					"substrate: bootstrap for %s rejected (401) because minted actor JWT key ID %q is absent from the actor template's JWKS (signing keys rotated), and refreshing the broker's cached JWKS failed (%v): %w",
					id, missingKID, jwksRefreshErr, err))
			}
			return "", redactBootstrapError(cfg, nonce, controlToken, fmt.Errorf(
				"substrate: bootstrap for %s rejected (401) because minted actor JWT key ID %q is absent from the actor template's JWKS (signing keys rotated); the broker refreshed its cached JWKS — retry the launch to build an updated template: %w",
				id, missingKID, err))
		}
		var pathErr *bootstrapPathRejectedError
		if errors.As(err, &pathErr) {
			// A bootstrap file's Path failed serve-side validation
			// (symlink traversal, or an invalid path) — log the stable code
			// and the path explicitly here, rather than relying on a caller
			// to notice them inside the generic returned-error text below.
			// Both are configuration, never file content, so they're safe
			// in a log line (see deploy/substrate/README.md's "No symlink
			// traversal in a target's path" note). This is a structured
			// slog call (key/value attrs, not a format string), so a
			// newline or control byte in pathErr.path is already quoted by
			// slog's own attribute encoding — no separate %q is needed here
			// the way it is for bootstrapPathRejectedError.Error()'s plain
			// fmt.Sprintf (substrate_bootstrap.go), which has no such
			// built-in quoting.
			runtimeLog().Error("substrate: bootstrap rejected a file path",
				"atespace", atespace, "actor", actorName, "code", pathErr.code, "path", pathErr.path)
		}
		cleanup()
		return "", redactBootstrapError(cfg, nonce, controlToken, err)
	}

	r.stateCache.recordLocalState(nextState, r.storeKey())

	// Step 9.
	return id, nil
}

// egressPolicy builds the actor's CreateActorEgressPolicyRequest from cfg,
// env, and r.cfg.
func (r *SubstrateRuntime) egressPolicy(cfg RunConfig, env map[string]string, atespace, actorName string) (*ateapipb.CreateActorEgressPolicyRequest, error) {
	id := atespace + "/" + actorName
	hostnames, err := substrateEgressHostnames(cfg, env, r.cfg)
	if err != nil {
		return nil, fmt.Errorf("substrate: resolve egress hosts for %s: %w", id, err)
	}
	policy, err := buildEgressPolicy(atespace, actorName, hostnames, cfg.TrustedHubEndpoint, r.cfg)
	if err != nil {
		return nil, fmt.Errorf("substrate: build egress policy for %s: %w", id, err)
	}
	return policy, nil
}

func (r *SubstrateRuntime) storeKey() string {
	if r.stateStore == nil {
		return ""
	}
	return r.stateStore.Key()
}

func (r *SubstrateRuntime) syncAllStateFromStore(ctx context.Context) (int, error) {
	if r.stateStore == nil {
		return 0, nil
	}
	startGen := r.stateCache.beginStoreRead()
	defer r.stateCache.endStoreRead()
	states, err := r.stateStore.LoadAll(ctx)
	if err != nil {
		return 0, err
	}
	r.stateCache.applyLoadedStates(r.stateStore.Key(), "", startGen, states)
	return len(states), nil
}

func (r *SubstrateRuntime) syncAtespaceStateFromStore(ctx context.Context, atespace string) error {
	if r.stateStore == nil {
		return nil
	}
	startGen := r.stateCache.beginStoreRead()
	defer r.stateCache.endStoreRead()
	states, err := r.stateStore.LoadByAtespace(ctx, atespace)
	if err != nil {
		return err
	}
	r.stateCache.applyLoadedStates(r.stateStore.Key(), atespace, startGen, states)
	return nil
}

func (r *SubstrateRuntime) refreshStateByID(ctx context.Context, id string) error {
	if r.stateStore == nil {
		return nil
	}
	startGen := r.stateCache.beginStoreRead()
	defer r.stateCache.endStoreRead()
	st, err := r.stateStore.LoadByID(ctx, id)
	if err != nil {
		return err
	}
	r.stateCache.applyLoadedStateByID(r.stateStore.Key(), id, startGen, st)
	return nil
}

func (r *SubstrateRuntime) savePersistedState(ctx context.Context, st *substrateActorState) (*substrateStateVersion, error) {
	if r.stateStore == nil {
		return nil, nil
	}
	return r.stateStore.Save(ctx, st)
}

func (r *SubstrateRuntime) rollbackPersistedState(ctx context.Context, id string, expectedVersion *substrateStateVersion, expectedActorUID, expectedControlToken string, restoreState *substrateActorState) (bool, error) {
	if r.stateStore == nil {
		return false, nil
	}
	return r.stateStore.Rollback(ctx, id, expectedVersion, expectedActorUID, expectedControlToken, restoreState)
}

func (r *SubstrateRuntime) deletePersistedState(ctx context.Context, id string, opts substrateDeleteOptions) (bool, string, error) {
	if r.stateStore == nil {
		return false, "", nil
	}
	return r.stateStore.Delete(ctx, id, opts)
}

func (r *SubstrateRuntime) actorUIDIsLive(atespace, actorName string) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, uid string) (bool, error) {
		actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return false, nil
			}
			return false, err
		}
		return actor.GetMetadata().GetUid() == uid, nil
	}
}

// buildActorState constructs the atomic per-actor state bundle for id. When
// controlToken is empty, the previously recorded control token for id is
// preserved (for memory-restored resumes). When mergePriorSecrets is true,
// prior exec redaction candidates are retained alongside cfg's candidates and
// non-empty previously recorded metadata fields are preserved if omitted on
// resume.
func (r *SubstrateRuntime) buildActorState(id, actorUID, controlToken string, cfg RunConfig, mergePriorSecrets bool) *substrateActorState {
	// The project path isn't a RunConfig field of its own (unlike Project/
	// ProjectID) — pkg/agent/run.go carries it as an annotation
	// ("scion.project_path", set unconditionally by Start from the
	// resolved project directory, hub-dispatched or not), the same
	// convention DockerRuntime.List (docker.go) and K8sRuntime.List
	// (k8s_runtime.go) read it by, annotations first and falling back to
	// labels for a caller that only set the label.
	projectPath := projectkeys.ProjectPathFromLabels(cfg.Annotations)
	if projectPath == "" {
		projectPath = projectkeys.ProjectPathFromLabels(cfg.Labels)
	}
	atespace, actorName, _ := splitSubstrateID(id)

	recordLabels := maps.Clone(substrateRecordLabels(cfg))
	nextSecrets := substrateSecretCandidates(cfg)
	var prevToken string
	var prevSecrets map[string]string
	var prevRec *substrateAgentRecord
	r.stateCache.withLock(func(v *substrateStateView) {
		prevToken = v.controlTokens[id]
		prevSecrets = v.execSecrets[id]
		if actorUID != "" {
			prevRec = v.agentRecords[actorUID]
		}
	})

	effectiveToken := controlToken
	if effectiveToken == "" {
		effectiveToken = prevToken
	}

	effectiveSecrets := nextSecrets
	if mergePriorSecrets {
		effectiveSecrets = mergeSubstrateExecSecrets(prevSecrets, nextSecrets)
	}

	var rec *substrateAgentRecord
	if actorUID != "" {
		containerName := cfg.Name
		harnessCfg := labelValue(recordLabels, "scion.harness_config")
		template := cfg.Template
		project := cfg.Project
		projectID := cfg.ProjectID
		image := cfg.Image
		if !substrate.IsValidDigestPinnedImage(image) && prevRec != nil && substrate.IsValidDigestPinnedImage(prevRec.Image) {
			image = prevRec.Image
		}
		if mergePriorSecrets && prevRec != nil {
			if containerName == "" {
				containerName = prevRec.ContainerName
			}
			if harnessCfg == "" {
				harnessCfg = prevRec.HarnessConfig
			}
			if template == "" {
				template = prevRec.Template
			}
			if project == "" {
				project = prevRec.Project
			}
			if projectID == "" {
				projectID = prevRec.ProjectID
			}
			if projectPath == "" {
				projectPath = prevRec.ProjectPath
			}
			if image == "" {
				image = prevRec.Image
			}
		}
		rec = &substrateAgentRecord{
			Atespace:      atespace,
			ActorName:     actorName,
			ContainerName: containerName,
			Labels:        recordLabels,
			// scion.harness_config is the same label key
			// CloudRunSandboxRuntime.Run populates HarnessConfig from — see
			// labelValue and its use in cloudrun_sandbox_runtime.go.
			HarnessConfig: harnessCfg,
			Template:      template,
			Project:       project,
			ProjectID:     projectID,
			ProjectPath:   projectPath,
			Image:         image,
		}
	}

	return &substrateActorState{
		ActorID:      id,
		ActorUID:     actorUID,
		Record:       rec,
		ControlToken: effectiveToken,
		ExecSecrets:  effectiveSecrets,
	}
}

// errSubstrateActorUIDChanged signals that atespace/actorName was replaced by
// a different actor UID before cleanup mutated its egress policy or deleted it.
var errSubstrateActorUIDChanged = errors.New("substrate: actor UID changed before cleanup")

// errSubstrateActorNotFound signals that atespace/actorName disappeared
// (NotFound) before cleanup finished removing its egress policy.
var errSubstrateActorNotFound = errors.New("substrate: actor disappeared before cleanup")

// maxActorDeleteLeaseRetries caps DeleteActor retries on transient same-UID
// codes.Aborted / codes.FailedPrecondition lease contention (Substrate v1's
// ResumeActor holds a 30s PostgreSQL actor lease; 15 * 2s covers the full
// lease TTL while keeping tests with no-op sleepCtx bounded).
const maxActorDeleteLeaseRetries = 15

// deleteActorEgressPolicyForUID deletes the actor's "default" EgressPolicy
// only while atespace/actorName still belongs to actorUID. When actorUID is
// non-empty and the policy UID is not cached locally (e.g. after a broker
// restart during boot launch recovery, or after an ambiguous
// CreateActorEgressPolicy error), it looks up the policy via
// GetActorEgressPolicy (returning nil on NotFound) and re-verifies GetActor
// still returns actorUID before deleting with that policy's UID precondition,
// so a replacement actor's policy is never removed. If a cached policy UID is
// stale on the same verified actorUID (codes.Aborted / FailedPrecondition),
// the cache entry is cleared and the cold-cache lookup+delete runs once in the
// same call.
func (r *SubstrateRuntime) deleteActorEgressPolicyForUID(ctx context.Context, atespace, actorName, actorUID string) error {
	actorRef := &ateapipb.ObjectRef{Atespace: atespace, Name: actorName}
	for attempt := 0; attempt < 2; attempt++ {
		epUID := r.recordedEgressPolicyUID(actorUID)
		fromCache := actorUID != "" && epUID != ""
		if actorUID != "" && epUID == "" {
			ep, err := r.client.GetActorEgressPolicy(ctx, &ateapipb.GetActorEgressPolicyRequest{
				Actor: actorRef,
				Name:  substrateEgressPolicyName,
			})
			if err != nil {
				if status.Code(err) == codes.NotFound {
					return nil
				}
				return err
			}
			epUID = ep.GetMetadata().GetUid()
			// Re-verify actor ownership after reading the policy so a policy
			// belonging to a concurrently created replacement actor is never
			// deleted using its freshly read UID.
			actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{Actor: actorRef})
			if gerr != nil {
				if status.Code(gerr) == codes.NotFound {
					return errSubstrateActorNotFound
				}
				return gerr
			}
			if actor.GetMetadata().GetUid() != actorUID {
				return errSubstrateActorUIDChanged
			}
		}

		_, err := r.client.DeleteActorEgressPolicy(ctx, &ateapipb.DeleteActorEgressPolicyRequest{
			Actor:   actorRef,
			Name:    substrateEgressPolicyName,
			Options: deleteOptionsForUID(epUID),
		})
		if err == nil || status.Code(err) == codes.NotFound {
			return nil
		}
		if code := status.Code(err); code == codes.Aborted || code == codes.FailedPrecondition {
			// Substrate v1 returns codes.Aborted on EgressPolicy UID conflict
			// and codes.FailedPrecondition when the parent Actor is missing.
			// Re-verify GetActor when actorUID is known so a gone or replaced
			// actor maps to the matching sentinel; if the same actor still
			// exists and the UID came from our local cache, clear the stale
			// entry and retry once via GetActorEgressPolicy.
			if actorUID == "" {
				return nil
			}
			actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{Actor: actorRef})
			if gerr != nil {
				if status.Code(gerr) == codes.NotFound {
					return errSubstrateActorNotFound
				}
				return gerr
			}
			if actor.GetMetadata().GetUid() != actorUID {
				return errSubstrateActorUIDChanged
			}
			if fromCache {
				r.clearActorEgressUID(actorUID)
				continue
			}
			return err
		}
		return err
	}
	return fmt.Errorf("substrate: delete egress policy for %s/%s exhausted retries", atespace, actorName)
}

// deleteActorWithLeaseRetry deletes atespace/actorName guarded by actorUID,
// retrying transient same-UID codes.Aborted / codes.FailedPrecondition lease
// contention until the delete succeeds, the actor is confirmed gone or
// replaced, ctx ends, or maxActorDeleteLeaseRetries elapses. Local state and
// router tunnels are cleaned up only for actorUID (never touching a
// replacement actor's token or tunnels).
func (r *SubstrateRuntime) deleteActorWithLeaseRetry(ctx context.Context, atespace, actorName, actorUID string) error {
	id := atespace + "/" + actorName
	actorRef := &ateapipb.ObjectRef{Atespace: atespace, Name: actorName}

	for attempt := 0; ; attempt++ {
		_, err := r.client.DeleteActor(ctx, &ateapipb.DeleteActorRequest{
			Actor:   actorRef,
			Options: deleteOptionsForUID(actorUID),
		})
		if err == nil || status.Code(err) == codes.NotFound {
			r.forgetActorStateIfUID(id, actorUID)
			r.dropRouterActor(atespace, actorName)
			return nil
		}
		if code := status.Code(err); code == codes.Aborted || code == codes.FailedPrecondition {
			if actorUID == "" {
				if code == codes.Aborted && attempt < maxActorDeleteLeaseRetries {
					if serr := r.sleepWithCtx(ctx, actorRunningPollInterval); serr == nil {
						continue
					}
				}
				return err
			}
			// Substrate v1 returns codes.Aborted both on UID mismatch and on
			// transient actor-lease contention (e.g. an aborted launch's own
			// ResumeActor still releasing its lease). Re-check GetActor so we
			// only treat cleanup as complete when the actor is actually gone
			// or now belongs to a different UID — never silently leak a live
			// actor on transient lease contention.
			cur, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{Actor: actorRef})
			if gerr != nil {
				if status.Code(gerr) == codes.NotFound {
					r.forgetActorStateIfUID(id, actorUID)
					r.dropRouterActor(atespace, actorName)
					return nil
				}
				return fmt.Errorf("delete actor %s: %w (re-verify get failed: %v)", id, err, gerr)
			}
			if gotUID := cur.GetMetadata().GetUid(); gotUID != actorUID {
				runtimeLog().Info("Launch cleanup skipped a substrate actor whose UID changed before delete",
					"atespace", atespace, "actor", actorName, "uid", actorUID, "current_uid", gotUID)
				r.forgetActorStateIfUID(id, actorUID)
				return nil
			}
			if attempt < maxActorDeleteLeaseRetries {
				if serr := r.sleepWithCtx(ctx, actorRunningPollInterval); serr == nil {
					continue
				}
			}
			return err
		}
		return err
	}
}

// cleanupFailedActor deletes an actor created by this Run and its egress
// policy (and any persisted state Secret) using a bounded fresh context (ctx
// may already be cancelled/expired). Guarded by actorUID so a concurrently
// replaced actor, its egress policy, its router tunnels, and its control token
// are never touched. Acquires the per-actor lock; callers that already hold
// lockSubstrateActor (e.g. rebootstrapResumedActor inside runResume) call
// cleanupFailedActorLocked.
func (r *SubstrateRuntime) cleanupFailedActor(atespace, actorName, actorUID string) {
	if r == nil || r.client == nil {
		return
	}
	id := atespace + "/" + actorName
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	unlock, lerr := lockSubstrateActor(cleanupCtx, id)
	if lerr != nil {
		runtimeLog().Warn("substrate: best-effort cleanup of failed actor could not acquire actor lock",
			"atespace", atespace, "actor", actorName, "uid", actorUID, "error", lerr)
		r.forgetActorStateIfUID(id, actorUID)
		return
	}
	defer unlock()
	r.cleanupFailedActorWithContext(cleanupCtx, atespace, actorName, actorUID)
}

// cleanupFailedActorLocked runs cleanupFailedActor for callers that already
// hold lockSubstrateActor for atespace/actorName.
func (r *SubstrateRuntime) cleanupFailedActorLocked(atespace, actorName, actorUID string) {
	if r == nil || r.client == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.cleanupFailedActorWithContext(cleanupCtx, atespace, actorName, actorUID)
}

func (r *SubstrateRuntime) cleanupFailedActorWithContext(cleanupCtx context.Context, atespace, actorName, actorUID string) {
	id := atespace + "/" + actorName
	if actorUID != "" {
		actor, gerr := r.client.GetActor(cleanupCtx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if gerr == nil && actor.GetMetadata().GetUid() != actorUID {
			r.forgetActorStateIfUID(id, actorUID)
			return
		}
		if status.Code(gerr) == codes.NotFound {
			r.forgetActorStateIfUID(id, actorUID)
			r.dropRouterActor(atespace, actorName)
			return
		}
	}

	if err := r.deleteActorEgressPolicyForUID(cleanupCtx, atespace, actorName, actorUID); err != nil {
		switch {
		case errors.Is(err, errSubstrateActorNotFound):
			r.forgetActorStateIfUID(id, actorUID)
			r.dropRouterActor(atespace, actorName)
			return
		case errors.Is(err, errSubstrateActorUIDChanged):
			r.forgetActorStateIfUID(id, actorUID)
			return
		default:
			runtimeLog().Warn("substrate: best-effort egress policy cleanup for failed actor did not complete",
				"atespace", atespace, "actor", actorName, "uid", actorUID, "error", err)
		}
	}

	if err := r.deleteActorWithLeaseRetry(cleanupCtx, atespace, actorName, actorUID); err != nil {
		runtimeLog().Warn("substrate: best-effort delete of failed actor did not complete",
			"atespace", atespace, "actor", actorName, "uid", actorUID, "error", err)
		r.forgetActorStateIfUID(id, actorUID)
	}
}

func (r *SubstrateRuntime) clearActorEgressUID(actorUID string) {
	if actorUID == "" {
		return
	}
	r.stateCache.withLock(func(v *substrateStateView) {
		delete(v.actorEgressUIDs, actorUID)
	})
}

func (r *SubstrateRuntime) recordActorEgressUID(actorUID, epUID string) {
	if actorUID == "" || epUID == "" {
		return
	}
	r.stateCache.withLock(func(v *substrateStateView) {
		v.actorEgressUIDs[actorUID] = epUID
	})
}

func (r *SubstrateRuntime) recordedEgressPolicyUID(actorUID string) string {
	if actorUID == "" {
		return ""
	}
	var uid string
	r.stateCache.withLock(func(v *substrateStateView) {
		uid = v.actorEgressUIDs[actorUID]
	})
	return uid
}

// forgetActorStateIfUID drops the UID-keyed records for uid and also drops the
// id-keyed control token, exec secrets, and persisted state when uid is empty
// or matches the recorded owner UID. A newer actor that already replaced id
// keeps its state.
func (r *SubstrateRuntime) forgetActorStateIfUID(id, uid string) {
	if r.stateStore != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), substrateStateDeleteTimeout)
		defer cancel()
		if _, _, derr := r.deletePersistedState(cleanupCtx, id, substrateDeleteOptions{ActorUID: uid}); derr != nil {
			runtimeLog().Warn("substrate: failed to delete persisted actor state secret during resource cleanup",
				"actor", id, "uid", uid, "error", derr)
		}
	}
	r.stateCache.withLock(func(v *substrateStateView) {
		if uid != "" {
			delete(v.agentRecords, uid)
			delete(v.actorEgressUIDs, uid)
			delete(v.preparedActors, uid)
		}
		if uid == "" || v.actorIDToUID[id] == uid {
			delete(v.controlTokens, id)
			delete(v.execSecrets, id)
			delete(v.actorIDToUID, id)
			delete(v.storeKeyByID, id)
			*v.gen++
			g := *v.gen
			delete(v.entryGen, id)
			if *v.inFlightReads > 0 {
				v.deletedGen[id] = g
			}
		}
	})
}

// substrateRecordLabels returns a cloned copy of the labels recorded for a
// Substrate actor. When cfg.RunDeadline is set, it also stamps
// api.LabelRunDeadline so the broker's duration backstop sweeper covers
// Substrate runs while the broker process lives (without mutating cfg.Labels).
func substrateRecordLabels(cfg RunConfig) map[string]string {
	labels := maps.Clone(cfg.Labels)
	if cfg.RunDeadline.IsZero() {
		return labels
	}
	if labels == nil {
		labels = make(map[string]string, 1)
	}
	labels[api.LabelRunDeadline] = cfg.RunDeadline.UTC().Format(time.RFC3339)
	return labels
}

// substrateActorNamePrefix namespaces Scion-created Substrate actor names and
// guarantees every minted name starts with a lowercase ASCII letter (valid
// under both RFC 1123 / k8s-short-name and RFC 1035 DNS label rules).
const substrateActorNamePrefix = "scion-"

// newSubstrateActorName mints a unique UUID-based Substrate actor name
// ("scion-<uuidv4>", 42 characters, valid k8s-short-name).
func newSubstrateActorName() string {
	return substrateActorNamePrefix + uuid.NewString()
}

func (r *SubstrateRuntime) mintActorName() string {
	if r.newActorName != nil {
		return r.newActorName()
	}
	return newSubstrateActorName()
}

type substrateRecordedActor struct {
	uid       string
	atespace  string
	actorName string
}

func substrateRunDisplayName(cfg RunConfig) string {
	if cfg.Name != "" {
		return cfg.Name
	}
	return cfg.Labels["scion.name"]
}

// isValidK8sShortName reports whether s satisfies Substrate's k8s-short-name
// (RFC 1123 DNS label) constraint: 1–63 lowercase ASCII alphanumeric bytes
// with optional interior hyphens. Used to guard legacy cfg.Name GetActor
// lookups so an oversized or mixed-case container name never triggers
// InvalidArgument from ateapi (no legacy actor with such a name could exist).
func isValidK8sShortName(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	isLowerAlnum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	if !isLowerAlnum(s[0]) || !isLowerAlnum(s[len(s)-1]) {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		if !isLowerAlnum(s[i]) && s[i] != '-' {
			return false
		}
	}
	return true
}

func substrateIdentityMatches(atespace, projectID, slug, containerName, wantAtespace string, cfg RunConfig) bool {
	if atespace != wantAtespace || projectID != cfg.ProjectID {
		return false
	}
	wantSlug := cfg.Labels["scion.name"]
	if wantSlug != "" && slug != "" {
		return slug == wantSlug
	}
	if containerName != "" && cfg.Name != "" {
		return containerName == cfg.Name
	}
	return false
}

func substrateRecordMatchesRunConfig(rec *substrateAgentRecord, atespace string, cfg RunConfig) bool {
	if rec == nil || rec.ActorName == "" {
		return false
	}
	return substrateIdentityMatches(rec.Atespace, rec.ProjectID, rec.Labels["scion.name"], rec.ContainerName, atespace, cfg)
}

func (r *SubstrateRuntime) findRecordedActorsForRun(atespace string, cfg RunConfig) []substrateRecordedActor {
	var matches []substrateRecordedActor
	r.stateCache.withLock(func(v *substrateStateView) {
		for uid, rec := range v.agentRecords {
			if substrateRecordMatchesRunConfig(rec, atespace, cfg) {
				matches = append(matches, substrateRecordedActor{
					uid:       uid,
					atespace:  rec.Atespace,
					actorName: rec.ActorName,
				})
			}
		}
	})
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].actorName != matches[j].actorName {
			return matches[i].actorName < matches[j].actorName
		}
		return matches[i].uid < matches[j].uid
	})
	return matches
}

func (r *SubstrateRuntime) evictStaleActorState(ctx context.Context, uid, atespace, actorName string) {
	id := atespace + "/" + actorName
	if uid != "" && r.stateStore != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), substrateStateDeleteTimeout)
		defer cancel()
		if _, _, derr := r.deletePersistedState(cleanupCtx, id, substrateDeleteOptions{ActorUID: uid}); derr != nil {
			runtimeLog().Warn("substrate: failed to delete stale persisted actor state secret",
				"actor", id, "uid", uid, "error", derr)
		}
	}
	stillOwned := false
	r.stateCache.withLock(func(v *substrateStateView) {
		if uid != "" {
			if rec := v.agentRecords[uid]; rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
				delete(v.agentRecords, uid)
				delete(v.actorEgressUIDs, uid)
				delete(v.preparedActors, uid)
			}
		}
		for _, rec := range v.agentRecords {
			if rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
				stillOwned = true
				break
			}
		}
		if !stillOwned {
			delete(v.controlTokens, id)
			delete(v.execSecrets, id)
			delete(v.actorIDToUID, id)
			delete(v.storeKeyByID, id)
			*v.gen++
			g := *v.gen
			delete(v.entryGen, id)
			if *v.inFlightReads > 0 {
				v.deletedGen[id] = g
			}
		} else if uid != "" && v.actorIDToUID[id] == uid {
			// Re-point actorIDToUID if another live record still owns id.
			delete(v.actorIDToUID, id)
			for otherUID, rec := range v.agentRecords {
				if rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
					v.actorIDToUID[id] = otherUID
					break
				}
			}
		}
	})
	if !stillOwned {
		r.dropRouterActor(atespace, actorName)
	}
}

// tryResumeCandidate locks actorName, fetches its current Actor state, evicts
// stale records when the actor is missing, DELETING, or has been replaced
// under a different UID, and otherwise resumes it in place under the same
// actor lock. When expectedUID is empty (legacy cfg.Name fallback), UID
// mismatch eviction is skipped.
func (r *SubstrateRuntime) tryResumeCandidate(ctx context.Context, cfg RunConfig, atespace, actorName, expectedUID string, hooks launchHooks) (id string, handled bool, gone bool, err error) {
	actorID := atespace + "/" + actorName
	unlock, lerr := lockSubstrateActor(ctx, actorID)
	if lerr != nil {
		return "", true, false, r.redact(cfg, fmt.Errorf("substrate: wait for actor %s lock: %w", actorID, lerr))
	}
	defer unlock()

	existing, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	switch {
	case gerr == nil:
		existingUID := existing.GetMetadata().GetUid()
		if existing.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING {
			if expectedUID != "" {
				r.evictStaleActorState(ctx, expectedUID, atespace, actorName)
			}
			return "", false, true, nil
		}
		if expectedUID != "" && existingUID != "" && existingUID != expectedUID {
			r.evictStaleActorState(ctx, expectedUID, atespace, actorName)
			return "", false, false, nil
		}
		resumedID, rerr := r.runResume(ctx, cfg, atespace, actorName, existing, hooks)
		return resumedID, true, false, rerr
	case status.Code(gerr) == codes.NotFound:
		if expectedUID != "" {
			r.evictStaleActorState(ctx, expectedUID, atespace, actorName)
		}
		return "", false, true, nil
	default:
		return "", true, false, r.redact(cfg, fmt.Errorf("substrate: get actor %s: %w", actorID, gerr))
	}
}

// tryRunResume resolves an existing actor for Run(Resume=true): first syncing
// persisted state for this atespace (when a state store is configured) and
// checking substrateAgentRecords (matching the UUID-named actor), falling back
// to a legacy cfg.Name GetActor lookup for pre-UUID actors (when cfg.Name is a
// valid k8s-short-name), and failing closed if no record exists while
// record-less actors remain in the project's atespace (e.g. pre-persistence
// actors after a broker restart). Returns ("", false, nil) only when no actor
// exists to resume and Run may start fresh.
func (r *SubstrateRuntime) tryRunResume(ctx context.Context, cfg RunConfig, atespace string, hooks launchHooks) (string, bool, error) {
	if r.stateStore != nil {
		if err := r.syncAtespaceStateFromStore(ctx, atespace); err != nil {
			return "", false, r.redact(cfg, fmt.Errorf("substrate: load persisted actor state for atespace %s: %w", atespace, err))
		}
	}
	candidates := r.findRecordedActorsForRun(atespace, cfg)
	legacyAlreadyGone := false

	switch len(candidates) {
	case 1:
		cand := candidates[0]
		id, handled, gone, err := r.tryResumeCandidate(ctx, cfg, atespace, cand.actorName, cand.uid, hooks)
		if handled {
			return id, err == nil, err
		}
		if gone && cand.actorName == cfg.Name {
			legacyAlreadyGone = true
		}
	default:
		if len(candidates) > 1 {
			type liveCandidate struct {
				actorName string
				uid       string
			}
			var live []liveCandidate
			seenLive := make(map[string]bool)
			for _, cand := range candidates {
				existing, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
					Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: cand.actorName},
				})
				switch {
				case err == nil:
					existingUID := existing.GetMetadata().GetUid()
					if existing.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING {
						r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
						if cand.actorName == cfg.Name {
							legacyAlreadyGone = true
						}
						continue
					}
					if cand.uid != "" && existingUID != "" && existingUID != cand.uid {
						r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
						continue
					}
					key := cand.actorName + "\x00" + existingUID
					if !seenLive[key] {
						seenLive[key] = true
						live = append(live, liveCandidate{actorName: cand.actorName, uid: cand.uid})
					}
				case status.Code(err) == codes.NotFound:
					r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
					if cand.actorName == cfg.Name {
						legacyAlreadyGone = true
					}
				default:
					return "", false, r.redact(cfg, fmt.Errorf("substrate: get actor %s/%s: %w", atespace, cand.actorName, err))
				}
			}
			if len(live) == 1 {
				id, handled, gone, err := r.tryResumeCandidate(ctx, cfg, atespace, live[0].actorName, live[0].uid, hooks)
				if handled {
					return id, err == nil, err
				}
				if gone && live[0].actorName == cfg.Name {
					legacyAlreadyGone = true
				}
			} else if len(live) > 1 {
				return "", false, fmt.Errorf("substrate: multiple live actors found for %q in atespace %s; delete the duplicate actors and start the agent again", substrateRunDisplayName(cfg), atespace)
			}
		}
	}

	// No live recorded actor matched: check legacy cfg.Name (pre-UUID actors)
	// before consulting RecordlessActors for post-restart UUID-named actors.
	if !legacyAlreadyGone && isValidK8sShortName(cfg.Name) {
		id, handled, _, err := r.tryResumeCandidate(ctx, cfg, atespace, cfg.Name, "", hooks)
		if handled {
			return id, err == nil, err
		}
	}

	_, recordless, perr := r.RecordlessActors(ctx, cfg.ProjectID)
	if perr != nil && !isGRPCNotFound(perr) {
		return "", false, r.redact(cfg, fmt.Errorf("substrate: check existing actors in atespace %s before resume: %w", atespace, perr))
	}
	if len(recordless) > 0 {
		return "", false, fmt.Errorf("substrate: cannot resume after a broker restart: %d actor(s) in atespace %s have no in-memory or persisted record or control token; delete the stale actor(s) and start the agent again", len(recordless), atespace)
	}
	return "", false, nil
}

// reserveFreshCreate reserves an in-flight create slot for (atespace, cfg) so
// two concurrent fresh Run calls for the same agent cannot race past
// rejectLiveDuplicateActor and mint two live UUID actors, then verifies no
// live recorded actor already exists for that agent.
func (r *SubstrateRuntime) reserveFreshCreate(ctx context.Context, cfg RunConfig, atespace string) (func(), error) {
	slug := cfg.Labels["scion.name"]
	var seq uint64
	reserved := false
	var conflictErr error

	if slug != "" || cfg.Name != "" {
		r.stateCache.withLock(func(v *substrateStateView) {
			for _, inflight := range v.inFlightCreates {
				if substrateIdentityMatches(inflight.atespace, inflight.projectID, inflight.slug, inflight.containerName, atespace, cfg) {
					conflictErr = fmt.Errorf("substrate: container name %q already in use in atespace %q", substrateRunDisplayName(cfg), atespace)
					return
				}
			}
			*v.inFlightCreateSeq++
			seq = *v.inFlightCreateSeq
			v.inFlightCreates[seq] = substrateInFlightCreate{
				atespace:      atespace,
				projectID:     cfg.ProjectID,
				slug:          slug,
				containerName: cfg.Name,
			}
			reserved = true
		})
		if conflictErr != nil {
			return nil, conflictErr
		}
	}

	var once sync.Once
	release := func() {
		if !reserved {
			return
		}
		once.Do(func() {
			r.stateCache.withLock(func(v *substrateStateView) {
				delete(v.inFlightCreates, seq)
			})
		})
	}

	if err := r.rejectLiveDuplicateActor(ctx, cfg, atespace); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// rejectLiveDuplicateActor prevents a fresh Run from creating a second live
// actor for the same agent in the same project while a previously recorded
// actor is still live (for example when AgentManager.Start's pre-clean List
// failed transiently, or another broker replica started the actor). Stale
// records for actors already deleted, DELETING, or replaced by a different UID
// are evicted so recreation proceeds with a fresh UUID actor name.
func (r *SubstrateRuntime) rejectLiveDuplicateActor(ctx context.Context, cfg RunConfig, atespace string) error {
	if r.stateStore != nil {
		if err := r.syncAtespaceStateFromStore(ctx, atespace); err != nil {
			return r.redact(cfg, fmt.Errorf("substrate: load persisted actor state for atespace %s: %w", atespace, err))
		}
	}
	for _, cand := range r.findRecordedActorsForRun(atespace, cfg) {
		existing, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: cand.actorName},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
				continue
			}
			return r.redact(cfg, fmt.Errorf("substrate: get actor %s/%s: %w", atespace, cand.actorName, err))
		}
		if existing.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING {
			r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
			continue
		}
		if existingUID := existing.GetMetadata().GetUid(); cand.uid != "" && existingUID != "" && existingUID != cand.uid {
			r.evictStaleActorState(ctx, cand.uid, atespace, cand.actorName)
			continue
		}
		// Matches agent.isContainerNameInUseError's pattern-match on the error
		// text (pkg/agent/run.go), so the existing broker handling for
		// agent.ErrContainerNameInUse applies without pkg/runtime depending on
		// pkg/agent (which would cycle back).
		return fmt.Errorf("substrate: container name %q already in use in atespace %q", substrateRunDisplayName(cfg), atespace)
	}
	return nil
}

// resolveBootstrapTemplateAuth resolves the cluster-wide public verification
// material (or explicit first-bootstrap-wins fallback) baked into an
// ActorTemplate (substrate-runtime.md §5.2).
func (r *SubstrateRuntime) resolveBootstrapTemplateAuth(ctx context.Context) (bootstrapTemplateAuth, error) {
	mode := substrate.EffectiveBootstrapAuth(r.cfg)
	if mode == config.SubstrateBootstrapAuthFirstWins {
		return bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins}, nil
	}
	if r.jwksProvider == nil {
		return bootstrapTemplateAuth{}, errors.New("substrate: actor_jwt bootstrap authentication requires an OIDC JWKS provider (configure actor_jwt_issuer or set bootstrap_auth: first_bootstrap_wins)")
	}
	issuer, jwksJSON, err := r.jwksProvider.JWKS(ctx)
	if err != nil {
		return bootstrapTemplateAuth{}, fmt.Errorf("substrate: resolve actor JWT verification keys: %w", err)
	}
	return bootstrapTemplateAuth{
		Mode:     config.SubstrateBootstrapAuthActorJWT,
		Issuer:   issuer,
		Audience: substrateenv.BootstrapJWTAudienceDefault,
		JWKSJSON: string(jwksJSON),
	}, nil
}

// bootstrapNonce is the single call site for the bootstrap request's bearer
// value, so the broker has one place to change how it is derived
// (substrate-runtime.md §5.2):
//   - actor_jwt (default): mints a short-lived, audience-bound actor JWT via
//     ateapi's Control.MintActorJwt RPC, verified inside the actor against
//     Substrate's OIDC JWKS and atelet-projected actor identity metadata;
//   - first_bootstrap_wins (explicit fallback): generates a random 32-byte hex
//     token, relying on router mTLS and enforcing NetworkPolicies.
func (r *SubstrateRuntime) bootstrapNonce(ctx context.Context, atespace, actorName string) (string, error) {
	if substrate.EffectiveBootstrapAuth(r.cfg) == config.SubstrateBootstrapAuthFirstWins {
		return generateControlToken()
	}
	resp, err := r.client.MintActorJwt(ctx, &ateapipb.MintActorJwtRequest{
		Actor:             &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		Audiences:         []string{substrateenv.BootstrapJWTAudienceDefault},
		ExpirationSeconds: substrateBootstrapJWTExpirationSeconds,
	})
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			return "", fmt.Errorf(
				"substrate: MintActorJwt for %s/%s denied: ateapi grants MintActorJwt only to mTLS SPIFFE IDs listed in ate-api-server's --egress-gateway-spiffe-id (ATE_EGRESS_GATEWAY_EXTRA_SPIFFE_IDS); configure api_client_cert_file and add the broker SPIFFE ID, or set bootstrap_auth: %s for clusters without MintActorJwt access: %w",
				atespace, actorName, config.SubstrateBootstrapAuthFirstWins, err)
		}
		return "", fmt.Errorf("substrate: MintActorJwt for %s/%s: %w", atespace, actorName, err)
	}
	if resp.GetActorJwt() == "" {
		return "", fmt.Errorf("substrate: MintActorJwt for %s/%s returned empty actor_jwt", atespace, actorName)
	}
	return resp.GetActorJwt(), nil
}

// substrateEgressPolicyName is the only permitted EgressPolicy resource
// name (Substrate v1 validates it on every egress-policy RPC).
const substrateEgressPolicyName = "default"

// substrateListPageSize is the ListActors page size (Substrate caps it at
// 1000).
const substrateListPageSize = 1000

// deleteOptionsForUID returns DeleteActor preconditions naming uid, or nil
// (no precondition) when uid is unknown.
func deleteOptionsForUID(uid string) *ateapipb.DeleteOptions {
	if uid == "" {
		return nil
	}
	return &ateapipb.DeleteOptions{Uid: uid}
}

// Delete implements substrate-runtime.md §9: when ref.RunID is set, verifies
// the actor's recorded run ID matches ref.RunID (matching Suspend and Resume:
// returns ErrRunMismatch without mutating the actor or its egress policy on
// mismatch, fails closed on non-NotFound GetActor errors, and returns nil
// idempotently on NotFound). Then calls DeleteActorEgressPolicy (ignoring
// NotFound), DeleteActor (terminating a running actor in any state on
// Substrate v1, with the actor's UID as a precondition when known — surfacing
// a UID-replacement race as ErrRunMismatch when ref.RunID is set), drops the
// in-memory control token, exec secrets, and label record, and drops pooled
// router transports.
func (r *SubstrateRuntime) Delete(ctx context.Context, ref RunRef) error {
	id := ref.ID
	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		return err
	}

	unlock, err := lockSubstrateActor(ctx, id)
	if err != nil {
		return fmt.Errorf("substrate: wait for actor %s lock: %w", id, err)
	}
	defer unlock()

	var uid string
	var policyUID string
	deletePolicy := true
	if ref.RunID != "" {
		// Read the egress policy UID BEFORE GetActor so any actor replacement
		// before or between the two reads is caught by GetActor's UID/run
		// check, and any replacement after GetActor fails DeleteActorEgressPolicy's
		// UID precondition instead of deleting the replacement actor's policy.
		ep, perr := r.client.GetActorEgressPolicy(ctx, &ateapipb.GetActorEgressPolicyRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
			Name:  substrateEgressPolicyName,
		})
		switch {
		case perr == nil:
			policyUID = ep.GetMetadata().GetUid()
		case status.Code(perr) == codes.NotFound:
			deletePolicy = false
		default:
			return fmt.Errorf("substrate: get egress policy for %s: %w", id, perr)
		}

		actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if status.Code(gerr) == codes.NotFound {
			if r.cleanupDeletedActorState(ctx, id, atespace, actorName, "", ref.RunID) {
				r.dropRouterActor(atespace, actorName)
			}
			return nil
		}
		if gerr != nil {
			return fmt.Errorf("substrate: get actor %s: %w", id, gerr)
		}
		uid = actor.GetMetadata().GetUid()
		if err := r.refreshStateByID(ctx, id); err != nil {
			return fmt.Errorf("substrate: load persisted actor state for %s: %w", id, err)
		}
		if run := r.recordedRunIDForUID(uid); run != "" && run != ref.RunID {
			runtimeLog().Info("Delete left an actor of another run untouched",
				"actor", id, "run_id", ref.RunID, "actor_run_id", run)
			return fmt.Errorf("substrate: actor %s belongs to run %q, not %q: %w", id, run, ref.RunID, ErrRunMismatch)
		}
	} else {
		if actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		}); gerr == nil {
			uid = actor.GetMetadata().GetUid()
		}
	}

	if deletePolicy {
		if _, err := r.client.DeleteActorEgressPolicy(ctx, &ateapipb.DeleteActorEgressPolicyRequest{
			Actor:   &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
			Name:    substrateEgressPolicyName,
			Options: deleteOptionsForUID(policyUID),
		}); err != nil && status.Code(err) != codes.NotFound {
			if ref.RunID != "" && uid != "" && policyUID != "" && status.Code(err) == codes.FailedPrecondition {
				if cur, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
					Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
				}); gerr == nil {
					if curUID := cur.GetMetadata().GetUid(); curUID != "" && curUID != uid {
						runtimeLog().Info("Delete left an actor replaced under the same name untouched",
							"actor", id, "run_id", ref.RunID, "uid", uid, "current_uid", curUID)
						return fmt.Errorf("substrate: actor %s was replaced before it could be deleted: %w", id, ErrRunMismatch)
					}
				}
			}
			return fmt.Errorf("substrate: delete egress policy for %s: %w", id, err)
		}
	}

	deletedActor, err := r.client.DeleteActor(ctx, &ateapipb.DeleteActorRequest{
		Actor:   &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		Options: deleteOptionsForUID(uid),
	})
	if err != nil && status.Code(err) != codes.NotFound {
		if ref.RunID != "" && uid != "" && status.Code(err) == codes.FailedPrecondition {
			if cur, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
				Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
			}); gerr == nil {
				if curUID := cur.GetMetadata().GetUid(); curUID != "" && curUID != uid {
					runtimeLog().Info("Delete left an actor replaced under the same name untouched",
						"actor", id, "run_id", ref.RunID, "uid", uid, "current_uid", curUID)
					return fmt.Errorf("substrate: actor %s was replaced before it could be deleted: %w", id, ErrRunMismatch)
				}
			}
		}
		return fmt.Errorf("substrate: delete actor %s: %w", id, err)
	}
	if uid == "" {
		// The speculative GetActor above failed (a transient error, or a
		// race where some other caller's own GetActor/List landed first) —
		// fall back to DeleteActor's own response, which names the actor
		// it just removed. Without this, a failed GetActor alone would
		// leave uid empty and skip the substrateAgentRecords cleanup below
		// entirely, leaking that record for the lifetime of the process.
		uid = deletedActor.GetMetadata().GetUid()
	}

	if r.cleanupDeletedActorState(ctx, id, atespace, actorName, uid, ref.RunID) {
		r.dropRouterActor(atespace, actorName)
	}
	return nil
}

// cleanupDeletedActorState removes persisted and local broker state for a
// deleted (or already-NotFound) actor without disturbing state belonging to a
// newer incarnation or different run. Returns true when pooled router
// transports for id should be dropped.
func (r *SubstrateRuntime) cleanupDeletedActorState(ctx context.Context, id, atespace, actorName, uid, expectedRunID string) bool {
	if r.stateStore != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), substrateStateDeleteTimeout)
		defer cancel()
		if uid != "" {
			if _, _, derr := r.deletePersistedState(cleanupCtx, id, substrateDeleteOptions{
				ActorUID: uid,
				RunID:    expectedRunID,
			}); derr != nil {
				runtimeLog().Warn("substrate: failed to delete persisted actor state secret after actor deletion",
					"actor", id, "error", derr)
			}
		} else {
			// Neither GetActor nor DeleteActor observed a live incarnation;
			// guard Secret cleanup against concurrently recreated actors or
			// runs sharing id.
			deleted, deletedUID, derr := r.deletePersistedState(cleanupCtx, id, substrateDeleteOptions{
				RunID:     expectedRunID,
				IsLiveUID: r.actorUIDIsLive(atespace, actorName),
			})
			if derr != nil {
				runtimeLog().Warn("substrate: failed to delete persisted actor state secret after actor deletion",
					"actor", id, "error", derr)
			} else if deleted {
				return r.clearDeletedLocalState(id, atespace, actorName, deletedUID, expectedRunID)
			} else {
				// Secret was either already absent or belongs to a different
				// live incarnation/run; converge local cache to store without
				// blind eviction.
				if rerr := r.refreshStateByID(cleanupCtx, id); rerr != nil {
					runtimeLog().Debug("substrate: post-delete persisted state refresh failed",
						"actor", id, "error", rerr)
				}
				return r.clearDeletedLocalState(id, atespace, actorName, "", expectedRunID)
			}
		}
	}
	return r.clearDeletedLocalState(id, atespace, actorName, uid, expectedRunID)
}

func (r *SubstrateRuntime) clearDeletedLocalState(id, atespace, actorName, uid, expectedRunID string) bool {
	dropRouter := false
	r.stateCache.withLock(func(v *substrateStateView) {
		markEvicted := func() {
			*v.gen++
			g := *v.gen
			delete(v.entryGen, id)
			if *v.inFlightReads > 0 {
				v.deletedGen[id] = g
			}
		}

		if expectedRunID != "" && uid == "" {
			var matchedUIDs []string
			for recUID, rec := range v.agentRecords {
				if rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
					if run := rec.Labels[api.LabelRunID]; run != "" && run != expectedRunID {
						return
					}
					matchedUIDs = append(matchedUIDs, recUID)
				}
			}
			for _, recUID := range matchedUIDs {
				delete(v.agentRecords, recUID)
				delete(v.actorEgressUIDs, recUID)
				delete(v.preparedActors, recUID)
			}
			delete(v.controlTokens, id)
			delete(v.execSecrets, id)
			delete(v.actorIDToUID, id)
			delete(v.storeKeyByID, id)
			markEvicted()
			dropRouter = true
			return
		}

		if uid != "" {
			if expectedRunID != "" {
				if rec := v.agentRecords[uid]; rec != nil {
					if run := rec.Labels[api.LabelRunID]; run != "" && run != expectedRunID {
						return
					}
				}
			}
			delete(v.agentRecords, uid)
			delete(v.actorEgressUIDs, uid)
			delete(v.preparedActors, uid)
			var otherOwnerUID string
			for otherUID, rec := range v.agentRecords {
				if rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
					otherOwnerUID = otherUID
					break
				}
			}
			if otherOwnerUID == "" {
				if cachedUID := v.actorIDToUID[id]; cachedUID != "" && cachedUID != uid {
					return
				}
				delete(v.controlTokens, id)
				delete(v.execSecrets, id)
				delete(v.actorIDToUID, id)
				delete(v.storeKeyByID, id)
				markEvicted()
				dropRouter = true
			} else if v.actorIDToUID[id] == uid {
				v.actorIDToUID[id] = otherOwnerUID
			}
			return
		}

		for recUID, rec := range v.agentRecords {
			if rec != nil && rec.Atespace == atespace && rec.ActorName == actorName {
				delete(v.agentRecords, recUID)
				delete(v.actorEgressUIDs, recUID)
				delete(v.preparedActors, recUID)
			}
		}
		if cachedUID := v.actorIDToUID[id]; cachedUID != "" {
			delete(v.agentRecords, cachedUID)
			delete(v.actorEgressUIDs, cachedUID)
			delete(v.preparedActors, cachedUID)
		}
		delete(v.controlTokens, id)
		delete(v.execSecrets, id)
		delete(v.actorIDToUID, id)
		delete(v.storeKeyByID, id)
		markEvicted()
		dropRouter = true
	})
	return dropRouter
}

// Stop deletes the actor, discarding its runtime state; native checkpointing
// (SuspendActor with MEMORY snapshot fidelity and durable /workspace) is
// carried out through the optional Suspender capability (Suspend/Resume) when
// hub.native_suspend dispatches the broker's /suspend route. See
// substrate-runtime.md §4's Stop and Suspender rows.
//
// ref.RunID is enforced via Delete, returning ErrRunMismatch when the actor
// belongs to a different run (ptone/scion#2550).
func (r *SubstrateRuntime) Stop(ctx context.Context, ref RunRef) error {
	return r.Delete(ctx, ref)
}

// substrateAtespacePrefix is the naming convention substrateAtespaceName
// produces. List uses it to skip actors outside any scion-managed
// atespace: ListActors with an empty atespace (List has no project context
// to scope it to, unlike the atespace-scoped call substrate-runtime.md §4
// describes) lists across the whole cluster, which may host other
// tenants sharing the same Substrate install.
const substrateAtespacePrefix = "scion-"

// List implements substrate-runtime.md §4.
//
// AgentInfo.ProjectPath is populated from the record's ProjectPath (set at
// Run time from cfg.Annotations, falling back to cfg.Labels — see Run),
// mirroring DockerRuntime.List and K8sRuntime.List, so a project-scoped
// caller resolves against the correct project even when two record-having
// actors elsewhere share the same agent slug.
//
// Any List call filtered by "scion.name" without a project-scoping key (no
// project-name or project-ID label, canonical or deprecated-alias) reaches
// this guard: for example AgentManager.Delete/Stop's own re-list
// (pkg/agent/manager.go — the local CLI path via cmd/delete.go) and the
// unlabelled backward-compatibility fallbacks in LookupContainerID and
// LookupAgent (pkg/runtimebroker/server.go). LookupContainerID/LookupAgent's
// primary query (scopedNameFilter) does add a project key and is
// unaffected. The broker delete path resolves through
// resolveDeleteTarget/AgentManager.DeleteTarget, which filters by
// "scion.agent" and project ID rather than "scion.name" and hands the
// already-resolved entry to DeleteTarget, so it never reaches this unscoped
// shape. For that specific shape (a "scion.name" filter present, no
// project-scoping key in labelFilter, and more than one record-having
// actor sharing the requested slug), every such actor is excluded from the
// result: the caller sees no match rather than an arbitrary (and
// potentially wrong-project) one. This means an unscoped same-slug Delete,
// Stop, or lookup fallback becomes a no-op — never a wrong-actor action —
// in that scenario; a query that does carry a project key is unaffected.
//
// Known limitation, by design: a record-less actor (this runtime instance
// has no in-memory agent record for it — e.g. right after a broker
// restart) is reported under its raw Substrate actor name (a unique
// UUID-based name "scion-<uuid>", or "<project>--<agent>" for pre-UUID
// actors), not its agent slug, and with no project labels. It therefore
// never matches a caller-supplied slug or project filter, and
// Delete/Stop/Exec/Logs for it become a no-op rather than acting on it —
// but it still appears in an unfiltered "scion.agent=true" listing, so it
// isn't lost entirely.
//
// This is deliberate, not an oversight: recovering the agent slug from the
// actor name (inverting containerName) so a record-less actor could still
// be found by slug cannot be made to fail closed against every
// project-scoped caller (a lookup scoped to project B could still resolve
// to project A's sole record-less actor for the same slug, since nothing
// here could verify which project a record-less actor actually belonged
// to strongly enough for every caller). Rather than accept that risk, a
// record-less actor is never resolvable by slug, so a wrong-actor action is
// structurally impossible, at the cost of requiring an operator to
// re-identify (or simply restart) a record-less actor by hand. Hardening
// the generic slug-matching call path in pkg/agent is future work; the
// durable fix here is persisting agent records so they survive a broker
// restart in the first place, not reconstructing them from the actor name.
func (r *SubstrateRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	var actors []*ateapipb.Actor
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("substrate: list actors: exceeded %d pages", maxActorListPages)
		}
		resp, err := r.client.ListActors(ctx, &ateapipb.ListActorsRequest{
			Options: &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, fmt.Errorf("substrate: list actors: %w", err)
		}
		actors = append(actors, resp.GetActors()...)
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("substrate: list actors: server returned a repeated page token")
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}

	if r.stateStore != nil {
		if _, err := r.syncAllStateFromStore(ctx); err != nil {
			return nil, fmt.Errorf("substrate: load persisted actor state: %w", err)
		}
	}

	var agents []api.AgentInfo
	r.stateCache.withLock(func(v *substrateStateView) {
		// Ambiguity guard: labelFilter identifies a caller looking for one
		// specific agent slug ("scion.name") without narrowing to a project (no
		// project-name or project-ID label key — see isProjectNameLabelKey/
		// isProjectIDLabelKey below), which is the shape any List by
		// "scion.name" without a project-scope key reaches: for example
		// AgentManager.Delete/Stop's own re-list
		// (pkg/agent/manager.go — the local CLI path via cmd/delete.go) and the
		// unlabelled fallbacks in LookupContainerID and LookupAgent
		// (pkg/runtimebroker/server.go). LookupContainerID/LookupAgent's
		// primary, project-scoped query (scopedNameFilter) is unaffected. The
		// broker delete path resolves through
		// resolveDeleteTarget/AgentManager.DeleteTarget, which filters by
		// project ID rather than by slug and never re-lists by "scion.name", so
		// it does not reach this guard. If two or more
		// record-having actors share that slug (only possible across different
		// projects — see the per-project uniqueness this runtime otherwise
		// relies on), an unscoped query has no way to pick the right one, and
		// picking one arbitrarily (e.g. ListActors order) risks acting on the
		// wrong project's agent. Rather than guess, every actor sharing that
		// slug is excluded from an unscoped-by-slug result: the caller sees no
		// match (a no-op) instead of a wrong-actor match. A project-scoped
		// query for the same slug is unaffected. Record-less actors do reach
		// this loop (the tally below ranges over every actor ListActors
		// returned) but are skipped by the rec == nil check, so they never
		// contribute a count; they also can't collide with a record-having
		// actor's tally in the first place, since a record-less actor reports
		// its own raw Substrate actor name ("scion-<uuid>", or legacy
		// "<project>--<agent>") as "scion.name" (see this function's doc
		// comment), never a bare slug.
		requestedName, hasNameFilter := labelFilter["scion.name"]
		hasProjectScope := false
		for k, lv := range labelFilter {
			if lv != "" && (isProjectNameLabelKey(k) || isProjectIDLabelKey(k)) {
				hasProjectScope = true
				break
			}
		}

		slugCounts := make(map[string]int)
		if hasNameFilter && !hasProjectScope {
			for _, actor := range actors {
				if !strings.HasPrefix(actor.GetMetadata().GetAtespace(), substrateAtespacePrefix) {
					continue
				}
				rec := v.agentRecords[actor.GetMetadata().GetUid()]
				if rec == nil {
					continue
				}
				if name := rec.agentName(); name != "" {
					slugCounts[name]++
				}
			}
		}

		for _, actor := range actors {
			if !strings.HasPrefix(actor.GetMetadata().GetAtespace(), substrateAtespacePrefix) {
				continue
			}

			actorName := actor.GetMetadata().GetName()
			atespace := actor.GetMetadata().GetAtespace()
			rec := v.agentRecords[actor.GetMetadata().GetUid()]

			// "scion.agent" is always set (pkg/runtimebroker lists all agents
			// by it), so a record-less actor still appears in an unfiltered
			// listing even though — see this function's doc comment — it
			// never carries a slug or project identity a caller can filter or
			// match by.
			labels := map[string]string{
				"scion.name":  actorName,
				"scion.agent": "true",
			}
			var template, harnessConfig, project, projectID, projectPath, image string
			if rec != nil {
				for k, lv := range rec.Labels {
					labels[k] = lv
				}
				if name := rec.agentName(); name != "" {
					labels["scion.name"] = name
				}
				template = rec.Template
				harnessConfig = rec.HarnessConfig
				project = rec.Project
				projectID = rec.ProjectID
				projectPath = rec.ProjectPath
				image = rec.Image
			}

			if rec != nil && hasNameFilter && !hasProjectScope &&
				labels["scion.name"] == requestedName && slugCounts[requestedName] > 1 {
				continue
			}

			if !substrateLabelsMatch(labels, project, projectID, labelFilter) {
				continue
			}

			agents = append(agents, api.AgentInfo{
				ID:                labels[api.LabelAgentID],
				ContainerID:       atespace + "/" + actorName,
				SubstrateActorUID: actor.GetMetadata().GetUid(),
				// Name is the agent slug (labels["scion.name"]), matching every
				// other runtime's convention (e.g. DockerRuntime.List) — not
				// the Substrate actor name, which is a unique UUID-based name
				// ("scion-<uuid>", or legacy containerName(project, agent)).
				// AgentManager.Delete/Stop (pkg/agent/manager.go) match a
				// caller-supplied agent ID against Name, so a raw actor name
				// never matches and both silently no-op instead of deleting
				// anything (hardening that call path in general is future work;
				// this is the substrate-specific root cause). This only ever
				// differs from the actor name for a record-having actor
				// (labels["scion.name"] above is populated from rec.agentName());
				// see this function's doc comment for why a record-less actor is
				// deliberately not given the same treatment.
				Name:          labels["scion.name"],
				Runtime:       r.Name(),
				Phase:         substratePhase(actor.GetStatus().GetState()),
				Labels:        labels,
				Template:      template,
				HarnessConfig: harnessConfig,
				Project:       project,
				ProjectID:     projectID,
				ProjectPath:   projectPath,
				Image:         image,
				RunID:         labels[api.LabelRunID],
			})
		}
	})
	return agents, nil
}

// RecordlessActors implements the broker's optional record-less-actor
// capability (see pkg/runtimebroker's RecordlessActorProber): given
// projectID, it returns the atespace that project maps to and every
// actor in it that this runtime process has no in-memory record for
// (substrateAgentRecords, keyed by actor UID — lost across a
// process restart for any actor a previous process created) AND that is not
// already in ACTOR_STATE_DELETING (see the loop below for why: a record-less
// actor already being deleted needs no further protection, and excluding it
// is what keeps ordinary same-project stop-then-delete sequences — no
// restart involved — from being misreported as "broker restarted").
//
// Race window: there is a narrow gap between CreateActor succeeding (Run,
// above) and this function's own caller observing the record it writes
// afterward — spanning waitRunning, healthz and bootstrap, so on the order
// of tens of seconds. An actor created in that window looks record-less to
// a concurrent call here, exactly like a genuinely pre-restart actor does.
// This is not hardened further: the caller (resolveDeleteTarget/stopAgent)
// only ever turns a would-be success into an explicit error on a hit, never
// selects a delete/stop target from this list, so the failure mode is a
// spurious 409 on an unrelated absent-slug request in the same project (or
// on the in-flight agent itself), never a wrong action. See
// deploy/substrate/README.md, consequence (c).
//
// Positive rule for what counts as a project atespace's actor: Run (above)
// is the only call site in this runtime that creates an Actor in a
// project's own atespace, and it creates one per agent creation with a
// unique UUID-based name (scion-<uuid>). An ActorTemplate's golden actor —
// created as a side effect of CreateActorTemplate/ensureActorTemplate — is placed in the
// substrate-reserved "ate-golden" atespace instead, never in a project's
// atespace (see the DeleteActorTemplate RPC comment,
// third_party/ateapipb/ateapi.proto: "Delete an ActorTemplate together with
// its golden actor and golden tag in the reserved ate-golden atespace").
// ActorTemplate and Tag are themselves distinct resource kinds that
// ListActors never returns. So every actor ListActors reports for a
// project's own atespace is a real per-agent actor; scoping the list to
// that one atespace (both via the request's Atespace field and the
// defensive equality check below) is the only exclusion this method needs.
func (r *SubstrateRuntime) RecordlessActors(ctx context.Context, projectID string) (atespace string, actors []RecordlessActor, err error) {
	atespace = substrateAtespaceName(projectID)

	var rawActors []*ateapipb.Actor
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxRecordlessActorListPages {
			return atespace, nil, fmt.Errorf("substrate: list actors in atespace %s: exceeded %d pages", atespace, maxRecordlessActorListPages)
		}
		resp, err := r.client.ListActors(ctx, &ateapipb.ListActorsRequest{
			Atespace: atespace,
			Options:  &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return atespace, nil, fmt.Errorf("substrate: list actors in atespace %s: %w", atespace, err)
		}
		rawActors = append(rawActors, resp.GetActors()...)
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return atespace, nil, fmt.Errorf("substrate: list actors in atespace %s: server returned a repeated page token", atespace)
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}

	if r.stateStore != nil {
		if err := r.syncAtespaceStateFromStore(ctx, atespace); err != nil {
			return atespace, nil, fmt.Errorf("substrate: load persisted actor state for atespace %s: %w", atespace, err)
		}
	}

	r.stateCache.withLock(func(v *substrateStateView) {
		for _, actor := range rawActors {
			if actor.GetMetadata().GetAtespace() != atespace {
				continue
			}
			if v.agentRecords[actor.GetMetadata().GetUid()] != nil {
				continue
			}
			if actor.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_DELETING {
				// A record-less actor already in ACTOR_STATE_DELETING needs no
				// protection here: Delete (above) removes
				// the egress policy before DeleteActor, so a delete already in
				// flight has no leak left to prevent, restart or not. Excluding
				// it here is also what keeps ordinary, no-restart operation
				// working: Stop is Delete (this runtime's Stop doc
				// comment), which drops the in-memory record immediately but
				// leaves the actor listed in DELETING for some time afterward
				// (the fire-and-forget note above) — without this exclusion, an
				// absent-slug delete/stop in the same project during that window
				// would falsely report "broker restarted" even though nothing
				// restarted.
				//
				// This exclusion is safe to apply unconditionally, not just
				// "usually", with respect to the egress leak it exists to avoid
				// counting: the actor's egress policy is already gone by the
				// time it reaches DELETING (Delete's own ordering, above), so
				// there is nothing left here for the count to protect, whether
				// or not the actor's DELETING state itself ever resolves. The
				// proto documents no transition out of DELETING back to a live
				// state either: RevertActor, the one RPC that returns an actor
				// to a pre-delete state, only accepts CRASHED/RUNNING/SUSPENDED
				// actors (third_party/ateapipb/ateapi.proto), and a
				// deleted actor simply stops being listed (there is no
				// ACTOR_STATE_DELETED for it to sit in). ActorStatus.state is
				// also `+k8s:required` in ateapi.proto, so a listed actor's state is
				// never zero-valued/unknown here. DELETING actors are observed
				// either to finish deleting or to stay stuck; none returns to a
				// live state.
				//
				// It is NOT unconditionally safe with respect to the broader
				// invariant this whole mechanism protects: an actor already
				// DELETING when a broker restart happens is excluded here, so a
				// delete of its slug afterward returns the ordinary idempotent
				// 404 instead of 409, and the hub drops its record while the
				// actor may still be sitting in the cluster, stuck. That is a
				// deliberate, documented exception (its egress policy is
				// already gone, so this exclusion trades a rare, already-leaked
				// actor for not reintroducing a false 409 on ordinary
				// stop-then-delete). See deploy/substrate/README.md, "After a
				// broker restart", consequence (d).
				continue
			}
			actors = append(actors, RecordlessActor{Name: actor.GetMetadata().GetName(), UID: actor.GetMetadata().GetUid()})
		}
	})
	return atespace, actors, nil
}

// maxRecordlessActorListPages bounds RecordlessActors' ListActors paging
// loop: a misbehaving server that never returns an empty next_page_token
// would otherwise spin until ctx expires. A page holds an unspecified but
// presumably large number of actors server-side; the atespace this scopes
// to is one project's own agents, not a cluster-wide listing, so this is
// generous headroom for that without leaving memory use effectively
// unbounded. A package-level var, not a const, so a test can lower it to
// exercise the cap without paging through this many fake responses.
var maxRecordlessActorListPages = 100

// maxActorListPages bounds List's own ListActors paging loop, the same way
// maxRecordlessActorListPages bounds RecordlessActors' — a misbehaving
// server that never returns an empty next_page_token would otherwise spin
// until ctx expires. Larger than maxRecordlessActorListPages because List's
// query is unscoped (cluster-wide across every project sharing this
// Substrate install, not one project's own atespace): a legitimately large
// cluster needs more headroom here than RecordlessActors' one-atespace
// query does. A package-level var, not a const, for the same test-lowering
// reason as maxRecordlessActorListPages.
var maxActorListPages = 1000

// isProjectNameLabelKey reports whether key is the project-name label key.
func isProjectNameLabelKey(key string) bool {
	return key == projectkeys.LabelProject
}

// isProjectIDLabelKey reports whether key is the project-ID label key. See
// isProjectNameLabelKey.
func isProjectIDLabelKey(key string) bool {
	return key == projectkeys.LabelProjectID
}

// substrateLabelsMatch mirrors the label-filter pattern used by the other
// runtimes (e.g. CloudRunSandboxRuntime.List): an entry with no explicit
// label for a filtered project/project-id key still matches on the
// synthesised project/projectID fields.
func substrateLabelsMatch(labels map[string]string, project, projectID string, filter map[string]string) bool {
	for k, v := range filter {
		actual := labels[k]
		if actual == "" {
			switch {
			case isProjectNameLabelKey(k):
				actual = project
			case isProjectIDLabelKey(k):
				actual = projectID
			}
		}
		if actual != v {
			return false
		}
	}
	return true
}

// substratePhase maps ateapipb.ActorState onto scion's AgentInfo.Phase
// vocabulary.
func substratePhase(s ateapipb.ActorState) string {
	switch s {
	case ateapipb.ActorState_ACTOR_STATE_RESUMING:
		return "provisioning"
	case ateapipb.ActorState_ACTOR_STATE_RUNNING:
		return "running"
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDING:
		return "stopping"
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
		// Checkpointed with its worker released (0 MiB), resumable in place.
		return "suspended"
	case ateapipb.ActorState_ACTOR_STATE_CRASHED:
		return "error"
	case ateapipb.ActorState_ACTOR_STATE_DELETING:
		return "stopping"
	case ateapipb.ActorState_ACTOR_STATE_REVERTING:
		return "provisioning"
	default:
		return "unknown"
	}
}

var _ TailLogsRuntime = (*SubstrateRuntime)(nil)

// GetLogs implements substrate-runtime.md §4: GET /scion/v1/logs via the
// router, using the control_token minted at bootstrap, to read the actor's
// /home/scion/agent.log without ever touching shared worker pod logs.
func (r *SubstrateRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	return r.GetLogsTail(ctx, id, 0)
}

// GetLogsTail implements TailLogsRuntime: fetches up to the last tail lines
// (or the full bounded tail when tail == 0; negative values or values
// exceeding api.MaxAgentLogTail are rejected) of /home/scion/agent.log from
// the actor's control server (GET /scion/v1/logs).
//
// Before calling through atenet-router, GetLogsTail verifies via ateapi
// GetActor that the actor is currently ACTOR_STATE_RUNNING so reading logs on
// a suspended actor never triggers an unintended router auto-resume
// (pkg/runtime/substrate/router.go). It never reads shared worker pod logs.
// When a durable state store is configured, a cache miss or HTTP 401 reloads
// the actor's persisted control token Secret in O(1) and retries once on
// cross-replica token rotation.
func (r *SubstrateRuntime) GetLogsTail(ctx context.Context, id string, tail int) (string, error) {
	if tail < 0 || tail > api.MaxAgentLogTail {
		return "", fmt.Errorf("substrate: invalid log tail %d: must be between 0 and %d", tail, api.MaxAgentLogTail)
	}

	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		return "", err
	}

	token, err := r.resolveControlToken(ctx, id)
	if err != nil {
		return "", err
	}

	redactor := r.newExecCallRedactor(ctx, id)
	actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		return "", redactor.redactErr(fmt.Errorf("substrate: get actor %s for logs: %w", id, err))
	}
	if state := actor.GetStatus().GetState(); state != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		return "", fmt.Errorf("substrate: actor %s is %s; logs are only available while the actor is running", id, state)
	}

	res, err := doGetLogs(ctx, r.router, atespace, actorName, token, tail, redactor.redactString)
	if err != nil && isLogsUnauthorizedError(err) {
		if refreshed, ok := r.refreshControlTokenAfterUnauthorized(ctx, id, token); ok {
			redactor = r.newExecCallRedactor(ctx, id)
			res, err = doGetLogs(ctx, r.router, atespace, actorName, refreshed, tail, redactor.redactString)
		}
	}
	if err != nil {
		if errors.Is(err, ErrLogsNotSupported) {
			return "", err
		}
		return "", redactor.redactErr(err)
	}
	return res.Logs, nil
}

func (r *SubstrateRuntime) controlTokenFor(id string) (string, bool) {
	var token string
	var ok bool
	r.stateCache.withLock(func(v *substrateStateView) {
		token, ok = v.controlTokens[id]
	})
	return token, ok && token != ""
}

func (r *SubstrateRuntime) resolveControlToken(ctx context.Context, id string) (string, error) {
	if token, ok := r.controlTokenFor(id); ok {
		return token, nil
	}
	if r.stateStore != nil {
		if err := r.refreshStateByID(ctx, id); err != nil {
			return "", fmt.Errorf("substrate: load persisted control token for %s: %w", id, err)
		}
		if token, ok := r.controlTokenFor(id); ok {
			return token, nil
		}
	}
	return "", fmt.Errorf("substrate: no control token cached for %s (not found in broker memory or persisted state; lost if bootstrapped before state persistence was enabled)", id)
}

// refreshControlTokenAfterUnauthorized reloads persisted state for id after an
// HTTP 401 from /scion/v1/exec, /scion/v1/logs, or /scion/v1/pty and reports a
// replacement token when another replica rotated the actor's control token
// (e.g. during re-bootstrap).
func (r *SubstrateRuntime) refreshControlTokenAfterUnauthorized(ctx context.Context, id, staleToken string) (string, bool) {
	if r.stateStore == nil {
		return "", false
	}
	if err := r.refreshStateByID(ctx, id); err != nil {
		return "", false
	}
	refreshed, ok := r.controlTokenFor(id)
	if !ok || refreshed == staleToken {
		return "", false
	}
	return refreshed, true
}

// substrateExecTimeout derives the per-call server-side timeout from ctx's
// deadline when present, rounded up to whole seconds and clamped to
// [minSubstrateExecTimeout, maxSubstrateExecTimeout] (1s..600s). When ctx has
// no deadline, it falls back to defaultExecTimeout (60s).
func substrateExecTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return defaultExecTimeout
	}
	remaining := time.Until(deadline)
	if remaining <= minSubstrateExecTimeout {
		return minSubstrateExecTimeout
	}
	if remaining >= maxSubstrateExecTimeout {
		return maxSubstrateExecTimeout
	}
	secs := (remaining + time.Second - 1) / time.Second
	return secs * time.Second
}

func combineSubstrateExecOutput(res execResponse) string {
	return string(joinCommandOutput([]byte(res.Stdout), []byte(res.Stderr)))
}

// Exec implements substrate-runtime.md §4: POST /scion/v1/exec via the
// router, using the control_token minted at bootstrap.
func (r *SubstrateRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		return "", err
	}

	token, err := r.resolveControlToken(ctx, id)
	if err != nil {
		return "", err
	}

	redactor := r.newExecCallRedactor(ctx, id)
	res, err := doExec(ctx, r.router, atespace, actorName, token, cmd, nil, r.ExecUser(), substrateExecTimeout(ctx), redactor.redactString)
	if err != nil && isExecUnauthorizedError(err) {
		if refreshed, ok := r.refreshControlTokenAfterUnauthorized(ctx, id, token); ok {
			redactor = r.newExecCallRedactor(ctx, id)
			res, err = doExec(ctx, r.router, atespace, actorName, refreshed, cmd, nil, r.ExecUser(), substrateExecTimeout(ctx), redactor.redactString)
		}
	}
	if err != nil {
		var exitErr *CommandExitError
		if errors.As(err, &exitErr) {
			return combineSubstrateExecOutput(res), redactor.redactErr(err)
		}
		return "", redactor.redactErr(err)
	}
	return combineSubstrateExecOutput(res), nil
}

// execStdinProbeArgv returns a fresh no-op argv slice for the capability
// probe below to run: it exists purely to elicit a stdin_supported response,
// never to do real work, so it is harmless on a control server old enough
// not to understand Stdin at all (it just runs "true" and ignores whatever
// it was sent). A function returning a new slice each call, rather than a
// shared package variable, so nothing else in the package could mutate what
// the probe runs.
func execStdinProbeArgv() []string {
	return []string{"true"}
}

// ExecWithStdin implements the Runtime interface's stdin-piped exec (see
// interface.go's doc comment): stdin is delivered via execRequest.Stdin over
// the same control-server exec path Exec uses, instead of being embedded in
// cmd's argv, so a caller delivering a secret (e.g. resetAuth's token) never
// puts it where it would be readable from the control server's own process
// argv via /proc/<pid>/cmdline. stdin is capped at maxExecStdinBytes and
// never appears in any returned error.
//
// Before running the real command, this sends an uncached capability probe
// — a no-op exec with a 1-byte stdin payload — and requires the response to
// confirm StdinSupported. Without the probe, an old control server that
// doesn't understand ExecRequest.Stdin at all would silently ignore it and
// run the real command anyway with nothing attached to its stdin: for
// resetAuth's write-then-rename script, that means `cat` reads immediate
// EOF and the rename replaces a working token file with an empty one before
// doExec's own post-exec StdinSupported check (kept below as defence in
// depth) ever gets a chance to fail the call. The probe never runs the real
// command or touches real state, so a version-skew failure here is always
// side-effect-free. Deliberately uncached: resetAuth is rare enough that the
// extra round trip doesn't matter, and caching would risk trusting a stale
// answer across an actor restart or an image upgrade.
func (r *SubstrateRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		return "", err
	}

	token, err := r.resolveControlToken(ctx, id)
	if err != nil {
		return "", err
	}

	data, err := readExecStdin(stdin)
	if err != nil {
		return "", err
	}

	probeRedactor := r.newExecCallRedactor(ctx, id)
	_, err = doExec(ctx, r.router, atespace, actorName, token, execStdinProbeArgv(), []byte("x"), r.ExecUser(), substrateExecTimeout(ctx), probeRedactor.redactString)
	if err != nil && isExecUnauthorizedError(err) {
		if refreshed, ok := r.refreshControlTokenAfterUnauthorized(ctx, id, token); ok {
			token = refreshed
			probeRedactor = r.newExecCallRedactor(ctx, id)
			_, err = doExec(ctx, r.router, atespace, actorName, token, execStdinProbeArgv(), []byte("x"), r.ExecUser(), substrateExecTimeout(ctx), probeRedactor.redactString)
		}
	}
	if err != nil {
		if errors.Is(err, errStdinUnsupported) {
			// Only this specific failure means what it says: the probe
			// reached the control server, ran, and the server never
			// confirmed it understood Stdin. Any other probe failure
			// (a transport error, an auth rejection, "true" missing from
			// the image) has nothing to do with version skew and must not
			// be reported as if it did.
			return "", probeRedactor.redactErr(fmt.Errorf("substrate: stdin capability probe failed for %s: control server may be running an image older than the reset-auth stdin change; upgrade the actor's sciontool image: %w", id, err))
		}
		return "", probeRedactor.redactErr(fmt.Errorf("substrate: stdin capability probe failed for %s: %w", id, err))
	}

	cmdRedactor := r.newExecCallRedactor(ctx, id)
	res, err := doExec(ctx, r.router, atespace, actorName, token, cmd, data, r.ExecUser(), substrateExecTimeout(ctx), cmdRedactor.redactString)
	if err != nil && isExecUnauthorizedError(err) {
		if refreshed, ok := r.refreshControlTokenAfterUnauthorized(ctx, id, token); ok {
			cmdRedactor = r.newExecCallRedactor(ctx, id)
			res, err = doExec(ctx, r.router, atespace, actorName, refreshed, cmd, data, r.ExecUser(), substrateExecTimeout(ctx), cmdRedactor.redactString)
		}
	}
	if err != nil {
		var exitErr *CommandExitError
		if errors.As(err, &exitErr) {
			return combineSubstrateExecOutput(res), cmdRedactor.redactErr(err)
		}
		return "", cmdRedactor.redactErr(err)
	}
	return combineSubstrateExecOutput(res), nil
}

// Attach is only used for local non-brokered CLI attach; interactive attach on
// Substrate runs through the Hub/broker WebSocket PTY bridge via DialPTY
// (/scion/v1/pty over atenet-router) or Conduit PTY.
func (r *SubstrateRuntime) Attach(ctx context.Context, id string) error {
	return fmt.Errorf("substrate: direct local attach is not supported; attach through the Hub or runtime broker PTY endpoint")
}

// GetWorkspacePath is not supported: there is no host filesystem backing an
// actor's workspace. Use the hub workspace API.
func (r *SubstrateRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	return "", fmt.Errorf("substrate: no host workspace path on substrate; use the hub workspace API")
}

// ImageExists always reports true: Substrate pulls the image itself when
// the actor's worker starts it, and scion never touches a local image
// cache for this runtime.
func (r *SubstrateRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	return true, nil
}

// ImageID returns the digest portion of image (the part after "@"), or the
// whole string if it carries none.
func (r *SubstrateRuntime) ImageID(ctx context.Context, image string) (string, error) {
	if _, digest, ok := strings.Cut(image, "@"); ok {
		return digest, nil
	}
	return image, nil
}

// RemoveImage is a no-op: Substrate manages its own image cache.
func (r *SubstrateRuntime) RemoveImage(ctx context.Context, image string) error { return nil }

// PullImage is a no-op: Substrate pulls the image itself.
func (r *SubstrateRuntime) PullImage(ctx context.Context, image string) error { return nil }

// ensureAtespace creates atespace, treating AlreadyExists as success
// (substrate-runtime.md §4).
func (r *SubstrateRuntime) ensureAtespace(ctx context.Context, atespace string) error {
	_, err := r.client.CreateAtespace(ctx, &ateapipb.CreateAtespaceRequest{
		Atespace: &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: atespace}},
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("substrate: create atespace %q: %w", atespace, err)
	}
	return nil
}

// waitRunning polls GetActor until state is RUNNING, defaultActorRunningTimeout
// elapses, or ctx is cancelled. Any state other than RUNNING or RESUMING
// (including CRASHED, DELETING, SUSPENDED, SUSPENDING) fails fast rather than
// waiting out the timeout.
func (r *SubstrateRuntime) waitRunning(ctx context.Context, atespace, actorName string) error {
	deadline := r.nowNow().Add(defaultActorRunningTimeout)
	for {
		actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName}})
		if err != nil {
			return fmt.Errorf("substrate: get actor %s/%s: %w", atespace, actorName, err)
		}
		state := actor.GetStatus().GetState()
		switch state {
		case ateapipb.ActorState_ACTOR_STATE_RUNNING:
			return nil
		case ateapipb.ActorState_ACTOR_STATE_RESUMING:
		case ateapipb.ActorState_ACTOR_STATE_CRASHED:
			return fmt.Errorf("substrate: actor %s/%s crashed while starting", atespace, actorName)
		default:
			return fmt.Errorf("substrate: actor %s/%s entered %s, not RUNNING, while starting", atespace, actorName, state)
		}
		if r.nowNow().After(deadline) {
			return fmt.Errorf("substrate: actor %s/%s did not reach RUNNING within %s (state: %s)", atespace, actorName, defaultActorRunningTimeout, state)
		}
		if err := r.sleepWithCtx(ctx, actorRunningPollInterval); err != nil {
			return fmt.Errorf("substrate: wait for actor %s/%s to reach RUNNING: %w", atespace, actorName, err)
		}
	}
}

// redact strips any secret value the runtime placed in the bootstrap env
// from err's message before it is returned to a caller (and, eventually,
// logs or an HTTP response — this mirrors TestCloudRunSandboxRun_
// ErrorDoesNotLeakEnvValues).
func (r *SubstrateRuntime) redact(cfg RunConfig, err error) error {
	if err == nil {
		return nil
	}
	msg := redactEnvValues(err.Error(), substrateSecretCandidates(cfg))
	if errors.Is(err, ErrTagNotFound) {
		return &redactedExecError{msg: msg, cause: ErrTagNotFound}
	}
	return errors.New(msg)
}

// redactExecErr is redact's counterpart for Exec and ExecWithStdin, which
// have no RunConfig of their own at call time — only id. It looks up the
// secret candidates substrateExecSecrets cached for id at Run (see that
// map's own doc comment) and redacts err the same way redact does; if id has
// no cached entry (its actor was deleted, or never bootstrapped by this
// process — mirroring the "no control token cached" case the caller already
// handles separately), err is returned unredacted rather than dropped,
// since doExec's own error text never includes the one piece of id-less
// secret material this path guards against going further.
//
// doExec already redacts the control-server output it embeds, before
// truncating it (see execCallRedactor); this pass covers the rest of the
// message.
func (r *SubstrateRuntime) redactExecErr(id string, err error) error {
	return r.newExecCallRedactor(context.Background(), id).redactErr(err)
}

func redactSubstrateExecError(err error, secrets map[string]string) error {
	// Keep doExec's command exit typed, including when a caller wrapped it
	// (ExecWithStdin's stdin probe does), so callers can still tell a
	// command result from a runtime failure. Its Output was already
	// redacted before truncation in doExec; redacting the fields again is
	// idempotent.
	var exitErr *CommandExitError
	if errors.As(err, &exitErr) {
		redacted := &CommandExitError{
			Runtime: exitErr.Runtime,
			Target:  redactEnvValues(exitErr.Target, secrets),
			Code:    exitErr.Code,
			Output:  redactEnvValues(exitErr.Output, secrets),
		}
		if error(exitErr) == err {
			return redacted
		}
		// Wrapped: keep the wrapper's context, redacted as a whole exactly
		// like the untyped path below, and unwrap only to the redacted
		// copy, never to the original chain.
		return &redactedExecError{msg: redactEnvValues(err.Error(), secrets), cause: redacted}
	}
	msg := redactEnvValues(err.Error(), secrets)
	switch {
	case errors.Is(err, context.Canceled):
		return &redactedExecError{msg: msg, cause: context.Canceled}
	case errors.Is(err, context.DeadlineExceeded):
		return &redactedExecError{msg: msg, cause: context.DeadlineExceeded}
	case errors.Is(err, ErrPTYUnsupported):
		return &redactedExecError{msg: msg, cause: ErrPTYUnsupported}
	case errors.Is(err, errPrepareSnapshotUnsupported):
		return &redactedExecError{msg: msg, cause: errPrepareSnapshotUnsupported}
	default:
		return errors.New(msg)
	}
}

// execCallRedactor lazily resolves the merged local/staged + persisted exec
// redaction candidates (including SUBSTRATE_CONTROL_TOKEN) at most once per
// failing control-server call (making zero store calls on the happy path) so
// both pre-truncation redaction (doExec, doGetLogs, DialPTY) and post-call
// error wrapping see rotated secrets and tokens from peer replicas.
type execCallRedactor struct {
	rt      *SubstrateRuntime
	ctx     context.Context
	id      string
	loaded  bool
	secrets map[string]string
	hasAny  bool
}

func (r *SubstrateRuntime) newExecCallRedactor(ctx context.Context, id string) *execCallRedactor {
	return &execCallRedactor{rt: r, ctx: ctx, id: id}
}

func (ec *execCallRedactor) load() (map[string]string, bool) {
	if !ec.loaded {
		ec.secrets, ec.hasAny = ec.rt.execSecretsForErrorRedaction(ec.ctx, ec.id)
		ec.loaded = true
	}
	return ec.secrets, ec.hasAny
}

func (ec *execCallRedactor) redactString(s string) string {
	if s == "" {
		return s
	}
	secrets, ok := ec.load()
	if !ok {
		return s
	}
	return redactEnvValues(s, secrets)
}

func (ec *execCallRedactor) redactErr(err error) error {
	if err == nil {
		return nil
	}
	secrets, ok := ec.load()
	if !ok {
		return err
	}
	return redactSubstrateExecError(err, secrets)
}

// redactedExecError is a redacted error message that unwraps only to a safe
// redacted or sentinel cause (such as a redacted *CommandExitError,
// context.Canceled, context.DeadlineExceeded, ErrPTYUnsupported, or
// errPrepareSnapshotUnsupported), never to the original unredacted error chain,
// so errors.As / errors.Is keep working after redactExecErr.
type redactedExecError struct {
	msg   string
	cause error
}

func (e *redactedExecError) Error() string { return e.msg }

func (e *redactedExecError) Unwrap() error { return e.cause }

// execSecretsFor returns the locally cached and staged secret candidates for
// id together with its cached control token (if any) so neither bootstrap
// secrets nor the bearer token can leak through control-server error bodies.
func (r *SubstrateRuntime) execSecretsFor(id string) (map[string]string, bool) {
	var base map[string]string
	var hasBase bool
	var token string
	var overlays []map[string]string
	r.stateCache.withLock(func(v *substrateStateView) {
		base, hasBase = v.execSecrets[id]
		token = v.controlTokens[id]
		if staged := v.stagedExecSecrets[id]; len(staged) > 0 {
			ids := make([]uint64, 0, len(staged))
			for stageID := range staged {
				ids = append(ids, stageID)
			}
			slices.Sort(ids)
			overlays = make([]map[string]string, 0, len(ids))
			for _, stageID := range ids {
				overlays = append(overlays, staged[stageID])
			}
		}
	})
	if len(overlays) == 0 && token == "" {
		return base, hasBase
	}
	merged := maps.Clone(base)
	if merged == nil {
		merged = make(map[string]string, 1)
	}
	for _, overlay := range overlays {
		merged = mergeSubstrateExecSecrets(merged, overlay)
	}
	if token != "" {
		merged["SUBSTRATE_CONTROL_TOKEN"] = token
	}
	return merged, true
}

// execSecretsForErrorRedaction returns the merged union of locally cached (and
// staged) exec secrets + control token and any persisted exec secrets + control
// token in r.stateStore without mutating cached state, using a short detached
// timeout so an already cancelled or timed-out call context still redacts
// secrets rotated on peer replicas.
func (r *SubstrateRuntime) execSecretsForErrorRedaction(ctx context.Context, id string) (map[string]string, bool) {
	cached, hasCached := r.execSecretsFor(id)
	if r.stateStore == nil {
		return cached, hasCached
	}
	if ctx == nil {
		ctx = context.Background()
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), substrateStateRedactionTimeout)
	defer cancel()
	st, err := r.stateStore.LoadByID(storeCtx, id)
	if err != nil || st == nil || (len(st.ExecSecrets) == 0 && st.ControlToken == "") {
		return cached, hasCached
	}
	persisted := st.ExecSecrets
	if st.ControlToken != "" {
		persisted = maps.Clone(st.ExecSecrets)
		if persisted == nil {
			persisted = make(map[string]string, 1)
		}
		persisted["SUBSTRATE_CONTROL_TOKEN"] = st.ControlToken
	}
	if !hasCached || len(cached) == 0 {
		return persisted, true
	}
	return mergeSubstrateExecSecrets(persisted, cached), true
}

// resolveImageDigest enforces Substrate's digest-pinning requirement
// (substrate-runtime.md §3): an already digest-pinned image passes through
// without contacting any registry; an unpinned registry-qualified image is
// resolved to an immutable @sha256:<64 hex> digest via r.digestResolver when
// image_digest_resolution is "" or "resolve"; strict mode, bare images without
// a registry host, malformed digests, disallowed registries, and resolution
// failures return a typed LaunchFailure wrapping *ImageDigestError.
func (r *SubstrateRuntime) resolveImageDigest(ctx context.Context, rawImage string) (string, error) {
	ref, err := substrate.ParseImageReference(rawImage)
	if err != nil {
		return "", newSubstrateImageDigestError(rawImage, err)
	}
	if ref.Pinned {
		return ref.Raw, nil
	}
	if r.cfg.ImageDigestResolution == substrate.ImageDigestResolutionStrict {
		return "", newUnpinnedImageDigestError(rawImage, "tag-to-digest resolution is disabled (image_digest_resolution=strict)")
	}
	if ref.Bare {
		return "", newBareImageDigestError(rawImage)
	}
	if r.digestResolver == nil {
		return "", newUnpinnedImageDigestError(rawImage, "tag-to-digest resolver is not configured")
	}
	pinned, digest, err := r.digestResolver.Resolve(ctx, rawImage)
	if err != nil {
		return "", newSubstrateImageDigestError(rawImage, err)
	}
	runtimeLog().Info("substrate: resolved image tag to digest",
		"image", config.RedactImageRegistry(rawImage),
		"digest", digest)
	return pinned, nil
}

// isDigestPinned reports whether image is pinned by a valid sha256 digest
// ([registry/]repository[:tag]@sha256:<64 lowercase hex chars>), per
// substrate-runtime.md §3.
func isDigestPinned(image string) bool {
	return substrate.IsValidDigestPinnedImage(image)
}

// substrateAtespaceNameHashLen is the number of hex characters of the full
// project ID's SHA-256 digest substrateAtespaceName keeps. 32 hex chars is
// 128 bits — collision-resistant at any realistic project-count scale —
// while leaving "scion-" (6 chars) plus the hash comfortably inside the
// 63-character Kubernetes short-name limit (ResourceMetadata.atespace's
// k8s-short-name format).
const substrateAtespaceNameHashLen = 32

// substrateAtespaceName computes "scion-<32 hex chars of sha256(projectID)>".
// Hashing the FULL project ID (not truncating it directly) means two
// project IDs that merely share a prefix — or differ only in case, or in
// characters sanitizeK8sShortNameFragment would otherwise collapse to the
// same '-' — produce different atespaces instead of colliding onto one.
// Colliding here is more than a naming nit: two projects sharing an
// atespace share whatever isolation the atespace boundary provides, and
// RecordlessActors (and the record-less-actor 409 path it feeds) would
// start reporting one project's actor count and identity-unknown state to
// the other. The result is already a valid k8s-short-name (lowercase hex
// plus the fixed "scion-" prefix), so no further sanitization is needed.
//
// See Run's empty-ProjectID rejection: this function assumes projectID is
// non-empty, since an empty ID would otherwise hash to one fixed atespace
// shared by every such caller.
func substrateAtespaceName(projectID string) string {
	sum := sha256.Sum256([]byte(projectID))
	return "scion-" + hex.EncodeToString(sum[:])[:substrateAtespaceNameHashLen]
}

// SubstrateAtespaceNameForTest exposes substrateAtespaceName to other
// packages' tests (e.g. pkg/runtimebroker's substrate restart/lookup
// fixtures) that need to compute the exact atespace name a given project ID
// hashes to, rather than hardcoding a value that would silently drift from
// substrateAtespaceName's own algorithm. A pure function of its input with
// no side effects, so — unlike WipeSubstrateAgentStateForTest or
// SetExecResolveForTest — this carries no production hazard if ever called
// outside a test; exported directly rather than behind a call-site guard.
func SubstrateAtespaceNameForTest(projectID string) string {
	return substrateAtespaceName(projectID)
}

// splitSubstrateID splits a runtime ID of the form "<atespace>/<actor>",
// the format Run returns (substrate-runtime.md §4).
func splitSubstrateID(id string) (atespace, actorName string, err error) {
	atespace, actorName, ok := strings.Cut(id, "/")
	if !ok || atespace == "" || actorName == "" {
		return "", "", fmt.Errorf("substrate: invalid actor id %q, want \"<atespace>/<actor>\"", id)
	}
	return atespace, actorName, nil
}

// buildSubstrateStartCmd builds the tmux start command exactly as the
// shared helper (common.go) builds it for every other runtime, through
// that same shared helper rather than a duplicated implementation.
// Substrate's control server execs this the same way Cloud Run/-sandbox's
// PID 1 does: no TTY, so it polls the tmux session's liveness rather than
// attaching.
func buildSubstrateStartCmd(cfg RunConfig) (string, error) {
	cmdLine, ok := harnessCmdLine(cfg, harnessCmdLineOptions{})
	if !ok {
		return "", fmt.Errorf("substrate: no harness provided")
	}
	agentWindowCmd := tmuxAgentWindowCmdForConfig("/bin/sh", cmdLine, cfg)
	return buildTmuxStartCmd(agentWindowCmd, tmuxPollSession), nil
}
