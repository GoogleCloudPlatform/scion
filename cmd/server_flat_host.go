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
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerhost"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerregistration"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hostlimits"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Multi-instance flat Runtime Broker hosting (ptone/scion#3272). A process
// with server.broker.instances hosts every configured instance through a
// brokerhost.Host: one runtime, identity, credentials and Runtime Broker
// server per instance, one process-wide listener. It never hosts the legacy
// identity, never loads legacy Runtime Broker credentials and never runs the
// legacy embedded registration or orphan reassignment.

// flatHostMode is how this process activates flat instances. Co-located
// exactly when the legacy embedded registration would run
// (colocatedBrokerRegisters); otherwise remote, including
// --simulate-remote-broker with a Hub in the process: a remote instance
// activates only with its instance-scoped credentials after the remote
// activation validation, never through the embedded registration.
func flatHostMode(cfg *config.GlobalConfig, s store.Store) brokerhost.Mode {
	if colocatedBrokerRegisters(cfg, s) {
		return brokerhost.ModeColocated
	}
	return brokerhost.ModeRemote
}

// flatDefaultKubernetesClient builds the client of a Kubernetes instance
// with no kubeconfig: the default loading rules, then the in-cluster config.
// cmd's tests replace it with a constructor that has no in-cluster fallback
// (TestMain), so a test never uses the service account of the pod it runs in
// (ptone/scion#5088).
var flatDefaultKubernetesClient = k8s.NewClientWithContext

// newFlatInstanceRuntime builds an instance's runtime from its own explicit
// configuration, never from Runtime Broker Profile resolution or a change to
// process-wide settings (KUBECONFIG, HOME, cwd, current context).
//
// Kubernetes: with runtime_target.kubeconfig set, that file is the only
// source (a missing, unreadable or malformed file, or a context it does not
// define, refuses the instance; there is no fallback to the default or
// in-cluster configuration). Without it, the process's normal loading rules
// apply (KUBECONFIG, including path lists, then ~/.kube/config, then
// in-cluster when no context is named). The namespace is the explicit one,
// else the runtime's usual chain.
func newFlatInstanceRuntime(_ context.Context, inst config.V1RuntimeBrokerInstanceConfig) (runtime.Runtime, error) {
	if inst.RuntimeTarget == nil {
		return nil, errors.New("runtime_target is required")
	}
	t := inst.RuntimeTarget
	switch t.Type {
	case brokeridentity.TargetTypeDocker:
		dr := runtime.NewDockerRuntime()
		dr.Hardened = t.Hardened
		return dr, nil
	case brokeridentity.TargetTypeKubernetes:
		var client *k8s.Client
		var err error
		if t.Kubeconfig != "" {
			// The explicit file is the only source: no default loading
			// rules and no in-cluster fallback.
			client, err = k8s.NewClientFromKubeconfigFile(t.Kubeconfig, t.Context)
		} else {
			client, err = flatDefaultKubernetesClient("", t.Context)
		}
		if err != nil {
			return nil, err // a configuration error: the file, its parse or its context
		}
		// The instance's own GKE mode and default priority class apply;
		// cross-namespace listing never does (one cluster and namespace).
		rt, err := runtime.NewKubernetesRuntimeFromClient(client, t.KubernetesRuntimeConfig())
		if err != nil {
			// The connection check failed: the cluster cannot be identified.
			return nil, fmt.Errorf("%w: Cannot identify Kubernetes execution scope: the API server is unreachable or the request failed; "+
				"the instance was not activated: %v", brokeridentity.ErrExecutionScopeUnidentified, err)
		}
		return rt, nil
	case brokeridentity.TargetTypeCloudRun:
		// A cloudrun runtime is built only by flatInstanceActivation, after
		// its precondition (P1-P6) passed and from the bytes that check
		// read; never from the credentials path here.
		return nil, errors.New("a cloudrun runtime is built only through the flat activation checks")
	default:
		return nil, fmt.Errorf("runtime target type %q is not supported in this release", inst.RuntimeTarget.Type)
	}
}

// flatScopeProber probes an instance's execution scope for the host and for
// 'scion broker register --instance'; a variable so command tests can stand
// in for the Docker daemon.
var flatScopeProber brokerhost.ScopeProber = probeFlatInstanceScope

// probeFlatInstanceScope probes an instance runtime's execution scope.
func probeFlatInstanceScope(ctx context.Context, inst config.V1RuntimeBrokerInstanceConfig, rt runtime.Runtime) (brokeridentity.ExecutionScope, error) {
	switch r := rt.(type) {
	case *runtime.DockerRuntime:
		return probeDockerExecutionScope(ctx, r.Command)
	case *runtime.KubernetesRuntime:
		return probeKubernetesExecutionScope(ctx, r)
	case flatCloudRunScopeRuntime:
		// Only a cloudrun instance is probed as a Cloud Run scope, whatever
		// runtime it carries (construction is gated the same way:
		// flatInstanceActivation.newRuntime).
		if inst.RuntimeTarget == nil || inst.RuntimeTarget.Type != config.RuntimeTargetTypeCloudRun {
			return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: a Cloud Run runtime on a non-cloudrun instance is not probed", brokeridentity.ErrExecutionScopeUnidentified)
		}
		return probeCloudRunExecutionScope(ctx, inst, r)
	default:
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: no scope probe for runtime %q", brokeridentity.ErrExecutionScopeUnidentified, rt.Name())
	}
}

// probeKubernetesExecutionScope identifies a Kubernetes instance's scope
// with the instance's own client (contract section 5, amendment K3): the
// kube-system Namespace object's UID plus the runtime's resolved namespace;
// the API server is informational. Any failure to identify the cluster
// refuses the instance (ErrExecutionScopeUnidentified); there is no fallback
// identity. Messages never include credentials or kubeconfig contents.
func probeKubernetesExecutionScope(ctx context.Context, rt *runtime.KubernetesRuntime) (brokeridentity.ExecutionScope, error) {
	if rt.Client == nil || rt.Client.Clientset == nil {
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: the Kubernetes runtime has no client", brokeridentity.ErrExecutionScopeUnidentified)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ns, err := rt.Client.Clientset.CoreV1().Namespaces().Get(probeCtx, "kube-system", metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: Cannot identify Kubernetes execution scope: access denied reading Namespace kube-system; "+
			"this flat Runtime Broker instance requires get permission on namespaces/kube-system. "+
			"Ask the cluster operator to grant this read permission; the instance was not activated", brokeridentity.ErrExecutionScopeUnidentified)
	case apierrors.IsNotFound(err):
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: Cannot identify Kubernetes execution scope: the Namespace object kube-system does not exist in this cluster; "+
			"the instance was not activated", brokeridentity.ErrExecutionScopeUnidentified)
	case err != nil:
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: Cannot identify Kubernetes execution scope: reading Namespace kube-system failed (API server unreachable or request failed); "+
			"the instance was not activated: %v", brokeridentity.ErrExecutionScopeUnidentified, err)
	case ns == nil || string(ns.UID) == "":
		return brokeridentity.ExecutionScope{}, fmt.Errorf("%w: Cannot identify Kubernetes execution scope: Namespace kube-system has no UID; the instance was not activated",
			brokeridentity.ErrExecutionScopeUnidentified)
	}
	apiServer := ""
	if rt.Client.Config != nil {
		apiServer = brokeridentity.NormalizeKubernetesAPIServer(rt.Client.Config.Host)
	}
	return brokeridentity.ExecutionScope{
		Type: brokeridentity.TargetTypeKubernetes,
		Kubernetes: &brokeridentity.KubernetesScope{
			ClusterUID: string(ns.UID),
			Namespace:  rt.DefaultNamespace,
			APIServer:  apiServer,
		},
	}, nil
}

// flatColocatedActiveWindow bounds how long a stored online Runtime Broker
// heartbeat is treated as actively owned by another process during co-located
// flat activation (3 × flatColocatedHeartbeatInterval, matching the Hub's
// defaultAffinityFreshness).
const flatColocatedActiveWindow = 90 * time.Second

