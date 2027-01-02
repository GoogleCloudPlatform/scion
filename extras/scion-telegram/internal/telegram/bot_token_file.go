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

package telegram

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode"
)

// maxBotTokenFileSize bounds a bot_token_file read; a Telegram bot token is
// under 100 bytes.
const maxBotTokenFileSize = 4 << 10

// readBotTokenFile reads the bot token of bot_token_file. The file must be a
// regular file of at most maxBotTokenFileSize bytes holding one token:
// leading and trailing whitespace is trimmed, and a token with whitespace,
// control characters or URL delimiters inside is refused, because it goes
// into the Bot API URL path. Errors never contain the file's contents.
func readBotTokenFile(path string, log *slog.Logger) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read bot_token_file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("read bot_token_file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("bot_token_file %s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 && log != nil {
		log.Warn("bot_token_file is readable by group or others", "path", path, "mode", info.Mode().Perm().String())
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBotTokenFileSize+1))
	if err != nil {
		return "", fmt.Errorf("read bot_token_file: %w", err)
	}
	if len(raw) > maxBotTokenFileSize {
		return "", fmt.Errorf("bot_token_file %s is larger than %d bytes", path, maxBotTokenFileSize)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("bot_token_file %s is empty", path)
	}
	for _, r := range tok {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("/?#%", r) {
			return "", fmt.Errorf("bot_token_file %s does not hold a single bot token", path)
		}
	}
	return tok, nil
}
