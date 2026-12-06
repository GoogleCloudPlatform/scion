/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
)

// SetHarnessErrorIf records harness_error with reason in detail.message,
// in one locked update of agent-info.json, when allow accepts the current
// activity and the phase is running (or not recorded). It reports whether
// it wrote.
func (h *StatusHandler) SetHarnessErrorIf(reason string, allow func(state.Activity) bool) (bool, error) {
	return h.SetHarnessFailureIf(state.ActivityHarnessError, reason, allow)
}

// SetHarnessFailureIf records a live-harness failure activity (harness_error,
// quota_exhausted, or degenerate_output) with reason in detail.message, in one
// locked update of agent-info.json, when allow accepts the current activity
// and the phase is running (or not recorded). It reports whether it wrote.
// sciontool init's watchdogs use it (ptone/scion#7858 design §4.2 (2), (3),
// ptone/scion#8911, and ptone/scion#8368); allow lets each watchdog name the
// activities it may replace, and a failure activity already set is never
// replaced when allow rejects it, so the hook path wins and the reason is not
// duplicated.
func (h *StatusHandler) SetHarnessFailureIf(activity state.Activity, reason string, allow func(state.Activity) bool) (bool, error) {
	if !isHarnessFailureActivity(activity) {
		activity = state.ActivityHarnessError
	}
	wrote := false
	err := h.updateWithMessage(func(info map[string]interface{}) bool {
		if phase := stringField(info, "phase"); phase != "" && phase != string(state.PhaseRunning) {
			return false
		}
		current := state.Activity(stringField(info, "activity"))
		if isHarnessFailureActivity(current) || current.IsTerminal() || allow == nil || !allow(current) {
			return false
		}
		applyActivity(info, activity, "")
		applyMessage(info, reason)
		wrote = true
		return true
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// RestoreFromHarnessErrorIf replaces a live-harness failure activity with
// `to`, and drops the reason from detail.message, in one locked update, only
// while the activity is a harness failure activity and its reason is still
// `reason`. sciontool init's first-turn watchdog uses it to retract its own
// report; a failure with any other reason (the hook path's) is left alone. It
// reports whether it wrote.
func (h *StatusHandler) RestoreFromHarnessErrorIf(reason string, to state.Activity) (bool, error) {
	wrote := false
	err := h.update(func(info map[string]interface{}) bool {
		if !isHarnessFailureActivity(state.Activity(stringField(info, "activity"))) || detailMessage(info) != reason {
			return false
		}
		applyActivity(info, to, "")
		applyMessage(info, "")
		wrote = true
		return true
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// HarnessFailureStatusUpdate is the Hub status update that reports a
// live-harness failure activity (harness_error, quota_exhausted, or
// degenerate_output) with reason, shared by the hook path (HubHandler) and
// sciontool init's watchdogs.
func HarnessFailureStatusUpdate(activity state.Activity, reason string) hub.StatusUpdate {
	if !isHarnessFailureActivity(activity) {
		activity = state.ActivityHarnessError
	}
	as := state.AgentState{Phase: state.PhaseRunning, Activity: activity}
	return hub.StatusUpdate{
		Activity: activity,
		Status:   as.DisplayStatus(),
		Message:  reason,
	}
}

// HarnessErrorStatusUpdate is the Hub status update that reports
// harness_error with reason, shared by the hook path (HubHandler) and
// sciontool init's watchdogs.
func HarnessErrorStatusUpdate(reason string) hub.StatusUpdate {
	return HarnessFailureStatusUpdate(state.ActivityHarnessError, reason)
}
