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

// SubstrateRuntime implements the async launch hooks (Checkpoint,
// OnResourceCreated, Progress, DeleteResource, ResourceAbsent), so it must
// support async launch; a runtime opting out via AsyncLaunchUnsupportedRuntime
// still returns false, and a runtime without the method keeps the default.
type fakeAsyncUnsupportedRuntime struct {
	*MockRuntime
}

func (*fakeAsyncUnsupportedRuntime) AsyncLaunchUnsupported() bool { return true }

func TestHasAsyncLaunchSupport(t *testing.T) {
	if !HasAsyncLaunchSupport(&SubstrateRuntime{}) {
		t.Error("HasAsyncLaunchSupport(&SubstrateRuntime{}) = false, want true: substrate calls Checkpoint/OnResourceCreated and implements DeleteResource")
	}
	if HasAsyncLaunchSupport(&fakeAsyncUnsupportedRuntime{MockRuntime: &MockRuntime{}}) {
		t.Error("HasAsyncLaunchSupport(fakeAsyncUnsupportedRuntime) = true, want false")
	}
	if !HasAsyncLaunchSupport(&MockRuntime{}) {
		t.Error("HasAsyncLaunchSupport(&MockRuntime{}) = false, want true: a runtime without the method is supported")
	}
}
