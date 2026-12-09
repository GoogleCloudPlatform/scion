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
	"html"
	"strings"
	"unicode"
	"unicode/utf8"
)

type markdownTarget int

const (
	targetPlain markdownTarget = iota
	targetSlack
	targetGChatHTML
	targetTeamsCard
)

// MarkdownToPlain converts CommonMark text (including RenderDecisionFallback
// output and ordinary agent replies) into clean plain text suitable for
// surfaces without markdown parsing (such as Telegram plain-text messages).
//
// Formatting delimiters (**, *, _, ~~, backticks, code fences, # headings) and
// CommonMark backslash escapes of ASCII punctuation are stripped, links render
// as "label (url)", and mention-neutralization zero-width spaces are preserved.
func MarkdownToPlain(s string) string {
	return convertMarkdown(s, targetPlain)
}

// MarkdownToSlackMrkdwn converts CommonMark text into Slack mrkdwn.
//
// Bold (**text** / __text__) becomes *text*, italic (*text* / _text_) becomes
// _text_, strikethrough (~~text~~) becomes ~text~, headings become *Heading*,
// links [label](url) become <url|label>, inline code and fenced code blocks are
// preserved verbatim, CommonMark backslash escapes are unescaped, and raw
// &, <, > outside Slack angle-bracket tokens (<@U...>, <#C...>, <!here>,
// <https://...>) are entity-escaped while keeping neutralized mentions intact.
func MarkdownToSlackMrkdwn(s string) string {
	return convertMarkdown(s, targetSlack)
}

// MarkdownToGChatHTML converts CommonMark text into the limited HTML subset
// supported by Google Chat Card v2 textParagraph widgets (<b>, <i>, <s>,
// <a href="...">). Newlines are preserved as '\n' so the Google Chat adapter
// can translate them to <br>.
//
// Backslash escapes are unescaped, raw HTML characters are escaped, Google Chat
// <users/...> mention pills are preserved, and neutralized mentions stay
// neutralized.
func MarkdownToGChatHTML(s string) string {
	return convertMarkdown(s, targetGChatHTML)
}

// MarkdownToTeamsCard normalizes CommonMark text for Microsoft Teams Adaptive
// Card TextBlock elements, which support a CommonMark subset (**bold**,
// _italic_, [label](url), lists) but render backslash escapes, strikethrough,
// inline code backticks, and fenced code markers literally.
func MarkdownToTeamsCard(s string) string {
	return convertMarkdown(s, targetTeamsCard)
}

func convertMarkdown(s string, target markdownTarget) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))

	inFence := false
	var fenceChar byte
	fenceLen := 0

	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if !inFence {
			if fc, fl, ok := parseFenceOpen(line); ok {
				inFence = true
				fenceChar = fc
				fenceLen = fl
				if target == targetSlack {
					out = append(out, "```")
				}
				continue
			}
			out = append(out, convertBlockLine(line, target))
			continue
		}

		if isFenceClose(line, fenceChar, fenceLen) {
			inFence = false
			fenceChar = 0
			fenceLen = 0
			if target == targetSlack {
				out = append(out, "```")
			}
			continue
		}

		switch target {
		case targetGChatHTML:
			out = append(out, escapeGChatPlain(line))
		case targetSlack:
			out = append(out, escapeSlackCode(line))
		default:
			out = append(out, line)
		}
	}

	// Close an unclosed fence cleanly for Slack mrkdwn.
	if inFence && target == targetSlack {
		out = append(out, "```")
	}

	return strings.Join(out, "\n")
}

// parseFenceOpen reports whether line starts a CommonMark fenced code block
// (0-3 leading spaces followed by 3+ backticks or 3+ tildes).
func parseFenceOpen(line string) (byte, int, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, false
	}
	ch := line[i]
	start := i
	for i < len(line) && line[i] == ch {
		i++
	}
	count := i - start
	if count < 3 {
		return 0, 0, false
	}
	// Backtick info strings may not contain backticks (CommonMark 4.5).
	if ch == '`' && strings.ContainsRune(line[i:], '`') {
		return 0, 0, false
	}
	return ch, count, true
}

