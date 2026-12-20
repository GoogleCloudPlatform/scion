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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Plugin config keys of the /key command (connecting a person's own
// subscription through a key broker service), with environment fallbacks.
const (
	envKeysURL             = "SCION_TELEGRAM_KEYS_URL"
	envKeysTokenFile       = "SCION_TELEGRAM_KEYS_TOKEN_FILE"
	configKeyKeysURL       = "keys_url"
	configKeyKeysTokenFile = "keys_token_file"
	// configKeyKeysPersonHeader names the request header that carries the
	// linked user's email to the key broker.
	configKeyKeysPersonHeader = "keys_person_header"
	defaultKeysPersonHeader   = "X-Person-Email"
)

const (
	keyMaxExpiresIn  = 1800
	keyTokenWait     = 10 * time.Minute
	keyPollInterval  = 10 * time.Second
	keyUnavailable   = "Connecting a subscription is unavailable right now."
	keyGroupRefusal  = "Connecting a subscription works only in a direct chat with the bot"
	keyHint          = "Commands: /key claude, /key chatgpt, /key off claude, /key off chatgpt."
	keyGenericFailed = "That did not work, please try again later."
)

// keyBroker talks to the trusted key-broker API and keeps the
// per-user state of /key (pending Claude token, running ChatGPT login).
type keyBroker struct {
	baseURL   string
	tokenFile string
	// personHeader carries the user email in each request.
	personHeader string
	client       *http.Client

	tokenWait    time.Duration
	pollInterval time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	pending map[int64]keyPending // telegram user ID -> awaited Claude token
	flows   map[int64]struct{}   // telegram user IDs with a running ChatGPT login
}

type keyPending struct {
	chatID  int64
	expires time.Time
}

func newKeyBroker(baseURL, tokenFile, personHeader string) *keyBroker {
	if personHeader == "" {
		personHeader = defaultKeysPersonHeader
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &keyBroker{
		ctx:          ctx,
		cancel:       cancel,
		baseURL:      strings.TrimRight(baseURL, "/"),
		tokenFile:    tokenFile,
		personHeader: personHeader,
		client:       &http.Client{Timeout: 15 * time.Second},
		tokenWait:    keyTokenWait,
		pollInterval: keyPollInterval,
		pending:      map[int64]keyPending{},
		flows:        map[int64]struct{}{},
	}
}

// stop cancels running ChatGPT logins (broker Close or reconfigure).
func (k *keyBroker) stop() {
	if k != nil {
		k.cancel()
	}
}

type personKey struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
}

type deviceLogin struct {
	VerificationURL string `json:"verification_url"`
	UserCode        string `json:"user_code"`
	ExpiresIn       int    `json:"expires_in"`
}

// call performs one broker request and returns the status and body.
func (k *keyBroker) call(ctx context.Context, method, path, email, body string) (int, []byte, error) {
	tok, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return 0, nil, fmt.Errorf("read keys token file: %w", err)
	}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.baseURL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set(k.personHeader, email)
	if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, b, nil
}

func (k *keyBroker) list(ctx context.Context, email string) ([]personKey, int, error) {
	st, b, err := k.call(ctx, http.MethodGet, "/v1/person-keys", email, "")
	if err != nil || st != http.StatusOK {
		return nil, st, err
	}
	var keys []personKey
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, st, err
	}
	return keys, st, nil
}

// keyRefusalText maps a broker status to a user-facing sentence.
func keyRefusalText(status int) string {
	switch status {
	case http.StatusForbidden:
		return "Connecting a subscription is not available for your account."
	case http.StatusNotFound:
		return "You are not in the list of users of this assistant. Ask an administrator."
	}
	return keyGenericFailed
}

func keyStateText(keys []personKey, provider string) string {
	for _, k := range keys {
		if k.Provider != provider {
			continue
		}
		switch k.State {
		case "", "ready":
			return "subscription connected"
		case "pending":
			return "login not completed"
		}
		return "not connected"
	}
	return "not connected"
}

