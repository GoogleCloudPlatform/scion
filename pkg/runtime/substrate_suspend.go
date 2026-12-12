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
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// substrateSuspendTimeout bounds how long Suspend waits for an actor that
// SuspendActor left SUSPENDING to reach SUSPENDED.
const substrateSuspendTimeout = 5 * time.Minute

// substrateTokenDirScript resolves the scion user's token directory inside
// the actor, the same script the broker's reset-auth uses.
const substrateTokenDirScript = `{ d="$(getent passwd scion 2>/dev/null | cut -d: -f6)"; ` +
	`[ -n "$d" ] || d=/home/scion; ` +
	`TOKEN_DIR="$d/.scion"; }`

// substrateTokenWriteCmd writes the agent token read from stdin to the scion
// user's token file via temp+rename (mode 0600, matching the broker's
// reset-auth mechanism).
func substrateTokenWriteCmd() []string {
	return []string{"sh", "-c",
		"umask 077 && " +
			substrateTokenDirScript + " && " +
			"mkdir -p \"$TOKEN_DIR\" && " +
			"cat > \"$TOKEN_DIR/scion-token.tmp\" && " +
			"mv \"$TOKEN_DIR/scion-token.tmp\" \"$TOKEN_DIR/scion-token\"",
	}
}

// substrateTransportTokenWriteCmd writes the transport OIDC token read from
// stdin to the scion user's transport token file via temp+rename (mode 0600,
// matching the broker's transportTokenWriteCmd).
func substrateTransportTokenWriteCmd() []string {
	return []string{"sh", "-c",
		"umask 077 && " +
			substrateTokenDirScript + " && " +
			"mkdir -p \"$TOKEN_DIR\" && " +
			"cat > \"$TOKEN_DIR/transport-token.tmp\" && " +
			"mv \"$TOKEN_DIR/transport-token.tmp\" \"$TOKEN_DIR/transport-token\"",
	}
}

// SuspendSupported implements Suspender: Substrate v1 checkpoints an actor
// (MEMORY snapshot fidelity and its durable /workspace) and releases its
// worker.
func (r *SubstrateRuntime) SuspendSupported() bool { return true }

var _ Suspender = (*SubstrateRuntime)(nil)

// Suspend implements Suspender: SuspendActor with synchronous durability (so
// it returns after the snapshot reaches durable storage), then waits for
// SUSPENDED and drops pooled router tunnels. The actor, its egress policy,
// and its in-memory control token/record are kept so Resume (or Run with
// cfg.Resume) restores it in place. Suspending an already-suspended actor is
// idempotent, an in-flight suspend waits to completion, a missing actor
// returns ErrSuspendTargetGone (so the broker answers with the stop envelope
// rather than native suspendMode), and a non-empty ref.RunID that no longer
// matches the recorded run returns ErrRunMismatch.
func (r *SubstrateRuntime) Suspend(ctx context.Context, ref RunRef) error {
	atespace, actorName, err := splitSubstrateID(ref.ID)
	if err != nil {
		return err
	}
	unlock, err := lockSubstrateActor(ctx, ref.ID)
	if err != nil {
		return fmt.Errorf("substrate: wait for actor %s lock: %w", ref.ID, err)
	}
	defer unlock()
	if ref.RunID != "" {
		actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if status.Code(gerr) == codes.NotFound {
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", ref.ID, ErrSuspendTargetGone)
		}
		if gerr != nil {
			return fmt.Errorf("substrate: get actor %s: %w", ref.ID, gerr)
		}
		if err := r.refreshStateByID(ctx, ref.ID); err != nil {
			return fmt.Errorf("substrate: load persisted actor state for %s: %w", ref.ID, err)
		}
		if run := r.recordedRunIDForUID(actor.GetMetadata().GetUid()); run != "" && run != ref.RunID {
			return fmt.Errorf("substrate: actor %s belongs to run %q, not %q: %w", ref.ID, run, ref.RunID, ErrRunMismatch)
		}
	}
	resp, err := r.client.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor:   &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		Options: &ateapipb.SuspendOptions{Mode: ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS},
	})
	if err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", ref.ID, ErrSuspendTargetGone)
		case codes.FailedPrecondition:
			actor, gerr := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
				Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
			})
			if status.Code(gerr) == codes.NotFound {
				r.dropRouterActor(atespace, actorName)
				return fmt.Errorf("substrate: actor %s: %w", ref.ID, ErrSuspendTargetGone)
			}
			if gerr == nil {
				switch state := actor.GetStatus().GetState(); state {
				case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
					r.dropRouterActor(atespace, actorName)
					return nil
				case ateapipb.ActorState_ACTOR_STATE_SUSPENDING:
					if werr := r.waitSuspended(ctx, atespace, actorName); werr != nil {
						return werr
					}
					r.dropRouterActor(atespace, actorName)
					return nil
				default:
					return fmt.Errorf("substrate: suspend actor %s (state %s): %w", ref.ID, state, err)
				}
			}
		}
		return fmt.Errorf("substrate: suspend actor %s: %w", ref.ID, err)
	}
	if resp.GetActor().GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		if err := r.waitSuspended(ctx, atespace, actorName); err != nil {
			return err
		}
	}
	r.dropRouterActor(atespace, actorName)
	return nil
}

