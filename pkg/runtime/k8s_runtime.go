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

package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/k8s"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/stagedsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/termresize"
	"github.com/google/uuid"
	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

type KubernetesRuntime struct {
	Client            *k8s.Client
	DefaultNamespace  string
	GKEMode           bool     // Enables GKE-specific features (SecretProviderClass CSI, GCS FUSE)
	GKEAutoDetected   bool     // True when GKE was auto-detected (enables Autopilot tolerance only)
	ListAllNamespaces bool     // When true, List() queries all namespaces for scion pods
	AllowedNamespaces []string // Opt-in additional namespaces permitted for per-agent/label namespace overrides

	// execReadyClock supplies the time source and sleep function used by
	// waitForExecReady's backoff loop. It defaults to real time via
	// NewKubernetesRuntime; tests override it to drive the retry/backoff/cap
	// logic deterministically without a real sleep.
	execReadyClock execReadyClock

	// execProbe is the readiness probe waitForExecReady runs on each
	// attempt. Nil (the default from NewKubernetesRuntime) means "exec a
	// cheap no-op command via execInPod"; tests replace it with a func that
	// blocks on its ctx argument to exercise the per-probe timeout without a
	// real exec transport.
	execProbe execProbeFunc

	// podReadyPollInterval and podReadyTimeout, when non-zero, replace
	// waitForPodReady's 2s poll interval and 10 min budget. Zero (the
	// default from NewKubernetesRuntime) keeps the defaults; tests shorten
	// them so a scripted pod-status sequence runs quickly.
	podReadyPollInterval time.Duration
	podReadyTimeout      time.Duration

	// podExec, when set, replaces execInPod's exec transport. Tests use it
	// to record the in-pod commands Run issues without a real API server.
	podExec func(ctx context.Context, namespace, podName string, cmd []string) (string, error)

	// podExecWithStdin, when set, replaces execInPodWithStdin's exec transport.
	// When nil and podExec is set, execInPodWithStdin falls back to podExec so
	// existing tests that only mock podExec continue to work.
	podExecWithStdin func(ctx context.Context, namespace, podName string, cmd []string, stdin []byte) (string, error)

	// newExecExecutor, when set, replaces remotecommand.NewSPDYExecutor in
	// execWithOptionalStdin. Tests use it to drive stdout/stderr streams and
	// exit errors without standing up a SPDY API server.
	newExecExecutor func(config *rest.Config, method string, url *url.URL) (remotecommand.Executor, error)

	// homeSync, when set, replaces the home directory copy Run performs
	// (syncToPod). Tests use it to observe the order of the start steps.
	homeSync func(ctx context.Context, namespace, podName, sourcePath, destPath string, excludes []string) error

	// syncTransfer, when set, replaces the broker-to-pod copies Sync and the
	// start's workspace sync perform. Tests use it to observe which paths
	// they transfer, and what they leave out.
	syncTransfer func(ctx context.Context, namespace, podName, src, dest string, excludes []string) error

	// nowFn and sinceFn, when set, replace time.Now and time.Since for the
	// per-run object sweep and the start's verify trigger (see
	// k8s_run_names.go). Tests use them to cross the age boundaries.
	nowFn   func() time.Time
	sinceFn func(time.Time) time.Duration

	// PriorityClassName is the runtime-level default spec.priorityClassName
	// applied to agent pods (settings runtimes.<name>.priority_class_name).
	// An explicit per-template/agent kubernetes.priorityClassName overrides
	// this in buildPod. Empty means no priority class is set (today's
	// behaviour).
	PriorityClassName string

	// HomeStorageBackend records the configured home storage backend for
	// broker capability checks (e.g. HomeStorageNFS). Plain pods leave it
	// empty or "local". Populated by NewKubernetesRuntimeFromClient (covering
	// both GetRuntime and flat-host construction) from global settings via
	// config.VersionedSettings.ResolveHomeStorage; Kubernetes ResolveDirs also
	// requires an NFS workspace mount for broker-local home resolution.
	HomeStorageBackend string

	// podTrack remembers the agent pods List() and Run() have seen, so a
	// pod removed by a preemption or eviction before any List() observed
	// it as terminal is still reported with that reason (see
	// k8s_pod_tombstones.go).
	podTrack podTracker

	// claimReadFallbackLogged and claimEventsFallbackLogged make the claim
	// check before the pod (verifyPodClaims) log only once per runtime
	// that it cannot read claims, or events, and so checks less.
	claimReadFallbackLogged   atomic.Bool
	claimEventsFallbackLogged atomic.Bool

	// mountFailGrace and mountEventReadInterval, when non-zero, replace
	// the mount check's 60s grace and 10s Events read interval (see
	// k8s_mount_check.go). Tests shorten them.
	mountFailGrace         time.Duration
	mountEventReadInterval time.Duration

	// mountEventsFallbackLogged makes the mount check of
	// waitForPodReady log only once per runtime that it cannot read
	// events, and so waits as it would without the check.
	mountEventsFallbackLogged atomic.Bool

	// volumeHealthInterval and volumeHealthProbeTimeout, when non-zero,
	// replace the NFS volume health check's 5s interval between checks and
	// its 10s bound on each exec (see k8s_volume_health.go). Tests shorten
	// them.
	volumeHealthInterval     time.Duration
	volumeHealthProbeTimeout time.Duration

	// gcpMetadataBaseURL, gcpMetadataClient, gcpMetadataClientObserver, and
	// gcpMetadataTimeout override or inspect the GCE metadata server probe in
	// checkDoctorGCPIdentity (see k8s_doctor_gcp_identity.go). Zero values use
	// the default link-local endpoint with a bounded, no-proxy HTTP client;
	// tests inject a fake metadata server or observe the constructed client.
	gcpMetadataBaseURL        string
	gcpMetadataClient         *http.Client
	gcpMetadataClientObserver func(*http.Client)
	gcpMetadataTimeout        time.Duration
}

// agentContainerName is the name of the primary scion agent container in
// every pod we create. It must be specified on every PodExec call so that
// admission-controller-injected sidecars (Istio, Linkerd, Dynatrace, etc.)
// do not cause the API server to reject the exec request with an
// "a container name must be specified" error.
const agentContainerName = "agent"

// k8sMetadataModeLabel is the pod label recording the resolved metadata mode
// on Kubernetes ("block" or "passthrough", where "passthrough" includes
// Workload Identity assign pods because the Runtime Broker rewrites assign to
// passthrough before emitting SCION_METADATA_MODE). Cluster NetworkPolicy
// objects can select on scion.metadata-mode=block without affecting
// passthrough or assign pods.
const k8sMetadataModeLabel = "scion.metadata-mode"

// k8sMetadataModeLabelValue returns the canonical Kubernetes metadata mode for
// the pod label ("block" or "passthrough"), or "" when none is configured.
// KubernetesBlockIdentity takes precedence over env entries, and only those
// canonical mode names are accepted so arbitrary values never become
// Kubernetes label values.
func k8sMetadataModeLabelValue(config RunConfig) string {
	if config.KubernetesBlockIdentity {
		return "block"
	}
	var mode string
	for _, e := range config.Env {
		if k, v, ok := strings.Cut(e, "="); ok && k == "SCION_METADATA_MODE" {
			mode = v
		}
	}
	switch mode {
	case "block", "passthrough":
		return mode
	default:
		return ""
	}
}

var serviceAccountNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func NewKubernetesRuntime(client *k8s.Client) *KubernetesRuntime {
	return &KubernetesRuntime{
		Client:           client,
		DefaultNamespace: defaultKubernetesNamespace(),
		execReadyClock:   realExecReadyClock(),
	}
}

// DefaultKubernetesNamespace returns the namespace a Kubernetes runtime
// resolves to when a profile sets no explicit namespace: the same
// cheap, local-only chain NewKubernetesRuntime uses (SCION_K8S_NAMESPACE,
// POD_NAMESPACE, the in-cluster service account file, else "default").
// Exported so callers that need this fallback without constructing a runtime
// — e.g. runtimebroker comparing an unresolved profile's effective namespace
// against the broker's own default before deciding whether to fully resolve
// it — don't have to duplicate the chain.
func DefaultKubernetesNamespace() string {
	return defaultKubernetesNamespace()
}

func defaultKubernetesNamespace() string {
	for _, envKey := range []string{"SCION_K8S_NAMESPACE", "POD_NAMESPACE"} {
		if ns := strings.TrimSpace(os.Getenv(envKey)); ns != "" {
			return ns
		}
	}

	if data, err := os.ReadFile(serviceAccountNamespacePath); err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			return ns
		}
	}

	return "default"
}

// isGKEScheduling returns true when GKE Autopilot scheduling tolerance
// should be applied — either via explicit GKEMode or auto-detection.
func (r *KubernetesRuntime) isGKEScheduling() bool {
	return r.GKEMode || r.GKEAutoDetected
}

func (r *KubernetesRuntime) Name() string {
	return "kubernetes"
}

// CopiesAgentHome implements CopiedAgentHomeRuntime. The pod never mounts the
// host's agent home: Run fills the pod home (local or on the NFS export) by
// exec-based sync from RunConfig.HomeDir, and the harness starts only after
// the startup-gate touch, the last step of Run.
func (r *KubernetesRuntime) CopiesAgentHome() bool {
	return true
}

// HomeReadableByBroker implements BrokerReadableHomeRuntime: Kubernetes agent
// homes are readable by the broker only when HomeStorageBackend is
// HomeStorageNFS (the broker then also verifies the NFS share is mounted).
func (r *KubernetesRuntime) HomeReadableByBroker() bool {
	return r != nil && r.HomeStorageBackend == HomeStorageNFS
}

var _ BrokerReadableHomeRuntime = (*KubernetesRuntime)(nil)

func (r *KubernetesRuntime) ExecUser() string {
	return "scion"
}

// resolveNamespace determines the authoritative namespace for a pod across
// managedNamespaces() (DefaultNamespace plus any AllowedNamespaces), or across
// all namespaces when ListAllNamespaces is enabled. It returns pod.Namespace
// directly (never trusting pod annotations), fails closed if the same bare pod
// name matches pods in more than one namespace, and returns cluster-wide list
// errors rather than falling back silently. Falls back to
// effectiveDefaultNamespace() when no matching pod is found.
func (r *KubernetesRuntime) resolveNamespace(ctx context.Context, podName string) (string, error) {
	defaultNS := r.effectiveDefaultNamespace()
	var matches []string
	seen := make(map[string]struct{})
	recordMatch := func(ns string) {
		if ns == "" {
			return
		}
		if _, dup := seen[ns]; dup {
			return
		}
		seen[ns] = struct{}{}
		matches = append(matches, ns)
	}

	if r.ListAllNamespaces {
		// Search across all namespaces in a single cluster-wide list call.
		// Project-scoped pods have Name="<project>--<agent>" while their
		// scion.name label holds only the bare slug "<agent>", so select by
		// scion.name label presence and metadata.name field selector.
		pods, err := r.Client.Clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{
			LabelSelector: "scion.name",
			FieldSelector: fields.OneTermEqualSelector("metadata.name", podName).String(),
		})
		if err != nil {
			return "", fmt.Errorf("listing pods across namespaces to resolve %q: %w", podName, err)
		}
		for _, p := range pods.Items {
			if p.Name == podName {
				recordMatch(p.Namespace)
			}
		}
	} else {
		for _, ns := range r.managedNamespaces() {
			pod, err := r.Client.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
			if err == nil {
				podNS := pod.Namespace
				if podNS == "" {
					podNS = ns
				}
				recordMatch(podNS)
			}
		}
	}

	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous pod name %q found in multiple namespaces (%s); specify namespace/pod", podName, strings.Join(matches, ", "))
	}

	return defaultNS, nil
}

// resolveTargetNamespaceAndPod parses an agent/pod operation ID ("pod" or
// "namespace/pod") and enforces namespace syntax and allowlist checks before
// any Kubernetes API call.
func (r *KubernetesRuntime) resolveTargetNamespaceAndPod(ctx context.Context, id string) (namespace, podName string, err error) {
	if strings.Contains(id, "/") {
		ns, name, _ := strings.Cut(id, "/")
		ns = strings.TrimSpace(ns)
		if errs := k8svalidation.IsDNS1123Label(ns); len(errs) > 0 {
			return "", "", fmt.Errorf("invalid kubernetes namespace %q: %s", ns, strings.Join(errs, "; "))
		}
		if !r.isExplicitOperationNamespaceAllowed(ns) {
			return "", "", fmt.Errorf(
				"kubernetes namespace %q is not allowed: runtime default namespace is %q; configure runtimes.<name>.allowed_namespaces to permit cross-namespace operations",
				ns, r.effectiveDefaultNamespace(),
			)
		}
		return ns, name, nil
	}
	ns, err := r.resolveNamespace(ctx, id)
	if err != nil {
		return "", "", err
	}
	return ns, id, nil
}

// parseResourceSafe parses a Kubernetes resource quantity string, returning a
// user-friendly error instead of panicking like resource.MustParse.
func parseResourceSafe(value, fieldName string) (resource.Quantity, error) {
	q, err := resource.ParseQuantity(value)
	if err != nil {
		return q, fmt.Errorf("invalid %s resource value %q: %w", fieldName, value, err)
	}
	return q, nil
}

// syncMaxRetries is the maximum number of retry attempts for sync operations.
const syncMaxRetries = 3

// syncWithRetry wraps a sync operation with exponential backoff retry for
// transient errors (connection resets, stream interruptions).
func (r *KubernetesRuntime) syncWithRetry(ctx context.Context, op func() error) error {
	var lastErr error
	for attempt := 0; attempt <= syncMaxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<uint(attempt-1)) * time.Second // 1s, 2s, 4s
			runtimeLog().Warn("Sync attempt failed, retrying",
				"attempt", attempt, "max_retries", syncMaxRetries,
				"backoff", backoff, "error", lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		lastErr = op()
		if lastErr == nil {
			return nil
		}
		// Only retry on transient errors
		if !isSyncTransientError(lastErr) {
			return lastErr
		}
	}
	return fmt.Errorf("sync failed after %d retries: %w", syncMaxRetries, lastErr)
}

