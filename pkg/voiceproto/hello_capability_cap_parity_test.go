package voiceproto

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// TestMaxHelloCapabilitiesMatchesWebClient guards against the Go and TypeScript
// session.hello capability caps drifting apart (the web client silently drops
// capabilities past its cap).
func TestMaxHelloCapabilitiesMatchesWebClient(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "client", "voice-protocol.ts"))
	if err != nil {
		t.Skipf("web client source not available: %v", err)
	}
	m := regexp.MustCompile(`export const MAX_HELLO_CAPABILITIES = (\d+);`).FindSubmatch(src)
	if m == nil {
		t.Fatal("MAX_HELLO_CAPABILITIES not found in web/src/client/voice-protocol.ts")
	}
	got, _ := strconv.Atoi(string(m[1]))
	if got != MaxHelloCapabilities {
		t.Fatalf("web MAX_HELLO_CAPABILITIES = %d, Go MaxHelloCapabilities = %d; keep them equal", got, MaxHelloCapabilities)
	}
}
