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

package logging

import (
	"context"
	"log/slog"
	"sync/atomic"
)

// appliedHubName is the hub name the hub applied from its operational
// settings, or nil when none has been set. Log handlers are built during
// early logging init, before stored settings are loaded, from a startup
// value; once set, this value replaces it in the "hub" label of every record
// (ptone/scion#4903).
var appliedHubName atomic.Pointer[string]

// SetHubName records the hub name the hub applied from its operational
// settings, so every log handler labels its records with it instead of the
// name it was built with. An empty name clears it, and handlers return to
// their own name.
func SetHubName(name string) {
	if name == "" {
		appliedHubName.Store(nil)
		return
	}
	appliedHubName.Store(&name)
}

// addHubLabel sets the "hub" label to the applied hub name, or when none is
// set to startup, the name the handler was built with. No label is set when
// both are empty.
func addHubLabel(labels map[string]string, startup string) {
	if name := currentHubName(startup); name != "" {
		labels[AttrHub] = name
	}
}

// currentHubName returns the applied hub name, or when none is set the
// startup name a handler was built with.
func currentHubName(startup string) string {
	if p := appliedHubName.Load(); p != nil {
		return *p
	}
	return startup
}

// hubAttrHandler adds a top-level "hub" attribute to every record, with the
// value addHubLabel gives the Cloud Logging "hub" label, so an OTel backend
// can scope a query to one hub (Grafana Loki stores it as structured
// metadata). The name is read per record, so SetHubName applies to loggers
// built before it ran.
type hubAttrHandler struct {
	inner   slog.Handler
	startup string
}

// withHubAttr wraps h with hubAttrHandler. It returns h unchanged when h is
// nil.
func withHubAttr(h slog.Handler, startup string) slog.Handler {
	if h == nil {
		return nil
	}
	return &hubAttrHandler{inner: h, startup: startup}
}

func (h *hubAttrHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *hubAttrHandler) Handle(ctx context.Context, r slog.Record) error {
	if name := currentHubName(h.startup); name != "" {
		r = r.Clone()
		r.AddAttrs(slog.String(AttrHub, name))
	}
	return h.inner.Handle(ctx, r)
}

func (h *hubAttrHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &hubAttrHandler{inner: h.inner.WithAttrs(attrs), startup: h.startup}
}

// WithGroup attaches the hub attribute before opening the group, so it
// stays top-level instead of nesting under the group. The name is fixed at
// this call: a later SetHubName does not reach records of the grouped
// handler. slog groups are rare on the server's loggers.
func (h *hubAttrHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h // as slog.Handler requires
	}
	inner := h.inner
	if hub := currentHubName(h.startup); hub != "" {
		inner = inner.WithAttrs([]slog.Attr{slog.String(AttrHub, hub)})
	}
	return inner.WithGroup(name)
}