// reasonColocatedInstanceInUse is the stable refusal reason when a co-located
// flat instance ID is already active in another server process (ptone/scion#7626).
const reasonColocatedInstanceInUse = "instance_in_use"

// colocatedLocksSubdir holds per-instance local process locks and prior-owner
// stamps under globalDir so single-host concurrent starts are refused at once
// while single-host crash restarts recover immediately without waiting out
// flatColocatedActiveWindow.
const colocatedLocksSubdir = "colocated-flat-locks"

// colocatedFlatLocks holds per-instance advisory file locks for the lifetime
// of a running co-located flat host and releases them on shutdown.
type colocatedFlatLocks struct {
	mu    sync.Mutex
	locks []*filelock.Lock
}

func (l *colocatedFlatLocks) add(lk *filelock.Lock) {
	if l == nil || lk == nil {
		return
	}
	l.mu.Lock()
	l.locks = append(l.locks, lk)
	l.mu.Unlock()
}

func (l *colocatedFlatLocks) Start(context.Context) error { return nil }

func (l *colocatedFlatLocks) Stop(context.Context) {
	if l == nil {
		return
	}
	l.mu.Lock()
	held := l.locks
	l.locks = nil
	l.mu.Unlock()
	for _, lk := range held {
		lk.Unlock()
	}
}

// colocatedOwnerStamp records the Hub process instance ID and initial
// registration heartbeat timestamp of the last local co-located process that
// activated an instance under globalDir.
type colocatedOwnerStamp struct {
	hubID         string
	heartbeatNano int64
}

func (o colocatedOwnerStamp) matchesRow(row *store.RuntimeBroker) bool {
	if row == nil || o.hubID == "" {
		return false
	}
	if row.ConnectedHubID != nil && *row.ConnectedHubID != "" {
		return *row.ConnectedHubID == o.hubID
	}
	return o.heartbeatNano != 0 && row.LastHeartbeat.UTC().UnixNano() == o.heartbeatNano
}

func readColocatedOwnerStamp(tr *privatefs.Tree, brokerID string) colocatedOwnerStamp {
	if tr == nil {
		return colocatedOwnerStamp{}
	}
	data, err := tr.ReadPrivate(brokerID+".owner", 1024)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("Failed to read co-located flat owner stamp", logging.AttrBrokerID, brokerID, "error", err)
		}
		return colocatedOwnerStamp{}
	}
	parts := strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)
	stamp := colocatedOwnerStamp{hubID: strings.TrimSpace(parts[0])}
	if len(parts) == 2 {
		if n, parseErr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64); parseErr == nil {
			stamp.heartbeatNano = n
		}
	}
	return stamp
}

func writeColocatedOwnerStamp(tr *privatefs.Tree, brokerID, hubID string, hb time.Time) error {
	if tr == nil || hubID == "" {
		return nil
	}
	payload := []byte(fmt.Sprintf("%s\n%d\n", hubID, hb.UTC().UnixNano()))
	f, _, err := tr.CreateTemp("", "owner-*", privatefs.Private)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = tr.RemoveOpen(f)
		}
		_ = f.Close()
	}()
	if _, err := f.Write(payload); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := tr.RenameOpen(f, brokerID+".owner"); err != nil {
		return err
	}
	renamed = true
	return nil
}

// colocatedFlatActivator activates an instance through the Hub's embedded
// flat registration (R1-R8, bound result required) and the in-memory
// credentials of the co-located control channel.
//
// Co-located flat mode requires at most one live server process per flat
// Runtime Broker instance ID: every activation calls ReplaceBrokerSecret, so
// Activate checks both a local per-instance file lock and the Hub store's
// online heartbeat state before registering or replacing the stored secret
// (ptone/scion#7626).
type colocatedFlatActivator struct {
	hubSrv    *hub.Server
	globalDir string
	locks     *colocatedFlatLocks
	now       func() time.Time
	// reported holds the instance keys whose refusal the embedded
	// registration already reported to the Hub; knownIdentity records the
	// resolved identity of instances that reached Activate so Refused can
	// identify the stored row even when globalDir is unset in tests.
	reportedMu    sync.Mutex
	reported      map[string]bool
	knownIdentity map[string]*brokeridentity.Identity
	// endpoint is the shared listener's base URL. Every flat instance,
	// including a single one, registers <endpoint>/instances/<id>, its
	// instance-qualified route, so its advertised endpoint does not change
	// when siblings are added or removed.
	endpoint    string
	autoProvide bool
	hubEndpoint string
	// allowHostedRolloutTakeover permits a hosted co-located hub pod running a
	// stateless API-backed target (kubernetes or cloudrun, never docker) to
	// supersede an online embedded flat row from a previous pod during a
	// rolling update within flatColocatedActiveWindow. The local advisory file
	// lock still fails closed for same-host concurrent processes.
	allowHostedRolloutTakeover bool
}

func hostedRolloutTakeoverAllowed(allow bool, c brokerhost.Candidate, existing *store.RuntimeBroker) bool {
	if !allow || existing == nil || c.Identity == nil || c.Instance.RuntimeTarget == nil {
		return false
	}
	targetType := c.Instance.RuntimeTarget.Type
	if targetType != brokeridentity.TargetTypeKubernetes && targetType != brokeridentity.TargetTypeCloudRun {
		return false
	}
	if !existing.IsFlat() || existing.RuntimeTarget == nil {
		return false
	}
	if existing.RuntimeTarget.ID != c.Identity.RuntimeTarget.ID || existing.RuntimeTarget.Type != c.Identity.RuntimeTarget.Type {
		return false
	}
	if existing.CreatedBy != "" {
		return false
	}
	return existing.Labels[brokerownership.LabelBrokerRole] == brokerownership.BrokerRoleEmbedded
}

