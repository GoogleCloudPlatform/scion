/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"encoding/json"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
)

// InvocationNum returns the raw invocationNum of an Antigravity
// PreInvocation/PostInvocation event. ok is false when the field is absent
// or not numeric. It is the single parser shared by the status handlers and
// the harness-ready turn tracking.
func InvocationNum(ev *hooks.Event) (n int64, ok bool) {
	if ev == nil || ev.Data.Raw == nil {
		return 0, false
	}
	switch v := ev.Data.Raw["invocationNum"].(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, true
		}
	}
	return 0, false
}

// IsContinuationModelStart reports whether ev carries invocationNum >= 1: a
// model call that continues an in-flight turn rather than starting one.
func IsContinuationModelStart(ev *hooks.Event) bool {
	n, ok := InvocationNum(ev)
	return ok && n >= 1
}

// IsTurnStartModelStart reports whether ev is a parent Antigravity
// PreInvocation with invocationNum == 0: the first model call of a turn.
// Antigravity has no prompt-submit or agent-start hook, so this is its
// new-work signal. Sub-agent events, continuations (invocationNum >= 1), a
// missing invocationNum and other dialects are never turn starts.
func IsTurnStartModelStart(ev *hooks.Event) bool {
	if ev == nil || ev.Name != hooks.EventModelStart || ev.Dialect != "antigravity" || isSubagentEvent(ev) {
		return false
	}
	n, ok := InvocationNum(ev)
	return ok && n == 0
}
