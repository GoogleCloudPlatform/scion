// Copyright 2027 Google LLC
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

// Package cloudsink writes livediag entries to their own Cloud Logging
// logName through a client that shares nothing with the Hub's ordinary
// logging (ptone/scion#13174).
package cloudsink

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"

	gcplog "cloud.google.com/go/logging"
	"google.golang.org/api/option"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/livediag"
)

// bufferedByteLimit bounds memory while Cloud Logging is unreachable.
const bufferedByteLimit = 1 << 20

var logNamePattern = regexp.MustCompile(`^` + livediag.LogName + `(-[a-z0-9-]{1,64})?$`)

// ValidLogName reports whether name stays inside the diagnostics namespace, so
// an override can never select an ordinary Hub log.
func ValidLogName(name string) bool { return logNamePattern.MatchString(name) }

// Sink is a livediag.Sink backed by Cloud Logging.
type Sink struct {
	client *gcplog.Client
	logger *gcplog.Logger
	errors atomic.Int64
}

// Config selects the destination. ClientOptions is for tests.
type Config struct {
	ProjectID     string
	LogName       string
	ClientOptions []option.ClientOption
}

// New creates the dedicated client and logger.
func New(ctx context.Context, cfg Config) (*Sink, error) {
	if !ValidLogName(cfg.LogName) {
		return nil, errors.New("live diagnostics: log name outside the diagnostics namespace")
	}
	if cfg.ProjectID == "" {
		return nil, errors.New("live diagnostics: no GCP project ID")
	}
	client, err := gcplog.NewClient(ctx, cfg.ProjectID, cfg.ClientOptions...)
	if err != nil {
		return nil, err
	}
	s := &Sink{client: client}
	// The library default is log.Printf, which reaches the ordinary Hub logs.
	// OnError must be set before any other client call.
	client.OnError = func(error) { s.errors.Add(1) }
	// An explicit global resource keeps instance, pod and revision labels out,
	// and skips the library's environment detection.
	opts := []gcplog.LoggerOption{
		gcplog.BufferedByteLimit(bufferedByteLimit),
		gcplog.CommonResource(&mrpb.MonitoredResource{
			Type:   "global",
			Labels: map[string]string{"project_id": cfg.ProjectID},
		}),
	}
	s.logger = client.Logger(cfg.LogName, opts...)
	return s, nil
}

// Write queues one entry; delivery errors arrive later and are only counted.
func (s *Sink) Write(e livediag.Entry) error {
	s.logger.Log(gcplog.Entry{Severity: gcplog.Info, Payload: e})
	return nil
}

// Close flushes queued entries and closes the client.
func (s *Sink) Close() error { return s.client.Close() }

// Errors returns how many asynchronous delivery errors were dropped.
func (s *Sink) Errors() int64 { return s.errors.Load() }
