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

package messages

import (
	"strings"
	"unicode"
)

// MaxMentionRecipients caps the number of mention recipients to avoid spam.
const MaxMentionRecipients = 10

// DedupMentionNames unions any number of mention-name lists, deduplicating
// case-insensitively while preserving first-seen order (earlier lists win
// the earlier position — callers that want explicit/caller-supplied names to
// take precedence over body-extracted ones should pass them first). Shared
// by the hub's fan-out (union of explicit and body mentions) and the CLI.
func DedupMentionNames(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, list := range lists {
		for _, name := range list {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			lower := strings.ToLower(name)
			if seen[lower] {
				continue
			}
			seen[lower] = true
			out = append(out, name)
		}
	}
	return out
}

// MentionResult represents the outcome of a single mention fan-out attempt.
//
// Status is one of: "delivered", "held" (queued for a suspended agent until
// resume), "deferred" (saved for a reincarnating agent's catch-up), "not_found",
// "error" (the original set), or — for agent-authored mention fan-out —
// "suppressed" (blocked by the per-pair loop-protection cap), "unauthorized"
// (the recipient denied the sender a DM), "rate_limited" (the sender's
// aggregate send budget was exhausted mid-fan-out), "ambiguous" (dispatch may
// or may not have succeeded, mirroring AgentDMAmbiguous), or "timeout" (the
// aggregate fan-out deadline elapsed). "deduplicated" is a *response* status
// for an old CLI's redundant follow-up mention POST, not a MentionResult status.
type MentionResult struct {
	Slug   string `json:"slug"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"` // human-readable reason on failure

	// AgentPhase is the mentioned agent's lifecycle phase at delivery time
	// (e.g. "running", "stopped", "suspended"). Additive field: old clients
	// that decode this struct simply ignore it.
	AgentPhase string `json:"agent_phase,omitempty"`

	// SuspendReason records why the target agent was suspended (e.g. "user",
	// "idle", "stalled") when AgentPhase is "suspended".
	SuspendReason string `json:"suspend_reason,omitempty"`

	// Interrupted reports whether a requested interrupt actually applied to
	// this mentioned recipient (ptone/scion#2832). Present only when the
	// sender requested interrupt=true and the mention was delivered: true
	// means the broker received an interrupt dispatch; false means the
	// interrupt was downgraded to a normal queued/buffered delivery.
	Interrupted *bool `json:"interrupted,omitempty"`
}

// MentionOptions configures optional mention extraction and translation
// behavior. The zero value preserves the default (experiment-off) behavior.
type MentionOptions struct {
	// CodeSpanMentions, when true, promotes a standalone single-mention inline
	// code span (such as `@coordinator` or `@user@example.com`) on a prose line
	// to a mention, excluding fenced code blocks, '>' blockquote lines,
	// multi-token code spans, escaped backticks, and slash-containing tokens.
	CodeSpanMentions bool
}

// ExtractMentions scans message text for @name tokens and returns a deduplicated
// list of mentioned names (without the @ prefix). Trailing punctuation (except
// underscores and hyphens) and trailing possessive suffixes ('s and ’s) are
// stripped from each token.
//
// An @ preceded by a non-whitespace character (e.g. inside an email address like
// user@example.com) is not treated as a mention trigger. Tokens starting with
// "@.", "@/" (relative or absolute paths such as @./foo or @/etc/hosts), or
// "@-" (prose hyphenations such as @-mentioning) and bare numeric or
// hexadecimal ID tokens (such as @10, @5aaf533a, or a 40-char commit SHA) are
// ignored.
func ExtractMentions(text string) []string {
	var mentions []string
	seen := make(map[string]bool)
	for _, word := range strings.Fields(text) {
		if !strings.HasPrefix(word, "@") {
			continue
		}
		raw := strings.TrimPrefix(word, "@")
		if hasIgnoredMentionPrefix(raw) {
			continue
		}
		name := trimMentionPunct(raw)
		if name == "" || hasIgnoredMentionPrefix(name) || isNumericOrHexToken(name) {
			continue
		}
		lower := strings.ToLower(name)
		if !seen[lower] {
			seen[lower] = true
			mentions = append(mentions, name)
		}
	}
	return mentions
}

// hasIgnoredMentionPrefix reports whether a post-'@' token starts with a
// prefix that cannot begin an agent slug: path prefixes ("." or "/") or a
// leading hyphen ("-", as in prose like "@-mentioning").
func hasIgnoredMentionPrefix(s string) bool {
	return strings.HasPrefix(s, ".") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "-")
}

// minHexIDLength is the minimum length of a bare hexadecimal token (such as a
// 7-char git short SHA, 8-char short ID like 5aaf533a, or 40-char commit SHA)
// that is ignored as a non-mention literal. Shorter tokens containing letters
// (such as "abe", "ada", "e2e", "be1", "cafe") remain valid mention candidates.
const minHexIDLength = 7

