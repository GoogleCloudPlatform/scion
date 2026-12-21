/*
Copyright 2025 The Scion Authors.
*/

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/statusrelay"
)

// hubCallTimeout caps a single Hub call made by a HubHandler.
const hubCallTimeout = 5 * time.Second

// HubHandler sends status updates to the Scion Hub.
type HubHandler struct {
	client *hub.Client
	// budget, when set, bounds every call this handler makes: each call's
	// context is derived from it, so a call gets min(hubCallTimeout, time
	// left in budget). A hook process sets one budget for all of its Hub
	// calls so they cannot add up past the harness's hook timeout.
	budget context.Context
	// relaySocket overrides the Unix datagram socket path for the sciontool
	// init status coalescer. Empty defaults to statusrelay.SocketPath(home).
	relaySocket string
}

// NewHubHandler creates a new hub handler.
// Returns nil if the Hub client is not configured.
func NewHubHandler() *HubHandler {
	return NewHubHandlerForClient(hub.NewClient())
}

// NewHubHandlerForClient creates a hub handler that uses client, so callers
// can share one client between handlers. Returns nil if client is nil or not
// configured.
func NewHubHandlerForClient(client *hub.Client) *HubHandler {
	if client == nil || !client.IsConfigured() {
		return nil
	}
	return &HubHandler{client: client}
}

// WithBudget makes every later call on h derive its context from budget, so
// all calls share budget's deadline. It returns h and is safe on a nil h.
func (h *HubHandler) WithBudget(budget context.Context) *HubHandler {
	if h != nil {
		h.budget = budget
	}
	return h
}

// WithRelaySocket overrides the Unix socket path used to send debounced status
// updates to sciontool init. It returns h and is safe on a nil h.
func (h *HubHandler) WithRelaySocket(path string) *HubHandler {
	if h != nil {
		h.relaySocket = path
	}
	return h
}

func (h *HubHandler) relaySocketPath() string {
	if h != nil && h.relaySocket != "" {
		return h.relaySocket
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/scion"
	}
	return statusrelay.SocketPath(home)
}

// sendStatus delivers update to the Hub: routine active-work transitions
// (thinking, executing, working) are sent to sciontool init's status coalescer
// socket with direct-POST fallback on socket error; urgent, sticky, terminal,
// and phase updates cancel any pending debounce timer first and POST
// immediately and synchronously.
func (h *HubHandler) sendStatus(ctx context.Context, update hub.StatusUpdate) error {
	sockPath := h.relaySocketPath()
	if statusrelay.IsDebouncedUpdate(update) {
		if sockPath != "" {
			if err := statusrelay.SendUpdate(sockPath, update); err == nil {
				log.Debug("Hub: Queued debounced %s update via status relay", update.Activity)
				return nil
			} else {
				log.Debug("Hub: Status relay unavailable (%v); falling back to direct POST", err)
			}
		}
		return h.client.UpdateStatus(ctx, update)
	}
	if sockPath != "" {
		statusrelay.SendCancel(sockPath, update.Activity)
	}
	return h.client.UpdateStatus(ctx, update)
}

// callContext returns the context for one Hub call: hubCallTimeout, cut
// short by the handler's budget when one is set.
func (h *HubHandler) callContext() (context.Context, context.CancelFunc) {
	parent := h.budget
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, hubCallTimeout)
}

