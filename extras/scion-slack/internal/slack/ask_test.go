package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	slackapi "github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// askDelivery records what an ask-user answer handler sends to the hub.
type askDelivery struct {
	msgs   []*messages.StructuredMessage
	result *hubError
}

func (d *askDelivery) deliver(topic string, msg *messages.StructuredMessage) *hubError {
	d.msgs = append(d.msgs, msg)
	return d.result
}

func (f *commandFixture) createPendingAsk(t *testing.T) {
	t.Helper()
	require.NoError(t, f.store.CreatePendingAskUser(context.Background(), &PendingAskUser{
		RequestID: "req-1",
		MessageTS: "1.0",
		ChannelID: "C1",
		AgentSlug: "alpha",
		ProjectID: "proj-1",
		Choices:   []string{"yes", "no"},
		ExpiresAt: time.Now().Add(time.Hour),
	}))
}

func (f *commandFixture) askResponded(t *testing.T) bool {
	t.Helper()
	pending, err := f.store.GetPendingAskUser(context.Background(), "req-1")
	require.NoError(t, err)
	require.NotNil(t, pending)
	return pending.Responded
}

// askAnswerPaths drives each way a Slack user answers an agent question.
var askAnswerPaths = []struct {
	name   string
	answer func(f *commandFixture, d *askDelivery)
	text   string
}{
	{
		name: "option button",
		text: "yes",
		answer: func(f *commandFixture, d *askDelivery) {
			action := &slackapi.BlockAction{ActionID: "ask:opt:req-1:0", Value: "yes"}
			var cb slackapi.InteractionCallback
			cb.Channel.ID = "C1"
			cb.User.ID = "U1"
			cb.ActionCallback.BlockActions = []*slackapi.BlockAction{action}
			HandleBlockAction(context.Background(), f.slack.client(), f.store, f.hub.client(), d.deliver, cb, action, slog.Default())
		},
	},
	{
		name: "reply form",
		text: "free text answer",
		answer: func(f *commandFixture, d *askDelivery) {
			var cb slackapi.InteractionCallback
			cb.User.ID = "U1"
			cb.View.CallbackID = "ask:modal:req-1"
			cb.View.State = &slackapi.ViewState{Values: map[string]map[string]slackapi.BlockAction{
				"response_block": {"response": {Value: "free text answer"}},
			}}
			HandleViewSubmission(context.Background(), f.slack.client(), f.store, d.deliver, cb, slog.Default())
		},
	},
}

func TestAskAnswer_SentAsTheLinkedUser(t *testing.T) {
	for _, p := range askAnswerPaths {
		t.Run(p.name, func(t *testing.T) {
			f := newCommandFixture(t)
			f.linkUser(t, "alice@example.com")
			f.createPendingAsk(t)
			d := &askDelivery{}

			p.answer(f, d)

			require.Len(t, d.msgs, 1)
			assert.Equal(t, "user:alice@example.com", d.msgs[0].Sender)
			assert.Equal(t, p.text, d.msgs[0].Msg)
			assert.True(t, f.askResponded(t))
		})
	}
}

func TestAskAnswer_LinkWithoutEmailAsksToReRegister(t *testing.T) {
	for _, p := range askAnswerPaths {
		t.Run(p.name, func(t *testing.T) {
			f := newCommandFixture(t)
			f.linkUser(t, "")
			f.createPendingAsk(t)
			d := &askDelivery{}

			p.answer(f, d)

			assert.Empty(t, d.msgs, "no answer is sent without a linked Scion email")
			assert.Equal(t, missingEmailLinkText, f.slack.lastText(t))
			assert.False(t, f.askResponded(t), "the question stays open")
		})
	}
}

func TestAskAnswer_WithoutLinkedAccountAsksToRegister(t *testing.T) {
	for _, p := range askAnswerPaths {
		t.Run(p.name, func(t *testing.T) {
			f := newCommandFixture(t)
			f.createPendingAsk(t)
			d := &askDelivery{}

			p.answer(f, d)

			assert.Empty(t, d.msgs, "no answer is sent without a linked account")
			assert.Contains(t, f.slack.lastText(t), "/scion register")
			assert.False(t, f.askResponded(t), "the question stays open")
		})
	}
}

