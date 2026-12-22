/*
Copyright 2025 The Scion Authors.
*/

// Package handlers provides hook handler implementations.
//
// Design references in this package (section N, Dn) are to
// .design/hosted/usage-telemetry.md (ptone/scion#2053).
package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentinfolock"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

// agentInfoMaxBytes bounds readAgentInfoMap's read. A legitimate
// agent-info.json is a small, flat JSON object; 1 MiB is generous headroom
// with no legitimate case anywhere near it — see readAgentInfoMap's own
// doc comment for why an unbounded read here is unsafe.
const agentInfoMaxBytes = 1 << 20

// StatusHandler manages agent status in a JSON file.
//
// Every write is a read-modify-write of the whole file. h.mu orders writes
// inside one process; the agent-info lock (pkg/agentinfolock) orders them
// across processes: init (PID 1), each `sciontool hook` and `sciontool
// status`, and the host broker on bind-mount runtimes (#4681).
type StatusHandler struct {
	// StatusPath is the path to the agent-info.json file.
	StatusPath string

	// InitRunID is the per-run readiness nonce created by `sciontool init`
	// (/tmp/scion-init-run). When non-empty, every write that records a
	// non-empty Activity stamps initRunId in agent-info.json so the Hub's
	// heartbeat merge can distinguish this init run's activity from a stale
	// pre-suspend file (ptone/scion#10319).
	InitRunID string

	// OwnerUID and OwnerGID, when OwnerUID > 0 and the process is running
	// as root (euid == 0), set the ownership of agent-info.json (via
	// fd-based fchown on the temp file before rename) and its sibling lock
	// file. When OwnerUID <= 0 or the process is non-root, files keep the
	// process's own ownership and no fchown is attempted.
	OwnerUID int
	OwnerGID int

	// lockOpts tunes the agent-info lock. Tests shorten the wait.
	lockOpts agentinfolock.Options

	mu sync.Mutex
}

// update runs one locked read-modify-write: it reads the map, lets mutate
// change it, and writes it back unless mutate returns false. mutate runs
// with h.mu held, which is not re-entrant, so it must not call any locking
// method of h (that deadlocks) or start another update of the same file
// (that waits out the lock wait and then writes unlocked).
func (h *StatusHandler) update(mutate func(info map[string]interface{}) bool) error {
	return h.updateWithOptions(false, mutate)
}

func (h *StatusHandler) updateWithMessage(mutate func(info map[string]interface{}) bool) error {
	return h.updateWithOptions(true, mutate)
}

// statusGeteuid and statusFchown are os.Geteuid and syscall.Fchown as package
// vars so unit tests can exercise the root-owned write path without needing
// real CAP_CHOWN. Production code always leaves them at their defaults.
var (
	statusGeteuid = os.Geteuid
	statusFchown  = syscall.Fchown
)

// SetStatusChownForTest replaces the effective-UID and fd-chown hooks used by
// StatusHandler and returns a restore function. For tests only.
func SetStatusChownForTest(geteuid func() int, fchown func(fd, uid, gid int) error) (restore func()) {
	prevEuid, prevChown := statusGeteuid, statusFchown
	if geteuid != nil {
		statusGeteuid = geteuid
	}
	if fchown != nil {
		statusFchown = fchown
	}
	return func() {
		statusGeteuid, statusFchown = prevEuid, prevChown
	}
}

// targetOwner returns the uid:gid that StatusHandler should fchown onto newly
// written agent-info.json and its sibling lock file. Ownership transfer only
// runs when OwnerUID > 0 and the process is root (euid == 0); non-root callers
// and zero OwnerUID return (0, 0) so no fchown is attempted.
func (h *StatusHandler) targetOwner() (int, int) {
	if h.OwnerUID > 0 && statusGeteuid() == 0 {
		return h.OwnerUID, h.OwnerGID
	}
	return 0, 0
}

func (h *StatusHandler) updateWithOptions(explicitMessage bool, mutate func(info map[string]interface{}) bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	opts := h.lockOpts
	// The workload owns $HOME: refuse a symlink anywhere in the lock
	// file's path, as readAgentInfoMap and writeAgentInfoLocked do.
	opts.NoFollowParent = true
	opts.OwnerUID, opts.OwnerGID = h.targetOwner()
	if opts.Logf == nil {
		opts.Logf = log.Debug
	}
	if opts.Warnf == nil {
		opts.Warnf = log.Warn
	}
	return agentinfolock.Update(h.StatusPath, opts, func() error {
		info := h.readAgentInfoMap()
		prevPhase, _ := info["phase"].(string)
		prevActivity, _ := info["activity"].(string)
		prevMessage := detailMessage(info)
		if !mutate(info) {
			return nil
		}
		if !explicitMessage {
			dropStaleDetailMessage(info, prevPhase, prevActivity, prevMessage)
		}
		stampActivitySince(info, prevActivity, time.Now())
		stampInitRunID(info, h.InitRunID)
		return h.writeAgentInfoLocked(info)
	})
}

// detailMessage returns info's detail.message, or "".
func detailMessage(info map[string]interface{}) string {
	detail, _ := info["detail"].(map[string]interface{})
	message, _ := detail["message"].(string)
	return message
}

// dropStaleDetailMessage removes detail.message when a write carrying no new
// message transitions activity or moves into starting/running, so stale
// refusal/error text never survives a start, resume, or activity change
// (ptone/scion#11061). Same-activity writes (for example a second tool call
// while executing) leave detail.message untouched, and AUTH_LOST: notices are
// preserved across same-run activity transitions so the broker heartbeat can
// relay them to the Hub until AUTH_RESET or a new start/resume clears them.
func dropStaleDetailMessage(info map[string]interface{}, prevPhase, prevActivity, prevMessage string) {
	if prevMessage == "" || detailMessage(info) != prevMessage {
		return
	}
	currPhase, _ := info["phase"].(string)
	currActivity, _ := info["activity"].(string)
	if currPhase != prevPhase && (currPhase == string(state.PhaseStarting) || currPhase == string(state.PhaseRunning)) {
		applyMessage(info, "")
		return
	}
	if currActivity != prevActivity && !strings.HasPrefix(prevMessage, "AUTH_LOST:") {
		applyMessage(info, "")
	}
}

// activitySinceKey is the agent-info.json field that records when the
// current activity began (RFC 3339, UTC). The liveness sampler reads it
// (ptone/scion#7855): a process the harness started after a tool call
// began is that tool call's process, and the tool-call stall suppression
// is capped by the time since then.
const activitySinceKey = "activitySince"

// initRunIDKey is the agent-info.json field carrying sciontool init's per-run
// nonce alongside Activity (ptone/scion#10319).
const initRunIDKey = "initRunId"

// primarySessionIDKey is the agent-info.json field recording the primary
// harness session's session_id for the current run. Short auxiliary sessions
// (for example Claude Code helper sessions during startup) carry a different
// session_id; their SessionEnd must not mark the live agent stopped
// (ptone/scion#10502).
const primarySessionIDKey = "primarySessionId"

// stampInitRunID records initRunID in agent-info.json whenever a non-empty
// activity is present and initRunID is configured, and removes it when
// activity is cleared.
func stampInitRunID(info map[string]interface{}, initRunID string) {
	after, _ := info["activity"].(string)
	if after == "" {
		delete(info, initRunIDKey)
		return
	}
	if initRunID != "" {
		info[initRunIDKey] = initRunID
	}
}

// stampActivitySince sets activitySinceKey to now when the write changed the
// activity from before, or set an activity on a record that has no stamp
// yet; it removes the stamp when the write removed the activity. A write
// that keeps the activity (a second tool-start while executing, a message
// or phase-only write) keeps the stamp. Every write goes through update, so
// this is the one place the stamp is kept.
func stampActivitySince(info map[string]interface{}, before string, now time.Time) {
	after, _ := info["activity"].(string)
	switch {
	case after == "":
		delete(info, activitySinceKey)
	case after != before:
		info[activitySinceKey] = now.UTC().Format(time.RFC3339Nano)
	default:
		if _, ok := info[activitySinceKey].(string); !ok {
			info[activitySinceKey] = now.UTC().Format(time.RFC3339Nano)
		}
	}
}

// NewStatusHandler creates a new status handler.
func NewStatusHandler() *StatusHandler {
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/scion"
	}
	return &StatusHandler{
		StatusPath: filepath.Join(home, "agent-info.json"),
	}
}