// Handle processes an event and sends a status update to the Hub.
// It mirrors the sticky activity logic from StatusHandler: when the local activity
// is waiting_for_input or completed, non-new-work events won't overwrite it.
func (h *HubHandler) Handle(event *hooks.Event) error {
	if h == nil || h.client == nil {
		return nil
	}

	ctx, cancel := h.callContext()
	defer cancel()

	// callStart times the hub call this event triggers (if any), for
	// start-time attribution of hook-driven status updates. Observability
	// only: outcome and elapsed_ms, never the request body.
	callStart := time.Now()

	// A sub-agent's stop and an Antigravity sub-agent's passive events never
	// change the parent's status. The Hub reports working only when the
	// StatusHandler, which ran first, released the last owner of a
	// sub-agent-held wait.
	if isSubagentStop(event) || isPassiveAntigravitySubagentEvent(event) {
		switch event.Name {
		case hooks.EventModelStart, hooks.EventModelEnd:
			return nil
		}
		if !isLocalSubagentEndRelease() {
			return nil
		}
		log.Debug("Hub: Reporting working (sub-agent wait released)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWorking}
		err := h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   as.DisplayStatus(),
			Message:  "Ready",
		})
		if err != nil {
			slog.Error("hub status update failed", "event", event.Name, "elapsed_ms", time.Since(callStart).Milliseconds(), "error", err)
		}
		return nil
	}

	// A codex or claude sub-agent's new-work or tool-start event must not
	// clear a status the parent agent holds. The StatusHandler runs first in
	// the same hook process and keeps a held status locally; the Hub follows
	// it. The guard runs before the switch, so a held sub-agent session-start
	// skips its ReportState call too.
	if isHeldSubagentEvent(event) && h.isLocalActivitySticky() {
		log.Debug("Hub: Skipping %s from sub-agent (local activity is sticky)", event.Name)
		return nil
	}

	var err error
	switch event.Name {
	case hooks.EventSessionStart:
		// A clear or compact restarts the session inside the running
		// harness. Working is reported only when the StatusHandler wrote
		// it, on one of two paths:
		//   - the parent's restart released a notification-set wait to
		//     working and marked that write (session-restart); any other
		//     state it kept, so nothing is sent. A wait that also records
		//     the parent's own question became that agent-set wait without
		//     the marker, so nothing is sent for it either. The marker
		//     stays until the next local write, so a second restart before
		//     then re-sends working, which is harmless.
		//   - a sub-agent's restart took the held sub-agent path, which
		//     writes working unless the local activity stays sticky. The
		//     guard above returned when it stayed sticky, so local is the
		//     working just written.
		// "Session started" is never sent for a restart: the Hub's
		// harness-ready attribution counts only new sessions.
		if isInPlaceSessionStart(event) {
			if !isLocalSessionRestartRelease() && !isHeldSubagentEvent(event) {
				return nil
			}
			source := strings.ToLower(strings.TrimSpace(event.Data.Source))
			log.Debug("Hub: Reporting running/working (session restarted in place)")
			as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWorking}
			err = h.sendStatus(ctx, hub.StatusUpdate{
				Phase:    state.PhaseRunning,
				Activity: state.ActivityWorking,
				Status:   as.DisplayStatus(),
				Message:  "Session restarted (" + source + ")",
			})
			break
		}
		// Promptless start: StatusHandler ran first and kept initializing so
		// sciontool init's readiness watcher can transition initializing ->
		// idle once harness readiness settles. Do not report working here.
		if readLocalActivity() == string(state.ActivityInitializing) {
			log.Debug("Hub: Skipping working on session start (local activity still initializing)")
			return nil
		}
		// New session - report running phase with working activity (clears any sticky)
		log.Debug("Hub: Reporting running/working (session start)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWorking}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Phase:    state.PhaseRunning,
			Activity: state.ActivityWorking,
			Status:   as.DisplayStatus(),
			Message:  "Session started",
		})

	case hooks.EventPromptSubmit, hooks.EventAgentStart:
		// New work events - always clear sticky status
		message := "Processing"
		if event.Data.Prompt != "" {
			message = truncateMessage(event.Data.Prompt, 100)
		}
		log.Debug("Hub: Reporting thinking")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityThinking}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityThinking,
			Status:   as.DisplayStatus(),
			Message:  message,
		})

	case hooks.EventModelStart:
		// Model start - report thinking, but respect sticky activity. An
		// Antigravity turn-start PreInvocation is new work: the
		// StatusHandler already cleared the sticky state, so it always
		// reports thinking.
		if !IsTurnStartModelStart(event) && h.isLocalActivitySticky() {
			log.Debug("Hub: Skipping thinking (local activity is sticky)")
			return nil
		}
		// Skip redundant thinking POSTs when local activity is already
		// thinking (for example PostToolUse followed immediately by
		// PreInvocation).
		if isLocalRedundantModelStart() {
			log.Debug("Hub: Skipping redundant thinking (local activity already thinking)")
			return nil
		}
		message := "Processing"
		if event.Data.Prompt != "" {
			message = truncateMessage(event.Data.Prompt, 100)
		}
		log.Debug("Hub: Reporting thinking (model-start)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityThinking}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityThinking,
			Status:   as.DisplayStatus(),
			Message:  message,
		})

	case hooks.EventToolStart:
		// Harness user-wait tools (Claude ExitPlanMode/AskUserQuestion,
		// Antigravity ask_question) mean waiting for user.
		if isUserWaitTool(event) {
			// A sub-agent's question during a wait the agent set itself
			// keeps that wait locally (recorded as parentWaitAgent next
			// to the sub-agent's entry); sending a new waiting_for_input
			// would replace the agent's own message.
			if isSubagentEvent(event) && h.isLocalWaitAgentSet() {
				log.Debug("Hub: Skipping waiting_for_input from sub-agent (agent-set wait kept)")
				return nil
			}
			// It also leaves blocked, completed, limits_exceeded and
			// crashed in place locally; the Hub follows.
			if isSubagentEvent(event) && h.isLocalHeldNonWaiting() {
				log.Debug("Hub: Skipping waiting_for_input from sub-agent (local status held)")
				return nil
			}
			// The parent's own question leaves limits_exceeded and
			// crashed in place locally; the Hub follows.
			if h.isLocalTerminal() {
				log.Debug("Hub: Skipping waiting_for_input (local status terminal)")
				return nil
			}
			message := "Waiting on parent"
			if event.Data.ToolName == "ExitPlanMode" {
				message = "Waiting for plan approval"
			}
			log.Debug("Hub: Reporting waiting_for_input (waiting: %s)", event.Data.ToolName)
			as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWaitingForInput}
			err = h.sendStatus(ctx, hub.StatusUpdate{
				Activity: state.ActivityWaitingForInput,
				Status:   as.DisplayStatus(),
				Message:  message,
			})
			break
		}

		// The Hub follows the local result. The StatusHandler has already
		// replaced a waiting_for_input (the user has responded) and kept
		// every other held status: completed (tools may fire after
		// task_completed as wrap-up), blocked, limits_exceeded and crashed.
		// A held local status means no executing update.
		if h.isLocalActivitySticky() {
			log.Debug("Hub: Skipping executing (local activity is sticky)")
			return nil
		}

		// Agent is executing a tool
		message := "Executing tool"
		if event.Data.ToolName != "" {
			message = "Executing: " + event.Data.ToolName
		}
		log.Debug("Hub: Reporting executing (tool: %s)", event.Data.ToolName)
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityExecuting}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityExecuting,
			ToolName: event.Data.ToolName,
			Status:   as.DisplayStatus(),
			Message:  message,
		})

	case hooks.EventToolEnd, hooks.EventAgentEnd, hooks.EventModelEnd, hooks.EventAgentError:
		// The parent's turn ended on a harness-reported error. The
		// StatusHandler has recorded harness_error locally unless it kept
		// completed, limits_exceeded or crashed; the Hub follows it.
		if isTurnEndError(event) {
			act, reason := turnEndError(event)
			if readLocalActivity() != string(act) {
				log.Debug("Hub: Skipping %s (local status held)", act)
				return nil
			}
			log.Debug("Hub: Reporting %s", act)
			err = h.sendStatus(ctx, HarnessFailureStatusUpdate(act, reason))
			break
		}
		// A sub-agent's failed turn is not the parent's and changes
		// nothing the Hub shows.
		if event.Name == hooks.EventAgentError {
			return nil
		}
		// Check if local activity is sticky before sending. The
		// StatusHandler runs first in the same hook process, so a
		// waiting_for_input that a Notification set has already been
		// replaced locally on tool-end/agent-end; this mirrors that result.
		activity := state.ActivityWorking
		message := "Ready"
		// An Antigravity PostInvocation mid-turn leaves thinking/executing
		// in place locally; the Hub follows rather than flashing working.
		// The turn's Stop reports the end-of-turn working.
		if event.Name == hooks.EventModelEnd && event.Dialect == "antigravity" &&
			isMidTurnActivity(readLocalActivity()) {
			log.Debug("Hub: Skipping working (model-end mid-turn)")
			return nil
		}
		if m := antigravityStopMessage(event); m != "" {
			message = m
		}
		if event.Name == hooks.EventToolEnd && !isSubagentEvent(event) {
			activity = state.ActivityThinking
			message = "Processing"
		}
		if h.isLocalActivitySticky() {
			log.Debug("Hub: Skipping %s (local activity is sticky)", activity)
			return nil
		}
		log.Debug("Hub: Reporting %s (step completed)", activity)
		as := state.AgentState{Phase: state.PhaseRunning, Activity: activity}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: activity,
			Status:   as.DisplayStatus(),
			Message:  message,
		})

	case hooks.EventSubagentEnd:
		// The StatusHandler cleared a sub-agent-held wait to working when
		// this SubagentStop was its last owner, and marked that write. Any
		// other SubagentStop, and any parent event, changed nothing the Hub
		// shows, so nothing is sent. The marker stays until the next local
		// write, so a second SubagentStop before then re-sends working,
		// which is harmless.
		if !isSubagentEvent(event) || !isLocalSubagentEndRelease() {
			return nil
		}
		log.Debug("Hub: Reporting working (sub-agent wait released)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWorking}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityWorking,
			Status:   as.DisplayStatus(),
			Message:  "Ready",
		})

	case hooks.EventNotification:
		// A Notification during a wait the agent set itself leaves that
		// wait in place locally; sending a new waiting_for_input would
		// replace the agent's own message.
		if h.isLocalWaitAgentSet() {
			log.Debug("Hub: Skipping waiting_for_input (agent-set wait kept)")
			return nil
		}
		// A sub-agent's Notification leaves blocked, completed,
		// limits_exceeded and crashed in place locally; the Hub follows.
		if isSubagentEvent(event) && h.isLocalHeldNonWaiting() {
			log.Debug("Hub: Skipping waiting_for_input from sub-agent (local status held)")
			return nil
		}
		// Any Notification, the parent's included, leaves limits_exceeded
		// and crashed in place locally; the Hub follows.
		if h.isLocalTerminal() {
			log.Debug("Hub: Skipping waiting_for_input (local status terminal)")
			return nil
		}
		// Agent is waiting for input
		message := "Waiting on parent"
		if event.Data.Message != "" {
			message = truncateMessage(event.Data.Message, 100)
		}
		log.Debug("Hub: Reporting waiting_for_input (notification)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWaitingForInput}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity: state.ActivityWaitingForInput,
			Status:   as.DisplayStatus(),
			Message:  message,
		})

	case hooks.EventResponseComplete:
		summary := "Task completed"
		if event.Data.Message != "" {
			summary = truncateMessage(event.Data.Message, 200)
		}
		log.Debug("Hub: Reporting task completed (response-complete)")
		as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityCompleted}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Activity:    state.ActivityCompleted,
			Status:      as.DisplayStatus(),
			TaskSummary: summary,
		})

	case hooks.EventSessionEnd:
		// Ignore session-end events from non-primary sessions (auxiliary
		// startup/helper sessions, sub-agents, or in-place clear/compact
		// restarts). StatusHandler runs first in the same hook process and
		// only transitions agent-info.json to phase=stopped for a confirmed
		// primary session (or a session-id-less lifecycle hook); HubHandler
		// follows that decision (ptone/scion#10502).
		if isInPlaceSessionEnd(event) || isSubagentEvent(event) {
			log.Debug("Hub: Skipping stopped (non-primary session end)")
			return nil
		}
		if event.Data.SessionID != "" {
			info := readLocalAgentInfo()
			if len(info) > 0 && stringField(info, "phase") != string(state.PhaseStopped) {
				log.Debug("Hub: Skipping stopped (non-primary session end)")
				return nil
			}
		}
		// Session ended
		log.Debug("Hub: Reporting stopped (session end)")
		as := state.AgentState{Phase: state.PhaseStopped}
		err = h.sendStatus(ctx, hub.StatusUpdate{
			Phase:   state.PhaseStopped,
			Status:  as.DisplayStatus(),
			Message: "Session ended",
		})

	default:
		// No status update for this event
		return nil
	}

	elapsedMs := time.Since(callStart).Milliseconds()
	if err != nil {
		// One structured line, not two: slog.Default() routes through this
		// package's own log handler (see pkg/sciontool/log), so this already
		// reaches agent.log and stderr exactly like the former log.Error call
		// did — adding a second line here would double-log every failure,
		// and hook events can fire once per tool call while the hub is down.
		// Don't return error - we don't want Hub failures to break the hook chain
		slog.Error("hub status update failed", "event", event.Name, "elapsed_ms", elapsedMs, "error", err)
	} else {
		log.Debug("Hub status update sent successfully")
		// SessionStart is the one event currently used for start-time
		// attribution (see pkg/hub's since_create_ms), so it logs at Info
		// with its source; only a new-session source counts there, since a
		// clear or compact restart can only follow the first start. Every
		// other event logs the same shape at Debug.
		if event.Name == hooks.EventSessionStart {
			slog.Info("hub status update sent", "event", event.Name, "source", event.Data.Source, "elapsed_ms", elapsedMs)
		} else {
			slog.Debug("hub status update sent", "event", event.Name, "elapsed_ms", elapsedMs)
		}
	}

	return nil
}