// isSyncTransientError returns true if the error is likely transient and
// the sync operation should be retried.
func isSyncTransientError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	transientPatterns := []string{
		"connection reset",
		"connection refused",
		"broken pipe",
		"stream error",
		"EOF",
		"timeout",
		"i/o timeout",
		"TLS handshake",
		"use of closed network connection",
		// F15: a scale-from-zero node's API-server-to-kubelet exec tunnel
		// (e.g. the GKE konnectivity agent) is not up yet when the first
		// exec lands right after the container starts. Observed as
		// "stream failed: error dialing backend: No agent available".
		// Both substrings are matched independently so either wording
		// variant of the same underlying condition is caught.
		"no agent available",
		"error dialing backend",
	}
	for _, pattern := range transientPatterns {
		if strings.Contains(strings.ToLower(msg), strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}

// execReadyMaxWait bounds the cumulative elapsed time (wall time between
// probe attempts, including time spent inside each probe) that
// waitForExecReady spends retrying the exec-tunnel probe before giving up.
// A single in-flight probe is bounded separately by execReadyProbeTimeout,
// so the actual wall-clock wait is execReadyMaxWait plus at most one more
// execReadyProbeTimeout for the final, cap-triggering probe.
const execReadyMaxWait = 90 * time.Second

// execReadyMaxBackoff caps the exponential backoff between probes.
const execReadyMaxBackoff = 8 * time.Second

// execReadyMaxBackoffShift is the largest exponent execReadyWithRetry's
// backoff computation will shift by (1<<3 == 8, matching execReadyMaxBackoff
// in seconds). Capping the shift itself, not just the resulting duration,
// keeps the computation well away from any shift-count edge cases for a
// larger-than-expected attempt count.
const execReadyMaxBackoffShift = 3

// execReadyProbeTimeout bounds a single readiness probe so one stalled dial
// (e.g. a tunnel that accepts the connection and then hangs) cannot hold
// waitForExecReady well past execReadyMaxWait. A probe that hits this
// per-attempt deadline is treated the same as any other transient probe
// failure and retried under the usual backoff and cap — see
// wrapProbeTimeout. A var, not a const, so tests can shrink it to run the
// per-probe-timeout path in milliseconds instead of execReadyProbeTimeout's
// production value.
var execReadyProbeTimeout = 10 * time.Second

// execReadyClock supplies the time source and sleep function used by the
// exec-readiness retry loop. Production code gets this from
// NewKubernetesRuntime; tests replace it with a fake clock so the loop's
// cap and backoff behavior can be exercised without a real sleep.
type execReadyClock struct {
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

// realExecReadyClock returns the production clock: wall time plus a sleep
// that honors context cancellation.
func realExecReadyClock() execReadyClock {
	return execReadyClock{
		now: time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			// time.NewTimer plus an explicit Stop, rather than time.After,
			// so an early ctx cancellation doesn't leave the timer running
			// (and ineligible for GC) until it fires on its own.
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
	}
}

// wrapProbeTimeout rewrites err so that a deadline caused by the probe's own
// execReadyProbeTimeout (not the caller's ctx) reads as a timeout. This
// matters because isSyncTransientError recognizes "timeout" but not Go's
// plain "context deadline exceeded", so without the rewrite a stalled probe
// would be misclassified as non-transient and fail the whole wait instead
// of being retried. When ctx itself is already done, err is returned
// unchanged — that case should propagate (and the next clock.sleep call
// will return ctx.Err() to end the loop) rather than being retried forever.
func wrapProbeTimeout(ctx, probeCtx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || !errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("exec readiness probe timeout after %s: %w", execReadyProbeTimeout, err)
}

// execProbeFunc is the shape of the readiness probe waitForExecReady runs on
// each attempt. The production default execs a cheap no-op command; tests
// replace KubernetesRuntime.execProbe with a func that blocks on ctx so the
// per-probe timeout (execReadyProbeTimeout, applied by the caller via
// context.WithTimeout before invoking the probe) can be exercised without a
// real exec transport.
type execProbeFunc func(ctx context.Context, namespace, podName string) error

// waitForExecReady probes the pod's exec tunnel with a cheap no-op command
// until it succeeds, a non-transient error occurs, ctx is cancelled, or
// execReadyMaxWait of cumulative elapsed time passes (see
// execReadyProbeTimeout for the per-probe bound). A pod and its main
// container reporting Running (waitForPodReady) does not mean the
// API-server-to-kubelet exec tunnel is ready: on a scale-from-zero node the
// tunnel can still be coming up for tens of seconds afterward, and the
// first real exec (home sync, or the startup-gate touch when HomeDir is
// unset) would otherwise fail outright. Call this once, right after
// waitForPodReady and before any other exec into the pod. agentName is used
// only for log correlation.
func (r *KubernetesRuntime) waitForExecReady(ctx context.Context, namespace, podName, agentName string) error {
	probe := r.execProbe
	if probe == nil {
		probe = func(ctx context.Context, namespace, podName string) error {
			_, err := r.execInPod(ctx, namespace, podName, []string{"true"})
			return err
		}
	}
	return r.execReadyWithRetry(ctx, func() error {
		probeCtx, cancel := context.WithTimeout(ctx, execReadyProbeTimeout)
		defer cancel()
		return wrapProbeTimeout(ctx, probeCtx, probe(probeCtx, namespace, podName))
	}, agentName, namespace, podName)
}

// execReadyWithRetry runs op with bounded exponential backoff (1s, 2s, 4s,
// 8s, capped thereafter at execReadyMaxBackoff), retrying only errors
// isSyncTransientError classifies as transient, until op succeeds, a
// non-transient error is returned (fail fast, no retry), ctx is cancelled,
// or execReadyMaxWait of cumulative wait time is exhausted. Factored out
// from waitForExecReady so tests can drive it with a test-supplied op and a
// fake clock instead of a real exec transport and real sleeps. agentName,
// namespace and podName are log correlation fields only.
func (r *KubernetesRuntime) execReadyWithRetry(ctx context.Context, op func() error, agentName, namespace, podName string) error {
	clock := r.execReadyClock
	if clock.now == nil || clock.sleep == nil {
		// A KubernetesRuntime built as a literal rather than via
		// NewKubernetesRuntime has a zero-value execReadyClock; fall back to
		// the real one instead of a nil-func panic.
		clock = realExecReadyClock()
	}
	start := clock.now()
	logFields := func(extra ...any) []any {
		base := []any{"phase", "wait-exec", "agent", agentName, "namespace", namespace, "pod", podName}
		return append(base, extra...)
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		lastErr = op()
		if lastErr == nil {
			runtimeLog().Info("Pod exec tunnel ready",
				logFields("attempts", attempt+1, "elapsed_ms", clock.now().Sub(start).Milliseconds())...)
			return nil
		}
		if !isSyncTransientError(lastErr) {
			return lastErr
		}

		elapsed := clock.now().Sub(start)
		if elapsed >= execReadyMaxWait {
			return fmt.Errorf("gave up after %s (%d attempts): %w",
				elapsed.Round(time.Second), attempt+1, lastErr)
		}

		// Exponential backoff: 1s, 2s, 4s, 8s, then holds at
		// execReadyMaxBackoff. The shift itself is capped (not just the
		// resulting duration, after the fact) so a surprisingly large
		// attempt count — the elapsed check above is what actually keeps
		// attempt small in practice, so this is a second, independent
		// guard — can't compute a degenerate (zero or, pre-Go's
		// well-defined large-shift semantics, negative-looking) backoff
		// instead of simply holding at the cap.
		shift := attempt
		if shift > execReadyMaxBackoffShift {
			shift = execReadyMaxBackoffShift
		}
		backoff := time.Duration(1<<uint(shift)) * time.Second
		if backoff > execReadyMaxBackoff {
			backoff = execReadyMaxBackoff
		}
		if remaining := execReadyMaxWait - elapsed; backoff > remaining {
			backoff = remaining
		}
		runtimeLog().Warn("Pod exec tunnel not ready, retrying",
			logFields("attempt", attempt+1, "backoff", backoff, "elapsed_ms", elapsed.Milliseconds(), "error", lastErr)...)
		if err := clock.sleep(ctx, backoff); err != nil {
			return err
		}
	}
}

func ensureAnnotations(annotations map[string]string) map[string]string {
	if annotations != nil {
		return annotations
	}
	return make(map[string]string)
}

// chownRecursiveArgs returns the in-pod `chown -R` argv that recursively
// re-owns path to owner:owner, or (nil, false) when owner is empty. An empty
// owner must refuse outright rather than produce a command either caller
// could otherwise build from it: an owner:group spec of ":" (no real target
// user), or, for the home-directory caller, a destination path of
// util.GetHomeDir("") == "/home" -- a critical system directory, not any
// particular user's home.
//
// This returns argv directly, not a shell string, so execInPod runs chown
// itself rather than a shell asked to parse one: owner and path reach the
// process as literal argv elements, with no quoting step in between for
// either value to escape.
func chownRecursiveArgs(owner, path string) (args []string, ok bool) {
	if owner == "" {
		return nil, false
	}
	return []string{"chown", "-R", fmt.Sprintf("%s:%s", owner, owner), path}, true
}

// descriptiveLabels are display-only labels: nothing selects or identifies
// objects by them. Their values come from names (template, harness-config,
// auth method) that are not guaranteed to be valid Kubernetes label values.
var descriptiveLabels = map[string]bool{
	"scion.template":       true,
	"scion.harness_config": true,
	"scion.harness_auth":   true,
}

// filterDescriptiveLabels returns a copy of labels without any descriptive
// label (see descriptiveLabels) whose value is not a valid Kubernetes label
// value; each dropped label is logged as a warning. All other labels,
// including identity labels such as scion.name, the run ID, the start ID,
// agent_id and the project labels, are copied unchanged, so an invalid
// identity value still fails object creation.
func filterDescriptiveLabels(agentName string, labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		if descriptiveLabels[k] {
			if errs := k8svalidation.IsValidLabelValue(v); len(errs) > 0 {
				runtimeLog().Warn("Dropping descriptive label with a value that is not a valid Kubernetes label value",
					"agent", agentName, "label", k, "value", v, "reason", strings.Join(errs, "; "))
				continue
			}
		}
		out[k] = v
	}
	return out
}

func (r *KubernetesRuntime) Run(ctx context.Context, config RunConfig) (podName string, err error) {
	if err := checkImageVolumeLaunch(config.Volumes, r.Name()); err != nil {
		return "", err
	}
	// Refuse, at the single production entry point for every start / restart /
	// wake / reincarnate, the Kubernetes shapes where agents in a project would
	// share one repository (its .git) on the NFS export. Run is the only
	// caller of buildPod, so this gate cannot be bypassed, and keeping it here
	// rather than in buildPod leaves buildPod a pure pod constructor (the
	// read-only .git narrowing it builds for that shape stays testable and ready
	// for the follow-up that lifts this refusal).
	if msg, refuse := k8sSharedRepoShapeRefusal(config); refuse {
		return "", errors.New(msg)
	}
	namespace, err := r.resolveRunNamespace(config)
	if err != nil {
		return "", err
	}
	fmt.Printf("Starting agent '%s' on Kubernetes...\n", config.Name)

	if config.Name == "" {
		config.Name = fmt.Sprintf("scion-%d", time.Now().UnixNano())
	}
	// A start supersedes any tombstone kept for the agent's previous pod.
	r.noteAgentStart(namespace, config.Name)

	// Stamp every object this start creates (per-agent Secrets, the
	// SecretProviderClass and the pod, all of which copy scion.* labels from
	// config.Labels) with a per-start ID, so that the cleanup below removes
	// only this start's own objects and never those of a newer agent that has
	// since been created with the same name. The label map is copied so the
	// caller's map is not modified.
	//
	// The copy also drops descriptive labels whose value is not a valid
	// Kubernetes label value (see filterDescriptiveLabels), so that a display
	// value cannot fail creation of these objects.
	startID := uuid.NewString()
	labels := filterDescriptiveLabels(config.Name, config.Labels)
	labels[labelStartID] = startID
	config.Labels = labels

	// Remove what this start created when it does not complete:
	//   - before the pod exists, any failure removes the Secrets and
	//     SecretProviderClass created so far (nothing can use them);
	//   - once the pod exists, a start whose context is done (cancelled by a
	//     delete or stop of the agent, or past its deadline) also removes the
	//     pod, since nothing will ever record it as a running agent. Other
	//     failures after the pod exists keep it, as before, so its status and
	//     logs stay available until the agent is deleted.
	//   On the broker's synchronous create path, ctx does not follow the
	//   hub's request once the start has begun (runtimebroker
	//   syncStart.bind): the request ending does not make it done, so a cold
	//   start still pulling its image is removed here only by a stop, delete
	//   or newer start of the agent, broker shutdown, or the broker's bound
	//   (ptone/scion#4817). The start and restart handlers for an existing
	//   agent still run under the request.
	// The cleanup runs on a fresh context because ctx may already be done.
	// cleanupArmed is set just before the first object is created, so early
	// validation failures make no API calls.
	//
	// An async launch (launch hooks set, design t1-async-create-v11.md
	// §3.8.4) skips this cleanup: its objects are removed by the launch's
	// own cleanup from the handles reported below, and only when the hub's
	// answer calls for it (a superseded launch must not delete anything).
	// Keeping one cleanup owner per path avoids this cleanup deleting
	// objects the hub has assigned to a newer launch.
	//
	// The hooks are a checkpoint immediately before each resource-creating
	// or name-based deleting call, and the created object's UID reported
	// after each true create. They are no-ops on the synchronous path.
	hooks := config.launchHooks()
	cleanupArmed := false
	podCreated := false
	deleteCreatedPod := false
	defer func() {
		if err == nil || !cleanupArmed || hooks.active() {
			return
		}
		abandoned := ctx.Err() != nil
		if podCreated && !abandoned && !deleteCreatedPod {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startCleanupTimeout)
		defer cancel()
		r.cleanupStartResources(cleanupCtx, namespace, config.Name, startID, abandoned || deleteCreatedPod)
	}()

	// For non-git environments, Workspace might be empty but we might have it as a volume mount
	if config.Workspace == "" {
		for _, v := range config.Volumes {
			if v.Target == "/workspace" {
				config.Workspace = v.Source
				break
			}
		}
	}

	// Reject a workspace source that is not an allowed workspace path before
	// it is persisted to the pod annotation that both this function's own
	// sync step and the standalone Sync() command later trust. Act on the
	// resolved, symlink-free path it returns. As in buildCommonRunArgs, no
	// per-project root is passed: a workspace outside RepoRoot is a
	// supported shape (an explicit --workspace, in particular) that
	// RunConfig carries no flag to distinguish from a bad value, so only
	// the fixed deny-set applies here; per-project root containment is
	// enforced upstream, at the pkg/agent Start() call site.
	if config.Workspace != "" {
		resolvedWorkspace, err := ValidateWorkspaceSource(config.Workspace, "")
		if err != nil {
			return "", err
		}
		config.Workspace = resolvedWorkspace
	}

	// The scion.* annotations below are added to a copy, so the caller's
	// config.Annotations is not modified (ptone/scion#5970).
	config.Annotations = maps.Clone(config.Annotations)

	// Persist workspace path in annotations for later sync
	if config.Workspace != "" {
		config.Annotations = ensureAnnotations(config.Annotations)
		config.Annotations["scion.workspace"] = config.Workspace
	}

	if config.GitClone != nil {
		config.Annotations = ensureAnnotations(config.Annotations)
		config.Annotations["scion.git_clone"] = "true"
		config.Annotations["scion.git_clone_url"] = config.GitClone.URL
	}

	// Same reasoning as config.Workspace above: reject a home directory that
	// is not an allowed agent-home path before it is persisted to the pod
	// annotation that Sync() later trusts, and before it is copied into the
	// pod below -- otherwise an unacceptable value would reach the pod on
	// this first Run and only be caught afterward, on the next Sync.
	if config.HomeDir != "" {
		resolvedHomeDir, err := ValidateAgentHomeSource(config.HomeDir, "")
		if err != nil {
			return "", err
		}
		config.HomeDir = resolvedHomeDir
	}

	if config.HomeDir != "" {
		config.Annotations = ensureAnnotations(config.Annotations)
		config.Annotations["scion.homedir"] = config.HomeDir
		config.Annotations["scion.username"] = config.UnixUsername
	}

	// Persist the resolved namespace as an annotation for lifecycle operations
	config.Annotations = ensureAnnotations(config.Annotations)
	config.Annotations["scion.namespace"] = namespace

	// preCreateStart times the pre-create API calls below (secret/SPC
	// cleanup and creation, PVC creation) as one aggregate, for start-time
	// attribution. It does not change what any of these calls do.
	preCreateStart := time.Now()

	// Pre-clean stale resources from a previous agent with the same name.
	// This handles cases where the agent was force-deleted from the hub
	// or the pod was evicted/GC'd by K8s without proper cleanup. These
	// deletes are by name, so an async launch checkpoints once before them:
	// a launch the hub has already ended must not remove a newer launch's
	// same-named objects.
	//
	// A start carrying a run ID removes only what no live run of another ID
	// still holds, and fails with ErrRunConflict rather than delete a live
	// pod of another run (see preCleanForRun).
	if err := hooks.checkpoint(ctx, CheckpointStepPreClean); err != nil {
		return "", err
	}
	// NFS-home agents: two pods must never write to the same home. The hub
	// start claim admits one start of an agent at a time, across hub
	// replicas and brokers. Here, the pre-clean waits until the previous
	// pod's termination is confirmed before the new pod is created (and
	// refuses with previous_pod_unconfirmed otherwise), and every object
	// carries this start's ID, so the cleanup of a failed start never
	// removes a newer start's pod and mark-seeded refuses once a newer start
	// owns the home.
	nfsHomeStart, err := nfsHomePod(config)
	if err != nil {
		return "", err
	}

	if runID := config.Labels[api.LabelRunID]; runID != "" {
		// Run-scoped pre-clean (ptone/scion#2550), with the same NFS-home
		// ordering and termination wait as the name-based path below.
		if err := r.preCleanForRun(ctx, namespace, config.Name, runID, nfsHomeStart, config.HomeStorage); err != nil {
			return "", err
		}
	} else {
		// An NFS-home start removes the previous pod first and its secrets
		// only once the pod is confirmed stopped, so a pod still shutting
		// down keeps the secrets it mounted.
		//
		// A previous pod started with a run ID mounts its run's per-run
		// objects (ptone/scion#3101), which the fixed-name cleanup does not
		// reach. When that pod is not live they are removed too, after it
		// is. When it is live, they are removed only once a re-read shows
		// that pod (its UID) gone after cleanupStalePod, which swallows
		// non-NFS delete failures (for an NFS-home pod it has already
		// waited for the stop or failed the start); otherwise they are
		// left, for the sweep or a delete of that run (ptone/scion#3753).
		prevPodRun := ""
		livePodRun, livePodUID := "", types.UID("")
		if p, gerr := r.Client.Clientset.CoreV1().Pods(namespace).Get(ctx, config.Name, metav1.GetOptions{}); gerr == nil {
			if !k8sPodIsLive(p) {
				prevPodRun = p.Labels[api.LabelRunID]
			} else {
				livePodRun, livePodUID = p.Labels[api.LabelRunID], p.UID
			}
		}
		if !nfsHomeStart {
			r.cleanupAgentSecrets(ctx, namespace, config.Name)
		}
		if err := r.cleanupStalePod(ctx, namespace, config.Name, nfsHomeStart, config.HomeStorage); err != nil {
			return "", err
		}
		if nfsHomeStart {
			r.cleanupAgentSecrets(ctx, namespace, config.Name)
		}
		if livePodRun != "" && r.previousPodGone(ctx, namespace, config.Name, livePodRun, livePodUID) {
			prevPodRun = livePodRun
		}
		// Remaining case: if a start of that previous pod's run is retrying
		// at this moment, before its pod exists, this also removes that
		// start's objects. (A pod of that run already holding the name
		// keeps them: previousPodGone reports it not gone.)
		// The no-run start wins, as a no-run delete does (see the
		// delete-wins note in CleanupAgentResources); the retrying start
		// then fails (verifyStartObjects, or its pod create) or its pod
		// cannot mount them.
		r.deletePodRunObjects(ctx, namespace, config.Name, prevPodRun, "Removing a per-run object of the previous pod's run before a start without a run ID")
	}
	cleanupArmed = true

	// Remember the Secrets and SecretProviderClass this start creates, and
	// when it began creating them, so that a start old enough for the
	// per-run object sweep to have reached its objects checks them before
	// its pod create (verifyStartObjects). Measured on the monotonic clock.
	firstCreateAt := time.Now()
	var startObjects []api.ResourceHandle
	hooks.recordFn = func(h api.ResourceHandle) { startObjects = append(startObjects, h) }
	verifyAfter := neverVerifyStartObjects
	if config.Labels[api.LabelRunID] != "" {
		verifyAfter = verifyStartObjectsAfter(perRunAnnotations(ctx, config.Name, r.now())[annotationStartDeadlineOffset])
	}

	// The hub transport credential is delivered through the per-agent Secret
	// (secretKeyRef) rather than as a plain pod env value.
	config.Env, config.ResolvedSecrets = divertTransportCredential(config.Env, config.ResolvedSecrets)
	// So is the project's git token, which the agent container and the
	// cloning NFS workspace-provision init container then read from the
	// same Secret key (ptone/scion#2990).
	config.Env, config.ResolvedSecrets = divertGitCredential(config.Env, config.ResolvedSecrets)

	// Create K8s Secret or SecretProviderClass before the pod
	if len(config.ResolvedSecrets) > 0 {
		useGKEPath := r.GKEMode
		if useGKEPath {
			hasRef := false
			for _, s := range config.ResolvedSecrets {
				if s.Ref != "" {
					hasRef = true
					break
				}
			}
			useGKEPath = hasRef
		}

		if useGKEPath {
			if _, err := r.createSecretProviderClassWithHooks(ctx, namespace, config.Name, config.ResolvedSecrets, config.Labels, hooks); err != nil {
				return "", fmt.Errorf("failed to create SecretProviderClass: %w", err)
			}
			// GKE hybrid path: the managed SM add-on lacks RBAC to sync
			// secretObjects into K8s Secrets, so we create a K8s Secret
			// directly for environment-type secrets (env vars need
			// secretKeyRef). File-type secrets are served by the CSI mount
			// and must NOT be duplicated into etcd.
			var envSecrets []api.ResolvedSecret
			for _, s := range config.ResolvedSecrets {
				if s.Type != "file" {
					envSecrets = append(envSecrets, s)
				}
			}
			if len(envSecrets) > 0 {
				if _, err := r.createAgentSecretWithHooks(ctx, namespace, config.Name, envSecrets, config.Labels, hooks); err != nil {
					return "", fmt.Errorf("failed to create agent secret for env vars: %w", err)
				}
			}
		} else {
			if _, err := r.createAgentSecretWithHooks(ctx, namespace, config.Name, config.ResolvedSecrets, config.Labels, hooks); err != nil {
				return "", fmt.Errorf("failed to launch container: %w", err)
			}
		}
	}

	// Create K8s Secret for ResolvedAuth files (portable alternative to hostPath).
	if config.ResolvedAuth != nil && len(config.ResolvedAuth.Files) > 0 {
		if err := r.createAuthFileSecretWithHooks(ctx, namespace, config.Name, config.ResolvedAuth.Files, config.Labels, hooks); err != nil {
			return "", fmt.Errorf("failed to create auth file secret: %w", err)
		}
	}

	// Create dedicated K8s Secret for project SSH git key material (tmpfs-backed
	// Secret volume, following the divertGitCredential / createAuthFileSecret
	// pattern; design §3.9.4, D10(a)).
	if hasGitSSH(config.GitSSH) {
		if err := r.createGitSSHSecretWithHooks(ctx, namespace, config.Name, config.GitSSH, config.Labels, hooks); err != nil {
			return "", fmt.Errorf("failed to create git ssh secret: %w", err)
		}
	}

	// Create PVCs for shared directories (project-scoped, reused across agents)
	if len(config.SharedDirs) > 0 {
		if err := r.createSharedDirPVCs(ctx, namespace, config); err != nil {
			return "", fmt.Errorf("failed to create shared dir PVCs: %w", err)
		}
	}

	// NFS workspace provisioning is serialized by the file lock that
	// sciontool provision takes on the export, inside the init container.
	// buildPod only constructs the spec (no API calls, no files written),
	// so it runs before the checkpoint below, letting the claim check see
	// every claim the pod mounts.
	pod, err := r.buildPod(namespace, config)
	if err != nil {
		return "", fmt.Errorf("failed to build pod spec: %w", err)
	}

	// Check every claim the pod mounts before the pod exists, so a start
	// whose pod could never be scheduled fails with a reason. It only
	// reads, and runs before the checkpoint because it can wait for a
	// Pending claim: the checkpoint stays immediately before the create.
	if err := r.verifyPodClaims(ctx, namespace, pod, podClaimSources(config)); err != nil {
		return "", err
	}

	runtimeLog().Info("Pre-create setup complete", "agent", config.Name, "namespace", namespace,
		"phase", "pre-create", "elapsed_ms", time.Since(preCreateStart).Milliseconds())

	// The pod create's checkpoint can block for as long as the launch
	// deadline while the Hub is unreachable. Between here and the pod create
	// there is only local work (the debug file), no API object creates
	// (verifyStartObjects only reads).
	if err := hooks.checkpoint(ctx, CheckpointStepPodCreate); err != nil {
		// The launch is over: create nothing further. The secrets this
		// launch created are removed by its cleanup, by UID.
		return "", err
	}

	writeK8sRuntimeDebugFile(config, namespace, pod)

	runtimeLog().Info("Creating pod", "agent", config.Name, "namespace", namespace, "image", config.Image, "phase", "pod-create")
	fmt.Printf("  Provisioning pod '%s' in namespace '%s'...\n", config.Name, namespace)
	if r.since(firstCreateAt) >= verifyAfter {
		if err := r.verifyStartObjects(ctx, startObjects); err != nil {
			return "", err
		}
	}
	podCreateStart := time.Now()
	createdPod, err := r.createPodWithTerminationWait(ctx, namespace, pod, config, nfsHomeStart)
	if err != nil {
		// The deferred cleanup removes this start's Secrets (an async
		// launch leaves them to its launch cleanup, by recorded UID). If ctx
		// was cancelled while the request was in flight, the pod may exist
		// even though Create reported an error; the cleanup then removes it
		// too, matched by this start's ID.
		return "", err
	}
	podCreated = true
	r.trackCreatedPod(createdPod)
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindPod, Namespace: namespace, Name: createdPod.Name, UID: string(createdPod.UID)})
	runtimeLog().Info("Pod created", "agent", config.Name, "namespace", namespace,
		"phase", "pod-create", "elapsed_ms", time.Since(podCreateStart).Milliseconds())

	watch := newPodMountWatch(pod, config)
	if err := watch.verifyImageSources(createdPod); err != nil {
		deleteCreatedPod = true
		return createdPod.Name, err
	}
	runtimeLog().Info("Waiting for pod ready", "agent", config.Name, "namespace", namespace, "phase", "wait-schedule")
	if err := r.waitForPodReady(ctx, namespace, createdPod.Name, hooks, watch); err != nil {
		return createdPod.Name, err
	}

	// Wait for Running to really mean exec-able before the first exec below
	// (home sync, or the startup-gate touch when HomeDir is unset). This is
	// the only exec call site that runs unconditionally for every pod this
	// function creates — local or NFS backend, fresh create or a restart's
	// stop-then-create — so placing it here once covers all of them. See
	// waitForExecReady's doc comment for why Running alone is insufficient.
	runtimeLog().Info("Waiting for pod exec tunnel", "agent", config.Name, "namespace", namespace, "phase", "wait-exec")
	if err := r.waitForExecReady(ctx, namespace, createdPod.Name, config.Name); err != nil {
		return createdPod.Name, fmt.Errorf("pod exec tunnel not ready: %w", err)
	}

	// NFS volume health: every NFS volume the agent container mounts must
	// be usable before anything is copied into the pod or the harness
	// starts. Like the exec wait above, this runs for every pod this
	// function creates, so a restart, resume or wake checks again (see
	// k8s_volume_health.go).
	if err := r.checkPodVolumeHealth(ctx, namespace, createdPod.Name, config.Name, volumeHealthTargets(pod, watch)); err != nil {
		return createdPod.Name, err
	}

	// NFS-home pods: home-prepare chose how this start fills the home.
	homeMode := ""
	if nfsHomeStart {
		out, err := r.execInPodDialRetry(ctx, namespace, createdPod.Name, k8sHomeModeCommand, config.Name, "home-prepare")
		if err != nil {
			return createdPod.Name, fmt.Errorf("failed to read %s: %w", k8sHomeModeFile, err)
		}
		homeMode, err = parseK8sHomeMode(out, config.Labels[labelStartID])
		if err != nil {
			return createdPod.Name, err
		}
		runtimeLog().Info("Agent home prepared", "agent", config.Name, "phase", "home-prepare", "mode", homeMode)
		if config.HomeDir != "" {
			if _, err := r.execInPodDialRetry(ctx, namespace, createdPod.Name, k8sHomeHooksGuardCommand(util.GetHomeDir(config.UnixUsername)), config.Name, "home-prepare"); err != nil {
				return createdPod.Name, fmt.Errorf("agent home check failed: %w", err)
			}
		}
	}

	if config.HomeDir != "" {
		destHome := util.GetHomeDir(config.UnixUsername)
		runtimeLog().Info("Syncing agent home", "agent", config.Name, "source", config.HomeDir, "dest", destHome, "phase", "home-sync")
		hooks.progress(api.LaunchStepHomeSync)
		fmt.Printf("  Syncing agent home (%s -> %s)...\n", config.HomeDir, destHome)
		homeSyncStart := time.Now()
		// NFS-home pods: the sync never writes over a link target, and the
		// harness bundle's secrets and outputs never reach the export.
		homeLinkTargets := r.k8sHomeLinkTargets(config)
		if nfsHomeStart {
			homeLinkTargets = r.nfsHomeSyncExcludes(config)
		}
		err = r.syncWithRetry(ctx, func() error {
			if r.homeSync != nil {
				return r.homeSync(ctx, namespace, createdPod.Name, config.HomeDir, destHome, homeLinkTargets)
			}
			return r.syncToPod(ctx, namespace, createdPod.Name, config.HomeDir, destHome, homeLinkTargets...)
		})
		if err != nil {
			return createdPod.Name, fmt.Errorf("failed to sync home: %w", err)
		}
		syncMs := time.Since(homeSyncStart).Milliseconds()
		// Fix ownership. The tar extraction runs as the pod user (the pod
		// securityContext sets a non-root RunAsUser), so synced files are
		// normally owned by it already; this chown is best effort and, as
		// that same non-root user, cannot re-own files another user owns.
		chownStart := time.Now()
		//
		// An empty UnixUsername makes destHome itself util.GetHomeDir("") ==
		// "/home" (a critical system directory, not a per-user home), so the
		// in-pod chown below is refused outright rather than recursively
		// re-owning every home directory on the node.
		if nfsHomeStart {
			// The home on the export is written only by the pod user; a
			// recursive chown over it is not needed and could not change
			// files the export maps to another owner.
		} else if chownArgs, ok := chownRecursiveArgs(config.UnixUsername, destHome); !ok {
			runtimeLog().Warn("Skipping home directory chown: UnixUsername is empty", "agent", config.Name, "destHome", destHome)
		} else if _, err := r.execInPod(ctx, namespace, createdPod.Name, chownArgs); err != nil {
			runtimeLog().Debug("Failed to chown home directory (non-fatal)", "error", err)
		}
		runtimeLog().Info("Home sync complete", "agent", config.Name, "phase", "home-sync",
			"sync_ms", syncMs, "chown_ms", time.Since(chownStart).Milliseconds())
	}

	// NFS-home pods: the harness bundle's secrets are staged in memory
	// only, in the directory SCION_HARNESS_SECRETS_DIR names, before the
	// harness runs.
	if nfsHomeStart && config.HomeDir != "" {
		secretsSrc := filepath.Join(config.HomeDir, harnessBundleSecretsRel)
		if st, err := os.Lstat(secretsSrc); err == nil && st.IsDir() {
			if _, err := r.execInPodDialRetry(ctx, namespace, createdPod.Name, k8sHarnessSecretsDirCommand, config.Name, "harness-secrets"); err != nil {
				return createdPod.Name, fmt.Errorf("failed to create the in-memory harness secrets directory: %w", err)
			}
			err = r.syncWithRetry(ctx, func() error {
				if r.homeSync != nil {
					return r.homeSync(ctx, namespace, createdPod.Name, secretsSrc, k8sHarnessSecretsDir, nil)
				}
				return r.syncToPod(ctx, namespace, createdPod.Name, secretsSrc, k8sHarnessSecretsDir)
			})
			if err != nil {
				return createdPod.Name, fmt.Errorf("failed to stage the harness secrets: %w", err)
			}
		}
	}

	// A new or interrupted home is marked seeded once the transfer is in
	// it; mark-seeded fails if a newer start has taken over the home.
	if homeMode == k8sHomeModeSeed {
		hs := config.HomeStorage
		if _, err := r.execInPod(ctx, namespace, createdPod.Name,
			k8sHomeMarkSeededCommand(util.GetHomeDir(config.UnixUsername), hs.AgentID, config.Labels[labelStartID])); err != nil {
			return createdPod.Name, fmt.Errorf("failed to mark the agent home seeded: %w", err)
		}
	}

	// Copy staged secret and auth files to their targets in the agent home
	// (see k8s_file_placement.go). This runs whether or not a home was
	// synced, and before the startup gate, so the harness finds them.
	if err := r.placeK8sHomeFiles(ctx, namespace, createdPod.Name, config, k8sHomeFileModeFor(config)); err != nil {
		return createdPod.Name, err
	}

	// Workspace sync: NFS-backed pods have workspace bytes pre-populated by the
	// init container (N2-2), so skip the kubectl-cp workspace sync. This avoids
	// redundantly copying workspace contents that already exist on the shared
	// NFS volume. Local-backend pods RETAIN the existing workspace sync.
	//
	// F-111 (design §9): the skip used to fire for ANY WorkspaceBackendName ==
	// "nfs", unconditionally claiming the workspace was "pre-populated by
	// init container" — but whether that container actually got injected is
	// its own condition (nfsInitContainerInjected). Recomputed here rather
	// than threaded through buildPod's return value, since it's the exact
	// same two fields already on config.
	//
	// Home-dir sync and the startup gate (/tmp/.scion-home-ready) are RETAINED
	// for both backends — they carry agent dotfiles and secrets, not workspace code.
	nfsProvisioned := nfsInitContainerInjected(config)
	if config.Workspace != "" && (config.WorkspaceBackendName != "nfs" || !nfsProvisioned) {
		runtimeLog().Info("Syncing workspace", "agent", config.Name, "source", config.Workspace, "phase", "workspace-sync")
		hooks.progress(api.LaunchStepWorkspaceSync)
		fmt.Printf("  Syncing workspace (%s -> /workspace)...\n", config.Workspace)
		workspaceSyncStart := time.Now()
		err = r.syncWorkspaceToPod(ctx, namespace, createdPod, config.Workspace)
		if err != nil {
			return createdPod.Name, fmt.Errorf("failed to sync workspace: %w", err)
		}
		syncMs := time.Since(workspaceSyncStart).Milliseconds()
		chownStart := time.Now()
		// Fix workspace ownership for the scion user. An empty UnixUsername
		// would build an owner:group spec of ":" -- refused outright rather
		// than run chown with no actual target user.
		if chownArgs, ok := chownRecursiveArgs(config.UnixUsername, "/workspace"); !ok {
			runtimeLog().Warn("Skipping workspace chown: UnixUsername is empty", "agent", config.Name)
		} else if _, err := r.execInPod(ctx, namespace, createdPod.Name, chownArgs); err != nil {
			runtimeLog().Debug("Failed to chown workspace (non-fatal)", "error", err)
		}
		runtimeLog().Info("Workspace sync complete", "agent", config.Name, "phase", "workspace-sync",
			"sync_ms", syncMs, "chown_ms", time.Since(chownStart).Milliseconds())
	} else if config.WorkspaceBackendName == "nfs" && nfsProvisioned {
		runtimeLog().Info("Skipping workspace sync (NFS backend: workspace pre-populated by init container)",
			"agent", config.Name, "phase", "workspace-sync-skip")
	}

	// Write the start command to an agent-private file inside the pod before
	// signaling the startup gate so SCION_START_CMD only carries the file path.
	tmuxCmd, err := k8sStartCommand(config)
	if err != nil {
		return createdPod.Name, fmt.Errorf("failed to build start command: %w", err)
	}
	if err := r.writeStartCmdToPod(ctx, namespace, createdPod.Name, startCmdContainerPath(config.UnixUsername), tmuxCmd, config.Name); err != nil {
		return createdPod.Name, fmt.Errorf("failed to write start command file: %w", err)
	}

	// Signal the startup gate: all files are synced and ownership is fixed,
	// so it's safe to launch sciontool init → tmux → harness. The gate loop
	// in the pod command polls for this marker file (see buildPod for details).
	runtimeLog().Info("Signaling startup gate", "agent", config.Name, "phase", "startup-gate")
	hooks.progress(api.LaunchStepStartupGate)
	gateStart := time.Now()
	if _, err := r.execInPodDialRetry(ctx, namespace, createdPod.Name, []string{"touch", "/tmp/.scion-home-ready"}, config.Name, "startup-gate"); err != nil {
		return createdPod.Name, fmt.Errorf("failed to signal startup gate: %w", err)
	}
	runtimeLog().Info("Startup gate signaled", "agent", config.Name, "phase", "startup-gate",
		"elapsed_ms", time.Since(gateStart).Milliseconds())

	runtimeLog().Info("Agent started successfully", "agent", createdPod.Name, "namespace", namespace, "phase", "complete")
	fmt.Printf("Agent '%s' started successfully.\n", createdPod.Name)
	return createdPod.Name, nil
}

// writeK8sRuntimeDebugFile writes a kubectl-style representation of the pod
// spec to the runtime-exec-debug file for diagnostic purposes.
func writeK8sRuntimeDebugFile(config RunConfig, namespace string, pod *corev1.Pod) {
	if !config.Debug || config.HomeDir == "" {
		return
	}
	agentDir := filepath.Dir(config.HomeDir)
	debugPath := filepath.Join(agentDir, "runtime-exec-debug")

	podJSON, err := json.MarshalIndent(pod, "", "  ")
	if err != nil {
		runtimeLog().Debug("Failed to marshal pod spec for debug file", "error", err)
		return
	}

	content := fmt.Sprintf("# kubectl apply -f - <<'EOF'\n%s\n# EOF\n#\n# Equivalent:\n# kubectl apply -n %s -f <this-file's-json-content>\n", string(podJSON), namespace)

	if err := os.WriteFile(debugPath, []byte(content), 0644); err != nil {
		runtimeLog().Debug("Failed to write runtime debug file", "path", debugPath, "error", err)
	}
}

// createAgentSecret creates a K8s Secret containing all resolved secret values.
// Environment-type secrets are stored as individual keys. File-type secrets
// are stored as individual keys named by secret name.
// Returns the secret name, or empty string if no secrets need to be created.
func (r *KubernetesRuntime) createAgentSecret(ctx context.Context, namespace, agentName string, secrets []api.ResolvedSecret, labels map[string]string) (string, error) {
	return r.createAgentSecretWithHooks(ctx, namespace, agentName, secrets, labels, launchHooks{})
}

// createAgentSecretWithHooks is createAgentSecret with an async launch's
// hooks: hooks.checkpoint runs immediately before the create, and
// hooks.created receives the created Secret's UID (design
// t1-async-create-v11.md §3.8.3, §3.8.4).
func (r *KubernetesRuntime) createAgentSecretWithHooks(ctx context.Context, namespace, agentName string, secrets []api.ResolvedSecret, labels map[string]string, hooks launchHooks) (string, error) {
	if len(secrets) == 0 {
		return "", nil
	}

	runID := labels[api.LabelRunID]
	secretName := k8sAgentObjectNames(agentName, runID).Secret
	data := make(map[string][]byte)

	for _, s := range secrets {
		switch s.Type {
		case "environment":
			data[s.Name] = []byte(s.Value)
		case "file":
			decoded, err := base64.StdEncoding.DecodeString(s.Value)
			if err != nil {
				decoded = []byte(s.Value)
			}
			data[s.Name] = decoded
		}
	}

	if len(data) == 0 {
		return "", nil
	}

	// Build labels for cleanup
	secretLabels := launchChildLabels(agentName, labels)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   namespace,
			Labels:      secretLabels,
			Annotations: r.objectAnnotations(ctx, agentName, runID),
		},
		Data: data,
	}

	if err := hooks.checkpoint(ctx, CheckpointStepSecrets); err != nil {
		return "", err
	}
	created, err := r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		// Delete the stale secret and retry. With a run ID, never one of
		// another run (see replaceExistingAgentObject).
		if rerr := r.replaceExistingAgentObject(ctx, api.ResourceKindSecret, namespace, secretName, labels[api.LabelRunID]); rerr != nil {
			return "", fmt.Errorf("failed to create agent secret: %w", rerr)
		}
		created, err = r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("failed to create agent secret: %w", err)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindSecret, Namespace: namespace, Name: secretName, UID: string(created.UID)})

	return secretName, nil
}

// transportCredentialSecretKey is the data key under which the hub transport
// credential is stored in the per-agent Secret (scion-agent-<name>). It is
// chosen to be unlikely to collide with the Name of a user- or
// project-defined secret; divertTransportCredential drops any resolved
// secret that uses it.
const transportCredentialSecretKey = "scion-transport-credential"

// divertTransportCredential moves the hub transport credential
// (transportauth.EnvTransportToken) out of the plain KEY=VALUE env list and
// into the resolved secrets as an environment-type entry, so that it lands in
// the per-agent Secret and the pod references it via secretKeyRef.
//
// It returns new slices and never modifies the backing arrays of its inputs.
// When the credential is absent (or empty) from env, both inputs are returned
// unchanged.
//
// The hub-provided value takes precedence: any existing environment-type
// resolved secret that targets the same env var, and any resolved secret
// that uses transportCredentialSecretKey as its Name, is dropped (with a
// warning) so the pod spec carries exactly one entry for the variable and
// the Secret carries exactly one value under the key.
func divertTransportCredential(env []string, secrets []api.ResolvedSecret) ([]string, []api.ResolvedSecret) {
	const prefix = transportauth.EnvTransportToken + "="
	var value string
	found := false
	for _, e := range env {
		if strings.HasPrefix(e, prefix) && len(e) > len(prefix) {
			// Last non-empty occurrence wins; an empty entry is treated as
			// unset (see the absent case below).
			value = e[len(prefix):]
			found = true
		}
	}
	if !found {
		return env, secrets
	}

	outEnv := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			continue
		}
		outEnv = append(outEnv, e)
	}

	outSecrets := make([]api.ResolvedSecret, 0, len(secrets)+1)
	for _, s := range secrets {
		if (s.Type == "environment" && s.Target == transportauth.EnvTransportToken) || s.Name == transportCredentialSecretKey {
			runtimeLog().Warn("Dropping resolved secret that conflicts with the hub transport credential",
				"secret", s.Name, "target", s.Target, "source", s.Source)
			continue
		}
		outSecrets = append(outSecrets, s)
	}
	outSecrets = append(outSecrets, api.ResolvedSecret{
		Name:   transportCredentialSecretKey,
		Type:   "environment",
		Target: transportauth.EnvTransportToken,
		Value:  value,
		Source: "hub",
	})
	return outEnv, outSecrets
}

// gitCredentialSecretKey is the data key under which a git token that
// arrived as a plain env value (a GitHub App token minted at dispatch, or
// the NoAuth fallback) is stored in the per-agent Secret. Like
// transportCredentialSecretKey, divertGitCredential drops any resolved
// secret that uses it.
const gitCredentialSecretKey = "scion-git-credential"

// divertGitCredential moves a non-empty GITHUB_TOKEN (provision.GitTokenEnv)
// out of the plain KEY=VALUE env list and into the resolved secrets as an
// environment-type entry, so that the pod reads it via secretKeyRef from
// the per-agent Secret, as it does for a git token from the project's or
// the user's secrets.
//
// The last GITHUB_TOKEN entry in env is the one the container would get.
// When it is empty, or env has none, both inputs are returned unchanged.
// Otherwise every GITHUB_TOKEN entry is removed from env, and any
// environment-type resolved secret targeting GITHUB_TOKEN, and any resolved
// secret named gitCredentialSecretKey, is dropped: the plain value already
// took precedence over such a secret (buildPod skips a secret whose target
// is already in the env), so the agent container keeps the same token.
//
// It returns new slices and never modifies the backing arrays of its inputs.
func divertGitCredential(env []string, secrets []api.ResolvedSecret) ([]string, []api.ResolvedSecret) {
	const prefix = provision.GitTokenEnv + "="
	value := ""
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			value = e[len(prefix):]
		}
	}
	if value == "" {
		return env, secrets
	}

	outEnv := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			continue
		}
		outEnv = append(outEnv, e)
	}

	outSecrets := make([]api.ResolvedSecret, 0, len(secrets)+1)
	for _, s := range secrets {
		if (s.Type == "environment" && s.Target == provision.GitTokenEnv) || s.Name == gitCredentialSecretKey {
			runtimeLog().Info("Using the git token from the dispatch env instead of a resolved secret with the same target",
				"secret", s.Name, "target", s.Target, "source", s.Source)
			continue
		}
		outSecrets = append(outSecrets, s)
	}
	outSecrets = append(outSecrets, api.ResolvedSecret{
		Name:   gitCredentialSecretKey,
		Type:   "environment",
		Target: provision.GitTokenEnv,
		Value:  value,
		Source: "hub",
	})
	return outEnv, outSecrets
}

