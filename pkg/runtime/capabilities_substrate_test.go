/*
Copyright 2026 The Scion Authors.
*/

package runtime

import "testing"

// The substrate runtime supports interactive attach via /scion/v1/pty
// (SubstrateRuntime.DialPTY) and, when websocket_egress is enabled with
// hub.conduit, via Conduit PTY streams.
func TestHasAttachSupport_SubstrateRuntimeSupported(t *testing.T) {
	if !HasAttachSupport(&SubstrateRuntime{}) {
		t.Error("HasAttachSupport(&SubstrateRuntime{}) = false, want true: substrate supports PTY attach via /scion/v1/pty")
	}
}

// The substrate runtime does not call the async launch hooks, so it must
// opt out of async launch; a runtime without the method keeps the default.
func TestHasAsyncLaunchSupport(t *testing.T) {
	if HasAsyncLaunchSupport(&SubstrateRuntime{}) {
		t.Error("HasAsyncLaunchSupport(&SubstrateRuntime{}) = true, want false: substrate does not call Checkpoint/OnResourceCreated")
	}
	if !HasAsyncLaunchSupport(&MockRuntime{}) {
		t.Error("HasAsyncLaunchSupport(&MockRuntime{}) = false, want true: a runtime without the method is supported")
	}
}
