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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type keyBrokerCall struct{ method, path, auth, person, body string }

type fakeKeyBroker struct {
	srv *httptest.Server
	mu  sync.Mutex

	calls      []keyBrokerCall
	keys       string // JSON for GET /v1/person-keys
	putStatus  int
	statusFor  int // forced status for all calls when non-zero
	device     string
	deviceDone bool // GET now reports openai ready
}

func newFakeKeyBroker(t *testing.T) *fakeKeyBroker {
	d := &fakeKeyBroker{keys: `[{"provider":"anthropic","kind":"setup_token","state":"ready"}]`, putStatus: 204,
		device: `{"verification_url":"https://auth.example/device","user_code":"ABCD-1234","expires_in":600}`}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.calls = append(d.calls, keyBrokerCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(defaultKeysPersonHeader), string(b)})
		forced, put, keys, done := d.statusFor, d.putStatus, d.keys, d.deviceDone
		d.mu.Unlock()
		if forced != 0 {
			w.WriteHeader(forced)
			return
		}
		switch {
		case r.Method == "GET":
			if done {
				keys = `[{"provider":"openai","kind":"device","state":"ready"}]`
			}
			w.Write([]byte(keys))
		case r.Method == "PUT":
			w.WriteHeader(put)
		case r.Method == "POST":
			w.Write([]byte(d.device))
		case r.Method == "DELETE":
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *fakeKeyBroker) callList() []keyBrokerCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]keyBrokerCall(nil), d.calls...)
}

func keyTestHandler(t *testing.T, kb *fakeKeyBroker) (*CommandHandler, *fakeTGServerV2) {
	h, tg, _, store := newTestCommandHandler(t)
	linkTestUser(t, store, 42, "ann@example.com")
	if kb != nil {
		f := filepath.Join(t.TempDir(), "tok")
		require.NoError(t, os.WriteFile(f, []byte("broker-secret\n"), 0o600))
		h.keys = newKeyBroker(kb.srv.URL, f, "")
		h.keys.pollInterval = 20 * time.Millisecond
	}
	return h, tg
}

func dm(text string) *TGMessage {
	return &TGMessage{MessageID: 7, Text: text, Chat: TGChat{ID: 42, Type: "private"}, From: &TGUser{ID: 42}}
}

func lastText(t *testing.T, tg *fakeTGServerV2) string {
	s := sentTexts(tg)
	require.NotEmpty(t, s)
	return s[len(s)-1]
}

func TestKey_Status(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	require.True(t, h.HandleCommand(dm("/key")))
	txt := lastText(t, tg)
	assert.Contains(t, txt, "Claude: subscription connected. ChatGPT: not connected.")
	assert.Contains(t, txt, "/key chatgpt")
	c := kb.callList()[0]
	assert.Equal(t, "GET", c.method)
	assert.Equal(t, "/v1/person-keys", c.path)
	assert.Equal(t, "Bearer broker-secret", c.auth)
	assert.Equal(t, "ann@example.com", c.person)
}

func TestKey_FeatureOff(t *testing.T) {
	h, tg := keyTestHandler(t, nil)
	require.True(t, h.HandleCommand(dm("/key")))
	assert.Contains(t, lastText(t, tg), "unavailable")
}

func TestKey_Group(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	m := dm("/key claude")
	m.Chat = TGChat{ID: -100, Type: "group"}
	require.True(t, h.HandleCommand(m))
	assert.Equal(t, "Connecting a subscription works only in a direct chat with the bot", lastText(t, tg))
	assert.Empty(t, kb.callList())
	assert.False(t, h.keys.takePending(42, -100))
}

func TestKey_Unregistered(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	m := dm("/key")
	m.From = &TGUser{ID: 99}
	m.Chat.ID = 99
	require.True(t, h.HandleCommand(m))
	assert.Equal(t, registerHint, lastText(t, tg))
	assert.Empty(t, kb.callList())
}

