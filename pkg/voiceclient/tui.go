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
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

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
				msg.SessionID, msg.Epoch, msg.Audio.SampleRateHz, msg.Audio.FrameDurationMs)
			u.printf("Controls: [Space] push-to-talk / release  [s] stop & send  [c/Esc] cancel  [x] stop playback  [q/Ctrl+C] quit")
		},
		OnToolResult: func(msg voiceproto.ToolResultMessage) {
			switch msg.Outcome {
			case voiceproto.ToolOutcomeAccepted:
				u.printf("Sent to %s (%s) [message %s]", msg.Recipient, msg.Project, msg.MessageID)
			case voiceproto.ToolOutcomeAmbiguous:
				names := make([]string, 0, len(msg.Candidates))
				for _, c := range msg.Candidates {
					label := c.AgentID
					if c.Project != "" {
						label += " (" + c.Project + ")"
					}
					names = append(names, label)
				}
				u.printf("Recipient ambiguous: %s", strings.Join(names, ", "))
			case voiceproto.ToolOutcomeDenied:
				u.printf("Request denied: %s", msg.Reason)
			case voiceproto.ToolOutcomeUnknown:
				u.printf("Delivery status unknown: %s", msg.Reason)
			}
		},
		OnReplyCard: func(msg voiceproto.ReplyCardMessage) {
			if msg.Link != "" {
				u.printf("Reply from %s (%s): %s [%s]", msg.Sender, msg.Project, msg.Summary, msg.Link)
			} else {
				u.printf("Reply from %s (%s): %s", msg.Sender, msg.Project, msg.Summary)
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
			u.printf("%s: %s%s", prefix, msg.Text, suffix)
		},
		OnSessionError: func(msg voiceproto.SessionErrorMessage) {
			u.errf("Session error (%s): %s", msg.Code, msg.Message)
		},
		OnSessionClose: func(msg voiceproto.SessionCloseMessage) {
			if msg.Reason != "" {
				u.printf("Session closed (%s): %s", msg.Code, msg.Reason)
			} else {
				u.printf("Session closed (%s)", msg.Code)
			}
		},
		OnTransportLost: func(err error) {
			u.errf("Transport disconnected: %v (outbound audio discarded; reconnect and reactivate push-to-talk explicitly)", err)
		},
		OnAudioError: func(op string, err error) {
			u.errf("Audio %s unavailable: %v", op, err)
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
				ui.errf("Stop talk failed: %v", err)
			}
		} else {
			if err := client.StartTalk(ctx); err != nil && !errors.Is(err, ErrAlreadyTalking) {
				ui.errf("Start talk failed: %v", err)
			}
		}
	case "start":
		if err := client.StartTalk(ctx); err != nil && !errors.Is(err, ErrAlreadyTalking) {
			ui.errf("Start talk failed: %v", err)
		}
	case "stop", "s", "release":
		if err := client.StopTalk(voiceproto.InputEndStop); err != nil {
			ui.errf("Stop talk failed: %v", err)
		}
	case "cancel", "c":
		if err := client.CancelTalk(); err != nil {
			ui.errf("Cancel talk failed: %v", err)
		}
	case "stop-playback", "x":
		if err := client.CancelPlayback("user_stop"); err != nil {
			ui.errf("Cancel playback failed: %v", err)
		}
	case "q", "quit", "exit":
		return true
	}
	return false
}