func isFenceClose(line string, ch byte, minLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	start := i
	for i < len(line) && line[i] == ch {
		i++
	}
	if i-start < minLen {
		return false
	}
	for i < len(line) {
		if line[i] != ' ' && line[i] != '\t' {
			return false
		}
		i++
	}
	return true
}

func convertBlockLine(line string, target markdownTarget) string {
	if quotePrefix, rest, ok := splitBlockquotePrefix(line); ok {
		if target == targetGChatHTML {
			quotePrefix = strings.ReplaceAll(quotePrefix, ">", "&gt;")
		}
		return quotePrefix + convertBlockLine(rest, target)
	}

	// ATX headings: 0-3 leading spaces, 1-6 '#', then space/tab.
	if headingText, ok := parseATXHeading(line); ok {
		rendered := convertInline(headingText, target)
		if rendered == "" {
			return ""
		}
		switch target {
		case targetSlack:
			if strings.HasPrefix(rendered, "*") && strings.HasSuffix(rendered, "*") && len(rendered) > 1 {
				return rendered
			}
			return "*" + rendered + "*"
		case targetGChatHTML:
			if strings.HasPrefix(rendered, "<b>") && strings.HasSuffix(rendered, "</b>") {
				return rendered
			}
			return "<b>" + rendered + "</b>"
		case targetTeamsCard:
			if strings.HasPrefix(rendered, "**") && strings.HasSuffix(rendered, "**") && len(rendered) > 3 {
				return rendered
			}
			return "**" + rendered + "**"
		default:
			return rendered
		}
	}

	return convertInline(line, target)
}

func splitBlockquotePrefix(line string) (prefix, rest string, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i < len(line) && line[i] == '>' {
		j := i + 1
		if j < len(line) && line[j] == ' ' {
			j++
		}
		return line[:j], line[j:], true
	}
	return "", line, false
}

func parseATXHeading(line string) (string, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	start := i
	for i < len(line) && line[i] == '#' {
		i++
	}
	hashes := i - start
	if hashes < 1 || hashes > 6 {
		return "", false
	}
	if i < len(line) && line[i] != ' ' && line[i] != '\t' {
		return "", false
	}
	text := strings.TrimSpace(line[i:])
	// Strip optional closing sequence of '#' preceded by space/tab.
	trimmed := strings.TrimRight(text, "#")
	if len(trimmed) < len(text) && (trimmed == "" || trimmed[len(trimmed)-1] == ' ' || trimmed[len(trimmed)-1] == '\t') {
		text = strings.TrimSpace(trimmed)
	}
	return text, true
}