// waitSuspended polls GetActor until the actor is SUSPENDED; if the actor
// disappears concurrently (NotFound), it drops pooled router tunnels and
// returns ErrSuspendTargetGone. Any state other than SUSPENDING or SUSPENDED
// fails.
func (r *SubstrateRuntime) waitSuspended(ctx context.Context, atespace, actorName string) error {
	deadline := r.nowNow().Add(substrateSuspendTimeout)
	for {
		actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if err != nil {
			if status.Code(err) == codes.NotFound {
				r.dropRouterActor(atespace, actorName)
				return fmt.Errorf("substrate: actor %s/%s: %w", atespace, actorName, ErrSuspendTargetGone)
			}
			return fmt.Errorf("substrate: get actor %s/%s: %w", atespace, actorName, err)
		}
		switch state := actor.GetStatus().GetState(); state {
		case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
			return nil
		case ateapipb.ActorState_ACTOR_STATE_SUSPENDING:
		default:
			return fmt.Errorf("substrate: actor %s/%s is %s, not SUSPENDED, after SuspendActor", atespace, actorName, state)
		}
		if r.nowNow().After(deadline) {
			return fmt.Errorf("substrate: actor %s/%s did not reach SUSPENDED within %s", atespace, actorName, substrateSuspendTimeout)
		}
		if err := r.sleepWithCtx(ctx, actorRunningPollInterval); err != nil {
			return fmt.Errorf("substrate: wait for actor %s/%s to suspend: %w", atespace, actorName, err)
		}
	}
}

// errSubstrateMemoryNotRestored is returned by Resume for an actor whose
// control server came back awaiting bootstrap: Substrate restored its volumes
// but not its memory, so the harness is not running and only a start (Run
// with cfg.Resume, which re-bootstraps it) can bring it back.
var errSubstrateMemoryNotRestored = errors.New("substrate: actor memory was not restored on resume; start the agent again to re-bootstrap it")

// Resume implements Suspender: ResumeActor (which returns once the wakeup
// probe passes), waiting for RUNNING when needed, then drops pooled router
// tunnels and verifies the control server is serving in the running state. An
// actor already RUNNING is left as is without dropping pooled tunnels. A
// non-empty ref.RunID that no longer matches the recorded run returns
// ErrRunMismatch. An actor in any state other than SUSPENDED, SUSPENDING,
// RESUMING or RUNNING (or missing before or during resume) returns
// ErrNotSuspended (wrapped), so callers fall back to Run.
func (r *SubstrateRuntime) Resume(ctx context.Context, ref RunRef) error {
	atespace, actorName, err := splitSubstrateID(ref.ID)
	if err != nil {
		return err
	}
	unlock, err := lockSubstrateActor(ctx, ref.ID)
	if err != nil {
		return fmt.Errorf("substrate: wait for actor %s lock: %w", ref.ID, err)
	}
	defer unlock()
	actor, err := r.client.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		if isGRPCNotFound(err) {
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", ref.ID, ErrNotSuspended)
		}
		return fmt.Errorf("substrate: get actor %s: %w", ref.ID, err)
	}
	if ref.RunID != "" {
		if err := r.refreshStateByID(ctx, ref.ID); err != nil {
			return fmt.Errorf("substrate: load persisted actor state for %s: %w", ref.ID, err)
		}
		if run := r.recordedRunIDForUID(actor.GetMetadata().GetUid()); run != "" && run != ref.RunID {
			return fmt.Errorf("substrate: actor %s belongs to run %q, not %q: %w", ref.ID, run, ref.RunID, ErrRunMismatch)
		}
	}
	state := actor.GetStatus().GetState()
	if !substrateResumable(state) {
		return fmt.Errorf("substrate: actor %s is %s: %w", ref.ID, state, ErrNotSuspended)
	}
	if _, err := r.resumeActor(ctx, atespace, actorName, state); err != nil {
		if errors.Is(err, ErrSuspendTargetGone) || isGRPCNotFound(err) {
			r.dropRouterActor(atespace, actorName)
			return fmt.Errorf("substrate: actor %s: %w", ref.ID, ErrNotSuspended)
		}
		return err
	}
	hz, err := r.waitForAnyHealthz(ctx, atespace, actorName)
	if err != nil {
		return err
	}
	switch hz {
	case healthzRunning:
		return nil
	case healthzAwaitingBootstrap:
		return fmt.Errorf("substrate: actor %s: %w", ref.ID, errSubstrateMemoryNotRestored)
	default:
		return fmt.Errorf("substrate: resumed actor %s reported unhealthy control-server state %q; delete the agent and start it again", ref.ID, hz)
	}
}