func (a *colocatedFlatActivator) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *colocatedFlatActivator) Activate(ctx context.Context, c brokerhost.Candidate) (act *brokerhost.Activation, retErr error) {
	brokerID := c.Identity.RuntimeBrokerID
	a.reportedMu.Lock()
	if a.knownIdentity == nil {
		a.knownIdentity = map[string]*brokeridentity.Identity{}
	}
	a.knownIdentity[c.Instance.Key] = c.Identity
	a.reportedMu.Unlock()

	var (
		lockTree      *privatefs.Tree
		heldLock      *filelock.Lock
		priorOwner    colocatedOwnerStamp
		localLockFree bool
	)
	if a.globalDir != "" {
		var err error
		lockTree, err = privatefs.OpenTree(filepath.Join(a.globalDir, colocatedLocksSubdir), privatefs.TreeOptions{CreateAnchor: true})
		if err != nil {
			return nil, brokerhost.WithReason("lock_failed",
				fmt.Errorf("flat Runtime Broker instance %q: opening co-located lock directory: %w", c.Instance.Key, err))
		}
		defer func() { _ = lockTree.Close() }()

		lockPath := filepath.Join(lockTree.Anchor(), brokerID+".lock")
		heldLock, err = filelock.Acquire(lockPath, 0o600, 0)
		if err != nil {
			if errors.Is(err, filelock.ErrTimeout) {
				return nil, brokerhost.WithReason(reasonColocatedInstanceInUse,
					fmt.Errorf("flat Runtime Broker instance %q (%s) is already active in another local server process; co-located flat mode allows only one server process per instance ID",
						c.Instance.Key, brokerID))
			}
			return nil, brokerhost.WithReason("lock_failed",
				fmt.Errorf("flat Runtime Broker instance %q: acquiring co-located lock: %w", c.Instance.Key, err))
		}
		defer func() {
			if heldLock != nil {
				heldLock.Unlock()
			}
		}()
		localLockFree = true
		priorOwner = readColocatedOwnerStamp(lockTree, brokerID)
	}

	// Determine before RegisterEmbeddedFlatRuntimeBroker whether this
	// activation may reuse the active DB-backed embedded HMAC secret across
	// hosted HA Hub replicas: true only for hosted stateless API-backed
	// targets (kubernetes or cloudrun) on cold start (where
	// CreateRuntimeBrokerClearingCredentials atomically clears any orphaned
	// credentials) or when the pre-existing row satisfies
	// hostedRolloutTakeoverAllowed (embedded role, matching target, empty
	// CreatedBy). All other paths—including non-hosted, Docker, and any
	// HTTP pre-registered row (CreatedBy != "")—always rotate via
	// ReplaceBrokerSecret.
	reuseEmbeddedSecret := false
	targetType := ""
	if c.Instance.RuntimeTarget != nil {
		targetType = c.Instance.RuntimeTarget.Type
	}
	hostedStatelessTarget := a.allowHostedRolloutTakeover &&
		(targetType == brokeridentity.TargetTypeKubernetes || targetType == brokeridentity.TargetTypeCloudRun)

	// Refuse before RegisterEmbeddedFlatRuntimeBroker or ReplaceBrokerSecret
	// touches the row or rotates an active peer's HMAC secret when another
	// live process holds this instance ID against a shared Hub database.
	if s := a.hubSrv.GetStore(); s != nil {
		existing, err := s.GetRuntimeBroker(ctx, brokerID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, brokerhost.WithReason("registration_failed",
				fmt.Errorf("flat Runtime Broker instance %q: reading stored Runtime Broker: %w", c.Instance.Key, err))
		}
		if existing == nil {
			reuseEmbeddedSecret = hostedStatelessTarget
		} else {
			reuseEmbeddedSecret = hostedRolloutTakeoverAllowed(a.allowHostedRolloutTakeover, c, existing)
		}
		if existing != nil && existing.Status == store.BrokerStatusOnline && !existing.LastHeartbeat.IsZero() {
			age := a.currentTime().Sub(existing.LastHeartbeat)
			if age < flatColocatedActiveWindow {
				thisHubID := a.hubSrv.InstanceID()
				sameHub := thisHubID != "" &&
					((existing.ConnectedHubID != nil && *existing.ConnectedHubID == thisHubID) ||
						priorOwner.hubID == thisHubID)
				deadLocalPrior := localLockFree && priorOwner.matchesRow(existing)
				if !sameHub && !deadLocalPrior {
					if hostedRolloutTakeoverAllowed(a.allowHostedRolloutTakeover, c, existing) {
						prevHubID := ""
						if existing.ConnectedHubID != nil {
							prevHubID = *existing.ConnectedHubID
						}
						slog.Info("Hosted rollout takeover of embedded flat Runtime Broker",
							"instance", c.Instance.Key,
							"broker_id", brokerID,
							"previous_hub_instance_id", prevHubID,
							"new_hub_instance_id", thisHubID,
							"heartbeat_age", age.Truncate(time.Second),
						)
					} else {
						return nil, brokerhost.WithReason(reasonColocatedInstanceInUse,
							fmt.Errorf("flat Runtime Broker instance %q (%s) is already online on another active server process (last heartbeat %s ago); co-located flat mode requires a single server process per instance ID",
								c.Instance.Key, brokerID, age.Truncate(time.Second)))
					}
				}
			}
		}
	}

	// RegisterEmbeddedFlatRuntimeBroker reports its own refusals per
	// instance.
	endpoint := strings.TrimSuffix(a.endpoint, "/") + brokerhost.InstancePrefix(c.Identity.RuntimeBrokerID)
	row, err := a.hubSrv.RegisterEmbeddedFlatRuntimeBroker(ctx, c.Identity, c.Instance, hub.EmbeddedFlatRegistrationOptions{
		Endpoint:         endpoint,
		AutoProvide:      a.autoProvide,
		Capabilities:     flatInstanceCapabilitiesForInstance(c.Runtime, c.Instance),
		WorkspaceStorage: loadBrokerRegistrationWorkspaceStorage(),
		HostIdentity:     hostObservationPtr(detectHostGCPIdentity(ctx)),
	})
	if err != nil {
		a.reportedMu.Lock()
		if a.reported == nil {
			a.reported = map[string]bool{}
		}
		a.reported[c.Instance.Key] = true
		a.reportedMu.Unlock()
		var refusal *hub.RuntimeTargetRefusal
		if errors.As(err, &refusal) {
			return nil, brokerhost.WithReason(refusal.Code, err)
		}
		var ack *brokeridentity.AckError
		if errors.As(err, &ack) {
			return nil, err
		}
		return nil, brokerhost.WithReason("registration_failed", err)
	}
	// Non-hosted, Docker, and non-embedded activations always replace the
	// instance's secret via ReplaceBrokerSecret so any secret saved earlier
	// (for example by an HTTP pre-registration) stops verifying. Hosted
	// co-located stateless embedded activations (kubernetes/cloudrun with
	// hostedRolloutTakeoverAllowed or cold start after
	// CreateRuntimeBrokerClearingCredentials) reuse the active DB-backed
	// secret via EnsureEmbeddedBrokerSecret so concurrent HA Hub replicas
	// stay authenticated without rotating out live siblings. Without a valid
	// secret the instance is not activated.
	authSvc := a.hubSrv.GetBrokerAuthService()
	if authSvc == nil {
		return nil, brokerhost.WithReason("credentials_unavailable",
			fmt.Errorf("flat Runtime Broker instance %q: the Hub's broker authentication service is not available", c.Instance.Key))
	}
	var secretKeyB64 string
	if reuseEmbeddedSecret && row.CreatedBy == "" {
		secretKeyB64, err = authSvc.EnsureEmbeddedBrokerSecret(ctx, row.ID)
	} else {
		secretKeyB64, err = authSvc.ReplaceBrokerSecret(ctx, row.ID)
	}
	if err != nil {
		return nil, brokerhost.WithReason("credentials_failed",
			fmt.Errorf("flat Runtime Broker instance %q: %w", c.Instance.Key, err))
	}
	if err := writeColocatedOwnerStamp(lockTree, row.ID, a.hubSrv.InstanceID(), row.LastHeartbeat); err != nil {
		slog.Warn("Failed to record co-located flat owner stamp", "instance", c.Instance.Key, logging.AttrBrokerID, row.ID, "error", err)
	}
	if a.locks != nil && heldLock != nil {
		a.locks.add(heldLock)
		heldLock = nil
	}
	return &brokerhost.Activation{InMemoryCredentials: &brokercredentials.BrokerCredentials{
		Name:         "local",
		BrokerID:     row.ID,
		SecretKey:    secretKeyB64,
		HubEndpoint:  a.hubEndpoint,
		RegisteredAt: time.Now(),
	}}, nil
}

func (a *colocatedFlatActivator) Refused(inst config.V1RuntimeBrokerInstanceConfig, err error) {
	a.reportedMu.Lock()
	already := a.reported[inst.Key]
	delete(a.reported, inst.Key)
	knownID := a.knownIdentity[inst.Key]
	delete(a.knownIdentity, inst.Key)
	a.reportedMu.Unlock()
	if !already {
		a.hubSrv.EmbeddedFlatInstanceFailed(inst.Key, err)
	}
	a.markRefusedInstanceOffline(inst, knownID, err)
}

