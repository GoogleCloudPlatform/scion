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

package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

const (
	// degenerateOutputWatchdogTick is how often the degenerate-output watchdog
	// captures the harness pane and checks for repeated-token collapse.
	degenerateOutputWatchdogTick = 15 * time.Second
	// degenerateOutputConfirmTicks is how many consecutive matching ticks are
	// required before reporting degenerate_output (15-30s sustained).
	degenerateOutputConfirmTicks = 2
	// degenerateOutputMaxSnapshotBytes bounds the raw pane bytes inspected.
	degenerateOutputMaxSnapshotBytes = 32 * 1024
	// degenerateOutputTailMaxLines caps the normalized trailing lines kept.
	degenerateOutputTailMaxLines = 60
	// degenerateOutputTailMaxRunes caps the normalized trailing runes kept.
	degenerateOutputTailMaxRunes = 4096

	// Check 1: special / sentinel model tokens (e.g. <end_of_image>,
	// <end_of_turn>, <|endoftext|>).
	degenerateOutputSpecialTailRunes  = 1024
	degenerateOutputSpecialMinCount   = 12
	degenerateOutputSpecialMinDensity = 0.50

	// Check 2: general repeated-token / n-gram collapse.
	degenerateOutputGeneralTailRunes       = 2048
	degenerateOutputRepeatMinConsecutive   = 25
	degenerateOutputMaxCycleTokens         = 6
	degenerateOutputDominantMinTokens      = 40
	degenerateOutputDominantMinShare       = 0.75
	degenerateOutputDominantMaxUniqueRatio = 0.10
	degenerateOutputMinLongTokenRunes      = 100
	degenerateOutputMinSubstrRunes         = 4
	degenerateOutputMaxSubstrRunes         = 32
	degenerateOutputUnspacedMinDensity     = 0.50

	degenerateOutputReasonSource = "degenerate output"
)

var (
	degenerateANSIRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)
	// specialTokenRe matches piped sentinel tokens (<|endoftext|>) and unpiped
	// underscore-delimited special tokens (<end_of_image>, <end_of_turn>) while
	// excluding bare HTML/XML tags without underscores (such as <wbr> or <div>).
	specialTokenRe = regexp.MustCompile(`<\|[a-zA-Z0-9_]{3,32}\|>|<[a-zA-Z0-9]{0,31}_[a-zA-Z0-9_]{0,31}>`)
)

// runDegenerateOutputWatchdog periodically captures the harness pane and
// reports state.ActivityDegenerateOutput when degenerate repeated-token output
// persists across degenerateOutputConfirmTicks consecutive ticks while the
// harness has no live subprocess work.
func runDegenerateOutputWatchdog(ctx context.Context, cfg harnessWatchdogConfig) {
	if cfg.PaneSnapshot == nil {
		return
	}
	ticks, stop := newWatchdogTicker(cfg, degenerateOutputWatchdogTick)
	defer stop()

	consecutive := 0
	var lastReportedFP string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		if cfg.LocalActivity == nil {
			consecutive = 0
			continue
		}
		activity := cfg.LocalActivity()
		if !isDegenerateOutputReplaceable(activity) {
			consecutive = 0
			continue
		}
		if cfg.LiveWork != nil && cfg.LiveWork() {
			consecutive = 0
			continue
		}
		snap := cfg.PaneSnapshot(ctx)
		reason, fp, ok := detectDegenerateOutput(snap)
		if !ok {
			consecutive = 0
			// Clear stale-tail deduplication once genuine non-empty normal
			// output has replaced the pane tail, so a subsequent collapse into
			// the same saturated tail (identical 4,096-rune fingerprint) can
			// re-fire. Transient empty snapshots (fp == "") keep lastReportedFP
			// intact.
			if fp != "" {
				lastReportedFP = ""
			}
			continue
		}
		if fp == lastReportedFP {
			consecutive = 0
			continue
		}
		consecutive++
		if consecutive < degenerateOutputConfirmTicks {
			continue
		}
		if reportHarnessFailure(ctx, cfg, state.ActivityDegenerateOutput, reason, isDegenerateOutputReplaceable) {
			lastReportedFP = fp
			consecutive = 0
			log.Info("degenerate_output: %s", reason)
		}
	}
}

// isDegenerateOutputReplaceable reports whether the degenerate-output watchdog
// may replace activity: thinking or working only (never executing, idle,
// waiting_for_input, blocked, completed, or an existing failure activity).
func isDegenerateOutputReplaceable(activity state.Activity) bool {
	return activity == state.ActivityThinking || activity == state.ActivityWorking
}