// substrateResumable reports whether an actor in state can be resumed in
// place.
func substrateResumable(state ateapipb.ActorState) bool {
	switch state {
	case ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
		ateapipb.ActorState_ACTOR_STATE_SUSPENDING,
		ateapipb.ActorState_ACTOR_STATE_RESUMING,
		ateapipb.ActorState_ACTOR_STATE_RUNNING:
		return true
	}
	return false
}

// resumeActor resumes an actor last seen in state:
//   - RUNNING: no-op (keeps active router tunnels intact);
//   - RESUMING: waits directly for RUNNING without issuing a duplicate ResumeActor;
//   - SUSPENDING: waits for SUSPENDED first, then issues ResumeActor;
//   - SUSPENDED: issues ResumeActor and waits for RUNNING when needed.
//
// It reports woke=true whenever the actor was already waking (RESUMING) or
// ResumeActor was accepted (or failed with an ambiguous transport/context
// error after reaching the server), so runResume knows whether to issue a
// best-effort re-suspend if waiting or subsequent steps fail.
//
// Whenever state != RUNNING, pooled router tunnels are dropped because the
// resumed actor may be scheduled on a different worker pod.
func (r *SubstrateRuntime) resumeActor(ctx context.Context, atespace, actorName string, state ateapipb.ActorState) (bool, error) {
	if state == ateapipb.ActorState_ACTOR_STATE_RUNNING {
		return false, nil
	}
	defer r.dropRouterActor(atespace, actorName)
	if state == ateapipb.ActorState_ACTOR_STATE_RESUMING {
		return true, r.waitRunning(ctx, atespace, actorName)
	}
	if state == ateapipb.ActorState_ACTOR_STATE_SUSPENDING {
		if err := r.waitSuspended(ctx, atespace, actorName); err != nil {
			return false, err
		}
	}
	resp, err := r.client.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
	})
	if err != nil {
		// If the caller context cancelled/expired or the transport broke while
		// ResumeActor was in flight, the control plane may have already woken
		// the actor; signal woke=true so runResume's UID-checked re-suspend
		// checks GetActor and re-suspends it if needed.
		ambiguous := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			status.Code(err) == codes.Canceled || status.Code(err) == codes.DeadlineExceeded ||
			status.Code(err) == codes.Unavailable || status.Code(err) == codes.Unknown
		return ambiguous, fmt.Errorf("substrate: resume actor %s/%s: %w", atespace, actorName, err)
	}
	if resp.GetActor().GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_RUNNING {
		return true, nil
	}
	return true, r.waitRunning(ctx, atespace, actorName)
}