// createSecretProviderClass creates a SecretProviderClass CRD for GKE
// Secrets Store CSI driver integration. It maps GCP Secret Manager
// references to K8s-synced secrets for environment variable injection.
func (r *KubernetesRuntime) createSecretProviderClass(ctx context.Context, namespace, agentName string, secrets []api.ResolvedSecret, labels map[string]string) (string, error) {
	return r.createSecretProviderClassWithHooks(ctx, namespace, agentName, secrets, labels, launchHooks{})
}

// createSecretProviderClassWithHooks is createSecretProviderClass with an
// async launch's hooks: hooks.checkpoint runs immediately before the
// create, and hooks.created receives the created object's UID (design
// t1-async-create-v11.md §3.8.3, §3.8.4).
func (r *KubernetesRuntime) createSecretProviderClassWithHooks(ctx context.Context, namespace, agentName string, secrets []api.ResolvedSecret, labels map[string]string, hooks launchHooks) (string, error) {
	runID := labels[api.LabelRunID]
	spcName := k8sAgentObjectNames(agentName, runID).SPC
	// envSecretName is only ever referenced below when !r.GKEMode (the
	// secretObjects block a few lines down is skipped entirely in GKE mode).
	// Run only calls createSecretProviderClass when r.GKEMode is true
	// (useGKEPath starts from r.GKEMode), so today this name is declared but
	// never placed into secretObjects, and the Secrets Store CSI driver never
	// materializes it. cleanupAgentSecrets deliberately does not delete this
	// name; see its doc comment.
	envSecretName := spcName + "-env"

	// Build the GCP SM secrets parameter as YAML
	type gcpSecretEntry struct {
		ResourceName string `json:"resourceName"`
		FileName     string `json:"fileName"`
	}
	var gcpSecrets []gcpSecretEntry
	for _, s := range secrets {
		if s.Ref == "" {
			continue
		}
		gcpSecrets = append(gcpSecrets, gcpSecretEntry{
			ResourceName: fmt.Sprintf("%s/versions/latest", s.Ref),
			FileName:     s.Name,
		})
	}

	if len(gcpSecrets) == 0 {
		return "", nil
	}

	secretsParam, err := json.Marshal(gcpSecrets)
	if err != nil {
		return "", fmt.Errorf("failed to marshal secrets parameter: %w", err)
	}

	// Build secretObjects for env-type secrets (synced to a K8s Secret).
	// On GKE managed add-on, skip entirely — the add-on's ClusterRole lacks
	// RBAC to create K8s Secrets, so secretObjects are dead config that
	// produces FailedToCreateSecret events. Env vars are handled by the
	// K8s Secret created via createAgentSecret() in the hybrid path.
	type secretObjectData struct {
		Key        string `json:"key"`
		ObjectName string `json:"objectName"`
	}
	type secretObject struct {
		SecretName string             `json:"secretName"`
		Type       string             `json:"type"`
		Data       []secretObjectData `json:"data"`
	}

	var secretObjects []secretObject
	if !r.GKEMode {
		var envData []secretObjectData
		for _, s := range secrets {
			if s.Ref == "" || s.Type != "environment" {
				continue
			}
			envData = append(envData, secretObjectData{
				Key:        s.Name,
				ObjectName: s.Name,
			})
		}

		if len(envData) > 0 {
			secretObjects = append(secretObjects, secretObject{
				SecretName: envSecretName,
				Type:       "Opaque",
				Data:       envData,
			})
		}
	}

	// Build labels
	spcLabels := launchChildLabels(agentName, labels)

	// GKE's managed Secret Manager add-on registers its provider as "gke",
	// whereas the upstream open-source CSI driver uses "gcp".
	providerName := "gcp"
	if r.GKEMode {
		providerName = "gke"
	}

	spec := map[string]interface{}{
		"provider": providerName,
		"parameters": map[string]interface{}{
			"secrets": string(secretsParam),
		},
	}
	if len(secretObjects) > 0 {
		soJSON, _ := json.Marshal(secretObjects)
		var soSlice []interface{}
		_ = json.Unmarshal(soJSON, &soSlice)
		spec["secretObjects"] = soSlice
	}

	spc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "secrets-store.csi.x-k8s.io/v1",
			"kind":       "SecretProviderClass",
			"metadata": map[string]interface{}{
				"name":      spcName,
				"namespace": namespace,
				"labels":    toStringInterfaceMap(spcLabels),
			},
			"spec": spec,
		},
	}
	if ann := r.objectAnnotations(ctx, agentName, runID); ann != nil {
		spc.SetAnnotations(ann)
	}

	if err := hooks.checkpoint(ctx, CheckpointStepSecrets); err != nil {
		return "", err
	}
	createdSPC, err := r.Client.Dynamic().Resource(k8s.SecretProviderClassGVR).Namespace(namespace).Create(ctx, spc, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		if rerr := r.replaceExistingAgentObject(ctx, api.ResourceKindSecretProviderClass, namespace, spcName, labels[api.LabelRunID]); rerr != nil {
			return "", fmt.Errorf("failed to create SecretProviderClass: %w", rerr)
		}
		createdSPC, err = r.Client.Dynamic().Resource(k8s.SecretProviderClassGVR).Namespace(namespace).Create(ctx, spc, metav1.CreateOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("failed to create SecretProviderClass: %w", err)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindSecretProviderClass, Namespace: namespace, Name: spcName, UID: string(createdSPC.GetUID())})

	return spcName, nil
}

func boolPtr(b bool) *bool    { return &b }
func int64Ptr(v int64) *int64 { return &v }

// dedupeEnvVars removes duplicate env var names from vars, keeping only each
// name's LAST occurrence (dropping earlier ones entirely, Value or
// ValueFrom alike) and leaving that survivor at its original position
// rather than hoisting it to the first occurrence's slot. This mirrors
// Kubernetes' own resolution of duplicate container env names (the last
// entry in the list wins), so the effective value of each name is
// unchanged: every $(VAR) reference in a retained entry resolves to the
// same value as before de-duplication.
//
// Exception: kubelet also expands a literal "$(NAME)" appearing in an
// entry's Value against whatever value NAME held earlier in the list —
// including NAME referencing itself (e.g. NODE_OPTIONS=$(NODE_OPTIONS)
// --foo) and other entries between NAME's occurrences referencing it
// (e.g. X=a, Y=$(X), X=b). Dropping an earlier occurrence in either case
// would change that expansion, since every occurrence before it would
// already be gone and kubelet does not fall back to a later occurrence —
// an in-between "$(NAME)" is left as the literal text once its preceding
// occurrences are removed (kubelet falls back only to service-link
// variables). To keep behavior exactly unchanged, this function keeps
// *all* occurrences of a name if any entry from its first through its
// last occurrence (inclusive) has a Value containing the substring
// "$(NAME)" (a plain substring match, so an escaped $$(NAME), which
// kubelet leaves literal, also counts; that only keeps duplicates and
// never changes expansion); only names without such a reference are
// collapsed to their last occurrence. SCION_AGENT_NAME,
// GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_REGION carry plain values today,
// so they are collapsed to one entry each unless another entry between
// their occurrences references them (e.g. a caller-supplied config.Env
// entry BUCKET=$(GOOGLE_CLOUD_PROJECT)-data), in which case their
// occurrences are kept to preserve that entry's expansion.
func dedupeEnvVars(vars []corev1.EnvVar) []corev1.EnvVar {
	if len(vars) == 0 {
		return vars
	}

	firstIndex := make(map[string]int, len(vars))
	lastIndex := make(map[string]int, len(vars))
	for i, v := range vars {
		if _, ok := firstIndex[v.Name]; !ok {
			firstIndex[v.Name] = i
		}
		lastIndex[v.Name] = i
	}

	keepAllOccurrences := make(map[string]bool)
	for name, first := range firstIndex {
		last := lastIndex[name]
		if first == last {
			continue // not duplicated
		}
		ref := "$(" + name + ")"
		for i := first; i <= last; i++ {
			if strings.Contains(vars[i].Value, ref) {
				keepAllOccurrences[name] = true
				break
			}
		}
	}

	result := make([]corev1.EnvVar, 0, len(vars))
	for i, v := range vars {
		if keepAllOccurrences[v.Name] || lastIndex[v.Name] == i {
			result = append(result, v)
		}
	}
	return result
}

// toStringInterfaceMap converts map[string]string to map[string]interface{} for unstructured objects.
func toStringInterfaceMap(m map[string]string) map[string]interface{} {
	result := make(map[string]interface{}, len(m))
	for k, v := range m {
		result[k] = v
	}
	return result
}

// cleanupAgentSecrets removes the per-agent Secrets (scion-agent-<name>,
// scion-auth-<name>) and, in GKE mode, the SecretProviderClass created for an
// agent. These three names are the only per-agent Secret/SecretProviderClass
// objects this runtime ever creates (createAgentSecret and
// createSecretProviderClass for scion-agent-<name>, createAuthFileSecret for
// scion-auth-<name> — there is no fourth creation site), so deleting exactly
// these three leaves nothing of this runtime's own making behind.
//
// agentName must be the exact identifier used to create those objects —
// config.Name in Run, and the pod-name id in Delete. Delete's id is normally
// the pod name (config.Name): callers resolve the agent to its pod first and
// pass that name, falling back to the raw id only when the pod is not listed
// (see pkg/agent/manager.go Stop). createAgentSecret, createSecretProviderClass,
// and createAuthFileSecret derive their object names deterministically from
// that same agentName (scion-agent-<agentName>, scion-auth-<agentName>),
// which already embeds the project when the caller built it as
// "<project>--<agent>" (see containerName in pkg/agent/run.go). Deleting by
// that exact name is therefore inherently agent- and project-scoped: it
// cannot be confused with another agent's or another project's objects, even
// when several projects share a namespace and an agent's bare name.
//
// It does NOT also derive and delete a "scion-agent-<agentName>-env" name for
// the CSI driver-synced Secret described on envSecretName in
// createSecretProviderClass. Unlike the two names above, that one is built by
// appending a suffix rather than being the object's own creation-time name,
// so it is not guaranteed to be unique: a slug may itself end in "-env" (an
// agent literally named "<agent>-env" is valid), in which case the derived
// name collides with that other agent's own real, deterministic
// scion-agent-<other-agent> Secret. Guessing it is therefore unsafe, and that
// object is not reachable via Run today anyway (see envSecretName's own
// comment), so it is simply left alone.
//
// Deletion here, like the Pod deletion in Delete and cleanupStalePod, is by
// the deterministic name alone, so it is used only when no run ID is known
// (a legacy caller or a start without one). A delete that overlaps a fast
// recreate of the same agent name can then remove the new run's object. A
// Delete or start that carries a run ID uses the run-scoped paths in
// k8s_run_scope.go instead (ptone/scion#2550).
//
// These are the fixed names. A start with a run ID uses per-run names
// (k8sAgentObjectNames, ptone/scion#3101), which this does not reach; the
// no-run Delete also removes the per-run objects of the pod's own run.
func (r *KubernetesRuntime) cleanupAgentSecrets(ctx context.Context, namespace, agentName string) {
	fixed := k8sAgentObjectNames(agentName, "")
	secretNames := []string{
		fixed.Secret, // env/file secrets (createAgentSecret)
		fixed.Auth,   // ResolvedAuth files (createAuthFileSecret)
		fixed.GitSSH, // project SSH git key (createGitSSHSecretWithHooks)
	}
	for _, name := range secretNames {
		if err := r.Client.Clientset.CoreV1().Secrets(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			runtimeLog().Warn("Failed to delete per-agent Secret during cleanup",
				"kind", "Secret", "name", name, "agent", agentName, "namespace", namespace, "error", err)
		}
	}

	// SecretProviderClass shares the same name as the main agent Secret, but
	// is a distinct GVR (secrets-store.csi.x-k8s.io), so there is no collision.
	if r.GKEMode {
		spcName := fmt.Sprintf("scion-agent-%s", agentName)
		if err := r.Client.Dynamic().Resource(k8s.SecretProviderClassGVR).Namespace(namespace).Delete(ctx, spcName, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			runtimeLog().Warn("Failed to delete per-agent SecretProviderClass during cleanup",
				"kind", "SecretProviderClass", "name", spcName, "agent", agentName, "namespace", namespace, "error", err)
		}
	}
}

// Per-agent object name prefixes. Each is followed by the agent's pod name
// (see createAgentSecret, createAuthFileSecret, createSecretProviderClass).
const (
	agentSecretPrefix       = "scion-agent-"
	agentAuthSecretPrefix   = "scion-auth-"
	agentGitSSHSecretPrefix = "scion-git-ssh-"
)

// podNameForAgentObject returns the pod name a per-agent Secret or
// SecretProviderClass belongs to, derived from its deterministic name, and
// false when the name is not a per-agent object name.
func podNameForAgentObject(objectName string) (string, bool) {
	for _, prefix := range []string{agentSecretPrefix, agentAuthSecretPrefix, agentGitSSHSecretPrefix} {
		if pod, ok := strings.CutPrefix(objectName, prefix); ok && pod != "" {
			return pod, true
		}
	}
	return "", false
}

// CleanupAgentResources implements AgentResourceCleaner. It removes the
// per-agent Secrets (and, in GKE mode, the SecretProviderClass) of an agent
// whose pod is already gone, for example after the pod was deleted outside
// scion. Delete cannot be used for that case because the agent delete only
// reaches Delete for a pod it can still list.
//
// Objects are selected by the agent's scion.name and scion.project_id
// labels, which Run copies onto every per-agent object, so a same-named
// agent in another project is never touched. An object is removed only when
// all of these hold:
//   - its name is a per-agent object name (scion-agent-* or scion-auth-*);
//   - a Get of the pod named in it returns NotFound. Any other error (a
//     timeout, a permission error) leaves the object and is returned, so
//     an object is never removed on a guess.
//
// NotFound when deleting an object counts as success.
//
// Each delete carries a UID precondition taken from the listed object
// (k8sUIDPrecondition, as deleteRun's pod-gone branch uses): the per-agent
// object names are fixed, so a start can recreate an object under the same
// name between the List and the Delete. Such an object has a new UID; its
// delete fails with Conflict, which leaves it in place and is not an error.
//
// With a runID (ptone/scion#2550), an object labelled with another run is
// never removed, whatever its pod: only runID's objects and legacy objects
// with no run label are candidates (k8sRunMatches), as deleteRun's pod-gone
// branch keeps another run's objects. Without this a delete naming an
// older run would remove the Secrets a newer run's start created before its
// pod. An empty runID selects by name and project only, as before.
//
// Per-run objects (k8sAgentObjectNames, ptone/scion#3101) name their pod in
// the scion.pod_name annotation, since the object name may be truncated.
// In addition, a stale per-run object of a run other than runID
// (staleRunObject) is removed when its pod is gone or belongs to another
// run: the backstop for a start that ended before its pod without its own
// cleanup (a broker that stopped). Legacy fixed names are never removed by
// age.
//
// Objects are looked up in the default namespace, or in every namespace
// when ListAllNamespaces is set, the same scope List uses to find pods. An
// agent started in another namespace (the scion.namespace label) with
// ListAllNamespaces off is therefore not found, and its objects are left
// in place rather than searched for.
func (r *KubernetesRuntime) CleanupAgentResources(ctx context.Context, agentName, projectID, runID string) error {
	if agentName == "" || projectID == "" {
		return nil
	}
	if runID != "" {
		if err := validateRunIDLabel(runID); err != nil {
			return err
		}
	}
	return r.cleanupAgentResourcesSelected(ctx, agentName, runID, map[string]string{
		"scion.name":               agentName,
		projectkeys.LabelProjectID: projectID,
	})
}

// CleanupOwnedAgentResources is CleanupAgentResources limited to the
// objects carrying the owning flat Runtime Broker instance's reserved label
// (api.LabelRuntimeBrokerID = runtimeBrokerID); same kinds, same pod-gone
// rule and the same runID scoping (OwnedAgentResourceCleaner). An empty or
// invalid runtimeBrokerID is an error and nothing is deleted: there is no
// unscoped fallback. An invalid runID is an error as on the unscoped path.
func (r *KubernetesRuntime) CleanupOwnedAgentResources(ctx context.Context, agentName, projectID, runtimeBrokerID, runID string) error {
	if runtimeBrokerID == "" {
		return errors.New("owned agent cleanup: a Runtime Broker ID is required")
	}
	if errs := k8svalidation.IsValidLabelValue(runtimeBrokerID); len(errs) > 0 {
		return fmt.Errorf("owned agent cleanup: invalid Runtime Broker ID %q: %s", runtimeBrokerID, strings.Join(errs, "; "))
	}
	if agentName == "" || projectID == "" {
		return nil
	}
	if runID != "" {
		if err := validateRunIDLabel(runID); err != nil {
			return err
		}
	}
	return r.cleanupAgentResourcesSelected(ctx, agentName, runID, map[string]string{
		"scion.name":               agentName,
		projectkeys.LabelProjectID: projectID,
		api.LabelRuntimeBrokerID:   runtimeBrokerID,
	})
}

// cleanupAgentResourcesSelected removes the per-agent objects matching set
// that the rules of CleanupAgentResources allow for runID (already
// validated by the caller; empty selects by the set alone).
func (r *KubernetesRuntime) cleanupAgentResourcesSelected(ctx context.Context, agentName, runID string, set map[string]string) error {
	selector, err := labels.ValidatedSelectorFromSet(set)
	if err != nil {
		return fmt.Errorf("invalid agent selector: %w", err)
	}
	namespaces := r.listNamespaces()

	// removable reports whether an object may be removed (see the rules
	// above). A non-nil error means the pod lookup failed and the object
	// must be kept.
	removable := func(kind string, obj metav1.Object) (bool, error) {
		ns, objectName := obj.GetNamespace(), obj.GetName()
		objRun := obj.GetLabels()[api.LabelRunID]
		perRun := isPerRunObjectName(objectName)
		// A stale per-run object of another run (staleRunObject) may go
		// when its pod is gone or belongs to another run; it is never one
		// of runID.
		staleOther := perRun && objRun != "" && objRun != runID && r.staleRunObject(obj)
		if runID != "" && !k8sRunMatches(objRun, runID) && !staleOther {
			return false, nil
		}
		var podName string
		if perRun {
			// Per-run names may be truncated: the pod name is in the
			// annotation. A per-run object has a run label.
			podName = obj.GetAnnotations()[annotationPodName]
			if podName == "" || objRun == "" || !perRunNameMatches(kind, objectName, podName, objRun) || !podBelongsToAgent(podName, agentName) {
				// The annotation must name this agent's pod, and the
				// object name must be that pod's name for its run (as
				// deleteAgentSecretsBySelector requires): never look up,
				// and act on the absence of, some other pod.
				return false, nil
			}
		} else {
			var ok bool
			if podName, ok = podNameForAgentObject(objectName); !ok {
				return false, nil
			}
		}
		pod, err := r.Client.Clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if err == nil {
			// The pod holding the name belongs to another run: it cannot
			// mount this run's per-run objects (they are named for their
			// own run), and never one it references is removed. Removable
			// then are the named run's own objects (a delete naming that
			// run) and stale objects of other runs.
			if !perRun || pod.Labels[api.LabelRunID] == objRun || podReferencesObject(pod, kind, objectName) {
				return false, nil
			}
			switch {
			case runID != "" && objRun == runID:
				runtimeLog().Info("Removing a per-run object of the named run while another run's pod holds the name",
					"kind", kind, "name", objectName, "namespace", ns, "run_id", runID, "pod_run_id", pod.Labels[api.LabelRunID])
				return true, nil
			case staleOther:
				runtimeLog().Info("Removing a stale per-run object of another run",
					"kind", kind, "name", objectName, "namespace", ns, "object_run_id", objRun, "run_id", runID,
					"created_at", obj.GetCreationTimestamp().UTC().Format(time.RFC3339),
					"deadline_offset", obj.GetAnnotations()[annotationStartDeadlineOffset])
				return true, nil
			}
			return false, nil
		}
		if k8serrors.IsNotFound(err) {
			// With no runID this also removes the per-run objects of a
			// start still before its pod: the delete wins over that start,
			// which is the intended outcome (its pod create then fails,
			// see verifyStartObjects, or its pod cannot mount them).
			return true, nil
		}
		return false, err
	}

	var errs []error
	for _, namespace := range namespaces {
		secrets, err := r.Client.Clientset.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to list agent Secrets: %w", err))
		} else {
			for i := range secrets.Items {
				s := &secrets.Items[i]
				ok, err := removable("Secret", s)
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to check pod for Secret %s/%s: %w", s.Namespace, s.Name, err))
					continue
				}
				if !ok {
					continue
				}
				err = r.Client.Clientset.CoreV1().Secrets(s.Namespace).Delete(ctx, s.Name, metav1.DeleteOptions{
					Preconditions: k8sUIDPrecondition(s.UID),
				})
				if k8serrors.IsConflict(err) {
					runtimeLog().Info("Left a per-agent object recreated under the same name since it was listed",
						"kind", "Secret", "name", s.Name, "agent", agentName, "namespace", s.Namespace, "run_id", runID)
					continue
				}
				if err != nil && !k8serrors.IsNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete Secret %s/%s: %w", s.Namespace, s.Name, err))
					continue
				}
				runtimeLog().Info("Removed per-agent object left after its pod was deleted",
					"kind", "Secret", "name", s.Name, "agent", agentName, "namespace", s.Namespace)
			}
		}

		// Run only creates a SecretProviderClass in GKE mode (see
		// cleanupAgentSecrets), and the CRD may not be installed otherwise.
		if r.GKEMode {
			spcs, err := r.Client.ListSecretProviderClasses(ctx, namespace, selector.String())
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to list agent SecretProviderClasses: %w", err))
			} else {
				for i := range spcs.Items {
					spc := &spcs.Items[i]
					ns, name := spc.GetNamespace(), spc.GetName()
					ok, err := removable("SecretProviderClass", spc)
					if err != nil {
						errs = append(errs, fmt.Errorf("failed to check pod for SecretProviderClass %s/%s: %w", ns, name, err))
						continue
					}
					if !ok {
						continue
					}
					err = r.Client.Dynamic().Resource(k8s.SecretProviderClassGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{
						Preconditions: k8sUIDPrecondition(spc.GetUID()),
					})
					if k8serrors.IsConflict(err) {
						runtimeLog().Info("Left a per-agent object recreated under the same name since it was listed",
							"kind", "SecretProviderClass", "name", name, "agent", agentName, "namespace", ns, "run_id", runID)
						continue
					}
					if err != nil && !k8serrors.IsNotFound(err) {
						errs = append(errs, fmt.Errorf("failed to delete SecretProviderClass %s/%s: %w", ns, name, err))
						continue
					}
					runtimeLog().Info("Removed per-agent object left after its pod was deleted",
						"kind", "SecretProviderClass", "name", name, "agent", agentName, "namespace", ns)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// createAuthFileSecret creates a K8s Secret containing ResolvedAuth file contents
// so that auth files can be projected into pods via volume mounts instead of hostPath.
func (r *KubernetesRuntime) createAuthFileSecret(ctx context.Context, namespace, agentName string, files []api.FileMapping, labels map[string]string) error {
	return r.createAuthFileSecretWithHooks(ctx, namespace, agentName, files, labels, launchHooks{})
}

// createAuthFileSecretWithHooks is createAuthFileSecret with an async
// launch's hooks: hooks.checkpoint runs immediately before the create, and
// hooks.created receives the created Secret's UID (design
// t1-async-create-v11.md §3.8.3, §3.8.4).
func (r *KubernetesRuntime) createAuthFileSecretWithHooks(ctx context.Context, namespace, agentName string, files []api.FileMapping, labels map[string]string, hooks launchHooks) error {
	runID := labels[api.LabelRunID]
	secretName := k8sAgentObjectNames(agentName, runID).Auth
	data := make(map[string][]byte)

	for i, f := range files {
		if f.SourcePath == "" {
			continue
		}
		content, err := os.ReadFile(f.SourcePath)
		if err != nil {
			return fmt.Errorf("failed to read auth file %s: %w", f.SourcePath, err)
		}
		keyName := fmt.Sprintf("auth-file-%d", i)
		data[keyName] = content
	}

	secretLabels := launchChildLabels(agentName, labels)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   namespace,
			Labels:      secretLabels,
			Annotations: r.objectAnnotations(ctx, agentName, runID),
		},
		Data: data,
	}

	if err := hooks.checkpoint(ctx, CheckpointStepSecrets); err != nil {
		return err
	}
	created, err := r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		if rerr := r.replaceExistingAgentObject(ctx, api.ResourceKindSecret, namespace, secretName, labels[api.LabelRunID]); rerr != nil {
			return fmt.Errorf("failed to create auth secret: %w", rerr)
		}
		created, err = r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("failed to create auth secret: %w", err)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindSecret, Namespace: namespace, Name: secretName, UID: string(created.UID)})
	return nil
}

// createGitSSHSecretWithHooks creates a dedicated per-agent Kubernetes Secret
// holding the project's SSH git key material (id, known_hosts, remote) so
// kubelet mounts it into the pod on a tmpfs-backed Secret volume.
func (r *KubernetesRuntime) createGitSSHSecretWithHooks(ctx context.Context, namespace, agentName string, gitSSH *api.ProvisionGitSSH, labels map[string]string, hooks launchHooks) error {
	runID := labels[api.LabelRunID]
	secretName := k8sAgentObjectNames(agentName, runID).GitSSH
	keyBytes := []byte(gitSSH.Key)
	if len(keyBytes) > 0 && keyBytes[len(keyBytes)-1] != '\n' {
		keyBytes = append(keyBytes, '\n')
	}
	khBytes := []byte(gitSSH.KnownHosts)
	if len(khBytes) > 0 && khBytes[len(khBytes)-1] != '\n' {
		khBytes = append(khBytes, '\n')
	}
	data := map[string][]byte{
		stagedsecrets.GitSSHKeyFile:        keyBytes,
		stagedsecrets.GitSSHKnownHostsFile: khBytes,
	}
	if remote := strings.TrimSpace(gitSSH.Remote); remote != "" {
		data[stagedsecrets.GitSSHRemoteFile] = []byte(remote + "\n")
	}

	secretLabels := launchChildLabels(agentName, labels)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   namespace,
			Labels:      secretLabels,
			Annotations: r.objectAnnotations(ctx, agentName, runID),
		},
		Data: data,
	}

	if err := hooks.checkpoint(ctx, CheckpointStepSecrets); err != nil {
		return err
	}
	created, err := r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if k8serrors.IsAlreadyExists(err) {
		if rerr := r.replaceExistingAgentObject(ctx, api.ResourceKindSecret, namespace, secretName, labels[api.LabelRunID]); rerr != nil {
			return fmt.Errorf("failed to create git ssh secret: %w", rerr)
		}
		created, err = r.Client.Clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("failed to create git ssh secret: %w", err)
	}
	hooks.created(api.ResourceHandle{Kind: api.ResourceKindSecret, Namespace: namespace, Name: secretName, UID: string(created.UID)})
	return nil
}

// --- Generalized project RWX claim helpers (N2-5) ---
//
// These helpers manage project-scoped PVCs for both shared directories and
// (future) workspace claims. The naming convention and lifecycle are identical;
// only the label selector differs.
//
// When backend=nfs, shared dirs are served from the workspace NFS PVC via
// subPath (e.g., "projects/<pid>/shared-dirs/<name>") and do NOT need their
// own PVC — the NFS volume already provides RWX access. PVC creation
// short-circuits for NFS.

// projectRWXClaimName returns a deterministic PVC name for a project-scoped
// RWX claim. Usable for shared dirs ("shared") and workspace claims ("workspace").
// PVCs are project-scoped (not agent-scoped), so multiple agents share the same PVC.
func projectRWXClaimName(projectName, claimType, dirName string) string {
	return fmt.Sprintf("scion-%s-%s-%s", claimType, projectName, dirName)
}

// sharedDirPVCName returns the deterministic PVC name for a project shared directory.
// This is a convenience wrapper around projectRWXClaimName for backward compatibility.
func sharedDirPVCName(projectName, dirName string) string {
	return projectRWXClaimName(projectName, "shared", dirName)
}

// effectiveDefaultNamespace returns the trimmed DefaultNamespace, falling back
// to "default" when empty or whitespace-only so an uninitialized or blank
// DefaultNamespace never silently broadens API calls to metav1.NamespaceAll.
func (r *KubernetesRuntime) effectiveDefaultNamespace() string {
	if ns := strings.TrimSpace(r.DefaultNamespace); ns != "" {
		return ns
	}
	return "default"
}

// runNamespace resolves the target namespace for config and reports its
// override source ("" when DefaultNamespace is used). Precedence:
//  1. config.Labels["scion.namespace"]
//  2. config.Labels["namespace"]
//  3. config.Kubernetes.Namespace
//  4. r.effectiveDefaultNamespace()
//
// Surrounding whitespace is trimmed; empty or whitespace-only values fall
// through to the next source.
func (r *KubernetesRuntime) runNamespace(config RunConfig) (namespace, source string) {
	if ns := strings.TrimSpace(config.Labels["scion.namespace"]); ns != "" {
		return ns, `label "scion.namespace"`
	}
	if ns := strings.TrimSpace(config.Labels["namespace"]); ns != "" {
		return ns, `label "namespace"`
	}
	if config.Kubernetes != nil {
		if ns := strings.TrimSpace(config.Kubernetes.Namespace); ns != "" {
			return ns, "kubernetes.namespace"
		}
	}
	return r.effectiveDefaultNamespace(), ""
}

