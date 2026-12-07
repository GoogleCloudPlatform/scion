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

// scion-broker-log is a minimal Scion message broker plugin that logs all
// messages flowing through the broker. It serves as both a reference
// implementation of the broker plugin interface and a debugging tool for
// inspecting message traffic.
//
// Usage:
//
//	scion-broker-log [flags]
//
// Hub configuration (server.yaml):
//
//	server:
//	  message_broker:
//	    enabled: true
//	    type: "broker-log"
//	  plugins:
//	    broker:
//	      broker-log:
//	        self_managed: true
//	        address: "localhost:9091"
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rcloneinit"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/hashicorp/go-plugin/runner"
)

// CLI flags
var (
	flagAddr    = flag.String("addr", "localhost:9091", "RPC listen address")
	flagTopic   = flag.String("topic", "scion.>", "Subscription pattern (NATS-style wildcards: * = one token, > = remainder)")
	flagJSON    = flag.Bool("json", false, "Output JSON Lines instead of human-readable format")
	flagFullMsg = flag.Bool("full-msg", false, "Show full message body (default truncates to 120 chars)")
	flagFields  = flag.String("fields", "", "Comma-separated fields to include (e.g. topic,sender,type,msg). Empty = all")
	flagForward = flag.String("forward", "", "Forward messages to another broker plugin at this address (e.g. localhost:9090 for scion-chat-app)")
)

func main() {
	rcloneinit.Restore()

	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fieldSet := parseFieldSet(*flagFields)

	bl := &brokerLog{
		log:           log,
		topicPattern:  *flagTopic,
		jsonOutput:    *flagJSON,
		fullMsg:       *flagFullMsg,
		fields:        fieldSet,
		subscriptions: make(map[string]bool),
	}

	if *flagForward != "" {
		downstream, err := connectDownstream(*flagForward, log, bl)
		if err != nil {
			log.Error("failed to connect to downstream broker", "addr", *flagForward, "error", err)
			os.Exit(1)
		}
		bl.downstream = downstream
		log.Info("forwarding enabled", "downstream", *flagForward)
	}

	listener, err := net.Listen("tcp", *flagAddr)
	if err != nil {
		log.Error("failed to listen", "addr", *flagAddr, "error", err)
		os.Exit(1)
	}

	pluginMap := map[string]goplugin.Plugin{
		plugin.BrokerPluginName: &plugin.BrokerPlugin{Impl: bl},
	}

	stdoutR, _ := io.Pipe()
	stderrR, _ := io.Pipe()

	rpcServer := &goplugin.RPCServer{
		Plugins: pluginMap,
		Stdout:  stdoutR,
		Stderr:  stderrR,
		DoneCh:  make(chan struct{}),
	}

	go rpcServer.Serve(listener)

	log.Info("broker-log started", "addr", listener.Addr().String(), "topic", *flagTopic)
	if *flagJSON {
		log.Info("output format: JSON Lines")
	} else {
		log.Info("output format: human-readable")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Info("shutting down", "signal", sig, "messages_logged", bl.msgCount.Load())
	listener.Close()
}

// brokerLog implements plugin.MessageBrokerPluginInterface and plugin.HostCallbacksAware.
// On each Publish() call it formats the message and writes it to stdout.
// When downstream is set, it also forwards all calls to another broker plugin.
type brokerLog struct {
	log           *slog.Logger
	topicPattern  string
	jsonOutput    bool
	fullMsg       bool
	fields        map[string]bool // nil = all fields
	hostCallbacks plugin.HostCallbacks
	downstream    *plugin.BrokerRPCClient // optional forwarding target
	mu            sync.RWMutex
	subscriptions map[string]bool
	configured    bool
	msgCount      atomic.Int64
}

var _ plugin.MessageBrokerPluginInterface = (*brokerLog)(nil)
var _ plugin.HostCallbacksAware = (*brokerLog)(nil)
var _ plugin.HostCallbacks = (*brokerLog)(nil)

func (b *brokerLog) Configure(config map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.configured = true

	keys := make([]string, 0, len(config))
	for k := range config {
		if !strings.HasPrefix(k, "_") {
			keys = append(keys, k)
		}
	}
	b.log.Info("configured", "config_keys", keys)

	if b.downstream != nil {
		if err := b.downstream.Configure(config); err != nil {
			b.log.Warn("downstream configure failed", "error", err)
		}
	}
	return nil
}

func (b *brokerLog) Publish(ctx context.Context, topic string, msg *messages.StructuredMessage) error {
	b.msgCount.Add(1)
	if b.jsonOutput {
		writeJSONLine(os.Stdout, topic, msg, b.fullMsg, b.fields)
	} else {
		writeHumanLine(os.Stdout, topic, msg, b.fullMsg, b.fields)
	}
	if b.downstream != nil {
		if err := b.downstream.Publish(ctx, topic, msg); err != nil {
			b.log.Warn("downstream publish failed", "topic", topic, "error", err)
		}
	}
	return nil
}

func (b *brokerLog) Subscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subscriptions[pattern] = true
	b.log.Info("hub subscribed us to pattern", "pattern", pattern)
	if b.downstream != nil {
		if err := b.downstream.Subscribe(pattern); err != nil {
			b.log.Warn("downstream subscribe failed", "pattern", pattern, "error", err)
		}
	}
	return nil
}

