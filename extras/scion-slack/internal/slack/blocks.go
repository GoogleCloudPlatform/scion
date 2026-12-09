package slack

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	slackapi "github.com/slack-go/slack"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

const (
	maxSlackMessageLength    = 4000
	truncationSuffix         = "\n_[truncated]_"
	maxSlackChoiceButtons    = 25
	maxSlackButtonTextRunes  = 75
	maxSlackButtonValueRunes = 2000
)

// FormatMessage converts a StructuredMessage to Slack-compatible mrkdwn text.
func FormatMessage(msg *messages.StructuredMessage, agentSlug string) string {
	if msg == nil {
		return ""
	}

	var b strings.Builder

	slug := agentSlug
	if slug == "" {
		if strings.HasPrefix(msg.Sender, "agent:") {
			slug = strings.TrimPrefix(msg.Sender, "agent:")
		} else {
			slug = msg.Sender
		}
	}

	isAgentToAgent := strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "agent:")
	if isAgentToAgent {
		recipientSlug := strings.TrimPrefix(msg.Recipient, "agent:")
		fmt.Fprintf(&b, "*%s* → *%s*\n", slug, recipientSlug)
	} else if slug != "" {
		fmt.Fprintf(&b, "*%s*", slug)
		if msg.Status != "" {
			fmt.Fprintf(&b, " [%s]", msg.Status)
		}
		b.WriteString("\n")
	}

	if msg.Urgent {
		b.WriteString("*[URGENT]* ")
	}
	if msg.Broadcasted {
		b.WriteString("*[Broadcast]* ")
	}

	b.WriteString(messages.MarkdownToSlackMrkdwn(msg.Msg))

	if msg.Type == messages.TypeInputNeeded {
		b.WriteString("\n\nPlease reply to respond.")
	}

	return truncateMessage(b.String())
}

// FormatWebhookMessage formats a StructuredMessage for sending with per-agent
// identity (username override). The agent name is already shown as the sender,
// so the body omits the agent header.
func FormatWebhookMessage(msg *messages.StructuredMessage) string {
	if msg == nil {
		return ""
	}

	var b strings.Builder

	if msg.Urgent {
		b.WriteString("*[URGENT]* ")
	}
	if msg.Broadcasted {
		b.WriteString("*[Broadcast]* ")
	}

	if strings.HasPrefix(msg.Sender, "agent:") && strings.HasPrefix(msg.Recipient, "agent:") {
		recipientSlug := strings.TrimPrefix(msg.Recipient, "agent:")
		fmt.Fprintf(&b, "→ *%s*\n", recipientSlug)
	}

	if msg.Status != "" {
		fmt.Fprintf(&b, "[%s] ", msg.Status)
	}

	b.WriteString(messages.MarkdownToSlackMrkdwn(msg.Msg))

	return truncateMessage(b.String())
}