// activitySourceKey is the agent-info.json field that records which path set
// the current activity. The Notification path writes it with the value
// activitySourceNotification, the release of a sub-agent-held wait on the
// last owner's SubagentStop writes activitySourceSubagentEnd, and the release
// of a notification-set wait by a clear or compact session-start writes
// activitySourceSessionRestart; every other activity or phase write removes
// it.
// That lets tool-end and agent-end clear a waiting_for_input that a harness
// prompt (permission or elicitation dialog) set, once the prompt is answered,
// while a waiting_for_input the agent set itself (sciontool status ask_user)
// stays sticky. The ask_user command usually runs inside a harness shell
// tool, so a tool-end follows it at once and must not clear it.
const activitySourceKey = "activitySource"

// activitySourceNotification marks an activity set by a Notification event.
const activitySourceNotification = "notification"

// ActivitySourceAskUser marks a waiting_for_input activity set explicitly by
// the agent via `sciontool status ask_user` (including the legacy
// `sciontool hook ask_user` and `scion message --decisions-file` paths).
// Unlike unmarked waiting_for_input (Claude ExitPlanMode/AskUserQuestion), an
// ask-user wait survives tool-start within the same turn and clears on a
// subsequent turn (after a parent EventAgentEnd sets askUserTurnEndedKey).
const ActivitySourceAskUser = "ask-user"

// askUserTurnEndedKey is the agent-info.json boolean field set on a parent
// EventAgentEnd while an ask-user waiting_for_input is active. Once set, the
// next turn's parent tool-start, model-start, or agent-end clears the wait.
// Every write that removes activitySourceKey also removes this field.
const askUserTurnEndedKey = "askUserTurnEnded"

// activitySourceSubagentEnd marks the working activity written when the last
// owner's SubagentStop released a sub-agent-held wait. Only the HubHandler
// reads it, to report that release (see HubHandler.Handle); every other
// reader of activitySourceKey checks it only next to waiting_for_input.
const activitySourceSubagentEnd = "subagent-end"

// activitySourceSessionRestart marks the working activity written when a
// session-start that restarts the session in place (clear, compact) released
// a notification-set wait. Like activitySourceSubagentEnd, only the
// HubHandler reads it, to report that release (see HubHandler.Handle).
const activitySourceSessionRestart = "session-restart"

// activitySourceModelStartUnchanged marks a thinking activity when
// EventModelStart ran while local activity was already thinking (for example
// PostToolUse followed immediately by PreInvocation). Only HubHandler reads
// it, to skip sending a redundant thinking POST to the Hub.
const activitySourceModelStartUnchanged = "model-start-unchanged"

// notificationWaitAgentsKey is the agent-info.json field that lists the
// sub-agents (by agent_id) whose question holds a notification-set
// waiting_for_input. It exists only next to the activitySource marker: every
// write that is not a notification write removes both. While the list is not
// empty, a sub-agent event clears only its own entry, and the wait stays until
// the last listed sub-agent's question is answered or that sub-agent ends
// (its SubagentStop then clears the wait to working, or, when the parent's
// own wait is recorded in parentWaitKey, leaves that wait). A sibling
// sub-agent and the parent's own tool activity leave it in place: the
// parent's tool-start, its tool-end (for example its Agent tool returning for
// another sub-agent) and its Stop. A background sub-agent keeps running after
// the parent's turn ends, so its question outlives the parent's Stop. A wait
// with no list behaves as before: any tool-start, tool-end or agent-end
// clears it. The parent's Stop also drops the list when it reports that no
// background work is in flight (see reportsNoBackgroundWork).
//
// What still clears a listed wait: the parent's next prompt (Claude Code
// takes a prompt only when no question dialog is open), session start (any
// source: a clear or compact releases the wait too, but keeps a recorded
// parent question as an agent-set wait, see
// releaseNotificationWaitOnRestart), any phase write, and any explicit status
// write (sciontool status). That is the bound for an owner that never sends an
// end event. The accepted cost: inside a running turn, such a stale owner
// keeps waiting_for_input through the parent's tool activity until the next
// prompt, session start or status write.
//
// Every add, remove and clear of the list is part of one locked update of
// agent-info.json (see update), so hook processes that fire at the same
// moment do not lose each other's changes. Only when the lock cannot be
// used (its wait timed out, or the lock file is unusable) does an update run
// unlocked, and then a change can be lost. The effect is bounded. A lost
// entry lets that question be cleared early, as any tool-end did before. A
// lost removal can hold the wait longer than before: until the stale owner's
// SubagentStop, or at the latest the bound above.
const notificationWaitAgentsKey = "notificationWaitAgents"

// parentWaitKey is the agent-info.json field that records that the parent
// agent's own wait is open inside a wait that sub-agents hold. It exists only
// next to a non-empty notificationWaitAgentsKey list, and every write that
// removes the list removes it too. Its value is the kind of the parent's wait:
//
//   - parentWaitNotification: the parent's own Notification (for example a
//     permission prompt) is open.
//   - parentWaitAgent: the parent's own AskUserQuestion or ExitPlanMode,
//     or a wait the agent set itself (sciontool status ask_user) before a
//     sub-agent asked, is open. A later parent Notification never changes it to
//     parentWaitNotification, as a Notification leaves an agent-set wait
//     alone.
//
// The parent's wait is cleared by the same parent events that would clear
// it if no sub-agent held the wait: the parent's tool-start clears either
// kind, and its tool-end and agent-end clear only parentWaitNotification.
// The owners are cleared by their own events, as described at
// notificationWaitAgentsKey. The activity stays waiting_for_input while
// either is left. When the last owner goes and the parent's wait is still
// open, the info becomes the parent's wait alone (see restoreParentWait)
// instead of working. The next prompt, session start, phase write and status
// write clear it with the owner list. A clear or compact removes it with the
// owner list but keeps a parentWaitAgent question as an agent-set wait: an
// in-place restart does not answer it (see releaseNotificationWaitOnRestart).
const parentWaitKey = "parentWait"

const (
	parentWaitNotification = "notification"
	parentWaitAgent        = "agent"
	parentWaitAskUser      = "ask-user"
)

// isParentAgentWait reports whether kind is a parent wait set by the agent or
// its Claude ask tools (as opposed to a harness Notification).
func isParentAgentWait(kind string) bool {
	return kind == parentWaitAgent || kind == parentWaitAskUser
}

// maxNotificationWaitAgents caps notificationWaitAgentsKey. Past the cap, a
// sub-agent's question still sets the wait but its agent_id is not recorded.
const maxNotificationWaitAgents = 64

// isStickyActivity returns true if the given activity is a "sticky" value that
// should resist being overwritten by normal event-driven updates.
// idle (agent-reported, `sciontool status idle`) is handled exactly like
// blocked: wherever the comments in this file and hub.go list blocked as
// kept or held, idle is too, and the same new-work events (isNewWorkEvent)
// clear it.
func isStickyActivity(activity string) bool {
	return state.Activity(activity).IsSticky()
}

// eventResult holds the result of mapping an event to phase/activity.
type eventResult struct {
	phase    state.Phase
	activity state.Activity
	isPhase  bool // true if this is a phase-level change
}