func (b *brokerLog) Unsubscribe(pattern string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.subscriptions, pattern)
	b.log.Info("hub unsubscribed us from pattern", "pattern", pattern)
	if b.downstream != nil {
		if err := b.downstream.Unsubscribe(pattern); err != nil {
			b.log.Warn("downstream unsubscribe failed", "pattern", pattern, "error", err)
		}
	}
	return nil
}

func (b *brokerLog) Close() error {
	b.log.Info("close requested", "messages_logged", b.msgCount.Load())
	if b.downstream != nil {
		if err := b.downstream.Close(); err != nil {
			b.log.Warn("downstream close failed", "error", err)
		}
	}
	return nil
}

func (b *brokerLog) GetInfo() (*plugin.PluginInfo, error) {
	return &plugin.PluginInfo{
		Name:         "scion-broker-log",
		Version:      "0.1.0",
		Capabilities: []string{"observer"},
	}, nil
}

func (b *brokerLog) HealthCheck() (*plugin.HealthStatus, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	status := "healthy"
	msg := "broker-log operational"
	if !b.configured {
		status = "degraded"
		msg = "not yet configured by hub"
	}

	return &plugin.HealthStatus{
		Status:  status,
		Message: msg,
		Details: map[string]string{
			"messages_logged": fmt.Sprintf("%d", b.msgCount.Load()),
		},
	}, nil
}

// SetHostCallbacks receives the reverse RPC channel from the hub and requests
// subscriptions for the configured topic pattern.
func (b *brokerLog) SetHostCallbacks(hc plugin.HostCallbacks) {
	b.mu.Lock()
	b.hostCallbacks = hc
	b.mu.Unlock()

	b.log.Info("host callbacks connected, requesting subscription", "pattern", b.topicPattern)

	go func() {
		for i := 0; i < 10; i++ {
			err := hc.RequestSubscription(b.topicPattern)
			if err == nil {
				b.log.Info("subscribed", "pattern", b.topicPattern)
				return
			}
			if err.Error() == "host callbacks not yet available" {
				b.log.Debug("host callbacks not ready, retrying", "attempt", i+1)
				time.Sleep(time.Second)
				continue
			}
			b.log.Error("failed to request subscription", "pattern", b.topicPattern, "error", err)
			return
		}
		b.log.Error("gave up requesting subscription after 10 attempts", "pattern", b.topicPattern)
	}()
}

func (b *brokerLog) RequestSubscription(pattern string) error {
	b.mu.RLock()
	hc := b.hostCallbacks
	b.mu.RUnlock()
	if hc == nil {
		return fmt.Errorf("host callbacks not available")
	}
	return hc.RequestSubscription(pattern)
}

func (b *brokerLog) CancelSubscription(pattern string) error {
	b.mu.RLock()
	hc := b.hostCallbacks
	b.mu.RUnlock()
	if hc == nil {
		return fmt.Errorf("host callbacks not available")
	}
	return hc.CancelSubscription(pattern)
}

// --- Downstream forwarding ---