// isNumericOrHexToken reports whether s is a bare numeric token (all ASCII
// digits, e.g. "10") or a bare hexadecimal ID/SHA token (at least
// minHexIDLength ASCII hex digits, e.g. "5aaf533a" or a 40-character commit
// SHA). Such tokens appear routinely in prose as counts, indices, or commit/ID
// citations and should not be treated as @mention candidates.
func isNumericOrHexToken(s string) bool {
	if len(s) == 0 {
		return false
	}
	allDigits := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			continue
		}
		allDigits = false
		isHexLetter := (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHexLetter {
			return false
		}
	}
	return allDigits || len(s) >= minHexIDLength
}

// ExtractMentionsWithOptions is ExtractMentions with configurable options.
// When opts.CodeSpanMentions is false, it is identical to ExtractMentions.
// When opts.CodeSpanMentions is true, fenced code blocks, '>' blockquote lines,
// and non-qualifying inline code spans are ignored while standalone
// single-mention inline code spans on prose lines are promoted to mentions.
func ExtractMentionsWithOptions(text string, opts MentionOptions) []string {
	if !opts.CodeSpanMentions {
		return ExtractMentions(text)
	}
	return ExtractMentions(stripNonProseSpansWithOptions(text, opts))
}

// ExtractProseMentions is like ExtractMentions but, for agent-authored
// bodies, ignores @-tokens that appear inside fenced code blocks (three or
// more backticks or tildes, from the opening fence through the matching
// closing fence or EOF), inline backtick-delimited code spans, and lines
// whose first non-space character is '>' (quoted/blockquote lines). Agents
// paste logs, diffs, and quoted transcripts far more often than humans do,
// and an @-token inside one of those is not a deliberate address.
//
// Human chat continues to use ExtractMentions unchanged — this function is
// only used for agent-authored sends.
func ExtractProseMentions(text string) []string {
	return ExtractProseMentionsWithOptions(text, MentionOptions{})
}

// ExtractProseMentionsWithOptions is ExtractProseMentions with configurable
// options (such as CodeSpanMentions).
func ExtractProseMentionsWithOptions(text string, opts MentionOptions) []string {
	return ExtractMentions(stripNonProseSpansWithOptions(text, opts))
}

// ExtractWrappedMentions scans message text for @name and @email mention
// tokens, including mentions wrapped in common punctuation or markdown (such
// as (@user), **@user**, *@user*, _@user_, ~~@user~~, "@user", [@user], or
// FYI:@user), returning deduplicated names without the leading @.
//
// An @ preceded by a letter, digit, hyphen, @, backtick, or intraword
// underscore (such as inside user@example.com, `@user`, or foo_@bar) is not
// treated as a mention trigger. Agent @mention routing continues to use
// ExtractMentions / ExtractProseMentions unchanged.
func ExtractWrappedMentions(text string) []string {
	runes := []rune(text)
	var mentions []string
	seen := make(map[string]bool)
	for i := 0; i < len(runes); {
		if runes[i] != '@' {
			i++
			continue
		}
		leadingUnderscores, ok := wrappedMentionStart(runes, i)
		if !ok {
			i++
			continue
		}
		end := scanWrappedMentionEnd(runes, i+1)
		name := string(runes[i+1 : end])
		for k := 0; k < leadingUnderscores && strings.HasSuffix(name, "_"); k++ {
			name = strings.TrimSuffix(name, "_")
		}
		name = trimMentionPunct(name)
		if name != "" && !hasIgnoredMentionPrefix(name) && !isNumericOrHexToken(name) {
			lower := strings.ToLower(name)
			if !seen[lower] {
				seen[lower] = true
				mentions = append(mentions, name)
			}
		}
		if end > i+1 {
			i = end
		} else {
			i++
		}
	}
	return mentions
}

// ExtractProseWrappedMentions is ExtractWrappedMentions over prose only:
// fenced code blocks, inline backtick code spans, and '>' blockquote lines
// are skipped via stripNonProseSpans.
func ExtractProseWrappedMentions(text string) []string {
	return ExtractProseWrappedMentionsWithOptions(text, MentionOptions{})
}

// ExtractProseWrappedMentionsWithOptions is ExtractProseWrappedMentions with
// configurable options (such as CodeSpanMentions).
func ExtractProseWrappedMentionsWithOptions(text string, opts MentionOptions) []string {
	return ExtractWrappedMentions(stripNonProseSpansWithOptions(text, opts))
}

func isWrappedWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func wrappedMentionStart(runes []rune, atIdx int) (leadingUnderscores int, ok bool) {
	if atIdx == 0 {
		return 0, true
	}
	prev := runes[atIdx-1]
	if prev == '_' {
		j := atIdx - 1
		for j >= 0 && runes[j] == '_' {
			j--
		}
		if j >= 0 && (isWrappedWordRune(runes[j]) || runes[j] == '@' || runes[j] == '`') {
			return 0, false
		}
		return atIdx - 1 - j, true
	}
	if isWrappedWordRune(prev) || prev == '@' || prev == '`' {
		return 0, false
	}
	return 0, true
}

func scanWrappedMentionEnd(runes []rune, start int) int {
	sawAt := false
	i := start
	for i < len(runes) {
		r := runes[i]
		if isWrappedWordRune(r) {
			i++
			continue
		}
		if (r == '.' || r == '+') && i > start && i+1 < len(runes) && isWrappedWordRune(runes[i+1]) {
			i++
			continue
		}
		if r == '@' && !sawAt && i > start && i+1 < len(runes) && isWrappedWordRune(runes[i+1]) {
			sawAt = true
			i++
			continue
		}
		break
	}
	return i
}

// stripNonProseSpans blanks fenced code blocks, inline code spans, and
// blockquote lines with spaces, preserving every other character (including
// newlines) so that ExtractMentions' word-boundary scanning is unaffected
// outside the stripped spans.
func stripNonProseSpans(text string) string {
	return stripNonProseSpansWithOptions(text, MentionOptions{})
}

func stripNonProseSpansWithOptions(text string, opts MentionOptions) string {
	lines := strings.Split(text, "\n")
	prose := proseLines(lines)
	for i, line := range lines {
		if !prose[i] {
			lines[i] = blankString(line)
			continue
		}
		if opts.CodeSpanMentions {
			lines[i] = promoteOrStripInlineBackticks(line)
		} else {
			lines[i] = stripInlineBackticks(line)
		}
	}
	return strings.Join(lines, "\n")
}

// proseLines reports, for each line, whether it is a prose line: not part
// of a fenced code block (opening fence, content, or closing fence) and not
// a blockquote line. Inline code spans within a prose line are handled
// separately (see inlineCodeSpans). Shared by stripNonProseSpans and
// RewriteAgentMentions so both skip exactly the same lines.
func proseLines(lines []string) []bool {
	prose := make([]bool, len(lines))
	var fenceChar byte // '`' or '~' while inside a fence, 0 otherwise.
	var fenceLen int   // length of the run that opened the current fence.
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if fenceChar != 0 {
			// The same ≤3-column indentation rule that gates an opener
			// (below) also gates a closer: a candidate closing run indented
			// 4 or more columns is an indented code block, i.e. still
			// fence content, not a close.
			if fenceIndentWidth(line) <= 3 && closesFence(trimmed, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		// CommonMark allows at most 3 columns of leading indentation before
		// a fence opener; 4 or more makes it an indented code block instead,
		// which this function does not otherwise special-case, so such a
		// line is left as ordinary prose rather than starting a fence.
		if ch, length, ok := openingFence(trimmed); ok && fenceIndentWidth(line) <= 3 {
			fenceChar = ch
			fenceLen = length
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		prose[i] = true
	}
	return prose
}

// fenceIndentWidth returns line's leading indentation width in columns, the
// quantity CommonMark actually gates fence openers and closers on: a space
// is one column, and a tab advances to the next multiple of 4 (CommonMark's
// tab-stop rule), not one column per tab character. Indentation of 4 or more
// columns makes a line an indented code block instead of a fence boundary.
func fenceIndentWidth(line string) int {
	width := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			width++
		case '\t':
			width += 4 - (width % 4)
		default:
			return width
		}
	}
	return width
}

// openingFence reports whether trimmed opens a fenced code block: a run of
// 3 or more backticks or tildes at the start of the line. An info string
// (e.g. "go" in "```go") may follow on the opening line — CommonMark allows
// that on the opener but not the closer, which is exactly what distinguishes
// them (see closesFence).
func openingFence(trimmed string) (ch byte, length int, ok bool) {
	if trimmed == "" {
		return 0, 0, false
	}
	c := trimmed[0]
	if c != '`' && c != '~' {
		return 0, 0, false
	}
	n := runLength(trimmed, c)
	if n < 3 {
		return 0, 0, false
	}
	// A backtick fence's info string may not itself contain a backtick per
	// CommonMark — that is precisely what lets the parser tell an opening
	// fence apart from an inline code span starting on the same line. A
	// tilde fence has no such restriction, since tildes and backticks don't
	// collide.
	if c == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return c, n, true
}

