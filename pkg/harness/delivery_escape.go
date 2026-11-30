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

package harness

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	envelopeBeginDelimiter = "---BEGIN SCION MESSAGE---"
	envelopeEndDelimiter   = "---END SCION MESSAGE---"
)

// EscapeJSONEnvelopeSlashCommands escapes whitespace-preceded slash-plus-letter
// tokens (e.g. " /plan", "\n/compact", "\t/goal") as "\/" inside JSON message
// envelopes delimited by "---BEGIN SCION MESSAGE---" and
// "---END SCION MESSAGE---".
//
// Escaping "/" as "\/" is valid RFC 8259 JSON (decodes back to "/") and
// prevents interactive TUIs such as Antigravity 1.5.18+ from expanding inline
// slash commands on paste submission. Plain (non-envelope) deliveries, prose
// outside delimiters, URLs/mid-path slashes, and non-whitespace-preceded
// tokens are left untouched.
func EscapeJSONEnvelopeSlashCommands(text string) string {
	if !strings.Contains(text, envelopeBeginDelimiter) || !strings.Contains(text, "/") {
		return text
	}

	var out strings.Builder
	cursor := 0
	changed := false

	for cursor < len(text) {
		payloadStart, ok := findEnvelopeBegin(text, cursor)
		if !ok {
			break
		}
		payloadEnd, endAfter, ok := findEnvelopeEnd(text, payloadStart)
		if !ok {
			break
		}

		payload := text[payloadStart:payloadEnd]
		escaped := payload
		if json.Valid([]byte(payload)) {
			escaped = escapeJSONStringSlashCommands(payload)
		}

		if escaped != payload {
			if !changed {
				out.Grow(len(text) + 16)
				changed = true
			}
			out.WriteString(text[cursor:payloadStart])
			out.WriteString(escaped)
			out.WriteString(text[payloadEnd:endAfter])
		} else if changed {
			out.WriteString(text[cursor:endAfter])
		}
		cursor = endAfter
	}

	if !changed {
		return text
	}
	out.WriteString(text[cursor:])
	return out.String()
}

// findEnvelopeBegin locates the next line-anchored "---BEGIN SCION MESSAGE---\n"
// starting at or after from. It returns the index of the first byte after the
// trailing newline and whether a match was found.
func findEnvelopeBegin(text string, from int) (payloadStart int, ok bool) {
	needle := envelopeBeginDelimiter + "\n"
	searchFrom := from
	for searchFrom < len(text) {
		idx := strings.Index(text[searchFrom:], needle)
		if idx < 0 {
			return 0, false
		}
		pos := searchFrom + idx
		if pos == 0 || text[pos-1] == '\n' {
			return pos + len(needle), true
		}
		searchFrom = pos + 1
	}
	return 0, false
}

// findEnvelopeEnd locates the next line-anchored "\n---END SCION MESSAGE---"
// (followed by '\n' or end of text) starting at or after from. It returns the
// payload end index (the '\n' before the delimiter), the index right after the
// delimiter text, and whether a match was found.
func findEnvelopeEnd(text string, from int) (payloadEnd, endAfter int, ok bool) {
	needle := "\n" + envelopeEndDelimiter
	searchFrom := from
	for searchFrom < len(text) {
		idx := strings.Index(text[searchFrom:], needle)
		if idx < 0 {
			return 0, 0, false
		}
		pos := searchFrom + idx
		after := pos + len(needle)
		if after == len(text) || text[after] == '\n' {
			return pos, after, true
		}
		searchFrom = pos + 1
	}
	return 0, 0, false
}

// escapeJSONStringSlashCommands walks valid JSON text and escapes "/" as "\/"
// inside JSON string literals whenever "/" is immediately preceded by
// whitespace (raw or JSON-escaped \n, \r, \t, or whitespace \uXXXX) and
// immediately followed by an ASCII letter [A-Za-z].
func escapeJSONStringSlashCommands(jsonText string) string {
	var out strings.Builder
	inString := false
	prevWasWhitespace := false
	changed := false

	writePrefix := func(upTo int) {
		if !changed {
			out.Grow(len(jsonText) + 16)
			out.WriteString(jsonText[:upTo])
			changed = true
		}
	}

	for i := 0; i < len(jsonText); {
		b := jsonText[i]
		if !inString {
			if changed {
				out.WriteByte(b)
			}
			if b == '"' {
				inString = true
				prevWasWhitespace = false
			}
			i++
			continue
		}

		switch b {
		case '"':
			if changed {
				out.WriteByte(b)
			}
			inString = false
			prevWasWhitespace = false
			i++
		case '\\':
			// Valid JSON always has at least one byte after '\'.
			if i+1 >= len(jsonText) {
				if changed {
					out.WriteByte(b)
				}
				i++
				continue
			}
			next := jsonText[i+1]
			if next == 'u' && i+6 <= len(jsonText) {
				if changed {
					out.WriteString(jsonText[i : i+6])
				}
				v, err := strconv.ParseUint(jsonText[i+2:i+6], 16, 16)
				prevWasWhitespace = err == nil && unicode.IsSpace(rune(v))
				i += 6
			} else {
				if changed {
					out.WriteString(jsonText[i : i+2])
				}
				prevWasWhitespace = next == 'n' || next == 'r' || next == 't'
				i += 2
			}
		case '/':
			if prevWasWhitespace && i+1 < len(jsonText) && isASCIILetter(jsonText[i+1]) {
				writePrefix(i)
				out.WriteString(`\/`)
			} else if changed {
				out.WriteByte('/')
			}
			prevWasWhitespace = false
			i++
		default:
			if b < utf8.RuneSelf {
				if changed {
					out.WriteByte(b)
				}
				prevWasWhitespace = b == ' ' || b == '\t' || b == '\n' || b == '\r'
				i++
			} else {
				r, size := utf8.DecodeRuneInString(jsonText[i:])
				if changed {
					out.WriteString(jsonText[i : i+size])
				}
				prevWasWhitespace = unicode.IsSpace(r)
				i += size
			}
		}
	}

	if !changed {
		return jsonText
	}
	return out.String()
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