// isNamespaceAllowed reports whether ns is permitted as a placement target on
// this runtime: effectiveDefaultNamespace() is always permitted, and any other
// namespace requires an explicit entry in AllowedNamespaces. ListAllNamespaces
// controls read visibility only and never grants cross-namespace write
// permission.
func (r *KubernetesRuntime) isNamespaceAllowed(ns string) bool {
	if ns == r.effectiveDefaultNamespace() {
		return true
	}
	for _, allowed := range r.AllowedNamespaces {
		if strings.TrimSpace(allowed) == ns {
			return true
		}
	}
	return false
}

// isExplicitOperationNamespaceAllowed reports whether an explicit "ns/pod"
// operation (Delete, GetLogs, Exec, Attach, GetWorkspacePath) may target ns:
// permitted when ns is in DefaultNamespace/AllowedNamespaces, or when
// ListAllNamespaces is enabled (which legitimately lists pods in other
// namespaces for stop/delete/logs/exec).
func (r *KubernetesRuntime) isExplicitOperationNamespaceAllowed(ns string) bool {
	return r.isNamespaceAllowed(ns) || r.ListAllNamespaces
}

// resolveRunNamespace resolves and validates the target namespace for Run,
// LegacySharedDirClaimWarnings, and ResolveKubernetesIdentity. The resolved
// namespace must be a valid Kubernetes DNS-1123 label, GCP identity mode
// "block" pods stay pinned to effectiveDefaultNamespace(), and any override
// differing from effectiveDefaultNamespace() must be explicitly permitted by
// AllowedNamespaces (fail closed).
func (r *KubernetesRuntime) resolveRunNamespace(config RunConfig) (string, error) {
	ns, source := r.runNamespace(config)
	if errs := k8svalidation.IsDNS1123Label(ns); len(errs) > 0 {
		if source == "" {
			source = "runtimes.<name>.namespace"
		}
		return "", fmt.Errorf("invalid kubernetes namespace %q (from %s): %s", ns, source, strings.Join(errs, "; "))
	}
	defaultNS := r.effectiveDefaultNamespace()
	if config.KubernetesBlockIdentity && source != "" && ns != defaultNS {
		return "", fmt.Errorf(
			"kubernetes namespace %q (from %s) is not allowed for GCP identity mode \"block\": pods must run in the runtime default namespace %q",
			ns, source, defaultNS,
		)
	}
	if source != "" && !r.isNamespaceAllowed(ns) {
		return "", fmt.Errorf(
			"kubernetes namespace %q (from %s) is not allowed: runtime default namespace is %q; configure runtimes.<name>.allowed_namespaces to permit cross-namespace placement",
			ns, source, defaultNS,
		)
	}
	return ns, nil
}

// managedNamespaces returns the deduplicated, ordered list of non-empty
// namespaces managed by this runtime: effectiveDefaultNamespace() followed by
// any non-empty entries in AllowedNamespaces. It never returns [""].
func (r *KubernetesRuntime) managedNamespaces() []string {
	seen := make(map[string]struct{}, 1+len(r.AllowedNamespaces))
	out := make([]string, 0, 1+len(r.AllowedNamespaces))
	add := func(ns string) {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			return
		}
		if _, dup := seen[ns]; dup {
			return
		}
		seen[ns] = struct{}{}
		out = append(out, ns)
	}
	add(r.effectiveDefaultNamespace())
	for _, ns := range r.AllowedNamespaces {
		add(ns)
	}
	return out
}

// listNamespaces returns the namespace arguments to pass to Kubernetes List
// calls: [""] when ListAllNamespaces is enabled, otherwise managedNamespaces().
func (r *KubernetesRuntime) listNamespaces() []string {
	if r.ListAllNamespaces {
		return []string{""}
	}
	return r.managedNamespaces()
}

// defaultSharedDirSize is the default PVC size when not specified in settings.
const defaultSharedDirSize = "10Gi"

// createSharedDirPVCs ensures PVCs exist for all declared shared directories.
// PVCs are project-scoped and persist across agent restarts. If a PVC already
// exists (from a previous agent in the same project), it is reused.
//
// On a shared backend (RunConfig.SharedDirStorage) every shared dir is
// served by subPath from the share's claim and needs no PVC of its own: this
// method is then a no-op. Per-dir claims exist only on the local backend.
func (r *KubernetesRuntime) createSharedDirPVCs(ctx context.Context, namespace string, config RunConfig) error {
	if len(config.SharedDirs) == 0 {
		return nil
	}
	if config.SharedDirStorage.Shared() {
		runtimeLog().Info("shared dirs served by subPath from the shared-dir storage claim, skipping PVC creation",
			"backend", config.SharedDirStorage.Backend, "shared_dir_count", len(config.SharedDirs))
		return nil
	}
	sharedDirs := config.SharedDirs

	projectID := projectkeys.ProjectIDFromLabels(config.Labels)

	projectName := projectkeys.ProjectNameFromLabels(config.Labels)
	if projectName == "" {
		return fmt.Errorf("cannot create shared dir PVCs: missing scion.project label")
	}

	policy := sharedDirClaimPolicyFor(config.Kubernetes)
	size := defaultSharedDirSize
	if config.Kubernetes != nil && config.Kubernetes.SharedDirSize != "" {
		size = config.Kubernetes.SharedDirSize
	}

	storageQuantity, err := parseResourceSafe(size, "shared_dir_size")
	if err != nil {
		return err
	}

	for _, sd := range sharedDirs {
		if err := r.ensureProjectRWXClaim(ctx, namespace, projectName, projectID, sd.Name, policy, storageQuantity); err != nil {
			return err
		}
	}

	return nil
}

// warnOnStorageClassMismatch logs a warning when a reused claim's storage
// class differs from the requested (non-empty) one. Existing claims are
// never changed, so a new class only applies to newly created claims; the
// warning makes that visible, with the phase when the claim is still Pending
// (for example because its class cannot provision ReadWriteMany volumes).
func warnOnStorageClassMismatch(pvc *corev1.PersistentVolumeClaim, requested string) {
	existing, pending, differs := storageClassMismatch(pvc, requested)
	if !differs {
		return
	}
	args := []any{"pvc", pvc.Name, "existing_storage_class", existing, "requested_storage_class", requested}
	if pending {
		args = append(args, "phase", string(corev1.ClaimPending))
	}
	runtimeLog().Warn("Reusing existing shared-dir PVC whose storage class differs from the requested class; existing claims are not changed", args...)
}

// storageClassMismatch reports whether claim pvc's storage class differs
// from the requested (non-empty) class, with the claim's class (empty when
// it names none) and whether the claim is still Pending. A nil claim or an
// empty requested class never differs. It is the comparison both the
// start-time warning (warnOnStorageClassMismatch) and the doctor's
// shared-dir-claim-classes check use.
func storageClassMismatch(pvc *corev1.PersistentVolumeClaim, requested string) (existing string, pending, differs bool) {
	if pvc == nil || requested == "" {
		return "", false, false
	}
	if pvc.Spec.StorageClassName != nil {
		existing = *pvc.Spec.StorageClassName
	}
	return existing, pvc.Status.Phase == corev1.ClaimPending, existing != requested
}

// ensureProjectRWXClaim is the idempotent get-or-create core for project-scoped
// RWX PVCs. It creates a PVC with a deterministic name if one does not already
// exist. Used by both shared-dir and (future) workspace claim paths.
//
// An existing claim (including one created concurrently by another agent start
// between Get and Create) is reused as it is, with no policy needed, unless it
// is labelled for a different project, which refuses the start. An existing
// claim without a project ID label (one made by hand) is reused with a
// warning. A claim that does not exist is created only when policy allows
// it (sharedDirClaimPolicy.createSpec); otherwise the start is refused with
// an error naming the settings that fix it, and nothing is created.
func (r *KubernetesRuntime) ensureProjectRWXClaim(
	ctx context.Context,
	namespace, projectName, projectID, dirName string,
	policy sharedDirClaimPolicy,
	storageQuantity resource.Quantity,
) error {
	pvcName := sharedDirPVCName(projectName, dirName)

	// Check if PVC already exists (project-scoped, may have been created by another agent)
	existing, err := r.Client.Clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
	if err == nil {
		return reuseProjectRWXClaim(existing, namespace, pvcName, projectID, dirName, policy)
	}
	if !k8serrors.IsNotFound(err) {
		return fmt.Errorf("checking shared-dir claim %s/%s: %w", namespace, pvcName, err)
	}

	storageClass, err := policy.createSpec()
	if err != nil {
		return sharedDirClaimUnresolvedError(dirName, namespace, pvcName)
	}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: namespace,
			Labels: map[string]string{
				"scion.shared-dir": dirName,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: storageQuantity,
				},
			},
		},
	}

	for k, v := range projectkeys.ProjectNameLabels(projectName) {
		pvc.Labels[k] = v
	}
	if projectID != "" {
		for k, v := range projectkeys.ProjectIDLabels(projectID) {
			pvc.Labels[k] = v
		}
	}

	pvc.Spec.StorageClassName = storageClass

	runtimeLog().Info("Creating project RWX PVC", "pvc", pvcName, "dir", dirName, "storage", storageQuantity.String())
	if _, err := r.Client.Clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			existing, getErr := r.Client.Clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
			if getErr != nil {
				return fmt.Errorf("reading concurrently created shared-dir claim %s/%s: %w", namespace, pvcName, getErr)
			}
			return reuseProjectRWXClaim(existing, namespace, pvcName, projectID, dirName, policy)
		}
		return fmt.Errorf("failed to create project RWX PVC %q: %w", pvcName, err)
	}

	return nil
}

func reuseProjectRWXClaim(
	existing *corev1.PersistentVolumeClaim,
	namespace, pvcName, projectID, dirName string,
	policy sharedDirClaimPolicy,
) error {
	claimProjectID := projectkeys.ProjectIDFromLabels(existing.Labels)
	switch {
	case claimProjectID == "":
		runtimeLog().Warn("Reusing shared-dir claim without a project ID label; it is used as is",
			"pvc", pvcName, "namespace", namespace, "dir", dirName, "project_id", projectID)
	case projectID != "" && claimProjectID != projectID:
		return sharedDirClaimOtherProjectError(dirName, namespace, pvcName, claimProjectID, projectID)
	default:
		runtimeLog().Info("Project RWX PVC already exists, reusing", "pvc", pvcName, "dir", dirName)
	}
	warnOnStorageClassMismatch(existing, policy.Class)
	return nil
}

// KubernetesWorkloadIdentityNodeLabel is the GKE node label set to "true"
// on nodes in GKE Workload Identity node pools.
// A GCP identity "block" pod requires it as a node selector: on a node pool
// without Workload Identity a pod can use the node's own service account.
const KubernetesWorkloadIdentityNodeLabel = "iam.gke.io/gke-metadata-server-enabled"

// applyKubernetesBlockIdentity applies the GCP identity "block" pod settings
// (ptone/scion#4034): the Kubernetes API token is not mounted, and the pod
// may only schedule onto Workload Identity nodes. The node selector is
// merged into a copy of any existing one, overriding a conflicting value for
// the Workload Identity label. The ServiceAccount is set by the caller.
//
// This does not remove the pod's GCP identity: on a Workload Identity node
// pool every ServiceAccount receives a federated token. It is zero-privilege
// only while no IAM grant names the ServiceAccount, its namespace, or the
// cluster or pool principal sets (see the Kubernetes identity docs).
func applyKubernetesBlockIdentity(pod *corev1.Pod) {
	automount := false
	pod.Spec.AutomountServiceAccountToken = &automount
	selector := make(map[string]string, len(pod.Spec.NodeSelector)+1)
	for k, v := range pod.Spec.NodeSelector {
		selector[k] = v
	}
	selector[KubernetesWorkloadIdentityNodeLabel] = "true"
	pod.Spec.NodeSelector = selector
}

// k8sStartCmdEnv is the env var that carries the path to the pod's start
// command file to the gate script in buildPod. buildPod skips the name in
// config.Env and in the env-type secrets, so neither replaces the runtime's
// entry.
const k8sStartCmdEnv = "SCION_START_CMD"

// k8sStartCommand builds the full tmux startup command for a Kubernetes pod.
// Run writes this script to an agent-private file inside the pod (at
// startCmdContainerPath) before signaling the startup gate, while buildPod
// sets SCION_START_CMD to that file path only.
func k8sStartCommand(config RunConfig) (string, error) {
	// nfsHome is the value that decides the NFS agent-home mount below. A
	// pod-local home (no NFS home) is lost when the pod is deleted, so a
	// resume has no harness session to continue: let it fall back to a
	// fresh start instead of exiting (ptone/scion#2665).
	nfsHome, err := nfsHomePod(config)
	if err != nil {
		return "", err
	}
	cmdLine, ok := harnessCmdLine(config, harnessCmdLineOptions{FreshStartOnFailedResume: !nfsHome})
	if !ok {
		cmdLine = "sleep infinity"
	}
	// Wrap the harness so it records its real exit code to a fixed file (see
	// tmuxAgentWindowCmd for rationale). `sciontool init` reads this to
	// report crashes accurately. K8s provides PID 1 a TTY, so attach like
	// Docker/Podman (see buildCommonRunArgs).
	agentWindowCmd := tmuxAgentWindowCmdForConfig("sh", cmdLine, config)
	return buildTmuxStartCmd(agentWindowCmd, tmuxAttachSession), nil
}