// Handle processes an event and updates the agent status.
func (h *StatusHandler) Handle(event *hooks.Event) error {
	// A sub-agent that ends no longer holds a question open. Its entry is
	// removed from the notification wait's owner list. When it was the last
	// owner, the wait is cleared to working, or it becomes the parent's own
	// wait when one is recorded (see restoreParentWait). A background
	// sub-agent's SubagentStop can come after the parent's turn has ended,
	// with no parent tool-end left to clear the wait.
	if isSubagentStop(event) {
		return h.releaseNotificationWaitOwner(subagentID(event))
	}

	// An Antigravity sub-agent's session-start, model and tool events are
	// activity inside the parent's turn, not the parent's own. They never
	// overwrite the parent's activity, toolName or session attribution,
	// sticky or not. A sub-agent's progress still answers its own open
	// question, so session-start, tool-start and tool-end release its wait
	// ownership (its ask_question tool-start is excluded: it takes the wait,
	// below).
	if isPassiveAntigravitySubagentEvent(event) {
		switch event.Name {
		case hooks.EventModelStart, hooks.EventModelEnd:
			return nil
		}
		return h.releaseNotificationWaitOwner(subagentID(event))
	}

	// The parent's turn ended on an error the harness reported: the harness
	// is alive at its prompt but the turn failed (see setHarnessFailure).
	if isTurnEndError(event) {
		act, reason := turnEndError(event)
		return h.setHarnessFailure(act, reason, parentWorkSessionID(event))
	}

	result := eventToPhaseActivity(event)
	if result == nil {
		return nil // Event doesn't trigger a state change
	}

	// Phase-level changes (pre-start, post-start, pre-stop, session-end)
	if result.isPhase {
		if event.Name == hooks.EventSessionEnd {
			return h.handleSessionEnd(event, result.phase, result.activity)
		}
		return h.UpdatePhase(result.phase, result.activity, "")
	}

	// A sub-agent's new-work or tool-start event is activity inside the
	// parent's session, not the parent resuming. It follows the tool-end and
	// agent-end rule: a status the parent agent set and still holds (for
	// example an ask_user waiting_for_input, or completed) stays in place.
	if isHeldSubagentEvent(event) {
		return h.updateActivityIfNotSticky(result.activity, event.Data.ToolName, clearNotificationWaiting, subagentID(event), "")
	}

	// An Antigravity parent's first PreInvocation of a turn (invocationNum 0)
	// is its only new-work hook: it has no prompt-submit or agent-start. It
	// clears every sticky activity like those events. Mid-turn invocations
	// (invocationNum >= 1) keep the clearModelStart rule below.
	if IsTurnStartModelStart(event) {
		return h.handleNewWorkEvent(event, result.activity)
	}

	// A session-start that restarts the session inside the running harness
	// (clear, compact) is not new work. It releases only a notification-set
	// wait, which keeps the stale-owner bound for that wait; every other
	// activity is kept. If a primary session was already confirmed by real
	// work, it also rolls over primarySessionId to the restarted session.
	if isInPlaceSessionStart(event) {
		return h.releaseNotificationWaitOnRestart(event.Data.SessionID)
	}

	// New work events (prompt-submit, agent-start, and a session-start of a
	// new session): always update activity unconditionally — clears any
	// sticky state. For a promptless start (SCION_INITIAL_TASK != "1"), a
	// session-start while still initializing leaves initializing in place so
	// sciontool init's readiness watcher transitions it to idle once
	// readiness settles.
	//
	// SessionStart itself does NOT confirm primarySessionId because auxiliary
	// startup sessions fire SessionStart(startup)/SessionEnd(other) in
	// arbitrary order relative to the primary session. PromptSubmit and
	// AgentStart represent real parent work and do confirm primarySessionId.
	if isNewWorkEvent(event.Name) {
		if event.Name == hooks.EventSessionStart && !hasInitialTask() {
			return h.updateSessionStartWithoutInitialTask(result.activity)
		}
		return h.handleNewWorkEvent(event, result.activity)
	}

	workSessionID := parentWorkSessionID(event)

	// Tool-start events require special handling for sticky states.
	if event.Name == hooks.EventToolStart {
		// Harness user-wait tools (Claude ExitPlanMode/AskUserQuestion,
		// Antigravity ask_question) set waiting_for_input (sticky).
		if isUserWaitTool(event) {
			// A sub-agent's question is a harness prompt inside the
			// parent's session, not a status the parent set. Record it as
			// notification-set and owned by the sub-agent, so the
			// sub-agent's own tool-end (the user answered) clears it.
			// blocked, completed, limits_exceeded and crashed are kept,
			// with no owner recorded (see setWaitingFromNotificationFor).
			if isSubagentEvent(event) {
				return h.setWaitingFromNotificationFor(subagentID(event))
			}
			return h.setParentQuestionWaitForSession(workSessionID)
		}

		// Tool-start clears waiting_for_input of either kind (the user has
		// responded) and keeps every other held status: completed (tools may
		// fire after task_completed as wrap-up), blocked, limits_exceeded and
		// crashed. A wait that sub-agents hold is kept: the parent can run
		// tools while a background sub-agent's question is open. The
		// HubHandler reports executing only when this write happened, so the
		// Hub and the local status agree.
		return h.updateActivityIfNotSticky(result.activity, event.Data.ToolName, clearAnyWaiting, "", workSessionID)
	}

	// Notification event: set waiting_for_input directly (sticky), marked as
	// set by a notification so tool-end or agent-end can clear it. A
	// sub-agent's Notification is owned by that sub-agent. A Notification
	// never replaces limits_exceeded or crashed (see
	// setWaitingFromNotificationFor).
	if event.Name == hooks.EventNotification {
		return h.setWaitingFromNotificationForSession(subagentID(event), workSessionID)
	}

	// Tool-end and agent-end: the harness prompt that a Notification reported
	// has been answered (the tool ran) or the turn is over (no prompt of the
	// parent's can be open at turn end), so a notification-set
	// waiting_for_input is cleared.
	// Every other sticky activity, including an agent-set waiting_for_input,
	// is kept. A wait that sub-agents hold is cleared only by their own
	// events: the parent's agent-end keeps it, since a background sub-agent
	// can still be asking after the parent's turn is over, unless the
	// parent's Stop reports that no background work is in flight (see
	// reportsNoBackgroundWork).
	if reportsNoBackgroundWork(event) {
		return h.endTurnWithNoBackgroundWork(result.activity, workSessionID)
	}
	if event.Name == hooks.EventAgentEnd && !isSubagentEvent(event) {
		return h.updateActivityIfNotSticky(result.activity, "", clearAgentEnd, "", workSessionID)
	}
	if event.Name == hooks.EventToolEnd || event.Name == hooks.EventAgentEnd {
		return h.updateActivityIfNotSticky(result.activity, "", clearNotificationWaiting, subagentID(event), workSessionID)
	}

	// model-start and an error-free model-end are turn progress: the
	// harness reached the model, so a harness_error is cleared (see
	// clearHarnessError). Parent model-start also clears a turn-ended
	// ask-user wait (e.g. Antigravity PreInvocation on turn 2); model-end
	// is intentionally excluded because minimal-hook harnesses such as pi
	// do not pin its ordering against agent-end.
	if isHarnessProgressEvent(event) {
		// An Antigravity PostInvocation fires after every step of a turn,
		// just before the next PreInvocation. It still clears a failure, but
		// leaves a mid-turn thinking/executing in place so the status does
		// not flash working; the turn's Stop owns that transition.
		if event.Name == hooks.EventModelEnd && event.Dialect == "antigravity" {
			return h.updateActivityKeepingMidTurn(result.activity, clearHarnessError, workSessionID)
		}
		clearRule := clearHarnessError
		if event.Name == hooks.EventModelStart {
			clearRule = clearModelStart
		}
		return h.updateActivityIfNotSticky(result.activity, "", clearRule, "", workSessionID)
	}

	// All other events: update activity only if current activity is not
	// sticky.
	return h.updateActivityIfNotSticky(result.activity, "", clearNone, "", workSessionID)
}

// isHarnessProgressEvent reports whether event is the parent's model-start,
// or its model-end with no error that is not uncounted
// (isProgressModelEnd). Minimal-hook harnesses such as pi emit no
// prompt-submit, agent-start or model-start on a later turn, so their
// model-end (one per completed model step) is what shows a follow-up turn
// reached the model.
func isHarnessProgressEvent(event *hooks.Event) bool {
	if isSubagentEvent(event) {
		return false
	}
	switch event.Name {
	case hooks.EventModelStart:
		return true
	case hooks.EventModelEnd:
		return isProgressModelEnd(event)
	}
	return false
}

// setHarnessFailure records that the harness reported a turn-ending error:
// activity harness_error or quota_exhausted with reason in detail.message. It
// replaces every activity except completed (the agent finished its task before
// the turn failed) and the terminal limits_exceeded and crashed. Like
// SetHarnessFailureIf, it writes only while the phase is running (or not
// recorded): a turn error reported while the agent stops or after it stopped
// is not a live harness at its prompt. It is one locked update.
func (h *StatusHandler) setHarnessFailure(activity state.Activity, reason, sessionID string) error {
	if !isHarnessFailureActivity(activity) {
		activity = state.ActivityHarnessError
	}
	return h.updateWithMessage(func(info map[string]interface{}) bool {
		if phase := stringField(info, "phase"); phase != "" && phase != string(state.PhaseRunning) {
			return false
		}
		current := state.Activity(stringField(info, "activity"))
		if current == state.ActivityCompleted || current.IsTerminal() {
			return false
		}
		recordPrimarySessionID(info, sessionID, false)
		applyActivity(info, activity, "")
		applyMessage(info, reason)
		return true
	})
}

// stringField returns info[key] when it is a string, or "".
func stringField(info map[string]interface{}, key string) string {
	v, _ := info[key].(string)
	return v
}