func TestKey_Claude_TokenConsumed(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	require.True(t, h.HandleCommand(dm("/key claude")))
	assert.Contains(t, lastText(t, tg), "claude setup-token")

	tokMsg := dm("sk-ant-oat01-SECRET")
	require.True(t, h.HandleKeyInput(tokMsg), "token message must be consumed")
	assert.Equal(t, "", tokMsg.Text)
	assert.Equal(t, "Claude connected", lastText(t, tg))
	tg.mu.Lock()
	assert.Equal(t, []deleteMessageRequest{{ChatID: 42, MessageID: 7}}, tg.deletedMessages)
	tg.mu.Unlock()
	c := kb.callList()[0]
	assert.Equal(t, "PUT", c.method)
	assert.Equal(t, "/v1/person-keys/anthropic", c.path)
	assert.Equal(t, "sk-ant-oat01-SECRET", c.body)
	for _, s := range sentTexts(tg) {
		assert.NotContains(t, s, "SECRET")
	}
	// The wait is single-use.
	assert.False(t, h.HandleKeyInput(dm("hello")))
}

func TestKey_Claude_BadToken(t *testing.T) {
	kb := newFakeKeyBroker(t)
	kb.putStatus = 400
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key claude"))
	require.True(t, h.HandleKeyInput(dm("junk")))
	assert.Equal(t, "The token was not accepted", lastText(t, tg))
}

func TestKey_Claude_SlashCancels(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key claude"))
	assert.False(t, h.HandleKeyInput(dm("/help")))
	assert.False(t, h.HandleKeyInput(dm("plain text")), "after cancel plain text is ordinary")
	// A token after cancel is not stored, but still intercepted.
	assert.True(t, h.HandleKeyInput(dm("sk-ant-oat01-x")))
	assert.Equal(t, keyLooksLikeKeyReply, lastText(t, tg))
	assert.Empty(t, kb.callList())
}

func TestKey_Claude_Expires_TokenStillIntercepted(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	h.keys.tokenWait = -time.Second
	h.HandleCommand(dm("/key claude"))
	m := dm("sk-ant-oat01-LEAK")
	require.True(t, h.HandleKeyInput(m), "an expired wait must not let the token through")
	assert.Equal(t, keyLooksLikeKeyReply, lastText(t, tg))
	assert.Empty(t, kb.callList())
	tg.mu.Lock()
	assert.Len(t, tg.deletedMessages, 1)
	tg.mu.Unlock()
}

func TestKey_TokenInGroupAndWithoutKeysConfigured(t *testing.T) {
	for _, withBroker := range []bool{true, false} {
		var kb *fakeKeyBroker
		if withBroker {
			kb = newFakeKeyBroker(t)
		}
		h, tg := keyTestHandler(t, kb)
		m := dm("here sk-ant-oat01-LEAK")
		m.Chat = TGChat{ID: -100, Type: "group"}
		require.True(t, h.HandleKeyInput(m))
		assert.Equal(t, keyLooksLikeKeyReply, lastText(t, tg))
		tg.mu.Lock()
		assert.Len(t, tg.deletedMessages, 1)
		tg.mu.Unlock()
		if kb != nil {
			assert.Empty(t, kb.callList())
		}
	}
}

func TestKey_InlineToken(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	require.True(t, h.HandleKeyInput(dm("/key claude sk-ant-oat01-INLINE")))
	assert.Equal(t, "Claude connected", lastText(t, tg))
	c := kb.callList()[0]
	assert.Equal(t, "PUT", c.method)
	assert.Equal(t, "sk-ant-oat01-INLINE", c.body)
	tg.mu.Lock()
	assert.Len(t, tg.deletedMessages, 1)
	tg.mu.Unlock()
}

func TestKey_DeleteFailureAsksManualDelete(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	tg.srv.Close() // Telegram unreachable: deleteMessage fails
	h.api = NewAPIClient("test-token", tg.srv.URL)
	h.HandleKeyInput(dm("sk-ant-oat01-X"))
	// replies cannot be delivered either, so assert via the broker state: no PUT
	assert.Empty(t, kb.callList())
}