// detectDegenerateOutput inspects a raw tmux pane snapshot for degenerate
// repeated-token output. When detected, it returns a sanitized reason string,
// a content fingerprint of the normalized tail for stale-pane deduplication,
// and ok=true.
func detectDegenerateOutput(raw string) (reason, fingerprint string, ok bool) {
	norm := normalizePaneForDegenerateCheck(raw)
	if norm == "" {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(norm))
	fp := hex.EncodeToString(sum[:8])

	// Check 1: known special/sentinel tokens (fast path, high confidence).
	specialSlice := lastRunes(norm, degenerateOutputSpecialTailRunes)
	if tok, count, matched := detectSpecialTokenLoop(specialSlice); matched {
		detail := fmt.Sprintf("repeated token %q (%dx in tail)", tok, count)
		return handlers.FormatHarnessErrorReason(degenerateOutputReasonSource, detail), fp, true
	}

	// Check 2: general repeated-token / n-gram / unspaced-substring loops.
	generalSlice := lastRunes(norm, degenerateOutputGeneralTailRunes)
	if detail, matched := detectGeneralTokenLoop(generalSlice); matched {
		return handlers.FormatHarnessErrorReason(degenerateOutputReasonSource, detail), fp, true
	}

	return "", fp, false
}

func normalizePaneForDegenerateCheck(raw string) string {
	if len(raw) > degenerateOutputMaxSnapshotBytes {
		raw = trimLeadingBrokenUTF8(raw[len(raw)-degenerateOutputMaxSnapshotBytes:])
	}
	stripped := degenerateANSIRe.ReplaceAllString(raw, "")
	lines := strings.Split(stripped, "\n")
	kept := make([]string, 0, min(len(lines), degenerateOutputTailMaxLines))
	for i := len(lines) - 1; i >= 0 && len(kept) < degenerateOutputTailMaxLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || isDecorativeLine(line) {
			continue
		}
		kept = append(kept, line)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return lastRunes(strings.Join(kept, "\n"), degenerateOutputTailMaxRunes)
}

func trimLeadingBrokenUTF8(s string) string {
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

func lastRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[len(runes)-maxRunes:])
}