// setWaitingFromNotificationFor sets waiting_for_input, marks it as set by a
// Notification event and, when owner (a sub-agent's agent_id) is not empty,
// adds owner to the wait's owner list. The parent's own Notification (owner
// empty) leaves a waiting_for_input the agent set itself unchanged: a
// harness prompt must not turn it into a notification-set wait that the
// prompt's answer would then clear. A sub-agent's question on such a wait
// records the sub-agent as its owner and keeps the agent's own wait as
// parentWaitAgent, the shape the parent's question takes when it comes
// after the sub-agent's (see setParentQuestionWait). The parent's next
// tool-start then clears only the parent's part, and the sub-agent's wait
// lasts until its own event; the last owner's leaves the agent-set wait
// again (see restoreParentWait). A sub-agent's question (owner not empty)
// also leaves blocked, completed, limits_exceeded and crashed unchanged and
// records no owner (see isHeldNonWaitingActivity). The parent's own Notification (owner empty)
// leaves the terminal statuses limits_exceeded and crashed unchanged: a
// notification is informational and must not clear how the agent ended. It
// still replaces blocked and completed, since for some harnesses (for
// example opencode and muse-code) the Notification is the question that
// asks the user. The parent's own Notification during a wait that sub-agents
// hold records the parent's wait in parentWaitKey, so the wait outlives the
// last owner. The check and the write are one locked update, as is the
// owner list change.
func (h *StatusHandler) setWaitingFromNotificationFor(owner string) error {
	return h.setWaitingFromNotificationForSession(owner, "")
}

func (h *StatusHandler) setWaitingFromNotificationForSession(owner, sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		askUser := isAskUserWaiting(info)
		agentSet := isAgentSetWaiting(info)
		if agentSet && owner == "" {
			return false
		}
		current, _ := info["activity"].(string)
		if owner != "" && isHeldNonWaitingActivity(current) {
			return false
		}
		if state.Activity(current).IsTerminal() {
			return false
		}

		var owners []string
		parent := ""
		if isNotificationWaiting(info) {
			owners = notificationWaitOwners(info)
			parent = parentWaitOf(info)
		}
		if owner != "" && !slices.Contains(owners, owner) && len(owners) < maxNotificationWaitAgents {
			owners = append(owners, owner)
		}
		if owner == "" && len(owners) > 0 && !isParentAgentWait(parent) {
			parent = parentWaitNotification
		}
		if askUser {
			parent = parentWaitAskUser
		} else if agentSet {
			parent = parentWaitAgent
		}

		if owner == "" {
			recordPrimarySessionID(info, sessionID, false)
		}
		info["activity"] = string(state.ActivityWaitingForInput)
		info[activitySourceKey] = activitySourceNotification
		setNotificationWaitOwners(info, owners)
		setParentWait(info, parent, owners)
		if parent != parentWaitAskUser {
			delete(info, askUserTurnEndedKey)
		}
		delete(info, "toolName")
		delete(info, "status")
		delete(info, "sessionStatus")
		return true
	})
}

// setParentQuestionWait sets the waiting_for_input of the parent's own
// AskUserQuestion or ExitPlanMode. During a wait that sub-agents hold, it
// keeps the notification marker and the owner list and records the parent's
// wait as parentWaitAgent, so a later owner's event still matches its entry
// and the last owner's leaves the parent's agent-set wait. Otherwise it
// writes an agent-set wait as UpdateActivity does, replacing any activity
// except the terminal statuses limits_exceeded and crashed: a question the
// agent asks after it ended must not clear how it ended, as with the
// parent's own Notification (see setWaitingFromNotificationFor). blocked
// and completed are still replaced, since the agent really is asking. It is
// one locked update.
func (h *StatusHandler) setParentQuestionWait() error {
	return h.setParentQuestionWaitForSession("")
}

func (h *StatusHandler) setParentQuestionWaitForSession(sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		current, _ := info["activity"].(string)
		if state.Activity(current).IsTerminal() {
			return false
		}
		recordPrimarySessionID(info, sessionID, false)
		if isNotificationWaiting(info) && len(notificationWaitOwners(info)) > 0 {
			info[parentWaitKey] = parentWaitAgent
			delete(info, askUserTurnEndedKey)
			delete(info, "toolName")
			delete(info, "status")
			delete(info, "sessionStatus")
			return true
		}
		applyActivity(info, state.ActivityWaitingForInput, "")
		return true
	})
}

// endTurnWithNoBackgroundWork handles the parent's Stop when it reports that
// no background work is in flight (see reportsNoBackgroundWork). No
// sub-agent can still be running, so the owners of a sub-agent-held wait are
// stale: the owner list is dropped (the parent's own wait, if recorded, is
// restored) and the Stop then follows the rule for a wait with no owners. It
// is one locked update.
func (h *StatusHandler) endTurnWithNoBackgroundWork(activity state.Activity, sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		dropped := false
		if isNotificationWaiting(info) && len(notificationWaitOwners(info)) > 0 {
			restoreParentWait(info)
			dropped = true
		}
		if blocks, released := stickyBlocksUpdate(info, clearAgentEnd, ""); blocks {
			return dropped || released
		}
		recordPrimarySessionID(info, sessionID, false)
		applyActivity(info, activity, "")
		return true
	})
}

// reportsNoBackgroundWork reports whether event is a parent Stop that
// explicitly reports no background work is in flight:
//   - claude: background_tasks is present and an empty array (running, pending
//     or backgrounded tasks, sub-agents included).
//   - antigravity: fullyIdle is present and true (no background commands or
//     subagents remain active).
//
// A missing field (older versions and other dialects), a wrong type, or a
// non-idle value keeps the behaviour that infers running sub-agents from their
// start and end events. A sub-agent's own Stop is never used.
func reportsNoBackgroundWork(event *hooks.Event) bool {
	if event.Name != hooks.EventAgentEnd || isSubagentEvent(event) {
		return false
	}
	switch event.Dialect {
	case "claude":
		tasks, ok := event.Data.Raw["background_tasks"].([]interface{})
		return ok && len(tasks) == 0
	case "antigravity":
		fullyIdle, ok := event.Data.Raw["fullyIdle"].(bool)
		return ok && fullyIdle
	default:
		return false
	}
}

// releaseNotificationWaitOwner removes owner from the owner list of a
// notification-set waiting_for_input. When owner was the last entry and the
// parent's own wait is recorded, the info becomes that wait (see
// restoreParentWait). Otherwise the last entry's release clears the wait to
// working, marked with activitySourceSubagentEnd so the HubHandler reports
// it. Nothing is written when owner is not listed. It is one locked update.
func (h *StatusHandler) releaseNotificationWaitOwner(owner string) error {
	return h.update(func(info map[string]interface{}) bool {
		if !isNotificationWaiting(info) {
			return false
		}
		remaining, removed := removeString(notificationWaitOwners(info), owner)
		if !removed {
			return false
		}
		if len(remaining) == 0 {
			if restoreParentWait(info) {
				return true
			}
			applyActivity(info, state.ActivityWorking, "")
			info[activitySourceKey] = activitySourceSubagentEnd
			return true
		}
		setNotificationWaitOwners(info, remaining)
		return true
	})
}

// releaseNotificationWaitOnRestart handles a session-start that restarts the
// session in place (clear, compact). A notification-set waiting_for_input,
// with or without an owner list, is released to working (which removes the
// owner list) and marked with activitySourceSessionRestart so the HubHandler
// reports it. When that wait also records the parent's own question
// (parentWaitAgent), the restart does not answer that question: the owner
// list, the notification marker and parentWait are removed (stale owners are
// still released, as for every source) and the parent's agent-set
// waiting_for_input is kept, with no session-restart marker, so nothing is
// reported. Everything else is kept and nothing is written: an agent-set
// wait, blocked, completed, limits_exceeded, crashed, initializing (a restart
// during init says nothing about readiness) and any non-sticky activity. It
// is one locked update.
func (h *StatusHandler) releaseNotificationWaitOnRestart(sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		// Only roll over primarySessionId if a primary session was already
		// confirmed by real work; an in-place restart before any work leaves
		// agent-info.json untouched when no notification wait is open.
		updatedSession := false
		if stringField(info, primarySessionIDKey) != "" {
			updatedSession = recordPrimarySessionID(info, sessionID, true)
		}
		if !isNotificationWaiting(info) {
			return updatedSession
		}
		if isParentAgentWait(parentWaitOf(info)) {
			restoreParentWait(info)
			return true
		}
		applyActivity(info, state.ActivityWorking, "")
		info[activitySourceKey] = activitySourceSessionRestart
		return true
	})
}