// isLocalActivitySticky reads the local agent-info.json (written by StatusHandler
// which runs before HubHandler) and returns true if the activity is sticky.
func (h *HubHandler) isLocalActivitySticky() bool {
	activity := readLocalActivity()
	return isStickyActivity(activity)
}

// isLocalWaitAgentSet reports whether the local agent-info.json holds a
// waiting_for_input that the agent set itself: with no notification marker,
// or recorded as the parent's own question inside a wait that sub-agents
// hold (parentWaitAgent). Either way the Hub already shows the agent's own
// message, which a later waiting_for_input must not replace.
func (h *HubHandler) isLocalWaitAgentSet() bool {
	info := readLocalAgentInfo()
	return isAgentSetWaiting(info) || (isNotificationWaiting(info) && isParentAgentWait(parentWaitOf(info)))
}

// isLocalSubagentEndRelease reports whether the local agent-info.json holds
// the working activity that the last owner's SubagentStop wrote when it
// released a sub-agent-held wait.
func isLocalSubagentEndRelease() bool {
	info := readLocalAgentInfo()
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityWorking) && source == activitySourceSubagentEnd
}

// isLocalSessionRestartRelease reports whether the local agent-info.json
// holds the working activity that a clear or compact session-start wrote
// when it released a notification-set wait.
func isLocalSessionRestartRelease() bool {
	info := readLocalAgentInfo()
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityWorking) && source == activitySourceSessionRestart
}