func convertInline(s string, target markdownTarget) string {
	var b strings.Builder
	b.Grow(len(s))

	n := len(s)
	i := 0
	for i < n {
		ch := s[i]

		// 1. Inline code span (`...` or ``...``).
		if ch == '`' {
			if code, end, ok := matchCodeSpan(s, i); ok {
				writeCodeSpan(&b, code, target)
				i = end
				continue
			}
		}

		// 2. Platform-specific angle-bracket tokens (Slack <@...>/<#...>/<!...>/<url>, GChat <users/...>).
		if ch == '<' {
			if tok, end, ok := matchPlatformToken(s, i, target); ok {
				b.WriteString(tok)
				i = end
				continue
			}
		}

		// 3. CommonMark backslash escape of ASCII punctuation.
		if ch == '\\' && i+1 < n && isASCIIPunctuation(s[i+1]) {
			writeEscapedChar(&b, s[i+1], target)
			i += 2
			continue
		}

		// 4. Inline link: [label](url).
		if ch == '[' {
			if label, url, end, ok := matchInlineLink(s, i); ok {
				writeLink(&b, label, url, target)
				i = end
				continue
			}
		}

		// 5. Bold + italic: ***text***
		if ch == '*' && i+2 < n && s[i+1] == '*' && s[i+2] == '*' {
			if inner, end, ok := matchDelimited(s, i, "***", false); ok {
				rendered := convertInline(inner, target)
				writeBoldItalic(&b, rendered, target)
				i = end
				continue
			}
		}

		// 6. Bold: **text** or __text__
		if (ch == '*' || ch == '_') && i+1 < n && s[i+1] == ch {
			delim := s[i : i+2]
			if inner, end, ok := matchDelimited(s, i, delim, ch == '_'); ok {
				rendered := convertInline(inner, target)
				writeBold(&b, rendered, target)
				i = end
				continue
			}
		}

		// 7. Strikethrough: ~~text~~
		if ch == '~' && i+1 < n && s[i+1] == '~' {
			if inner, end, ok := matchDelimited(s, i, "~~", false); ok {
				rendered := convertInline(inner, target)
				writeStrike(&b, rendered, target)
				i = end
				continue
			}
		}

		// 8. Italic: *text* or _text_
		if ch == '*' || ch == '_' {
			delim := s[i : i+1]
			if inner, end, ok := matchDelimited(s, i, delim, ch == '_'); ok {
				rendered := convertInline(inner, target)
				writeItalic(&b, rendered, target)
				i = end
				continue
			}
		}

		// 9. Plain UTF-8 rune.
		r, size := utf8.DecodeRuneInString(s[i:])
		writePlainRune(&b, r, target)
		i += size
	}

	return b.String()
}

func matchCodeSpan(s string, start int) (code string, end int, ok bool) {
	n := len(s)
	tickEnd := start
	for tickEnd < n && s[tickEnd] == '`' {
		tickEnd++
	}
	tickCount := tickEnd - start

	i := tickEnd
	for i < n {
		if s[i] == '`' {
			closeStart := i
			for i < n && s[i] == '`' {
				i++
			}
			if i-closeStart == tickCount {
				raw := s[tickEnd:closeStart]
				// CommonMark 6.1: strip one leading and one trailing space if both
				// are present and the span is not all spaces.
				if len(raw) >= 2 && raw[0] == ' ' && raw[len(raw)-1] == ' ' && strings.Trim(raw, " ") != "" {
					raw = raw[1 : len(raw)-1]
				}
				return raw, i, true
			}
			continue
		}
		i++
	}
	return "", start, false
}

func matchPlatformToken(s string, start int, target markdownTarget) (tok string, end int, ok bool) {
	if target != targetSlack && target != targetGChatHTML {
		return "", start, false
	}
	closeIdx := strings.IndexByte(s[start+1:], '>')
	if closeIdx < 0 {
		return "", start, false
	}
	end = start + 1 + closeIdx + 1
	inner := s[start+1 : end-1]
	if inner == "" || strings.ContainsAny(inner, " \t\r\n<") {
		return "", start, false
	}

	switch target {
	case targetGChatHTML:
		// Preserve Google Chat user mention pills: <users/12345>.
		if strings.HasPrefix(inner, "users/") && len(inner) > len("users/") {
			return s[start:end], end, true
		}
	case targetSlack:
		// Preserve Slack tokens: <@U...>, <#C...>, <!here>, <!channel>, <!everyone>,
		// <!subteam^...>, <http://...>, <https://...>, <mailto:...>.
		// Note: neutralized mentions like <\u200b!channel> start with \u200b,
		// so they intentionally do NOT match here and get escaped.
		if strings.HasPrefix(inner, "@") ||
			strings.HasPrefix(inner, "#") ||
			strings.HasPrefix(inner, "!") ||
			strings.HasPrefix(inner, "http://") ||
			strings.HasPrefix(inner, "https://") ||
			strings.HasPrefix(inner, "mailto:") {
			return s[start:end], end, true
		}
	}
	return "", start, false
}