// closesFence reports whether trimmed validly closes a fence that was opened
// by a run of fenceLen fenceChar runes: nothing but a run of fenceChar at
// least fenceLen long, optionally followed by trailing whitespace, and
// nothing else. Two things this rules out, both real bugs a naive
// strings.HasPrefix match has: (1) a shorter run than the opener (a run of
// two backticks cannot close a block opened by a run of three, and a run of
// three cannot close one opened by a run of four); (2) a line with an info
// string or any other trailing content — a fenced code block containing a
// nested, language-tagged fence line as literal text is code, not a closing
// fence, because a closing fence carries no info string.
func closesFence(trimmed string, fenceChar byte, fenceLen int) bool {
	if trimmed == "" {
		return false
	}
	if trimmed[0] != fenceChar {
		return false
	}
	n := runLength(trimmed, fenceChar)
	if n < fenceLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

// runLength returns the length of the leading run of byte c in s.
func runLength(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// blankString replaces every byte of s with a space, so line length (and
// therefore any surrounding structure) is preserved while removing content.
func blankString(s string) string {
	return strings.Repeat(" ", len(s))
}

// stripInlineBackticks blanks backtick-delimited code spans within a single
// line, honouring run length the way CommonMark inline code spans do: a
// span opened by a run of N backticks is closed only by the next run of
// exactly N backticks, so a span opened and closed with a run of two
// backticks (used to wrap a literal single backtick inside the span) is not
// mis-closed by that inner single backtick. A backtick run with no matching
// closing run on the same line is not a code span at all — per CommonMark it
// is left as literal text, so an @-mention elsewhere on that line (before or
// after the stray backtick run) is still extracted. This function does not
// look across lines for a closing run.
//
// Known deviation: a blanked span is replaced with spaces (blankRunes), so a
// mention with no whitespace of its own before an adjacent span — e.g.
// "`x`@bar" — is still extracted, identically to how it would be if a space
// had been there instead of the span. This over-extracts relative to a
// strict CommonMark word-boundary reading in that one specific adjacency; it
// may occasionally treat an adjacent @-token as a mention that a stricter
// reading would suppress. It is consistent with the rest of this file's
// whitespace-preserving blanking strategy (used for fences and blockquotes
// too, for the same reason: it is simpler and safer than tracking a separate
// placeholder rune that must itself not introduce or remove a boundary).
func stripInlineBackticks(line string) string {
	runes := []rune(line)
	for _, span := range inlineCodeSpans(runes) {
		blankRunes(runes, span[0], span[1])
	}
	return string(runes)
}

// promoteOrStripInlineBackticks handles inline code spans on a prose line when
// MentionOptions.CodeSpanMentions is enabled: spans that have valid non-word
// boundaries and whose trimmed inner content is an exact single mention
// (@<slug> or @<local>@<domain>) are replaced with " @<token> " so downstream
// extractors see them in their original position; all other inline code spans
// are blanked with spaces.
func promoteOrStripInlineBackticks(line string) string {
	runes := []rune(line)
	spans := inlineCodeSpans(runes)
	if len(spans) == 0 {
		return line
	}
	var b strings.Builder
	b.Grow(len(line) + 8)
	pos := 0
	for _, span := range spans {
		b.WriteString(string(runes[pos:span[0]]))
		if codeSpanHasValidBoundaries(runes, span[0], span[1]) {
			if token, ok := parseCodeSpanMention(codeSpanInner(runes, span[0], span[1])); ok {
				b.WriteByte(' ')
				b.WriteByte('@')
				b.WriteString(token)
				b.WriteByte(' ')
				pos = span[1]
				continue
			}
		}
		for k := span[0]; k < span[1]; k++ {
			b.WriteByte(' ')
		}
		pos = span[1]
	}
	b.WriteString(string(runes[pos:]))
	return b.String()
}

// codeSpanInner returns the raw content inside an inline code span [start, end)
// after stripping its matching opening and closing backtick runs.
func codeSpanInner(runes []rune, start, end int) string {
	n := 0
	for start+n < end && runes[start+n] == '`' {
		n++
	}
	if start+n >= end-n {
		return ""
	}
	return string(runes[start+n : end-n])
}

// parseCodeSpanMention checks whether inner (the text inside an inline code
// span) is, after optional leading/trailing ASCII space or tab trimming, an
// exact single mention token: either @<slug> or @<local>@<domain>, with no
// embedded newlines, no '/', no trailing '.', and no extra code punctuation.
func parseCodeSpanMention(inner string) (string, bool) {
	if strings.ContainsAny(inner, "\r\n") {
		return "", false
	}
	trimmed := strings.Trim(inner, " \t")
	if len(trimmed) < 2 || trimmed[0] != '@' {
		return "", false
	}
	token := trimmed[1:]
	atIdx := strings.IndexByte(token, '@')
	if atIdx >= 0 {
		local := token[:atIdx]
		domain := token[atIdx+1:]
		if !isValidCodeSpanEmailLocal(local) || !isValidCodeSpanSlug(domain) {
			return "", false
		}
		return token, true
	}
	if !isValidCodeSpanSlug(token) || isNumericOrHexToken(token) {
		return "", false
	}
	return token, true
}

func isASCIIWordOrUnderscore(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// IsMentionableHandle reports whether handle matches the ASCII mention token
// grammar ([a-zA-Z0-9_](?:[\w.+-]*[a-zA-Z0-9_-])?) and is not a bare numeric
// or hex ID token that ExtractMentions ignores. Mirrors TS isMentionableHandle
// (web/src/components/shared/chat/prose-mentions.ts).
func IsMentionableHandle(handle string) bool {
	if len(handle) == 0 || isNumericOrHexToken(handle) {
		return false
	}
	if !isASCIIWordOrUnderscore(handle[0]) {
		return false
	}
	if len(handle) == 1 {
		return true
	}
	last := handle[len(handle)-1]
	if !isASCIIWordOrUnderscore(last) && last != '-' {
		return false
	}
	for i := 1; i < len(handle)-1; i++ {
		b := handle[i]
		if !isASCIIWordOrUnderscore(b) && b != '.' && b != '+' && b != '-' {
			return false
		}
	}
	return true
}

func isValidCodeSpanSlug(s string) bool {
	if len(s) == 0 || !isASCIIWordOrUnderscore(s[0]) || s[len(s)-1] == '.' {
		return false
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !isASCIIWordOrUnderscore(b) && b != '-' && b != '.' {
			return false
		}
	}
	return true
}

func isValidCodeSpanEmailLocal(s string) bool {
	if len(s) == 0 || !isASCIIWordOrUnderscore(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !isASCIIWordOrUnderscore(b) && b != '-' && b != '.' && b != '+' {
			return false
		}
	}
	return true
}

// codeSpanHasValidBoundaries reports whether an inline code span at [start, end)
// is not immediately adjacent to a word character or '@' (e.g. foo`@bar` or
// `@bar`foo). Markdown emphasis underscores (`_`@alice`_`) are permitted when
// they are not preceded/followed by word characters.
func codeSpanHasValidBoundaries(runes []rune, start, end int) bool {
	if start > 0 {
		prev := runes[start-1]
		if prev == '_' {
			j := start - 1
			for j >= 0 && runes[j] == '_' {
				j--
			}
			if j >= 0 && (isWrappedWordRune(runes[j]) || runes[j] == '@') {
				return false
			}
		} else if isWrappedWordRune(prev) || prev == '@' {
			return false
		}
	}
	if end < len(runes) {
		next := runes[end]
		if next == '_' {
			j := end
			for j < len(runes) && runes[j] == '_' {
				j++
			}
			if j < len(runes) && (isWrappedWordRune(runes[j]) || runes[j] == '@') {
				return false
			}
		} else if isWrappedWordRune(next) || next == '@' {
			return false
		}
	}
	return true
}

// isEscapedAt reports whether runes[idx] is preceded by an odd number of
// consecutive backslashes.
func isEscapedAt(runes []rune, idx int) bool {
	bs := 0
	for j := idx - 1; j >= 0 && runes[j] == '\\'; j-- {
		bs++
	}
	return bs%2 == 1
}

// inlineCodeSpans returns the [start, end) rune bounds of every
// backtick-delimited code span in runes, using the CommonMark run-length
// matching described on stripInlineBackticks and honoring odd-backslash
// escapes on opening backticks. Shared by stripInlineBackticks,
// promoteOrStripInlineBackticks, ReplaceProseMention, and RewriteAgentMentions
// so all skip/inspect the exact same spans.
func inlineCodeSpans(runes []rune) [][2]int {
	var spans [][2]int
	i := 0
	for i < len(runes) {
		if runes[i] != '`' {
			i++
			continue
		}
		if isEscapedAt(runes, i) {
			// An odd number of preceding backslashes escapes this backtick so
			// it is literal text, not a code span opener (CommonMark §6.1).
			i++
			continue
		}
		openStart := i
		openLen := 0
		for i < len(runes) && runes[i] == '`' {
			openLen++
			i++
		}

		closeStart, closeEnd := findBacktickRun(runes, i, openLen)
		if closeStart == -1 {
			// No matching closing run on this line: per CommonMark, an
			// unmatched backtick run is not a code span delimiter at all —
			// it is literal text. Leave it (and everything after it)
			// untouched and keep scanning from where the run ended, rather
			// than treating the rest of the line as code.
			continue
		}
		spans = append(spans, [2]int{openStart, closeEnd})
		i = closeEnd
	}
	return spans
}

// findBacktickRun scans runes starting at from for the next run of
// backticks whose length equals want, returning its [start, end) bounds, or
// (-1, -1) if none exists. Runs of a different length are skipped over (they
// are literal backticks inside the span, per CommonMark), not treated as a
// close.
func findBacktickRun(runes []rune, from, want int) (start, end int) {
	i := from
	for i < len(runes) {
		if runes[i] != '`' {
			i++
			continue
		}
		runStart := i
		runLen := 0
		for i < len(runes) && runes[i] == '`' {
			runLen++
			i++
		}
		if runLen == want {
			return runStart, i
		}
	}
	return -1, -1
}

// blankRunes overwrites out[start:end] with spaces.
func blankRunes(out []rune, start, end int) {
	for i := start; i < end; i++ {
		out[i] = ' '
	}
}

// IsLeadingMention reports whether text begins with an @-mention token
// whose extracted name matches firstMentionName (case-insensitive).
// The extraction uses the same rules as ExtractMentions: TrimPrefix "@"
// followed by trimMentionPunct.
//
// This is used to detect the "leading @-mention override" pattern where
// a message starting with @agent-name signals explicit address override
// rather than additive mention routing.
func IsLeadingMention(text, firstMentionName string) bool {
	return IsLeadingMentionWithOptions(text, firstMentionName, MentionOptions{})
}

// IsLeadingMentionWithOptions is IsLeadingMention with configurable options.
// When opts.CodeSpanMentions is true, a leading standalone single-mention
// inline code span (such as "`@alice` please check" or "“@alice“, check")
// on the first non-empty prose line also counts as a leading mention.
func IsLeadingMentionWithOptions(text, firstMentionName string, opts MentionOptions) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	if strings.HasPrefix(fields[0], "@") {
		raw := strings.TrimPrefix(fields[0], "@")
		if hasIgnoredMentionPrefix(raw) {
			return false
		}
		name := trimMentionPunct(raw)
		return name != "" && !hasIgnoredMentionPrefix(name) && !isNumericOrHexToken(name) && strings.EqualFold(name, firstMentionName)
	}
	if !opts.CodeSpanMentions {
		return false
	}
	// Check whether the first non-empty line is a prose line whose leading
	// non-whitespace token is a qualifying single-mention inline code span.
	lines := strings.Split(text, "\n")
	prose := proseLines(lines)
	for i, line := range lines {
		trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
		if trimmed == "" {
			continue
		}
		if !prose[i] {
			return false
		}
		runes := []rune(trimmed)
		spans := inlineCodeSpans(runes)
		if len(spans) == 0 || spans[0][0] != 0 {
			return false
		}
		if !codeSpanHasValidBoundaries(runes, spans[0][0], spans[0][1]) {
			return false
		}
		token, ok := parseCodeSpanMention(codeSpanInner(runes, spans[0][0], spans[0][1]))
		return ok && strings.EqualFold(token, firstMentionName)
	}
	return false
}

// AgentInfo holds the minimal agent data needed for mention resolution.
type AgentInfo struct {
	Slug string
	Name string
}

// ResolveMentions validates mention slugs against a set of known agents,
// deduplicates, excludes the primary recipient, and caps at MaxMentionRecipients.
// It returns a MentionResult for each input slug.
func ResolveMentions(mentionNames []string, knownAgents []AgentInfo, primaryRecipientSlug string) []MentionResult {
	if len(mentionNames) == 0 {
		return nil
	}

	// Build lookup map: lowercase slug -> original slug
	lookup := make(map[string]string, len(knownAgents))
	for _, a := range knownAgents {
		lookup[strings.ToLower(a.Slug)] = a.Slug
	}

	primaryLower := strings.ToLower(strings.TrimPrefix(primaryRecipientSlug, "agent:"))

	var results []MentionResult
	seen := make(map[string]bool)
	seen[primaryLower] = true // skip primary recipient
	deliveredCount := 0

	for _, name := range mentionNames {
		lower := strings.ToLower(name)
		if seen[lower] {
			continue
		}
		seen[lower] = true

		slug, ok := lookup[lower]
		if !ok {
			results = append(results, MentionResult{
				Slug:   name,
				Status: "not_found",
				Error:  "no matching agent in this project",
			})
			continue
		}

		if deliveredCount >= MaxMentionRecipients {
			results = append(results, MentionResult{
				Slug:   slug,
				Status: "error",
				Error:  "mention recipient cap reached",
			})
			continue
		}

		results = append(results, MentionResult{
			Slug:   slug,
			Status: "delivered",
		})
		deliveredCount++
	}

	return results
}

// DeliveredSlugs returns only the slugs from results that were successfully delivered.
func DeliveredSlugs(results []MentionResult) []string {
	var slugs []string
	for _, r := range results {
		if r.Status == "delivered" {
			slugs = append(slugs, r.Slug)
		}
	}
	return slugs
}

// agentMentionPrefix is the recipient-syntax prefix that agents sometimes
// carry into an @-mention (for example "@agent:hub-ops").
const agentMentionPrefix = "@agent:"

// agentMentionSlug reports whether word, a whitespace-delimited token, is an
// @-mention written in recipient syntax ("@agent:<slug>") with a non-empty
// slug, and returns that slug with trailing punctuation trimmed the same way
// ExtractMentions trims a name. A bare "@agent:" with no slug is not a match.
func agentMentionSlug(word string) (string, bool) {
	if !strings.HasPrefix(word, agentMentionPrefix) {
		return "", false
	}
	slug := trimMentionPunct(word[len(agentMentionPrefix):])
	if slug == "" {
		return "", false
	}
	return slug, true
}

// trimMentionPunct strips trailing punctuation (except underscores and
// hyphens) and a trailing possessive suffix ('s or ’s, case-insensitive)
// from a mention name.
func trimMentionPunct(name string) string {
	name = trimTrailingMentionPunct(name)
	name = trimPossessiveSuffix(name)
	return trimTrailingMentionPunct(name)
}

func trimTrailingMentionPunct(name string) string {
	return strings.TrimRightFunc(name, func(r rune) bool {
		return unicode.IsPunct(r) && r != '_' && r != '-'
	})
}

func trimPossessiveSuffix(name string) string {
	if len(name) < 2 {
		return name
	}
	last := name[len(name)-1]
	if last != 's' && last != 'S' {
		return name
	}
	stem := name[:len(name)-1]
	if strings.HasSuffix(stem, "'") {
		return stem[:len(stem)-1]
	}
	if strings.HasSuffix(stem, "\u2019") {
		return stem[:len(stem)-len("\u2019")]
	}
	return name
}

// ReplaceProseMention replaces standalone @oldName mention tokens with @newName
// across prose lines in text, matching case-insensitively while leaving fenced
// code blocks, inline backtick code spans, and '>' blockquote lines unchanged.
func ReplaceProseMention(text, oldName, newName string) string {
	return ReplaceProseMentionWithOptions(text, oldName, newName, MentionOptions{})
}

// ReplaceProseMentionWithOptions is ReplaceProseMention with configurable
// options. When opts.CodeSpanMentions is true, a standalone single-mention
// inline code span matching @oldName (e.g. `@user@example.com`) has its inner
// mention token replaced with @newName while preserving the code span wrapper.
func ReplaceProseMentionWithOptions(text, oldName, newName string, opts MentionOptions) string {
	if oldName == "" {
		return text
	}
	needleLower := "@" + strings.ToLower(oldName)
	if !strings.Contains(strings.ToLower(text), needleLower) {
		return text
	}
	targetRunes := []rune(strings.ToLower(oldName))
	replacementRunes := []rune("@" + newName)

	lines := strings.Split(text, "\n")
	prose := proseLines(lines)
	for i, line := range lines {
		if prose[i] && strings.Contains(strings.ToLower(line), needleLower) {
			lines[i] = replaceProseMentionInLineWithOptions(line, targetRunes, replacementRunes, opts.CodeSpanMentions)
		}
	}
	return strings.Join(lines, "\n")
}

func replaceProseMentionInLineWithOptions(line string, targetLower, replacement []rune, codeSpanMentions bool) string {
	runes := []rune(line)
	spans := inlineCodeSpans(runes)
	inCode := make([]bool, len(runes))
	// Map span start -> replacement runes for qualifying code-span mentions.
	var spanRewrites map[int][2]int
	targetStr := string(targetLower)
	for _, span := range spans {
		if codeSpanMentions && codeSpanHasValidBoundaries(runes, span[0], span[1]) {
			if token, ok := parseCodeSpanMention(codeSpanInner(runes, span[0], span[1])); ok && strings.EqualFold(token, targetStr) {
				if spanRewrites == nil {
					spanRewrites = make(map[int][2]int)
				}
				spanRewrites[span[0]] = span
				continue
			}
		}
		for k := span[0]; k < span[1]; k++ {
			inCode[k] = true
		}
	}

	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); {
		if span, ok := spanRewrites[i]; ok {
			// Preserve backticks and any surrounding whitespace inside the span,
			// replacing only the @oldName token with @newName.
			n := 0
			for span[0]+n < span[1] && runes[span[0]+n] == '`' {
				n++
			}
			innerStart := span[0] + n
			innerEnd := span[1] - n
			tokStart := innerStart
			for tokStart < innerEnd && (runes[tokStart] == ' ' || runes[tokStart] == '\t') {
				tokStart++
			}
			tokEnd := innerEnd
			for tokEnd > tokStart && (runes[tokEnd-1] == ' ' || runes[tokEnd-1] == '\t') {
				tokEnd--
			}
			out = append(out, runes[span[0]:tokStart]...)
			out = append(out, replacement...)
			out = append(out, runes[tokEnd:span[1]]...)
			i = span[1]
			continue
		}
		if runes[i] != '@' || inCode[i] {
			out = append(out, runes[i])
			i++
			continue
		}
		end := i + 1 + len(targetLower)
		if end > len(runes) || !proseMentionMatchAt(runes, i, targetLower, inCode) {
			out = append(out, runes[i])
			i++
			continue
		}
		out = append(out, replacement...)
		i = end
	}
	return string(out)
}

func proseMentionMatchAt(runes []rune, atIdx int, targetLower []rune, inCode []bool) bool {
	leadingUnderscores, ok := wrappedMentionStart(runes, atIdx)
	if !ok {
		return false
	}
	preIdx := atIdx - 1 - leadingUnderscores
	if preIdx >= 0 && (runes[preIdx] == '.' || runes[preIdx] == '+' || runes[preIdx] == '/') {
		return false
	}
	for k, want := range targetLower {
		idx := atIdx + 1 + k
		if inCode[idx] || unicode.ToLower(runes[idx]) != want {
			return false
		}
	}
	return proseMentionEndBoundary(runes, atIdx+1+len(targetLower), leadingUnderscores, inCode)
}

func proseMentionEndBoundary(runes []rune, end, leadingUnderscores int, inCode []bool) bool {
	if end >= len(runes) {
		return true
	}
	if inCode[end] {
		return false
	}
	next := runes[end]
	if next == '_' {
		if leadingUnderscores <= 0 {
			return false
		}
		closeEnd := end
		for closeEnd < len(runes) && closeEnd-end < leadingUnderscores && runes[closeEnd] == '_' {
			closeEnd++
		}
		if closeEnd >= len(runes) {
			return true
		}
		after := runes[closeEnd]
		if isWrappedWordRune(after) || after == '@' {
			return false
		}
		return proseMentionPunctOrSpace(runes, closeEnd)
	}
	return proseMentionPunctOrSpace(runes, end)
}

func proseMentionPunctOrSpace(runes []rune, idx int) bool {
	next := runes[idx]
	if (next == '.' || next == '+') && idx+1 < len(runes) && isWrappedWordRune(runes[idx+1]) {
		return false
	}
	return unicode.IsSpace(next) ||
		next == ',' || next == '.' || next == '!' || next == '?' ||
		next == ')' || next == '(' || next == ':' || next == ';' ||
		next == '"' || next == '\'' || next == ']' || next == '[' ||
		next == '*' || next == '~' || next == '>'
}

// RewriteAgentMentions rewrites every @-mention written in recipient syntax
// ("@agent:<slug>") to the conventional "@<slug>" form, so the body renders
// by convention and ExtractProseMentions on the result yields "<slug>".
//
// Only prose is rewritten, using the same skip rules as
// ExtractProseMentions: fenced code blocks, inline code spans and quoted
// ('>') lines are left byte-for-byte unchanged. A token counts as a mention
// only when its '@' starts the token (line start, after whitespace, or right
// after a code span, matching what ExtractProseMentions sees), so an
// address such as "ops@agent:foo" is unchanged. A bare "@agent:" with no
// slug is unchanged.
func RewriteAgentMentions(text string) string {
	if !strings.Contains(text, agentMentionPrefix) {
		return text
	}
	lines := strings.Split(text, "\n")
	prose := proseLines(lines)
	for i, line := range lines {
		if prose[i] && strings.Contains(line, agentMentionPrefix) {
			lines[i] = rewriteAgentMentionsInLine(line)
		}
	}
	return strings.Join(lines, "\n")
}

// rewriteAgentMentionsInLine applies RewriteAgentMentions to one prose
// line, skipping its inline code spans.
func rewriteAgentMentionsInLine(line string) string {
	runes := []rune(line)
	inCode := make([]bool, len(runes))
	for _, span := range inlineCodeSpans(runes) {
		for k := span[0]; k < span[1]; k++ {
			inCode[k] = true
		}
	}
	prefixLen := len([]rune(agentMentionPrefix)) - 1 // runes after the '@'
	out := make([]rune, 0, len(runes))
	i := 0
	for i < len(runes) {
		atBoundary := i == 0 || unicode.IsSpace(runes[i-1]) || inCode[i-1]
		if runes[i] != '@' || inCode[i] || !atBoundary {
			out = append(out, runes[i])
			i++
			continue
		}
		j := i
		for j < len(runes) && !unicode.IsSpace(runes[j]) && !inCode[j] {
			j++
		}
		if _, ok := agentMentionSlug(string(runes[i:j])); ok {
			out = append(out, '@')
			out = append(out, runes[i+1+prefixLen:j]...)
		} else {
			out = append(out, runes[i:j]...)
		}
		i = j
	}
	return string(out)
}