// markRefusedInstanceOffline marks a previously registered co-located flat
// Runtime Broker row offline at startup when activation is refused on THIS
// host, unless another live server process currently holds the local instance
// lock or has a fresh foreign-Hub heartbeat (ptone/scion#7820, ptone/scion#7626).
func (a *colocatedFlatActivator) markRefusedInstanceOffline(inst config.V1RuntimeBrokerInstanceConfig, knownID *brokeridentity.Identity, refusalErr error) {
	if a.hubSrv == nil || brokerhost.ReasonCode(refusalErr) == reasonColocatedInstanceInUse {
		return
	}
	id := knownID
	if id == nil && a.globalDir != "" {
		existingID, err := brokeridentity.ReadExisting(brokeridentity.InstanceDir(a.globalDir, inst.Key), inst.Key)
		if err != nil {
			return
		}
		id = existingID
	}
	if id == nil || id.RuntimeBrokerID == "" {
		return
	}
	brokerID := id.RuntimeBrokerID

	var (
		priorOwner    colocatedOwnerStamp
		localLockFree bool
	)
	if a.globalDir != "" {
		lockTree, err := privatefs.OpenTree(filepath.Join(a.globalDir, colocatedLocksSubdir), privatefs.TreeOptions{CreateAnchor: true})
		if err != nil {
			return
		}
		defer func() { _ = lockTree.Close() }()

		lockPath := filepath.Join(lockTree.Anchor(), brokerID+".lock")
		heldLock, err := filelock.Acquire(lockPath, 0o600, 0)
		if err != nil {
			// Another local server process holds the lock (or lock failed):
			// never touch the stored row.
			return
		}
		defer heldLock.Unlock()
		localLockFree = true
		priorOwner = readColocatedOwnerStamp(lockTree, brokerID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s := a.hubSrv.GetStore()
	if s == nil {
		return
	}
	existing, err := s.GetRuntimeBroker(ctx, brokerID)
	if err != nil || existing == nil {
		return
	}
	if existing.Status == store.BrokerStatusOnline && !existing.LastHeartbeat.IsZero() {
		age := a.currentTime().Sub(existing.LastHeartbeat)
		if age < flatColocatedActiveWindow {
			thisHubID := a.hubSrv.InstanceID()
			sameHub := thisHubID != "" &&
				((existing.ConnectedHubID != nil && *existing.ConnectedHubID == thisHubID) ||
					priorOwner.hubID == thisHubID)
			deadLocalPrior := localLockFree && priorOwner.matchesRow(existing)
			if !sameHub && !deadLocalPrior {
				return
			}
		}
	}
	if err := a.hubSrv.MarkEmbeddedFlatRuntimeBrokerOffline(ctx, brokerID); err != nil {
		slog.Warn("Failed to mark refused co-located flat Runtime Broker offline", "instance", inst.Key, logging.AttrBrokerID, brokerID, "error", err)
	}
}

// remoteFlatActivator activates an instance with its instance-scoped
// credentials, each validated by brokerregistration.ValidateActivation on
// every start (carrier (a): the HMAC self-read of the instance's own row).
// Legacy credentials are never read and nothing falls back to them.
type remoteFlatActivator struct {
	globalDir string
	newClient func(*brokercredentials.BrokerCredentials) (hubclient.Client, error)
}

func (a *remoteFlatActivator) Activate(ctx context.Context, c brokerhost.Candidate) (*brokerhost.Activation, error) {
	list, err := brokerregistration.LoadInstanceCredentials(a.globalDir, c.Identity)
	if err != nil {
		return nil, err
	}
	newClient := a.newClient
	if newClient == nil {
		newClient = runtimebroker.HubClientForCredentials
	}
	var validated []brokercredentials.BrokerCredentials
	var errs []error
	for i := range list {
		creds := list[i]
		client, err := newClient(&creds)
		if err != nil {
			errs = append(errs, fmt.Errorf("hub %q: %w", creds.Name, err))
			continue
		}
		if err := brokerregistration.ValidateActivation(ctx, client, c.Identity, &creds); err != nil {
			errs = append(errs, fmt.Errorf("hub %q: %w", creds.Name, err))
			continue
		}
		validated = append(validated, creds)
	}
	if len(validated) == 0 {
		return nil, errors.Join(errs...)
	}
	for _, e := range errs {
		slog.Error("Flat Runtime Broker instance not connected to a Hub whose binding failed validation",
			"instance", c.Instance.Key, logging.AttrBrokerID, c.Identity.RuntimeBrokerID, "error", e)
	}
	return &brokerhost.Activation{RemoteCredentials: validated}, nil
}

func (a *remoteFlatActivator) Refused(config.V1RuntimeBrokerInstanceConfig, error) {}

// flatHostParams are the process-wide inputs of the flat host.
type flatHostParams struct {
	cfg            *config.GlobalConfig
	hubSrv         *hub.Server
	webSrv         *hub.WebServer
	desktopAdapter *desktops.LocalBrokerAdapter
	store          store.Store
	instances      []config.V1RuntimeBrokerInstanceConfig
	hubEndpoint    string
	hubEndpointSrc hubEndpointSource
	settings       *config.Settings
	globalDir      string
	autoProvide    bool
	requestLogger  *slog.Logger
	messageLogger  *slog.Logger
	wg             *sync.WaitGroup
	errCh          chan error
	// shutdownContext bounds the host's shutdown by the broker phase of
	// the process's graceful shutdown (ptone/scion#5054); nil: unbounded
	// beyond the host's own ShutdownTimeout.
	shutdownContext func() (context.Context, context.CancelFunc)
}

// startFlatRuntimeBrokerHost hosts the configured flat instances. A
// configuration error refuses the process; a per-instance refusal leaves
// that instance unactivated and its siblings running.
func startFlatRuntimeBrokerHost(ctx context.Context, p flatHostParams) error {
	cfg := p.cfg
	mode := flatHostMode(cfg, p.store)
	if mode == brokerhost.ModeColocated && p.hubSrv == nil {
		return errors.New("flat Runtime Broker host: co-located mode requires the Hub")
	}

	versionedSettings, _, vsErr := loadServerEffectiveSettings()
	var vsBroker *config.V1BrokerConfig
	if vsErr == nil && versionedSettings != nil && versionedSettings.Server != nil {
		vsBroker = versionedSettings.Server.Broker
	}
	hubEndpointForRH := resolveHubEndpointForBroker(cfg, p.settings)

	rhEndpoint := fmt.Sprintf("http://%s:%d", cfg.RuntimeBroker.Host, cfg.RuntimeBroker.Port)
	if cfg.RuntimeBroker.Host == "0.0.0.0" {
		rhEndpoint = fmt.Sprintf("http://localhost:%d", cfg.RuntimeBroker.Port)
	}
	warnColocatedBrokerEndpointTransport(rhEndpoint)

	// The container Hub endpoint depends on the instance's runtime type, so
	// it is computed per instance (once per type).
	chResByRuntime := map[string]containerHubEndpointResult{}
	containerHub := func(rtName string) containerHubEndpointResult {
		if r, ok := chResByRuntime[rtName]; ok {
			return r
		}
		if rtName == brokeridentity.TargetTypeCloudRun {
			// A flat cloudrun instance's agents get the P5-validated
			// public endpoint only (the same function P5 checks).
			r := flatCloudRunContainerHub(p.hubEndpoint, p.hubEndpointSrc)
			chResByRuntime[rtName] = r
			return r
		}
		r := brokerContainerHubConfig(cfg, brokerContainerHubParams{
			RuntimeName:             rtName,
			BrokerHubEndpoint:       hubEndpointForRH,
			PublicHubEndpoint:       p.hubEndpoint,
			PublicHubEndpointSource: p.hubEndpointSrc,
			HostGatewayProbe:        func() bool { return runtime.DockerSupportsHostGateway(ctx, "") },
		}, log.Printf)
		chResByRuntime[rtName] = r
		return r
	}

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
		_ = reportRemovedStorageOverridesIn(log.Printf, config.GlobalSettingsSource, globalVS)
	}
	if warning := brokerInotifyWarning(hostedMode, brokerAgentsShareHostUser(p.instances, ""), hostlimits.DefaultReader()); warning != "" {
		log.Printf("WARNING: %s", warning)
	}

	var activator brokerhost.Activator
	var colocatedLocks *colocatedFlatLocks
	releaseLocksOnReturn := true
	defer func() {
		if releaseLocksOnReturn {
			colocatedLocks.Stop(context.Background())
		}
	}()
	deterministicSeed := ""
	allowHostedRolloutTakeover := false
	if mode == brokerhost.ModeColocated && hostedMode && p.hubSrv != nil {
		if hubID := strings.TrimSpace(p.hubSrv.HubID()); hubID != "" {
			deterministicSeed = hubID
			allowHostedRolloutTakeover = true
		}
	}

	if mode == brokerhost.ModeColocated {
		colocatedLocks = &colocatedFlatLocks{}
		activator = &colocatedFlatActivator{
			hubSrv:                     p.hubSrv,
			globalDir:                  p.globalDir,
			locks:                      colocatedLocks,
			endpoint:                   rhEndpoint,
			autoProvide:                p.autoProvide,
			hubEndpoint:                hubEndpointForRH,
			allowHostedRolloutTakeover: allowHostedRolloutTakeover,
		}
		keys := make([]string, 0, len(p.instances))
		for _, inst := range p.instances {
			keys = append(keys, inst.Key)
		}
		p.hubSrv.ExpectEmbeddedFlatInstances(keys)
	} else {
		activator = &remoteFlatActivator{globalDir: p.globalDir}
	}

	brokerInitFirewall, err := cfg.RuntimeBroker.InitFirewall.Normalize()
	if err != nil {
		return fmt.Errorf("invalid server.broker.init_firewall: %w", err)
	}
	conduitDeliverRuntimes, err := config.ResolveConduitDeliverRuntimes(cfg.RuntimeBroker.ConduitDeliverRuntimes)
	if err != nil {
		return fmt.Errorf("invalid server.broker.conduit_deliver_runtimes: %w", err)
	}

	shared := flatServerShared{
		cfg:                     cfg,
		mode:                    mode,
		hubEndpoint:             hubEndpointForRH,
		initFirewall:            brokerInitFirewall,
		conduitDeliverRuntimes:  conduitDeliverRuntimes,
		nfs:                     brokerNFS,
		workspaceStorageBackend: workspaceStorageBackend,
		storageLayout:           brokerLayout,
		storageError:            brokerStorageErr,
		workspaceLocks:          runtimebroker.NewWorkspaceLocks(),
		containerHub:            containerHub,
	}
	var hostServices []brokerhost.Service
	desktopSvc := &flatDesktopShutdownService{}
	hostServices = append(hostServices, desktopSvc)
	if colocatedLocks != nil {
		hostServices = append(hostServices, colocatedLocks)
	}
	if brokerNFS != nil && len(brokerNFS.Shares) > 0 {
		shared.nfsMounter = runtimebroker.NewHostNFSMounter(nil, logging.Subsystem("broker.nfs-mount"))
		hostServices = append(hostServices, shared.nfsMounter)
	}
	// The host's caches: one object per cache directory, the file caches
	// partitioned per instance.
	caches, err := runtimebroker.NewSharedCaches(templateCacheDir, templateCacheMax)
	if err != nil {
		return fmt.Errorf("opening the host's broker caches: %w", err)
	}
	shared.sharedCaches = caches
	hostServices = append(hostServices, caches)
	if p.hubSrv != nil {
		shared.colocatedStorage = p.hubSrv.GetStorage()
		shared.colocatedHubID = p.hubSrv.HubID()
		shared.colocatedConduitHost = colocatedConduitHost(p.hubSrv.HubEndpoints())
	}
	buildServer := func(ic brokerhost.InstanceContext) (*runtimebroker.Server, error) {
		rhCfg := flatInstanceServerConfig(shared, ic)
		// A flat instance has no settings-v1 runtime entry: zero record.
		srv := runtimebroker.New(rhCfg, ic.Manager, ic.Runtime, config.RuntimeBuildRecord{})
		if p.requestLogger != nil {
			srv.SetRequestLogger(p.requestLogger)
		}
		if p.messageLogger != nil {
			srv.SetMessageLogger(p.messageLogger)
		}
		if p.hubSrv != nil {
			p.hubSrv.AddSharedDirInUseChecker(func(checkCtx context.Context, projectID, name, sourcePath string) ([]hub.SharedDirAffectedAgent, error) {
				bound, err := srv.CheckSharedDirInUse(checkCtx, projectID, name, sourcePath)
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
		}
		return srv, nil
	}

	// One activation per Prepare: the shared precheck (Precondition, before
	// any runtime is built) and the runtime factory with the cloudrun
	// credential checks, whose principal set follows configuration order.
	activation := newFlatInstanceActivation(flatPrecheckHost{
		mode:           mode,
		layout:         brokerLayout,
		storageErr:     brokerStorageErr,
		hubEndpoint:    p.hubEndpoint,
		hubEndpointSrc: p.hubEndpointSrc,
	})
	host, err := brokerhost.New(brokerhost.Config{
		GlobalDir:                 p.globalDir,
		Instances:                 p.instances,
		Mode:                      mode,
		LegacyIDs:                 legacyRuntimeBrokerIDs(cfg, p.settings, vsBroker, p.globalDir),
		DeterministicIdentitySeed: deterministicSeed,
		Precondition:              activation.precondition,
		NewRuntime:                activation.newRuntime,
		ProbeScope:                flatScopeProber,
		Activator:                 activator,
		BuildServer:               buildServer,
		OwnershipPreflight:        flatOwnershipPreflight,
		OwnershipKeys:             flatOwnershipKeys,
		Services:                  hostServices,
		Listener: brokerhost.ListenerConfig{
			Host:         cfg.RuntimeBroker.Host,
			Port:         cfg.RuntimeBroker.Port,
			ReadTimeout:  cfg.RuntimeBroker.ReadTimeout,
			WriteTimeout: cfg.RuntimeBroker.WriteTimeout,
		},
		ShutdownContext: p.shutdownContext,
	})
	if err != nil {
		return err
	}
	log.Printf("Runtime broker hosting %d flat Runtime Broker instance(s) (%s); the legacy Runtime Broker identity is not hosted by this process",
		len(p.instances), mode)

	installColocatedSettingsOverlay(cfg, p.hubSrv)

	if err := host.Prepare(ctx); err != nil {
		return err
	}
	for _, st := range host.Status() {
		if st.State == brokerhost.StateActive {
			log.Printf("Flat Runtime Broker instance %q activated: Runtime Broker %s (%s), runtime target %s",
				st.Key, st.RuntimeBrokerID, st.Name, st.RuntimeTargetID)
		}
	}
	logFlatCloudRunServiceAccounts(log.Printf, host.Active())

	active := host.Active()
	if mode == brokerhost.ModeColocated && len(active) > 0 {
		activeIDs := make([]string, 0, len(active))
		for _, a := range active {
			if a.Context.Identity != nil && a.Context.Identity.RuntimeBrokerID != "" {
				activeIDs = append(activeIDs, a.Context.Identity.RuntimeBrokerID)
			}
		}
		runLegacyEmbeddedBrokerLinksMigration(ctx, p.store, activeIDs)

		// The Hub's local image checker uses the host's Docker CLI, not
		// whichever instance happened to start last, and only when a Docker
		// instance is active.
		for _, a := range active {
			if _, ok := a.Context.Runtime.(*runtime.DockerRuntime); ok {
				p.hubSrv.SetLocalImageChecker(runtime.NewDockerRuntime())
				break
			}
		}
		for _, a := range active {
			presenter := newFlatColocatedPresenter(p.hubSrv, a.Context.Identity.RuntimeBrokerID, a.Context.Identity.RuntimeTarget.ID,
				a.Context.Instance, time.Now().UnixNano())
			startFlatColocatedHeartbeat(ctx, p.wg, p.store, a.Server, a.Context.Identity.RuntimeBrokerID, a.Context.Instance.Name, presenter)
			registerColocatedFlatSecretRefresh(ctx, p.hubSrv, a.Server, a.Context.Identity.RuntimeBrokerID)
			if p.desktopAdapter != nil && a.Context.Identity != nil && a.Context.Identity.RuntimeBrokerID != "" {
				mgr := registerFlatDesktopBroker(
					p.desktopAdapter,
					a.Context.Identity.RuntimeBrokerID,
					a.Context.Identity.RuntimeTarget.ID,
					a.Context.Instance,
					nil,
				)
				desktopSvc.Add(mgr)
			}
		}
	}

	if p.webSrv != nil {
		p.webSrv.SetBrokerHealthProvider(func(ctx context.Context) interface{} { return flatHostHealth(ctx, host) })
	}

	log.Printf("Starting Runtime Broker API server on %s:%d", cfg.RuntimeBroker.Host, cfg.RuntimeBroker.Port)
	brokerListeners.add(host.Listening())
	releaseLocksOnReturn = false
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		if err := host.Run(ctx); err != nil {
			p.errCh <- fmt.Errorf("runtime broker server error: %w", err)
		}
	}()
	return nil
}

// registerColocatedFlatSecretRefresh subscribes a co-located flat Runtime
// Broker server to broker credential change notifications on hubSrv so that
// explicit secret rotation (POST /api/v1/brokers/{id}/rotate-secret) atomically
// reloads the active DB-backed HMAC secret on every active Hub replica without
// restarting.
func registerColocatedFlatSecretRefresh(ctx context.Context, hubSrv *hub.Server, brokerSrv *runtimebroker.Server, brokerID string) func() {
	if hubSrv == nil || brokerSrv == nil || brokerID == "" {
		return func() {}
	}
	authSvc := hubSrv.GetBrokerAuthService()
	if authSvc == nil {
		return func() {}
	}
	unsub := authSvc.OnBrokerCredentialChanged(brokerID, func() {
		s := hubSrv.GetStore()
		if s == nil {
			return
		}
		readParent := ctx
		if readParent == nil {
			readParent = context.Background()
		}
		readCtx, cancel := context.WithTimeout(readParent, 5*time.Second)
		defer cancel()
		secret, err := s.GetBrokerSecret(readCtx, brokerID)
		if err != nil {
			slog.Warn("Failed to reload co-located flat Runtime Broker secret after credential change",
				logging.AttrBrokerID, brokerID, "error", err)
			return
		}
		if secret == nil || secret.Status != store.BrokerSecretStatusActive || len(secret.SecretKey) == 0 {
			slog.Warn("Skipping co-located flat Runtime Broker secret refresh: stored secret is not active",
				logging.AttrBrokerID, brokerID)
			return
		}
		if !secret.ExpiresAt.IsZero() && time.Now().After(secret.ExpiresAt) {
			slog.Warn("Skipping co-located flat Runtime Broker secret refresh: stored secret is expired",
				logging.AttrBrokerID, brokerID)
			return
		}
		if err := brokerSrv.UpdateLocalBrokerSecret(base64.StdEncoding.EncodeToString(secret.SecretKey)); err != nil {
			slog.Warn("Failed to apply refreshed co-located flat Runtime Broker secret",
				logging.AttrBrokerID, brokerID, "error", err)
			return
		}
		slog.Info("Refreshed co-located flat Runtime Broker HMAC secret", logging.AttrBrokerID, brokerID)
	})
	if ctx != nil {
		go func() {
			<-ctx.Done()
			unsub()
		}()
	}
	return unsub
}

// flatOwnershipPreflight is the pass-1 ownership check of a flat instance
// (ptone/scion#3274): before any Hub activation it reads every scion agent
// object on the instance's scope and refuses when any carries no owner
// label (an unlabeled object belongs to no instance, even for a single
// instance; an operator drains or recreates such agents through the version
// that created them), when the scope cannot be read completely, or when the
// instance's ownership records and slug index contradict each other. Labels
// naming another instance are that instance's and do not refuse this one.
func flatOwnershipPreflight(ctx context.Context, c brokerhost.Candidate) error {
	objects, err := c.Runtime.List(ctx, map[string]string{"scion.agent": "true"})
	if err != nil {
		return fmt.Errorf("cannot read the execution scope to establish ownership: %w", err)
	}
	dir, err := candidateStateDir(c)
	if err != nil {
		return err
	}
	records := runtimebroker.NewOwnershipStore(dir, c.Identity.RuntimeBrokerID)
	// Labels are read under the keys the runtime stores them under (Cloud
	// Run rewrites label keys), so an owned object is never read as
	// unlabeled.
	label := func(o api.AgentInfo, key string) string { return o.Labels[runtime.LabelKey(c.Runtime, key)] }
	_, cloudRun := c.Runtime.(*runtime.CloudRunRuntime)
	var unresolved, unlabeledCloudRun []string
	for _, o := range objects {
		switch owner := label(o, api.LabelRuntimeBrokerID); owner {
		case "":
			if cloudRun {
				// Named by the Cloud Run instance name only.
				unlabeledCloudRun = append(unlabeledCloudRun, o.ContainerID)
				continue
			}
			// below: unattributable
		case c.Identity.RuntimeBrokerID:
			// This instance's object: make sure its record exists
			// (reconstruction needs the complete project, agent, run and
			// object identity; anything less is unresolved).
			if err := records.Reconstruct(o, c.Runtime); err != nil {
				unresolved = append(unresolved, fmt.Sprintf("%s (%v)", formatUnresolvedObject(o, ""), err))
			}
			continue
		default:
			continue // another instance's object
		}
		unresolved = append(unresolved, formatUnresolvedObject(o, label(o, "scion.project_id")))
	}
	if len(unlabeledCloudRun) > 0 {
		// Amendment P5-CR, CR6 (the drain step): unlabeled agent instances (for
		// example created by a legacy Cloud Run Runtime Broker, of this Hub
		// or another) block the scope until drained. Instance names only:
		// never paths, credentials or the project number.
		sort.Strings(unlabeledCloudRun)
		return flatCloudRunUnlabeledError(unlabeledCloudRun)
	}
	if len(unresolved) > 0 {
		sort.Strings(unresolved)
		return fmt.Errorf("%d agent object(s) on this execution scope have unresolved ownership (no owner label, or labels too incomplete to reconstruct the record): %s; "+
			"before activating this flat instance, stop and remove these legacy agent container(s) (or delete/drain them via the legacy Runtime Broker, e.g. 'scion agent reincarnate --broker <target>'), "+
			"or revert server.broker.instances and run 'scion runtime-broker convert --plan' to convert in order",
			len(unresolved), formatUnresolvedList(unresolved, 10))
	}
	// Per-launch child objects carrying this instance's owner label are
	// recovered on their own (a crash after a child was created but before
	// its handle was recorded, with or without a main object). A listing
	// failure refuses: it is never read as absence.
	if lister, ok := c.Runtime.(runtime.OwnedResourceLister); ok {
		children, err := lister.ListOwnedResources(ctx, c.Identity.RuntimeBrokerID)
		if err != nil {
			return fmt.Errorf("cannot read this instance's child objects to establish ownership: %w", err)
		}
		var unresolvedChildren []string
		for _, ch := range children {
			if err := records.ReconstructChild(ch.Labels, ch.Handle); err != nil {
				unresolvedChildren = append(unresolvedChildren, fmt.Sprintf("%s %s/%s (%v)", ch.Handle.Kind, ch.Handle.Namespace, ch.Handle.Name, err))
			}
		}
		if len(unresolvedChildren) > 0 {
			sort.Strings(unresolvedChildren)
			return fmt.Errorf("%d child object(s) of this instance have unresolved ownership: %s; drain or recreate them through the Runtime Broker that created them before activating this instance",
				len(unresolvedChildren), strings.Join(unresolvedChildren, ", "))
		}
	}
	// The listing above was complete (a failed read refused before this),
	// so recorded main objects it does not show are confirmed gone; other
	// recorded objects are confirmed gone only by the runtime's exact
	// absence check, and what that allows is finished.
	var absent func(api.ResourceHandle) (bool, error)
	if checker, ok := c.Runtime.(runtime.ResourceAbsenceChecker); ok {
		absent = func(h api.ResourceHandle) (bool, error) { return checker.ResourceAbsent(ctx, h) }
	}
	if _, err := records.ReconcileAbsent(objects, absent, slog.Warn); err != nil {
		return fmt.Errorf("ownership records cannot be reconciled with the execution scope: %w", err)
	}
	// Records of creates that failed before their agent existed, older
	// builds' included, are retired when their files are proven absent
	// (ptone/scion#5768).
	targetType := ""
	if c.Instance.RuntimeTarget != nil {
		targetType = c.Instance.RuntimeTarget.Type
	}
	if _, err := records.RetireAbandonedRecords(runtimebroker.OwnershipFilesProof(targetType), slog.Warn); err != nil {
		return fmt.Errorf("ownership records of failed creates cannot be retired: %w", err)
	}
	problems, err := records.RepairSlugIndex()
	if err != nil {
		return fmt.Errorf("ownership records cannot be read: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("ownership records are inconsistent: %s", strings.Join(problems, "; "))
	}
	return nil
}

// formatUnresolvedObject formats an agent object for ownership_unresolved
// diagnostics with its project/name and short container ID when present.
func formatUnresolvedObject(o api.AgentInfo, projectID string) string {
	name := o.Name
	if projectID != "" && name != "" {
		name = projectID + "/" + name
	} else if name == "" && projectID != "" {
		name = projectID
	}
	cid := o.ContainerID
	if len(cid) > 12 {
		cid = cid[:12]
	}
	switch {
	case name != "" && cid != "":
		return fmt.Sprintf("%s [%s]", name, cid)
	case name != "":
		return name
	case cid != "":
		return cid
	default:
		return "<unnamed>"
	}
}

// formatUnresolvedList joins up to limit unresolved object descriptions and
// appends a "(+N more)" suffix when the slice is truncated.
func formatUnresolvedList(items []string, limit int) string {
	if limit <= 0 || len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:limit], ", "), len(items)-limit)
}