// waitForAnyHealthz polls the control server's healthz until it answers with
// any state (it can take a moment to accept connections after a resume),
// bounded by healthzTimeout.
func (r *SubstrateRuntime) waitForAnyHealthz(ctx context.Context, atespace, actorName string) (string, error) {
	deadline := r.nowNow().Add(r.healthzTimeout)
	backoff := 500 * time.Millisecond
	for {
		state, err := getHealthz(ctx, r.router, atespace, actorName)
		if err == nil {
			return state, nil
		}
		if r.nowNow().After(deadline) {
			return "", fmt.Errorf("substrate: %s/%s control server did not answer healthz within %s: %w", atespace, actorName, r.healthzTimeout, err)
		}
		if serr := r.sleepWithCtx(ctx, backoff); serr != nil {
			return "", fmt.Errorf("substrate: %s/%s wait for healthz aborted: %w", atespace, actorName, serr)
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

// errSubstrateResumeHijackedDeleted marks a rebootstrapResumedActor failure
// where a 409 bootstrap hijack already deleted the actor and its egress
// policy, so runResume skips best-effort re-suspension.
var errSubstrateResumeHijackedDeleted = errors.New("substrate: actor deleted after bootstrap hijack")

// runResume is Run's resume branch for an actor that already exists: it
// fails closed before touching egress policies or waking compute whenever the
// broker restarted (no in-memory actor record or control token cached) or
// recorded agent_id ownership mismatches, reconciles the egress policy (via
// GetActorEgressPolicy + UpdateActorEgressPolicy on AlreadyExists), resumes
// the actor and returns its ID with no CreateActor. If a valid resume fails
// after waking a non-running actor, a best-effort SuspendActor re-suspends it
// so no running microVM is stranded on a worker pod.
func (r *SubstrateRuntime) runResume(ctx context.Context, cfg RunConfig, atespace, actorName string, existing *ateapipb.Actor, hooks launchHooks) (string, error) {
	id := atespace + "/" + actorName
	state := existing.GetStatus().GetState()
	if !substrateResumable(state) {
		return "", fmt.Errorf("substrate: actor %s is %s and cannot be resumed; delete it and start the agent again", id, state)
	}
	actorUID := existing.GetMetadata().GetUid()
	if err := r.refreshStateByID(ctx, id); err != nil {
		return "", r.redact(cfg, fmt.Errorf("substrate: load persisted actor state for %s: %w", id, err))
	}
	recAgentID, hasRec := r.recordedAgentIDForUID(actorUID)
	if hasRec {
		wantAgentID := cfg.Labels[api.LabelAgentID]
		if !sameAgentIDLabel(recAgentID, wantAgentID) {
			return "", fmt.Errorf("substrate: actor %s belongs to agent_id %q, not %q; refusing to resume across agent identities", id, recAgentID, wantAgentID)
		}
	}
	if (actorUID != "" && !hasRec) || (!r.hasControlToken(id) && !r.isActorPrepared(actorUID)) {
		return "", r.redact(cfg, fmt.Errorf("substrate: cannot resume actor %s after a broker restart: no actor record or no control token cached in memory or persisted state; delete the agent and start it again", id))
	}

	env := buildBootstrapEnvForSubstrate(cfg, r.cfg)
	policy, err := r.egressPolicy(cfg, env, atespace, actorName)
	if err != nil {
		return "", r.redact(cfg, err)
	}

	// Checkpoint before mutating egress policy or waking the suspended actor:
	// an aborted/superseded async start must leave the existing actor untouched.
	// Deliberately do NOT call hooks.created here — the actor pre-existed this
	// start and holds the user's checkpointed memory and durable /workspace, so
	// a failed resume re-suspends it rather than deleting it.
	if err := hooks.checkpoint(ctx, CheckpointStepLaunching); err != nil {
		return "", err
	}

	if err := r.ensureActorEgressPolicy(ctx, id, policy); err != nil {
		return "", r.redact(cfg, err)
	}

	resuspend := func() {
		if state != ateapipb.ActorState_ACTOR_STATE_RUNNING {
			r.resuspendAfterFailedResume(atespace, actorName, actorUID)
		}
	}

	hooks.progress(api.LaunchStepContainerStart)
	woke, err := r.resumeActor(ctx, atespace, actorName, state)
	if err != nil {
		if woke {
			resuspend()
		}
		return "", r.redact(cfg, err)
	}

	hooks.progress(api.LaunchStepStartupGate)
	hz, err := r.waitForAnyHealthz(ctx, atespace, actorName)
	if err != nil {
		resuspend()
		return "", r.redact(cfg, err)
	}
	switch hz {
	case healthzAwaitingBootstrap:
		if err := r.rebootstrapResumedActor(ctx, cfg, env, atespace, actorName, actorUID); err != nil {
			if !errors.Is(err, errSubstrateResumeHijackedDeleted) {
				resuspend()
			}
			return "", r.redact(cfg, fmt.Errorf("substrate: re-bootstrap resumed actor %s: %w", id, err))
		}
		return id, nil
	case healthzRunning:
		if !r.hasControlToken(id) {
			resuspend()
			return "", r.redact(cfg, fmt.Errorf("substrate: cannot resume running actor %s: no control token cached in memory or persisted state; delete the agent and start it again", id))
		}
		unstageSecrets := r.stageExecSecrets(id, substrateSecretCandidates(cfg))
		defer unstageSecrets()
		if err := r.refreshHubCredentials(ctx, cfg, env, id); err != nil {
			resuspend()
			return "", r.redact(cfg, err)
		}
		nextState := r.buildActorState(id, actorUID, "", cfg, true)
		if _, err := r.savePersistedState(ctx, nextState); err != nil {
			resuspend()
			return "", r.redact(cfg, err)
		}
		r.stateCache.recordLocalState(nextState, r.storeKey())
		if cfg.OnMemoryRestored != nil {
			cfg.OnMemoryRestored()
		}
		return id, nil
	default:
		resuspend()
		return "", r.redact(cfg, fmt.Errorf("substrate: resumed actor %s reported unhealthy control-server state %q; delete the agent and start it again", id, hz))
	}
}

// ensureActorEgressPolicy creates the actor's egress policy or, when it
// already exists (preserved across native suspend), reconciles it via
// GetActorEgressPolicy + UpdateActorEgressPolicy whenever the desired rules
// differ from the stored policy.
func (r *SubstrateRuntime) ensureActorEgressPolicy(ctx context.Context, id string, policy *ateapipb.CreateActorEgressPolicyRequest) error {
	_, err := r.client.CreateActorEgressPolicy(ctx, policy)
	if err == nil {
		return nil
	}
	if status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("substrate: ensure egress policy for %s: %w", id, err)
	}
	cur, gerr := r.client.GetActorEgressPolicy(ctx, &ateapipb.GetActorEgressPolicyRequest{
		Actor: policy.GetActor(),
		Name:  substrateEgressPolicyName,
	})
	if gerr != nil {
		return fmt.Errorf("substrate: get existing egress policy for %s: %w", id, gerr)
	}
	if egressRulesEqual(cur.GetRules(), policy.GetEgressPolicy().GetRules()) {
		return nil
	}
	replacement := proto.Clone(policy.GetEgressPolicy()).(*ateapipb.EgressPolicy)
	if replacement.Metadata == nil {
		replacement.Metadata = &ateapipb.ResourceMetadata{}
	}
	replacement.Metadata.Uid = cur.GetMetadata().GetUid()
	replacement.Metadata.Version = cur.GetMetadata().GetVersion()
	if _, uerr := r.client.UpdateActorEgressPolicy(ctx, &ateapipb.UpdateActorEgressPolicyRequest{
		Actor:        policy.GetActor(),
		EgressPolicy: replacement,
	}); uerr != nil {
		return fmt.Errorf("substrate: update egress policy for %s: %w", id, uerr)
	}
	return nil
}

func egressRulesEqual(a, b []*ateapipb.EgressRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !proto.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (r *SubstrateRuntime) resuspendAfterFailedResume(atespace, actorName, actorUID string) {
	if r == nil || r.client == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for {
		actor, gerr := r.client.GetActor(cleanupCtx, &ateapipb.GetActorRequest{
			Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
		})
		if gerr != nil {
			if isGRPCNotFound(gerr) {
				r.dropRouterActor(atespace, actorName)
				return
			}
			runtimeLog().Warn("substrate: skipping best-effort re-suspend after failed resume because actor identity could not be verified",
				"atespace", atespace, "actor", actorName, "error", gerr)
			return
		}
		if actorUID != "" && actor.GetMetadata().GetUid() != actorUID {
			runtimeLog().Info("substrate: skipping best-effort re-suspend because actor was replaced by another launch",
				"atespace", atespace, "actor", actorName, "uid", actorUID, "current_uid", actor.GetMetadata().GetUid())
			return
		}
		switch actor.GetStatus().GetState() {
		case ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
			ateapipb.ActorState_ACTOR_STATE_SUSPENDING,
			ateapipb.ActorState_ACTOR_STATE_DELETING,
			ateapipb.ActorState_ACTOR_STATE_CRASHED,
			ateapipb.ActorState_ACTOR_STATE_REVERTING:
			r.dropRouterActor(atespace, actorName)
			return
		case ateapipb.ActorState_ACTOR_STATE_RESUMING:
			// Substrate v1 rejects SuspendActor with FailedPrecondition while
			// the actor is still RESUMING; wait for it to settle into RUNNING
			// (or a terminal/suspended state) under cleanupCtx.
			if err := r.sleepWithCtx(cleanupCtx, actorRunningPollInterval); err != nil {
				runtimeLog().Warn("substrate: best-effort re-suspend timed out waiting for actor to leave RESUMING",
					"atespace", atespace, "actor", actorName, "error", err)
				return
			}
			continue
		}

		_, serr := r.client.SuspendActor(cleanupCtx, &ateapipb.SuspendActorRequest{
			Actor:   &ateapipb.ObjectRef{Atespace: atespace, Name: actorName},
			Options: &ateapipb.SuspendOptions{Mode: ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS},
		})
		if serr == nil || isGRPCNotFound(serr) {
			r.dropRouterActor(atespace, actorName)
			return
		}
		if status.Code(serr) == codes.Aborted || status.Code(serr) == codes.FailedPrecondition {
			// Transient actor-lease contention while ResumeActor releases its
			// lease, or a concurrent state transition — re-verify GetActor and
			// retry until cleanupCtx expires.
			if err := r.sleepWithCtx(cleanupCtx, actorRunningPollInterval); err != nil {
				runtimeLog().Warn("substrate: best-effort re-suspend did not complete before timeout",
					"atespace", atespace, "actor", actorName, "error", serr)
				return
			}
			continue
		}
		runtimeLog().Warn("substrate: best-effort re-suspend after failed resume did not complete",
			"atespace", atespace, "actor", actorName, "error", serr)
		r.dropRouterActor(atespace, actorName)
		return
	}
}

// rebootstrapResumedActor bootstraps an existing actor whose memory snapshot
// was not restored (healthz reported awaiting-bootstrap), minting a fresh
// control token and recording the updated agent state. A 409 bootstrap hijack
// deletes the actor and its egress policy as a precaution, mirroring Run.
func (r *SubstrateRuntime) rebootstrapResumedActor(ctx context.Context, cfg RunConfig, env map[string]string, atespace, actorName, actorUID string) error {
	id := atespace + "/" + actorName
	startCmd, err := buildSubstrateStartCmd(cfg)
	if err != nil {
		return err
	}
	files, err := buildBootstrapFilesForSubstrate(cfg, r.cfg)
	if err != nil {
		return err
	}
	controlToken, err := generateControlToken()
	if err != nil {
		return err
	}
	nonce, err := r.bootstrapNonce(ctx, atespace, actorName)
	if err != nil {
		return redactBootstrapError(cfg, "", controlToken, err)
	}
	if substrate.EffectiveBootstrapAuth(r.cfg) == config.SubstrateBootstrapAuthActorJWT && r.jwksProvider != nil {
		if kid := substrate.ExtractJWTHeaderKeyID(nonce); kid != "" {
			if _, jwksJSON, jerr := r.jwksProvider.JWKS(ctx); jerr == nil && !substrate.JWKSContainsKeyID(jwksJSON, kid) {
				runtimeLog().Warn("substrate: resumed actor MintActorJwt kid is not in cached JWKS; refreshing cached JWKS",
					"atespace", atespace, "actor", actorName, "kid", kid)
				if _, _, rerr := r.jwksProvider.Refresh(ctx); rerr != nil {
					runtimeLog().Warn("substrate: failed to refresh actor JWT JWKS during resume",
						"atespace", atespace, "actor", actorName, "error", rerr)
				}
			}
		}
	}
	priorState := r.stateCache.snapshotState(id, actorUID)
	nextState := r.buildActorState(id, actorUID, controlToken, cfg, false)
	savedVer, err := r.savePersistedState(ctx, nextState)
	if err != nil {
		return redactBootstrapError(cfg, nonce, controlToken, err)
	}
	if err := postBootstrap(ctx, r.router, atespace, actorName, nonce, bootstrapRequest{
		Env:                  env,
		Files:                files,
		StartCmd:             startCmd,
		ControlToken:         controlToken,
		EnablePortForwarding: r.cfg.WebSocketEgress,
	}, redactBootstrapSecrets(cfg, nonce, controlToken)); err != nil {
		if errors.Is(err, errBootstrapHijacked) {
			runtimeLog().Error("substrate: bootstrap hijack detected during resume, deleting actor as a precaution",
				"atespace", atespace, "actor", actorName)
			r.cleanupFailedActorLocked(atespace, actorName, actorUID)
			return fmt.Errorf("substrate: actor %s was bootstrapped by another caller before this broker's request reached it; deleted as a precaution (%w)", id, errSubstrateResumeHijackedDeleted)
		}
		var pathErr *bootstrapPathRejectedError
		if errors.As(err, &pathErr) {
			runtimeLog().Error("substrate: bootstrap rejected a file path",
				"atespace", atespace, "actor", actorName, "code", pathErr.code, "path", pathErr.path)
		}
		if r.stateStore != nil {
			// Only roll back nextState when we are certain substrate-serve did
			// not publish controlToken (a definite pre-commit 4xx response —
			// including 401 unauthorized — or a healthz probe confirming the
			// actor is still awaiting-bootstrap). On ambiguous
			// transport/timeout/5xx errors where the actor may have already
			// accepted controlToken, keep nextState persisted and cached so
			// /exec and subsequent resumes are never permanently bricked.
			canRollback := isBootstrapDefinitelyPreCommitError(err)
			if !canRollback {
				probeCtx, probeCancel := context.WithTimeout(context.WithoutCancel(ctx), substrateStateRedactionTimeout)
				hz, herr := getHealthz(probeCtx, r.router, atespace, actorName)
				probeCancel()
				canRollback = herr == nil && hz == healthzAwaitingBootstrap
			}
			if !canRollback {
				r.stateCache.recordLocalState(nextState, r.storeKey())
			} else {
				rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				rolledBack, rerr := r.rollbackPersistedState(rollbackCtx, id, savedVer, actorUID, controlToken, priorState)
				switch {
				case rerr != nil:
					runtimeLog().Warn("substrate: failed to roll back persisted actor state after failed re-bootstrap",
						"actor", id, "error", rerr)
					// Store still holds nextState; align local cache with store.
					r.stateCache.recordLocalState(nextState, r.storeKey())
				case rolledBack:
					if priorState != nil {
						r.stateCache.recordLocalState(priorState, r.storeKey())
					} else {
						r.stateCache.deleteLocalState(id, actorUID)
					}
				default:
					// Another replica updated or deleted the Secret concurrently;
					// converge local cache without overwriting it with priorState.
					if ferr := r.refreshStateByID(rollbackCtx, id); ferr != nil {
						runtimeLog().Debug("substrate: post-rollback state refresh failed",
							"actor", id, "error", ferr)
					}
				}
			}
		}
		if errors.Is(err, errBootstrapUnauthorized) && substrate.EffectiveBootstrapAuth(r.cfg) == config.SubstrateBootstrapAuthActorJWT {
			return redactBootstrapError(cfg, nonce, controlToken, fmt.Errorf(
				"substrate: volume-only resume re-bootstrap for %s rejected (401); if cluster actor JWT signing keys rotated and retired the key baked into this actor's original template, delete and recreate the agent to use a refreshed template: %w",
				id, err))
		}
		return redactBootstrapError(cfg, nonce, controlToken, err)
	}
	r.stateCache.recordLocalState(nextState, r.storeKey())
	return nil
}

// refreshHubCredentials writes this start's transport OIDC token (when set in
// env) and hub token (pkg/agent wrote it under cfg.HomeDir) into a
// memory-resumed actor over exec stdin — transport-token first so it is
// already in place when sciontool init's credential file watcher observes
// scion-token's atomic rename — and then asks sciontool init to reload via
// SIGUSR2. Because /scion/v1/exec runs as UID 1000 while init runs as PID 1
// (UID 0), a CommandExitError from kill -USR2 1 is expected (EPERM) and logged
// at Debug, whereas transport or auth errors on the signal are logged at Warn.
func (r *SubstrateRuntime) refreshHubCredentials(ctx context.Context, cfg RunConfig, env map[string]string, id string) error {
	token, condition := readCloudRunHubToken(cfg.HomeDir)
	if condition != "" {
		return fmt.Errorf("substrate: refresh credentials for resumed actor %s: %s", id, condition)
	}
	transportToken := env[transportauth.EnvTransportToken]
	if token == "" && transportToken == "" {
		return nil
	}
	if transportToken != "" {
		if _, err := r.ExecWithStdin(ctx, id, substrateTransportTokenWriteCmd(), strings.NewReader(transportToken)); err != nil {
			return fmt.Errorf("substrate: refresh transport token for resumed actor %s: %w", id, err)
		}
	}
	if token != "" {
		if _, err := r.ExecWithStdin(ctx, id, substrateTokenWriteCmd(), strings.NewReader(token)); err != nil {
			return fmt.Errorf("substrate: refresh credentials for resumed actor %s: %w", id, err)
		}
	}
	if _, err := r.Exec(ctx, id, []string{"kill", "-USR2", "1"}); err != nil {
		var exitErr *CommandExitError
		if errors.As(err, &exitErr) {
			runtimeLog().Debug("substrate: reload signal exited non-zero after token refresh; relying on credential file watcher",
				"actor", id, "exit_code", exitErr.Code)
		} else {
			runtimeLog().Warn("substrate: resumed actor's token was refreshed but the reload signal was not delivered",
				"actor", id, "error", err)
		}
	}
	return nil
}

func (r *SubstrateRuntime) hasControlToken(id string) bool {
	_, ok := r.controlTokenFor(id)
	return ok
}

func (r *SubstrateRuntime) stageExecSecrets(id string, secrets map[string]string) (unstage func()) {
	if len(secrets) == 0 {
		return func() {}
	}
	var stageID uint64
	r.stateCache.withLock(func(v *substrateStateView) {
		*v.nextStageID++
		stageID = *v.nextStageID
		byStage := v.stagedExecSecrets[id]
		if byStage == nil {
			byStage = make(map[uint64]map[string]string, 1)
			v.stagedExecSecrets[id] = byStage
		}
		byStage[stageID] = maps.Clone(secrets)
	})
	return func() {
		r.stateCache.withLock(func(v *substrateStateView) {
			byStage := v.stagedExecSecrets[id]
			if byStage == nil {
				return
			}
			delete(byStage, stageID)
			if len(byStage) == 0 {
				delete(v.stagedExecSecrets, id)
			}
		})
	}
}

// mergeSubstrateExecSecrets combines prior and newly staged secret redaction
// candidates without dropping rotated values that share the same "<source>:<key>"
// label: when a key's value changed across an in-place resume, the prior value
// is retained under a deterministic "prior:<key>" (or "prior#N:<key>") entry so
// Exec error redaction hides both initial-boot and rotated secrets.
func mergeSubstrateExecSecrets(prev, next map[string]string) map[string]string {
	merged := make(map[string]string, len(prev)+len(next))
	seenValues := make(map[string]bool, len(prev)+len(next))
	for k, v := range next {
		if v == "" {
			continue
		}
		merged[k] = v
		seenValues[v] = true
	}
	prevKeys := make([]string, 0, len(prev))
	for k := range prev {
		prevKeys = append(prevKeys, k)
	}
	sort.Strings(prevKeys)
	for _, k := range prevKeys {
		v := prev[k]
		if v == "" || seenValues[v] {
			continue
		}
		key := k
		for seq := 1; ; seq++ {
			if _, exists := merged[key]; !exists {
				break
			}
			if seq == 1 {
				key = "prior:" + k
			} else {
				key = fmt.Sprintf("prior#%d:%s", seq, k)
			}
		}
		merged[key] = v
		seenValues[v] = true
	}
	return merged
}

func isGRPCNotFound(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if status.Code(e) == codes.NotFound {
			return true
		}
	}
	return false
}

func (r *SubstrateRuntime) recordedRunIDForUID(uid string) string {
	if uid == "" {
		return ""
	}
	var runID string
	r.stateCache.withLock(func(v *substrateStateView) {
		if rec := v.agentRecords[uid]; rec != nil {
			runID = rec.Labels[api.LabelRunID]
		}
	})
	return runID
}

func (r *SubstrateRuntime) recordedAgentIDForUID(uid string) (string, bool) {
	if uid == "" {
		return "", false
	}
	var agentID string
	var ok bool
	r.stateCache.withLock(func(v *substrateStateView) {
		if rec := v.agentRecords[uid]; rec != nil {
			agentID = rec.Labels[api.LabelAgentID]
			ok = true
		}
	})
	return agentID, ok
}

func sameAgentIDLabel(recorded, want string) bool {
	if recorded == want {
		return true
	}
	if recorded == "" || want == "" {
		return false
	}
	ru, rerr := uuid.Parse(recorded)
	wu, werr := uuid.Parse(want)
	return rerr == nil && werr == nil && ru == wu
}

func (r *SubstrateRuntime) nowNow() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *SubstrateRuntime) sleepWithCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.sleepCtx != nil {
		return r.sleepCtx(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

func (r *SubstrateRuntime) dropRouterActor(atespace, actorName string) {
	if r.router != nil {
		r.router.DropActor(atespace, actorName)
	}
}
