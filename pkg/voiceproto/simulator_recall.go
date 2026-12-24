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

package voiceproto

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var _ RecallProvider = (*SimProvider)(nil)

// ReadScript scripts one deterministic recall exchange for SimProvider: the
// read_context arguments planned for a matching transcript, and the answer
// "spoken" once the facts come back. Answer may return an error to script a
// hostile or failing answer turn (for example ErrUnexpectedToolCall).
type ReadScript struct {
	Args   recall.ReadArgs
	Answer func(recall.Facts) (SpokenResponse, error)
}

// RegisterReadRoute scripts a read_context call for a transcript substring.
// Send routes registered with RegisterUtteranceRoute are matched first.
func (p *SimProvider) RegisterReadRoute(transcriptSubstr string, script ReadScript) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readRoutes == nil {
		p.readRoutes = make(map[string]ReadScript)
	}
	p.readRoutes[strings.ToLower(transcriptSubstr)] = script
}

// ReadsObserved returns the facts the provider received through RespondToRead.
func (p *SimProvider) ReadsObserved() []recall.Facts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]recall.Facts(nil), p.readsObserved...)
}

// SetReadKinds restricts the kinds this provider "declares", like the real
// adapters' ReadKinds. With a restriction set, a scripted read of any other
// kind fails with ErrReadDisabled instead of reaching the Hub.
func (p *SimProvider) SetReadKinds(kinds []recall.Kind) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readKinds = append([]recall.Kind(nil), kinds...)
}

func (p *SimProvider) checkReadKindsLocked(call *recall.ReadCall) error {
	if p.readKinds == nil {
		return nil
	}
	for _, fr := range call.Args.Facts {
		if !recall.HasKind(p.readKinds, fr.Kind) {
			rd := &ReadDisabledError{}
			if fr.Kind == recall.KindInbox {
				rd.Kind = recall.KindInbox
			}
			return rd
		}
	}
	return nil
}

// InboxReadScript scripts the closed solo inbox read and an answer that says
// the Hub-rendered summary exactly, as the instruction asks of a model.
func InboxReadScript() ReadScript {
	return ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindInbox}}},
		Answer: func(f recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: recall.InboxSpeech(f.Inbox), FrameCount: 4}, nil
		},
	}
}

// planReadLocked matches a scripted read route; p.mu must be held.
func (p *SimProvider) planReadLocked(lowerTranscript string, req UtteranceRequest) (*recall.ReadCall, bool) {
	keys := make([]string, 0, len(p.readRoutes))
	for k := range p.readRoutes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(lowerTranscript, k) {
			p.nextToolCallSeq++
			p.toolCallsCreated++
			id := fmt.Sprintf("provider_read_%04d", p.nextToolCallSeq)
			if p.readPlanned == nil {
				p.readPlanned = make(map[string]ReadScript)
			}
			p.readPlanned[id] = p.readRoutes[k]
			return &recall.ReadCall{ProviderToolCallID: id, RequestID: req.RequestID, Args: p.readRoutes[k].Args}, true
		}
	}
	return nil, false
}

// RespondToRead returns the scripted answer for the route that planned the
// read. Without a script it answers with a bare acknowledgement of the status.
func (p *SimProvider) RespondToRead(_ context.Context, providerToolCallID string, facts recall.Facts) (SpokenResponse, error) {
	p.mu.Lock()
	p.readsObserved = append(p.readsObserved, facts)
	if p.maxHistory > 0 && len(p.readsObserved) > p.maxHistory {
		p.readsObserved = p.readsObserved[len(p.readsObserved)-p.maxHistory:]
	}
	script, ok := p.readPlanned[providerToolCallID]
	delete(p.readPlanned, providerToolCallID)
	p.mu.Unlock()
	if ok && script.Answer != nil {
		return script.Answer(facts)
	}
	return SpokenResponse{Text: fmt.Sprintf("Read status %s.", facts.Status), FrameCount: 4}, nil
}