// isInPlaceSessionStart reports whether event is a session-start that
// restarts the session inside the running harness (source clear, compact or
// reload, see hooks.ClassifySessionStart).
func isInPlaceSessionStart(event *hooks.Event) bool {
	return event.Name == hooks.EventSessionStart && hooks.ClassifySessionStart(event.Data.Source) == hooks.SessionInPlace
}

// isInPlaceSessionEnd reports whether event is a session-end whose reason
// indicates an in-place session restart (clear, compact, reload) rather than
// the harness exiting. Claude Code fires SessionEnd(reason="clear") right
// before SessionStart(source="clear") while the harness stays alive.
func isInPlaceSessionEnd(event *hooks.Event) bool {
	if event.Name != hooks.EventSessionEnd {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(event.Data.Reason)) {
	case "clear", "compact", "reload":
		return true
	}
	return false
}

// parentWorkSessionID returns event's session_id when event represents real
// work in the parent session (not a sub-agent event, not session-start, not
// session-end, and not a Scion lifecycle event). Only real parent work
// confirms primarySessionId, so auxiliary startup sessions that emit
// SessionStart(startup)/SessionEnd(other) in any order relative to the
// primary session never become primary (ptone/scion#10502).
func parentWorkSessionID(event *hooks.Event) string {
	if event == nil || event.Data.SessionID == "" || isSubagentEvent(event) {
		return ""
	}
	switch event.Name {
	case hooks.EventSessionStart, hooks.EventSessionEnd,
		hooks.EventPreStart, hooks.EventPostStart, hooks.EventPreStop,
		hooks.EventSubagentEnd:
		return ""
	}
	return event.Data.SessionID
}

// isNonPrimarySessionEnd reports whether a session-end event belongs to a
// non-primary session and must not transition the agent to PhaseStopped:
//   - an in-place session restart (reason clear, compact, or reload);
//   - a sub-agent event (agent_id != "" && agent_id != session_id);
//   - an event carrying a non-empty session_id when no primary session has
//     been confirmed by real work yet, or when session_id differs from the
//     confirmed primarySessionId.
//
// An event with no session_id (such as sciontool init's RunSessionEnd
// lifecycle hook, or harnesses that do not report session_id) is never
// rejected by the primary-session check.
func isNonPrimarySessionEnd(event *hooks.Event, info map[string]interface{}) bool {
	if event.Name != hooks.EventSessionEnd {
		return false
	}
	if isInPlaceSessionEnd(event) || isSubagentEvent(event) {
		return true
	}
	if event.Data.SessionID == "" {
		return false
	}
	primary := stringField(info, primarySessionIDKey)
	return primary == "" || event.Data.SessionID != primary
}

// recordPrimarySessionID stores sessionID in info[primarySessionIDKey] when
// sessionID is non-empty and either overwrite is true (in-place session
// restart such as clear/compact) or no primary session ID is recorded yet.
// It returns true when info was modified.
func recordPrimarySessionID(info map[string]interface{}, sessionID string, overwrite bool) bool {
	if sessionID == "" {
		return false
	}
	current := stringField(info, primarySessionIDKey)
	if current == sessionID || (current != "" && !overwrite) {
		return false
	}
	info[primarySessionIDKey] = sessionID
	return true
}

// handleSessionEnd transitions the agent to PhaseStopped only when event
// belongs to the confirmed primary session (or carries no session_id, such as
// sciontool init's shutdown lifecycle hook). Non-primary SessionEnd events
// leave agent-info.json untouched.
func (h *StatusHandler) handleSessionEnd(event *hooks.Event, phase state.Phase, activity state.Activity) error {
	return h.update(func(info map[string]interface{}) bool {
		if isNonPrimarySessionEnd(event, info) {
			return false
		}
		info["phase"] = string(phase)
		delete(info, primarySessionIDKey)
		applyActivity(info, activity, "")
		return true
	})
}

// handleNewWorkEvent handles a parent new-work event (prompt-submit,
// agent-start, or new session-start), recording primarySessionId for real
// work events (prompt-submit / agent-start, not session-start), restoring
// phase from stopped to running on session-start, and updating activity
// unconditionally.
func (h *StatusHandler) handleNewWorkEvent(event *hooks.Event, activity state.Activity) error {
	workSessionID := parentWorkSessionID(event)
	return h.update(func(info map[string]interface{}) bool {
		prev, _ := info["activity"].(string)
		recordPrimarySessionID(info, workSessionID, false)
		if event.Name == hooks.EventSessionStart && stringField(info, "phase") == string(state.PhaseStopped) {
			info["phase"] = string(state.PhaseRunning)
		}
		applyActivity(info, activity, "")
		if event.Name == hooks.EventModelStart && activity == state.ActivityThinking && prev == string(state.ActivityThinking) {
			info[activitySourceKey] = activitySourceModelStartUnchanged
		}
		return true
	})
}

// isHeldNonWaitingActivity reports whether activity is a held status other
// than waiting_for_input: blocked, completed, limits_exceeded or crashed. A
// sub-agent's question must not replace it, the same statuses a parent
// tool-start keeps.
func isHeldNonWaitingActivity(activity string) bool {
	return isStickyActivity(activity) && activity != string(state.ActivityWaitingForInput)
}

// isNotificationWaiting reports whether info holds a waiting_for_input that a
// Notification (or a sub-agent's question) set.
func isNotificationWaiting(info map[string]interface{}) bool {
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityWaitingForInput) && source == activitySourceNotification
}

// isAgentSetWaiting reports whether info holds a waiting_for_input that the
// agent set itself (sciontool status ask_user, or the parent's own
// ExitPlanMode or AskUserQuestion).
func isAgentSetWaiting(info map[string]interface{}) bool {
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityWaitingForInput) && source != activitySourceNotification
}

// isAskUserWaiting reports whether info holds a waiting_for_input that the
// agent set explicitly via `sciontool status ask_user` (or legacy
// `sciontool hook ask_user` / `scion message --decisions-file`).
func isAskUserWaiting(info map[string]interface{}) bool {
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityWaitingForInput) && source == ActivitySourceAskUser
}

// isAskUserTurnEnded reports whether a parent EventAgentEnd has already fired
// while the current ask-user wait was active.
func isAskUserTurnEnded(info map[string]interface{}) bool {
	ended, _ := info[askUserTurnEndedKey].(bool)
	return ended
}

// notificationWaitOwners returns the string entries of the owner list.
func notificationWaitOwners(info map[string]interface{}) []string {
	list, _ := info[notificationWaitAgentsKey].([]interface{})
	var owners []string
	for _, v := range list {
		if s, ok := v.(string); ok && s != "" {
			owners = append(owners, s)
		}
	}
	return owners
}

// setNotificationWaitOwners writes the owner list, or removes the field when
// the list is empty.
func setNotificationWaitOwners(info map[string]interface{}, owners []string) {
	if len(owners) == 0 {
		delete(info, notificationWaitAgentsKey)
		return
	}
	list := make([]interface{}, len(owners))
	for i, o := range owners {
		list[i] = o
	}
	info[notificationWaitAgentsKey] = list
}

// parentWaitOf returns the recorded kind of the parent's own wait, or "".
func parentWaitOf(info map[string]interface{}) string {
	kind, _ := info[parentWaitKey].(string)
	return kind
}

// setParentWait writes the parent's wait kind, or removes the field when
// kind is empty or no owner is left (the field exists only next to owners).
func setParentWait(info map[string]interface{}, kind string, owners []string) {
	if kind == "" || len(owners) == 0 {
		delete(info, parentWaitKey)
		return
	}
	info[parentWaitKey] = kind
}

// restoreParentWait removes the owner list and the parent's wait field from
// info. When the parent's wait was recorded, info becomes that wait alone:
// a notification-set wait with no owners for parentWaitNotification, an
// agent-set wait (no marker) for parentWaitAgent; it then returns true, and
// the activity stays waiting_for_input. Otherwise it returns false and the
// caller decides the activity.
func restoreParentWait(info map[string]interface{}) bool {
	kind := parentWaitOf(info)
	delete(info, parentWaitKey)
	delete(info, notificationWaitAgentsKey)
	switch kind {
	case parentWaitNotification:
		info[activitySourceKey] = activitySourceNotification
		delete(info, askUserTurnEndedKey)
		return true
	case parentWaitAgent:
		delete(info, activitySourceKey)
		delete(info, askUserTurnEndedKey)
		return true
	case parentWaitAskUser:
		info[activitySourceKey] = ActivitySourceAskUser
		return true
	}
	delete(info, askUserTurnEndedKey)
	return false
}