// flatOwnershipKeys returns a flat instance's live ownership keys (its
// records after the preflight reconstructed any missing ones), which the
// host compares across instances: a key two instances claim is conflicting
// and both refuse operations on it.
func flatOwnershipKeys(_ context.Context, c brokerhost.Candidate) ([]string, error) {
	dir, err := candidateStateDir(c)
	if err != nil {
		return nil, err
	}
	return runtimebroker.NewOwnershipStore(dir, c.Identity.RuntimeBrokerID).LiveKeys()
}

// candidateStateDir is the state root the host resolved for the candidate
// (the same directory its server uses), or DefaultStateDir of its Runtime
// Broker ID when called without a host.
func candidateStateDir(c brokerhost.Candidate) (string, error) {
	if c.StateDir != "" {
		return c.StateDir, nil
	}
	return runtimebroker.DefaultStateDir(c.Identity.RuntimeBrokerID)
}

// flatServerShared are the process-wide inputs of every flat instance's
// Runtime Broker server configuration.
type flatServerShared struct {
	cfg                     *config.GlobalConfig
	mode                    brokerhost.Mode
	hubEndpoint             string
	conduitDeliverRuntimes  []string
	nfs                     *config.V1NFSConfig
	workspaceStorageBackend string
	storageLayout           projectfs.Layout
	storageError            error
	// workspaceLocks is the one process-wide workspace lock service every
	// instance shares.
	workspaceLocks *runtimebroker.WorkspaceLocks
	// nfsMounter is the host's single NFS mount owner (nil without NFS).
	nfsMounter *runtimebroker.HostNFSMounter
	// sharedCaches are the host's caches, one object per directory.
	sharedCaches *runtimebroker.SharedCaches
	// containerHub resolves an instance runtime's container Hub settings
	// (nil: none).
	containerHub func(rtName string) containerHubEndpointResult
	// colocatedStorage is the co-located Hub's storage (nil without one);
	// only a co-located (in-memory credentials) instance uses it.
	colocatedStorage storage.Storage
	// colocatedHubID is the co-located Hub's instance ID (empty without one).
	colocatedHubID string
	// colocatedConduitHost is the co-located Hub's Public/Operator HTTP Host
	// value for loopback Conduit WebSocket dials (empty without one).
	colocatedConduitHost string
	// initFirewall is the broker operator's normalized egress firewall policy.
	initFirewall firewallpolicy.Policy
}

