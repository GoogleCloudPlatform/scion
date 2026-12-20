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

package control

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

type appRefResult struct {
	status  int
	outcome string
	store   bool
}

type appRefEntry struct {
	key        string
	at         time.Time
	artifactID string
	requestID  string
	res        appRefResult
}

// appRefReplayStore is a bounded LRU replay cache keyed by
// (route, broker_id, delivery_id) with TTL covering the 5-minute app deadline.
// It stores artifact_id and request_id only to reject conflicting reuse of an
// existing delivery key, and never stores rendered text.
type appRefReplayStore struct {
	max   int
	ttl   time.Duration
	now   func() time.Time
	order *list.List
	byKey map[string]*list.Element
}

func newAppRefReplayStore(max int, ttl time.Duration, now func() time.Time) *appRefReplayStore {
	return &appRefReplayStore{
		max:   max,
		ttl:   ttl,
		now:   now,
		order: list.New(),
		byKey: map[string]*list.Element{},
	}
}

func (s *appRefReplayStore) get(key string) (*appRefEntry, bool) {
	el, ok := s.byKey[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*appRefEntry)
	if s.now().Sub(e.at) > s.ttl {
		s.order.Remove(el)
		delete(s.byKey, key)
		return nil, false
	}
	s.order.MoveToFront(el)
	return e, true
}

func (s *appRefReplayStore) put(key, artifactID, requestID string, res appRefResult) {
	if el, ok := s.byKey[key]; ok {
		s.order.Remove(el)
	}
	s.byKey[key] = s.order.PushFront(&appRefEntry{
		key:        key,
		at:         s.now(),
		artifactID: artifactID,
		requestID:  requestID,
		res:        res,
	})
	for s.order.Len() > s.max {
		last := s.order.Back()
		s.order.Remove(last)
		delete(s.byKey, last.Value.(*appRefEntry).key)
	}
}

func writeAppRef(w http.ResponseWriter, status int, outcome string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(agentcontrol.AppReferenceResponse{Outcome: outcome})
}

func (d *deliverRoute) currentRunID() string {
	if d.runID != "" {
		return d.runID
	}
	return d.getenv("SCION_RUN_ID")
}

// serveAppReference handles POST /v1/control/deliver-app-reference.
// It verifies the current run and deadline, deduplicates by
// (route, broker_id, delivery_id), renders one fixed nonurgent instruction
// locally from the two validated UUIDs, and reuses the serialized tmux
// delivery writer and readiness checks from deliver-message.
func (d *deliverRoute) serveAppReference(w http.ResponseWriter, r *http.Request) {
	receipt := d.now()
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeAppRef(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, agentcontrol.MaxAppReferenceRequestBytes+1))
	if err != nil || len(body) > agentcontrol.MaxAppReferenceRequestBytes {
		writeAppRef(w, http.StatusRequestEntityTooLarge, agentcontrol.AppOutcomeInvalid)
		return
	}
	req, err := agentcontrol.DecodeDeliverAppReferenceRequest(body)
	if err == nil {
		err = req.Validate()
	}
	if err != nil {
		writeAppRef(w, http.StatusBadRequest, agentcontrol.AppOutcomeInvalid)
		return
	}

	// Verify current run when known locally so a stale run cannot consume a
	// delivery for a replaced run.
	if curRun := d.currentRunID(); curRun != "" && req.RunID != curRun {
		log.Info("Control: deliver-app-reference refused (run mismatch)")
		writeAppRef(w, http.StatusConflict, agentcontrol.AppOutcomeInvalid)
		return
	}

	notAfter := time.UnixMilli(req.NotAfterUnixMS)
	if !notAfter.After(receipt) {
		log.Info("Control: deliver-app-reference expired before receipt delivery_id=%s", req.DeliveryID)
		writeAppRef(w, http.StatusRequestTimeout, agentcontrol.AppOutcomeDeferred)
		return
	}

	key := agentcontrol.RouteDeliverAppReference + "\x00" + req.BrokerID + "\x00" + req.DeliveryID

	d.mu.Lock()
	if entry, ok := d.appFinished.get(key); ok {
		d.mu.Unlock()
		if entry.artifactID != req.ArtifactID || entry.requestID != req.RequestID {
			log.Info("Control: deliver-app-reference rejected conflicting replay delivery_id=%s", req.DeliveryID)
			writeAppRef(w, http.StatusConflict, agentcontrol.AppOutcomeInvalid)
			return
		}
		log.Info("Control: deliver-app-reference replayed delivery_id=%s outcome=%s", req.DeliveryID, entry.res.outcome)
		writeAppRef(w, entry.res.status, entry.res.outcome)
		return
	}
	if d.running != "" {
		outcome := agentcontrol.AppOutcomeBusy
		if d.running == key {
			outcome = agentcontrol.AppOutcomeInFlight
		}
		d.mu.Unlock()
		log.Info("Control: deliver-app-reference serialized busy delivery_id=%s outcome=%s", req.DeliveryID, outcome)
		writeAppRef(w, http.StatusConflict, outcome)
		return
	}
	d.running = key
	d.mu.Unlock()

	res := d.flushAppReference(r.Context(), req, receipt, notAfter)

	d.mu.Lock()
	if res.store {
		d.appFinished.put(key, req.ArtifactID, req.RequestID, res)
	}
	d.running = ""
	d.mu.Unlock()

	// Content-free log: delivery_id, status, and outcome only (no raw reference UUIDs).
	log.Info("Control: deliver-app-reference delivery_id=%s status=%d outcome=%s", req.DeliveryID, res.status, res.outcome)
	writeAppRef(w, res.status, res.outcome)
}

