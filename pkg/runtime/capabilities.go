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
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// ErrLogsNotSupported is returned by GetLogs when a runtime cannot serve
// per-agent logs at all — for example because the underlying platform has no
// per-actor log RPC, or because logs are only readable at a level shared
// across tenants and would leak another agent's output. runtimebroker maps
// this, via errors.Is, to a fixed 501 response, so a wrapped error's own
// text never reaches a caller in its place. A runtime that supports logs
// never returns this.
var ErrLogsNotSupported = errors.New("agent logs are not available on this runtime")

// TailLogsRuntime is an optional capability a Runtime may implement when it
// can apply a line-count tail limit closer to the log source (for example an
// in-actor control endpoint accepting ?lines=N) instead of transferring the
// full log buffer before the broker slices it. tail == 0 requests all
// available logs up to the runtime's own byte cap; negative values or values
// exceeding api.MaxAgentLogTail are rejected.
type TailLogsRuntime interface {
	GetLogsTail(ctx context.Context, id string, tail int) (string, error)
}

// ExecCapability is implemented by a runtime whose exec depends on its
// configuration. ExecAvailable reports, without running anything, whether
// Exec and ExecWithStdin can reach an agent at all (for Cloud Run: an exec
// connector is configured). It says nothing about a particular container
// or its tmux session. A runtime that does not implement it always has
// exec.
type ExecCapability interface {
	ExecAvailable() bool
}

// RecordlessActor identifies one actor a RecordlessActorProber found running
// with no in-memory record of which request created it — for example, after
// the runtime's own process restarted. UID should be a globally unique,
// backend-assigned identifier (not derived from Name alone), so a caller
// checking more than one runtime instance can dedupe by actor identity
// rather than by a name that can collide across instances.
type RecordlessActor struct {
	Name string
	UID  string
}

// RecordlessActorProber is an optional capability a Runtime may implement
// when it cannot always tell a project-scoped caller "not found" apart from
// "this process lost the record that would prove it" — a runtime whose
// actors carry no labels the broker can query after a restart is one
// example. RecordlessActors reports the runtime's own scope
// for projectID (for example, a namespace) and the names of any actor in it
// with no such record, so a caller can turn a would-be not-found into an
// explicit, distinguishable error instead of an idempotent success that
// would silently orphan the actor.
//
// A runtime that always keeps an authoritative record of what it is running
// does not need to implement this interface; the type assertion simply
// fails for it, and its callers' behavior is unchanged.
type RecordlessActorProber interface {
	RecordlessActors(ctx context.Context, projectID string) (scope string, actors []RecordlessActor, err error)
}

// PerProfileInstancesRuntime is an optional capability a Runtime may
// implement to say that its instances are bound to a specific profile's
// configuration, so a request naming a different profile of the same
// runtime type needs its own manager rather than the one already built for
// the default runtime. For most runtimes a matching type means the same
// backend and the default manager can serve any profile of that type; a
// runtime whose instance carries profile-specific settings (for example a
// per-profile egress policy) cannot be shared that way.
//
// A runtime that does not implement this interface, or reports false, keeps
// the type-only behavior: a profile resolving to the default runtime's type
// is served by the default manager.
type PerProfileInstancesRuntime interface {
	PerProfileInstances() bool
}

// HasPerProfileInstances reports whether rt implements
// PerProfileInstancesRuntime and reports true.
func HasPerProfileInstances(rt Runtime) bool {
	pp, ok := rt.(PerProfileInstancesRuntime)
	return ok && pp.PerProfileInstances()
}

// CopiedAgentHomeRuntime is an optional capability a Runtime may implement
// when the container's agent home is a one-way copy the runtime makes during
// Run (never a mount of the host's agent home), and the harness cannot start
// until Run has returned successfully. For such a runtime the host's
// agent-info.json is not shared with the container while it runs (only an
// explicit user `scion sync from` copies the container home back), so the
// host may write it after Run returns and still keep the ptone/scion#4766
// invariant (no host write while the container may read the file).
// Start then records "starting" before Run and "running" once Run returns,
// so no reader sees "running" while the runtime is still preparing the
// container.
//
// A runtime that does not implement this interface, or reports false, keeps
// the default behavior: "running" is recorded before Run and the host does
// not write agent-info.json after it.
type CopiedAgentHomeRuntime interface {
	CopiesAgentHome() bool
}

// CopiesAgentHome reports whether rt implements CopiedAgentHomeRuntime and
// reports true.
func CopiesAgentHome(rt Runtime) bool {
	c, ok := rt.(CopiedAgentHomeRuntime)
	return ok && c.CopiesAgentHome()
}

// BrokerReadableHomeRuntime is an optional capability a Runtime may implement
// to report whether the Runtime Broker can directly read an agent's home
// directory on the broker host (for example via a bind mount or a
// broker-mounted NFS share) after the container exits.
//
// A runtime that does not implement this interface, or reports false, is
// treated as not broker-readable (for example plain Kubernetes pods,
// cloudrun-sandbox, substrate, and mock).
type BrokerReadableHomeRuntime interface {
	HomeReadableByBroker() bool
}