func (r *KubernetesRuntime) buildPod(namespace string, config RunConfig) (*corev1.Pod, error) {
	if err := checkImageVolumeLaunch(config.Volumes, r.Name()); err != nil {
		return nil, err
	}
	// The pod's annotations start from a copy, so the annotations added
	// below do not modify the caller's config.Annotations.
	config.Annotations = maps.Clone(config.Annotations)

	// nfsHome is the value that decides the NFS agent-home mount below.
	nfsHome, err := nfsHomePod(config)
	if err != nil {
		return nil, err
	}
	var cmd []string
	startCmdPath := startCmdContainerPath(config.UnixUsername)
	// --- K8s Startup Gate ---
	//
	// Unlike Docker/Podman where volumes are bind-mounted before the container
	// starts, K8s requires the pod to be running before we can exec into it to
	// sync files (home directory, workspace). This creates a chicken-and-egg
	// problem: the container process (sciontool init → tmux → harness) needs
	// dotfiles like .zshrc, .tmux.conf, and .gemini/settings.json to be
	// present at launch, but we can only copy them into a running container.
	//
	// Solution: the pod command starts with a lightweight gate loop that polls
	// for a marker file (/tmp/.scion-home-ready). The broker syncs home +
	// workspace, fixes ownership, writes the start command to an agent-private
	// file at $SCION_START_CMD, then creates the marker. The gate detects it
	// and exec's the real entrypoint (sciontool init -- sh "$SCION_START_CMD")
	// with all files already in place.
	//
	// SCION_START_CMD carries only the file path, never the start command text.
	//
	// Flow:
	//   1. Pod starts → gate loop (polling /tmp/.scion-home-ready)
	//   2. Broker syncs home dir → syncs workspace → chowns files
	//   3. Broker writes start command file (0600) → creates /tmp/.scion-home-ready
	//   4. Gate detects marker → exec sciontool init -- sh "$SCION_START_CMD"
	//   5. sciontool init sets up user, drops privileges, launches tmux
	//
	gateCmd := `while [ ! -f /tmp/.scion-home-ready ]; do sleep 0.2; done; exec sciontool init -- sh "$SCION_START_CMD"`
	cmd = []string{"sh", "-c", gateCmd}

	// Env Resolution follows the Docker order (buildCommonRunArgs).
	// Kubernetes keeps the last entry for a duplicated name (dedupeEnvVars
	// below), so for a name set by more than one source the later source
	// in this list wins: resolved auth, the harness env, config.Env, then
	// the env-type secrets. The runtime keys set further down win over all
	// of them, and the template fallback fills only names none of them set.
	var envVars []corev1.EnvVar
	withheld := newHookWithheldTracker(config)
	appendEnv := func(ev corev1.EnvVar, isWithheld bool) {
		envVars = append(envVars, ev)
		withheld.Record(ev.Name, isWithheld)
	}

	// Resolved auth env is the lowest source (resolvedAuthEnvEntries: sorted,
	// an empty value skipped).
	for _, e := range resolvedAuthEnvEntries(config.ResolvedAuth, nil) {
		k, v, _ := strings.Cut(e, "=")
		appendEnv(corev1.EnvVar{Name: k, Value: v}, false)
	}

	// Path to the agent-private start command file, consumed by the gate script above.
	appendEnv(corev1.EnvVar{Name: k8sStartCmdEnv, Value: startCmdPath}, false)

	// Harness env (system prompt, agent name, etc.) with the Docker rules
	// (harnessEnvEntriesWithSource): GetTelemetryEnv wins over GetEnv when
	// telemetry is enabled, and an empty value is skipped.
	for _, e := range harnessEnvEntriesWithSource(config, config.HomeDir) {
		appendEnv(corev1.EnvVar{Name: e.Key, Value: e.Value}, e.FromTemplate)
	}

	for _, e := range config.Env {
		// Parse "KEY=VALUE"
		if name, value, ok := strings.Cut(e, "="); ok {
			// The start command stays the runtime's, as on Docker, where
			// the merged environment never replaces it.
			if name == k8sStartCmdEnv {
				continue
			}
			appendEnv(corev1.EnvVar{Name: name, Value: value}, withheld.IsConfigHC(name))
		}
	}

	// An env-type secret is skipped for a name config.Env sets, as in
	// buildCommonRunArgs, and for SCION_START_CMD. With the config.Env skip
	// above, neither the merged environment nor a secret replaces the pod's
	// start command. A secret wins over resolved auth and the harness env,
	// which are therefore not in this set.
	envVarNames := map[string]struct{}{k8sStartCmdEnv: {}}
	for _, e := range config.Env {
		if name, _, ok := strings.Cut(e, "="); ok {
			envVarNames[name] = struct{}{}
		}
	}

	// Secret and auth-file mounting. Every file these volumes deliver comes
	// from k8sFileProjections. Targets inside the agent home are not mounted
	// directly: their volume is mounted under k8sFileStagingRoot and
	// placeK8sHomeFiles copies the files into the home after the home sync,
	// so no root-owned mount directory is created inside the home (see
	// k8s_file_placement.go). Targets outside the home keep a subPath mount.
	var extraVolumes []corev1.Volume
	var extraVolumeMounts []corev1.VolumeMount

	containerHome := util.GetHomeDir(config.UnixUsername)
	fileProjections := r.k8sFileProjections(config)
	if err := checkK8sHomeFileTargets(r.k8sHomeFilePlacements(config)); err != nil {
		return nil, err
	}
	usedVolumes := map[string]bool{}
	var agentSecretItems []corev1.KeyToPath
	for _, p := range fileProjections {
		usedVolumes[p.Volume] = true
		if p.Volume == k8sAgentSecretsVolume {
			agentSecretItems = append(agentSecretItems, corev1.KeyToPath{Key: p.Key, Path: p.Key})
		}
		if placedInK8sHome(p.Target, config.UnixUsername) {
			continue
		}
		extraVolumeMounts = append(extraVolumeMounts, corev1.VolumeMount{
			Name:      p.Volume,
			MountPath: p.Target,
			SubPath:   p.Key,
			ReadOnly:  true,
		})
	}

	// The per-agent object names: per-run names for a start with a run ID,
	// the fixed names without one (ptone/scion#3101). Only the Secret and
	// SecretProviderClass references below use them; volume and env var
	// names stay fixed.
	objectNames := k8sAgentObjectNames(config.Name, config.Labels[api.LabelRunID])

	// gitTokenRef is the agent container's secretKeyRef for the project's
	// git token, when it has one. The cloning workspace-provision init
	// container below gets the same reference.
	var gitTokenRef *corev1.SecretKeySelector
	if len(config.ResolvedSecrets) > 0 {
		agentSecretName := objectNames.Secret

		if r.useGKESecretsPath(config) {
			// GKE hybrid path: CSI volume for file-type secrets, secretKeyRef
			// to K8s Secret (scion-agent-{name}) for env vars. The managed
			// SM add-on cannot sync secretObjects, so env vars reference the
			// Hub-created K8s Secret instead of the CSI-synced -env secret.
			spcName := objectNames.SPC

			// Add CSI volume (required for file-type secret mounts).
			// GKE's managed add-on registers the driver as
			// "secrets-store-gke.csi.k8s.io"; the upstream open-source
			// driver uses "secrets-store.csi.x-k8s.io".
			csiDriverName := "secrets-store.csi.x-k8s.io"
			if r.GKEMode {
				csiDriverName = "secrets-store-gke.csi.k8s.io"
			}
			extraVolumes = append(extraVolumes, corev1.Volume{
				Name: k8sSecretsStoreVolume,
				VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{
						Driver:   csiDriverName,
						ReadOnly: boolPtr(true),
						VolumeAttributes: map[string]string{
							"secretProviderClass": spcName,
						},
					},
				},
			})
			extraVolumeMounts = append(extraVolumeMounts, corev1.VolumeMount{
				Name:      k8sSecretsStoreVolume,
				MountPath: k8sStagingDir(k8sSecretsStoreVolume),
				ReadOnly:  true,
			})

			for _, s := range config.ResolvedSecrets {
				if s.Type == "environment" {
					if _, collides := envVarNames[s.Target]; collides || reservedAgentEnvName(s.Target) {
						continue
					}
					appendEnv(corev1.EnvVar{
						Name: s.Target,
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: agentSecretName},
								Key:                  s.Name,
							},
						},
					}, false)
					envVarNames[s.Target] = struct{}{}
					if s.Target == provision.GitTokenEnv {
						gitTokenRef = &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: agentSecretName},
							Key:                  s.Name,
						}
					}
				}
			}
		} else {
			// Fallback path: K8s Secret with secretKeyRef for env, and a
			// Secret volume for file-type secrets. The
			// volume projects only the file keys, not the env values.
			for _, s := range config.ResolvedSecrets {
				if s.Type == "environment" {
					if _, collides := envVarNames[s.Target]; collides || reservedAgentEnvName(s.Target) {
						continue
					}
					appendEnv(corev1.EnvVar{
						Name: s.Target,
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: agentSecretName},
								Key:                  s.Name,
							},
						},
					}, false)
					envVarNames[s.Target] = struct{}{}
					if s.Target == provision.GitTokenEnv {
						gitTokenRef = &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: agentSecretName},
							Key:                  s.Name,
						}
					}
				}
			}

			if usedVolumes[k8sAgentSecretsVolume] {
				extraVolumes = append(extraVolumes, corev1.Volume{
					Name: k8sAgentSecretsVolume,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: agentSecretName,
							Items:      agentSecretItems,
						},
					},
				})
				extraVolumeMounts = append(extraVolumeMounts, corev1.VolumeMount{
					Name:      k8sAgentSecretsVolume,
					MountPath: k8sStagingDir(k8sAgentSecretsVolume),
					ReadOnly:  true,
				})
			}
		}
	}

	// ResolvedAuth files are applied when present (they compose with
	// ResolvedSecrets; its env entries are emitted first, above). Auth files
	// are injected via a K8s Secret rather than hostPath for portability.
	if config.ResolvedAuth != nil {
		if len(config.ResolvedAuth.Files) > 0 {
			extraVolumes = append(extraVolumes, corev1.Volume{
				Name: k8sAuthFilesVolume,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: objectNames.Auth,
					},
				},
			})
			if usedVolumes[k8sAuthFilesVolume] {
				extraVolumeMounts = append(extraVolumeMounts, corev1.VolumeMount{
					Name:      k8sAuthFilesVolume,
					MountPath: k8sStagingDir(k8sAuthFilesVolume),
					ReadOnly:  true,
				})
			}
		}
	}

	// Project SSH git key material is mounted from a dedicated Secret volume
	// (tmpfs-backed by kubelet). Secret volume files are owned by root:<fsGroup>
	// while the pod runs as non-root RunAsUser (1000), so id uses mode 0440
	// (readable via fsGroup, world-unreadable; accepted by OpenSSH because the
	// file owner uid 0 differs from the agent uid 1000) and known_hosts/remote
	// use mode 0444.
	if hasGitSSH(config.GitSSH) {
		keyMode := int32(0o440)
		pubMode := int32(0o444)
		gitSSHItems := []corev1.KeyToPath{
			{Key: stagedsecrets.GitSSHKeyFile, Path: stagedsecrets.GitSSHKeyFile, Mode: &keyMode},
			{Key: stagedsecrets.GitSSHKnownHostsFile, Path: stagedsecrets.GitSSHKnownHostsFile, Mode: &pubMode},
		}
		if strings.TrimSpace(config.GitSSH.Remote) != "" {
			gitSSHItems = append(gitSSHItems, corev1.KeyToPath{
				Key:  stagedsecrets.GitSSHRemoteFile,
				Path: stagedsecrets.GitSSHRemoteFile,
				Mode: &pubMode,
			})
		}
		extraVolumes = append(extraVolumes, corev1.Volume{
			Name: k8sGitSSHVolume,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: objectNames.GitSSH,
					Items:      gitSSHItems,
				},
			},
		})
		extraVolumeMounts = append(extraVolumeMounts, corev1.VolumeMount{
			Name:      k8sGitSSHVolume,
			MountPath: k8sGitSSHDir,
			ReadOnly:  true,
		})
	}

	// Inject GCP telemetry credential path if the well-known secret is present
	if credPath := findGCPTelemetryCredentialPath(config.ResolvedSecrets, containerHome); credPath != "" {
		// NFS-home pods point at the staged file rather than its home link.
		if staged := r.k8sStagedPathFor(config, telemetryGCPCredentialsSecretName); nfsHome && staged != "" {
			credPath = staged
		}
		appendEnv(corev1.EnvVar{Name: telemetryGCPCredentialsEnvVar, Value: credPath}, false)
	}

	// NFS-home pods: the memory-backed directory and the env vars that
	// locate the staged files and harness directories (k8s_nfs_home.go).
	if nfsHome {
		memVolume, memMount := nfsHomeVolume()
		extraVolumes = append(extraVolumes, memVolume)
		extraVolumeMounts = append(extraVolumeMounts, memMount)
		nfsEnv, err := r.nfsHomeEnv(config)
		if err != nil {
			return nil, err
		}
		for _, ev := range nfsEnv {
			appendEnv(ev, false)
		}
	}

	// Pass host user UID/GID for container user synchronization
	appendEnv(corev1.EnvVar{Name: "SCION_HOST_UID", Value: fmt.Sprintf("%d", os.Getuid())}, false)
	appendEnv(corev1.EnvVar{Name: "SCION_HOST_GID", Value: fmt.Sprintf("%d", os.Getgid())}, false)
	appendEnv(corev1.EnvVar{Name: "HOME", Value: containerHome}, false)
	appendEnv(corev1.EnvVar{Name: "USER", Value: config.UnixUsername}, false)
	appendEnv(corev1.EnvVar{Name: "LOGNAME", Value: config.UnixUsername}, false)

	// Worktree-per-agent on NFS: the agent works in its own worktree at
	// /repo-root/worktrees/<agent name>, not at /workspace. Point sciontool
	// init's workspace path there, so its clone step looks at (and, with an
	// older init container that does not add worktrees, fills) the agent's
	// own directory. Appended last so it wins over any earlier value.
	nfsWorktree := config.NFSWorktreeName != "" && nfsInitContainerInjected(config)
	if nfsWorktree {
		appendEnv(corev1.EnvVar{Name: "SCION_WORKSPACE_PATH", Value: NFSWorktreeContainerPath(config.NFSWorktreeName)}, false)
	}

	// Resolve the container's resource requests/limits from the resolved
	// spec and kubernetes.resources. Default requests fill only resources
	// with neither a request nor a limit (see buildK8sResourceRequirements).
	// Resolved here, before de-duplication, so the Go runtime env derived
	// from the limits below goes through the same de-duplication path.
	var k8sResources *api.K8sResources
	if config.Kubernetes != nil {
		k8sResources = config.Kubernetes.Resources
	}
	containerResources, err := buildK8sResourceRequirements(config.Resources, k8sResources)
	if err != nil {
		return nil, err
	}

	// GOMAXPROCS/GOMEMLIMIT from the container limits, added last and only
	// for names no other source has set (see appendGoRuntimeEnvFromLimits).
	envVars = appendGoRuntimeEnvFromLimits(envVars, containerResources.Limits)

	// Env vars are assembled above from several sources (harness env, config.Env,
	// resolved auth, resolved secrets) that can legitimately overlap in name
	// (e.g. SCION_AGENT_NAME, GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_REGION).
	// De-duplicate, collapsing each name to its last occurrence in place
	// (except the $(NAME) case described in dedupeEnvVars), so every
	// $(VAR) reference in a retained entry resolves to the same value as
	// before de-duplication.
	envVars = dedupeEnvVars(envVars)

	// Security context: run agent pods as the image's non-root scion user.
	// FSGroup is branched by workspace backend (N2-4):
	//   - NFS backend: stable GID (default 1000) so files are writable across
	//     pods and nodes without per-start chown (design §9.1).
	//   - Local backend: host GID (today's behavior) so synced files remain
	//     writable by the broker user.
	fsGroupGID := int64(os.Getgid()) // default: host GID (local backend)
	if config.WorkspaceBackendName == "nfs" {
		fsGroupGID = int64(provision.DefaultOwnerID(config.NFSGID))
	}
	runAsNonRoot := true
	allowPrivilegeEscalation := false
	podSecurityContext := &corev1.PodSecurityContext{
		FSGroup:      &fsGroupGID,
		RunAsUser:    int64Ptr(K8sContainerUID),
		RunAsGroup:   int64Ptr(K8sContainerUID),
		RunAsNonRoot: &runAsNonRoot,
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
		SupplementalGroups: sharedDirSupplementalGroups(config, fsGroupGID),
	}
	// SCION_SUPPLEMENTAL_GIDS is broker-owned: drop any template, user env
	// or secret value, and set it to the nfs leaf gids the pod holds (its
	// supplementalGroups plus a leaf gid skipped there because it equals
	// fsGroup, which the pod holds through fsGroup), so sciontool clears the
	// umask group bits for nfs shared-dir writers (ptone/scion#3155). Pods start
	// as the agent user via runAsUser, so sciontool does no privilege drop
	// here; the variable only drives the umask.
	envVars = withSupplementalGIDsEnv(envVars, sharedDirGroups(config))
	withheld.Record(SupplementalGIDsEnvVar, false)

	// The template env fallback (ptone/scion#4524) is the last env step that
	// adds entries: only names no source above set (plain or secret-backed),
	// never a suppressed key.
	envVars = appendK8sFallbackEnv(envVars, config.FallbackEnv, config.SuppressedFallbackKeys)
	// A reserved name never reaches the container, whatever its source: the
	// drop runs after every step that adds entries.
	envVars = slices.DeleteFunc(envVars, func(ev corev1.EnvVar) bool { return reservedAgentEnvName(ev.Name) })
	withheld.DeleteReserved()
	// Emit the runtime-owned hook-withheld marker last, derived directly from
	// the winning provenance of the entries emitted above.
	if marker := withheld.Marker(); marker != "" {
		envVars = append(envVars, corev1.EnvVar{Name: envpolicy.HookWithheldEnvVar, Value: marker})
	}
	// Emit runtime-owned SCION_GIT_SSH_DIR after the reservedAgentEnvName drop
	// so no caller or secret env can spoof it.
	if hasGitSSH(config.GitSSH) {
		envVars = append(envVars, corev1.EnvVar{Name: stagedsecrets.GitSSHDirEnv, Value: k8sGitSSHDir})
	}

	// Determine image pull policy
	pullPolicy := corev1.PullIfNotPresent
	if config.Kubernetes != nil && config.Kubernetes.ImagePullPolicy != "" {
		switch config.Kubernetes.ImagePullPolicy {
		case "Always":
			pullPolicy = corev1.PullAlways
		case "Never":
			pullPolicy = corev1.PullNever
		case "IfNotPresent":
			pullPolicy = corev1.PullIfNotPresent
		default:
			return nil, fmt.Errorf("invalid imagePullPolicy %q: must be Always, IfNotPresent, or Never", config.Kubernetes.ImagePullPolicy)
		}
	}

	// Workspace volume: NFS-backed pods use a PVC+subPath for shared, persistent
	// storage isolated to the project subtree (design §5.1/§9.4), or, when
	// the share has no claim, one inline NFS volume per directory
	// (nfsPodVolumes). Local-backend pods keep the existing EmptyDir (zero
	// behavior change).
	var workspaceVolume corev1.Volume
	var workspaceVolumeMount corev1.VolumeMount
	var nfsVols *nfsPodVolumes
	if nfsWorkspaceOnShare(config) {
		nfsVols = newWorkspaceNFSPodVolumes(config)
		if !workspaceNFSShare(config).Inline() {
			if workspaceVolume, err = nfsVols.claimVolume(); err != nil {
				return nil, err
			}
		}
		if !workspaceNFSShare(config).Inline() || config.NFSAgentDirName == "" {
			// Inline, the shared workspace gets a volume only when a
			// container mounts it: not in the agent-directory layouts,
			// whose own mounts are added below.
			if workspaceVolumeMount, err = nfsVols.mount(nfsVolWorkspace, config.NFSSubPath, "/workspace", false); err != nil {
				return nil, err
			}
		}
	} else {
		workspaceVolume = corev1.Volume{
			Name: "workspace",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}
		workspaceVolumeMount = corev1.VolumeMount{
			Name:      "workspace",
			MountPath: "/workspace",
		}
	}
	// The agent container's workspace mounts and working directory. The
	// provisioning init container mounts initWorkspaceMount: the project's
	// shared checkout on NFS, or the agent's directory in clone-per-agent
	// mode.
	agentVolumeMounts := []corev1.VolumeMount{workspaceVolumeMount}
	agentWorkingDir := "/workspace"
	initWorkspaceMount := workspaceVolumeMount
	// provisionAgentDirMount is the provisioning container's mount of the
	// agent directory (clone-per-agent only), which the home mount guard
	// allows.
	var provisionAgentDirMount *corev1.VolumeMount
	nfsAgentDir := config.NFSAgentDirName != "" && nfsInitContainerInjected(config)
	if nfsAgentDir && nfsWorktree {
		return nil, fmt.Errorf("an agent cannot use both a worktree and its own workspace on the NFS workspace")
	}
	if nfsWorktree && nfsVols != nil && workspaceNFSShare(config).Inline() {
		// Run refuses this shape at start today; refusing it here as well
		// keeps it refused if that start check ever moves.
		return nil, errors.New("inline NFS volumes do not support worktree-per-agent yet")
	}
	if nfsAgentDir {
		// Clone-per-agent: the agent's own workspace at
		// <project>/agents/<agent name>/workspace, mounted at /workspace as
		// on the local runtimes; the agent container clones into it. The
		// init container mounts the agent's directory, so its lock and
		// sentinel stay outside the workspace.
		agentDirSubPath, err := NFSAgentDirSubPath(config.NFSSubPath, config.NFSAgentDirName)
		if err != nil {
			return nil, err
		}
		agentWorkspaceMount, err := nfsVols.mount(nfsVolWorkspace, filepath.Join(agentDirSubPath, provision.AgentWorkspaceDir), "/workspace", false)
		if err != nil {
			return nil, err
		}
		agentVolumeMounts = []corev1.VolumeMount{agentWorkspaceMount}
		if initWorkspaceMount, err = nfsVols.mount(nfsVolAgentDir, agentDirSubPath, "/workspace", false); err != nil {
			return nil, err
		}
		m := initWorkspaceMount
		provisionAgentDirMount = &m
	}
	if nfsWorktree {
		// Same layout as the local runtimes: the shared .git at
		// /repo-root/.git and the agent's worktree at
		// /repo-root/worktrees/<agent name>. The worktree's .git file points
		// at ../../.git/worktrees/<agent name> (relative paths), which
		// resolves inside this layout.
		gitSubPath, worktreeSubPath, err := nfsWorktreeSubPaths(config.NFSSubPath, config.NFSWorktreeName)
		if err != nil {
			return nil, err
		}
		agentWorkingDir = NFSWorktreeContainerPath(config.NFSWorktreeName)
		gitMount, err := nfsVols.mount(nfsVolGit, gitSubPath, "/repo-root/.git", false)
		if err != nil {
			return nil, err
		}
		worktreeMount, err := nfsVols.mount(nfsVolWorktree, worktreeSubPath, agentWorkingDir, false)
		if err != nil {
			return nil, err
		}
		agentVolumeMounts = []corev1.VolumeMount{gitMount, worktreeMount}
		// Read-only narrowing of the shared .git admin surface for the agent
		// container: hooks/info/objects-info/worktrees read-only, the agent's
		// own worktrees/<name>/ read-write. This shape is gated by the refusal in
		// Run today; the narrowing is kept here so the follow-up
		// that lifts the refusal (adding the per-agent private .git/config on the
		// export) needs no mount changes. The init container stays writable (it
		// provisions: clone + worktree add) and is hardened by pkg/provision's
		// SafeGitCommand/HostGitArgs instead.
		adminMounts, err := k8sNFSGitAdminMounts(nfsVols, gitSubPath, config.NFSWorktreeName)
		if err != nil {
			return nil, err
		}
		agentVolumeMounts = append(agentVolumeMounts, adminMounts...)
	}
	// Keep the in-project agents root of a shared /workspace mount out of
	// the agent's view (k8sWorkspaceAgentsExcluded). The worktree and
	// agent-dir layouts do not mount the shared workspace at /workspace.
	// Inline NFS pods have no single workspace volume: their per-directory
	// volumes are added once every container's mounts are known.
	var podVolumes []corev1.Volume
	if nfsVols == nil || !workspaceNFSShare(config).Inline() {
		podVolumes = []corev1.Volume{workspaceVolume}
	}
	agentsExcluded := false
	if !nfsAgentDir && !nfsWorktree {
		var maskTarget string
		nfsShared := nfsWorkspaceOnShare(config)
		agentsExcluded, maskTarget = k8sWorkspaceAgentsExcluded(config, nfsShared)
		// An NFS-shared workspace is mounted directly, so its project
		// configuration directory is mounted read-only over it, as on the
		// local runtimes. The local backend's per-pod copy is private to
		// the pod and is never synced back to the broker.
		if nfsShared {
			m, ok, err := k8sProjectConfigVolumeMount(config, nfsVols)
			if err != nil {
				return nil, err
			}
			if ok {
				agentVolumeMounts = append(agentVolumeMounts, m)
			}
		}
		if maskTarget != "" {
			podVolumes = append(podVolumes, k8sAgentsMaskPodVolume())
			agentVolumeMounts = append(agentVolumeMounts, corev1.VolumeMount{Name: k8sAgentsMaskVolume, MountPath: maskTarget})
		}
	}

	// NFS-home pods: the home volume and mount, and the home init
	// containers (k8s_nfs_home.go).
	var homeParts nfsHomePodParts
	if nfsHome {
		var workspaceShare NFSPodShare
		if nfsWorkspaceOnShare(config) {
			workspaceShare = workspaceNFSShare(config)
		}
		homeParts, err = r.nfsHomePodSpec(config, containerHome, workspaceShare)
		if err != nil {
			return nil, err
		}
		agentVolumeMounts = append(agentVolumeMounts, homeParts.mount)
	}

	podLabels := maps.Clone(config.Labels)
	delete(podLabels, k8sMetadataModeLabel)
	if mode := k8sMetadataModeLabelValue(config); mode != "" {
		if podLabels == nil {
			podLabels = make(map[string]string, 1)
		}
		podLabels[k8sMetadataModeLabel] = mode
	}

	podAnnotations := withScionAnnotation(
		withScionAnnotation(config.Annotations, k8sHomeStorageAnnotation, HomeStorageNFS, nfsHome),
		k8sWorkspaceAgentsAnnotation, "true", agentsExcluded,
	)
	var activeDeadlineSeconds *int64
	if !config.RunDeadline.IsZero() {
		podAnnotations = withScionAnnotation(podAnnotations, api.LabelRunDeadline, config.RunDeadline.UTC().Format(time.RFC3339), true)
		dur := config.RunDeadlineDuration
		if dur <= 0 {
			dur = time.Until(config.RunDeadline)
		}
		secs := int64(math.Ceil(dur.Seconds()))
		if secs < 1 {
			secs = 1
		}
		activeDeadlineSeconds = &secs
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        config.Name,
			Namespace:   namespace,
			Labels:      podLabels,
			Annotations: podAnnotations,
		},
		Spec: corev1.PodSpec{
			ActiveDeadlineSeconds: activeDeadlineSeconds,
			SecurityContext:       podSecurityContext,
			Containers: []corev1.Container{
				{
					Name:            agentContainerName,
					Image:           config.Image,
					Command:         cmd,
					Env:             envVars,
					ImagePullPolicy: pullPolicy,
					WorkingDir:      agentWorkingDir,
					Stdin:           true,
					TTY:             true,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: &allowPrivilegeEscalation,
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
					},
					VolumeMounts: agentVolumeMounts,
				},
			},
			Volumes:       podVolumes,
			RestartPolicy: corev1.RestartPolicyNever,
		},
	}

	// NFS init container: when backend=nfs and a workspace PVC is bound, add
	// an init container that provisions the workspace before the main
	// container starts. The init container mounts the same workspace
	// PVC+subPath so provisioned files are visible to the main container.
	//
	// F-111 (design §9): this used to also require config.GitCloneForInit !=
	// nil, which meant non-git projects got no init container at all and no
	// mkdir/chown ever ran — the per-project subPath then didn't exist when
	// the main container mounted it, and the kubelet had to create it.
	// The kubelet's mkdir only yields a root:root directory on exports that
	// allow root to create directories (no_root_squash); on exports that map
	// root to an anonymous user it is denied and the pod never starts. When
	// the broker has the export mounted, pkg/agent (ensureNFSWorkspaceLeaf)
	// now creates the workspace subPath (and the subPaths of shared dirs
	// served from the same claim) before the pod exists, so the
	// kubelet only falls back to creating it when the broker has no mount.
	// The gate now keys only on nfs backend + a bound PV claim (or an
	// inline share, nfsWorkspaceOnShare), matching
	// nfsProvisionCommand's own nil-safety (it already emits a plain
	// `sciontool provision` when gc == nil); GitCloneForInit continues to
	// select clone-vs-plain-provision behavior, not whether provisioning
	// happens at all.
	//
	// Every pod provisions: the init container checks the sentinel and
	// provisions (mkdir+chown, plus clone when GitCloneForInit is set) if it
	// is absent. Concurrent provisioners of the same project are serialized
	// by the file lock sciontool provision takes on the export; in
	// worktree-per-agent mode that lock also serializes every worktree add,
	// and in clone-per-agent mode each pod prepares its own agent directory.
	if nfsInitContainerInjected(config) {
		// Clone-per-agent: the agent container clones, so the init
		// container gets no clone settings.
		initGitClone := config.GitCloneForInit
		if nfsAgentDir {
			initGitClone = nil
		}
		// Provision (mkdir+chown, plus clone if GitCloneForInit is set) if
		// the sentinel is absent, skip if already provisioned. The command
		// is idempotent. Ownership follows the pod securityContext above:
		// uid is the RunAsUser the agent runs as, gid is the NFS fsGroup.
		// The configured NFS uid is not applied to RunAsUser, so it is not
		// passed here either.
		initCommand := nfsProvisionCommand(initGitClone, K8sContainerUID, fsGroupGID)

		// F-111: shared dirs served from the workspace PVC by subPath are
		// siblings of the workspace under the project root, but each is its
		// OWN volume mount at the container level — the workspace mount
		// alone doesn't give this init container filesystem access to them.
		// Mirror the same volumes/targets the main container gets (by index,
		// so the names match what the loop below creates) so `sciontool
		// provision` can mkdir+chown them too. Out of scope here: shared
		// dirs on another claim (the legacy split shared-dir export), which
		// the broker pre-creates itself (nfsSharedDirInitMounts).
		initVolumeMounts := []corev1.VolumeMount{initWorkspaceMount}
		// #2670: the sentinel and the provisioning lock live in the
		// project's provisioning state directory, mounted next to the
		// workspace (init containers only).
		stateMount, stateEnv, err := nfsProvisionStateInitMount(config, nfsAgentDir, nfsVols)
		if err != nil {
			return nil, fmt.Errorf("workspace-provision init container: %w", err)
		}
		if stateMount != nil {
			initVolumeMounts = append(initVolumeMounts, *stateMount)
		}
		// F-111 review (tf-lead nit): SCION_SHARED_DIR_PATHS carries
		// "name=mountPath" pairs, comma-joined — keyed explicitly by each
		// shared dir's own name (nfsSharedDirMount.Name), not derived from
		// the path via filepath.Base on the consuming side. Basenames are
		// unique today, but two shared dirs could produce the same basename
		// through different target shapes (one InWorkspace, one not); naming
		// the key here instead of reconstructing it there removes that risk
		// rather than relying on it never happening.
		var sharedDirPairs []string
		sharedMounts, err := nfsSharedDirInitMounts(config)
		if err != nil {
			return nil, fmt.Errorf("workspace-provision init container: %w", err)
		}
		for _, sm := range sharedMounts {
			initVolumeMounts = append(initVolumeMounts, sm.Mount)
			sharedDirPairs = append(sharedDirPairs, sm.Name+"="+sm.Mount.MountPath)
		}

		initEnv := nfsProvisionEnv(initGitClone)
		if stateEnv != nil {
			initEnv = append(initEnv, *stateEnv)
		}
		// SCION_PROJECT_ID lets the init container's own provisioning logs
		// (cmd/sciontool/commands/provision.go) identify which project they're
		// provisioning, instead of falling back to "unknown" — unconditional
		// and independent of GitCloneForInit, since every NFS-backed pod has a
		// ProjectID regardless of whether the project is git-backed.
		initEnv = append(initEnv, corev1.EnvVar{
			Name:  "SCION_PROJECT_ID",
			Value: config.ProjectID,
		})
		// ptone/scion#2990: the container that clones (shared-plain and
		// worktree-per-agent) reads the project's git token from the same
		// Secret key as the agent container, so it can clone a private
		// repository. sciontool provision gives it to the clone command
		// through a credential helper. Without a git token the env is
		// unchanged.
		if gitTokenRef != nil && initGitClone != nil && initGitClone.URL != "" {
			ref := *gitTokenRef
			initEnv = append(initEnv, corev1.EnvVar{
				Name:      provision.GitTokenEnv,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &ref},
			})
		}
		// Mount the dedicated project SSH git key Secret volume into the
		// cloning init container so sciontool provision can authenticate
		// bound SSH clones without writing key material to persistent storage.
		if hasGitSSH(config.GitSSH) && initGitClone != nil && initGitClone.URL != "" {
			initVolumeMounts = append(initVolumeMounts, corev1.VolumeMount{
				Name:      k8sGitSSHVolume,
				MountPath: k8sGitSSHDir,
				ReadOnly:  true,
			})
			initEnv = append(initEnv, corev1.EnvVar{
				Name:  stagedsecrets.GitSSHDirEnv,
				Value: k8sGitSSHDir,
			})
		}
		if len(sharedDirPairs) > 0 {
			initEnv = append(initEnv, corev1.EnvVar{
				Name:  "SCION_SHARED_DIR_PATHS",
				Value: strings.Join(sharedDirPairs, ","),
			})
		}
		// Worktree-per-agent: tell sciontool provision to add this agent's
		// worktree after the shared checkout is ready. Env rather than
		// flags, so an older sciontool ignores them and still provisions
		// the shared checkout (the agent container's clone step then fills
		// the agent's directory).
		if nfsWorktree {
			initEnv = append(initEnv,
				corev1.EnvVar{Name: "SCION_WORKSPACE_MODE", Value: string(store.SharingModeWorktreePerAgent)},
				corev1.EnvVar{Name: "SCION_AGENT_SLUG", Value: config.NFSWorktreeName},
				corev1.EnvVar{Name: "SCION_AGENT_BRANCH", Value: config.NFSWorktreeBranch},
			)
		}
		// Clone-per-agent: tell sciontool provision to prepare this agent's
		// directory instead of the shared checkout. An older sciontool
		// ignores these and, with no clone settings, only creates and
		// chowns the agent's directory; the agent container then clones.
		// Empty-per-agent: the same agent directory, with an empty
		// workspace and no branch.
		if nfsAgentDir && config.NFSAgentDirEmpty {
			initEnv = append(initEnv,
				corev1.EnvVar{Name: "SCION_WORKSPACE_MODE", Value: string(store.SharingModeEmptyPerAgent)},
				corev1.EnvVar{Name: "SCION_AGENT_SLUG", Value: config.NFSAgentDirName},
			)
		} else if nfsAgentDir {
			initEnv = append(initEnv,
				corev1.EnvVar{Name: "SCION_WORKSPACE_MODE", Value: string(store.SharingModeClonePerAgent)},
				corev1.EnvVar{Name: "SCION_AGENT_SLUG", Value: config.NFSAgentDirName},
				corev1.EnvVar{Name: "SCION_AGENT_BRANCH", Value: config.NFSAgentBranch},
			)
		}
		// When the broker created the workspace (and claim shared-dir)
		// directories itself, or found them with setgid and group write,
		// agents reach them through their group,
		// so a chown the export does not allow (root mapped to an anonymous
		// user) is logged instead of failing the pod. An env var rather than a
		// flag, so an older sciontool simply ignores it and keeps the strict
		// behavior instead of rejecting an unknown flag.
		if config.NFSWorkspacePreCreated {
			initEnv = append(initEnv, corev1.EnvVar{
				Name:  provision.ChownBestEffortEnv,
				Value: "1",
			})
		}

		// F-111: chown needs CAP_CHOWN, and fixing a root-owned directory
		// left by a prior kubelet auto-create needs CAP_DAC_OVERRIDE/
		// CAP_FOWNER too — none of which a uid-1000, Drop:ALL container has.
		// The pod's own securityContext sets RunAsUser=1000/RunAsNonRoot=true
		// (design §9.1), so this container must override both at the
		// container level to run as root at all. All three capabilities
		// (CHOWN, FOWNER, DAC_OVERRIDE) are in GKE Autopilot's default
		// allowed set, as is running a container as root — Autopilot's
		// warden rejects capabilities outside that set, not root itself
		// (https://docs.cloud.google.com/kubernetes-engine/docs/concepts/autopilot-security,
		// "Security context and workload identity" — allowed capabilities
		// include chown/dac_override/fowner; "Autopilot allows running as
		// root to enable most workloads").
		initSecurityContext := &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivilegeEscalation,
			RunAsUser:                int64Ptr(0),
			RunAsGroup:               int64Ptr(0),
			RunAsNonRoot:             boolPtr(false),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
				Add:  []corev1.Capability{"CHOWN", "FOWNER", "DAC_OVERRIDE"},
			},
		}

		initContainer := corev1.Container{
			Name:            k8sWorkspaceProvisionContainer,
			Image:           config.Image,
			Command:         initCommand,
			Env:             initEnv,
			VolumeMounts:    initVolumeMounts,
			SecurityContext: initSecurityContext,
			// As on the home init containers: when provisioning fails
			// without writing a termination message, the kubelet uses the
			// tail of the container log, so the create error can say why.
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, initContainer)
	}
	if nfsVols != nil && len(nfsVols.inline) > 0 {
		// Every container's workspace-share mounts are known: the inline
		// per-directory volumes come first, where the claim volume would be.
		pod.Spec.Volumes = append(append([]corev1.Volume{}, nfsVols.inline...), pod.Spec.Volumes...)
	}

	if nfsHome {
		// The home init containers run first: the home directory must
		// exist before any container mounts it.
		pod.Spec.InitContainers = append(homeParts.initContainers, pod.Spec.InitContainers...)
		if homeParts.volume != nil {
			pod.Spec.Volumes = append(pod.Spec.Volumes, *homeParts.volume)
		}
		grace := int64(homeTerminationGrace(config.HomeStorage))
		pod.Spec.TerminationGracePeriodSeconds = &grace
		onRootMismatch := corev1.FSGroupChangeOnRootMismatch
		pod.Spec.SecurityContext.FSGroupChangePolicy = &onRootMismatch
	}

	// Append secret volumes and mounts
	if len(extraVolumes) > 0 {
		pod.Spec.Volumes = append(pod.Spec.Volumes, extraVolumes...)
	}
	if len(extraVolumeMounts) > 0 {
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, extraVolumeMounts...)
	}

	// Apply the resource requests/limits resolved above.
	pod.Spec.Containers[0].Resources = containerResources

	// Process shared directories — mount shared-dir volumes.
	// Build a set of shared dir targets so we can skip them in the regular volume loop.
	//
	// Shared backend (RunConfig.SharedDirStorage: nfs, gke-shared-volume or
	// cloudrun-volume): every shared dir is mounted by its resolved subPath
	// ("<subpath root>/<pid>/shared-dirs/<name>") from the share's claim,
	// the same tree the hub serves. SubPath and ReadOnly belong on the
	// VolumeMount, not on separate pod.Spec.Volumes entries: kubelet keys
	// in-tree NFS volumes by <podUID>-<PV name>, so two pod.Spec.Volumes
	// referencing the same PVC hang pod startup. Every mount on the same
	// claim therefore reuses a single Volume entry (for example "workspace"
	// when shared dirs share the workspace claim) with PersistentVolumeClaim.ReadOnly
	// left false. Inline (no-claim) NFS shared dirs keep their per-directory
	// inline NFS volumes unless two share the same (Server, Path).
	//
	// Local backend: each shared dir gets its own PVC (existing behavior, unchanged).
	k8sContainerWorkspace := config.ContainerWorkspace
	if k8sContainerWorkspace == "" {
		k8sContainerWorkspace = "/workspace"
	}
	sharedDirTargets := make(map[string]bool, len(config.SharedDirs))
	for i, sd := range config.SharedDirs {
		target := fmt.Sprintf("/scion-volumes/%s", sd.Name)
		if sd.InWorkspace {
			target = fmt.Sprintf("%s/.scion-volumes/%s", k8sContainerWorkspace, sd.Name)
		}
		sharedDirTargets[target] = true
		volName := fmt.Sprintf("shared-dir-%d", i)

		if config.SharedDirStorage.Shared() {
			// The claim by the dir's subPath, or, inline, the dir's own
			// NFS volume of its server path (sdSubPath is then empty).
			sdVolume, sdSubPath, err := sharedDirPodVolume(config.SharedDirStorage, i, sd.Name, sd.ReadOnly, target)
			if err != nil {
				return nil, err
			}
			var mountVolName string
			if sdVolume.PersistentVolumeClaim != nil {
				mountVolName = ensurePodClaimVolume(&pod.Spec.Volumes, sdVolume.PersistentVolumeClaim.ClaimName, volName)
			} else if sdVolume.NFS != nil {
				mountVolName = ensurePodInlineNFSVolume(&pod.Spec.Volumes, sdVolume)
			} else {
				pod.Spec.Volumes = append(pod.Spec.Volumes, sdVolume)
				mountVolName = sdVolume.Name
			}
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      mountVolName,
				MountPath: target,
				SubPath:   sdSubPath,
				ReadOnly:  sd.ReadOnly,
			})
			continue
		}

		// Local backend: each shared dir gets its own PVC (existing behavior).
		projectName := projectkeys.ProjectNameFromLabels(config.Labels)
		pvcName := sharedDirPVCName(projectName, sd.Name)
		mountVolName := volName
		reused := false
		for j := range pod.Spec.Volumes {
			if pvc := pod.Spec.Volumes[j].PersistentVolumeClaim; pvc != nil && pvc.ClaimName == pvcName {
				if !sd.ReadOnly {
					pvc.ReadOnly = false
				}
				mountVolName = pod.Spec.Volumes[j].Name
				reused = true
				break
			}
		}
		if !reused {
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volName,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: pvcName,
						ReadOnly:  sd.ReadOnly,
					},
				},
			})
		}
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      mountVolName,
			MountPath: target,
			ReadOnly:  sd.ReadOnly,
		})
	}

	// Mode M2: Mount Hub-materialized Scion Application snapshot read-only on
	// shared backends, or refuse with typed app_mount_unsupported on local.
	if config.AppSnapshot != nil {
		appTarget := projectfs.SharedDirTarget(config.AppSnapshot.MountName, false, k8sContainerWorkspace)
		appStorage := config.AppSnapshotStorage
		if appStorage == nil {
			appStorage = config.SharedDirStorage
		}
		appVol, appSubPath, err := appSnapshotPodVolume(appStorage, config.AppSnapshot, appTarget)
		if err != nil {
			return nil, err
		}
		var mountVolName string
		if appVol.PersistentVolumeClaim != nil {
			mountVolName = ensurePodClaimVolume(&pod.Spec.Volumes, appVol.PersistentVolumeClaim.ClaimName, appVol.Name)
		} else if appVol.NFS != nil {
			mountVolName = ensurePodInlineNFSVolume(&pod.Spec.Volumes, appVol)
		} else {
			pod.Spec.Volumes = append(pod.Spec.Volumes, appVol)
			mountVolName = appVol.Name
		}
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      mountVolName,
			MountPath: appTarget,
			SubPath:   appSubPath,
			ReadOnly:  true,
		})
	}

	var gcsVolumes []gcsVolumeInfo
	var imageTargets []string

	for i, v := range config.Volumes {
		switch RealizeVolume(v, r.Name()) {
		case RealizeCSI:
			// The entry is a user-owned Mount: Realize gives its target and
			// read-only flag, the GCS FUSE CSI driver its volume.
			realized, err := realizeUserVolume(v.Bucket, v.Target, v.ReadOnly, projectfs.RuntimePod)
			if err != nil {
				return nil, err
			}
			volName := fmt.Sprintf("gcs-vol-%d", i)
			attrs := map[string]string{
				"bucketName": v.Bucket,
			}
			if v.Mode != "" {
				attrs["mountOptions"] = v.Mode
			} else {
				attrs["mountOptions"] = "implicit-dirs"
			}

			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: volName,
				VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{
						Driver:           "gcsfuse.csi.storage.gke.io",
						VolumeAttributes: attrs,
					},
				},
			})
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      volName,
				MountPath: realized.Target,
				ReadOnly:  realized.ReadOnly,
			})

			pod.Annotations = ensureAnnotations(pod.Annotations)
			pod.Annotations["gke-gcsfuse/volumes"] = "true"

			gcsVolumes = append(gcsVolumes, gcsVolumeInfo{
				Source: v.Source,
				Target: v.Target,
				Bucket: v.Bucket,
				Prefix: v.Prefix,
			})
		case RealizeOCIImage:
			target, err := addOCIImagePodVolume(pod, i, v)
			if err != nil {
				return nil, newLaunchFailure(api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, "", err)
			}
			imageTargets = append(imageTargets, target)
		default:
			// Skip shared dir volumes — they are handled via PVCs above.
			if sharedDirTargets[v.Target] {
				continue
			}
			// Local/bind-mount volumes are not supported on Kubernetes.
			// Log explicitly rather than silently ignoring.
			volType := v.Type
			if volType == "" {
				volType = "local"
			}
			runtimeLog().Warn("Volume type not supported on Kubernetes runtime, skipping",
				"type", volType, "source", v.Source, "target", v.Target)
		}
	}

	if err := checkOCIImageTargets(pod.Spec.Containers[0].VolumeMounts, imageTargets, containerHome); err != nil {
		return nil, newLaunchFailure(api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, "", err)
	}

	if len(gcsVolumes) > 0 {
		if data, err := json.Marshal(gcsVolumes); err == nil {
			encoded := base64.StdEncoding.EncodeToString(data)
			pod.Annotations = ensureAnnotations(pod.Annotations)
			pod.Annotations["scion.gcs_volumes"] = encoded
		}
	}

	if config.Kubernetes != nil {
		// Validate the merged placement values before they reach the pod
		// spec; the rules match the API server's, so only values that pod
		// creation would reject fail here.
		if err := validateKubernetesPlacement(config.Kubernetes); err != nil {
			return nil, err
		}
		if config.Kubernetes.ServiceAccountName != "" {
			pod.Spec.ServiceAccountName = config.Kubernetes.ServiceAccountName
		}
		if config.Kubernetes.RuntimeClassName != "" {
			// Copy the value so the pod spec does not point into the
			// caller's configuration.
			runtimeClassName := config.Kubernetes.RuntimeClassName
			pod.Spec.RuntimeClassName = &runtimeClassName
		}
		if len(config.Kubernetes.NodeSelector) > 0 {
			// Copy the map so later changes to the pod spec never reach
			// the caller's configuration.
			pod.Spec.NodeSelector = maps.Clone(config.Kubernetes.NodeSelector)
		}
		if len(config.Kubernetes.Tolerations) > 0 {
			for _, t := range config.Kubernetes.Tolerations {
				pod.Spec.Tolerations = append(pod.Spec.Tolerations, corev1.Toleration{
					Key:      t.Key,
					Operator: corev1.TolerationOperator(t.Operator),
					Value:    t.Value,
					Effect:   corev1.TaintEffect(t.Effect),
				})
			}
		}
	}

	// Agent pods are created with automountServiceAccountToken false, in
	// every GCP identity mode and whether or not config.Kubernetes is set.
	// Nothing in Scion uses a Kubernetes API token from inside the pod,
	// and GCP identity (Workload Identity) does not depend on it.
	automount := false
	pod.Spec.AutomountServiceAccountToken = &automount

	if config.KubernetesBlockIdentity {
		applyKubernetesBlockIdentity(pod)
	}

	// Priority class: an explicit per-template/agent kubernetes.priorityClassName
	// wins over the runtime-level default (settings runtimes.<name>.priority_class_name,
	// carried on r.PriorityClassName). Unset at both levels leaves
	// pod.Spec.PriorityClassName unset — today's behaviour. Scion does not
	// create the PriorityClass object; it must already exist on the cluster.
	effectivePriorityClass := r.PriorityClassName
	prioritySource := "runtimes.<name>.priority_class_name"
	if config.Kubernetes != nil && config.Kubernetes.PriorityClassName != "" {
		effectivePriorityClass = config.Kubernetes.PriorityClassName
		prioritySource = "kubernetes.priorityClassName"
	}
	if effectivePriorityClass != "" {
		if errs := k8svalidation.IsDNS1123Subdomain(effectivePriorityClass); len(errs) > 0 {
			return nil, fmt.Errorf("invalid %s %q: %s", prioritySource, effectivePriorityClass, strings.Join(errs, "; "))
		}
		pod.Spec.PriorityClassName = effectivePriorityClass
	}

	// safe-to-evict: only an explicit false (resolved from the
	// template/agent kubernetes.safeToEvict, else the profile's, else the
	// runtime entry's safe_to_evict) adds the annotation. Nil and true add
	// nothing. The resolved value is authoritative for this key. The map
	// is cloned so the caller's config.Annotations is not modified.
	if k := config.Kubernetes; k != nil && k.SafeToEvict != nil && !*k.SafeToEvict {
		annotations := maps.Clone(pod.Annotations)
		if annotations == nil {
			annotations = make(map[string]string, 1)
		}
		if prev, ok := annotations[annotationSafeToEvict]; ok && prev != "false" {
			runtimeLog().Debug("buildPod: safeToEvict=false replaces the annotation from config", "pod", config.Name, "annotation", annotationSafeToEvict, "previous", prev)
		}
		annotations[annotationSafeToEvict] = "false"
		pod.Annotations = annotations
	}

	if nfsHome {
		rules, err := newHomeMountRules(containerHome, homeParts.mount, config.HomeStorage, provisionAgentDirMount)
		if err != nil {
			return nil, err
		}
		if err := checkHomeMounts(pod, rules); err != nil {
			return nil, err
		}
	}

	return pod, nil
}