// isLocalRedundantModelStart reports whether StatusHandler observed that local
// activity was already thinking when EventModelStart ran (for example
// PostToolUse followed immediately by PreInvocation), so HubHandler can skip
// sending a duplicate thinking POST.
func isLocalRedundantModelStart() bool {
	info := readLocalAgentInfo()
	activity, _ := info["activity"].(string)
	source, _ := info[activitySourceKey].(string)
	return activity == string(state.ActivityThinking) && source == activitySourceModelStartUnchanged
}

// isLocalHeldNonWaiting reports whether the local agent-info.json holds
// blocked, completed, limits_exceeded or crashed.
func (h *HubHandler) isLocalHeldNonWaiting() bool {
	return isHeldNonWaitingActivity(readLocalActivity())
}

// isLocalTerminal reports whether the local agent-info.json holds a
// terminal activity: limits_exceeded or crashed (state.Activity.IsTerminal).
func (h *HubHandler) isLocalTerminal() bool {
	return state.Activity(readLocalActivity()).IsTerminal()
}

// readLocalActivity returns the activity recorded in the local
// agent-info.json, or "" when it cannot be read (see readLocalAgentInfo).
func readLocalActivity() string {
	activity, _ := readLocalAgentInfo()["activity"].(string)
	return activity
}

