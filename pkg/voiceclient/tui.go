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

package voiceclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// terminalEscapeRe matches ANSI CSI, OSC, DCS/SOS/PM/APC, 2-byte ESC sequences,
// and UTF-8 encoded C1 CSI (U+009B) / OSC (U+009D) sequences.
var terminalEscapeRe = regexp.MustCompile(
	"\x1b\\[[0-9;?]*[ -/]*[@-~]" +
		"|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?" +
		"|\x1b[PX^_][^\x1b]*(?:\x1b\\\\)?" +
		"|\x1b[@-Z\\\\-_]" +
		"|\u009b[0-9;?]*[ -/]*[@-~]" +
		"|\u009d[^\x07\u009c\x1b]*(?:\x07|\u009c|\x1b\\\\)?",
)

// stripRawC1Sequences removes raw 8-bit C1 CSI (0x9b) and OSC (0x9d) byte
// sequences that are not part of a valid UTF-8 multi-byte rune.
func stripRawC1Sequences(s string) string {
	if strings.IndexByte(s, 0x9b) < 0 && strings.IndexByte(s, 0x9d) < 0 {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r != utf8.RuneError || size != 1 {
			out = append(out, s[i:i+size]...)
			i += size
			continue
		}
		switch s[i] {
		case 0x9b:
			// CSI parameters [0x30-0x3f]* intermediates [0x20-0x2f]* final [0x40-0x7e]
			j := i + 1
			for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
				j++
			}
			for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
				j++
			}
			if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
				j++
			}
			i = j
		case 0x9d:
			// OSC terminated by BEL (0x07), raw ST (0x9c), or ESC \
			j := i + 1
			for j < len(s) {
				if s[j] == 0x07 || s[j] == 0x9c {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default:
			out = append(out, s[i])
			i++
		}
	}
	return string(out)
}

// sanitizeTerminal strips ANSI/OSC/C1 escape sequences, C0/C1 control
// characters, DEL, Unicode format/bidi characters, and invalid UTF-8 bytes
// from untrusted text before rendering to a terminal. Line breaks and tabs
// are folded to spaces so server- or agent-authored text cannot spoof status
// lines or overwrite the visible mic state label.
func sanitizeTerminal(s string) string {
	s = stripRawC1Sequences(s)
	s = terminalEscapeRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		i += size
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		case unicode.Is(unicode.Cf, r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// TerminalConfig configures an interactive terminal session for scion live.
type TerminalConfig struct {
	In     io.Reader
	Out    io.Writer
	ErrOut io.Writer
	// RawMode enables single-keystroke terminal control when In is a TTY.
	// When false (or when In is not a TTY), line-oriented commands are read.
	RawMode bool
}

// TerminalUI renders Voice Mode status, receipts, reply cards, and captions
// to a terminal and drives push-to-talk controls on a Client.
type TerminalUI struct {
	out    io.Writer
	errOut io.Writer
	raw    bool
	mu     sync.Mutex
}

// NewTerminalUI creates a TerminalUI writer.
func NewTerminalUI(out, errOut io.Writer, raw bool) *TerminalUI {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	return &TerminalUI{out: out, errOut: errOut, raw: raw}
}

func (u *TerminalUI) nl() string {
	if u.raw {
		return "\r\n"
	}
	return "\n"
}

func (u *TerminalUI) printf(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = fmt.Fprintf(u.out, format+u.nl(), args...)
}

func (u *TerminalUI) errf(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	_, _ = fmt.Fprintf(u.errOut, format+u.nl(), args...)
}

// Callbacks returns a Callbacks struct wired to render events to this UI.
func (u *TerminalUI) Callbacks() Callbacks {
	return Callbacks{
		OnStateChange: func(_ voiceproto.MicState, label string) {
			u.printf("[%s]", label)
		},
		OnReady: func(msg voiceproto.SessionReadyMessage) {
			u.printf("Connected to Scion Voice (session %s, epoch %d, %dHz PCM16, %dms frames).",
				sanitizeTerminal(msg.SessionID), msg.Epoch, msg.Audio.SampleRateHz, msg.Audio.FrameDurationMs)
			u.printf("Controls: [Space] push-to-talk / release  [s] stop & send  [c/Esc] cancel  [x] stop playback  [q/Ctrl+C] quit")
		},
		OnToolResult: func(msg voiceproto.ToolResultMessage) {
			switch msg.Outcome {
			case voiceproto.ToolOutcomeAccepted:
				u.printf("Sent to %s (%s) [message %s]",
					sanitizeTerminal(msg.Recipient), sanitizeTerminal(msg.Project), sanitizeTerminal(msg.MessageID))
			case voiceproto.ToolOutcomeAmbiguous:
				names := make([]string, 0, len(msg.Candidates))
				for _, c := range msg.Candidates {
					label := sanitizeTerminal(c.AgentID)
					if c.Project != "" {
						label += " (" + sanitizeTerminal(c.Project) + ")"
					}
					names = append(names, label)
				}
				u.printf("Recipient ambiguous: %s", strings.Join(names, ", "))
			case voiceproto.ToolOutcomeDenied:
				u.printf("Request denied: %s", sanitizeTerminal(msg.Reason))
			case voiceproto.ToolOutcomeUnknown:
				u.printf("Delivery status unknown: %s", sanitizeTerminal(msg.Reason))
			}
		},
		OnReplyCard: func(msg voiceproto.ReplyCardMessage) {
			sender := sanitizeTerminal(msg.Sender)
			project := sanitizeTerminal(msg.Project)
			summary := sanitizeTerminal(msg.Summary)
			if msg.Link != "" {
				u.printf("Reply from %s (%s): %s [%s]", sender, project, summary, sanitizeTerminal(msg.Link))
			} else {
				u.printf("Reply from %s (%s): %s", sender, project, summary)
			}
		},
		OnCaption: func(msg voiceproto.CaptionUpdateMessage) {
			if !msg.Final && !msg.Interrupted {
				return
			}
			prefix := "Assistant"
			if msg.Speaker == voiceproto.CaptionSpeakerUser {
				prefix = "You"
			}
			suffix := ""
			if msg.Interrupted {
				suffix = " [interrupted]"
			}
			u.printf("%s: %s%s", prefix, sanitizeTerminal(msg.Text), suffix)
		},
		OnSessionError: func(msg voiceproto.SessionErrorMessage) {
			u.errf("Session error (%s): %s", sanitizeTerminal(string(msg.Code)), sanitizeTerminal(msg.Message))
		},
		OnSessionClose: func(msg voiceproto.SessionCloseMessage) {
			code := sanitizeTerminal(string(msg.Code))
			if msg.Reason != "" {
				u.printf("Session closed (%s): %s", code, sanitizeTerminal(msg.Reason))
			} else {
				u.printf("Session closed (%s)", code)
			}
		},
		OnTransportLost: func(err error) {
			u.errf("Transport disconnected: %s (outbound audio discarded; reconnect and reactivate push-to-talk explicitly)",
				sanitizeTerminal(err.Error()))
		},
		OnAudioError: func(op string, err error) {
			u.errf("Audio %s unavailable: %s", sanitizeTerminal(op), sanitizeTerminal(err.Error()))
		},
	}
}

// RunTerminalLoop drives an active Client from terminal input until the user
// quits, the context is cancelled, or the WebSocket transport disconnects.
// It always restores terminal raw mode and closes the Client before returning.
func RunTerminalLoop(ctx context.Context, client *Client, ui *TerminalUI, tcfg TerminalConfig) error {
	defer func() { _ = client.Close() }()

	in := tcfg.In
	if in == nil {
		return nil
	}

	// Enter raw mode when explicitly requested and In is an *os.File TTY.
	rawActive := false
	if tcfg.RawMode {
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			oldState, err := term.MakeRaw(int(f.Fd()))
			if err == nil {
				rawActive = true
				ui.mu.Lock()
				ui.raw = true
				ui.mu.Unlock()
				defer func() {
					_ = term.Restore(int(f.Fd()), oldState)
				}()
			}
		}
	}

	cmdCh := make(chan string, 16)
	go readTerminalCommands(in, rawActive, cmdCh)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-client.Done():
			return nil
		case cmd, ok := <-cmdCh:
			if !ok {
				return nil
			}
			if done := handleTerminalCommand(ctx, client, ui, cmd); done {
				return nil
			}
		}
	}
}