// annotationSafeToEvict is the cluster-autoscaler pod annotation. "false"
// keeps the autoscaler from removing the node while the pod runs and, on GKE
// Autopilot, requests extended run duration for the pod.
const annotationSafeToEvict = "cluster-autoscaler.kubernetes.io/safe-to-evict"

// maxInitTerminationMessage bounds how much of an init container's
// termination message goes into a launch error.
const maxInitTerminationMessage = 1024

// boundedTerminationMessage returns msg trimmed of surrounding whitespace
// and, when longer than maxInitTerminationMessage bytes, only its tail,
// cut at a rune boundary and marked with a leading "...". With
// FallbackToLogsOnError the message can be the container's log tail, and
// the last lines carry the error.
func boundedTerminationMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) <= maxInitTerminationMessage {
		return msg
	}
	tail := msg[len(msg)-maxInitTerminationMessage:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return "..." + strings.TrimSpace(tail)
}

// classifyTerminalWaitingReason turns a terminal (non-retryable)
// ContainerStateWaiting reason into an error, or returns nil if reason is
// not one of the terminal reasons. initContainerName should be the empty
// string for the main agent container, and the container's name for init
// containers — the resulting error names the init container so it can be
// told apart from the main container in logs. Shared by the init-container
// and main-container checks in waitForPodReady so their wording can't drift.
//
// The error is a *LaunchFailure (design wave 3 §3 E-d) carrying the launch
// code and step for reason, with Reason set to the Kubernetes reason alone;
// its text is the plain error's. Any terminal reason of an init container
// is init_container_failed.
func classifyTerminalWaitingReason(podName, initContainerName, reason, message string) error {
	err := terminalWaitingReasonError(podName, initContainerName, reason, message)
	if err == nil {
		return nil
	}
	if initContainerName != "" {
		return newLaunchFailure(api.LaunchCodeInitContainerFailed, api.LaunchStepInitContainers, reason, err)
	}
	switch reason {
	case "ImagePullBackOff", "ErrImagePull":
		return newLaunchFailure(api.LaunchCodeImagePullFailed, api.LaunchStepContainerCreate, reason, err)
	case "InvalidImageName":
		return newLaunchFailure(api.LaunchCodeInvalidImage, api.LaunchStepContainerCreate, reason, err)
	case "CreateContainerConfigError":
		return newLaunchFailure(api.LaunchCodeContainerConfig, api.LaunchStepContainerCreate, reason, err)
	case "CrashLoopBackOff":
		return newLaunchFailure(api.LaunchCodeCrashLoop, api.LaunchStepContainerStart, reason, err)
	default:
		return err
	}
}

// terminalWaitingReasonError is classifyTerminalWaitingReason's plain error
// text.
func terminalWaitingReasonError(podName, initContainerName, reason, message string) error {
	container := fmt.Sprintf("pod %q", podName)
	if initContainerName != "" {
		container = fmt.Sprintf("init container %q in pod %q", initContainerName, podName)
	}
	switch reason {
	case "ImagePullBackOff", "ErrImagePull":
		return fmt.Errorf("image pull failed for %s: %s — verify the image name and registry access (image pull policy: check kubernetes.imagePullPolicy)", container, message)
	case "InvalidImageName":
		return fmt.Errorf("invalid image name for %s: %s", container, message)
	case "CreateContainerConfigError":
		return fmt.Errorf("container configuration error for %s: %s — check secret references and volume mounts", container, message)
	case "CrashLoopBackOff":
		if initContainerName != "" {
			return fmt.Errorf("init container %q is crash-looping in pod %q: %s — check container logs with 'scion logs'", initContainerName, podName, message)
		}
		return fmt.Errorf("container is crash-looping in pod %q: %s — check container logs with 'scion logs'", podName, message)
	default:
		return nil
	}
}

// podLaunchStep derives the launch step (an api.LaunchStep* value) of a pod
// that is not yet ready from its status alone (design wave 3 §3 E-c; no
// Events are read). gke selects awaiting_capacity for an unschedulable pod,
// which GKE provisions capacity for. An unscheduled pod is in scheduling
// whatever its container statuses say, and a main container waiting for any
// reason (image pull or volume mount alike) is in container_create. A
// running main container is in container_start: waitForPodReady returns on
// that poll, and its step covers Run's exec-tunnel wait that follows.
func podLaunchStep(pod *corev1.Pod, gke bool) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == agentContainerName && cs.State.Running != nil {
			return api.LaunchStepContainerStart
		}
	}
	scheduled := false
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.PodScheduled {
			continue
		}
		if cond.Status == corev1.ConditionTrue {
			scheduled = true
		} else if cond.Reason == corev1.PodReasonUnschedulable && gke {
			return api.LaunchStepAwaitingCapacity
		}
	}
	if !scheduled {
		return api.LaunchStepScheduling
	}
	for _, ics := range pod.Status.InitContainerStatuses {
		if ics.State.Waiting != nil || ics.State.Running != nil {
			return api.LaunchStepInitContainers
		}
	}
	return api.LaunchStepContainerCreate
}

// podDisruptionReason returns the Kubernetes reason a pod is being removed
// by the cluster: the pod status reason "Evicted" (kubelet node-pressure
// eviction) or the reason of a true DisruptionTarget condition (e.g.
// PreemptionByScheduler, TerminationByKubelet, EvictionByEvictionAPI). It
// returns "" when neither is present. Unlike k8sDisruptionExitReason it
// keeps the Kubernetes enum, for LaunchFailure.Reason.
func podDisruptionReason(pod *corev1.Pod) string {
	if pod.Status.Reason == "Evicted" {
		return pod.Status.Reason
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.DisruptionTarget && cond.Status == corev1.ConditionTrue {
			return cond.Reason
		}
	}
	return ""
}

// podDisruptionStartError returns the pod_disrupted *LaunchFailure in step
// for a pod the cluster preempted or evicted (reason, from
// podDisruptionReason) while the start waited for it to become ready. The
// text says which of the two happened and gives the Kubernetes reason, never
// the pod's or the condition's message. A non-nil cause (the Kubernetes
// NotFound error, or the terminal-phase error) is wrapped after the text, so
// its text and its error chain are kept for callers that match on them.
func podDisruptionStartError(podName, step, reason string, cause error) error {
	text := fmt.Sprintf("pod %q was %s while starting (%s) — start the agent again", podName, PodDisruptionKind(reason), reason)
	if cause == nil {
		return newLaunchFailure(api.LaunchCodePodDisrupted, step, reason, errors.New(text))
	}
	return newLaunchFailure(api.LaunchCodePodDisrupted, step, reason, fmt.Errorf("%s: %w", text, cause))
}

// podDisruptedError returns a pod_disrupted *LaunchFailure in step when the
// pod is being deleted, or nil. Only the deletion timestamp makes it
// terminal: Kubernetes can clear a DisruptionTarget condition whose
// disruption did not go ahead, so the condition only supplies the reason.
// The text names the Kubernetes reason only, never the condition's message.
func podDisruptedError(pod *corev1.Pod, podName, step string) error {
	if pod.DeletionTimestamp == nil {
		return nil
	}
	if reason := podDisruptionReason(pod); reason != "" {
		return podDisruptionStartError(podName, step, reason, nil)
	}
	return newLaunchFailure(api.LaunchCodePodDisrupted, step, "",
		fmt.Errorf("pod %q was deleted while starting — if you did not stop it, start the agent again", podName))
}

// failStep is the step a waitForPodReady failure is reported in: the last
// step seen, or scheduling when no poll has completed yet.
func failStep(lastStep string) string {
	if lastStep == "" {
		return api.LaunchStepScheduling
	}
	return lastStep
}

// podTimingUnavailable marks a podLifecycleTimings field as not computable,
// e.g. because the pod lacks the corresponding condition or container state
// yet. Callers omit the log attribute rather than reporting a misleading 0.
const podTimingUnavailable int64 = -1

// podLifecycleTimings holds elapsed durations, in milliseconds, from a pod's
// CreationTimestamp to each lifecycle milestone. Computed from pod status
// fields already fetched by waitForPodReady's existing Get call — no extra
// API calls. Any field left at podTimingUnavailable means the corresponding
// condition or container state was missing (e.g. not yet reported) when the
// pod snapshot was taken.
//
// Precision note: CreationTimestamp and the condition/container timestamps
// below are all metav1.Time, serialized at whole-second (RFC3339) precision
// by the API server, scheduler, kubelet and container runtime respectively.
// So on a real cluster these values are always a multiple of 1000 with up to
// about ±1s of rounding error, despite the _ms suffix — they are not
// sub-second measurements.
type podLifecycleTimings struct {
	scheduledMs        int64
	initializedMs      int64
	containersReadyMs  int64
	containerStartedMs int64
}

// nonNegativeMs converts d to milliseconds, clamping negative results to 0.
// LastTransitionTime/StartedAt and CreationTimestamp are written by
// different components (apiserver, scheduler, kubelet, container runtime)
// on different clocks, all at whole-second precision, so clock skew plus
// truncation can occasionally make a "later" event look earlier than pod
// creation. Clamping avoids both logging a misleading negative duration and
// an unlucky -1ms colliding with the podTimingUnavailable sentinel.
func nonNegativeMs(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}

// computePodLifecycleTimings derives podLifecycleTimings for containerName
// from pod's conditions and container statuses, relative to pod's
// CreationTimestamp. It is pure and side-effect free so it can be unit
// tested without a real (or fake) Kubernetes API server.
func computePodLifecycleTimings(pod *corev1.Pod, containerName string) podLifecycleTimings {
	t := podLifecycleTimings{
		scheduledMs:        podTimingUnavailable,
		initializedMs:      podTimingUnavailable,
		containersReadyMs:  podTimingUnavailable,
		containerStartedMs: podTimingUnavailable,
	}
	if pod == nil {
		return t
	}
	created := pod.CreationTimestamp.Time
	if created.IsZero() {
		return t
	}

	for _, cond := range pod.Status.Conditions {
		if cond.Status != corev1.ConditionTrue || cond.LastTransitionTime.IsZero() {
			continue
		}
		switch cond.Type {
		case corev1.PodScheduled:
			t.scheduledMs = nonNegativeMs(cond.LastTransitionTime.Sub(created))
		case corev1.PodInitialized:
			t.initializedMs = nonNegativeMs(cond.LastTransitionTime.Sub(created))
		case corev1.ContainersReady:
			t.containersReadyMs = nonNegativeMs(cond.LastTransitionTime.Sub(created))
		}
	}

	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != containerName {
			continue
		}
		if cs.State.Running != nil && !cs.State.Running.StartedAt.IsZero() {
			t.containerStartedMs = nonNegativeMs(cs.State.Running.StartedAt.Sub(created))
		}
	}

	return t
}

// logPodLifecycleTimings emits one Info log line with wait_ready_ms (the
// total time spent in waitForPodReady) plus any lifecycle milestones that
// computePodLifecycleTimings could determine, omitting unavailable ones.
func logPodLifecycleTimings(namespace, podName string, waitMs int64, t podLifecycleTimings) {
	attrs := []any{"pod", podName, "namespace", namespace, "phase", "wait-schedule", "wait_ready_ms", waitMs}
	if t.scheduledMs != podTimingUnavailable {
		attrs = append(attrs, "scheduled_ms", t.scheduledMs)
	}
	if t.initializedMs != podTimingUnavailable {
		attrs = append(attrs, "initialized_ms", t.initializedMs)
	}
	if t.containersReadyMs != podTimingUnavailable {
		attrs = append(attrs, "containers_ready_ms", t.containersReadyMs)
	}
	if t.containerStartedMs != podTimingUnavailable {
		attrs = append(attrs, "container_started_ms", t.containerStartedMs)
	}
	runtimeLog().Info("Pod ready", attrs...)
}

// waitForPodReady polls the pod until its main container runs. hooks
// receives a progress step (podLaunchStep) each time the step changes.
// Terminal failures are *LaunchFailure errors; so is the end of its own time
// budget while ctx is still live (launch_timeout, in the last step seen).
// watch is the pod's NFS and image volumes: a mount failure on one of them that lasts
// fails the start with volume_mount_failed (checkMounts). A zero watch
// reads no Events.
func (r *KubernetesRuntime) waitForPodReady(ctx context.Context, namespace, podName string, hooks launchHooks, watch podMountWatch) error {
	waitStart := time.Now()
	parentCtx := ctx
	timeout := r.podReadyTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute // GKE Autopilot can be slow
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pollInterval := r.podReadyPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	lastStatus := ""
	lastStep := ""
	autopilotWaitLogged := false
	// lastDisruption is the disruption reason (podDisruptionReason) of the
	// last pod read, so a pod that is gone by the next poll is still
	// reported as preempted or evicted.
	lastDisruption := ""
	mounts := r.newMountCheck(watch)

	fmt.Printf("Waiting for pod '%s' to be ready...\n", podName)
	for {
		select {
		case <-ctx.Done():
			err := fmt.Errorf("timed out waiting for pod to be ready: %w", ctx.Err())
			if parentCtx.Err() == nil {
				// Our own budget ran out, not the caller's.
				return newLaunchFailure(api.LaunchCodeLaunchTimeout, failStep(lastStep), "", err)
			}
			return err
		case <-ticker.C:
			pod, err := r.Client.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
			if err != nil {
				if ctx.Err() != nil && parentCtx.Err() == nil {
					// Our own budget ran out during the Get (the deadline
					// and a tick can coincide): the same timeout as above.
					return newLaunchFailure(api.LaunchCodeLaunchTimeout, failStep(lastStep), "",
						fmt.Errorf("timed out waiting for pod to be ready: %w", ctx.Err()))
				}
				if k8serrors.IsNotFound(err) && parentCtx.Err() == nil {
					// The pod was removed (preempted, evicted or deleted)
					// before it became ready.
					if lastDisruption != "" {
						return podDisruptionStartError(podName, failStep(lastStep), lastDisruption, err)
					}
					return newLaunchFailure(api.LaunchCodePodDisrupted, failStep(lastStep), "", err)
				}
				return err
			}
			lastDisruption = podDisruptionReason(pod)

			if step := podLaunchStep(pod, r.isGKEScheduling()); step != lastStep {
				lastStep = step
				hooks.progress(step)
			}

			// A pod being deleted never becomes usable: fail now rather than
			// wait for it to disappear. A pod already in a terminal phase
			// is reported below.
			if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				if err := podDisruptedError(pod, podName, failStep(lastStep)); err != nil {
					runtimeLog().Error("Pod disrupted while starting", "pod", podName, "reason", podDisruptionReason(pod), "phase", "wait-schedule")
					return err
				}
			}

			// F-111 review (tf-lead): init container failures (most notably
			// workspace-provision, whose whole job is now a fatal chown —
			// RequireChownSuccess, F-111) were invisible here: this function
			// only ever inspected the MAIN container's status, so a failed
			// init container just sat as "PodInitializing" until the full
			// 10-minute timeout above fired with a generic, unhelpful error.
			// Name the failed init container and its actual exit reason
			// immediately instead.
			for _, ics := range pod.Status.InitContainerStatuses {
				if ics.State.Terminated != nil && ics.State.Terminated.ExitCode != 0 {
					runtimeLog().Error("Init container failed", "pod", podName, "container", ics.Name,
						"exitCode", ics.State.Terminated.ExitCode, "reason", ics.State.Terminated.Reason,
						"message", ics.State.Terminated.Message, "phase", "init-container")
					return newLaunchFailure(api.LaunchCodeInitContainerFailed, api.LaunchStepInitContainers, ics.State.Terminated.Reason,
						fmt.Errorf("init container %q failed in pod %q: exit code %d (%s): %s",
							ics.Name, podName, ics.State.Terminated.ExitCode, ics.State.Terminated.Reason,
							boundedTerminationMessage(ics.State.Terminated.Message)))
				}
				if ics.State.Waiting != nil {
					if err := classifyTerminalWaitingReason(podName, ics.Name, ics.State.Waiting.Reason, ics.State.Waiting.Message); err != nil {
						runtimeLog().Error("Init container failed", "pod", podName, "container", ics.Name,
							"reason", ics.State.Waiting.Reason, "message", ics.State.Waiting.Message, "phase", "init-container")
						return err
					}
				}
			}

			// Check container statuses for more detail
			var containerStatus *corev1.ContainerStatus
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == agentContainerName {
					containerStatus = &cs
					break
				}
			}

			statusMsg := string(pod.Status.Phase)
			if containerStatus != nil && containerStatus.State.Waiting != nil {
				statusMsg = fmt.Sprintf("%s (%s)", pod.Status.Phase, containerStatus.State.Waiting.Reason)
			}

			if statusMsg != lastStatus {
				fmt.Printf("  Status: %s\n", statusMsg)
				lastStatus = statusMsg
			}

			// Check for terminal failure reasons in waiting state
			if containerStatus != nil && containerStatus.State.Waiting != nil {
				reason := containerStatus.State.Waiting.Reason
				message := containerStatus.State.Waiting.Message
				if err := watch.imageWaitingError(reason, message); err != nil {
					return err
				}
				switch reason {
				case "ImagePullBackOff", "ErrImagePull":
					if r.volumePullEvent(ctx, namespace, pod, watch, message) {
						return imageMountError(api.ImageVolumePullFailed)
					}
					runtimeLog().Error("Image pull failed", "pod", podName, "reason", reason, "message", message, "phase", "image-pull")
					return classifyTerminalWaitingReason(podName, "", reason, message)
				case "InvalidImageName":
					runtimeLog().Error("Invalid image name", "pod", podName, "message", message, "phase", "image-pull")
					return classifyTerminalWaitingReason(podName, "", reason, message)
				case "CreateContainerConfigError":
					runtimeLog().Error("Container config error", "pod", podName, "message", message, "phase", "container-config")
					return classifyTerminalWaitingReason(podName, "", reason, message)
				case "CrashLoopBackOff":
					runtimeLog().Error("Container crash loop", "pod", podName, "message", message, "phase", "crash-loop")
					return classifyTerminalWaitingReason(podName, "", reason, message)
				case "Unschedulable":
					if r.isGKEScheduling() {
						runtimeLog().Info("Pod unschedulable (GKE Autopilot will auto-provision nodes)", append([]any{"pod", podName, "message", message, "phase", "scheduling"}, podPlacementLogAttrs(pod)...)...)
					} else {
						runtimeLog().Error("Pod unschedulable", append([]any{"pod", podName, "message", message, "phase", "scheduling"}, podPlacementLogAttrs(pod)...)...)
						return newLaunchFailure(api.LaunchCodeUnschedulable, api.LaunchStepScheduling, reason,
							fmt.Errorf("pod %q cannot be scheduled: %s — check node selectors, tolerations, and resource availability", podName, message))
					}
				}
			}

			// Check pod-level conditions for scheduling failures
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse && cond.Reason == "Unschedulable" {
					if r.isGKEScheduling() {
						// On GKE Autopilot, Unschedulable is transient — the cluster
						// will auto-provision nodes. Continue waiting instead of failing.
						if !autopilotWaitLogged {
							runtimeLog().Info("Pod unschedulable (GKE Autopilot will auto-provision nodes)", append([]any{"pod", podName, "message", cond.Message, "phase", "scheduling"}, podPlacementLogAttrs(pod)...)...)
							fmt.Printf("  Waiting for GKE Autopilot to provision node capacity...\n")
							autopilotWaitLogged = true
						}
					} else {
						runtimeLog().Error("Pod unschedulable", append([]any{"pod", podName, "message", cond.Message, "phase", "scheduling"}, podPlacementLogAttrs(pod)...)...)
						return newLaunchFailure(api.LaunchCodeUnschedulable, api.LaunchStepScheduling, cond.Reason,
							fmt.Errorf("pod %q cannot be scheduled: %s — check node selectors, tolerations, and resource availability", podName, cond.Message))
					}
				}
			}

			if pod.Status.Phase == corev1.PodRunning {
				// Also ensure container is actually running
				if containerStatus != nil && containerStatus.State.Running != nil {
					logPodLifecycleTimings(namespace, podName, time.Since(waitStart).Milliseconds(),
						computePodLifecycleTimings(pod, agentContainerName))
					return nil
				}
			}
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				err := fmt.Errorf("pod terminated with status: %s", pod.Status.Phase)
				if containerStatus != nil && containerStatus.State.Terminated != nil {
					err = fmt.Errorf("pod failed to start: %s - %s", containerStatus.State.Terminated.Reason, containerStatus.State.Terminated.Message)
				}
				if lastDisruption != "" {
					return podDisruptionStartError(podName, failStep(lastStep), lastDisruption, err)
				}
				return err
			}

			// A pod still waiting for its volumes: fail a lasting mount
			// failure now rather than at the timeout.
			if err := r.checkMounts(ctx, namespace, mounts, pod); err != nil {
				return err
			}
		}
	}
}

// countingReader wraps an io.Reader and counts the bytes read through it.
// Used to measure the size of the tar stream sent to a pod during sync
// without needing to buffer it.
type countingReader struct {
	r     io.Reader
	count int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.count += int64(n)
	return n, err
}

// syncArchiveCreateArgs returns the broker-side tar arguments syncToPod uses
// to archive sourcePath. Each exclude is a path relative to sourcePath that
// is left out of the archive; it is matched literally.
func syncArchiveCreateArgs(sourcePath string, excludes ...string) []string {
	args := []string{"-cz"}
	for _, e := range excludes {
		args = append(args, "--exclude="+tarLiteralPattern("./"+path.Clean(e)))
	}
	return append(args, "-C", sourcePath, ".")
}

// tarLiteralPattern quotes the tar wildcard characters in p with a backslash so that an
// exclude pattern matches p only.
func tarLiteralPattern(p string) string {
	var b strings.Builder
	for _, c := range p {
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// syncArchiveExtractCommand returns the shell command syncToPod runs in the
// pod to extract the archive into destPath. It runs as the pod user (the
// pod securityContext sets a non-root RunAsUser), so every directory it
// writes into must be writable by that user. -m avoids utime errors on the
// mount point, and --strip-components=1 drops the archive's leading "./"
// root entry created by syncArchiveCreateArgs so tar does not overwrite
// destPath's existing mode or setgid bit (such as an NFS home leaf's 2771
// or an in-memory harness-secrets directory's 0700).
func syncArchiveExtractCommand(destPath string) string {
	return fmt.Sprintf("tar -xz -m --no-same-owner --no-same-permissions --strip-components=1 -C '%s'", destPath)
}

func (r *KubernetesRuntime) syncToPod(ctx context.Context, namespace, podName, sourcePath, destPath string, excludes ...string) error {
	// Guard against fake/test clientsets where Config is nil (no real API
	// server), same as execInPod. Also guard Client itself: a KubernetesRuntime
	// built as a literal rather than via NewKubernetesRuntime has a nil
	// Client, and r.Client.Config would panic before ever reaching the
	// Config check. Without either guard, a test or caller hitting this path
	// with no exec transport gets a nil-pointer panic from the REST client
	// deep inside the SPDY executor setup below instead of a clear error.
	if r.Client == nil || r.Client.Config == nil {
		return fmt.Errorf("K8s REST config not available (test environment)")
	}
	syncStart := time.Now()
	fmt.Printf("  Preparing tar archive from %s...\n", sourcePath)
	tarCmd := exec.CommandContext(ctx, "tar", syncArchiveCreateArgs(sourcePath, excludes...)...)
	tarCmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	stdout, err := tarCmd.StdoutPipe()
	if err != nil {
		return err
	}
	counted := &countingReader{r: stdout}

	if err := tarCmd.Start(); err != nil {
		return err
	}

	cmd := []string{"sh", "-c", syncArchiveExtractCommand(destPath)}

	req := r.Client.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	option := &corev1.PodExecOptions{
		Container: agentContainerName,
		Command:   cmd,
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}

	req.VersionedParams(
		option,
		scheme.ParameterCodec,
	)

	executor, err := remotecommand.NewSPDYExecutor(r.Client.Config, "POST", req.URL())
	if err != nil {
		return err
	}

	fmt.Printf("  Streaming archive to pod '%s' (destination: %s)...\n", podName, destPath)
	var stderr bytes.Buffer
	// We stream to os.Stdout to see if there is any output from tar that helps debugging
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  counted,
		Stdout: os.Stdout,
		Stderr: &stderr,
	})

	waitErr := tarCmd.Wait()

	if err != nil {
		// If tar exited with an error, it might be the permission error on .
		// which we want to ignore if the files were actually copied.
		// GNU tar exits with 2 for "fatal errors", which includes the permission error on .
		if strings.Contains(stderr.String(), "Cannot change mode") || strings.Contains(stderr.String(), "Cannot utime") {
			fmt.Printf("  Warning: tar reported permission issues on workspace root, but files may have been synced.\n")
		} else {
			return fmt.Errorf("stream failed: %w (remote stderr: %s)", err, stderr.String())
		}
	}

	if waitErr != nil {
		return fmt.Errorf("local tar failed: %w", waitErr)
	}

	fmt.Printf("  Sync to %s complete.\n", destPath)
	runtimeLog().Info("Sync to pod complete", "pod", podName, "dest", destPath,
		"elapsed_ms", time.Since(syncStart).Milliseconds(), "bytes", counted.count)
	return nil
}

// Stop is Delete on Kubernetes: ref.RunID is enforced by Delete (a pod of
// another run is left untouched and ErrRunMismatch is returned).
func (r *KubernetesRuntime) Stop(ctx context.Context, ref RunRef) error {
	return r.Delete(ctx, ref)
}