// HomeReadableByBroker reports whether rt implements
// BrokerReadableHomeRuntime and reports true.
func HomeReadableByBroker(rt Runtime) bool {
	if rt == nil {
		return false
	}
	r, ok := rt.(BrokerReadableHomeRuntime)
	return ok && r.HomeReadableByBroker()
}

// AttachCapableRuntime is an optional capability a Runtime may implement to
// report whether it supports interactive attach — a PTY or exec primitive a
// caller can dial to reach an actor's running session. Attach has always
// been available before this capability existed, so a runtime that does not
// implement this interface is treated as supporting it; only a runtime that
// explicitly lacks the primitive (for example, one whose broker rejects the
// PTY stream outright) needs to opt out by implementing this and reporting
// false.
type AttachCapableRuntime interface {
	SupportsAttach() bool
}

// HasAttachSupport reports whether rt supports interactive attach: true
// unless rt implements AttachCapableRuntime and reports false. A runtime
// that doesn't implement the interface — the common case — is supported by
// default (missing capability ⇒ supported).
func HasAttachSupport(rt Runtime) bool {
	ac, ok := rt.(AttachCapableRuntime)
	return !ok || ac.SupportsAttach()
}

// PTYStream is an interactive terminal stream dialed directly by a
// PTYDialerRuntime (for example Substrate's /scion/v1/pty WebSocket over
// atenet-router) instead of via a host container CLI or Kubernetes SPDY.
type PTYStream interface {
	// Read returns raw terminal output bytes from the remote PTY. When the
	// remote session ends cleanly (e.g. tmux detached cleanly with close
	// code 1000), Read returns io.EOF and CleanExit() returns true.
	Read(p []byte) (int, error)
	// Write sends raw terminal input bytes to the remote PTY.
	Write(p []byte) (int, error)
	// Resize sends a terminal window size change to the remote PTY.
	Resize(cols, rows int) error
	// CleanExit reports whether the remote PTY process exited cleanly (0)
	// rather than ending via transport drop or non-zero exit. Only meaningful
	// after Read returns an error / io.EOF.
	CleanExit() bool
	// Close tears down the stream and unblocks any pending Read or Write.
	Close() error
}

// ErrPTYUnsupported is returned by PTYDialerRuntime.DialPTY when the actor's
// control server does not expose the interactive PTY endpoint (for example an
// older actor image returning HTTP 404 on /scion/v1/pty). runtimebroker checks
// this via errors.Is after confirming the actor is still running and maps it to
// terminal close code 4501 (attach_unsupported) rather than retrying.
var ErrPTYUnsupported = errors.New("runtime PTY endpoint unsupported")

// PTYDialerRuntime is an optional capability implemented by runtimes that
// establish interactive PTY streams directly rather than via local container
// CLI exec or Kubernetes SPDY remotecommand.
type PTYDialerRuntime interface {
	DialPTY(ctx context.Context, id string, cols, rows int) (PTYStream, error)
}

// AsyncLaunchUnsupportedRuntime is an optional capability a Runtime may
// implement to report that it cannot serve an asynchronous launch. An async
// launch depends on the runtime calling RunConfig.Checkpoint and
// RunConfig.OnResourceCreated from Run, so the broker can cancel the launch
// at a checkpoint and clean up the resources the runtime reported. A runtime
// that does not call those hooks reports true here, and the broker falls
// back to a synchronous create for it.
//
// A runtime that does not implement this interface is treated as supporting
// async launch (missing capability ⇒ supported).
type AsyncLaunchUnsupportedRuntime interface {
	AsyncLaunchUnsupported() bool
}

// HasAsyncLaunchSupport reports whether rt can serve an asynchronous
// launch: true unless rt implements AsyncLaunchUnsupportedRuntime and
// reports true.
func HasAsyncLaunchSupport(rt Runtime) bool {
	au, ok := rt.(AsyncLaunchUnsupportedRuntime)
	return !ok || !au.AsyncLaunchUnsupported()
}

// EmptyPerAgentCapableRuntime is an optional capability a Runtime may
// implement to report whether it can run an empty-per-agent workspace
// (design #2703): a private, non-git per-agent directory on the node or pod.
// A runtime that does not implement it is treated as supporting the mode;
// one that cannot (Cloud Run, which rejects the mode at Run) opts out by
// implementing this and reporting false.
type EmptyPerAgentCapableRuntime interface {
	SupportsEmptyPerAgentWorkspace() bool
}

// HasEmptyPerAgentSupport reports whether rt supports empty-per-agent
// workspaces: true unless rt implements EmptyPerAgentCapableRuntime and
// reports false. Brokers advertise it per default runtime, like Attach.
func HasEmptyPerAgentSupport(rt Runtime) bool {
	ec, ok := rt.(EmptyPerAgentCapableRuntime)
	return !ok || ec.SupportsEmptyPerAgentWorkspace()
}

// EphemeralPersistenceRuntime is an optional capability a Runtime implements
// when it can run an agent with api.PersistenceEphemeral: a fresh home and
// workspace at every start (ptone/scion#7780). No runtime implements it
// yet (Cloud Run will); a runtime without it refuses an ephemeral start
// (CheckPersistenceSupported).
type EphemeralPersistenceRuntime interface {
	SupportsEphemeralPersistence() bool
}