func TestAskAnswer_DeliveryErrorIsShownAndQuestionStaysOpen(t *testing.T) {
	for _, p := range askAnswerPaths {
		t.Run(p.name, func(t *testing.T) {
			f := newCommandFixture(t)
			f.linkUser(t, "alice@example.com")
			f.createPendingAsk(t)
			d := &askDelivery{result: &hubError{StatusCode: 403, Code: "message_denied", Message: "Message delivery denied"}}

			p.answer(f, d)

			require.Len(t, d.msgs, 1)
			assert.Equal(t, "Your Scion account (alice@example.com) doesn't have permission to message this agent. Ask a project owner.", f.slack.lastText(t))
			assert.False(t, f.askResponded(t), "the user can answer again")
		})
	}
}

func collectButtons(blocks []slackapi.Block) []*slackapi.ButtonBlockElement {
	var buttons []*slackapi.ButtonBlockElement
	for _, blk := range blocks {
		ab, ok := blk.(*slackapi.ActionBlock)
		if !ok {
			continue
		}
		for _, elem := range ab.Elements.ElementSet {
			if btn, ok := elem.(*slackapi.ButtonBlockElement); ok {
				buttons = append(buttons, btn)
			}
		}
	}
	return buttons
}

func TestRenderInputNeededBlocks_WithChoices(t *testing.T) {
	msg := &messages.StructuredMessage{
		Type: messages.TypeInputNeeded,
		Msg:  "Deploy to production?",
		Metadata: map[string]string{
			"choices": `["Approve","Reject","Hold"]`,
		},
	}

	blocks := RenderInputNeededBlocks(msg, "deployer", "req-42")
	buttons := collectButtons(blocks)

	require.Len(t, buttons, 5, "3 choice buttons plus Reply and Dismiss")
	assert.Equal(t, "ask:opt:req-42:0", buttons[0].ActionID)
	assert.Equal(t, "Approve", buttons[0].Text.Text)
	assert.Equal(t, "Approve", buttons[0].Value)

	assert.Equal(t, "ask:opt:req-42:1", buttons[1].ActionID)
	assert.Equal(t, "Reject", buttons[1].Text.Text)
	assert.Equal(t, "Reject", buttons[1].Value)

	assert.Equal(t, "ask:opt:req-42:2", buttons[2].ActionID)
	assert.Equal(t, "Hold", buttons[2].Text.Text)
	assert.Equal(t, "Hold", buttons[2].Value)

	assert.Equal(t, "ask:reply:req-42", buttons[3].ActionID)
	assert.Equal(t, "ask:dismiss:req-42", buttons[4].ActionID)
}

func TestRenderInputNeededBlocks_WithoutChoices(t *testing.T) {
	msg := &messages.StructuredMessage{
		Type: messages.TypeInputNeeded,
		Msg:  "What should I name the package?",
	}

	blocks := RenderInputNeededBlocks(msg, "coder", "req-plain")
	buttons := collectButtons(blocks)

	require.Len(t, buttons, 2)
	assert.Equal(t, "ask:reply:req-plain", buttons[0].ActionID)
	assert.Equal(t, "ask:dismiss:req-plain", buttons[1].ActionID)
}