func matchInlineLink(s string, start int) (label, url string, end int, ok bool) {
	n := len(s)
	// Find matching ']', skipping backslash escapes and inline code spans.
	depth := 0
	i := start + 1
	labelEnd := -1
	for i < n {
		if s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '`' {
			if _, codeEnd, matched := matchCodeSpan(s, i); matched {
				i = codeEnd
				continue
			}
		}
		if s[i] == '[' {
			depth++
		} else if s[i] == ']' {
			if depth == 0 {
				labelEnd = i
				break
			}
			depth--
		}
		i++
	}
	if labelEnd < 0 || labelEnd+1 >= n || s[labelEnd+1] != '(' {
		return "", "", start, false
	}

	// Scan URL up to matching ')', allowing balanced parens inside URLs.
	urlStart := labelEnd + 2
	parenDepth := 0
	j := urlStart
	for j < n {
		c := s[j]
		switch c {
		case ' ', '\t', '\r', '\n':
			return "", "", start, false
		case '(':
			parenDepth++
		case ')':
			if parenDepth == 0 {
				url = s[urlStart:j]
				if !isAllowedLinkURL(url) {
					return "", "", start, false
				}
				return s[start+1 : labelEnd], url, j + 1, true
			}
			parenDepth--
		}
		j++
	}
	return "", "", start, false
}

func isAllowedLinkURL(url string) bool {
	return strings.HasPrefix(url, "https://") ||
		strings.HasPrefix(url, "http://") ||
		strings.HasPrefix(url, "mailto:")
}

