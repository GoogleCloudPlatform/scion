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

package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

type Manager interface {
	// Provision prepares the agent directory and configuration without starting it
	Provision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error)

	// Reprovision re-renders an existing agent's on-disk configuration from
	// the current template/harness-config catalog (a `scion reincarnate`
	// request), preserving its home directory and clone-per-agent workspace.
	// See AgentManager.Reprovision for the full contract.
	Reprovision(ctx context.Context, opts api.StartOptions) (*api.ScionConfig, error)

	// Preflight resolves opts' template and harness config without
	// provisioning, cloning, writing files or calling the runtime (design
	// t1-async-create-v11.md §3.1 "Admission", §7 P1b-1). It returns
	// config.ErrTemplateNotFound or config.ErrHarnessConfigNotFound exactly
	// as Provision/Start would, so an async create's admission phase can
	// surface those synchronously before accepting the launch.
	Preflight(ctx context.Context, opts api.StartOptions) error

	// CleanupLaunch deletes the runtime resources an aborted launch created
	// (design §3.8.4). See AgentManager.CleanupLaunch for the UID-precondition
	// and fresh-context contract.
	CleanupLaunch(ctx context.Context, handles []ResourceHandle) error

	// Start launches a new agent with the given configuration
	Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error)

	// Stop terminates an agent, resolving agentID by slug (scoped to the
	// project when projectPath or projectID is given; projectID, when set,
	// is the ID entries are compared against, else the ID recorded at
	// projectPath). runID, when non-empty, names the run the stop
	// is for (ptone/scion#2550): only an entry labelled with that run (or a
	// legacy entry with no run label) is stopped, and with no such entry
	// Stop returns an error satisfying errors.Is(err, ErrStopRunNotFound)
	// without stopping anything. An empty runID keeps the legacy behaviour,
	// including the fallback that passes agentID to the runtime as-is.
	Stop(ctx context.Context, agentID, projectPath, projectID, runID string) error

	// StopTarget stops an agent the caller has already resolved to a
	// specific runtime entry (ref.ID; ref.RunID is that entry's run ID). It
	// never re-resolves by slug. It mirrors DeleteTarget.
	StopTarget(ctx context.Context, ref runtime.RunRef) error

	// Delete terminates and removes an agent, resolving agentID by slug
	// (scoped to the project as for Stop). It fails closed when the slug is
	// ambiguous.
	Delete(ctx context.Context, agentID string, deleteFiles bool, projectPath, projectID string, removeBranch bool) (bool, error)

	// DeleteTarget terminates and removes an agent the caller has already
	// resolved to a specific runtime entry (ref.ID, may be empty for a
	// file-only agent; ref.RunID is that entry's run ID) and project path.
	// It never re-resolves by slug. sharerKey is the key the agent is
	// registered under in a worktree-per-agent shared base (its hub agent
	// ID on a Runtime Broker); "" means agentName. File deletion goes
	// through DeleteHubAgentFiles, with the Hub project ID from ctx
	// (api.HubProjectIDFromContext).
	DeleteTarget(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, deleteFiles bool, projectPath string, removeBranch bool) (bool, error)

	// List returns active agents
	List(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error)

	// Message sends a message to an agent's harness via tmux.
	// projectID scopes delivery to a specific project, preventing cross-project
	// collision when agents share the same slug.
	Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error

	// Interrupt sends the agent harness's configured interrupt key or sequence
	// without pasting text or sending submit keys. When cancelStatusRelay is
	// true, sciontool also cancels any pending debounced statusrelay active-work
	// update inside the container.
	Interrupt(ctx context.Context, agentID, projectID string, cancelStatusRelay bool) error

	// SendKeys sends the exact byte-for-byte keys string to an agent's tmux
	// session via one generated "send-keys ... -- <keys>" command, delivered
	// on stdin to "tmux source-file -" (requires tmux ≥ 3.1) — the frozen
	// primitive for the dedicated broker /keys route
	// (.design/agent-keys-contract.md §4.3, §2.3). It binds to the
	// resolved container's "agent_id" label: it resolves the
	// target by (projectID, agentSlug), verifies the resolved container's
	// "agent_id" label equals expectedAgentID, and executes on that same
	// resolved container, all within this one call — see
	// AgentManager.SendKeys's doc comment for why that atomicity matters.
	//
	// Return classes (see §4.3's return/mapping table and
	// AgentManager.SendKeys's doc comment for why each one exists):
	// agentkeys.ErrTargetNotFound, ErrAgentNotRunning or ErrTerminalNotReady
	// when it can prove the corresponding condition; a
	// *agentkeys.ValidationError for a malformed/oversized/empty keys value,
	// checked before anything else; the package-local ErrKeysUnsupported
	// when the backend does not support keys delivery (including a tmux
	// below the version floor); an error wrapping the package-local
	// ErrKeysNotStarted for a failure proven to occur before delivery began;
	// or, for any other failure (including one that itself wraps a context
	// error), a plain error that must never be mistaken for one of the
	// above.
	SendKeys(ctx context.Context, projectID, agentSlug, expectedAgentID, keys string) error

	// SendKeysLocal is SendKeys's additive local-scope sibling for a project
	// never linked to a Hub project ID (ptone/scion#2198/#2468 finding 3):
	// same delivery core, scoped by the resolved local project-config
	// directory path instead. See AgentManager.SendKeysLocal's doc comment.
	SendKeysLocal(ctx context.Context, projectPath, agentSlug, expectedAgentID, keys string) error

	// Watch returns a channel of status updates for an agent
	Watch(ctx context.Context, agentID string) (<-chan api.StatusEvent, error)

	// Close flushes any pending message buffers. Must be called before
	// the process exits to ensure buffered messages are delivered.
	Close()
}

type AgentManager struct {
	Runtime   runtime.Runtime
	msgBuffer *MessageBuffer

	// injectionLocks holds one *injectionMutex per resolved container ID,
	// lazily created by injectionLock. It serializes tmux injection
	// (message paste/interrupt and SendKeys) for the same
	// target so their byte sequences cannot interleave — see
	// injectionLock's doc comment. Entries are never removed: each one is a
	// small, fixed-size mutex, not a store of message content, so retaining
	// one per container ID ever seen for the process's lifetime is an
	// acceptable trade against the complexity of reference-counted eviction.
	injectionLocks sync.Map

	// tmuxVersionOK caches, per tmuxVersionCacheKey, that
	// checkTmuxVersionSupported has already determined that container's tmux
	// meets SendKeys's minimum version — see that method's doc comment for
	// why only a positive, successfully-parsed result is ever cached, and
	// tmuxVersionCacheKey's doc comment for why the key is not ContainerID
	// alone.
	tmuxVersionOK sync.Map

	// owner, when set, restricts the manager to one flat Runtime Broker
	// instance's objects (SetOwner, owner.go).
	owner *OwnerScope

	// readyTimings overrides the harness-readiness wait timings; the zero
	// value uses the defaults. Tests set it. See waitHarnessReady.
	readyTimings harnessReadyTimings

	// readyMemos remembers harness-readiness outcomes per init-run nonce.
	// See readyMemoStore.
	readyMemos readyMemoStore

	// deliverCaps caches per-container `sciontool deliver --capabilities`
	// probe results.
	deliverCaps deliverCapsStore

	// newHarness constructs the harness deliverImmediate uses for its
	// interrupt and delivery keys; nil uses harness.New. Tests set it.
	newHarness func(name string) api.Harness

	// conduit, when set, delivers messages over the agent's conduit session
	// for agents that support it (SetConduitDeliverer, conduit_deliver.go).
	conduitMu       sync.Mutex
	conduit         ConduitDeliverer
	conduitRuntimes map[string]bool
}

// defaultBufferDelay is the debounce window for message delivery.
// Messages arriving within this window are coalesced into a single delivery.
const defaultBufferDelay = 2 * time.Second

// msgBufferPrefix is the base name for the named tmux buffer used to load
// message text via stdin before pasting it into an agent's session. Using a
// named buffer (rather than the default buffer) avoids clobbering unrelated
// tmux buffer usage and lets paste-buffer delete it immediately after use
// (-d). Each delivery appends a unique suffix (see nextMsgBufferName) so that
// two deliveries to the same agent overlapping in time — an interrupt racing
// a buffered flush, or two retries — never share a buffer: with a single
// fixed name, one delivery's paste can consume the buffer loaded for the
// other, silently swapping which message reaches the terminal and which
// delivery is reported as failed (ptone/scion#2265).
const msgBufferPrefix = "scion-msg"

// msgBufferSeq generates the per-delivery suffix for msgBufferPrefix. A
// counter alone is only unique within the process that owns it: every
// AgentManager in one broker process shares this package-level counter, so
// it tells their deliveries apart, but a short-lived CLI invocation (scion
// message) starts a fresh process whose counter restarts at
// 1, so two such processes — two concurrent CLI calls, or a CLI call racing
// the broker, against the same agent — would otherwise both name their first
// delivery "scion-msg-1". msgBufferNonce below supplies the part that tells
// processes apart; the counter only needs to tell apart deliveries within
// one process.
var msgBufferSeq atomic.Uint64

// msgBufferNonce is a random value generated once per process (not once per
// call) so that every buffer name that process produces carries it. It is
// what makes nextMsgBufferName unique across processes: two processes each
// generate their own nonce independently, so their names never collide even
// though each process's msgBufferSeq counter restarts at 1. A PID is not
// enough for this, since containerized brokers can share PID 1.
var msgBufferNonce = sync.OnceValue(func() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is effectively unrecoverable on any supported
		// platform; fail loudly rather than silently falling back to a
		// predictable, collision-prone name.
		panic(fmt.Sprintf("agent: reading random buffer-name nonce: %v", err))
	}
	return hex.EncodeToString(b[:])
})

// nextMsgBufferName returns a short, unique tmux buffer name for a single
// deliverImmediate call. It must be computed once per call and reused for
// every step of that call (load-buffer, paste-buffer, and any cleanup),
// never regenerated mid-delivery.
func nextMsgBufferName() string {
	return fmt.Sprintf("%s-%s-%d", msgBufferPrefix, msgBufferNonce(), msgBufferSeq.Add(1))
}

func NewManager(rt runtime.Runtime) Manager {
	mgr := &AgentManager{
		Runtime: rt,
	}
	// Initialize the message buffer with a debounce delay. The buffer's
	// delivery function calls back into deliverImmediate to perform the
	// actual tmux send-keys when the debounce window expires.
	mgr.msgBuffer = NewMessageBuffer(defaultBufferDelay, func(agentID, projectID string, message string, interrupt bool) error {
		return mgr.deliverImmediate(context.Background(), agentID, projectID, message, interrupt)
	})
	mgr.msgBuffer.deliverFlush = func(f bufferedFlush) error {
		return mgr.deliver(context.Background(), deliveryRequest{
			agentID: f.agentID, projectID: f.projectID, message: f.text,
			messageIDs: f.messageIDs, partialIDs: f.partialIDs, readyWanted: f.readyWanted,
			hasAttachments: f.hasAttachments, parts: f.parts, onSuccess: f.onSuccess, onOutcome: f.onOutcome,
		})
	}
	mgr.msgBuffer.waitReady = mgr.waitHarnessReady
	mgr.msgBuffer.preDeliver = mgr.runPreDelivery
	return mgr
}