func TestRenderInputNeededBlocks_InvalidOrFallbackChoices(t *testing.T) {
	many := make([]string, 26)
	for i := range many {
		many[i] = fmt.Sprintf("Choice %d", i+1)
	}
	manyJSON, err := json.Marshal(many)
	require.NoError(t, err)

	cases := []struct {
		name    string
		choices string
	}{
		{name: "invalid JSON", choices: "not-json"},
		{name: "empty array", choices: "[]"},
		{name: "blank entry", choices: `["yes","  "]`},
		{name: "more than 25 choices", choices: string(manyJSON)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := &messages.StructuredMessage{
				Type:     messages.TypeInputNeeded,
				Msg:      "Pick one",
				Metadata: map[string]string{"choices": tc.choices},
			}
			blocks := RenderInputNeededBlocks(msg, "coder", "req-fb")
			buttons := collectButtons(blocks)
			require.Len(t, buttons, 2)
			assert.Equal(t, "ask:reply:req-fb", buttons[0].ActionID)
			assert.Equal(t, "ask:dismiss:req-fb", buttons[1].ActionID)
		})
	}
}

func TestRenderInputNeededBlocks_TruncatesLongChoiceLabel(t *testing.T) {
	longChoice := strings.Repeat("a", 100)
	raw, err := json.Marshal([]string{longChoice, "Short"})
	require.NoError(t, err)

	msg := &messages.StructuredMessage{
		Type:     messages.TypeInputNeeded,
		Msg:      "Choose an option",
		Metadata: map[string]string{"choices": string(raw)},
	}

	blocks := RenderInputNeededBlocks(msg, "coder", "req-long")
	buttons := collectButtons(blocks)

	require.Len(t, buttons, 4)
	assert.Equal(t, "ask:opt:req-long:0", buttons[0].ActionID)
	assert.LessOrEqual(t, utf8.RuneCountInString(buttons[0].Text.Text), 75)
	assert.True(t, strings.HasSuffix(buttons[0].Text.Text, "…"))
	assert.Equal(t, longChoice, buttons[0].Value)
}

func TestHandleAskCallback_OptionActionIDParsing(t *testing.T) {
	t.Run("indexed option delivers matching choice", func(t *testing.T) {
		f := newCommandFixture(t)
		f.linkUser(t, "alice@example.com")
		f.createPendingAsk(t)
		d := &askDelivery{}

		action := &slackapi.BlockAction{ActionID: "ask:opt:req-1:1", Value: "no"}
		var cb slackapi.InteractionCallback
		cb.Channel.ID = "C1"
		cb.User.ID = "U1"
		cb.ActionCallback.BlockActions = []*slackapi.BlockAction{action}

		HandleBlockAction(context.Background(), f.slack.client(), f.store, f.hub.client(), d.deliver, cb, action, slog.Default())

		require.Len(t, d.msgs, 1)
		assert.Equal(t, "no", d.msgs[0].Msg)
		assert.Equal(t, "req-1", d.msgs[0].Metadata["ask_request_id"])
		assert.True(t, f.askResponded(t))
	})

	t.Run("legacy three-part option action_id delivers value", func(t *testing.T) {
		f := newCommandFixture(t)
		f.linkUser(t, "alice@example.com")
		f.createPendingAsk(t)
		d := &askDelivery{}

		action := &slackapi.BlockAction{ActionID: "ask:opt:req-1", Value: "yes"}
		var cb slackapi.InteractionCallback
		cb.Channel.ID = "C1"
		cb.User.ID = "U1"
		cb.ActionCallback.BlockActions = []*slackapi.BlockAction{action}

		HandleBlockAction(context.Background(), f.slack.client(), f.store, f.hub.client(), d.deliver, cb, action, slog.Default())

		require.Len(t, d.msgs, 1)
		assert.Equal(t, "yes", d.msgs[0].Msg)
		assert.True(t, f.askResponded(t))
	})

	t.Run("out-of-range option index is ignored", func(t *testing.T) {
		f := newCommandFixture(t)
		f.linkUser(t, "alice@example.com")
		f.createPendingAsk(t)
		d := &askDelivery{}

		action := &slackapi.BlockAction{ActionID: "ask:opt:req-1:99", Value: "spoofed"}
		var cb slackapi.InteractionCallback
		cb.Channel.ID = "C1"
		cb.User.ID = "U1"
		cb.ActionCallback.BlockActions = []*slackapi.BlockAction{action}

		HandleBlockAction(context.Background(), f.slack.client(), f.store, f.hub.client(), d.deliver, cb, action, slog.Default())

		assert.Empty(t, d.msgs)
		assert.False(t, f.askResponded(t))
	})

	t.Run("non-numeric option index is ignored", func(t *testing.T) {
		f := newCommandFixture(t)
		f.linkUser(t, "alice@example.com")
		f.createPendingAsk(t)
		d := &askDelivery{}

		action := &slackapi.BlockAction{ActionID: "ask:opt:req-1:abc", Value: "yes"}
		var cb slackapi.InteractionCallback
		cb.Channel.ID = "C1"
		cb.User.ID = "U1"
		cb.ActionCallback.BlockActions = []*slackapi.BlockAction{action}

		HandleBlockAction(context.Background(), f.slack.client(), f.store, f.hub.client(), d.deliver, cb, action, slog.Default())

		assert.Empty(t, d.msgs)
		assert.False(t, f.askResponded(t))
	})
}

