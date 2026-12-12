package main

import (
	"strings"
	"testing"
)

func TestReadUserAPasswordFromReader(t *testing.T) {
	pw, err := readUserAPasswordFromReader(strings.NewReader("super-secret-pass\r\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pw != "super-secret-pass" {
		t.Errorf("got %q, want %q", pw, "super-secret-pass")
	}

	pw, err = readUserAPasswordFromReader(strings.NewReader("line-feed-only\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pw != "line-feed-only" {
		t.Errorf("got %q, want %q", pw, "line-feed-only")
	}

	for _, empty := range []string{"", "\n", "\r\n", "   \t\n"} {
		if _, err := readUserAPasswordFromReader(strings.NewReader(empty)); err == nil {
			t.Errorf("expected error for empty/whitespace input %q", empty)
		}
	}
}