// removeString returns list without s and whether s was present.
func removeString(list []string, s string) ([]string, bool) {
	out := make([]string, 0, len(list))
	removed := false
	for _, v := range list {
		if v == s {
			removed = true
			continue
		}
		out = append(out, v)
	}
	return out, removed
}

// UpdateActivity writes the activity to the agent-info.json file atomically.
// Used for runtime activity changes (most events). Preserves the current phase.
func (h *StatusHandler) UpdateActivity(activity state.Activity, toolName string) error {
	return h.UpdateActivityWithSource(activity, toolName, "")
}

// UpdateActivityWithSource writes the activity and an optional activitySource
// marker to agent-info.json in one locked update. Passing an empty source
// removes any existing activitySource marker (identical to UpdateActivity).
func (h *StatusHandler) UpdateActivityWithSource(activity state.Activity, toolName, source string) error {
	return h.update(func(info map[string]interface{}) bool {
		applyActivity(info, activity, toolName)
		if source != "" {
			info[activitySourceKey] = source
		}
		return true
	})
}

// applyActivity sets or clears activity and toolName, and removes the
// activitySource, turn-end, notification-owner and legacy fields.
func applyActivity(info map[string]interface{}, activity state.Activity, toolName string) {
	if activity == "" {
		delete(info, "activity")
	} else {
		info["activity"] = string(activity)
	}

	// Set or clear toolName
	if activity == state.ActivityExecuting && toolName != "" {
		info["toolName"] = toolName
	} else {
		delete(info, "toolName")
	}

	// This write did not come from a Notification or carry over an earlier wait.
	delete(info, activitySourceKey)
	delete(info, askUserTurnEndedKey)
	delete(info, notificationWaitAgentsKey)
	delete(info, parentWaitKey)

	// Remove legacy fields if present
	delete(info, "status")
	delete(info, "sessionStatus")
}

// applyMessage sets detail.message, or removes it when message is empty.
func applyMessage(info map[string]interface{}, message string) {
	detail, _ := info["detail"].(map[string]interface{})
	if detail == nil {
		detail = make(map[string]interface{})
	}
	if message != "" {
		detail["message"] = message
	} else {
		delete(detail, "message")
	}
	if len(detail) > 0 {
		info["detail"] = detail
	} else {
		delete(info, "detail")
	}
}

// UpdatePhase writes both phase and activity to the agent-info.json file atomically.
// Used for lifecycle phase changes (pre-start, post-start, pre-stop, session-end).
// Non-running phase transitions (pre-start, pre-stop, stopped, error) clear
// primarySessionId; post-start (PhaseRunning) preserves it so a fast hook that
// arrived before the child startup check window is not erased.
func (h *StatusHandler) UpdatePhase(phase state.Phase, activity state.Activity, toolName string) error {
	return h.update(func(info map[string]interface{}) bool {
		info["phase"] = string(phase)
		if phase != state.PhaseRunning {
			delete(info, primarySessionIDKey)
		}
		if phase == state.PhaseStarting || phase == state.PhaseRunning {
			applyMessage(info, "")
		}
		applyActivity(info, activity, toolName)
		return true
	})
}

// UpdatePhaseAndMessage writes phase, activity and detail.message in one
// locked read-modify-write, so no other writer can land between the phase
// and its message (#4681). An empty message removes detail.message.
func (h *StatusHandler) UpdatePhaseAndMessage(phase state.Phase, activity state.Activity, message string) error {
	return h.updateWithMessage(func(info map[string]interface{}) bool {
		info["phase"] = string(phase)
		if phase != state.PhaseRunning {
			delete(info, primarySessionIDKey)
		}
		applyActivity(info, activity, "")
		applyMessage(info, message)
		return true
	})
}

// ReplaceActivityIf sets the activity to `to` only when the current activity
// is `from`, and reports whether it did. The phase is left unchanged. It
// lets `sciontool init` end the initializing activity without overwriting an
// activity a hook has already written. The check and the write are one
// locked update (see update). It leaves activitySource and the
// notification wait owners alone; that is safe because the only caller
// replaces initializing, which no notification write sets.
func (h *StatusHandler) ReplaceActivityIf(from, to state.Activity) (bool, error) {
	replaced := false
	err := h.update(func(info map[string]interface{}) bool {
		current, _ := info["activity"].(string)
		if current != string(from) {
			return false
		}
		info["activity"] = string(to)
		delete(info, "toolName")
		delete(info, "status")
		delete(info, "sessionStatus")
		replaced = true
		return true
	})
	if err != nil {
		return false, err
	}
	return replaced, nil
}

// CurrentActivity returns the activity recorded in agent-info.json, or ""
// when the file is missing or unreadable.
func (h *StatusHandler) CurrentActivity() state.Activity {
	h.mu.Lock()
	defer h.mu.Unlock()
	current, _ := h.readAgentInfoMap()["activity"].(string)
	return state.Activity(current)
}

// CurrentActivitySince returns the activity recorded in agent-info.json and
// when it began (activitySinceKey). The time is zero when the file is
// missing or unreadable, or when the record has no valid stamp (a record
// written by an older sciontool).
func (h *StatusHandler) CurrentActivitySince() (state.Activity, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	info := h.readAgentInfoMap()
	current, _ := info["activity"].(string)
	var since time.Time
	if raw, ok := info[activitySinceKey].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			since = t
		}
	}
	return state.Activity(current), since
}

// SetMessage writes a message to the agent-info.json detail section.
// This is used to persist error messages so the broker heartbeat can
// relay them to the hub even after the container exits.
func (h *StatusHandler) SetMessage(message string) error {
	return h.updateWithMessage(func(info map[string]interface{}) bool {
		applyMessage(info, message)
		return true
	})
}

// waitingClear selects which waiting_for_input values an event may clear.
type waitingClear int

const (
	// clearNone keeps every sticky activity.
	clearNone waitingClear = iota
	// clearNotificationWaiting clears waiting_for_input only when a
	// Notification set it (tool-end, agent-end, and a sub-agent's tool-start
	// or prompt). A wait that sub-agents hold is cleared only once the last
	// of them has had its own event; the parent's tool-end and agent-end
	// keep it.
	clearNotificationWaiting
	// clearAnyWaiting clears any waiting_for_input (the parent's tool-start:
	// the user has responded and the agent is running a tool), except a
	// wait that sub-agents hold. It also clears harness_error, like
	// clearHarnessError.
	clearAnyWaiting
	// clearHarnessError clears harness_error and keeps every other sticky
	// activity, as clearNone does (the parent's error-free model-end).
	// harness_error is a harness observation, not an agent intent, so any
	// turn-progress event clears it: prompt-submit, agent-start and a new
	// session-start (which clear every sticky activity, see isNewWorkEvent),
	// the parent's tool-start (clearAnyWaiting) and these. It is
	// deliberately separate from isNewWorkEvent, which decides what clears
	// blocked.
	clearHarnessError
	// clearModelStart clears harness_error and a turn-ended ask-user wait
	// (the parent's model-start, e.g. Antigravity PreInvocation on turn 2).
	// A same-turn ask-user wait and all other sticky activities are kept.
	clearModelStart
	// clearAgentEnd handles the parent's EventAgentEnd (Stop / agent_end /
	// session.execution.*): it clears a notification-set wait as
	// clearNotificationWaiting does, arms askUserTurnEnded on a same-turn
	// ask-user wait, and clears a turn-ended ask-user wait (backstop for
	// harnesses like pi that emit no new-work or model-start event on a
	// text-only follow-up turn).
	clearAgentEnd
)

// clearsHarnessError reports whether an event with clear rule c replaces a
// harness_error activity.
func (c waitingClear) clearsHarnessError() bool {
	return c == clearAnyWaiting || c == clearHarnessError || c == clearModelStart
}

// clearsDegenerateOutput reports whether an event with clear rule c replaces
// degenerate_output. Unlike harness_error, an error-free model-end
// (clearHarnessError) does NOT clear degenerate_output: a collapsed model
// invocation that triggered the watchdog mid-turn emits PostInvocation
// (EventModelEnd) when it ends (for example, hitting max output tokens), which
// is the end of the broken turn rather than genuine new progress. Only genuine
// new-turn / new-work progress (model-start, tool-start, or isNewWorkEvent)
// clears degenerate_output.
func (c waitingClear) clearsDegenerateOutput() bool {
	return c == clearAnyWaiting || c == clearModelStart
}