// matchDelimited matches a symmetric inline delimiter (***, **, __, ~~, *, _)
// starting at start, respecting intraword underscore rules when intrawordGuard
// is true, and skipping backslash escapes and inline code spans while searching
// for the closing delimiter.
func matchDelimited(s string, start int, delim string, intrawordGuard bool) (inner string, end int, ok bool) {
	dlen := len(delim)
	n := len(s)
	afterOpen := start + dlen
	if afterOpen >= n {
		return "", start, false
	}

	// Opening delimiter cannot be followed by whitespace or the same delimiter char.
	nextRune, _ := utf8.DecodeRuneInString(s[afterOpen:])
	if unicode.IsSpace(nextRune) || s[afterOpen] == delim[0] {
		return "", start, false
	}

	// For underscore delimiters, cannot open immediately after an alphanumeric rune.
	if intrawordGuard && start > 0 {
		prevRune, _ := utf8.DecodeLastRuneInString(s[:start])
		if isWordRune(prevRune) {
			return "", start, false
		}
	}

	i := afterOpen
	for i <= n-dlen {
		if s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '`' {
			if _, codeEnd, matched := matchCodeSpan(s, i); matched {
				i = codeEnd
				continue
			}
		}
		if strings.HasPrefix(s[i:], delim) {
			// Closing delimiter cannot be preceded by whitespace.
			prevRune, _ := utf8.DecodeLastRuneInString(s[:i])
			if !unicode.IsSpace(prevRune) {
				afterClose := i + dlen
				// For single-char delimiter (* or _), avoid splitting a longer run (e.g. **).
				if dlen == 1 && afterClose < n && s[afterClose] == delim[0] {
					i++
					continue
				}
				// For underscore delimiters, cannot close immediately before an alphanumeric rune.
				if intrawordGuard && afterClose < n {
					nextAfter, _ := utf8.DecodeRuneInString(s[afterClose:])
					if isWordRune(nextAfter) {
						i++
						continue
					}
				}
				if i > afterOpen {
					return s[afterOpen:i], afterClose, true
				}
			}
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return "", start, false
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isASCIIPunctuation matches CommonMark's escapable ASCII punctuation set.
func isASCIIPunctuation(c byte) bool {
	switch c {
	case '!', '"', '#', '$', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', '/',
		':', ';', '<', '=', '>', '?', '@', '[', '\\', ']', '^', '_', '`', '{', '|', '}', '~':
		return true
	default:
		return false
	}
}

func writeCodeSpan(b *strings.Builder, code string, target markdownTarget) {
	switch target {
	case targetSlack:
		b.WriteByte('`')
		b.WriteString(escapeSlackCode(code))
		b.WriteByte('`')
	case targetGChatHTML:
		b.WriteString(escapeGChatPlain(code))
	default:
		b.WriteString(code)
	}
}

func writeEscapedChar(b *strings.Builder, c byte, target markdownTarget) {
	writePlainRune(b, rune(c), target)
}

func writePlainRune(b *strings.Builder, r rune, target markdownTarget) {
	switch target {
	case targetSlack, targetGChatHTML:
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	default:
		b.WriteRune(r)
	}
}

func writeBoldItalic(b *strings.Builder, rendered string, target markdownTarget) {
	switch target {
	case targetSlack:
		b.WriteString("*_")
		b.WriteString(rendered)
		b.WriteString("_*")
	case targetGChatHTML:
		b.WriteString("<b><i>")
		b.WriteString(rendered)
		b.WriteString("</i></b>")
	case targetTeamsCard:
		b.WriteString("***")
		b.WriteString(rendered)
		b.WriteString("***")
	default:
		b.WriteString(rendered)
	}
}

func writeBold(b *strings.Builder, rendered string, target markdownTarget) {
	switch target {
	case targetSlack:
		b.WriteByte('*')
		b.WriteString(rendered)
		b.WriteByte('*')
	case targetGChatHTML:
		b.WriteString("<b>")
		b.WriteString(rendered)
		b.WriteString("</b>")
	case targetTeamsCard:
		b.WriteString("**")
		b.WriteString(rendered)
		b.WriteString("**")
	default:
		b.WriteString(rendered)
	}
}

func writeItalic(b *strings.Builder, rendered string, target markdownTarget) {
	switch target {
	case targetSlack:
		b.WriteByte('_')
		b.WriteString(rendered)
		b.WriteByte('_')
	case targetGChatHTML:
		b.WriteString("<i>")
		b.WriteString(rendered)
		b.WriteString("</i>")
	case targetTeamsCard:
		b.WriteByte('_')
		b.WriteString(rendered)
		b.WriteByte('_')
	default:
		b.WriteString(rendered)
	}
}

func writeStrike(b *strings.Builder, rendered string, target markdownTarget) {
	switch target {
	case targetSlack:
		b.WriteByte('~')
		b.WriteString(rendered)
		b.WriteByte('~')
	case targetGChatHTML:
		b.WriteString("<s>")
		b.WriteString(rendered)
		b.WriteString("</s>")
	default:
		b.WriteString(rendered)
	}
}

func writeLink(b *strings.Builder, rawLabel, url string, target markdownTarget) {
	renderedLabel := convertInline(rawLabel, target)
	switch target {
	case targetSlack:
		b.WriteByte('<')
		b.WriteString(escapeSlackCode(url))
		if renderedLabel != "" && renderedLabel != url {
			b.WriteByte('|')
			b.WriteString(renderedLabel)
		}
		b.WriteByte('>')
	case targetGChatHTML:
		b.WriteString(`<a href="`)
		b.WriteString(html.EscapeString(url))
		b.WriteString(`">`)
		if renderedLabel != "" {
			b.WriteString(renderedLabel)
		} else {
			b.WriteString(escapeGChatPlain(url))
		}
		b.WriteString("</a>")
	case targetTeamsCard:
		b.WriteByte('[')
		b.WriteString(renderedLabel)
		b.WriteString("](")
		b.WriteString(url)
		b.WriteByte(')')
	default:
		if renderedLabel == "" || renderedLabel == url {
			b.WriteString(url)
		} else {
			b.WriteString(renderedLabel)
			b.WriteString(" (")
			b.WriteString(url)
			b.WriteByte(')')
		}
	}
}

func escapeSlackCode(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func escapeGChatPlain(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