// readLocalAgentInfo reads the local agent-info.json into a map.
//
// The read goes through dirfd.ReadFileNoFollow with agentInfoMaxBytes, the
// same bounded, no-follow read StatusHandler.readAgentInfoMap uses on this
// file: a symlink at any path component, a FIFO, a hardlinked file, or a
// file over the size cap is refused rather than followed or read in full.
// A missing file returns an empty map silently. A refusal or invalid JSON
// also returns an empty map (activity "", not sticky), the same fail-open
// result an unreadable file always gave, and a refusal logs only the reason
// at debug level, never the file's contents.
func readLocalAgentInfo() map[string]interface{} {
	info := map[string]interface{}{}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/scion"
	}
	statusPath := filepath.Join(home, "agent-info.json")

	data, err := dirfd.ReadFileNoFollow(statusPath, agentInfoMaxBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Debug("Hub: not reading local agent-info: %v", err)
		}
		return info
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil || parsed == nil {
		return info
	}
	return parsed
}

// ReportWaitingForInput sends a waiting-for-input status to the Hub.
func (h *HubHandler) ReportWaitingForInput(message string) error {
	if h == nil || h.client == nil {
		return nil
	}

	ctx, cancel := h.callContext()
	defer cancel()

	log.Debug("Hub: Reporting waiting_for_input (ask_user: %s)", truncateMessage(message, 50))
	as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityWaitingForInput}
	return h.sendStatus(ctx, hub.StatusUpdate{
		Activity: state.ActivityWaitingForInput,
		Status:   as.DisplayStatus(),
		Message:  message,
	})
}