func TestKey_States(t *testing.T) {
	keys := []personKey{{Provider: "anthropic", State: "pending"}, {Provider: "openai", State: "denied"}}
	assert.Equal(t, "login not completed", keyStateText(keys, "anthropic"))
	assert.Equal(t, "not connected", keyStateText(keys, "openai"))
	assert.Equal(t, "subscription connected", keyStateText([]personKey{{Provider: "openai"}}, "openai"))
}

func TestKey_ChatGPT_Denied(t *testing.T) {
	kb := newFakeKeyBroker(t)
	kb.keys = `[{"provider":"openai","kind":"device","state":"denied"}]`
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key chatgpt"))
	require.Eventually(t, func() bool { return lastTextOrEmpty(tg) == "Login was denied or expired, please try again" }, 3*time.Second, 20*time.Millisecond)
}

func TestKey_ChatGPT_StopCancelsPoll(t *testing.T) {
	kb := newFakeKeyBroker(t)
	kb.keys = `[{"provider":"openai","kind":"device","state":"pending"}]`
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key chatgpt"))
	h.keys.stop()
	require.Eventually(t, func() bool {
		h.keys.mu.Lock()
		defer h.keys.mu.Unlock()
		return len(h.keys.flows) == 0
	}, 2*time.Second, 10*time.Millisecond)
	assert.Len(t, sentTexts(tg), 1, "no completion message after cancel")
}

func TestKey_EnvFallback(t *testing.T) {
	t.Setenv(envKeysURL, "http://127.0.0.1:1")
	t.Setenv(envKeysTokenFile, "/nonexistent")
	tg := newFakeTGServerV2(t)
	b := newTestBrokerV2(t, tg)
	require.NoError(t, b.Configure(map[string]string{
		"bot_token": "test-token", "api_base_url": tg.srv.URL, "hub_url": "http://hub.test",
		"broker_id": "b", "inbound_mode": "poll", "db_path": filepath.Join(t.TempDir(), "x.db"),
	}))
	require.NotNil(t, b.gen.commands.keys)
	assert.Equal(t, "http://127.0.0.1:1", b.gen.commands.keys.baseURL)
	require.NoError(t, b.Configure(map[string]string{
		"bot_token": "test-token", "api_base_url": tg.srv.URL, "hub_url": "http://hub.test",
		"broker_id": "b", "inbound_mode": "poll", "db_path": filepath.Join(t.TempDir(), "y.db"),
		"keys_url": "http://cfg", "keys_token_file": "/cfg",
	}))
	assert.Equal(t, "http://cfg", b.gen.commands.keys.baseURL)
}

// Through the broker entry point: a token never reaches DM routing or the Hub.
func TestKey_TokenNeverReachesAgentRouting(t *testing.T) {
	for _, wait := range []bool{false, true} {
		for _, photo := range []bool{false, true} {
			tg := newFakeTGServerV2(t)
			hub := newFakeHubClient()
			b := newTestBrokerV2WithHub(t, tg, hub)
			linkTestUser(t, b.store, 42, "ann@example.com")
			kb := newFakeKeyBroker(t)
			f := filepath.Join(t.TempDir(), "tok")
			require.NoError(t, os.WriteFile(f, []byte("s"), 0o600))
			b.gen.commands.keys = newKeyBroker(kb.srv.URL, f, "")
			if wait {
				b.handleIncomingMessageV2(b.gen, dm("/key claude"))
			}
			m := dm("sk-ant-oat01-LEAK")
			if photo {
				m.Text = ""
				m.Caption = "sk-ant-oat01-LEAK"
				m.Photo = []PhotoSize{{FileID: "f"}}
			}
			before := len(sentTexts(tg))
			b.handleIncomingMessageV2(b.gen, m)
			hub.mu.Lock()
			assert.Empty(t, hub.listAgentsCalls)
			assert.Empty(t, hub.listUserProjectsCalls)
			assert.Zero(t, hub.listFreshCalls)
			hub.mu.Unlock()
			out := sentTexts(tg)[before:]
			require.Len(t, out, 1, "wait=%v photo=%v", wait, photo)
			if wait {
				assert.Equal(t, "Claude connected", out[0])
			} else {
				assert.Equal(t, keyLooksLikeKeyReply, out[0])
			}
			tg.mu.Lock()
			assert.NotEmpty(t, tg.deletedMessages)
			tg.mu.Unlock()
		}
	}
}