// HasEphemeralPersistenceSupport reports whether rt implements
// EphemeralPersistenceRuntime and reports true (missing capability means
// unsupported).
func HasEphemeralPersistenceSupport(rt Runtime) bool {
	ep, ok := rt.(EphemeralPersistenceRuntime)
	return ok && ep.SupportsEphemeralPersistence()
}

// CheckPersistenceSupported refuses an ephemeral run on a runtime without
// HasEphemeralPersistenceSupport. The hub refuses such a create already;
// this backs it up for a dispatch that bypasses it.
func CheckPersistenceSupported(rt Runtime, p api.Persistence) error {
	if p.IsEphemeral() && !HasEphemeralPersistenceSupport(rt) {
		name := "selected"
		if rt != nil {
			name = rt.Name()
		}
		return fmt.Errorf("ephemeral persistence is not supported by the %s runtime", name)
	}
	return nil
}

// AgentResourceCleaner is an optional capability a Runtime may implement
// when it creates per-agent objects alongside the container (for example
// the Kubernetes runtime's per-agent Secrets and SecretProviderClass).
// Delete removes those objects together with the container, but a delete
// only reaches Delete when the container is still listed. When the container
// was already removed outside scion (a preempted or evicted pod, for
// example), the agent delete calls CleanupAgentResources instead so those
// objects do not stay behind.
//
// agentName is the agent slug (the scion.name label) and projectID the
// agent's project ID (the scion.project_id label). Implementations must
// select objects by both, never by name alone, and must leave alone the
// objects of an agent whose container still exists. A projectID of ""
// is a no-op: without a project there is no safe scope.
//
// runID is the run the delete names (ptone/scion#2550). When it is set,
// implementations must select only that run's objects (the scion.run_id
// label equal to runID) and legacy objects carrying no run label, never an
// object labelled with another run: a delete naming an older run must not
// remove the objects a newer run's start has created before its container
// exists. An empty runID (a delete naming no run) selects by name and
// project, as before run IDs existed.
//
// Known limitation: without a runID there is no incarnation check. A start
// of the same agent still in progress (its objects created, its container
// not yet) could lose its objects; the worst case is that start failing.
// The broker cancels local launches of the agent before a delete resolves.
type AgentResourceCleaner interface {
	CleanupAgentResources(ctx context.Context, agentName, projectID, runID string) error
}

// OwnedAgentResourceCleaner is AgentResourceCleaner for a flat Runtime
// Broker instance's agents (ptone/scion#3274): it also selects by the
// reserved owner label (api.LabelRuntimeBrokerID = runtimeBrokerID), so it
// never removes another instance's (or an unlabeled) object with the same
// name and project. runID scopes the cleanup exactly as on
// AgentResourceCleaner (an empty runID selects by name, project and owner).
// An empty or invalid runtimeBrokerID is an error and nothing is removed.
type OwnedAgentResourceCleaner interface {
	CleanupOwnedAgentResources(ctx context.Context, agentName, projectID, runtimeBrokerID, runID string) error
}

// EgressPlaceholderEnvRuntime is an optional capability a Runtime may
// implement when its egress gateway injects credentials on the wire (for
// example Substrate's atenet-egress replace_headers with placeholder_env) so
// raw secrets stay out of actor memory and staged harness secret files.
// EgressPlaceholderEnv returns a map of environment variable name to
// non-secret placeholder value, or nil when none are configured.
type EgressPlaceholderEnvRuntime interface {
	EgressPlaceholderEnv() map[string]string
}

// RuntimeEgressPlaceholderEnv returns rt's configured egress credential
// placeholder env vars, or nil when rt does not implement
// EgressPlaceholderEnvRuntime or has none configured.
func RuntimeEgressPlaceholderEnv(rt Runtime) map[string]string {
	if p, ok := rt.(EgressPlaceholderEnvRuntime); ok {
		return p.EgressPlaceholderEnv()
	}
	return nil
}

// TemplateGCResult summarizes one periodic template garbage-collection sweep.
type TemplateGCResult struct {
	Scanned           int
	Deleted           int
	SkippedReferenced int
	SkippedActive     int
	SkippedFresh      int
	Failed            int
}

// TemplateGarbageCollector is an optional capability a Runtime may implement
// when it builds shared backend templates (such as Substrate ActorTemplates
// with golden snapshots) that outlive individual agents and need periodic
// garbage collection.
type TemplateGarbageCollector interface {
	// TemplateGCInterval returns how often the broker should run
	// CollectUnusedTemplates for this runtime. A zero or negative duration
	// disables periodic collection.
	TemplateGCInterval() time.Duration
	// CollectUnusedTemplates sweeps unused Scion-managed templates according
	// to the runtime's configured TTL and/or LRU policy, skipping any
	// template referenced by active or suspended actors, snapshots, or tags.
	CollectUnusedTemplates(ctx context.Context) (TemplateGCResult, error)
}