// isDecorativeLine reports whether line contains only whitespace, punctuation,
// box-drawing, or symbol characters (no letters or digits) — such as TUI
// borders, table separators (|---|---|), or progress-bar tracks.
func isDecorativeLine(line string) bool {
	for _, r := range line {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func hasAlphaNum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// hasAlphaNumAndVariety reports whether runes contains at least one letter or
// digit and at least two distinct runes. Requiring two distinct runes excludes
// single-character runs (such as 128-char hex-zero digests "0000..." or
// base64 zero-buffer padding "AAAA...") without allocating a string.
func hasAlphaNumAndVariety(runes []rune) bool {
	if len(runes) < 2 {
		return false
	}
	first := runes[0]
	alphaNum := false
	distinct := false
	for _, r := range runes {
		if !alphaNum && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			alphaNum = true
		}
		if r != first {
			distinct = true
		}
		if alphaNum && distinct {
			return true
		}
	}
	return false
}

func countNonSpaceRunes(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

func detectSpecialTokenLoop(slice string) (token string, count int, ok bool) {
	matches := specialTokenRe.FindAllString(slice, -1)
	if len(matches) < degenerateOutputSpecialMinCount {
		return "", 0, false
	}
	counts := make(map[string]int, 4)
	bestTok := ""
	bestCount := 0
	for _, m := range matches {
		if !strings.HasPrefix(m, "<|") {
			innerLen := len(m) - 2
			if innerLen < 3 || innerLen > 32 || !hasAlphaNum(m) {
				continue
			}
		}
		counts[m]++
		if counts[m] > bestCount {
			bestCount = counts[m]
			bestTok = m
		}
	}
	if bestCount < degenerateOutputSpecialMinCount {
		return "", 0, false
	}
	nonSpace := countNonSpaceRunes(slice)
	if nonSpace == 0 {
		return "", 0, false
	}
	tokenRunes := bestCount * utf8.RuneCountInString(bestTok)
	if float64(tokenRunes)/float64(nonSpace) < degenerateOutputSpecialMinDensity {
		return "", 0, false
	}
	return bestTok, bestCount, true
}

func detectGeneralTokenLoop(slice string) (string, bool) {
	rawTokens := strings.Fields(slice)
	if len(rawTokens) == 0 {
		return "", false
	}

	// Check 2c: unspaced repeated substring inside a very long token.
	// Require the matched repeat span to account for at least 50% of
	// non-whitespace runes in the tail window so a single long token embedded
	// in normal output cannot false-positive.
	if nonSpace := countNonSpaceRunes(slice); nonSpace > 0 {
		for _, tok := range rawTokens {
			if utf8.RuneCountInString(tok) >= degenerateOutputMinLongTokenRunes {
				if sub, reps, ok := detectUnspacedRepeat(tok); ok {
					spanRunes := reps * utf8.RuneCountInString(sub)
					if float64(spanRunes)/float64(nonSpace) >= degenerateOutputUnspacedMinDensity {
						return fmt.Sprintf("repeated token %q (%dx consecutively)", sub, reps), true
					}
				}
			}
		}
	}

	// Filter to meaningful tokens (contain at least one letter or digit) so
	// pure punctuation, table dividers, and progress-bar glyphs are ignored.
	tokens := make([]string, 0, len(rawTokens))
	for _, tok := range rawTokens {
		if hasAlphaNum(tok) {
			tokens = append(tokens, tok)
		}
	}
	if len(tokens) < degenerateOutputRepeatMinConsecutive {
		return "", false
	}

	// Check 2a: consecutive identical 1..6-token cycles.
	for k := 1; k <= degenerateOutputMaxCycleTokens; k++ {
		if phrase, reps, ok := detectConsecutiveCycle(tokens, k); ok {
			return fmt.Sprintf("repeated sequence %q (%dx consecutively)", phrase, reps), true
		}
	}

	// Check 2b: single dominant token in a low-entropy tail window.
	if len(tokens) >= degenerateOutputDominantMinTokens {
		counts := make(map[string]int, len(tokens)/2)
		bestTok := ""
		bestCount := 0
		for _, tok := range tokens {
			counts[tok]++
			if utf8.RuneCountInString(tok) >= 3 && counts[tok] > bestCount {
				bestCount = counts[tok]
				bestTok = tok
			}
		}
		uniqueRatio := float64(len(counts)) / float64(len(tokens))
		share := float64(bestCount) / float64(len(tokens))
		if bestTok != "" && share >= degenerateOutputDominantMinShare && uniqueRatio <= degenerateOutputDominantMaxUniqueRatio {
			return fmt.Sprintf("repeated token %q (%d/%d tokens in tail)", bestTok, bestCount, len(tokens)), true
		}
	}

	return "", false
}

func detectConsecutiveCycle(tokens []string, k int) (phrase string, reps int, ok bool) {
	n := len(tokens)
	if n < k*degenerateOutputRepeatMinConsecutive {
		return "", 0, false
	}
	for i := 0; i <= n-k*degenerateOutputRepeatMinConsecutive; i++ {
		// Require at least 3 total runes in the cycle so tiny 1-2 char words
		// alone don't false-positive unless repeated in a longer phrase.
		cycleRunes := 0
		for j := 0; j < k; j++ {
			cycleRunes += utf8.RuneCountInString(tokens[i+j])
		}
		if cycleRunes < 3 {
			continue
		}
		count := 1
		for pos := i + k; pos+k <= n; pos += k {
			match := true
			for j := 0; j < k; j++ {
				if tokens[pos+j] != tokens[i+j] {
					match = false
					break
				}
			}
			if !match {
				break
			}
			count++
		}
		if count >= degenerateOutputRepeatMinConsecutive {
			return strings.Join(tokens[i:i+k], " "), count, true
		}
	}
	return "", 0, false
}

func detectUnspacedRepeat(tok string) (sub string, reps int, ok bool) {
	runes := []rune(tok)
	n := len(runes)
	for unitLen := degenerateOutputMinSubstrRunes; unitLen <= degenerateOutputMaxSubstrRunes; unitLen++ {
		if n < unitLen*degenerateOutputRepeatMinConsecutive {
			break
		}
		for i := 0; i <= n-unitLen*degenerateOutputRepeatMinConsecutive; i++ {
			unit := runes[i : i+unitLen]
			if !hasAlphaNumAndVariety(unit) {
				continue
			}
			count := 1
			for pos := i + unitLen; pos+unitLen <= n; pos += unitLen {
				match := true
				for j := 0; j < unitLen; j++ {
					if runes[pos+j] != unit[j] {
						match = false
						break
					}
				}
				if !match {
					break
				}
				count++
			}
			if count >= degenerateOutputRepeatMinConsecutive {
				return string(unit), count, true
			}
		}
	}
	return "", 0, false
}