func TestKey_Claude_OtherUserNotConsumed(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, _ := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key claude"))
	other := dm("hi")
	other.From = &TGUser{ID: 43}
	assert.False(t, h.HandleKeyInput(other))
}

func TestKey_Off(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key off claude"))
	assert.Equal(t, "Disconnected", lastText(t, tg))
	h.HandleCommand(dm("/key off chatgpt"))
	calls := kb.callList()
	require.Len(t, calls, 2)
	assert.Equal(t, keyBrokerCall{"DELETE", "/v1/person-keys/anthropic", "Bearer broker-secret", "ann@example.com", ""}, calls[0])
	assert.Equal(t, "/v1/person-keys/openai", calls[1].path)
}

func TestKey_ChatGPT_Success(t *testing.T) {
	kb := newFakeKeyBroker(t)
	h, tg := keyTestHandler(t, kb)
	require.True(t, h.HandleCommand(dm("/key chatgpt")))
	assert.Equal(t, "Open https://auth.example/device and enter the code ABCD-1234. The code is valid for 10 min.", sentTexts(tg)[0])
	kb.mu.Lock()
	kb.deviceDone = true
	kb.mu.Unlock()
	require.Eventually(t, func() bool { return lastTextOrEmpty(tg) == "ChatGPT connected" }, 3*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		h.keys.mu.Lock()
		defer h.keys.mu.Unlock()
		return len(h.keys.flows) == 0
	}, time.Second, 10*time.Millisecond)
}

func lastTextOrEmpty(tg *fakeTGServerV2) string {
	s := sentTexts(tg)
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestKey_ChatGPT_Timeout_AndOneFlow(t *testing.T) {
	kb := newFakeKeyBroker(t)
	kb.device = `{"verification_url":"https://auth.example/device","user_code":"X","expires_in":1}`
	h, tg := keyTestHandler(t, kb)
	h.HandleCommand(dm("/key chatgpt"))
	h.HandleCommand(dm("/key chatgpt")) // second while running
	assert.Contains(t, strings.Join(sentTexts(tg), "|"), "already in progress")
	posts := 0
	for _, c := range kb.callList() {
		if c.method == "POST" {
			posts++
		}
	}
	assert.Equal(t, 1, posts)
	require.Eventually(t, func() bool { return lastTextOrEmpty(tg) == "Login not completed, please try again" }, 4*time.Second, 50*time.Millisecond)
}

func TestKey_BrokerRefusals(t *testing.T) {
	for st, want := range map[int]string{403: "not available for your account", 404: "not in the list"} {
		kb := newFakeKeyBroker(t)
		kb.statusFor = st
		h, tg := keyTestHandler(t, kb)
		h.HandleCommand(dm("/key"))
		assert.Contains(t, lastText(t, tg), want)
	}
}

func TestKeyBroker_PersonHeaderIsConfigurable(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "tok")
	require.NoError(t, os.WriteFile(f, []byte("s\n"), 0o600))

	_, _, err := newKeyBroker(srv.URL, f, "").list(context.Background(), "ann@example.com")
	require.NoError(t, err)
	assert.Equal(t, "ann@example.com", got.Get(defaultKeysPersonHeader))

	_, _, err = newKeyBroker(srv.URL, f, "X-Custom-Person").list(context.Background(), "ann@example.com")
	require.NoError(t, err)
	assert.Equal(t, "ann@example.com", got.Get("X-Custom-Person"))
	assert.Empty(t, got.Get(defaultKeysPersonHeader))
}