// handleKey implements /key. It returns true when the message was handled.
func (h *CommandHandler) handleKey(msg *TGMessage) {
	chatID := msg.Chat.ID
	if isGroupChat(chatID) {
		h.reply(chatID, keyGroupRefusal)
		return
	}
	if h.keys == nil {
		h.reply(chatID, keyUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mapping, _, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}
	email := mapping.ScionEmail
	uid := msg.From.ID

	fields := strings.Fields(msg.Text)
	args := fields[1:]
	k := h.keys
	k.clearPending(uid)

	switch {
	case len(args) == 0:
		keys, st, err := k.list(ctx, email)
		if err != nil || st != http.StatusOK {
			h.keyFail(chatID, st, err)
			return
		}
		h.reply(chatID, fmt.Sprintf("Claude: %s. ChatGPT: %s.\n%s",
			keyStateText(keys, "anthropic"), keyStateText(keys, "openai"), keyHint))
	case strings.EqualFold(args[0], "claude") && len(args) == 1:
		k.setPending(uid, chatID)
		h.reply(chatID, "Run claude setup-token on your computer and send the token in your next message within 10 minutes. "+
			"I will delete the message with the token right away. The token passes through Telegram, so use it only for this connection.")
	case strings.EqualFold(args[0], "chatgpt") && len(args) == 1:
		h.startChatGPT(ctx, chatID, uid, email)
	case strings.EqualFold(args[0], "off") && len(args) == 2:
		provider := ""
		switch strings.ToLower(args[1]) {
		case "claude":
			provider = "anthropic"
		case "chatgpt":
			provider = "openai"
		}
		if provider == "" {
			h.reply(chatID, keyHint)
			return
		}
		st, _, err := k.call(ctx, http.MethodDelete, "/v1/person-keys/"+provider, email, "")
		if err != nil || st != http.StatusNoContent {
			h.keyFail(chatID, st, err)
			return
		}
		h.reply(chatID, "Disconnected")
	default:
		h.reply(chatID, keyHint)
	}
}

func (h *CommandHandler) keyFail(chatID int64, status int, err error) {
	if err != nil {
		h.log.Warn("key broker request failed", "error", err)
	}
	h.reply(chatID, keyRefusalText(status))
}

func (h *CommandHandler) startChatGPT(ctx context.Context, chatID, uid int64, email string) {
	k := h.keys
	k.mu.Lock()
	if _, busy := k.flows[uid]; busy {
		k.mu.Unlock()
		h.reply(chatID, "A ChatGPT login is already in progress, finish it with the link from the previous message.")
		return
	}
	k.flows[uid] = struct{}{}
	k.mu.Unlock()

	st, b, err := k.call(ctx, http.MethodPost, "/v1/person-keys/device", email, "")
	var dl deviceLogin
	if err == nil && st == http.StatusOK {
		if jerr := json.Unmarshal(b, &dl); jerr != nil || dl.VerificationURL == "" || dl.UserCode == "" {
			err = fmt.Errorf("bad device login response")
		}
	} else if err == nil {
		err = fmt.Errorf("device login status %d", st)
	}
	if err != nil {
		k.mu.Lock()
		delete(k.flows, uid)
		k.mu.Unlock()
		h.keyFail(chatID, st, err)
		return
	}
	if dl.ExpiresIn <= 0 {
		dl.ExpiresIn = 600
	}
	if dl.ExpiresIn > keyMaxExpiresIn {
		dl.ExpiresIn = keyMaxExpiresIn
	}
	mins := (dl.ExpiresIn + 59) / 60
	h.reply(chatID, fmt.Sprintf("Open %s and enter the code %s. The code is valid for %d min.", dl.VerificationURL, dl.UserCode, mins))

	go func() {
		defer func() {
			k.mu.Lock()
			delete(k.flows, uid)
			k.mu.Unlock()
		}()
		pctx, cancel := context.WithTimeout(k.ctx, time.Duration(dl.ExpiresIn)*time.Second)
		defer cancel()
		t := time.NewTicker(k.pollInterval)
		defer t.Stop()
		for {
			select {
			case <-pctx.Done():
				if k.ctx.Err() != nil {
					return // broker closed or reconfigured
				}
				h.reply(chatID, "Login not completed, please try again")
				return
			case <-t.C:
			}
			keys, _, err := k.list(pctx, email)
			if err != nil {
				continue
			}
			for _, key := range keys {
				if key.Provider != "openai" {
					continue
				}
				switch key.State {
				case "", "ready":
					h.reply(chatID, "ChatGPT connected")
					return
				case "pending":
				default: // denied, expired, ...
					h.reply(chatID, "Login was denied or expired, please try again")
					return
				}
			}
		}
	}()
}

func (k *keyBroker) setPending(uid, chatID int64) {
	k.mu.Lock()
	k.pending[uid] = keyPending{chatID: chatID, expires: time.Now().Add(k.tokenWait)}
	k.mu.Unlock()
}

func (k *keyBroker) clearPending(uid int64) {
	k.mu.Lock()
	delete(k.pending, uid)
	k.mu.Unlock()
}

// takePending reports whether the user awaits a Claude token in this chat
// and clears the wait.
func (k *keyBroker) takePending(uid, chatID int64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	p, ok := k.pending[uid]
	if !ok {
		return false
	}
	delete(k.pending, uid)
	return p.chatID == chatID && time.Now().Before(p.expires)
}

const (
	keyLooksLikeKeyReply = "This looks like a key. The message was deleted. To connect a subscription, send /key claude in a direct chat and send the key in your next message."
	keyDeleteFailed      = "Could not delete the message with the key, please delete it yourself."
)

// looksLikeKey reports whether text contains an Anthropic token.
func looksLikeKey(text string) bool { return strings.Contains(text, "sk-ant-") }

// inlineKeyToken returns the token of "/key claude <token>".
func inlineKeyToken(text string) (string, bool) {
	f := strings.Fields(text)
	if len(f) < 3 || !strings.EqualFold(f[1], "claude") {
		return "", false
	}
	cmd := f[0]
	if i := strings.Index(cmd, "@"); i != -1 {
		cmd = cmd[:i]
	}
	if cmd != "/key" || !looksLikeKey(f[2]) {
		return "", false
	}
	return f[2], true
}

// HandleKeyInput runs before command and agent routing, in every chat. A
// message that contains an Anthropic token is always intercepted: deleted and
// never passed on. In a private chat it is stored as the person's Claude key
// when a /key claude wait is active or the message is "/key claude <token>".
// Otherwise a "/" message cancels a pending wait (and is not consumed).
func (h *CommandHandler) HandleKeyInput(msg *TGMessage) bool {
	if msg == nil || msg.From == nil {
		return false
	}
	uid := msg.From.ID
	chatID := msg.Chat.ID
	if !looksLikeKey(msg.Text) {
		if h.keys == nil {
			return false
		}
		if strings.HasPrefix(msg.Text, "/") {
			h.keys.clearPending(uid)
			return false
		}
		if isGroupChat(chatID) || !h.keys.takePending(uid, chatID) {
			return false
		}
		h.consumeToken(msg, strings.TrimSpace(msg.Text))
		return true
	}

	token := strings.TrimSpace(msg.Text)
	waiting := false
	if h.keys != nil {
		if isGroupChat(chatID) {
			// A wait in another chat is not consumed here.
		} else if h.keys.takePending(uid, chatID) {
			waiting = true
		} else if t, ok := inlineKeyToken(msg.Text); ok {
			token, waiting = t, true
		}
		if strings.HasPrefix(msg.Text, "/") {
			h.keys.clearPending(uid)
		}
	}
	if waiting {
		h.consumeToken(msg, token)
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	deleted := h.api.DeleteMessage(ctx, chatID, msg.MessageID) == nil
	msg.Text, msg.Caption = "", ""
	if deleted {
		h.reply(chatID, keyLooksLikeKeyReply)
	} else {
		h.reply(chatID, keyDeleteFailed)
	}
	return true
}

// consumeToken deletes the token message, stores the token and replies.
func (h *CommandHandler) consumeToken(msg *TGMessage, token string) {
	chatID := msg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	deleted := h.api.DeleteMessage(ctx, chatID, msg.MessageID) == nil
	if !deleted {
		h.log.Warn("failed to delete key message", "chat_id", chatID)
		h.reply(chatID, keyDeleteFailed)
	}
	msg.Text, msg.Caption = "", "" // never let the token travel further
	mapping, err := h.store.GetUserMapping(ctx, strconv.FormatInt(msg.From.ID, 10))
	if err != nil || mapping == nil || mapping.ScionEmail == "" {
		h.reply(chatID, registerHint)
		return
	}
	if token == "" {
		h.reply(chatID, "The token was not accepted")
		return
	}
	st, _, cerr := h.keys.call(ctx, http.MethodPut, "/v1/person-keys/anthropic", mapping.ScionEmail, token)
	switch {
	case cerr != nil:
		h.log.Warn("key broker request failed", "error", cerr)
		h.reply(chatID, keyGenericFailed)
	case st == http.StatusNoContent:
		h.reply(chatID, "Claude connected")
	case st == http.StatusBadRequest:
		h.reply(chatID, "The token was not accepted")
	default:
		h.reply(chatID, keyRefusalText(st))
	}
}