// FormatStateChange formats a TypeStateChange message as mrkdwn text.
func FormatStateChange(msg *messages.StructuredMessage, agentSlug string) string {
	if msg == nil {
		return ""
	}

	slug := agentSlug
	if slug == "" {
		if strings.HasPrefix(msg.Sender, "agent:") {
			slug = strings.TrimPrefix(msg.Sender, "agent:")
		} else {
			slug = msg.Sender
		}
	}

	status := msg.Status
	if status == "" {
		status = "unknown"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[%s] *%s*", strings.ToUpper(status), slug)

	if msg.Metadata != nil {
		if activity, ok := msg.Metadata["activity"]; ok && activity != "" {
			fmt.Fprintf(&b, " — %s", activity)
		}
	}

	if msg.Msg != "" {
		b.WriteString("\n")
		b.WriteString(messages.MarkdownToSlackMrkdwn(msg.Msg))
	}

	return truncateMessage(b.String())
}

// RenderInputNeededBlocks builds Block Kit blocks with action buttons for
// a TypeInputNeeded message.
func RenderInputNeededBlocks(msg *messages.StructuredMessage, agentSlug, requestID string) []slackapi.Block {
	if msg == nil {
		return nil
	}

	var blocks []slackapi.Block

	title := fmt.Sprintf("Input Needed — %s", agentSlug)
	blocks = append(blocks, slackapi.NewHeaderBlock(
		slackapi.NewTextBlockObject("plain_text", title, false, false),
	))

	if msg.Msg != "" {
		body := messages.MarkdownToSlackMrkdwn(msg.Msg)
		if len(body) > 3000 {
			body = truncateAtRuneBoundary(body, 2990) + truncationSuffix
		}
		blocks = append(blocks, slackapi.NewSectionBlock(
			slackapi.NewTextBlockObject("mrkdwn", body, false, false),
			nil, nil,
		))
	}

	blocks = append(blocks, slackapi.NewDividerBlock())

	if choices := inputNeededChoices(msg); len(choices) > 0 {
		choiceButtons := make([]slackapi.BlockElement, 0, len(choices))
		for idx, choice := range choices {
			choiceButtons = append(choiceButtons, slackapi.NewButtonBlockElement(
				fmt.Sprintf("ask:opt:%s:%d", requestID, idx),
				truncateRunes(choice, maxSlackButtonValueRunes),
				slackapi.NewTextBlockObject("plain_text", truncateButtonText(choice, maxSlackButtonTextRunes), false, false),
			))
		}
		blocks = append(blocks, slackapi.NewActionBlock("", choiceButtons...))
	}

	var buttons []slackapi.BlockElement
	buttons = append(buttons,
		slackapi.NewButtonBlockElement(
			fmt.Sprintf("ask:reply:%s", requestID),
			"reply",
			slackapi.NewTextBlockObject("plain_text", "Reply", false, false),
		),
		slackapi.NewButtonBlockElement(
			fmt.Sprintf("ask:dismiss:%s", requestID),
			"dismiss",
			slackapi.NewTextBlockObject("plain_text", "Dismiss", false, false),
		),
	)
	blocks = append(blocks, slackapi.NewActionBlock("", buttons...))

	return blocks
}

// inputNeededChoices parses msg.Metadata["choices"] (a JSON array of strings)
// and returns the choices if they can be rendered as Slack buttons, or nil
// when choices are absent, invalid, empty, blank, or exceed Slack's limit.
func inputNeededChoices(msg *messages.StructuredMessage) []string {
	if msg == nil || msg.Metadata["choices"] == "" {
		return nil
	}
	var choices []string
	if err := json.Unmarshal([]byte(msg.Metadata["choices"]), &choices); err != nil {
		return nil
	}
	if len(choices) == 0 || len(choices) > maxSlackChoiceButtons {
		return nil
	}
	for _, c := range choices {
		if strings.TrimSpace(c) == "" {
			return nil
		}
	}
	return choices
}

func truncateButtonText(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	r := []rune(text)
	if maxRunes == 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

func truncateRunes(text string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	return string([]rune(text)[:maxRunes])
}

// FormatSystemMessage formats a TypeSystem message as mrkdwn text.
// System messages are operational notices (e.g. scheduled events, delivery
// failures, port auto-expose) and are rendered with a gear prefix.
func FormatSystemMessage(msg *messages.StructuredMessage) string {
	if msg == nil {
		return ""
	}

	category := "system"
	if msg.Metadata != nil {
		if cat, ok := msg.Metadata["system_category"]; ok && cat != "" {
			category = cat
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, ":gear: *[%s]*", category)

	if msg.Status != "" {
		fmt.Fprintf(&b, " [%s]", msg.Status)
	}

	if msg.Msg != "" {
		b.WriteString("\n")
		b.WriteString(messages.MarkdownToSlackMrkdwn(msg.Msg))
	}

	return truncateMessage(b.String())
}

// truncateMessage ensures the message fits within Slack's message length limit.
func truncateMessage(text string) string {
	if len(text) <= maxSlackMessageLength {
		return text
	}
	cutoff := maxSlackMessageLength - len(truncationSuffix)
	if cutoff < 0 {
		cutoff = 0
	}
	cutoff = truncateAtRuneBoundaryLen(text, cutoff)
	return text[:cutoff] + truncationSuffix
}

func truncateAtRuneBoundary(text string, maxLen int) string {
	if len(text) <= maxLen {
		return text
	}
	cutoff := maxLen
	for cutoff > 0 && !utf8.RuneStart(text[cutoff]) {
		cutoff--
	}
	return text[:cutoff]
}

func truncateAtRuneBoundaryLen(text string, maxLen int) int {
	if maxLen >= len(text) {
		return len(text)
	}
	cutoff := maxLen
	for cutoff > 0 && !utf8.RuneStart(text[cutoff]) {
		cutoff--
	}
	return cutoff
}
