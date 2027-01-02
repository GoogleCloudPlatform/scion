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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// configKeyTemplateChoices names the config key that lists templates /new
// offers as buttons instead of the project's default template:
// "Label=template|Label2=template2,Label3=template3|...". Sets are separated
// by commas, the choices of a set by "|". A set is offered when it contains
// the project's default template and the user gave no template=.
const configKeyTemplateChoices = "template_choices"

const (
	newChoicePrefix = "new:"
	newChoiceGone   = "This choice is no longer available. Send /new again."
	maxChoiceLabel  = 64
	maxChoices      = 8
)

// templateChoice is one button: its label and the template it creates.
type templateChoice struct {
	label    string
	template string
}

// templateChoices holds the parsed template_choices sets.
type templateChoices [][]templateChoice

// parseTemplateChoices parses the template_choices config value. A malformed
// value is an error, so a typo stops the plugin at startup instead of
// silently creating agents from the default template.
func parseTemplateChoices(raw string) (templateChoices, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var sets templateChoices
	seen := map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		if strings.TrimSpace(item) == "" {
			continue
		}
		var set []templateChoice
		for _, c := range strings.Split(item, "|") {
			label, template, ok := strings.Cut(c, "=")
			label, template = strings.TrimSpace(label), strings.TrimSpace(template)
			if !ok || label == "" || template == "" || strings.ContainsAny(template, " \t\r\n=") {
				return nil, fmt.Errorf("invalid %s entry %q: must be label=template", configKeyTemplateChoices, strings.TrimSpace(c))
			}
			if len(label) > maxChoiceLabel {
				return nil, fmt.Errorf("invalid %s: label %q is longer than %d bytes", configKeyTemplateChoices, label, maxChoiceLabel)
			}
			if seen[template] {
				return nil, fmt.Errorf("invalid %s: template %q is listed twice", configKeyTemplateChoices, template)
			}
			seen[template] = true
			set = append(set, templateChoice{label: label, template: template})
		}
		if len(set) < 2 || len(set) > maxChoices {
			return nil, fmt.Errorf("invalid %s set %q: must have 2 to %d choices", configKeyTemplateChoices, strings.TrimSpace(item), maxChoices)
		}
		sets = append(sets, set)
	}
	return sets, nil
}

// forTemplate returns the set that contains template, or nil.
func (s templateChoices) forTemplate(template string) []templateChoice {
	for _, set := range s {
		for _, c := range set {
			if c.template == template {
				return set
			}
		}
	}
	return nil
}

// choiceData is the callback data of a choice. Template names can exceed
// Telegram's 64-byte limit, so it carries a hash of the name.
func choiceData(template string) string {
	sum := sha256.Sum256([]byte(template))
	return newChoicePrefix + hex.EncodeToString(sum[:8])
}

// askTemplate sends the choices as buttons in reply to the /new message. The
// reply is the only state: a press brings the original message back, so the
// question survives a restart and works with several replicas.
func (h *CommandHandler) askTemplate(msg *TGMessage, set []templateChoice) {
	rows := make([][]InlineKeyboardButton, 0, len(set))
	for _, c := range set {
		rows = append(rows, []InlineKeyboardButton{{Text: c.label, CallbackData: choiceData(c.template)}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var opts []SendOption
	if msg.MessageThreadID != 0 {
		opts = append(opts, SendOption{MessageThreadID: msg.MessageThreadID})
	}
	if _, err := h.api.SendMessageWithKeyboard(ctx, msg.Chat.ID, "Which template?", "", &InlineKeyboardMarkup{InlineKeyboard: rows}, msg.MessageID, opts...); err != nil {
		h.log.Error("Failed to send template choices", "chat_id", msg.Chat.ID, "error", err)
	}
}

// handleNewChoice handles a press of a button sent by askTemplate. It runs
// the original /new again with the chosen template, so the sender's link, the
// group's project and the defaults are all checked at the time of the press.
func (h *CommandHandler) handleNewChoice(ctx context.Context, cb *CallbackQuery) {
	answer := func(text string, alert bool) {
		if err := h.api.AnswerCallbackQuery(ctx, cb.ID, text, alert); err != nil {
			h.log.Error("Failed to answer callback query", "error", err)
		}
	}
	// Telegram leaves the replied-to message out when it was deleted or the
	// question is too old.
	if cb.From == nil || cb.Message == nil || cb.Message.ReplyToMessage == nil || cb.Message.ReplyToMessage.From == nil {
		answer(newChoiceGone, true)
		return
	}
	orig := *cb.Message.ReplyToMessage
	orig.Chat = cb.Message.Chat
	if cmd, _, _ := strings.Cut(strings.TrimSpace(orig.Text), " "); cmd != "/new" && !strings.HasPrefix(cmd, "/new@") {
		answer(newChoiceGone, true) // edited since
		return
	}
	if orig.From.ID != cb.From.ID {
		answer("Only the person who sent /new can choose.", true)
		return
	}
	var chosen templateChoice
	for _, set := range h.templateChoices {
		for _, c := range set {
			if choiceData(c.template) == cb.Data {
				chosen = c
			}
		}
	}
	if chosen.template == "" {
		answer(newChoiceGone, true)
		return
	}
	answer("", false)
	if _, err := h.api.EditMessageText(ctx, cb.Message.Chat.ID, cb.Message.MessageID, "Template: "+chosen.label, "",
		&InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}); err != nil {
		h.log.Warn("Failed to edit template choices", "chat_id", cb.Message.Chat.ID, "error", err)
	}
	h.createFromCommand(&orig, chosen.template)
}