func (m *AgentManager) Close() {
	m.msgBuffer.Close()
	m.readyMemos.clear()
}

// projectScope returns the project name and project ID that scope a slug
// lookup: the name of projectPath's project, and projectID when known, else
// the ID recorded at projectPath (scopeProjectID). Both are "" when neither
// is given.
func projectScope(projectPath, projectID string) (name, id string) {
	return resolveProjectName(projectPath), scopeProjectID(projectID, projectPath)
}

// resolveProjectName maps a project path to the project name used to scope a
// slug lookup. It returns "" when no path is given or it cannot be resolved.
func resolveProjectName(projectPath string) string {
	if projectPath == "" {
		return ""
	}
	if resolvedDir, err := config.GetResolvedProjectDir(projectPath); err == nil {
		return config.GetProjectName(resolvedDir)
	}
	return ""
}

// selectAgentTarget picks the single runtime entry that agentID refers to.
//
// A request scoped to a project (projectName or projectID set) accepts
// only entries of projectID (matchAgentProject): entries positively
// identified as belonging to it win, and an entry with no project identity
// (no project ID label or field; a project name label alone is not an
// identity) is accepted only when no identified entry matches, and only if
// it is a container whose recorded path identifies as projectID
// (LegacyEntryInProject), the rule every project-scoped operation applies.
// A scoped request without a projectID accepts nothing.
//
// It fails closed with an error when more than one distinct entry remains,
// instead of silently acting on whichever one the runtime listed first
// (ptone/scion#1819). found is false when nothing matches.
func selectAgentTarget(agents []api.AgentInfo, agentID, projectName, projectID string) (target api.AgentInfo, found bool, err error) {
	var scoped, unlabeled []api.AgentInfo
	for _, a := range agents {
		if !agentMatchesName(a, agentID) {
			continue
		}
		switch {
		case !matchAgentProject(a, projectName, projectID):
		case projectName == "" && projectID == "", InProjectStrict(a, projectID):
			scoped = append(scoped, a)
		default:
			unlabeled = append(unlabeled, a)
		}
	}
	candidates := scoped
	if len(candidates) == 0 {
		candidates = unlabeled
	}
	candidates = DedupeByContainerID(candidates)
	switch len(candidates) {
	case 0:
		return api.AgentInfo{}, false, nil
	case 1:
		return candidates[0], true, nil
	default:
		return api.AgentInfo{}, false, fmt.Errorf("agent '%s' is ambiguous: %d containers match; specify the project", agentID, len(candidates))
	}
}

// agentMatchesName reports whether a runtime entry refers to agentID by name
// (case-insensitively) or container ID.
func agentMatchesName(a api.AgentInfo, agentID string) bool {
	return a.Name == agentID || a.ContainerID == agentID ||
		strings.TrimPrefix(a.Name, "/") == agentID ||
		strings.EqualFold(a.Name, agentID)
}