// flatInstanceServerConfig is one activated flat instance's Runtime Broker
// server configuration (without the container Hub endpoint and co-located
// storage, which the caller adds). Co-located instances are HubInProcess
// with in-memory credentials; remote instances carry their validated
// instance credentials, which also enable the Hub integration, control
// channel and heartbeat. With more than one instance configured (never the
// active count), every instance's NFS reconciler is verify-only.
func flatInstanceServerConfig(sh flatServerShared, ic brokerhost.InstanceContext) runtimebroker.ServerConfig {
	cfg := sh.cfg
	remote := len(ic.Activation.RemoteCredentials) > 0
	hubOn := sh.hubEndpoint != "" || remote
	rhCfg := runtimebroker.ServerConfig{
		Port:                          cfg.RuntimeBroker.Port,
		Host:                          cfg.RuntimeBroker.Host,
		ReadTimeout:                   cfg.RuntimeBroker.ReadTimeout,
		WriteTimeout:                  cfg.RuntimeBroker.WriteTimeout,
		HubEndpoint:                   sh.hubEndpoint,
		BrokerID:                      ic.Identity.RuntimeBrokerID,
		StateDir:                      ic.StateDir,
		BrokerName:                    ic.Instance.Name,
		CORSEnabled:                   cfg.RuntimeBroker.CORSEnabled,
		CORSAllowedOrigins:            cfg.RuntimeBroker.CORSAllowedOrigins,
		CORSAllowedMethods:            cfg.RuntimeBroker.CORSAllowedMethods,
		CORSAllowedHeaders:            cfg.RuntimeBroker.CORSAllowedHeaders,
		CORSMaxAge:                    cfg.RuntimeBroker.CORSMaxAge,
		AllowContainerScriptHarnesses: cfg.RuntimeBroker.AllowContainerScriptHarnesses,
		InitFirewall:                  sh.initFirewall,
		ConduitDeliverRuntimes:        sh.conduitDeliverRuntimes,
		NFSConfig:                     sh.nfs,
		StorageBucket:                 brokerStorageBucket(cfg.Storage),
		WorkspaceStorageBackend:       sh.workspaceStorageBackend,
		StorageLayout:                 sh.storageLayout,
		StorageError:                  sh.storageError,
		WorkspaceLocks:                sh.workspaceLocks,
		Debug:                         enableDebug,
		SlowRequestThreshold:          cfg.SlowRequestThreshold,

		HubEnabled:           hubOn,
		TemplateCacheDir:     templateCacheDir,
		TemplateCacheMaxSize: templateCacheMax,
		AppCacheMaxSize:      sh.cfg.RuntimeBroker.AppCacheMaxBytes,

		ControlChannelEnabled: hubOn,
		HeartbeatEnabled:      hubOn,

		InMemoryCredentials:  ic.Activation.InMemoryCredentials,
		BrokerAuthEnabled:    true,
		BrokerAuthStrictMode: true,

		FlatInstance: &runtimebroker.FlatInstanceConfig{
			Identity:          ic.Identity,
			Instance:          ic.Instance,
			HubInProcess:      sh.mode == brokerhost.ModeColocated,
			RemoteCredentials: ic.Activation.RemoteCredentials,

			ConflictingOwnershipKeys: ic.ConflictingKeys,
		},
	}
	if sh.containerHub != nil && ic.Runtime != nil {
		sh.containerHub(ic.Runtime.Name()).applyTo(&rhCfg)
	}
	if ic.Activation.InMemoryCredentials != nil {
		if sh.colocatedStorage != nil {
			rhCfg.ColocatedStorage = sh.colocatedStorage
			rhCfg.ColocatedHubID = sh.colocatedHubID
		}
		rhCfg.ColocatedConduitHost = sh.colocatedConduitHost
	}
	// The host's single NFS mount owner: host-bind instances
	// register with it instead of mounting themselves.
	rhCfg.NFSHostMounter = sh.nfsMounter
	rhCfg.SharedCaches = sh.sharedCaches
	return rhCfg
}