func (d *deliverRoute) flushAppReference(ctx context.Context, req *agentcontrol.DeliverAppReferenceRequest, receipt, stop time.Time) appRefResult {
	if _, err := d.runner.Run(ctx, targetCheckArgv, nil); err != nil {
		return appRefResult{status: http.StatusUnprocessableEntity, outcome: agentcontrol.AppOutcomeDeferred}
	}
	if !d.now().Before(stop) {
		return appRefResult{status: http.StatusRequestTimeout, outcome: agentcontrol.AppOutcomeDeferred}
	}

	text, err := agentcontrol.RenderAppReferenceInstruction(req.ArtifactID, req.RequestID)
	if err != nil {
		return appRefResult{status: http.StatusBadRequest, outcome: agentcontrol.AppOutcomeInvalid}
	}
	bufName, err := tmuxdeliver.BufferName(req.DeliveryID, d.bufSeq.Add(1))
	if err != nil {
		return appRefResult{status: http.StatusBadRequest, outcome: agentcontrol.AppOutcomeInvalid}
	}

	initPath := d.initRunPath
	if initPath == "" {
		initPath = state.HarnessInitRunFile
	}
	spec, _ := tmuxdeliver.ResolveVerifiedSpec(tmuxdeliver.ResolveSpecOptions{
		Getenv:      d.getenv,
		InitRunPath: initPath,
		WarnLog: func(format string, args ...any) {
			log.Warn("Control: deliver-app-reference "+format, args...)
		},
	})

	confirmDeadline := stop
	if maxConfirm := receipt.Add(agentcontrol.AppReferenceHubTimeout - 500*time.Millisecond); maxConfirm.Before(confirmDeadline) {
		confirmDeadline = maxConfirm
	}

	tr := &trackingRunner{inner: d.runner, now: d.now, stop: stop}
	res := tmuxdeliver.DeliverVerified(ctx, spec, text, tmuxdeliver.VerifiedOptions{
		Runner:              tr,
		Interrupt:           false,
		SkipReadyWait:       false,
		BufferName:          bufName,
		ReadyDeadline:       stop,
		ConfirmDeadline:     confirmDeadline,
		InitRunPath:         d.initRunPath,
		ReadyMarkerPath:     d.readyMarkerPath,
		ReadyTimedOutPath:   d.readyTimedOutPath,
		PromptEventsPath:    d.promptEventsPath,
		LockPath:            d.lockPath,
		AgentInfoPath:       d.agentInfoPath,
		FileOwnerUID:        d.fileOwnerUID,
		FileOwnerGID:        d.fileOwnerGID,
		IsBusy:              d.isBusy,
		ReadyPollInterval:   d.readyPoll,
		ConfirmPollInterval: d.confirmPoll,
		Now:                 d.now,
		Sleep:               d.sleep,
	})

	switch res.Outcome {
	case tmuxdeliver.OutcomeDelivered:
		return appRefResult{status: http.StatusOK, outcome: agentcontrol.AppOutcomeAccepted, store: true}
	case tmuxdeliver.OutcomeUnconfirmed:
		return appRefResult{status: http.StatusOK, outcome: agentcontrol.AppOutcomeAmbiguous, store: true}
	case tmuxdeliver.OutcomeNotReadyTimeout:
		if tr.pasted || tr.visible {
			return appRefResult{status: http.StatusOK, outcome: agentcontrol.AppOutcomeAmbiguous, store: true}
		}
		if ctx.Err() != nil {
			return appRefResult{status: http.StatusServiceUnavailable, outcome: agentcontrol.AppOutcomeDeferred}
		}
		return appRefResult{status: http.StatusUnprocessableEntity, outcome: agentcontrol.AppOutcomeNotReady}
	case tmuxdeliver.OutcomeDisabled:
		if tr.pasted || tr.visible {
			return appRefResult{status: http.StatusOK, outcome: agentcontrol.AppOutcomeAmbiguous, store: true}
		}
		return appRefResult{status: http.StatusUnprocessableEntity, outcome: agentcontrol.AppOutcomeDeferred}
	default:
		if tr.pasted || tr.visible {
			return appRefResult{status: http.StatusOK, outcome: agentcontrol.AppOutcomeAmbiguous, store: true}
		}
		if errors.Is(res.Err, errExpired) {
			return appRefResult{status: http.StatusRequestTimeout, outcome: agentcontrol.AppOutcomeDeferred}
		}
		return appRefResult{status: http.StatusUnprocessableEntity, outcome: agentcontrol.AppOutcomeDeferred}
	}
}