func readTerminalCommands(in io.Reader, raw bool, out chan<- string) {
	defer close(out)
	if raw {
		buf := make([]byte, 1)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				switch buf[0] {
				case ' ':
					out <- "toggle"
				case 's', 'S', '\r', '\n':
					out <- "stop"
				case 'c', 'C', 0x1b: // Esc
					out <- "cancel"
				case 'x', 'X':
					out <- "stop-playback"
				case 'q', 'Q', 0x03, 0x04: // Ctrl+C, Ctrl+D
					out <- "quit"
					return
				}
			}
			if err != nil {
				return
			}
		}
	}

	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.ToLower(scanner.Text()))
		if line == "" {
			continue
		}
		out <- line
		if line == "q" || line == "quit" || line == "exit" {
			return
		}
	}
}

func handleTerminalCommand(ctx context.Context, client *Client, ui *TerminalUI, cmd string) (quit bool) {
	switch cmd {
	case "toggle", "t", "talk":
		if client.MicState() == voiceproto.MicStateSending {
			if err := client.StopTalk(voiceproto.InputEndRelease); err != nil {
				ui.errf("Stop talk failed: %s", sanitizeTerminal(err.Error()))
			}
		} else {
			if err := client.StartTalk(ctx); err != nil && !errors.Is(err, ErrAlreadyTalking) {
				ui.errf("Start talk failed: %s", sanitizeTerminal(err.Error()))
			}
		}
	case "start":
		if err := client.StartTalk(ctx); err != nil && !errors.Is(err, ErrAlreadyTalking) {
			ui.errf("Start talk failed: %s", sanitizeTerminal(err.Error()))
		}
	case "stop", "s", "release":
		if err := client.StopTalk(voiceproto.InputEndStop); err != nil {
			ui.errf("Stop talk failed: %s", sanitizeTerminal(err.Error()))
		}
	case "cancel", "c":
		if err := client.CancelTalk(); err != nil {
			ui.errf("Cancel talk failed: %s", sanitizeTerminal(err.Error()))
		}
	case "stop-playback", "x":
		if err := client.CancelPlayback("user_stop"); err != nil {
			ui.errf("Cancel playback failed: %s", sanitizeTerminal(err.Error()))
		}
	case "q", "quit", "exit":
		return true
	}
	return false
}