// connectDownstream establishes a go-plugin RPC client connection to another
// broker plugin (e.g. scion-chat-app) running at the given address.
func connectDownstream(addr string, log *slog.Logger, hostCallbacks plugin.HostCallbacks) (*plugin.BrokerRPCClient, error) {
	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("resolve address %s: %w", addr, err)
	}

	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: goplugin.HandshakeConfig{
			ProtocolVersion:  plugin.BrokerPluginProtocolVersion,
			MagicCookieKey:   plugin.MagicCookieKey,
			MagicCookieValue: plugin.MagicCookieValue,
		},
		Plugins: map[string]goplugin.Plugin{
			plugin.BrokerPluginName: &plugin.BrokerPlugin{
				HostCallbacks: hostCallbacks,
			},
		},
		Reattach: &goplugin.ReattachConfig{
			Protocol:        goplugin.ProtocolNetRPC,
			ProtocolVersion: plugin.BrokerPluginProtocolVersion,
			Addr:            tcpAddr,
			Test:            true,
			ReattachFunc: func() (runner.AttachedRunner, error) {
				return &noopRunner{}, nil
			},
		},
	})

	rpcClient, err := client.Client()
	if err != nil {
		return nil, fmt.Errorf("connect to downstream: %w", err)
	}

	raw, err := rpcClient.Dispense(plugin.BrokerPluginName)
	if err != nil {
		return nil, fmt.Errorf("dispense broker plugin: %w", err)
	}

	brokerClient, ok := raw.(*plugin.BrokerRPCClient)
	if !ok {
		return nil, fmt.Errorf("dispensed plugin is %T, not *plugin.BrokerRPCClient", raw)
	}

	info, err := brokerClient.GetInfo()
	if err != nil {
		log.Warn("downstream GetInfo failed", "error", err)
	} else {
		log.Info("connected to downstream", "name", info.Name, "version", info.Version)
	}

	return brokerClient, nil
}

type noopRunner struct{}

func (r *noopRunner) Wait(_ context.Context) error { return nil }
func (r *noopRunner) Kill(_ context.Context) error { return nil }
func (r *noopRunner) ID() string                   { return "broker-log-downstream" }