// Delete removes the pod ref.ID and its secrets. ref.ID is the pod name, or
// namespace/pod.
//
// When ref.RunID is set, only that run's pod and objects are removed, each
// with a UID precondition (see deleteRun and k8s_run_scope.go): a pod of
// another run is left untouched and ErrRunMismatch is returned. Without a
// run ID the pod and per-agent objects are removed by name, as before run
// IDs existed.
func (r *KubernetesRuntime) Delete(ctx context.Context, ref RunRef) error {
	namespace, id, err := r.resolveTargetNamespaceAndPod(ctx, ref.ID)
	if err != nil {
		return err
	}

	if ref.RunID != "" {
		return r.deleteRun(ctx, namespace, id, ref.RunID)
	}

	// Clean up agent secrets and SecretProviderClasses before deleting the
	// pod. id is the pod name regardless of whether the pod itself still
	// exists, so this is scoped to the right agent and project even when
	// the pod was already gone (see cleanupAgentSecrets).
	r.cleanupAgentSecrets(ctx, namespace, id)

	// 'id' is the pod name. Delete is used for removal (scion rm, stop),
	// not graceful shutdown, so pods are deleted immediately, except
	// NFS-home pods, which are deleted with their grace period so they stop
	// writing to the home before another pod of the agent starts (see
	// podDeleteOptions). Either way the call returns once the delete is
	// accepted. If the pod cannot be read, the graceful delete is used.
	pods := r.Client.Clientset.CoreV1().Pods(namespace)
	opts := metav1.DeleteOptions{}
	pod, getErr := pods.Get(ctx, id, metav1.GetOptions{})
	switch {
	case k8serrors.IsNotFound(getErr):
		return nil
	case getErr == nil:
		opts = podDeleteOptions(pod)
		// A pod started with a run ID mounts its run's per-run objects
		// (ptone/scion#3101), which the fixed-name cleanup above does not
		// reach: remove that run's, with UID preconditions.
		r.deletePodRunObjects(ctx, namespace, id, pod.Labels[api.LabelRunID], "Removing a per-run object of the deleted pod's run")
	}
	err = pods.Delete(ctx, id, opts)
	if err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete pod: %w", err)
	}
	return nil
}

// labelStartID is the label Run puts on every object it creates, holding an
// ID unique to that one start. It identifies the objects a particular start
// owns, which the deterministic per-agent names cannot: a newer agent created
// with the same name reuses those names.
const labelStartID = "scion.start_id"

// startCleanupTimeout bounds the cleanup Run performs for a start that did
// not complete.
const startCleanupTimeout = 30 * time.Second

// cleanupStartResources deletes the per-agent objects created by the start
// identified by startID: the scion-agent-<name> and scion-auth-<name>
// Secrets, the SecretProviderClass (GKE mode) and, when includePod is set,
// the pod. Objects are found by listing with a labelStartID selector and are
// deleted with a UID precondition, so an object belonging to another start of
// the same agent name (in particular a newer agent created after this one was
// deleted) is never removed. Listing rather than reading by name keeps the
// cleanup within the create/list/delete permissions the runtime already
// needs. Shared-dir PVCs are project-scoped and are never deleted here.
func (r *KubernetesRuntime) cleanupStartResources(ctx context.Context, namespace, agentName, startID string, includePod bool) {
	selector := metav1.ListOptions{LabelSelector: labelStartID + "=" + startID}
	warn := func(kind, name string, err error) {
		if err != nil && !k8serrors.IsNotFound(err) && !k8serrors.IsConflict(err) {
			runtimeLog().Warn("Failed to delete object of an incomplete start",
				"kind", kind, "name", name, "agent", agentName, "namespace", namespace, "error", err)
		}
	}
	removed := r.deleteAgentSecretsBySelector(ctx, namespace, agentName, selector.LabelSelector, nil, warn, nil)
	// deleted records the outcome of one delete call.
	deleted := func(kind, name string, err error) {
		if err == nil {
			removed++
			return
		}
		warn(kind, name, err)
	}
	uidPrecondition := k8sUIDPrecondition

	if includePod {
		pods := r.Client.Clientset.CoreV1().Pods(namespace)
		if list, err := pods.List(ctx, selector); err != nil {
			warn("Pod", agentName, err)
		} else {
			for i := range list.Items {
				p := &list.Items[i]
				if p.Name != agentName {
					continue
				}
				opts := podDeleteOptions(p)
				opts.Preconditions = uidPrecondition(p.UID)
				deleted("Pod", agentName, pods.Delete(ctx, agentName, opts))
			}
		}
	}
	if removed > 0 {
		runtimeLog().Info("Removed objects of an incomplete start",
			"agent", agentName, "namespace", namespace, "count", removed)
	} else {
		runtimeLog().Debug("No objects of an incomplete start to remove",
			"agent", agentName, "namespace", namespace)
	}
}

// cleanupStalePod deletes an existing pod with the given name if it exists.
// This prevents "already exists" errors when recreating an agent. Other
// pods are deleted immediately and failures are only logged, as before. An
// NFS-home pod is deleted with its grace period and the start waits until
// its containers are confirmed stopped (waitForPodTermination), so the new
// pod never writes to the home while the old one still does; a pod that
// cannot be confirmed stopped fails the start with a retryable error.
//
// nfsHome reports whether this start uses an NFS home (its home storage
// backend). A start with an NFS home, or with home storage set, never
// force-deletes a previous pod it could not read. hs supplies the
// configured termination wait (nil uses the default); the grace period is
// the previous pod's own.
func (r *KubernetesRuntime) cleanupStalePod(ctx context.Context, namespace, podName string, nfsHome bool, hs *HomeStorageRealization) error {
	pods := r.Client.Clientset.CoreV1().Pods(namespace)
	pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil && (nfsHome || hs != nil) {
		// An NFS-home start never force-deletes a pod it could not read:
		// it may be a previous pod of this agent still writing to the home.
		return previousPodUnconfirmedFailure(api.LaunchStepPreClean,
			fmt.Errorf("%w: cannot read the previous pod %s: %w", errPreviousPodUnconfirmed, podName, err))
	}
	if err == nil && isNFSHomePod(pod) {
		if derr := pods.Delete(ctx, podName, podDeleteOptions(pod)); derr != nil && !k8serrors.IsNotFound(derr) {
			return previousPodUnconfirmedFailure(api.LaunchStepPreClean,
				fmt.Errorf("%w: failed to delete the previous pod %s: %w", errPreviousPodUnconfirmed, podName, derr))
		}
		bound := nfsHomeTerminationBound(pod, hs)
		runtimeLog().Info("Waiting for the previous pod to stop", "pod", podName, "namespace", namespace, "bound", bound.String(), "phase", "home-wait")
		if werr := r.waitForPodTermination(ctx, namespace, podName, pod.UID, bound); werr != nil {
			if errors.Is(werr, errPreviousPodUnconfirmed) {
				return previousPodUnconfirmedFailure(api.LaunchStepPreClean, werr)
			}
			return werr
		}
		return nil
	}
	gracePeriod := int64(0)
	err = pods.Delete(ctx, podName, metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriod,
	})
	if err != nil && !k8serrors.IsNotFound(err) {
		runtimeLog().Debug("Failed to clean up stale pod", "pod", podName, "namespace", namespace, "error", err)
	}
	return nil
}

// k8sDisruptionExitReason inspects a pod for signs that it was removed by a
// Kubernetes-initiated disruption rather than a normal stop or a container
// crash: the pod-level status reason "Evicted" (kubelet node-pressure
// eviction), or a DisruptionTarget condition. Returns "" when neither signal
// is present. Callers should only use the result once the pod has actually
// reached a terminal phase, or is already committed to termination (a
// non-nil DeletionTimestamp alongside a live DisruptionTarget condition).
func k8sDisruptionExitReason(pod *corev1.Pod) string {
	if pod.Status.Reason == "Evicted" {
		return string(state.ExitReasonEvicted)
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type != corev1.DisruptionTarget || cond.Status != corev1.ConditionTrue {
			continue
		}
		return string(disruptionExitReason(cond.Reason))
	}
	return ""
}

// disruptionExitReason maps a Kubernetes disruption reason to preempted or
// evicted: PreemptionByScheduler is a preemption; TerminationByKubelet,
// EvictionByEvictionAPI, the pod status reason Evicted, or any other
// DisruptionTarget reason (for example a taint-manager or pod-GC removal)
// is reported as evicted.
func disruptionExitReason(reason string) state.ExitReason {
	if reason == corev1.PodReasonPreemptionByScheduler {
		return state.ExitReasonPreempted
	}
	return state.ExitReasonEvicted
}

// PodDisruptionKind returns "preempted" or "evicted" for the Kubernetes
// disruption reason a pod_disrupted LaunchFailure carries in Reason, or ""
// when reason is empty (the pod was deleted without a disruption signal).
func PodDisruptionKind(reason string) string {
	if reason == "" {
		return ""
	}
	return string(disruptionExitReason(reason))
}

// k8sPodWorkspaceRecoverable reports whether a later start of the agent can
// resume its work after the pod is gone: the pod's "workspace" volume is
// persistent storage (a PersistentVolumeClaim, as used by the NFS workspace
// backend, or an NFS volume) rather than an emptyDir. The home backend does
// not matter: every Kubernetes start creates a new pod, so a pod-local home
// session is not kept across restarts anyway, and per-agent Secrets are
// re-created by the start. Read-only on the pod.
func k8sPodWorkspaceRecoverable(pod *corev1.Pod) bool {
	for _, v := range pod.Spec.Volumes {
		if v.Name != "workspace" {
			continue
		}
		return v.PersistentVolumeClaim != nil || v.NFS != nil
	}
	return false
}

// k8sDisruptionPhase returns the agent phase to report for a pod removed by a
// Kubernetes-initiated disruption (preemption or eviction): stopped when the
// workspace survives the pod (k8sPodWorkspaceRecoverable), so a later start
// can resume the work, and error otherwise.
func k8sDisruptionPhase(pod *corev1.Pod) state.Phase {
	if k8sPodWorkspaceRecoverable(pod) {
		return state.PhaseStopped
	}
	return state.PhaseError
}

func (r *KubernetesRuntime) List(ctx context.Context, labelFilter map[string]string) ([]api.AgentInfo, error) {
	namespaces := r.listNamespaces()

	var selector string
	if len(labelFilter) > 0 {
		var selectors []string
		for k, v := range labelFilter {
			selectors = append(selectors, fmt.Sprintf("%s=%s", k, v))
		}
		selector = strings.Join(selectors, ",")
	} else {
		// Default to filtering for scion agents if no specific filter is provided
		selector = "scion.name"
	}

	// Taken before listing: pods a concurrent Run() tracks after this point
	// are not treated as vanished by this List() (k8s_pod_tombstones.go).
	trackSnap := r.podTrack.snapshot()
	var allPods []corev1.Pod
	for _, namespace := range namespaces {
		pods, err := r.Client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: selector,
		})
		if err != nil {
			if namespace != "" {
				return nil, fmt.Errorf("listing pods in namespace %q: %w", namespace, err)
			}
			return nil, err
		}
		allPods = append(allPods, pods.Items...)
	}

	var agents []api.AgentInfo
	// reportedPods marks the pods this List() reports terminal or with a
	// disruption reason; they never get a tombstone once gone.
	reportedPods := make(map[types.UID]bool)
	for _, p := range allPods {
		// We already filtered by selector, but we still double check if scion.name is present
		// just in case the selector logic changes or is broader.
		if _, ok := p.Labels["scion.name"]; !ok {
			continue
		}

		status := string(p.Status.Phase)
		agentStatus := ""
		agentActivity := ""
		detailMessage := ""
		var exitCode *int
		var exitReason string
		switch p.Status.Phase {
		case corev1.PodSucceeded:
			agentStatus = string(state.PhaseStopped)
		case corev1.PodFailed:
			if p.Status.Reason == "DeadlineExceeded" {
				agentStatus = string(state.PhaseStopped)
				agentActivity = string(state.ActivityLimitsExceeded)
				exitReason = string(state.ExitReasonLimitsExceeded)
				detailMessage = api.ReasonMaxDurationBackstop
			} else {
				agentStatus = string(state.PhaseError)
			}
		case corev1.PodPending, corev1.PodRunning, corev1.PodUnknown:
			// Non-terminal pod phases are represented via ContainerStatus and
			// local agent-info state until the agent exits; a Pending pod
			// reports "starting" (below, after the container status check).
		}

		// Try to get more detail from container status
		var resolvedImageDigest string
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name == agentContainerName {
				resolvedImageDigest = ExtractSHA256Digest(cs.ImageID)
				if cs.State.Waiting != nil {
					status = fmt.Sprintf("%s (%s)", p.Status.Phase, cs.State.Waiting.Reason)
				} else if cs.State.Terminated != nil {
					status = fmt.Sprintf("%s (%s)", p.Status.Phase, cs.State.Terminated.Reason)
					if p.Status.Reason != "DeadlineExceeded" {
						ec := int(cs.State.Terminated.ExitCode)
						exitCode = &ec
						if ec != 0 {
							exitReason = string(state.ExitReasonCrashed)
						}
						// The kubelet records OOMKilled when the container was
						// killed for exceeding its memory limit; report it as
						// its own reason (a crash, not a disruption). A
						// DisruptionTarget or Evicted signal below still wins.
						if cs.State.Terminated.Reason == k8sTerminatedReasonOOMKilled {
							exitReason = string(state.ExitReasonOOMKilled)
						}
					}
					if agentStatus == "" {
						if cs.State.Terminated.ExitCode == 0 {
							agentStatus = string(state.PhaseStopped)
						} else {
							agentStatus = string(state.PhaseError)
						}
					}
				}
				break
			}
		}

		// A Pending pod has not started its agent container yet: it is
		// waiting to be scheduled (for example for a node scale-up), pulling
		// images or running init containers. Report it as starting, so
		// agent.Manager.List does not fall back to agent-info.json's phase,
		// which Start sets to running before the pod is created; otherwise a
		// broker heartbeat would report a Pending pod as running and the hub
		// would end an active launch as observed running (ptone/scion#5365).
		// A terminated agent container keeps its stopped/error mapping, and a
		// committed disruption below still overrides this.
		if agentStatus == "" && p.Status.Phase == corev1.PodPending {
			agentStatus = string(state.PhaseStarting)
		}

		// A pod that reached a terminal phase may have gotten there through a
		// Kubernetes-initiated disruption rather than a normal stop or a
		// container crash. Check only once the pod is terminal (agentStatus
		// is stopped or error): a DisruptionTarget condition can appear on a
		// pod that is still running out its grace period, and that pod must
		// not be reported as preempted/evicted before it actually is —
		// unless it is already committed to termination (deletionTimestamp),
		// which the branch below covers.
		//
		// A disrupted pod is reported as stopped when its workspace survives
		// the pod (a later start resumes the work) and as error otherwise
		// (k8sDisruptionPhase), in place of the generic phase mapping.
		if agentStatus == string(state.PhaseStopped) || agentStatus == string(state.PhaseError) {
			if reason := k8sDisruptionExitReason(&p); reason != "" {
				exitReason = reason
				agentStatus = string(k8sDisruptionPhase(&p))
			}
		} else if p.DeletionTimestamp != nil {
			// Scheduler preemption and Eviction API deletions remove the pod
			// object outright once termination completes — often before any
			// heartbeat observes a terminal phase at all, since List() polls
			// rather than watches. A pod with a deletionTimestamp and a live
			// DisruptionTarget condition is already committed to that
			// termination and cannot return to running, so report the reason
			// and the resulting phase now, ahead of it actually stopping.
			// Otherwise no heartbeat may ever report the agent as no longer
			// running (ptone/scion#2669).
			if reason := k8sDisruptionExitReason(&p); reason != "" {
				exitReason = reason
				agentStatus = string(k8sDisruptionPhase(&p))
			}
		}

		info := k8sPodBaseAgentInfo(&p)
		info.ContainerStatus = status
		info.Phase = agentStatus
		if agentActivity != "" {
			info.Activity = agentActivity
		}
		if detailMessage != "" {
			info.Detail = &api.AgentDetail{Message: detailMessage}
		}
		info.ExitCode = exitCode
		info.ExitReason = exitReason
		info.Runtime = r.Name()
		if resolvedImageDigest != "" {
			info.ResolvedImageDigest = resolvedImageDigest
		}
		agents = append(agents, info)
		if agentStatus == string(state.PhaseStopped) || agentStatus == string(state.PhaseError) || exitReason != "" {
			reportedPods[p.UID] = true
		}
	}

	// Pods removed by a preemption or eviction since the last List(),
	// before any List() saw them terminal, are reported as tombstones to
	// the heartbeat (see k8s_pod_tombstones.go).
	agents = append(agents, r.reconcilePodTombstones(ctx, trackSnap, namespaces, labelFilter, allPods, reportedPods)...)
	return agents, nil
}

// k8sTerminatedReasonOOMKilled is the container termination reason the
// kubelet records for a container killed for exceeding its memory limit.
const k8sTerminatedReasonOOMKilled = "OOMKilled"

func (r *KubernetesRuntime) GetLogs(ctx context.Context, id string) (string, error) {
	namespace, podName, err := r.resolveTargetNamespaceAndPod(ctx, id)
	if err != nil {
		return "", err
	}

	req := r.Client.Clientset.CoreV1().Pods(namespace).GetLogs(podName, &corev1.PodLogOptions{Container: agentContainerName})
	podLogs, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = podLogs.Close() }()

	data, err := io.ReadAll(podLogs)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

// k8sAttachCommand switches to the pod's configured user when needed.
// Kubernetes exec has no --user flag. ExecAsUserCmd also handles images
// that already run as that user, where su would prompt for a password.
func k8sAttachCommand(annotations map[string]string) ([]string, error) {
	username := annotations["scion.username"]
	if username == "" {
		username = "scion"
	}
	if !ValidExecUserName.MatchString(username) {
		return nil, fmt.Errorf("invalid username in pod annotation: %q", username)
	}
	return ExecAsUserCmd(username, "tmux attach -t scion"), nil
}

func (r *KubernetesRuntime) agentNamespace(a api.AgentInfo) string {
	if a.Kubernetes != nil && a.Kubernetes.Namespace != "" {
		return a.Kubernetes.Namespace
	}
	return r.effectiveDefaultNamespace()
}

func (r *KubernetesRuntime) Attach(ctx context.Context, id string) error {
	var namespace string
	podName := id
	explicitNamespace := false

	if strings.Contains(id, "/") {
		ns, name, _ := strings.Cut(id, "/")
		ns = strings.TrimSpace(ns)
		if errs := k8svalidation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("invalid kubernetes namespace %q: %s", ns, strings.Join(errs, "; "))
		}
		if !r.isExplicitOperationNamespaceAllowed(ns) {
			return fmt.Errorf(
				"kubernetes namespace %q is not allowed: runtime default namespace is %q; configure runtimes.<name>.allowed_namespaces to permit cross-namespace operations",
				ns, r.effectiveDefaultNamespace(),
			)
		}
		namespace = ns
		podName = name
		explicitNamespace = true
	}

	// Find pod first to check status (and authoritative namespace when bare id).
	agents, err := r.List(ctx, map[string]string{"scion.name": podName})
	if err != nil {
		return fmt.Errorf("failed to list pods: %w", err)
	}

	var matched []api.AgentInfo
	for _, a := range agents {
		agentNS := r.agentNamespace(a)
		if explicitNamespace && agentNS != namespace {
			continue
		}
		if a.ContainerID == podName || a.Name == podName {
			matched = append(matched, a)
		}
	}

	if len(matched) == 0 {
		return fmt.Errorf("agent '%s' pod not found, it may have been deleted", id)
	}
	if len(matched) > 1 && !explicitNamespace {
		var namespaces []string
		for _, a := range matched {
			namespaces = append(namespaces, r.agentNamespace(a))
		}
		return fmt.Errorf("ambiguous agent %q found in multiple namespaces (%s); specify namespace/pod", id, strings.Join(namespaces, ", "))
	}
	agent := &matched[0]

	// Use the actual pod name (ContainerID) which may include a project prefix
	// (e.g., "sciontest--hello" instead of just "hello") and its listed namespace.
	podName = agent.ContainerID
	if !explicitNamespace {
		namespace = r.agentNamespace(*agent)
	}

	// For Kubernetes, we want to ensure it is in Running phase
	if agent.Phase != string(state.PhaseRunning) {
		return fmt.Errorf("agent '%s' is not running (status: %s), use 'scion resume %s' to resume it", id, agent.ContainerStatus, id)
	}

	fmt.Printf("Attaching to pod '%s' (use Ctrl-b d to detach)...\n", podName)

	req := r.Client.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	execCmd, err := k8sAttachCommand(agent.Annotations)
	if err != nil {
		return err
	}

	option := &corev1.PodExecOptions{
		Container: agentContainerName,
		Command:   execCmd,
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       true,
	}
	req.VersionedParams(option, scheme.ParameterCodec)
	realStdin := os.Stdin

	executor, err := remotecommand.NewSPDYExecutor(r.Client.Config, "POST", req.URL())
	if err != nil {
		return err
	}

	// Put the terminal into raw mode to support TUI interactions
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		oldState, err := term.MakeRaw(fd)
		if err != nil {
			return fmt.Errorf("failed to set raw mode: %w", err)
		}
		defer func() { _ = term.Restore(fd, oldState) }()
	}

	// Create a context that can be canceled by our detach sequence
	attachCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Setup terminal resizing support
	sizeQueue := &terminalSizeQueue{
		resizeChan: make(chan remotecommand.TerminalSize, 1),
	}

	// Initial size
	if w, h, err := term.GetSize(fd); err == nil {
		sizeQueue.resizeChan <- remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}
	}

	// Monitor for resize signals (SIGWINCH)
	resized, stopResize := termresize.Notify(attachCtx, fd)
	defer stopResize()
	go func() {
		for {
			select {
			case <-resized:
				if w, h, err := term.GetSize(fd); err == nil {
					sizeQueue.resizeChan <- remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}
				}
			case <-attachCtx.Done():
				return
			}
		}
	}()

	// Trigger a "resize dance" to force TUI redraw. Some TUIs only redraw
	// when they receive a SIGWINCH where the dimensions actually change.
	go func() {
		// Wait for the SPDY stream to be fully established
		time.Sleep(500 * time.Millisecond)
		if w, h, err := term.GetSize(fd); err == nil {
			// 1. Send slightly modified size
			sizeQueue.resizeChan <- remotecommand.TerminalSize{Width: uint16(w - 1), Height: uint16(h)}
			time.Sleep(100 * time.Millisecond)
			// 2. Restore original size
			sizeQueue.resizeChan <- remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}
		}
	}()

	err = executor.StreamWithContext(attachCtx, remotecommand.StreamOptions{
		Stdin:             realStdin,
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
		Tty:               true,
		TerminalSizeQueue: sizeQueue,
	})

	if err != nil {
		// Suppress "context canceled" error when it's the result of a deliberate detach
		if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") {
			return nil
		}
		// Also ignore EOF which can happen on clean detach
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// terminalSizeQueue implements remotecommand.TerminalSizeQueue
type terminalSizeQueue struct {
	resizeChan chan remotecommand.TerminalSize
}

func (t *terminalSizeQueue) Next() *remotecommand.TerminalSize {
	size, ok := <-t.resizeChan
	if !ok {
		return nil
	}
	return &size
}

func (r *KubernetesRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	// Validate image format before accepting it
	if image == "" {
		return false, fmt.Errorf("image name is empty")
	}
	if strings.ContainsAny(image, " \t\n") {
		return false, fmt.Errorf("image name %q contains whitespace", image)
	}
	// K8s pulls images if not present, so we can assume it "exists" or will be pulled.
	// Pull failures are caught during waitForPodReady with detailed error messages.
	return true, nil
}

func (r *KubernetesRuntime) ImageID(ctx context.Context, image string) (string, error) {
	// K8s doesn't have local images — images are pulled by the kubelet.
	return "", nil
}

func (r *KubernetesRuntime) RemoveImage(ctx context.Context, image string) error {
	// K8s doesn't have local images — image lifecycle is managed by the kubelet.
	return nil
}

func (r *KubernetesRuntime) PullImage(ctx context.Context, image string) error {
	// Not strictly needed as Pod creation handles pulling.
	return nil
}

// syncWorkspaceToPod copies the broker's workspace src into a new pod's
// /workspace, leaving out what the pod's annotations exclude
// (k8sWorkspaceSyncExcludes).
func (r *KubernetesRuntime) syncWorkspaceToPod(ctx context.Context, namespace string, pod *corev1.Pod, src string) error {
	return r.syncWithRetry(ctx, func() error {
		return r.syncTransferFn(ctx, namespace, pod.Name, src, "/workspace", k8sWorkspaceSyncExcludes(pod.Annotations))
	})
}

// syncTransferFn copies src on the broker to dest in the pod for the start's
// workspace sync.
func (r *KubernetesRuntime) syncTransferFn(ctx context.Context, namespace, podName, src, dest string, excludes []string) error {
	if r.syncTransfer != nil {
		return r.syncTransfer(ctx, namespace, podName, src, dest, excludes)
	}
	return r.syncToPod(ctx, namespace, podName, src, dest, excludes...)
}

func (r *KubernetesRuntime) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	return r.execWithOptionalStdin(ctx, id, cmd, nil)
}

// ExecWithStdin runs cmd in the pod with stdin piped from the given reader,
// instead of embedding data in cmd's argv. Used to deliver secrets without
// exposing them via a process's command line. See #1355.
func (r *KubernetesRuntime) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	return r.execWithOptionalStdin(ctx, id, cmd, stdin)
}

// wrapExecStreamError builds the error execWithOptionalStdin returns for a
// failed exec stream. It normally embeds stderr for diagnostics, but when
// ctx is marked via WithSensitiveExec it omits stderr entirely: the target
// process's stderr, or (for a stdin-delivered call such as SendKeys's tmux
// invocation) its stdin, can carry caller-supplied content, and embedding it
// here would defeat suppression done anywhere else in the stack. Factored
// out from execWithOptionalStdin so it can be unit-tested without a real
// Kubernetes API server (see TestWrapExecStreamError_SensitiveOmitsStderr).
//
// execWithOptionalStdin's own call site is not separately covered: driving
// a real failing exec stream through remotecommand.NewSPDYExecutor needs a
// server speaking the Kubernetes exec subprotocol, not just a fake
// clientset, and that scaffolding was judged not worth adding for one call
// site that does nothing but forward to this already-tested helper.
func wrapExecStreamError(ctx context.Context, err error, stderr string) error {
	if IsSensitiveExec(ctx) {
		return fmt.Errorf("exec failed: %w", err)
	}
	return fmt.Errorf("exec failed: %w (stderr: %s)", err, stderr)
}

// execWithOptionalStdin is the shared implementation behind Exec and
// ExecWithStdin. stdin may be nil, in which case the exec has no stdin
// stream attached (the historical Exec behaviour).
func (r *KubernetesRuntime) execWithOptionalStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	namespace, podName, err := r.resolveTargetNamespaceAndPod(ctx, id)
	if err != nil {
		return "", err
	}

	req := r.Client.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	// Wrap command to run as the scion user (K8s exec has no --user flag).
	// Shell-quote each argument to handle spaces and special characters,
	// then wrap with the whoami-skip-su helper so it works on images that
	// run as root (su needed) and images that run as scion (su would
	// prompt for a password — see ExecAsUserCmd godoc).
	quoted := make([]string, len(cmd))
	for i, arg := range cmd {
		quoted[i] = fmt.Sprintf("'%s'", strings.ReplaceAll(arg, "'", "'\"'\"'"))
	}
	suCmd := ExecAsUserCmd(r.ExecUser(), strings.Join(quoted, " "))

	option := &corev1.PodExecOptions{
		Container: agentContainerName,
		Command:   suCmd,
		Stdin:     stdin != nil,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}

	req.VersionedParams(
		option,
		scheme.ParameterCodec,
	)

	newExecutor := r.newExecExecutor
	if newExecutor == nil {
		newExecutor = remotecommand.NewSPDYExecutor
	}
	executor, err := newExecutor(r.Client.Config, "POST", req.URL())
	if err != nil {
		return "", err
	}

	// Keep stdout and stderr in separate buffers so StreamWithContext's
	// concurrent stream goroutines never race on a shared bytes.Buffer, then
	// combine them into output (matching Docker/Podman/Apple) while still
	// passing stderr alone to wrapExecStreamError.
	var stdout, stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  stdin,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	output := string(joinCommandOutput(stdout.Bytes(), stderr.Bytes()))
	if err != nil {
		return output, wrapExecStreamError(ctx, err, stderr.String())
	}

	return output, nil
}

// execInPod runs a command in the pod's "agent" container as root (the default
// K8s exec user). This is used for administrative tasks like chown after syncing files.
func (r *KubernetesRuntime) execInPod(ctx context.Context, namespace, podName string, cmd []string) (string, error) {
	execStart := time.Now()
	// cmdName identifies the exec for logging without ever including its
	// arguments: call sites pass fixed command verbs (sh, touch) but never
	// secret or credential values, and this keeps it that way even if a
	// future call site's arguments did carry something sensitive.
	cmdName := ""
	if len(cmd) > 0 {
		cmdName = cmd[0]
	}

	if r.podExec != nil {
		return r.podExec(ctx, namespace, podName, cmd)
	}
	// Guard against fake/test clientsets where Config is nil (no real API server).
	if r.Client.Config == nil {
		return "", fmt.Errorf("K8s REST config not available (test environment)")
	}
	req := r.Client.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	option := &corev1.PodExecOptions{
		Container: agentContainerName,
		Command:   cmd,
		Stdin:     false,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}
	req.VersionedParams(option, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(r.Client.Config, "POST", req.URL())
	if err != nil {
		return "", err
	}

	var stdout, stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		runtimeLog().Debug("exec in pod failed", "pod", podName, "cmd", cmdName,
			"elapsed_ms", time.Since(execStart).Milliseconds(), "error", err)
		return stdout.String(), fmt.Errorf("exec failed: %w (stderr: %s)", err, stderr.String())
	}
	runtimeLog().Debug("exec in pod complete", "pod", podName, "cmd", cmdName,
		"elapsed_ms", time.Since(execStart).Milliseconds())
	return stdout.String(), nil
}

