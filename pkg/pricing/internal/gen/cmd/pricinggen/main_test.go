package main

import (
	"strings"
	"testing"
)

func TestResolveCommitSHA_RejectsMismatch(t *testing.T) {
	urlSHA := "fbb9feb8bde0c38fc91196f5f6d051bbea9d2190"
	url := "https://raw.githubusercontent.com/BerriAI/litellm/" + urlSHA + "/model_prices_and_context_window.json"

	// Auto-detect from URL when -commit is omitted.
	got, err := resolveCommitSHA(url, "")
	if err != nil || got != urlSHA {
		t.Fatalf("resolveCommitSHA(url, '') = (%q, %v), want (%q, nil)", got, err, urlSHA)
	}

	// Matching -commit succeeds.
	got, err = resolveCommitSHA(url, urlSHA)
	if err != nil || got != urlSHA {
		t.Fatalf("resolveCommitSHA(url, matching) = (%q, %v), want (%q, nil)", got, err, urlSHA)
	}

	// Disagreeing -commit fails explicitly (rev4 O6).
	otherSHA := "1111111111111111111111111111111111111111"
	if _, err := resolveCommitSHA(url, otherSHA); err == nil || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("expected commit mismatch error, got %v", err)
	}

	// Local file without -commit fails.
	if _, err := resolveCommitSHA("/tmp/litellm.json", ""); err == nil {
		t.Fatal("expected error for local file without -commit")
	}
}