func TestAskChoice_PublishToDeliveredAnswer(t *testing.T) {
	var postedBlocksJSON string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path == "/chat.postMessage" {
			postedBlocksJSON = r.Form.Get("blocks")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C1","ts":"1.1"}`))
	}))
	t.Cleanup(srv.Close)

	store := newTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateUserMapping(ctx, &SlackUserMapping{
		SlackUserID:   "U1",
		SlackUsername: "alice",
		ScionUserID:   "uid-alice",
		ScionEmail:    "alice@example.com",
		LinkedAt:      time.Now(),
	}))

	client := slackapi.New("xoxb-test", slackapi.OptionAPIURL(srv.URL+"/"))
	b := NewBroker(nil)
	b.client = client
	b.store = store

	longChoice := "Deploy with canary rollout: " + strings.Repeat("x", 80)
	choicesJSON, err := json.Marshal([]string{"Cancel", longChoice})
	require.NoError(t, err)

	msg := &messages.StructuredMessage{
		Version:  messages.Version,
		Sender:   "agent:deployer",
		Msg:      "How should I proceed?",
		Type:     messages.TypeInputNeeded,
		Metadata: map[string]string{"slack_channel_id": "C1", "choices": string(choicesJSON)},
	}
	require.NoError(t, b.Publish(ctx, "scion.project.proj-1.agent.deployer.messages", msg))
	require.NotEmpty(t, postedBlocksJSON, "expected chat.postMessage with blocks")

	// Extract the rendered second choice button from the posted Block Kit JSON.
	var wireBlocks []struct {
		Type     string `json:"type"`
		Elements []struct {
			Type     string `json:"type"`
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"elements"`
	}
	require.NoError(t, json.Unmarshal([]byte(postedBlocksJSON), &wireBlocks))

	var optAction *slackapi.BlockAction
	for _, blk := range wireBlocks {
		if blk.Type != "actions" {
			continue
		}
		for _, elem := range blk.Elements {
			if strings.HasPrefix(elem.ActionID, "ask:opt:") && strings.HasSuffix(elem.ActionID, ":1") {
				optAction = &slackapi.BlockAction{
					ActionID: elem.ActionID,
					Value:    elem.Value,
				}
			}
		}
	}
	require.NotNil(t, optAction, "expected rendered second choice button in posted blocks")

	d := &askDelivery{}
	var cb slackapi.InteractionCallback
	cb.Channel.ID = "C1"
	cb.User.ID = "U1"
	cb.ActionCallback.BlockActions = []*slackapi.BlockAction{optAction}

	HandleBlockAction(ctx, client, store, nil, d.deliver, cb, optAction, slog.Default())

	require.Len(t, d.msgs, 1)
	assert.Equal(t, "user:alice@example.com", d.msgs[0].Sender)
	assert.Equal(t, "agent:deployer", d.msgs[0].Recipient)
	assert.Equal(t, longChoice, d.msgs[0].Msg, "full untruncated choice should be delivered")
}