// DedupeByContainerID collapses duplicate listings of the same container
// (some runtime backends can report an entry more than once for a single
// container) down to one entry per container identity, keyed by
// ContainerID when present, falling back to a composite of name/project
// fields for an entry with no container (e.g. a "created" but not yet
// started agent). A Kubernetes entry's key is its operation ID
// (runtime.AgentOperationID, namespace/pod), so same-named pods in two
// namespaces are two containers, not one; for other runtimes that is the
// container ID. Exported so callers outside this package (e.g. CLI
// target-resolution code) that need the exact same de-duplication rule
// selectAgentTarget and resolveKeysTarget already apply internally do not
// need to keep a second copy of it.
func DedupeByContainerID(agents []api.AgentInfo) []api.AgentInfo {
	if len(agents) < 2 {
		return agents
	}
	seen := make(map[string]bool, len(agents))
	out := make([]api.AgentInfo, 0, len(agents))
	for _, a := range agents {
		key := runtime.AgentOperationID(a)
		if key == "" {
			key = "name:" + a.Name + "|" + a.ProjectID + "|" + a.Project
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}

// ErrStopRunNotFound is returned by Stop when it names a run and no entry
// of that run holds the agent's name: the run is already gone, and the
// entry that does hold the name (if any) belongs to another run, so nothing
// is stopped (ptone/scion#2550).
var ErrStopRunNotFound = errors.New("agent not found for the requested run")

// ErrStopTargetNotFound is returned by Stop when it is scoped to a project
// (a non-empty projectPath or projectID) and no entry of that project holds the agent's
// name. Nothing is stopped.
var ErrStopTargetNotFound = errors.New("agent not found in the requested project")

func (m *AgentManager) Stop(ctx context.Context, agentID, projectPath, projectID, runID string) error {
	// Resolve the agent name to a container ID so that runtimes which do
	// not support lookup-by-name (e.g. Apple's `container` CLI) receive
	// the actual container ID.  This mirrors the resolution logic in Delete().
	slug := api.Slugify(agentID)
	agents, err := m.listRuntime(ctx, map[string]string{"scion.name": slug})
	if runID != "" {
		// A run-scoped stop never falls back to the bare name: the name may
		// now belong to an agent recreated under a different run.
		if err != nil {
			return fmt.Errorf("failed to list agents for stop of %q: %w", agentID, err)
		}
		name, id := projectScope(projectPath, projectID)
		target, found, selErr := selectAgentTarget(filterAgentsByRun(agents, runID), agentID, name, id)
		if selErr != nil {
			return selErr
		}
		if !found {
			return fmt.Errorf("agent '%s' (run %s): %w", agentID, runID, ErrStopRunNotFound)
		}
		// A legacy entry with no run label (admitted by filterAgentsByRun)
		// carries the requested run, as the broker's run-scoped stop and
		// delete do, so a run-checking runtime still refuses a pod another
		// run recreated rather than stopping it by name.
		ref := runtime.RunRef{ID: runtime.AgentOperationID(target), RunID: target.RunID}
		if ref.RunID == "" {
			ref.RunID = runID
		}
		return m.Runtime.Stop(ctx, ref)
	}
	if err == nil {
		name, id := projectScope(projectPath, projectID)
		target, found, selErr := selectAgentTarget(agents, agentID, name, id)
		if selErr != nil {
			return selErr
		}
		if found {
			return m.Runtime.Stop(ctx, runtime.RunRef{ID: runtime.AgentOperationID(target), RunID: target.RunID})
		}
	}
	// A project-scoped stop that found no entry of its project never passes
	// the bare name on: a runtime stops by name (a container or pod name
	// that need not carry the project), so the name could stand for an
	// entry the scoping above did not accept.
	if projectPath != "" || projectID != "" {
		if err != nil {
			return fmt.Errorf("failed to list agents for stop of %q: %w", agentID, err)
		}
		return fmt.Errorf("agent '%s': %w", agentID, ErrStopTargetNotFound)
	}
	// Fallback: agentID may already be a container ID, or the list
	// failed — pass it through directly. An owned manager never passes an
	// unresolved name or ID to the runtime.
	if m.owner != nil {
		if err != nil {
			return fmt.Errorf("failed to list agents for stop of %q: %w", agentID, err)
		}
		return fmt.Errorf("stop %q: %w", agentID, ErrNotOwned)
	}
	return m.Runtime.Stop(ctx, runtime.RunRef{ID: agentID})
}

// filterAgentsByRun keeps the entries a stop naming run runID may target,
// with the same rule the broker applies to a run-scoped delete: entries
// labelled runID win; without one, a legacy entry carrying no run label
// (started before run IDs existed) still matches by name; an entry labelled
// with a different run never does.
func filterAgentsByRun(agents []api.AgentInfo, runID string) []api.AgentInfo {
	var exact, legacy []api.AgentInfo
	for _, a := range agents {
		switch a.RunID {
		case runID:
			exact = append(exact, a)
		case "":
			legacy = append(legacy, a)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return legacy
}

// filterAgentsByExactRun keeps only the entries labelled with run runID.
// Unlike filterAgentsByRun it never admits an unlabelled legacy entry: a
// caller that deletes by run (a restarted broker removing what a dead launch
// created) must not touch an entry it cannot prove belongs to that run.
func filterAgentsByExactRun(agents []api.AgentInfo, runID string) []api.AgentInfo {
	if runID == "" {
		return nil
	}
	var exact []api.AgentInfo
	for _, a := range agents {
		if a.RunID == runID {
			exact = append(exact, a)
		}
	}
	return exact
}

// SelectExactRunTarget picks the single runtime entry for agentName that is
// labelled with run runID exactly, scoped to the project (ptone/scion#4668):
// projectID, the ID the run was dispatched with, else the ID recorded at
// projectPath (scopeProjectID), as Start scopes its pre-clean. The
// dispatched ID comes first because the recorded path need not hold it (an
// external project config dir records none; a checkout linked to an
// existing hub project keeps its own local ID). Entries with no run label
// or another run's label are never selected. found is false when none
// matches; an ambiguous match is an error.
func SelectExactRunTarget(agents []api.AgentInfo, agentName, projectPath, projectID, runID string) (target api.AgentInfo, found bool, err error) {
	name, id := projectScope(projectPath, projectID)
	return selectAgentTarget(filterAgentsByExactRun(agents, runID), agentName, name, id)
}

// StopTarget stops the runtime entry ref, which the caller has already
// resolved; unlike Stop it performs no slug re-resolution.
func (m *AgentManager) StopTarget(ctx context.Context, ref runtime.RunRef) error {
	return m.Runtime.Stop(ctx, ref)
}

func (m *AgentManager) Delete(ctx context.Context, agentID string, deleteFiles bool, projectPath, projectID string, removeBranch bool) (bool, error) {
	// 1. Check if container exists
	// We use name filter if possible, but runtime.List might take map[string]string
	util.Debugf("delete: listing containers in mgr.Delete for %s", agentID)
	listStart := time.Now()
	slug := api.Slugify(agentID)
	agents, err := m.listRuntime(ctx, map[string]string{"scion.name": slug})
	util.Debugf("delete: mgr.Delete container list completed in %v", time.Since(listStart))
	var target runtime.RunRef
	var runtimeImage string
	if err == nil {
		// Resolve project name from projectPath (if provided) to scope the
		// container lookup; refuse ambiguous matches rather than picking one.
		name, id := projectScope(projectPath, projectID)
		entry, found, selErr := selectAgentTarget(agents, agentID, name, id)
		if selErr != nil {
			return false, selErr
		}
		if found {
			target = runtime.RunRef{ID: runtime.AgentOperationID(entry), RunID: entry.RunID}
			runtimeImage = entry.Image
		}
	}
	return m.deleteResolved(ctx, agentID, "", target, runtimeImage, deleteFiles, projectPath, removeBranch)
}

// ErrAgentFilesDelete wraps a failure of the agent's file cleanup in a
// delete (deleteResolved). It is returned only after the runtime entry, if
// there was one, has been deleted, so a caller can tell that the container
// is gone even though the delete failed.
var ErrAgentFilesDelete = errors.New("failed to delete agent files")

// DeleteTarget deletes an agent that the caller has already resolved to a
// specific runtime entry. Unlike Delete it performs no slug re-resolution, so
// it cannot drift to a same-slug agent in another project. ref.ID may be
// empty for an agent that has files but no backing container; ref.RunID is
// the resolved entry's run ID and is passed through to Runtime.Delete.
// projectPath is used verbatim for file deletion. sharerKey ("" means
// agentName) and the Hub project ID from ctx (api.HubProjectIDFromContext)
// are passed to DeleteHubAgentFiles. The image of the resolved entry, when
// the caller attached it (api.ContextWithDeleteRuntimeImage), is offered to a
// delete-time agent home ownership repair; DeleteTarget never lists the
// runtime to find it.
func (m *AgentManager) DeleteTarget(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, deleteFiles bool, projectPath string, removeBranch bool) (bool, error) {
	var runtimeImage string
	if ref.ID != "" {
		runtimeImage = api.DeleteRuntimeImageFromContext(ctx)
	}
	return m.deleteResolved(ctx, agentName, sharerKey, ref, runtimeImage, deleteFiles, projectPath, removeBranch)
}

// deletePreStopTimeout bounds the graceful stop delete runs before it
// force-removes a container. It is the engines' own default, shorter than
// the runtime's default stop window for a plain stop, and it must stay below
// the hub's deferred-delete wait (dispatchDeleteTimeout, 15s, in pkg/hub).
const deletePreStopTimeout = 10 * time.Second

// deleteResolved deletes the runtime entry ref and, with deleteFiles, the
// agent's files. runtimeImage is the image of the entry the caller resolved
// ("" when there is none): an agent started through the Hub records no image
// in scion-agent.json, so after the entry is removed it is the only local
// record of an image the ownership repair helper can run on.
func (m *AgentManager) deleteResolved(ctx context.Context, agentName, sharerKey string, ref runtime.RunRef, runtimeImage string, deleteFiles bool, projectPath string, removeBranch bool) (bool, error) {
	if targetID := ref.ID; targetID != "" {
		// Stop the container gracefully before force-removing it. This ensures
		// bind mounts (e.g. shared-dir volumes) are properly released before
		// filesystem cleanup. Without this, docker rm -f / container kill sends
		// SIGKILL which can leave mounts in a state that causes permission
		// errors when DeleteAgentFiles tries to remove the agent directory.
		// The stop is bounded by deletePreStopTimeout rather than the
		// runtime's default stop window: the agent is being removed, so
		// there is no point waiting out its full shutdown and final Hub
		// report, and the Hub bounds a deferred delete by a short wait.
		util.Debugf("delete: stopping container %s before removal", targetID)
		stopRef := ref
		stopRef.StopTimeout = deletePreStopTimeout
		if err := m.Runtime.Stop(ctx, stopRef); err != nil {
			// Log but don't fail — the container may already be stopped,
			// and Delete (force-remove) will handle it either way.
			util.Debugf("delete: stop returned error (continuing): %v", err)
		}

		util.Debugf("delete: starting runtime delete for container %s (run_id=%q)", targetID, ref.RunID)
		if err := m.Runtime.Delete(ctx, ref); err != nil {
			return false, fmt.Errorf("failed to delete container: %w", err)
		}
		util.Debugf("delete: runtime delete completed for container %s", targetID)
	}

	if deleteFiles {
		util.Debugf("delete: starting filesystem cleanup for agent %s", agentName)
		// The Hub project ID in ctx, when the caller set one, is the one
		// the agent was started with; delete resolves the agent's state
		// directory with it, as lookup does.
		hubProjectID := api.HubProjectIDFromContext(ctx)
		deleteHubFiles := DeleteHubAgentFiles
		if api.IsForceDeleteFromContext(ctx) {
			deleteHubFiles = DeleteHubAgentFilesForced
		}
		preDeleteImage := capturePreDeleteAgentImage(ctx, agentName, sharerKey, projectPath, hubProjectID)
		branchDeleted, err := deleteHubFiles(agentName, sharerKey, projectPath, hubProjectID, removeBranch)
		if err != nil && !errors.Is(err, ErrAgentProjectUnresolved) && !errors.Is(err, ErrAgentFilesDeleteRefused) && isDeleteRepairableErr(err) {
			if m.repairAgentHomesForDelete(ctx, agentName, sharerKey, projectPath, hubProjectID, preDeleteImage, runtimeImage) {
				retryBranchDeleted, retryErr := deleteHubFiles(agentName, sharerKey, projectPath, hubProjectID, removeBranch)
				branchDeleted = branchDeleted || retryBranchDeleted
				err = retryErr
			}
		}
		util.Debugf("delete: filesystem cleanup completed for agent %s", agentName)
		if errors.Is(err, ErrAgentProjectUnresolved) {
			// No project directory: none of the agent's files remain
			// there, so the delete has nothing more to do.
			util.Debugf("delete: no project directory for agent %s; no files to remove", agentName)
			return false, nil
		}
		if err != nil {
			return branchDeleted, fmt.Errorf("%w: %w", ErrAgentFilesDelete, err)
		}
		return branchDeleted, nil
	}
	return false, nil
}

// CleanupAgentResources removes runtime objects that an agent's start
// created beside its container (for example Kubernetes Secrets) when the
// container itself is already gone, so deleteResolved never reaches
// Runtime.Delete. It is a no-op for a runtime that does not implement
// runtime.AgentResourceCleaner. See that interface for the scoping rules,
// including runID's.
//
// An owned (flat instance) manager removes only objects carrying its
// instance's owner label (runtime.OwnedAgentResourceCleaner), with the same
// runID scoping; on a runtime without that variant it removes nothing (never
// the unscoped cleanup) and logs a warning.
func (m *AgentManager) CleanupAgentResources(ctx context.Context, agentName, projectID, runID string) error {
	if m.owner != nil {
		if c, ok := m.Runtime.(runtime.OwnedAgentResourceCleaner); ok {
			return c.CleanupOwnedAgentResources(ctx, agentName, projectID, m.owner.RuntimeBrokerID, runID)
		}
		if _, ok := m.Runtime.(runtime.AgentResourceCleaner); ok {
			slog.Warn("Leftover agent objects not removed: the runtime cannot limit the cleanup to this Runtime Broker instance's objects",
				"agent", agentName, "project_id", projectID, "run_id", runID, "runtime_broker_id", m.owner.RuntimeBrokerID, "runtime", m.Runtime.Name())
		}
		return nil
	}
	if c, ok := m.Runtime.(runtime.AgentResourceCleaner); ok {
		return c.CleanupAgentResources(ctx, agentName, projectID, runID)
	}
	return nil
}

func (m *AgentManager) Watch(ctx context.Context, agentID string) (<-chan api.StatusEvent, error) {
	return nil, fmt.Errorf("Watch not implemented")
}

// ErrInterruptUnsupported reports that the target agent's harness does not
// support interrupt delivery (e.g. DeliverySpec.Disabled or no interrupt keys).
var ErrInterruptUnsupported = errors.New("agent harness does not support interrupt")

func (m *AgentManager) Interrupt(ctx context.Context, agentID, projectID string, cancelStatusRelay bool) error {
	return m.deliver(ctx, deliveryRequest{
		agentID:           agentID,
		projectID:         projectID,
		interrupt:         true,
		interruptOnly:     true,
		cancelStatusRelay: cancelStatusRelay,
	})
}

func (m *AgentManager) Message(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	// Interrupt messages bypass the buffer entirely — they need to send
	// Ctrl+C immediately to get the agent's attention, and the accompanying
	// message (if any) should follow without delay.
	if interrupt {
		// Work the message needs in the container (its attachments) runs
		// right before the text, on this immediate path too.
		message += m.runPreDelivery(ctx, agentID, projectID, PreDeliveryFromContext(ctx))
		var deferredSuffix string
		if s := ResumeSuffixFromContext(ctx); s != "" {
			if message != "" {
				message += "\n\n" + s
			} else {
				// Empty interrupt (OpInterruptSubmit): deliver the interrupt as
				// today and re-buffer the suffix so it is not lost.
				deferredSuffix = s
			}
		}
		req := deliveryRequest{agentID: agentID, projectID: projectID, message: message, interrupt: true,
			hasAttachments: PreDeliveryFromContext(ctx) != nil}
		if id := deliveryMessageIDFromContext(ctx); id != "" {
			req.messageIDs = []string{id}
		}
		if onSuccess := DeliverySuccessHandlerFromContext(ctx); onSuccess != nil {
			req.onSuccess = []DeliverySuccessHandler{onSuccess}
		}
		if onOutcome := DeliveryOutcomeHandlerFromContext(ctx); onOutcome != nil {
			req.onOutcome = []DeliveryOutcomeHandler{onOutcome}
		}
		err := m.deliver(ctx, req)
		if err == nil && deferredSuffix != "" {
			m.msgBuffer.Send(agentID, projectID, deferredSuffix)
		}
		return err
	}

	// Before buffering, make sure the target has a running container. A
	// buffered message is reported as accepted at once and only fails later,
	// asynchronously, so without this check a message to an agent whose
	// container is gone (for example a Kubernetes pod removed by a node
	// drain) would look delivered to the sender. Only a definite answer from
	// the runtime fails the send; a lookup error falls back to the buffered
	// path so a transient runtime or API error never blocks delivery.
	if err := m.checkDeliveryTarget(ctx, agentID, projectID); err != nil {
		return err
	}

	// Non-interrupt messages go through the debounce buffer. This ensures
	// that a rapid burst of messages (e.g. from multiple senders or broadcast
	// fan-out) is coalesced into a single delivery, avoiding contention on
	// the agent's tmux input.
	// A failure handler on ctx (set by the runtime broker) is invoked if the
	// buffered delivery later fails, so the hub can mark the message failed
	// rather than leave it "dispatched" (#1820).
	m.msgBuffer.sendWithOutcome(agentID, projectID, message, deliveryMessageIDFromContext(ctx), ResumeSuffixFromContext(ctx), DeliveryFailureHandlerFromContext(ctx), DeliverySuccessHandlerFromContext(ctx), DeliveryOutcomeHandlerFromContext(ctx), PreDeliveryFromContext(ctx))
	return nil
}

// ErrAgentNotFound is returned when a message target cannot be found or has no
// running container.
var ErrAgentNotFound = errors.New("agent not found")

// agentNotFoundError preserves the "agent '<id>' not found or not running"
// message while allowing errors.Is(err, ErrAgentNotFound) to match it.
type agentNotFoundError struct {
	agentID string
}

func (e *agentNotFoundError) Error() string {
	return fmt.Sprintf("agent '%s' not found or not running", e.agentID)
}

func (e *agentNotFoundError) Is(target error) bool {
	return target == ErrAgentNotFound || target == ErrContainerNotRunning
}

// errNoRunningContainer formats the error returned when a message target
// has no running container. It matches ErrAgentNotFound via errors.Is so the
// runtime broker maps it to 404 without substring matching.
func errNoRunningContainer(agentID string) error {
	return &agentNotFoundError{agentID: agentID}
}

// checkDeliveryTarget performs one scoped runtime lookup (the same name and
// project label filter deliverImmediate uses, so on Kubernetes a single
// label-selected pod list, on Docker a single filtered container list) and
// returns errNoRunningContainer only when the runtime answers definitively
// that the agent has no container, or that its container is stopped or
// errored. A lookup error, or a container whose state the runtime does not
// report, returns nil so the caller keeps the normal buffered path.
//
// It queries the runtime directly rather than m.List: the runtime's Phase is
// derived from the container state, while m.List merges the agent's
// self-reported agent-info.json phase on top of it.
func (m *AgentManager) checkDeliveryTarget(ctx context.Context, agentID, projectID string) error {
	if m.Runtime == nil {
		return nil
	}
	filter := map[string]string{"scion.name": strings.ToLower(agentID)}
	if projectID != "" {
		filter["scion.project_id"] = projectID
	}
	agents, err := m.listRuntime(ctx, filter)
	if err != nil {
		slog.Warn("message target lookup failed; using buffered delivery",
			"agent", agentID, "project_id", projectID, "error", err)
		return nil
	}
	for _, a := range agents {
		if !matchesAgentID(a, agentID) || (projectID != "" && !EntryInProject(a, projectID)) {
			continue
		}
		switch state.Phase(a.Phase) {
		case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
			// Keep looking: another matching container may be running.
		default:
			return nil
		}
	}
	// No matching container, or every matching container is stopped/errored.
	return errNoRunningContainer(agentID)
}

// RuntimeName returns the name of the runtime this manager lists, or "" when
// it has none. The broker heartbeat uses it to report which runtimes its
// agent inventory covers.
func (m *AgentManager) RuntimeName() string {
	if m.Runtime == nil {
		return ""
	}
	return m.Runtime.Name()
}

// injectionMutex is a per-target mutex whose Lock respects a context's
// deadline/cancellation, so a caller waiting for a target whose injection
// critical section is already held (a concurrent SendKeys, interrupt, or
// buffered flush for the same agent) does not block past its own admission
// deadline. Acquired via AgentManager.injectionLock; see that method's doc
// comment for what it serializes and why.
//
// Implemented as a 1-buffered channel holding a single token: Lock takes the
// token (or gives up when ctx is done first) and Unlock returns it. This
// avoids the need for a separate "acquired" flag or a busy-poll loop around
// sync.Mutex.TryLock, neither of which composes as directly with select on
// ctx.Done().
type injectionMutex struct {
	ch chan struct{}
}

func newInjectionMutex() *injectionMutex {
	im := &injectionMutex{ch: make(chan struct{}, 1)}
	im.ch <- struct{}{}
	return im
}

// Lock blocks until the mutex is free or ctx is done, whichever comes
// first. On the ctx-done path it returns ctx.Err() and acquires nothing —
// callers must not call Unlock in that case.
//
// An uncontended lock is always acquired immediately, even if ctx is
// already done: the non-blocking check below runs first, so this never
// depends on Go's random tie-break between two simultaneously ready select
// cases. Without it, a caller whose ctx happens to already be cancelled at
// the moment it calls Lock — e.g. an interrupt delivery racing the HTTP
// request that triggered it — could nondeterministically fail to acquire an
// otherwise free lock purely because select happened to pick the ctx.Done()
// case, even though nothing was actually contending for it (see
// TestDeliverImmediate_PasteFailureDeletesBuffer's already-cancelled
// callerCtx, which models exactly this and must still attempt delivery).
// Only a genuinely contended lock lets ctx cancellation preempt the wait.
func (im *injectionMutex) Lock(ctx context.Context) error {
	select {
	case <-im.ch:
		return nil
	default:
	}
	select {
	case <-im.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Unlock releases the mutex. Must only be called after a successful Lock.
func (im *injectionMutex) Unlock() {
	im.ch <- struct{}{}
}

// injectionLock returns the per-target injectionMutex for containerID,
// creating it on first use. It never removes an entry: see
// AgentManager.injectionLocks's doc comment for why that is an acceptable
// trade for this type.
//
// Keyed by the resolved container ID rather than a caller-supplied
// agentID/slug string: both SendKeys and deliverImmediate already resolve
// exactly one container before injecting into it, so locking on that
// resolved identity makes the serialization guarantee independent of which
// spelling a caller used to name the target — a bare slug, a container ID,
// or a "/"-prefixed name all resolve to the same container and therefore
// the same lock, where two different string spellings previously could have
// raced with each other by accident. This ID is stable for a given running
// container, but on at least one backend it is a reusable name rather than
// a fresh identifier per instance (a Kubernetes pod name,
// pkg/runtime/k8s_runtime.go's AgentInfo.ContainerID assignment) — a later,
// different container recreated under that same name shares this lock with
// the one before it. That is harmless here (a mutex has no notion of which
// container it belongs to, only whether it is held), unlike
// checkTmuxVersionSupported's cache, which cannot use ContainerID alone for
// exactly this reason — see tmuxVersionCacheKey's doc comment.
//
// Serialization guarantee, stated precisely because it is easy to overstate:
// this lock only orders concurrent calls into this one AgentManager's
// deliverImmediate/SendKeys for the same resolved container. It
// says nothing about, and must not be relied on to order, interactive PTY
// input (a separate code path entirely, pkg/runtimebroker/pty_handlers.go)
// or a separate local CLI process's own manager instance (which has its own,
// independent injectionLocks map) — see
// .design/agent-keys-contract.md's "Execution and transport" section
// ("Interactive PTY input and separate local CLI processes/managers are not
// covered by this lock").
//
// A buffered message flush (MessageBuffer's deliverFunc) calls
// deliverImmediate with context.Background(), so a hung tmux call inside a
// flush can hold a target's lock indefinitely. This is fail-closed, not a
// deadlock: no other lock is held while a caller waits here, and
// MessageBuffer releases its own internal mutex before invoking deliverFunc
// (msgbuffer.go's flush) — but that retry loop runs only after deliverFunc
// itself returns, so it does nothing to bound this wait; a keys call
// contending for the same target is what stays bounded, failing closed with
// an ErrKeysNotStarted-wrapped error (translated by the runtimebroker
// handler to keys_unavailable) at its own (≤30s) deadline rather than
// blocking forever.
func (m *AgentManager) injectionLock(containerID string) *injectionMutex {
	if v, ok := m.injectionLocks.Load(containerID); ok {
		return v.(*injectionMutex)
	}
	actual, _ := m.injectionLocks.LoadOrStore(containerID, newInjectionMutex())
	return actual.(*injectionMutex)
}

// runtimeNamesWithoutKeysSupport lists Runtime.Name() values of backends
// that do not support keys delivery. Checked in SendKeys before any
// resolution or Exec attempt.
var runtimeNamesWithoutKeysSupport = map[string]bool{
	"cloudrun": true,
}

// ErrKeysUnsupported means the manager's underlying runtime backend does not
// support keys delivery — either because it is named in
// runtimeNamesWithoutKeysSupport (checked before any resolution or Exec
// attempt), or because the resolved target's tmux is below the version
// floor checkTmuxVersionSupported enforces (checked after resolution, the
// lock and one Exec call, but always before delivery began). The
// runtimebroker's dedicated keys handler translates this into
// OutcomeKeysUnsupported (422).
var ErrKeysUnsupported = errors.New("agent: this backend does not support keys delivery")

// ErrKeysNotStarted signals that a keys dispatch is proven to have failed
// strictly *before* delivery began: SendKeys wraps this (via %w, together
// with the ctx error that caused it) at each of its pre-delivery
// checkpoints — the lock wait, the post-lock recheck, a readiness probe
// failure that coincides with ctx expiry, a ctx expiry discovered when the
// pre-delivery target re-verification's own resolution fails, and the
// pre-send recheck — and nowhere else. "Before delivery began" is not the
// same as "before any
// Exec": the readiness probe is itself an Exec call, and a probe failure
// only produces this sentinel when it coincides with ctx expiry, never on
// its own (a genuinely unready terminal is ErrTerminalNotReady instead).
//
// This is a package-local sentinel, deliberately distinct from
// context.DeadlineExceeded/context.Canceled themselves, so that a caller
// (the runtimebroker handler) can recognize "proven not to have started" by
// identity (errors.Is(err, ErrKeysNotStarted)) without also matching a
// failure that happens to occur *after* the delivery call began and merely
// wraps a context error of its own — e.g. a backend's Exec implementation
// observing the same cancellation while genuinely running, which must
// classify as ambiguous (keys_outcome_unknown), never as "definitely did
// not start" (keys_unavailable): reporting that case as keys_unavailable
// would tell a caller it is safe to retry a dispatch that may have already
// reached the terminal, inviting a double injection. This is why the
// delivery call's error below is joined with %v, not %w: nothing that error
// wraps must ever be reachable via errors.Is from SendKeys's return value,
// regardless of what the underlying backend's error happens to wrap.
var ErrKeysNotStarted = errors.New("agent: keys dispatch did not start")

// wrapNotStarted builds the error SendKeys returns for a pre-delivery ctx
// failure: wraps ErrKeysNotStarted (so errors.Is(result, ErrKeysNotStarted)
// is true) together with ctxErr's text for diagnostics, without wrapping
// ctxErr itself (so errors.Is(result, context.DeadlineExceeded) is false —
// callers must match by ErrKeysNotStarted's identity only, never by
// inspecting the underlying context error).
func wrapNotStarted(ctxErr error) error {
	return fmt.Errorf("%w: %v", ErrKeysNotStarted, ctxErr)
}

// tmuxOctalEscape encodes every byte of s as a three-digit octal escape
// ("\ddd"), for embedding inside a double-quoted tmux command-argument
// string. tmux's own command-argument parser reverses this encoding back to
// the exact original bytes before evaluating the argument, so the encoded
// form never writes any byte of s unescaped — including bytes that would
// otherwise need individual handling (quotes, backslashes, a trailing
// separator character, control bytes).
func tmuxOctalEscape(s string) string {
	const octalDigits = "01234567"
	b := make([]byte, 0, len(s)*4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		b = append(b, '\\', octalDigits[(c>>6)&07], octalDigits[(c>>3)&07], octalDigits[c&07])
	}
	return string(b)
}

// sendKeysScript builds the single tmux command line SendKeys supplies on
// stdin to "tmux source-file -": one send-keys command addressing target,
// with keys embedded as a double-quoted, fully octal-escaped argument (see
// tmuxOctalEscape). tmux decodes the escapes back to the exact original
// bytes before send-keys applies its own named-key/literal-text
// interpretation, so the semantics — one string becomes one argument, a
// named key is recognized only on an exact whole-argument match, no
// automatic Enter — are unchanged from a direct send-keys invocation.
func sendKeysScript(target, keys string) string {
	return fmt.Sprintf("send-keys -t %s -- \"%s\"\n", target, tmuxOctalEscape(keys))
}

// minTmuxMajor/minTmuxMinor is the minimum tmux version the delivery
// mechanism requires (contract §2.3's "Transport requirements"): reading
// "source-file -" from stdin was added in tmux 3.1, one version after octal
// escapes inside a double-quoted command argument (tmuxOctalEscape's
// encoding) were added in 3.0 — so the 3.1 floor covers both.
const (
	minTmuxMajor = 3
	minTmuxMinor = 1
)

// tmuxVersionRe matches the numeric major/minor version tmux -V reports
// (e.g. "tmux 3.3a"), ignoring any trailing letter or suffix after the minor
// version.
var tmuxVersionRe = regexp.MustCompile(`^tmux (\d+)\.(\d+)`)

// parseTmuxVersion extracts the numeric major/minor version from tmux -V's
// output. It returns an error if out does not match tmux's own
// "tmux X.Y[suffix]" format.
func parseTmuxVersion(out string) (major, minor int, err error) {
	m := tmuxVersionRe.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return 0, 0, fmt.Errorf("agent: could not parse tmux version from %q", out)
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, nil
}

// tmuxVersionAtLeast reports whether major.minor meets or exceeds
// wantMajor.wantMinor.
func tmuxVersionAtLeast(major, minor, wantMajor, wantMinor int) bool {
	if major != wantMajor {
		return major > wantMajor
	}
	return minor >= wantMinor
}

// tmuxVersionCacheKey identifies one checkTmuxVersionSupported cache entry.
// Pairing ContainerID with Image and the "agent_id" label (rather than
// keying on ContainerID alone) matters because ContainerID is not always a
// fresh identifier assigned per container instance: on at least one backend
// it is a stable, reusable name (a Kubernetes pod name,
// pkg/runtime/k8s_runtime.go's AgentInfo.ContainerID assignment). Image
// covers a later container recreated under that same name with a different
// image; "agent_id" additionally covers a delete-and-recreate of an agent
// under the same slug and image (see resolveKeysTarget's identity check).
// This does not cover every case a reused ContainerID could produce — a
// same-slug, same-image, same-agent_id recreation with an unchanged (but
// now different) tmux binary is not distinguished by any of these fields —
// but that remaining case fails safe: an unrecognized too-old tmux simply
// fails at the delivery call itself, reported as an ordinary ambiguous
// error, never as a proven-before-delivery class and never replayed.
type tmuxVersionCacheKey struct {
	containerID string
	image       string
	agentID     string
}

// checkTmuxVersionSupported queries target's tmux version via "tmux -V" and
// reports whether it meets the delivery mechanism's minimum
// (minTmuxMajor/minTmuxMinor), returning ErrKeysUnsupported when it does
// not.
//
// It fails closed only on a version it can actually parse and determine to
// be below the floor. A query it cannot run, or output it cannot parse — a
// backend whose Exec cannot reach a shell that has tmux on its PATH, for
// example — is inconclusive, not proof of incompatibility, so it is treated
// as "cannot determine, do not block" rather than ErrKeysUnsupported: the
// readiness probe and the delivery call that follow remain the backstop for
// a genuinely incompatible or broken backend. A determined-supported result
// is cached by tmuxVersionCacheKey (see its doc comment for why ContainerID
// alone is not a safe key), since a given container instance's tmux binary
// does not change during its own lifetime; anything else — an inconclusive
// result, or a version proven below the floor — is never cached, so a
// transient Exec failure, or a genuinely too-old container, gets a fresh
// check on every call.
func (m *AgentManager) checkTmuxVersionSupported(ctx context.Context, target api.AgentInfo) error {
	key := tmuxVersionCacheKey{containerID: target.ContainerID, image: target.Image, agentID: target.Labels["agent_id"]}
	if v, ok := m.tmuxVersionOK.Load(key); ok && v.(bool) {
		return nil
	}
	out, err := m.Runtime.Exec(runtime.WithResolvedContainerID(runtime.WithSensitiveExec(ctx)), target.ContainerID, []string{"tmux", "-V"})
	if err != nil {
		return nil
	}
	major, minor, perr := parseTmuxVersion(out)
	if perr != nil {
		return nil
	}
	if !tmuxVersionAtLeast(major, minor, minTmuxMajor, minTmuxMinor) {
		return ErrKeysUnsupported
	}
	m.tmuxVersionOK.Store(key, true)
	return nil
}

// keysScope pins a SendKeys/SendKeysLocal call to exactly one identity
// dimension — Hub-linked project ID or local project-config directory path
// (never a project name) — matching whichever entry point built it.
// resolveKeysTarget uses whichever field is set as the List filter; see
// .design/agent-keys-contract.md §4.3 for the full invariant, including why
// the path dimension compares through projectkeys.ResolvedPathEqual.
type keysScope struct {
	projectID   string
	projectPath string
}

// filter returns the single label key/value this scope resolves containers
// by, for use as one entry in resolveKeysTarget's List filter.
func (s keysScope) filter() (key, value string) {
	if s.projectPath != "" {
		return projectkeys.LabelProjectPath, s.projectPath
	}
	return projectkeys.LabelProjectID, s.projectID
}

// empty reports whether neither identity dimension is set — the one case
// resolveKeysTarget's callers (SendKeys, SendKeysLocal) must reject before
// ever reaching List, rather than resolving against an unscoped filter.
func (s keysScope) empty() bool {
	return s.projectID == "" && s.projectPath == ""
}

// SendKeys sends the exact byte-for-byte keys string to an agent's tmux
// session, with no trailing Enter, no paste buffer and no debounce — the
// frozen primitive for the dedicated broker /keys route
// (.design/agent-keys-contract.md §4.3). Delivery is a single tmux command
// (see sendKeysScript) supplied on stdin to "tmux source-file -", rather
// than passed as a process argument. This requires tmux ≥ 3.1 (see
// minTmuxMajor/minTmuxMinor); checkTmuxVersionSupported gates delivery on
// that floor and returns ErrKeysUnsupported for a resolved container whose
// tmux is provably older.
//
// SendKeys performs the "agent_id" container-label
// identity check described in agentkeys.BrokerRequest's doc comment
// atomically with resolution: exactly one List-then-match resolves exactly
// one container (resolveKeysTarget), that container's own "agent_id" label
// is checked against expectedAgentID as part of that same resolution, and
// every subsequent step — acquiring the injection lock, the version check,
// and the readiness probe — acts on that same resolved container's ID.
// Immediately before delivery, SendKeys re-verifies target identity by
// resolving again and requiring the result still identifies the same target
// (sameTargetInstance) — a correctness hardening, not a relaxation of the
// binding above: a caller must still never check the label itself and then
// invoke a different, re-resolving primitive expecting SendKeys's own
// resolution to have been reused.
//
// projectID and expectedAgentID must both be non-empty: SendKeys fails
// closed to ErrTargetNotFound rather than falling back to an unscoped
// (project-blind) lookup, matching #2193's "reject unscoped target
// fallback" — callers (the runtimebroker handler) are expected to have
// already validated these are present, but SendKeys does not trust that and
// checks again itself.
//
// It serializes against the manager's existing message/interrupt injection
// critical section for the same resolved container (see injectionLock), so
// a keys call cannot interleave its tmux byte sequence with a concurrent
// buffered flush or interrupt delivery. Lock acquisition respects ctx's
// deadline: SendKeys returns an ErrKeysNotStarted-wrapped error (never one
// of the other sentinels below) without executing anything if ctx is done
// before the lock is acquired, and rechecks ctx again once the lock is held
// — before the version check, readiness probe and target re-verification
// run — and a second time immediately before the delivery call itself,
// after all three of those — covering a deadline that expires while waiting
// for the lock (the "control-channel semaphore/target-lock wait" the
// contract's execute-before enforcement names) — so a deadline lost during
// that wait can never still result in execution afterward. A readiness-probe
// failure that itself coincides with ctx expiry, and a ctx expiry
// discovered when the target re-verification's own resolution fails, are
// each still reported as ErrKeysNotStarted (see the probe's own comment,
// and the re-verification's), even though neither recheck above is
// directly adjacent to either of those two points.
// Callers arrange for ctx's deadline to reflect the Hub-issued
// execute-before timestamp (agentkeys.CapExecuteBefore) before calling
// SendKeys.
//
// It returns one of three agentkeys sentinels — ErrTargetNotFound,
// ErrAgentNotRunning, ErrTerminalNotReady — the package-local
// ErrKeysUnsupported (a backend that cannot deliver keys at all, or whose
// tmux is below the version floor above), or an error wrapping the
// package-local ErrKeysNotStarted (see that sentinel's doc comment for
// exactly which checks, proven to occur before delivery began, produce it),
// and only when it can prove the corresponding condition. Any other
// failure — including one where the delivery call itself may have partially
// run, and including one that happens to wrap a context error of its own —
// is a plain error that must never be mistaken for ErrKeysNotStarted;
// callers must not attempt to reclassify it as one of these sentinels by
// inspecting its wrapped errors — see ErrKeysNotStarted's doc comment,
// agentkeys.BrokerRequest's doc comment, and
// .design/agent-keys-contract.md §4.3.
//
// See SendKeysLocal for the additive local-scope sibling that shares this
// entire delivery core (sendKeysCore) under a different identity dimension.
func (m *AgentManager) SendKeys(ctx context.Context, projectID, agentSlug, expectedAgentID, keys string) error {
	// Reject malformed/oversized/empty keys before any resolution or Exec
	// attempt — contract §2.3 ("an empty string is rejected before
	// dispatch and never silently becomes Enter"). The runtimebroker
	// handler already enforces this before calling SendKeys, but SendKeys
	// does not trust that: a local-mode caller may invoke this primitive
	// directly under its own deadline, without going through that handler.
	if err := agentkeys.ValidateKeys(keys); err != nil {
		return err
	}
	if runtimeNamesWithoutKeysSupport[m.Runtime.Name()] {
		return ErrKeysUnsupported
	}
	scope := keysScope{projectID: projectID}
	if scope.empty() || expectedAgentID == "" {
		return agentkeys.ErrTargetNotFound
	}
	return m.sendKeysCore(ctx, scope, agentSlug, expectedAgentID, keys)
}

// SendKeysLocal is SendKeys's additive local-scope sibling (agent-raw design
// ruling, ptone/scion#2198/#2468 finding 3; see .design/agent-keys-contract.md
// §3/§4.3 for the full rationale and invariants): it serves a purely local
// project that was never linked to a Hub project, so its containers carry no
// "scion.project_id" label at all. It shares SendKeys's entire delivery core
// (sendKeysCore) unchanged — same atomic binding, lock, version/readiness
// checks, re-verification, deadline enforcement, no-replay, error
// classification — differing only in the scope dimension.
//
// projectPath must be the non-empty, already-resolved project-config
// directory from config.GetResolvedProjectDir (never a project name: two
// directories can share one). The caller resolves that scope and selects
// the single target agent within it before calling, exactly as for
// SendKeys; SendKeysLocal never falls back to an unlabeled or
// name-only match the way selectAgentTarget (Stop/Delete) does, and an
// empty projectPath or expectedAgentID fails closed to
// agentkeys.ErrTargetNotFound, the same as SendKeys. The two entry points'
// scopes are never mixed or retried into one another.
func (m *AgentManager) SendKeysLocal(ctx context.Context, projectPath, agentSlug, expectedAgentID, keys string) error {
	if err := agentkeys.ValidateKeys(keys); err != nil {
		return err
	}
	if runtimeNamesWithoutKeysSupport[m.Runtime.Name()] {
		return ErrKeysUnsupported
	}
	scope := keysScope{projectPath: projectPath}
	if scope.empty() || expectedAgentID == "" {
		return agentkeys.ErrTargetNotFound
	}
	return m.sendKeysCore(ctx, scope, agentSlug, expectedAgentID, keys)
}

// sendKeysCore is the shared delivery core behind both SendKeys and
// SendKeysLocal, identical in every step except which keysScope resolution
// is pinned to. See SendKeys's doc comment for the full set of guarantees
// (atomic identity binding, injection lock, version gate, readiness probe,
// pre-delivery re-verification, deadline enforcement at each checkpoint,
// sensitive-exec transport, and error classification) — all of it applies
// here unchanged, parameterized only by scope.
func (m *AgentManager) sendKeysCore(ctx context.Context, scope keysScope, agentSlug, expectedAgentID, keys string) error {
	target, err := m.resolveKeysTarget(ctx, scope, agentSlug, expectedAgentID)
	if err != nil {
		return err
	}

	lock := m.injectionLock(target.ContainerID)
	if err := lock.Lock(ctx); err != nil {
		return wrapNotStarted(err)
	}
	defer lock.Unlock()

	// The lock wait above may have consumed the entire remaining admission
	// window: recheck before doing any further work (contract §4.2,
	// "enforce expiration ... after control-channel semaphore/target-lock
	// waits").
	if err := ctx.Err(); err != nil {
		return wrapNotStarted(err)
	}

	// Version gate: a backend whose tmux predates the delivery mechanism's
	// minimum (contract §2.3's "Transport requirements") would otherwise pass
	// the readiness probe below and only fail at the delivery call itself,
	// which — being a genuine delivery attempt — cannot be reported as
	// anything but ambiguous. Checking first lets a provably-too-old tmux
	// fail closed as ErrKeysUnsupported instead.
	if err := m.checkTmuxVersionSupported(ctx, target); err != nil {
		return err
	}

	// Terminal readiness probe: a running container may not yet (or no
	// longer) have a live "scion" tmux session — e.g. between container
	// start and harness tmux initialization, or a session that exited. This
	// proves readiness before delivery runs, rather than after the fact:
	// delivery itself would fail the same way, but as a plain, ambiguous
	// error rather than the proven-before-execution ErrTerminalNotReady the
	// contract requires. Run against the same target.ContainerID the
	// original resolution proved, not a fresh lookup.
	probeCtx := runtime.WithResolvedContainerID(runtime.WithSensitiveExec(ctx))
	if _, err := m.Runtime.Exec(probeCtx, target.ContainerID, []string{"tmux", "has-session", "-t", tmuxdeliver.Target}); err != nil {
		// The admission deadline may have fired during the probe itself,
		// rather than the session genuinely being unready — that is a
		// pre-delivery expiry (contract §2.5: "expired admission" →
		// keys_unavailable), not a proven-not-ready readiness verdict, so
		// it must not be reported as ErrTerminalNotReady.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return wrapNotStarted(ctxErr)
		}
		return agentkeys.ErrTerminalNotReady
	}

	// Re-verify target identity (a correctness hardening): re-resolve with
	// the same scope/agentSlug/expectedAgentID and require the result still
	// identifies the same target as the original resolution
	// (sameTargetInstance). Nothing here ever delivers to a target other
	// than the one originally resolved: a second resolveKeysTarget failure
	// returns its own sentinel or error unchanged (never reclassified), and
	// only an identity mismatch between the two resolutions itself produces
	// ErrTargetNotFound.
	revalidated, err := m.resolveKeysTarget(ctx, scope, agentSlug, expectedAgentID)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Nothing has been sent at this point: an expiry discovered via
			// this failure is exactly as "proven not to have started" as
			// one discovered directly, so it is worth the same honest
			// wrapNotStarted classification rather than whatever error
			// resolveKeysTarget's own List call happened to produce.
			return wrapNotStarted(ctxErr)
		}
		return err
	}
	if !sameTargetInstance(target, revalidated) {
		return agentkeys.ErrTargetNotFound
	}

	// Final check immediately before the delivery call (contract §4.2's
	// third enforcement point, "immediately before runtime execution").
	// Checked here, after the version check, readiness probe and
	// re-verification above, rather than relying on Exec's own ctx
	// handling, so an expiry detected at this instant is reported as
	// "proven not to have executed" rather than folded into whatever error
	// the delivery call itself would produce if it observed the same
	// cancellation mid-call.
	if err := ctx.Err(); err != nil {
		return wrapNotStarted(err)
	}

	sendCtx := runtime.WithResolvedContainerID(runtime.WithSensitiveExec(ctx))
	script := sendKeysScript(tmuxdeliver.Target, keys)
	cmd := []string{"tmux", "source-file", "-"}
	if _, err := m.Runtime.ExecWithStdin(sendCtx, target.ContainerID, cmd, strings.NewReader(script)); err != nil {
		// Not %w, and not %v of err itself: once this call has been made, a
		// failure is ambiguous (the tmux command may have partially run),
		// never "proven not to have started" — see ErrKeysNotStarted's doc
		// comment for why nothing this error wraps may be reachable via
		// errors.Is from this return value, however the underlying backend
		// built it. Separately, err.Error() is never embedded here either:
		// today's backends only wrap a process's exit status into it, but
		// SendKeys must not rely on that — a backend whose error text ever
		// carried caller-supplied content (the keys payload, contract §5)
		// must not have it surface through this return value, which a
		// local-mode caller (cmd/keys.go) prints to the user. Only a fixed
		// message plus a sanitized, content-free error class is reported.
		return fmt.Errorf("failed to send keys to agent '%s': delivery failed (%s)", target.Name, sendKeysDeliveryErrorClass(err))
	}

	return nil
}

// sendKeysDeliveryErrorClass classifies a keys delivery failure into a
// fixed, content-free label for sendKeysCore's error message — never the
// error's own text, which may carry caller-supplied content. It
// distinguishes only the shapes useful for diagnostics without risking a
// leak: a context cancellation or deadline (the admission window elapsing
// mid-call), an *exec.ExitError's exit code (a process that ran and exited
// non-zero — the status only, never its output), or a generic fallback for
// anything else.
func sendKeysDeliveryErrorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Sprintf("exit_status_%d", exitErr.ExitCode())
	}
	return "delivery_failed"
}

// resolveKeysTarget resolves the single container sendKeysCore must act on
// and proves, before returning it, that: (a) it is the one and only
// container matching (scope, agentSlug); and (b) its "agent_id" label
// equals expectedAgentID. Callers must pass a non-empty scope (SendKeys and
// SendKeysLocal both guard this before calling in); resolveKeysTarget does
// not itself guard against an unscoped lookup. Any failure to prove one of
// these returns the matching agentkeys sentinel (never a slug-only or
// project-name-only fallback) — see SendKeys's doc comment for why no
// caller may split this resolution across two separate List calls.
func (m *AgentManager) resolveKeysTarget(ctx context.Context, scope keysScope, agentSlug, expectedAgentID string) (api.AgentInfo, error) {
	filterKey, filterValue := scope.filter()
	filter := map[string]string{
		"scion.name": strings.ToLower(agentSlug),
		filterKey:    filterValue,
	}
	agents, err := m.List(ctx, filter)
	if err != nil {
		return api.AgentInfo{}, fmt.Errorf("agentkeys: listing agents for %q: %w", agentSlug, err)
	}

	var matches []api.AgentInfo
	for _, a := range agents {
		// A projectID scope accepts only entries of that project
		// (EntryInProject), the rule every project-scoped operation
		// applies, not just what the list filter returned.
		if scope.projectID != "" && !EntryInProject(a, scope.projectID) {
			continue
		}
		if matchesAgentID(a, agentSlug) {
			matches = append(matches, a)
		}
	}
	matches = DedupeByContainerID(matches)

	if len(matches) != 1 {
		// Zero matches, or more than one distinct container matching the
		// same (slug, project) scope: fail closed rather than guess which
		// one to bind to (mirrors selectAgentTarget's ambiguity handling for
		// Stop/Delete). This also covers "wrong project": the filter above
		// already excludes containers labeled for a different project, so a
		// same-slug agent in another project never appears in agents at
		// all.
		return api.AgentInfo{}, agentkeys.ErrTargetNotFound
	}

	target := matches[0]
	gotID := target.Labels["agent_id"]
	if gotID == "" || gotID != expectedAgentID {
		// Fail closed on a missing/empty label (a container started outside
		// the Hub's own dispatch path, or before SCION_AGENT_ID injection
		// existed) or a mismatch (a same-slug agent recreated inside the
		// execute-before window) — never a slug-only match. See
		// agentkeys.BrokerRequest.AgentID's doc comment.
		return api.AgentInfo{}, agentkeys.ErrTargetNotFound
	}

	if target.Phase != string(state.PhaseRunning) {
		return api.AgentInfo{}, agentkeys.ErrAgentNotRunning
	}

	return target, nil
}

// sameTargetInstance reports whether b, from SendKeys's pre-delivery
// re-verification (see SendKeys's doc comment), still identifies the same
// target a's original resolution proved: ContainerID must match, and so
// must the per-instance identifier (currently only
// AgentInfo.Kubernetes.UID) whenever either side reports one. Comparing
// unconditionally on "either", not just "both", matters: a backend that
// reports a UID for one resolution and not the other is exactly the
// asymmetry an identity check must not treat as permissive, even though
// both calls resolving through the same List path makes that asymmetry
// unreachable today. ContainerID alone decides the comparison only when
// neither side reports a per-instance identifier at all.
func sameTargetInstance(a, b api.AgentInfo) bool {
	if a.ContainerID != b.ContainerID {
		return false
	}
	auid, buid := kubernetesUID(a), kubernetesUID(b)
	if auid != "" || buid != "" {
		return auid == buid
	}
	return true
}

// kubernetesUID returns a's Kubernetes pod UID, or "" if a reports none.
func kubernetesUID(a api.AgentInfo) string {
	if a.Kubernetes == nil {
		return ""
	}
	return a.Kubernetes.UID
}

// deliverImmediate sends a message to an agent's tmux session right now,
// bypassing the message buffer. This is the low-level delivery mechanism
// used both for interrupt messages (called directly) and for buffered
// messages (called by the MessageBuffer when the debounce timer fires).
func (m *AgentManager) deliverImmediate(ctx context.Context, agentID, projectID string, message string, interrupt bool) error {
	return m.deliver(ctx, deliveryRequest{agentID: agentID, projectID: projectID, message: message, interrupt: interrupt})
}

// deliveryRequest is one delivery: a buffered flush or an interrupt.
type deliveryRequest struct {
	agentID, projectID, message string
	interrupt                   bool
	interruptOnly               bool
	cancelStatusRelay           bool
	// messageIDs are the hub message ids the delivery carries; a conduit
	// delivery needs at least one. partialIDs: the text also holds a
	// message without an id.
	messageIDs []string
	partialIDs bool
	// readyWanted: a buffered flush whose readiness wait the buffer skipped
	// because the target delivers over conduit (sciontool waits instead,
	// or the exec fallback waits here).
	readyWanted bool
	// hasAttachments: the delivery carries a message with attachments; it
	// goes over exec (design v2.22 §1.6: attachments stay on exec).
	hasAttachments bool
	// parts are a buffered flush's messages, in order; a flush too large
	// for one conduit delivery is split along them (deliverSplit).
	parts []deliveryPart
	// onSuccess holds per-message callbacks invoked when exec session
	// injection succeeds (skipped when conduit already finalized delivery).
	onSuccess []DeliverySuccessHandler
	// onOutcome holds per-message callbacks invoked on the exec path with
	// the structured delivery result (delivered or unconfirmed).
	onOutcome []DeliveryOutcomeHandler
}

// deliver is deliverImmediate for a deliveryRequest: it chooses the
// transport, conduit or runtime exec, for the resolved target.
func (m *AgentManager) deliver(ctx context.Context, d deliveryRequest) error {
	agentID, projectID := d.agentID, d.projectID
	// 1. Find the agent, scoped to project to prevent cross-project delivery
	agent, matches, err := m.findMessageTargetCounted(ctx, agentID, projectID)
	if err != nil {
		return err
	}

	if err := m.refuseAmbiguousOwnedTarget(agentID, projectID, matches); err != nil {
		return err
	}

	// Serialize against a concurrent SendKeys call (or another concurrent
	// deliverImmediate call — an interrupt racing a buffered flush) for the
	// same resolved container, so their tmux byte sequences cannot
	// interleave. See injectionLock's doc comment. This uses ctx as given:
	// interrupt messages carry the caller's own ctx, while buffered flushes
	// call in with context.Background() (NewManager's deliverFunc), which
	// never times out here — a hung tmux call inside a flush can hold this
	// lock indefinitely; flush's own bounded retry loop only runs after
	// deliverFunc (and therefore this whole call) has already returned, so
	// it does not bound this wait. See injectionLock's own doc comment for
	// why this is fail-closed rather than a deadlock.
	lock := m.injectionLock(agent.ContainerID)
	if err := lock.Lock(ctx); err != nil {
		return fmt.Errorf("failed to acquire injection lock for agent '%s': %w", agent.Name, err)
	}
	defer lock.Unlock()

	// 2. Resolve harness — probe both layouts (worktree vs shared-workspace
	// per .design/hub-shared-workspace-isolation.md) since the mode isn't
	// passed through this lookup path.
	harnessName := "generic"
	if agent.ProjectPath != "" {
		projectDir, _ := config.GetResolvedProjectDir(agent.ProjectPath)
		if projectDir == "" {
			projectDir = agent.ProjectPath
		}
		if data, err := ReadAgentConfigFile(config.ResolveAgentDir(projectDir, agent.Name)); err == nil {
			var cfg api.ScionConfig
			if err := json.Unmarshal(data, &cfg); err == nil && cfg.Harness != "" {
				harnessName = cfg.Harness
			}
		}
	}
	var h api.Harness
	if m.newHarness != nil {
		h = m.newHarness(harnessName)
	} else {
		var ok bool
		h, ok = harness.Lookup(harnessName)
		if !ok && harnessName != "" {
			slog.WarnContext(ctx, "unknown harness type during message delivery; falling back to generic harness",
				"agent", agent.Name, "harness", harnessName)
		}
	}
	ds := h.DeliverySpec()
	if ds.Disabled {
		if d.interruptOnly {
			return fmt.Errorf("%w: agent %q uses harness %q", ErrInterruptUnsupported, agent.Name, h.Name())
		}
		return fmt.Errorf("agent %q uses harness %q which does not support message delivery", agent.Name, h.Name())
	}
	if len(ds.SubmitKeys) == 0 {
		// Resolved specs always carry at least one key; guard against an
		// implementation that returns a zero value, which would paste the
		// message without ever submitting it.
		ds.SubmitKeys = config.DefaultDeliverySpec().SubmitKeys
	}
	if ds.EscapeJSONSlashCommands {
		d.message = harness.EscapeJSONEnvelopeSlashCommands(d.message)
		if len(d.parts) > 0 {
			parts := make([]deliveryPart, len(d.parts))
			for i, p := range d.parts {
				p.text = harness.EscapeJSONEnvelopeSlashCommands(p.text)
				parts[i] = p
			}
			d.parts = parts
		}
	}
	err = m.deliverResolved(ctx, agent, h, ds, d)
	if errors.Is(err, errDeliveryInFlight) || errors.Is(err, errDeliveryHeldByHub) {
		// The hub either refused a duplicate of a delivery another call owns
		// (409 in_flight, review FV1-N1) or already placed every row into the
		// ready hold (422 not_ready with held=true, ptone/scion#11062).
		return nil
	}
	return err
}

// deliverResolved is deliver for a resolved, locked target: it builds the
// steps and chooses the transport. A split conduit flush calls it once per
// sub-flush, under the same lock.
func (m *AgentManager) deliverResolved(ctx context.Context, agent *api.AgentInfo, h api.Harness, ds api.DeliverySpec, d deliveryRequest) error {
	agentID, projectID, message, interrupt := d.agentID, d.projectID, d.message, d.interrupt
	var err error

	// 3. Deliver through the shared steps (pkg/agent/tmuxdeliver): the same
	// builder, buffer handling and text sanitiser sciontool's
	// deliver-message route uses, so both paths behave the same (design
	// v2.22 §3.4, §5.3). Bracketed paste through a named per-delivery buffer
	// loaded on stdin (ptone/scion#2256, #2265); the keys are the harness's
	// own, without the route's allowlist.
	var req tmuxdeliver.Request
	if d.interruptOnly {
		var keys []string
		if seq := h.GetInterruptSequence(); len(seq) > 0 {
			keys = seq
		} else if k := h.GetInterruptKey(); k != "" {
			keys = []string{k}
		}
		if len(keys) == 0 {
			return fmt.Errorf("%w: agent %q harness %q defines no interrupt key", ErrInterruptUnsupported, agent.Name, h.Name())
		}
		req = tmuxdeliver.Request{
			Op:            tmuxdeliver.OpInterruptOnly,
			InterruptKeys: keys,
		}
	} else {
		req = tmuxdeliver.Request{SubmitKeys: ds.SubmitKeys}
		if interrupt {
			if seq := h.GetInterruptSequence(); len(seq) > 0 {
				req.InterruptKeys = seq
			} else {
				req.InterruptKeys = []string{h.GetInterruptKey()}
			}
		}
		switch {
		case interrupt && message == "":
			req.Op = tmuxdeliver.OpInterruptSubmit
		case interrupt:
			req.Op = tmuxdeliver.OpInterruptPaste
		case message == "":
			// Empty messages send one pass of the submit keys (by default a
			// bare Enter) to trigger confirmations.
			req.Op = tmuxdeliver.OpSubmitOnly
		default:
			req.Op = tmuxdeliver.OpPaste
		}
		if message != "" {
			req.Text = message
			req.BufferName = nextMsgBufferName()
			req.ExtraSubmits = ds.ExtraSubmits
			req.ExtraSubmitDelay = ds.ExtraSubmitDelay
		}
	}

	// 4. Over conduit when the target supports it (design v2.22 §1.5): a
	// delivery with hub message ids and settings within the route bounds.
	// Otherwise, or when conduit proves nothing was pasted and asks for
	// it, over exec.
	var conduitReason error
	if m.usesConduitTransport(agent) {
		// tryConduit runs the conduit attempt; done means the delivery
		// ended there (err is its final result). Otherwise conduitReason
		// says why it goes over exec.
		tryConduit := func() (done bool, err error) {
			if !d.interruptOnly && (len(d.messageIDs) == 0 || d.partialIDs) {
				conduitReason = errors.New("delivery carries a message without a hub id")
				return false, nil
			}
			if d.interruptOnly {
				if berr := tmuxdeliver.CheckKeys(tmuxdeliver.FieldInterruptKeys, req.InterruptKeys); berr != nil {
					conduitReason = berr
					return false, nil
				}
			} else if berr := tmuxdeliver.CheckBounds(conduitSettings(h, ds)); berr != nil {
				// The harness's delivery or readiness settings are outside
				// the route bounds: never clamped (review P2-R1).
				conduitReason = berr
				return false, nil
			}
			var ready *agentcontrol.ReadySpec
			if d.readyWanted {
				ready = conduitReadySpec(h)
			}
			creq := conduitDeliverRequest(nextDeliveryID(), d.messageIDs, req, ready)
			creq.CancelStatusRelay = d.cancelStatusRelay
			if ferr := creq.FitsRoute(); ferr != nil {
				// Too large for the route (text, encoded size, or more
				// than 64 coalesced messages): exec carries it (review R3).
				conduitReason = fmt.Errorf("delivery outside conduit route limits: %w", ferr)
				return false, nil
			}
			outcome, cerr := m.deliverOverConduit(ctx, agent, creq)
			if outcome == conduitDone {
				return true, cerr
			}
			conduitReason = cerr
			return false, nil
		}
		if len(d.parts) > 1 && (!d.hasAttachments || !m.execAvailable()) && !m.fitsOneConduitDelivery(h, d, req) {
			// Too large for one conduit delivery: split along the
			// messages into ordered sub-flushes (ptone Q3, amends §1.6).
			return m.deliverSplit(ctx, agent, h, ds, d)
		}
		if d.hasAttachments && m.execAvailable() {
			// Attachments stay on exec where the runtime has it (design
			// v2.22 §1.6). Where it has none, the attachment work already
			// put its "not delivered" lines into the text, and that text
			// goes over conduit like any other (review FV1-N2). The decision uses
			// the runtime's static exec capability, not a probe (FV2-N1).
			conduitReason = errors.New("delivery carries attachments")
		} else if done, cerr := tryConduit(); done {
			return cerr
		}
		slog.Info("message delivery uses exec", "agent_id", agent.ID, "reason", conduitReason)
		if !m.execAvailable() {
			// No exec either: a named failure before anything was pasted,
			// without first probing readiness over an exec that cannot run.
			// Wrap ErrAwaitingSession only when the final conduit attempt
			// proved no_session (ptone/scion#7881).
			if errors.Is(conduitReason, ErrAwaitingSession) {
				return &finalDeliveryError{Err: fmt.Errorf("failed to send message to agent '%s': runtime exec unavailable (conduit not used: %w)", agent.Name, conduitReason)}
			}
			return &finalDeliveryError{Err: fmt.Errorf("failed to send message to agent '%s': runtime exec unavailable (conduit not used: %v)", agent.Name, conduitReason)}
		}
		if d.readyWanted {
			m.waitHarnessReadyNow(ctx, agentID, projectID)
		}
	}

	// 5. Execute over exec. Prefer the single-exec `sciontool deliver`
	// subcommand when the container advertises it (ptone/scion#4484); fall
	// back to the legacy multi-exec tmux sequence for containers that
	// definitively lack the subcommand, or on tool errors when the container
	// reported verify!=hook. All broker decisions use the container-reported
	// verify mode from --capabilities rather than broker-side ds.Verify, so
	// brokers without scion-agent.json (e.g. K8s) never downgrade verify=hook
	// containers to blind legacy paste.
	probe := m.probeDeliverSubcommand(ctx, agent)
	if probe.status == deliverProbeTransientError {
		return &finalDeliveryError{Err: fmt.Errorf("harness delivery capabilities probe failed (%w): %w", ErrHarnessNotReady, ErrAwaitingSession)}
	}
	if probe.status == deliverProbeSupported {
		// For verify=hook, readiness waits in-container (never pass
		// --no-ready-wait). For verify=none (or older images omitting
		// resolved_verify), the broker already ran waitHarnessReady outside
		// injectionLock when d.readyWanted was true, and must not wait when
		// d.readyWanted is false (MessageBuffer.Close flushes, interrupts),
		// so pass --no-ready-wait.
		noReadyWait := !probe.isVerifyHook()
		res, execStatus, toolErr := m.deliverViaSciontool(ctx, agent.ContainerID, req, d.messageIDs, noReadyWait, d.cancelStatusRelay)
		if execStatus == deliverExecOK {
			switch res.Outcome {
			case tmuxdeliver.OutcomeDelivered:
				for _, fn := range d.onOutcome {
					if fn != nil {
						fn(res)
					}
				}
				for _, fn := range d.onSuccess {
					if fn != nil {
						fn()
					}
				}
				return nil
			case tmuxdeliver.OutcomeUnconfirmed:
				for _, fn := range d.onOutcome {
					if fn != nil {
						fn(res)
					}
				}
				return nil
			case tmuxdeliver.OutcomeNotReadyTimeout:
				return &finalDeliveryError{Err: &HarnessNotReadyError{Diag: res.ReadyDiag}}
			case tmuxdeliver.OutcomeDisabled:
				if d.interruptOnly {
					return fmt.Errorf("%w: agent %q does not support delivery", ErrInterruptUnsupported, agent.Name)
				}
				return &finalDeliveryError{Err: fmt.Errorf("agent %q does not support message delivery", agent.Name)}
			default:
				return &finalDeliveryError{Err: fmt.Errorf("paste failed (stage %s)", res.Stage)}
			}
		}
		if d.interruptOnly {
			if execStatus == deliverExecPreStart {
				return toolErr
			}
			// Older container images may have `sciontool deliver` without the
			// `--interrupt-only` flag: fall through to raw tmuxdeliver.Deliver
			// below so running containers stay interruptible during rolling
			// upgrades.
			slog.Warn("sciontool deliver --interrupt-only failed; falling back to direct tmux",
				"container_id", agent.ContainerID, "error", toolErr)
		} else {
			reportUnconfirmed := func() {
				unconf := tmuxdeliver.Result{
					V:        1,
					Outcome:  tmuxdeliver.OutcomeUnconfirmed,
					Stage:    tmuxdeliver.StageConfirm,
					Verified: false,
					Attempts: 1,
				}
				for _, fn := range d.onOutcome {
					if fn != nil {
						fn(unconf)
					}
				}
			}
			if execStatus == deliverExecUnavailable {
				// The cached capability no longer matches the running container
				// (e.g. an older image restarted under a reused ContainerID).
				// Evict the stale entry and re-probe once so delivery heals
				// instead of holding every message not_ready forever.
				wasVerifyHook := probe.isVerifyHook()
				m.deliverCaps.delete(deliverCapsKeyFor(agent))
				reprobe := m.probeDeliverSubcommand(ctx, agent)
				switch reprobe.status {
				case deliverProbeTransientError:
					return &finalDeliveryError{Err: fmt.Errorf("harness delivery capabilities probe failed (%w): %w", ErrHarnessNotReady, ErrAwaitingSession)}
				case deliverProbeUnsupported, deliverProbeEmptyOutput:
					if d.readyWanted && wasVerifyHook {
						m.waitHarnessReadyNow(ctx, agentID, projectID)
					}
				default:
					if reprobe.isVerifyHook() {
						reportUnconfirmed()
						return nil
					}
				}
			} else if execStatus == deliverExecPreStart && probe.isVerifyHook() {
				// Provably pre-start failure (ctx already done before exec or
				// container not running / restarting): `sciontool deliver` never
				// started, so no paste could have occurred. Hold as not_ready (or
				// container_not_running when toolErr wraps ErrContainerNotRunning)
				// so redrive can deliver once the container/harness is ready.
				slog.Warn("sciontool deliver failed before start on verify=hook; holding not_ready",
					"container_id", agent.ContainerID, "error", toolErr)
				return &finalDeliveryError{Err: fmt.Errorf("harness delivery exec did not start (%w): %w: %w", ErrHarnessNotReady, ErrAwaitingSession, toolErr)}
			} else if probe.isVerifyHook() {
				// Ambiguous failure after `sciontool deliver` started (ctx
				// cancellation, exec stream failure, non-zero exit, or unparsable
				// output): the paste may already have occurred in-container. Report
				// unconfirmed (partial: no hold, no redrive) rather than not_ready
				// so P2A redrive cannot produce a duplicate paste.
				slog.Warn("sciontool deliver ended ambiguously on verify=hook; reporting unconfirmed",
					"container_id", agent.ContainerID, "error", toolErr)
				reportUnconfirmed()
				return nil
			}
			// Tool error (exit!=0 or unparseable JSON) on verify!=hook, or
			// confirmed old image after eviction + re-probe: fall back to legacy path.
		}
	}

	// Legacy exec path: once the paste succeeds the message is in the
	// agent's input, so a later failure is a PartialDeliveryError, which
	// the message buffer never retries (ptone/scion#1866).
	err = tmuxdeliver.Deliver(ctx, m.execRunner(agent.ContainerID), req)
	if err != nil && conduitReason != nil {
		// The exec fallback failed too: report why conduit was not used,
		// and do not let the buffer run both paths again.
		return &finalDeliveryError{Err: fmt.Errorf("%w (conduit not used: %v)", execDeliveryError(ctx, agent.Name, ds.SubmitKeys, err), conduitReason)}
	}
	if err == nil {
		legacyRes := tmuxdeliver.Result{
			V:        1,
			Outcome:  tmuxdeliver.OutcomeDelivered,
			Stage:    tmuxdeliver.StageSubmit,
			Verified: false,
			Verify:   "legacy",
			Attempts: 1,
		}
		for _, fn := range d.onOutcome {
			if fn != nil {
				fn(legacyRes)
			}
		}
		for _, fn := range d.onSuccess {
			if fn != nil {
				fn()
			}
		}
		return nil
	}
	return execDeliveryError(ctx, agent.Name, ds.SubmitKeys, err)
}

// execDeliveryError words a tmuxdeliver.Deliver failure on the exec path as
// before the shared steps, and types it for the message buffer: anything
// after the paste is a PartialDeliveryError.
func execDeliveryError(ctx context.Context, agentName string, submitKeys []string, err error) error {
	var partial *tmuxdeliver.PartialError
	if !errors.As(err, &partial) {
		if isPrePasteContainerNotRunningError(err) {
			return fmt.Errorf("failed to send message to agent '%s' (%w): %w", agentName, ErrContainerNotRunning, err)
		}
		return fmt.Errorf("failed to send message to agent '%s': %w", agentName, err)
	}
	keys := strings.Join(submitKeys, " ")
	switch {
	case partial.Stage == tmuxdeliver.StageExtraSubmit && ctx.Err() != nil && errors.Is(partial.Err, ctx.Err()):
		return &PartialDeliveryError{Err: fmt.Errorf("context canceled before sending %s to agent '%s': %w", keys, agentName, partial.Err)}
	case partial.Stage == tmuxdeliver.StageExtraSubmit:
		return &PartialDeliveryError{Err: fmt.Errorf("failed to send %s to agent '%s': %w", keys, agentName, partial.Err)}
	default:
		return &PartialDeliveryError{Err: fmt.Errorf("failed to send message to agent '%s': %w", agentName, partial.Err)}
	}
}

// isPrePasteContainerNotRunningError reports whether a pre-paste exec failure
// definitively indicates the target container/sandbox was stopped or absent
// (never daemon-unavailable errors, and never called on PartialDeliveryError).
func isPrePasteContainerNotRunningError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrContainerNotRunning) || errors.Is(err, runtime.ErrContainerNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "daemon is not running") ||
		strings.Contains(msg, "container system is not running") ||
		strings.Contains(msg, "container service is not running") {
		return false
	}
	return strings.Contains(msg, "no such container") ||
		(strings.Contains(msg, "container") && strings.Contains(msg, "is not running")) ||
		(strings.Contains(msg, "sandbox") && strings.Contains(msg, "is not running"))
}