// ReportTaskCompleted sends a task-completed status to the Hub.
func (h *HubHandler) ReportTaskCompleted(taskSummary string) error {
	if h == nil || h.client == nil {
		return nil
	}

	ctx, cancel := h.callContext()
	defer cancel()

	log.Debug("Hub: Reporting task completed: %s", truncateMessage(taskSummary, 50))
	as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityCompleted}
	return h.sendStatus(ctx, hub.StatusUpdate{
		Activity:    state.ActivityCompleted,
		Status:      as.DisplayStatus(),
		TaskSummary: taskSummary,
	})
}

// ReportLimitsExceeded sends a limits-exceeded status to the Hub.
func (h *HubHandler) ReportLimitsExceeded(message string) error {
	if h == nil || h.client == nil {
		return nil
	}

	ctx, cancel := h.callContext()
	defer cancel()

	log.Debug("Hub: Reporting limits_exceeded: %s", truncateMessage(message, 50))
	as := state.AgentState{Phase: state.PhaseRunning, Activity: state.ActivityLimitsExceeded}
	return h.sendStatus(ctx, hub.StatusUpdate{
		Activity: state.ActivityLimitsExceeded,
		Status:   as.DisplayStatus(),
		Message:  message,
	})
}

// ReportCounts sends current turn and model call counts to the Hub.
func (h *HubHandler) ReportCounts(turnCount, modelCallCount int) error {
	if h == nil || h.client == nil {
		return nil
	}

	ctx, cancel := h.callContext()
	defer cancel()

	log.Debug("Hub: Reporting counts (turns=%d, model_calls=%d)", turnCount, modelCallCount)
	return h.client.UpdateStatus(ctx, hub.StatusUpdate{
		CurrentTurns:      &turnCount,
		CurrentModelCalls: &modelCallCount,
	})
}

// truncateMessage truncates a message to at most maxLen bytes, ending in
// "...". It cuts on a rune boundary so a multibyte character is never split.
func truncateMessage(msg string, maxLen int) string {
	if len(msg) <= maxLen {
		return msg
	}
	cut := maxLen - 3
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "..."
}