// flatHostHealth is the broker health the Hub's public /healthz shows for a
// flat host: the single configured instance's own health while it is
// active, otherwise readiness plus each instance's state and reason code
// (never the refusal text, which stays in the logs).
func flatHostHealth(ctx context.Context, host *brokerhost.Host) interface{} {
	if !host.MultiInstance() {
		if a := host.Active(); len(a) == 1 {
			return a[0].Server.GetHealthInfo(ctx)
		}
	}
	return map[string]interface{}{"ready": host.Ready(), "instances": host.Status()}
}

// colocatedSettingsOverlayEnabled reports whether a co-located broker reads
// the Hub's stored runtimes, profiles, harness_configs and image_registry
// through the global settings overlay: true for every DB-backed Hub, SQLite
// or Postgres (ptone/scion#3906). The driver list must track the store-open
// driver switch in initStore (server_foreground.go): a driver added there
// and not here would silently get no overlay.
func colocatedSettingsOverlayEnabled(cfg *config.GlobalConfig, hubSrv *hub.Server) bool {
	if hubSrv == nil || cfg == nil {
		return false
	}
	switch cfg.Database.Driver {
	case "sqlite", "postgres":
		return true
	}
	return false
}

// installColocatedSettingsOverlay installs the global settings overlay for a
// co-located DB-backed Hub, so that the broker's config.LoadEffectiveSettings
// calls pick up the stored runtimes, profiles, harness_configs and the hub's
// image_registry layers instead of only the settings file. It seeds
// the overlay from the current operational settings snapshot so stored
// values apply from the first dispatch; later changes arrive through
// hub.ApplySnapshot. Flat instances never read profiles or runtimes from it.
// It reports whether the overlay was installed.
func installColocatedSettingsOverlay(cfg *config.GlobalConfig, hubSrv *hub.Server) bool {
	if !colocatedSettingsOverlayEnabled(cfg, hubSrv) {
		return false
	}
	overlay := config.NewSettingsOverlay()
	config.SetGlobalSettingsOverlay(overlay)
	if ops := hubSrv.GetOperationalSettings(); ops != nil {
		snap := ops.Snapshot()
		// The stored runtimes and profiles, with their Kubernetes placement
		// findings, so invalid stored placement refuses Kubernetes starts
		// from the first dispatch (the startup ApplySnapshot ran before
		// this install). A concurrent apply of a newer snapshot can be
		// overwritten by this one until the next settings change, as for the
		// maps before; maps and findings stay one snapshot, so it never
		// fails open. The seed does not take the Hub's settings apply lock,
		// which is unexported Hub state that only a new Hub API could
		// expose.
		hub.UpdateSettingsOverlay(overlay, snap)
		// Removed storage overrides in the stored runtimes and profiles are
		// reported, not refused: they are fixed through the admin settings
		// API, which needs a running hub (ptone/scion#6371).
		_ = reportRemovedStorageOverrides(log.Printf, config.HubStoredSettingsSource, snap.Runtimes, snap.Profiles, nil)
		// The startup ApplySnapshot ran before this install, so the
		// image_registry layers are fed here too (ptone/scion#3916).
		overlay.UpdateImageRegistryInputs(ops.ImageRegistryHubInputs())
		log.Printf("Settings overlay installed for co-located broker (runtimes=%d, profiles=%d, harness_configs=%d)",
			len(snap.Runtimes), len(snap.Profiles), len(snap.HarnessConfigs))
	} else {
		log.Printf("Settings overlay installed for co-located broker (operational settings not yet available)")
	}
	return true
}