// stickyBlocksUpdate reports whether the activity recorded in info is sticky
// and must not be overwritten by an event with the given clear rule. Only
// waiting_for_input and harness_error (see clearsHarnessError) can be
// cleared; completed, blocked, limits_exceeded and crashed always block. subagent is the event's sub-agent agent_id, or ""
// for the parent's own event. When the event is blocked but changed info,
// released is true, so the caller writes info. That happens when a
// sub-agent's event removes its own entry while other owners remain, when
// the last owner's event leaves the parent's recorded wait (see
// restoreParentWait), when a parent event clears the parent's recorded
// wait (parentWaitKey) while owners remain, and when a parent agent-end
// sets askUserTurnEndedKey on an ask-user wait.
func stickyBlocksUpdate(info map[string]interface{}, clear waitingClear, subagent string) (blocks, released bool) {
	currentActivity, _ := info["activity"].(string)
	if !isStickyActivity(currentActivity) {
		return false, false
	}
	if currentActivity == string(state.ActivityDegenerateOutput) {
		return !clear.clearsDegenerateOutput(), false
	}
	if isHarnessFailureActivity(state.Activity(currentActivity)) {
		return !clear.clearsHarnessError(), false
	}
	if currentActivity != string(state.ActivityWaitingForInput) {
		return true, false
	}
	switch clear {
	case clearAnyWaiting:
		// Only the parent's tool-start uses this rule. A same-turn
		// ask-user wait is kept so follow-up tool calls (such as
		// `scion message`) do not wipe waiting_for_input; a turn-ended
		// ask-user wait (from a previous turn) is cleared. Unmarked
		// (Claude ExitPlanMode/AskUserQuestion) and unowned
		// notification waits are always cleared. A wait that sub-agents
		// hold is kept, clearing the parent's own wait inside it under
		// the same rule.
		if isAskUserWaiting(info) {
			if !isAskUserTurnEnded(info) {
				return true, false
			}
			return false, false
		}
		if !isNotificationWaiting(info) || len(notificationWaitOwners(info)) == 0 {
			return false, false
		}
		if parentWaitOf(info) == parentWaitAskUser {
			if !isAskUserTurnEnded(info) {
				return true, false
			}
			delete(info, parentWaitKey)
			delete(info, askUserTurnEndedKey)
			return true, true
		}
		if parentWaitOf(info) != "" {
			delete(info, parentWaitKey)
			return true, true
		}
		return true, false
	case clearModelStart:
		if isAskUserWaiting(info) && isAskUserTurnEnded(info) {
			return false, false
		}
		if isNotificationWaiting(info) && len(notificationWaitOwners(info)) > 0 &&
			parentWaitOf(info) == parentWaitAskUser && isAskUserTurnEnded(info) {
			delete(info, parentWaitKey)
			delete(info, askUserTurnEndedKey)
			return true, true
		}
		return true, false
	case clearAgentEnd:
		if isAskUserWaiting(info) {
			if isAskUserTurnEnded(info) {
				return false, false
			}
			info[askUserTurnEndedKey] = true
			return true, true
		}
		if !isNotificationWaiting(info) {
			return true, false
		}
		owners := notificationWaitOwners(info)
		if len(owners) == 0 {
			return false, false
		}
		switch parentWaitOf(info) {
		case parentWaitNotification:
			delete(info, parentWaitKey)
			return true, true
		case parentWaitAskUser:
			if isAskUserTurnEnded(info) {
				delete(info, parentWaitKey)
				delete(info, askUserTurnEndedKey)
				return true, true
			}
			info[askUserTurnEndedKey] = true
			return true, true
		}
		return true, false
	case clearNotificationWaiting:
		if !isNotificationWaiting(info) {
			return true, false
		}
		owners := notificationWaitOwners(info)
		if len(owners) == 0 {
			return false, false
		}
		if subagent == "" {
			// The parent's own tool-end or agent-end keeps a wait that
			// sub-agents hold. It clears the parent's own Notification
			// inside it, as it would with no owners, and keeps the
			// parent's own question.
			if parentWaitOf(info) == parentWaitNotification {
				delete(info, parentWaitKey)
				return true, true
			}
			return true, false
		}
		remaining, removed := removeString(owners, subagent)
		if !removed {
			return true, false // a sibling's question is still open
		}
		if len(remaining) == 0 {
			if restoreParentWait(info) {
				return true, true
			}
			return false, false
		}
		setNotificationWaitOwners(info, remaining)
		return true, true
	default:
		return true, false
	}
}

// updateActivityIfNotSticky updates the activity only if the current activity
// is not sticky, or is a waiting_for_input that clear allows this event to
// clear. subagent is the event's sub-agent agent_id, or "" for the parent.
func (h *StatusHandler) updateActivityIfNotSticky(activity state.Activity, toolName string, clear waitingClear, subagent, sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		prev, _ := info["activity"].(string)
		if blocks, released := stickyBlocksUpdate(info, clear, subagent); blocks {
			// Activity is sticky, don't overwrite. When only this
			// sub-agent's owner entry changed, write that.
			return released
		}
		if subagent == "" {
			recordPrimarySessionID(info, sessionID, false)
		}
		// activity is never empty here, so applyActivity always sets it.
		applyActivity(info, activity, toolName)
		if clear == clearModelStart && activity == state.ActivityThinking && prev == string(state.ActivityThinking) {
			info[activitySourceKey] = activitySourceModelStartUnchanged
		}
		return true
	})
}

// isMidTurnActivity reports whether activity is a non-sticky in-turn status
// (thinking or executing).
func isMidTurnActivity(activity string) bool {
	return activity == string(state.ActivityThinking) || activity == string(state.ActivityExecuting)
}

// updateActivityKeepingMidTurn is updateActivityIfNotSticky for a parent
// event that must not replace an in-turn thinking or executing status. The
// sticky/clear rule still applies first, so a failure the rule clears
// becomes activity.
func (h *StatusHandler) updateActivityKeepingMidTurn(activity state.Activity, clear waitingClear, sessionID string) error {
	return h.update(func(info map[string]interface{}) bool {
		if current, _ := info["activity"].(string); isMidTurnActivity(current) {
			return false
		}
		if blocks, released := stickyBlocksUpdate(info, clear, ""); blocks {
			return released
		}
		recordPrimarySessionID(info, sessionID, false)
		applyActivity(info, activity, "")
		return true
	})
}

// readAgentInfoMap reads agent-info.json into a generic map, preserving all
// fields. Caller must hold h.mu (and, via update, the agent-info lock).
//
// This handler is registered in the root PID-1 init process and is called
// throughout the workload's lifetime (post-start, pre-stop, session-end,
// limits-exceeded, auth-reset), while $HOME — which StatusPath lives in —
// is owned outright by the workload. The workload can unlink and replace
// agent-info.json with anything: a symlink, a FIFO, or an oversized file.
// dirfd.ReadFileNoFollow refuses (rather than follows) a symlink at any
// component, requires a single-link regular file, and bounds the read, so
// none of those substitutions can make root either read arbitrary content
// or block. In particular a FIFO with no writer must never hang this call:
// this runs in root's own PID-1 process, and every lifecycle update that
// depends on it (including the shutdown/limits paths) would stall with it.
// Any refusal is logged and treated as "no prior state" — the same
// non-fatal, empty-map fallback a missing file already produced — never a
// crash or a propagated error.
func (h *StatusHandler) readAgentInfoMap() map[string]interface{} {
	info := make(map[string]interface{})
	data, err := dirfd.ReadFileNoFollow(h.StatusPath, agentInfoMaxBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Error("Refusing to read %s: %v", h.StatusPath, err)
		}
		return info
	}
	_ = json.Unmarshal(data, &info)
	return info
}

// writeAgentInfoLocked writes the agent info map to disk atomically.
// Caller must hold h.mu.
//
// dirfd.WriteFileNoFollow creates the temp file in StatusPath's parent
// directory via that directory's own no-follow fd, sets its mode via fchmod
// on the open fd, and renames it into place with a single fd-relative
// rename — never a path-based os.Chmod, which a symlink swapped into the
// temp file's directory entry between create and chmod (something the
// workload can always do, since it owns the containing directory) could
// otherwise redirect onto an arbitrary target's permissions. dirfd.ReplaceLeaf
// is the right policy here, not dirfd.RefuseSymlink: StatusPath lives inside
// a directory the workload owns outright, so a symlink already there is a
// stale leaf to overwrite on this write, exactly like every other write —
// refusing it would buy nothing, since the read side (readAgentInfoMap,
// above) already refuses to follow it regardless of what this write does.
func (h *StatusHandler) writeAgentInfoLocked(info map[string]interface{}) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling status: %w", err)
	}

	// Widen to 0644 (CreateExclAt's own default is 0600) so the broker
	// process — which may run as a different uid than the container init —
	// can read and converge the file after the container exits. When running
	// as root with a non-zero OwnerUID, fchown the temp fd before the atomic
	// rename so agent-info.json is never left root-owned in $HOME.
	uid, gid := h.targetOwner()
	if err := dirfd.WriteFileNoFollowWithChown(h.StatusPath, data, 0644, uid, gid, dirfd.ReplaceLeaf, statusFchown); err != nil {
		return fmt.Errorf("writing %s: %w", h.StatusPath, err)
	}
	return nil
}