// execRunner runs tmuxdeliver steps in containerID through the runtime's
// exec, streaming stdin with ExecWithStdin when a step has one.
func (m *AgentManager) execRunner(containerID string) tmuxdeliver.Runner {
	return tmuxdeliver.RunnerFunc(func(ctx context.Context, argv []string, stdin io.Reader) (string, error) {
		ctx = runtime.WithResolvedContainerID(ctx)
		if stdin != nil {
			return m.Runtime.ExecWithStdin(ctx, containerID, argv, stdin)
		}
		return m.Runtime.Exec(ctx, containerID, argv)
	})
}

// refuseAmbiguousOwnedTarget refuses a message target on an owned (flat
// instance) manager when no project is given and several of its agents
// match the name: such a manager never picks among agents of that name in
// different projects. It returns nil otherwise, and always for a legacy
// manager.
func (m *AgentManager) refuseAmbiguousOwnedTarget(agentID, projectID string, matches int) error {
	if m.owner != nil && projectID == "" && matches > 1 {
		return fmt.Errorf("agent %q is ambiguous without a project: %d agents of this Runtime Broker instance have that name", agentID, matches)
	}
	return nil
}

// findMessageTargetCounted resolves the container a message for agentID is
// delivered to, scoped to projectID (when set) to prevent cross-project
// delivery: the first listed agent that matches agentID. It also returns how
// many listed agents match, so callers can refuse an ambiguous name on an
// owned manager (refuseAmbiguousOwnedTarget).
func (m *AgentManager) findMessageTargetCounted(ctx context.Context, agentID, projectID string) (*api.AgentInfo, int, error) {
	filter := map[string]string{"scion.name": strings.ToLower(agentID)}
	if projectID != "" {
		filter["scion.project_id"] = projectID
	}
	agents, err := m.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	var target *api.AgentInfo
	matches := 0
	for _, a := range agents {
		// With a projectID, only entries of that project count
		// (EntryInProject), the rule every project-scoped operation
		// applies, not just what the list filter returned.
		if projectID != "" && !EntryInProject(a, projectID) {
			continue
		}
		if matchesAgentID(a, agentID) {
			matches++
			if target == nil {
				target = &a
			}
		}
	}
	if target == nil {
		return nil, 0, errNoRunningContainer(agentID)
	}
	return target, matches, nil
}

func matchesAgentID(a api.AgentInfo, id string) bool {
	return a.Name == id || a.ContainerID == id || strings.TrimPrefix(a.Name, "/") == id
}