// writeStartCmdToPod streams tmuxCmd over stdin into startCmdPath inside the
// pod's agent container with mode 0600 (owned by the pod user, RunAsUser).
// Writing to a temporary file and atomically renaming replaces any pre-existing
// symlink at startCmdPath rather than following it.
func (r *KubernetesRuntime) writeStartCmdToPod(ctx context.Context, namespace, podName, startCmdPath, tmuxCmd, agentName string) error {
	const writeScript = `umask 077 && dir="$(dirname "$1")" && mkdir -p "$dir" && tmp="${1}.tmp.$$" && cat > "$tmp" && chmod 0600 "$tmp" && mv -f "$tmp" "$1"`
	cmd := []string{"sh", "-c", writeScript, "sh", startCmdPath}
	_, err := r.execInPodWithStdinDialRetry(ctx, namespace, podName, cmd, []byte(tmuxCmd+"\n"), agentName, "start-cmd")
	return err
}

// execInPodWithStdin runs cmd in the pod's "agent" container with stdin bytes
// streamed to the process.
func (r *KubernetesRuntime) execInPodWithStdin(ctx context.Context, namespace, podName string, cmd []string, stdin []byte) (string, error) {
	execStart := time.Now()
	cmdName := ""
	if len(cmd) > 0 {
		cmdName = cmd[0]
	}

	if r.podExecWithStdin != nil {
		return r.podExecWithStdin(ctx, namespace, podName, cmd, stdin)
	}
	if r.podExec != nil {
		return r.podExec(ctx, namespace, podName, cmd)
	}
	if r.Client == nil || r.Client.Config == nil {
		return "", fmt.Errorf("K8s REST config not available (test environment)")
	}
	req := r.Client.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec")

	option := &corev1.PodExecOptions{
		Container: agentContainerName,
		Command:   cmd,
		Stdin:     true,
		Stdout:    true,
		Stderr:    true,
		TTY:       false,
	}
	req.VersionedParams(option, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(r.Client.Config, "POST", req.URL())
	if err != nil {
		return "", err
	}

	var stdout, stderr bytes.Buffer
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  bytes.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		runtimeLog().Debug("exec in pod failed", "pod", podName, "cmd", cmdName,
			"elapsed_ms", time.Since(execStart).Milliseconds(), "error", err)
		return stdout.String(), fmt.Errorf("exec failed: %w (stderr: %s)", err, stderr.String())
	}
	runtimeLog().Debug("exec in pod complete", "pod", podName, "cmd", cmdName,
		"elapsed_ms", time.Since(execStart).Milliseconds())
	return stdout.String(), nil
}

// GetWorkspacePath returns the local workspace path for a Kubernetes pod.
// For K8s, this returns the workspace path stored in annotations when the pod was created.
func (r *KubernetesRuntime) GetWorkspacePath(ctx context.Context, id string) (string, error) {
	namespace, podName, err := r.resolveTargetNamespaceAndPod(ctx, id)
	if err != nil {
		return "", err
	}

	pod, err := r.Client.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get pod: %w", err)
	}

	// Check annotations for workspace path
	if workspace, ok := pod.Annotations["scion.workspace"]; ok && workspace != "" {
		return workspace, nil
	}

	return "", fmt.Errorf("no workspace path found for pod %s", podName)
}

// sharedDirClaimSubPath returns the claim and subPath shared dir name is
// mounted from on a shared backend, failing closed (design G5) when the
// share has no claim or the dir has no resolved subPath, rather than
// falling back to a per-dir claim or an EmptyDir.
//
// The subPath was resolved by pkg/projectfs on the broker (Layout.Resolve
// validates the name and confines the leaf to <subpath root>/<pid>/
// shared-dirs/). This is a second, structurally different gate, so that a
// pod spec is never built from an unchecked subPath: sharedDirName is data
// (it can come from a cloned repo's in-repo settings.yaml), and the
// provisioning init container that mounts these subPaths has CHOWN/FOWNER/
// DAC_OVERRIDE (F-111), so an escaping subPath would be a cross-project
// ownership hijack, not just a leak. The name must pass
// api.ValidateSharedDirs (a slug: no separator, no ".." by construction)
// and the subPath must be a clean relative path ending in
// shared-dirs/<name>.
func sharedDirClaimSubPath(r *SharedDirRealization, sharedDirName string) (claim, subPath string, err error) {
	if err := api.ValidateSharedDirs([]api.SharedDir{{Name: sharedDirName}}); err != nil {
		return "", "", fmt.Errorf("shared dir name %q: %w", sharedDirName, err)
	}
	if !sharedDirNFSShare(r).Mountable() {
		return "", "", fmt.Errorf("shared dir %q: the %s shared-dir storage has no claim "+
			"(server.project_storage nfs.shares[0].pv_name, or gke_shared_volume.pv_claim_name) and no nfs server and export for inline volumes; cannot mount shared dir",
			sharedDirName, r.Backend)
	}
	subPath = r.SubPaths[sharedDirName]
	if subPath == "" {
		return "", "", fmt.Errorf("shared dir %q: no resolved subPath in the shared-dir storage", sharedDirName)
	}
	if !filepath.IsLocal(subPath) || filepath.Clean(subPath) != subPath ||
		filepath.Base(subPath) != sharedDirName || filepath.Base(filepath.Dir(subPath)) != "shared-dirs" {
		return "", "", fmt.Errorf("shared dir %q: resolved subPath %q is not <project>/shared-dirs/%s", sharedDirName, subPath, sharedDirName)
	}
	// The project component is a valid project ID and the realization's
	// own project (pkg/agent always sets it; an empty one fails closed): a
	// subPath can never name another project's tree.
	project := filepath.Base(filepath.Dir(filepath.Dir(subPath)))
	if r.ProjectID == "" || !shareddirs.ValidProjectID(project) || project != r.ProjectID {
		return "", "", fmt.Errorf("shared dir %q: resolved subPath %q is not under this project's tree", sharedDirName, subPath)
	}
	// With the subpath root known (the shared dirs are on the Layout's own
	// nfs share), the subPath must also be in this project's tree below it
	// (checkNFSMountScope). Shared dirs not on the Layout's own nfs share
	// (the transitional split, gke-shared-volume, cloudrun-volume) carry no
	// subpath root, and the shape check above is the check.
	if r.SubPathRoot != "" {
		if err := checkNFSMountScope(filepath.ToSlash(subPath), r.SubPathRoot, r.ProjectID); err != nil {
			return "", "", fmt.Errorf("shared dir %q: %w", sharedDirName, err)
		}
	}
	return r.PVClaimName, subPath, nil
}

// nfsSharedDirMount pairs a shared dir's own name (config.SharedDirs[i].Name,
// e.g. "scratchpad") with its init-container VolumeMount — kept together so
// callers never have to re-derive the name from the mount's k8s volume name
// or its MountPath (F-111 review, tf-lead: keying SCION_SHARED_DIR_PATHS off
// filepath.Base(mountPath) works today but silently collides if two shared
// dirs ever produced the same basename via different target shapes, e.g. one
// InWorkspace and one not; carrying the real name explicitly removes that
// risk rather than reconstructing it from a path).
type nfsSharedDirMount struct {
	Name  string
	Mount corev1.VolumeMount
}

// nfsSharedDirInitMounts returns the workspace-provision init container's
// additional VolumeMounts for shared dirs served from the workspace NFS
// claim by subPath (F-111, design §9): the shared-dir storage is on the
// same claim as the workspace. It mirrors buildPod's shared-dir loop
// exactly (reusing the "workspace" volume for claim-backed shares, or
// "shared-dir-N" for inline NFS shares, with the same subPath/target), so
// the volumes these mounts reference are guaranteed to exist in
// pod.Spec.Volumes once that loop runs later in the same buildPod call.
// Returns nil when the shared dirs are on another claim (the legacy split
// shared-dir export) or on the local backend: the init container does not
// mount those.
func nfsSharedDirInitMounts(config RunConfig) ([]nfsSharedDirMount, error) {
	onWorkspaceClaim := nfsWorkspaceOnShare(config) && workspaceNFSShare(config).Same(sharedDirNFSShare(config.SharedDirStorage))
	if !onWorkspaceClaim || len(config.SharedDirs) == 0 {
		return nil, nil
	}

	k8sContainerWorkspace := config.ContainerWorkspace
	if k8sContainerWorkspace == "" {
		k8sContainerWorkspace = "/workspace"
	}

	claimBacked := !workspaceNFSShare(config).Inline()
	seenInline := make(map[string]string)
	var mounts []nfsSharedDirMount
	for i, sd := range config.SharedDirs {
		target := fmt.Sprintf("/scion-volumes/%s", sd.Name)
		if sd.InWorkspace {
			target = fmt.Sprintf("%s/.scion-volumes/%s", k8sContainerWorkspace, sd.Name)
		}
		// The same volume and subPath as the agent container's mount
		// (an empty subPath for an inline volume).
		sdVol, subPath, err := sharedDirPodVolume(config.SharedDirStorage, i, sd.Name, sd.ReadOnly, target)
		if err != nil {
			return nil, err
		}
		volName := fmt.Sprintf("shared-dir-%d", i)
		if claimBacked {
			volName = nfsVolWorkspace
		} else if sdVol.NFS != nil {
			key := sdVol.NFS.Server + ":" + sdVol.NFS.Path
			if prev, ok := seenInline[key]; ok {
				volName = prev
			} else {
				seenInline[key] = volName
			}
		}
		mounts = append(mounts, nfsSharedDirMount{
			Name: sd.Name,
			Mount: corev1.VolumeMount{
				Name:      volName,
				MountPath: target,
				SubPath:   subPath,
			},
		})
	}
	return mounts, nil
}

// NFSWorktreeContainerPath is where the agent container mounts its own
// worktree in worktree-per-agent mode on the NFS backend, and its working
// directory: /repo-root/worktrees/<agent name>, the same path the local
// runtimes use.
func NFSWorktreeContainerPath(name string) string {
	return "/repo-root/worktrees/" + name
}

// k8sSharedRepoShapeRefusal reports whether this Kubernetes pod would share one
// repository's .git across the project's agents on the NFS export, and the
// neutral end-state message to return if so. The shared-.git shapes are:
//   - worktree-per-agent (NFSWorktreeName set): every agent mounts the shared
//     .git at /repo-root/.git;
//   - shared-workspace (the project's shared checkout, with its .git, mounted at
//     /workspace for every agent), which includes pre-#3998 agents that stay on
//     the shared checkout (nfsKeepSharedCheckout).
//
// Clone-per-agent (NFSAgentDirName set) and empty-per-agent (NFSAgentDirEmpty)
// each get their own agent directory and do not share a .git; the local/emptyDir
// backends do not either. Everything else on the NFS backend is a shared checkout.
//
// The shape is derived from the per-agent workspace fields re-sent on every
// start — NFSWorktreeName, NFSAgentDirName, NFSAgentDirEmpty and the
// SCION_WORKSPACE_GIT env hint; the ephemeral GitCloneForInit can only add a
// refusal, never lift one. So the refusal fires on EVERY start of a shared-repo
// agent, including a bare restart; and an NFS agent whose shape is unset/unknown is
// refused fail-closed rather than brought up on a writable shared checkout.
func k8sSharedRepoShapeRefusal(config RunConfig) (string, bool) {
	if !nfsWorkspaceOnShare(config) {
		return "", false
	}
	// worktree-per-agent: every agent mounts the shared .git.
	if config.NFSWorktreeName != "" {
		return k8sSharedRepoShapeRefusalText, true
	}
	// clone-per-agent and empty-per-agent get their own agent directory and do not
	// share a repository.
	if config.NFSAgentDirName != "" || config.NFSAgentDirEmpty {
		return "", false
	}
	// Otherwise this NFS agent uses the project's shared checkout (shared-workspace).
	// A git-backed shared checkout is the shared-repository shape and is refused on
	// every start (create, restart, or an unset shape). A non-git shared workspace
	// has no shared .git and is allowed — but only when the signals positively say
	// non-git; if git-ness cannot be determined, refuse (fail closed).
	if config.GitCloneForInit != nil {
		return k8sSharedRepoShapeRefusalText, true
	}
	if v, present := runConfigEnvValue(config, "SCION_WORKSPACE_GIT"); present {
		if b, ok := util.ParseBool(v); ok && !b {
			return "", false // positively non-git
		}
	}
	return k8sSharedRepoShapeRefusalText, true
}

// runConfigEnvValue returns the value of the given key in config.Env ("KEY=VALUE"
// entries), and whether it was present.
func runConfigEnvValue(config RunConfig, key string) (string, bool) {
	for _, kv := range config.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// k8sSharedRepoShapeRefusalText is the exact neutral end-state message returned
// when a Kubernetes start is refused for the shared-repository shape.
const k8sSharedRepoShapeRefusalText = "Kubernetes does not support agents that share one git repository on NFS: this agent is " +
	"worktree-per-agent, or uses the project's shared workspace and the runtime broker cannot confirm " +
	"that the shared workspace is not a git repository. Re-create the agent as clone-per-agent, " +
	"or run it on a local or Docker broker. Work not pushed from the existing agent remains in " +
	"the project's shared checkout on the workspace storage."

// k8sGitAdminReadOnlyMounts returns the read-only subPath volumeMounts that
// narrow the shared .git admin surface for a worktree-per-agent agent container.
// The shared .git subPath itself is mounted read-write
// elsewhere (objects and refs must be writable for commit); these layer
// read-only over hooks/, info/, objects/info/ and worktrees/, with the agent's
// own worktrees/<name>/ re-mounted read-write on top so it can still write its
// own HEAD/index/logs. gitSubPath is the export-relative path of the shared
// .git; ownWorktreeName is this agent's worktree admin dir name.
//
// Note: this does NOT make .git/config read-only — the per-agent private config
// on Kubernetes needs the seeded copy on the export and is a tracked follow-up;
// until it lands the shared config stays read-write (documented residual).
func k8sGitAdminReadOnlyMounts(gitSubPath, ownWorktreeName string) []corev1.VolumeMount {
	const base = "/repo-root/.git"
	ro := func(rel string) corev1.VolumeMount {
		return corev1.VolumeMount{
			Name:      "workspace",
			MountPath: path.Join(base, rel),
			SubPath:   path.Join(gitSubPath, rel),
			ReadOnly:  true,
		}
	}
	mounts := []corev1.VolumeMount{
		ro("hooks"),
		ro("info"),
		ro(path.Join("objects", "info")),
		ro("worktrees"),
	}
	if ownWorktreeName != "" {
		// The agent's own worktree admin dir is read-write on top of the
		// read-only worktrees/ dir (its gitdir/config.worktree are not singled
		// out read-only here — unlike the bind-mount runtimes; the shared-repo
		// shape is refused at start and the shared-config follow-up adds the
		// per-worktree file pins).
		mounts = append(mounts, corev1.VolumeMount{
			Name:      "workspace",
			MountPath: path.Join(base, "worktrees", ownWorktreeName),
			SubPath:   path.Join(gitSubPath, "worktrees", ownWorktreeName),
		})
	}
	return mounts
}

// k8sNFSGitAdminMounts places k8sGitAdminReadOnlyMounts' entries on the
// workspace share. Entries inside .git are mounted from the .git volume so
// the node resolves them within it: inline, each is a subPath mount of the
// nfsVolGit volume (already added by mount), not a volume of its own; with
// a claim, each is the claim subPath mount, as before.
func k8sNFSGitAdminMounts(nfsVols *nfsPodVolumes, gitSubPath, ownWorktreeName string) ([]corev1.VolumeMount, error) {
	var mounts []corev1.VolumeMount
	for _, am := range k8sGitAdminReadOnlyMounts(gitSubPath, ownWorktreeName) {
		placed, err := nfsVols.mountWithin(nfsVolGit, am.SubPath, am.MountPath, am.ReadOnly)
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, placed)
	}
	return mounts, nil
}

// nfsWorktreeSubPaths returns the subPaths of the shared checkout's .git and
// of the agent's worktree (<workspace>/worktrees/<agent name>) for
// worktree-per-agent mode. name must be the agent's slug (lower-case
// letters, digits and dashes), so it is always a single path segment.
func nfsWorktreeSubPaths(workspaceSubPath, name string) (gitSubPath, worktreeSubPath string, err error) {
	if slug, err := api.ValidateAgentName(name); err != nil || slug != name {
		return "", "", fmt.Errorf("worktree-per-agent: agent name %q is not an agent slug", name)
	}
	if workspaceSubPath == "" {
		return "", "", fmt.Errorf("worktree-per-agent: the NFS workspace subPath is empty")
	}
	// A Kubernetes subPath always uses forward slashes, whatever the OS.
	return path.Join(workspaceSubPath, ".git"), path.Join(workspaceSubPath, "worktrees", name), nil
}

// NFSAgentDirSubPath returns the export-relative path of an agent's directory,
// <project>/agents/<agent name>. workspaceSubPath is either the project's
// workspace path (<project>/workspace) or, when the backend already resolved an
// agent-scoped workspace (such as empty-per-agent), the agent's own workspace
// path (<project>/agents/<agent name>/workspace). name must be the agent's slug
// (lower-case letters, digits and dashes), so it is always a single path
// segment.
func NFSAgentDirSubPath(workspaceSubPath, name string) (string, error) {
	if slug, err := api.ValidateAgentName(name); err != nil || slug != name {
		return "", fmt.Errorf("clone-per-agent: agent name %q is not an agent slug", name)
	}
	if workspaceSubPath == "" || !filepath.IsLocal(workspaceSubPath) || filepath.Base(workspaceSubPath) != "workspace" || filepath.Dir(workspaceSubPath) == "." {
		return "", fmt.Errorf("clone-per-agent: unexpected NFS workspace subPath %q", workspaceSubPath)
	}
	parent := filepath.Dir(workspaceSubPath)
	if grandparent := filepath.Dir(parent); filepath.Base(grandparent) == "agents" && filepath.Dir(grandparent) != "." {
		if filepath.Base(parent) != name {
			return "", fmt.Errorf("clone-per-agent: NFS workspace subPath %q does not match agent %q", workspaceSubPath, name)
		}
		return parent, nil
	}
	return filepath.Join(parent, "agents", name), nil
}

// nfsInitContainerInjected reports whether buildPod would add the
// workspace-provision init container for this config — the same gate used
// there (F-111: nfs backend + a bound PV claim or an inline share,
// independent of git config).
// Used by Run() to decide whether it's safe to skip the tar-based workspace
// sync (only true when something actually pre-populates the workspace).
func nfsInitContainerInjected(config RunConfig) bool {
	return nfsWorkspaceOnShare(config)
}

// K8sContainerUID is the uid agent pods run as (pod RunAsUser/RunAsGroup):
// the image's non-root scion user. The NFS provisioning init container
// chowns the workspace to this uid so the agent owns what it clones.
//
// Heads-up: server.workspace_storage.nfs.uid is deliberately not applied
// on Kubernetes (#2608); agents always run as 1000 here, and the broker
// logs a warning when nfs.uid is set to another value (see
// warnK8sNFSUIDIgnored in pkg/agent). Unlike the docker runtime, which
// starts as root and drops to the configured uid, the pod is non-root from
// the first process (RunAsUser/RunAsNonRoot in buildPod's
// podSecurityContext), and the image's /etc/passwd only has scion as uid
// 1000, so a different RunAsUser would have no user name, no home and no
// way to su to it. The provision init container itself runs as uid 0
// whatever the pod uid is (see its securityContext override and the
// pod-level RunAsUser=1000/RunAsNonRoot=true note there); what depends on
// 1000 is the chown target buildPod passes to nfsProvisionCommand, which is
// K8sContainerUID, not the configured nfs.uid.
//
// Honouring nfs.uid on Kubernetes (option B) would need at least:
//   - a passwd entry for the uid, e.g. written by an init container or
//     provided at run time with nss_wrapper;
//   - exec and attach that do not su to a user by name (ExecAsUserCmd and
//     its callers in the broker PTY handlers);
//   - a writable home directory for that uid;
//   - a one-off re-own of existing workspace and agent trees on the export
//     that are owned by 1000;
//   - broker delete rights over files owned by that uid on the export.
const K8sContainerUID int64 = 1000

// nfsProvisionCommand builds the Command slice for the provisioning init
// container. It invokes `sciontool provision` with numeric flags for depth
// and the workspace ownership uid/gid. URL and branch are passed via env vars
// (nfsProvisionEnv) to prevent shell injection.
//
// buildPod passes the identity the agent container runs as: uid is the pod
// RunAsUser (K8sContainerUID) and gid is the pod fsGroup (the resolved
// workspace_storage.nfs gid). A zero value omits the flag, so sciontool's
// own default of 1000 applies.
func nfsProvisionCommand(gc *api.GitCloneConfig, uid, gid int64) []string {
	cmd := []string{"sciontool", "provision"}
	if gc != nil && gc.URL != "" && gc.Depth != nil {
		cmd = append(cmd, "--depth", fmt.Sprintf("%d", *gc.Depth))
	}
	if uid != 0 {
		cmd = append(cmd, "--uid", strconv.FormatInt(uid, 10))
	}
	if gid != 0 {
		cmd = append(cmd, "--gid", strconv.FormatInt(gid, 10))
	}
	return cmd
}

// nfsProvisionEnv returns the environment variables for the NFS init
// container. URL, branch and token remote are passed as env vars to prevent
// shell injection.
func nfsProvisionEnv(gc *api.GitCloneConfig) []corev1.EnvVar {
	if gc == nil {
		return nil
	}
	envs := []corev1.EnvVar{
		{Name: "SCION_CLONE_URL", Value: gc.URL},
	}
	if gc.Branch != "" {
		envs = append(envs, corev1.EnvVar{Name: "SCION_CLONE_BRANCH", Value: gc.Branch})
	}
	// The project's recorded remote, relayed unchanged: sciontool provision
	// offers the git token to the clone only when the clone URL names it, and
	// offers none without it.
	if gc.TokenRemote != "" {
		envs = append(envs, corev1.EnvVar{Name: api.EnvGitTokenRemote, Value: gc.TokenRemote})
	}
	return envs
}

// sharedDirSupplementalGroups returns the shared-dir leaf groups
// (RunConfig.SharedDirStorage.SupplementalGroups, already guarded by
// pkg/agent) to add as pod supplementalGroups, so the agent can write files
// other agent kinds create in the leaf's group (ptone/scion#3155). A gid
// equal to fsGroup is skipped, since Kubernetes already adds fsGroup. Nil
// when the agent mounts no shared dir from a shared backend, leaving the
// pod spec unchanged.
func sharedDirSupplementalGroups(config RunConfig, fsGroup int64) []int64 {
	if !config.SharedDirStorage.Shared() || len(config.SharedDirs) == 0 {
		return nil
	}
	var out []int64
	for _, gid := range config.SharedDirStorage.SupplementalGroups {
		if gid <= 0 || gid == fsGroup {
			continue
		}
		out = append(out, gid)
	}
	return out
}

// withSupplementalGIDsEnv removes every SupplementalGIDsEnvVar entry from
// env and, when groups is non-empty, appends the broker's own value listing
// exactly those gids (ptone/scion#3155).
func withSupplementalGIDsEnv(env []corev1.EnvVar, groups []int64) []corev1.EnvVar {
	// A new backing array (room for the broker's own entry), so the
	// caller's slice is never modified.
	out := make([]corev1.EnvVar, 0, len(env)+1)
	for _, ev := range env {
		if ev.Name != SupplementalGIDsEnvVar {
			out = append(out, ev)
		}
	}
	if len(groups) == 0 {
		return out
	}
	ids := make([]string, 0, len(groups))
	for _, gid := range groups {
		ids = append(ids, strconv.FormatInt(gid, 10))
	}
	return append(out, corev1.EnvVar{Name: SupplementalGIDsEnvVar, Value: strings.Join(ids, ",")})
}

// k8sWorkspaceAgentsAnnotation marks a pod whose workspace tar syncs leave
// the in-project agents root out (ptone/scion#5513). buildPod sets it from
// k8sWorkspaceAgentsExcluded only; a caller-supplied value is dropped.
const k8sWorkspaceAgentsAnnotation = "scion.workspace_agents_excluded"

// k8sAgentsMaskVolume names the pod volume that shadows the in-project
// agents root of an NFS-shared workspace.
const k8sAgentsMaskVolume = "agents-mask"

// k8sAgentsMaskSizeLimit caps the memory-backed mask volume, which is meant
// to stay empty (every tar sync leaves the path out). Where the kubelet
// sizes memory-backed emptyDirs to their limit, writes past it fail with
// ENOSPC in the container; otherwise the eviction manager evicts the pod
// once usage exceeds it, and with RestartPolicy Never the agent stops.
// Docker's tmpfs mask has no limit.
const k8sAgentsMaskSizeLimit = "1Mi"

// k8sWorkspaceAgentsExcluded decides how a pod that mounts the shared
// workspace at /workspace keeps the in-project agents root out of the
// agent's view. excluded: every workspace tar sync leaves the path out,
// under the same condition as Docker's mask. That is the whole control on
// the local backend, whose per-pod emptyDir is filled only by the sync.
// maskTarget: on an NFS-shared workspace, which the pod mounts directly,
// the path is also shadowed with an empty volume, but only when
// <workspace>/.scion/agents already exists on the broker's view of the
// export, so the mount point is never created there.
func k8sWorkspaceAgentsExcluded(config RunConfig, nfsShared bool) (excluded bool, maskTarget string) {
	target, ok := sharedWorkspaceAgentsMaskTarget(config, "/workspace", false)
	if !ok {
		return false, ""
	}
	// Workspace resolved to the repo root above, so checking the agents dir
	// under it is the requireAgentsDir condition without resolving again.
	if nfsShared {
		if isDir(filepath.Join(config.RepoRoot, filepath.FromSlash(sharedWorkspaceAgentsDir))) {
			maskTarget = target
		} else {
			runtimeLog().Debug("Not masking the in-project agents dir: it does not exist", "agent", config.Name)
		}
	}
	return true, maskTarget
}

// k8sAgentsMaskPodVolume is the pod volume that shadows the in-project
// agents root: an empty, memory-backed emptyDir, like Docker's tmpfs.
func k8sAgentsMaskPodVolume() corev1.Volume {
	limit := resource.MustParse(k8sAgentsMaskSizeLimit)
	return corev1.Volume{
		Name: k8sAgentsMaskVolume,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &limit},
		},
	}
}

// withScionAnnotation returns annotations with key set to value when set
// is true and key removed otherwise. buildPod uses it for the annotations
// it owns (k8sHomeStorageAnnotation, k8sWorkspaceAgentsAnnotation), so a
// caller-supplied value never survives. The input map is not modified; it
// is returned as is when no change is needed.
func withScionAnnotation(annotations map[string]string, key, value string, set bool) map[string]string {
	if _, has := annotations[key]; !set && !has {
		return annotations
	}
	out := make(map[string]string, len(annotations)+1)
	for k, v := range annotations {
		out[k] = v
	}
	delete(out, key)
	if set {
		out[key] = value
	}
	return out
}

// k8sProjectConfigVolumeMount returns the read-only mount of the project
// configuration directory (or .scion marker file) of an NFS-shared
// workspace, whose broker-side view is config.Workspace, over the pod's
// /workspace mount of the same export. ok is false when the workspace has
// no .scion entry. A workspace the broker cannot see (including a symlink
// whose target is unreachable), or a .scion entry it cannot check, is an
// error: the pod is refused rather than built without the read-only mount.
func k8sProjectConfigVolumeMount(config RunConfig, vols *nfsPodVolumes) (corev1.VolumeMount, bool, error) {
	// The NFS-shared pod mounts the project's shared workspace
	// (config.Workspace, the export subPath) at /workspace, whatever repo
	// root git metadata reports for it.
	if config.Workspace == "" || config.AgentOwnWorkspace {
		return corev1.VolumeMount{}, false, nil
	}
	// The broker must see the shared workspace to decide; a workspace it
	// cannot check refuses the pod rather than omit the read-only mount.
	if _, err := os.Stat(config.Workspace); err != nil {
		return corev1.VolumeMount{}, false, fmt.Errorf("cannot check the shared workspace for project configuration to mount read-only: %w", err)
	}
	// A .scion marker file is mounted read-only like a directory, with a
	// claim and inline alike: inline, the entry is a subPath mount of the
	// workspace volume (below), which can mount a single file.
	if _, _, ok, err := workspaceProjectConfigMount(config.Workspace, "/workspace", true); err != nil || !ok {
		return corev1.VolumeMount{}, false, err
	}
	// The entry is realized through the layout authority as a pod mount of
	// the workspace share, by the workspace's subPath (design §P1a rule 3:
	// the workspace's .scion entry, never the project root).
	entry, err := projectfs.ProjectConfigEntry(projectfs.Resolved{
		Backend: projectfs.BackendNFS, Kind: projectfs.KindWorkspace,
		HostPath: config.Workspace, SubPath: config.NFSSubPath, Target: "/workspace",
	})
	if err != nil {
		return corev1.VolumeMount{}, false, err
	}
	if entry.SubPath == "" {
		return corev1.VolumeMount{}, false, fmt.Errorf("projectfs: invalid subPath %q", entry.SubPath)
	}
	// Inline, the entry sits inside the agent-writable workspace directory,
	// so it is mounted from the workspace volume by its subPath (the node
	// resolves it within that volume), not as an inline volume of its own.
	m, err := vols.mountWithin(nfsVolWorkspace, entry.SubPath, entry.Target, entry.ReadOnly)
	if err != nil {
		return corev1.VolumeMount{}, false, err
	}
	return m, true, nil
}

// k8sWorkspaceSyncExcludes returns the workspace paths a tar sync to a
// pod with these annotations leaves out. The annotation records the
// decision buildPod made, so no RepoRoot is needed.
func k8sWorkspaceSyncExcludes(annotations map[string]string) []string {
	if annotations[k8sWorkspaceAgentsAnnotation] == "true" {
		return []string{sharedWorkspaceAgentsDir}
	}
	return nil
}