// envInitialTask is set to "1" in the container environment when the agent was
// started with an initial task (pkg/agent/run.go).
const envInitialTask = "SCION_INITIAL_TASK"

// hasInitialTask reports whether this container was started with an initial
// task.
func hasInitialTask() bool {
	return os.Getenv(envInitialTask) == "1"
}

// updateSessionStartWithoutInitialTask handles a new-session EventSessionStart
// when the container was started without an initial task. While the agent is
// still initializing, it leaves initializing in place so sciontool init's
// readiness watcher transitions initializing -> idle once harness readiness
// settles. Once past initializing (e.g. a later new session), it writes
// activity unconditionally like any other new-work event. It is one locked
// update.
func (h *StatusHandler) updateSessionStartWithoutInitialTask(activity state.Activity) error {
	return h.update(func(info map[string]interface{}) bool {
		if current, _ := info["activity"].(string); current == string(state.ActivityInitializing) {
			return false
		}
		if stringField(info, "phase") == string(state.PhaseStopped) {
			info["phase"] = string(state.PhaseRunning)
		}
		applyActivity(info, activity, "")
		return true
	})
}

// isNewWorkEvent returns true for events that indicate new work is starting.
// These events unconditionally update activity, clearing any sticky state.
func isNewWorkEvent(name string) bool {
	switch name {
	case hooks.EventPromptSubmit, hooks.EventAgentStart, hooks.EventSessionStart:
		return true
	}
	return false
}

// isSubagentEvent reports whether a codex, claude, or antigravity hook event
// came from a sub-agent rather than the parent agent:
//   - codex and claude send the parent session's session_id on a sub-agent's
//     hook events and name the child in agent_id; an event whose agent_id is
//     set and differs from session_id is a sub-agent's.
//   - antigravity (agy >= 1.5.22) sends rootConversationId on every hook
//     payload (equal to conversationId in a top-level conversation, and equal
//     to the top-level conversation's ID inside any subagent); an event whose
//     rootConversationId is non-empty and differs from conversationId is a
//     sub-agent's. When rootConversationId is omitted (older agy), events are
//     treated as parent events.
//
// Other dialects are not checked, so their handling is unchanged.
func isSubagentEvent(event *hooks.Event) bool {
	return subagentID(event) != ""
}

// subagentID returns the sub-agent identifier of a sub-agent's event
// (agent_id for codex/claude, conversationId for antigravity), or "" for any
// other event.
func subagentID(event *hooks.Event) string {
	if event == nil {
		return ""
	}
	switch event.Dialect {
	case "codex", "claude":
		agentID, _ := event.Data.Raw["agent_id"].(string)
		if agentID != "" && agentID != event.Data.SessionID {
			return agentID
		}
		return ""
	case "antigravity":
		rootID, _ := event.Data.Raw["rootConversationId"].(string)
		if rootID == "" {
			return ""
		}
		convID, _ := event.Data.Raw["conversationId"].(string)
		if convID == "" {
			convID = event.Data.SessionID
		}
		if convID == "" || convID == rootID {
			return ""
		}
		return convID
	default:
		return ""
	}
}

// isSubagentStop reports whether event ends a sub-agent: a SubagentStop
// (codex, claude), or an Antigravity sub-agent's Stop, which agy emits in
// place of a distinct sub-agent stop hook. Neither is the parent's turn end:
// both only release the sub-agent's wait ownership.
func isSubagentStop(event *hooks.Event) bool {
	if !isSubagentEvent(event) {
		return false
	}
	return event.Name == hooks.EventSubagentEnd ||
		(event.Dialect == "antigravity" && event.Name == hooks.EventAgentEnd)
}

// isPassiveAntigravitySubagentEvent reports whether event is an Antigravity
// sub-agent's session-start, model-start, model-end, tool-start (other than
// a user-wait tool) or tool-end, none of which may change the parent's
// status.
func isPassiveAntigravitySubagentEvent(event *hooks.Event) bool {
	if event.Dialect != "antigravity" || !isSubagentEvent(event) || isUserWaitTool(event) {
		return false
	}
	switch event.Name {
	case hooks.EventSessionStart, hooks.EventModelStart, hooks.EventModelEnd,
		hooks.EventToolStart, hooks.EventToolEnd:
		return true
	}
	return false
}

// isUserWaitTool reports whether a tool-start event is for a harness tool that
// asks the user (Claude's ExitPlanMode/AskUserQuestion, Antigravity's
// ask_question) and so sets waiting_for_input.
func isUserWaitTool(event *hooks.Event) bool {
	if event.Name != hooks.EventToolStart {
		return false
	}
	switch event.Dialect {
	case "claude":
		return event.Data.ToolName == "ExitPlanMode" || event.Data.ToolName == "AskUserQuestion"
	case "antigravity":
		return event.Data.ToolName == "ask_question"
	default:
		return false
	}
}

// isHeldSubagentEvent reports whether an event is a sub-agent's new-work or
// tool-start event that must not clear a status the parent agent holds. A
// sub-agent's user-wait tool-start (e.g. ExitPlanMode, AskUserQuestion) is
// excluded: the user is being asked, so it still sets waiting_for_input
// (recorded as notification-set, see Handle), unless the agent holds blocked,
// completed, limits_exceeded or crashed (see setWaitingFromNotificationFor).
func isHeldSubagentEvent(event *hooks.Event) bool {
	if !isSubagentEvent(event) || isUserWaitTool(event) {
		return false
	}
	return isNewWorkEvent(event.Name) || event.Name == hooks.EventToolStart
}

// eventToPhaseActivity maps normalized events to phase/activity pairs.
// Returns nil if the event doesn't trigger a state change.
func eventToPhaseActivity(event *hooks.Event) *eventResult {
	switch event.Name {
	case hooks.EventPreStart:
		return &eventResult{phase: state.PhaseStarting, isPhase: true}

	case hooks.EventPostStart:
		// The harness process is up but not yet known to read input;
		// `sciontool init` replaces initializing with working once the
		// harness is ready (or at state.ReadyDeadline). Any hook event
		// replaces it too, since initializing is not sticky.
		return &eventResult{phase: state.PhaseRunning, activity: state.ActivityInitializing, isPhase: true}

	case hooks.EventSessionStart:
		// session-start clears sticky — treated as activity-only (working)
		return &eventResult{activity: state.ActivityWorking}

	case hooks.EventPromptSubmit, hooks.EventAgentStart:
		return &eventResult{activity: state.ActivityThinking}

	case hooks.EventModelStart:
		return &eventResult{activity: state.ActivityThinking}

	case hooks.EventModelEnd:
		return &eventResult{activity: state.ActivityWorking}

	case hooks.EventToolStart:
		return &eventResult{activity: state.ActivityExecuting}

	case hooks.EventToolEnd:
		if isSubagentEvent(event) {
			return &eventResult{activity: state.ActivityWorking}
		}
		return &eventResult{activity: state.ActivityThinking}

	case hooks.EventAgentEnd:
		return &eventResult{activity: state.ActivityWorking}

	case hooks.EventResponseComplete:
		return &eventResult{activity: state.ActivityCompleted}

	case hooks.EventNotification:
		return &eventResult{activity: state.ActivityWaitingForInput}

	case hooks.EventPreStop:
		return &eventResult{phase: state.PhaseStopping, isPhase: true}

	case hooks.EventSessionEnd:
		return &eventResult{phase: state.PhaseStopped, isPhase: true}

	default:
		return nil
	}
}

// GetFormattedState returns the state with tool name if applicable.
func (h *StatusHandler) GetFormattedState(event *hooks.Event) string {
	result := eventToPhaseActivity(event)
	if result == nil {
		return ""
	}
	if result.activity == state.ActivityExecuting && event.Data.ToolName != "" {
		return fmt.Sprintf("%s (%s)", result.activity, event.Data.ToolName)
	}
	if result.isPhase {
		return string(result.phase)
	}
	return string(result.activity)
}