func (r *noopRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

func (r *noopRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	return hostNet, hostAddr, nil
}

// --- Output formatting ---

func writeHumanLine(w io.Writer, topic string, msg *messages.StructuredMessage, fullMsg bool, fields map[string]bool) {
	ts := time.Now().Format("15:04:05.000")
	var b strings.Builder

	b.WriteString(ts)
	b.WriteString(" PUB ")

	if includeField(fields, "topic") {
		b.WriteString(topic)
	}
	b.WriteByte('\n')

	if includeField(fields, "sender") || includeField(fields, "recipient") {
		b.WriteString("  ")
		if includeField(fields, "sender") {
			b.WriteString("sender=")
			b.WriteString(msg.Sender)
			if msg.SenderID != "" {
				fmt.Fprintf(&b, " (%s)", msg.SenderID)
			}
		}
		if includeField(fields, "sender") && includeField(fields, "recipient") {
			b.WriteString(" → ")
		}
		if includeField(fields, "recipient") {
			b.WriteString("recipient=")
			b.WriteString(msg.Recipient)
			if msg.RecipientID != "" {
				fmt.Fprintf(&b, " (%s)", msg.RecipientID)
			}
		}
		b.WriteByte('\n')
	}

	if includeField(fields, "type") || includeField(fields, "status") {
		b.WriteString("  ")
		if includeField(fields, "type") {
			fmt.Fprintf(&b, "type=%s", msg.Type)
		}
		flags := flagsSummary(msg)
		if flags != "" {
			b.WriteString("  ")
			b.WriteString(flags)
		}
		if includeField(fields, "status") && msg.Status != "" {
			fmt.Fprintf(&b, "  status=%s", msg.Status)
		}
		b.WriteByte('\n')
	}

	target := plugin.ResolveConversationTarget(msg)
	if includeField(fields, "conversation") &&
		(target.ConversationID != "" || target.Surface != "" || target.Kind != "" || target.ExternalRef != "" || target.ParentRef != "" || target.DisplayName != "") {
		var parts []string
		if target.ConversationID != "" {
			parts = append(parts, "conversation="+target.ConversationID)
		}
		if target.Surface != "" {
			parts = append(parts, "surface="+target.Surface)
		}
		if target.Kind != "" {
			parts = append(parts, "kind="+target.Kind)
		}
		if target.ExternalRef != "" {
			parts = append(parts, "external_ref="+target.ExternalRef)
		}
		if target.ParentRef != "" {
			parts = append(parts, "parent_ref="+target.ParentRef)
		}
		if target.DisplayName != "" {
			parts = append(parts, fmt.Sprintf("display_name=%q", target.DisplayName))
		}
		fmt.Fprintf(&b, "  %s\n", strings.Join(parts, "  "))
	}

	if includeField(fields, "msg") && msg.Msg != "" {
		body := msg.Msg
		bodyLen := len(body)
		if !fullMsg && len(body) > 120 {
			body = body[:117] + "..."
		}
		body = strings.ReplaceAll(body, "\n", "\\n")
		fmt.Fprintf(&b, "  msg=%q [%d bytes]\n", body, bodyLen)
	}

	if includeField(fields, "attachments") && len(msg.Attachments) > 0 {
		fmt.Fprintf(&b, "  attachments=[%s]\n", strings.Join(msg.Attachments, ", "))
	}

	_, _ = io.WriteString(w, b.String())
}

type jsonEntry struct {
	Timestamp      string   `json:"ts"`
	Topic          string   `json:"topic,omitempty"`
	Sender         string   `json:"sender,omitempty"`
	SenderID       string   `json:"sender_id,omitempty"`
	Recipient      string   `json:"recipient,omitempty"`
	RecipientID    string   `json:"recipient_id,omitempty"`
	Type           string   `json:"type,omitempty"`
	Plain          bool     `json:"plain,omitempty"`
	Urgent         bool     `json:"urgent,omitempty"`
	Broadcasted    bool     `json:"broadcasted,omitempty"`
	Status         string   `json:"status,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty"`
	Surface        string   `json:"surface,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	ExternalRef    string   `json:"external_ref,omitempty"`
	ParentRef      string   `json:"parent_ref,omitempty"`
	DisplayName    string   `json:"display_name,omitempty"`
	MsgLen         int      `json:"msg_len,omitempty"`
	Msg            string   `json:"msg,omitempty"`
	Attachments    []string `json:"attachments,omitempty"`
}

func writeJSONLine(w io.Writer, topic string, msg *messages.StructuredMessage, fullMsg bool, fields map[string]bool) {
	e := jsonEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}

	if includeField(fields, "topic") {
		e.Topic = topic
	}
	if includeField(fields, "sender") {
		e.Sender = msg.Sender
		e.SenderID = msg.SenderID
	}
	if includeField(fields, "recipient") {
		e.Recipient = msg.Recipient
		e.RecipientID = msg.RecipientID
	}
	if includeField(fields, "type") {
		e.Type = msg.Type
		e.Plain = msg.Plain
		e.Urgent = msg.Urgent
		e.Broadcasted = msg.Broadcasted
	}
	if includeField(fields, "status") {
		e.Status = msg.Status
	}
	if includeField(fields, "conversation") {
		target := plugin.ResolveConversationTarget(msg)
		e.ConversationID = target.ConversationID
		e.Surface = target.Surface
		e.Kind = target.Kind
		e.ExternalRef = target.ExternalRef
		e.ParentRef = target.ParentRef
		e.DisplayName = target.DisplayName
	}
	if includeField(fields, "msg") {
		e.MsgLen = len(msg.Msg)
		if fullMsg {
			e.Msg = msg.Msg
		} else if len(msg.Msg) > 120 {
			e.Msg = msg.Msg[:117] + "..."
		} else {
			e.Msg = msg.Msg
		}
	}
	if includeField(fields, "attachments") {
		e.Attachments = msg.Attachments
	}

	data, _ := json.Marshal(e)
	_, _ = w.Write(data)
	_, _ = io.WriteString(w, "\n")
}

// --- Helpers ---

func flagsSummary(msg *messages.StructuredMessage) string {
	var parts []string
	if msg.Plain {
		parts = append(parts, "plain")
	}
	if msg.Urgent {
		parts = append(parts, "urgent")
	}
	if msg.Broadcasted {
		parts = append(parts, "broadcasted")
	}
	if len(parts) == 0 {
		return ""
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func parseFieldSet(s string) map[string]bool {
	if s == "" {
		return nil
	}
	fields := make(map[string]bool)
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f != "" {
			fields[f] = true
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}

func includeField(fields map[string]bool, name string) bool {
	if fields == nil {
		return true
	}
	return fields[name]
}
