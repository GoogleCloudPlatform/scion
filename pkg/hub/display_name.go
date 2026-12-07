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

package hub

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// UserDisplayNameMaxRunes is the maximum allowed length (in Unicode runes) for
// a user-submitted display name. Matches provisionDisplayNameMaxRunes.
const UserDisplayNameMaxRunes = 128

var (
	// ErrDisplayNameBlank is returned when a display name is empty after trimming whitespace.
	ErrDisplayNameBlank = errors.New("display name cannot be blank")
	// ErrDisplayNameTooLong is returned when a display name exceeds UserDisplayNameMaxRunes.
	ErrDisplayNameTooLong = errors.New("display name must be 128 characters or fewer")
	// ErrDisplayNameInvalidChar is returned when a display name contains control, format/bidi, or line/paragraph separator characters.
	ErrDisplayNameInvalidChar = errors.New("display name contains invalid characters")
	// ErrDisplayNameAt is returned when a display name contains '@'.
	ErrDisplayNameAt = errors.New("display name cannot contain '@'")
)

// NormalizeUserDisplayName trims Unicode whitespace at both ends, collapses
// internal whitespace runs to one ASCII space, and NFC-normalizes the result.
// It rejects:
//   - invalid UTF-8;
//   - any rune in unicode.Cc or unicode.Cf (control chars including newline/tab, bidi overrides, ZW*, BOM);
//   - U+2028 (Line Separator) or U+2029 (Paragraph Separator);
//   - '@';
//   - a blank result after trimming;
//   - more than UserDisplayNameMaxRunes (128) runes.
//
// It returns the normalized value to store.
func NormalizeUserDisplayName(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", ErrDisplayNameInvalidChar
	}
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return "", ErrDisplayNameInvalidChar
		}
		if r == '@' {
			return "", ErrDisplayNameAt
		}
	}

	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" {
		return "", ErrDisplayNameBlank
	}

	normalized := norm.NFC.String(collapsed)
	if utf8.RuneCountInString(normalized) > UserDisplayNameMaxRunes {
		return "", ErrDisplayNameTooLong
	}
	return normalized, nil
}

// displayNameValidationReason maps a NormalizeUserDisplayName error to the
// structured API error details.reason value.
func displayNameValidationReason(err error) string {
	switch {
	case errors.Is(err, ErrDisplayNameBlank):
		return "blank"
	case errors.Is(err, ErrDisplayNameTooLong):
		return "too_long"
	case errors.Is(err, ErrDisplayNameInvalidChar):
		return "invalid_char"
	case errors.Is(err, ErrDisplayNameAt):
		return "at_sign"
	default:
		return "invalid"
	}
}

// truncateDisplayNameRunes truncates s to at most maxRunes Unicode runes.
func truncateDisplayNameRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