// enableColocatedProfileReferences enables built-in profile retention on the
// installed settings overlay for the legacy co-located broker
// (ptone/scion#5113): it counts the references the broker's agents and
// projects hold (or, if that fails, retains conservatively), and loads the
// settings once so the retention WARN appears at startup. A no-op when no
// overlay is installed or no legacy co-located broker is registered (a flat
// host, or a failed registration): the overlay then behaves as before.
func enableColocatedProfileReferences(ctx context.Context, hubSrv *hub.Server) {
	overlay := config.GetGlobalSettingsOverlay()
	if overlay == nil || hubSrv == nil {
		return
	}
	brokerID := hubSrv.LegacyColocatedBrokerID()
	if brokerID == "" {
		return
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		log.Printf("Built-in profile retention not enabled: the global settings directory cannot be resolved: %v", err)
		return
	}
	hubSrv.EnableProfileReferences(ctx, overlay, brokerID, globalDir)
	_, _, _ = config.LoadEffectiveSettings(globalDir)
}

// flatColocatedPresenter publishes a co-located flat instance's FC4-a
// presentation (contract-appendix-p3.md FC4-a, ptone/scion#3282). A co-located
// connection sends no HTTP heartbeat, so the internal heartbeat loop
// publishes it through the Hub's one writer,
// hub.Server.ApplyRuntimeTargetPresentation (write rules 2-4 and the
// Hub-computed hash; rule 1, broker credentials on the request, does not
// apply to this in-process caller). The presentation is computed once, the
// epoch is fixed for the process life and the sequence grows per tick, as
// on the HTTP path.
type flatColocatedPresenter struct {
	hub          *hub.Server
	brokerID     string
	targetID     string
	presentation api.RuntimeTargetPresentation
	epoch        int64
	seq          int64
}

// newFlatColocatedPresenter returns the presenter for one co-located flat
// instance, or nil without a Hub.
func newFlatColocatedPresenter(hubSrv *hub.Server, brokerID, targetID string, inst config.V1RuntimeBrokerInstanceConfig, epoch int64) *flatColocatedPresenter {
	if hubSrv == nil {
		return nil
	}
	return &flatColocatedPresenter{
		hub:          hubSrv,
		brokerID:     brokerID,
		targetID:     targetID,
		presentation: config.PresentInstance(inst).API(),
		epoch:        epoch,
	}
}

// publish sends the presentation with the next sequence. It is called from
// one goroutine only (the instance's heartbeat loop).
func (p *flatColocatedPresenter) publish(ctx context.Context, now time.Time) (hub.PresentationResult, error) {
	p.seq++
	pres := p.presentation
	return p.hub.ApplyRuntimeTargetPresentation(ctx, p.brokerID, p.targetID, &pres, p.epoch, p.seq, now)
}

// flatColocatedHeartbeatInterval is the co-located internal heartbeat
// period. Tests shorten it.
var flatColocatedHeartbeatInterval = 30 * time.Second

// controlChannelState reports whether an instance's control channel is up
// (*runtimebroker.Server).
type controlChannelState interface {
	IsControlChannelConnected() bool
}

// startFlatColocatedHeartbeat runs the co-located internal heartbeat for one
// active instance: every flatColocatedHeartbeatInterval it writes the
// instance's status from its own control channel state, then publishes its
// presentation (presenter, when not nil).
func startFlatColocatedHeartbeat(ctx context.Context, wg *sync.WaitGroup, s store.Store, srv controlChannelState, brokerID, brokerName string, presenter *flatColocatedPresenter) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(flatColocatedHeartbeatInterval)
		defer ticker.Stop()
		prevOnline := srv.IsControlChannelConnected()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				ccUp := srv.IsControlChannelConnected()
				status := store.BrokerStatusOnline
				if !ccUp {
					status = store.BrokerStatusOffline
				}
				if ccUp != prevOnline {
					log.Printf("Co-located heartbeat: control channel %s for flat Runtime Broker %s (%s)",
						map[bool]string{true: "restored", false: "down"}[ccUp], brokerName, brokerID)
					prevOnline = ccUp
				}
				if err := s.UpdateRuntimeBrokerHeartbeat(ctx, brokerID, status); err != nil {
					log.Printf("Warning: failed to update internal heartbeat for %s: %v", brokerName, err)
				}
				if presenter != nil {
					if _, err := presenter.publish(ctx, time.Now()); err != nil {
						log.Printf("Warning: failed to publish the runtime target presentation for %s: %v", brokerName, err)
					}
				}
			}
		}
	}()
}

// hostObservationPtr returns the detection's observation for
// EmbeddedFlatRegistrationOptions.HostIdentity.
func hostObservationPtr(d hostDetection) *store.HostIdentityObservation {
	obs := d.Observation()
	return &obs
}
