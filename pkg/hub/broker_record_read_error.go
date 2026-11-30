// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hub

import (
	"errors"
	"net/http"
)

// errBrokerRecordUnreadable is the sentinel of a dispatch whose agent's
// runtime broker record is missing or cannot be read before contacting the
// broker: nothing was sent or minted, and handlers answer 503 with the fixed,
// keyless message for the action (brokerRecordUnreadableMessage).
var errBrokerRecordUnreadable = errors.New(brokerRecordUnreadableMessage("created"))

// brokerRecordUnreadableMessage is the fixed message for verb ("created",
// "started", "restarted", etc.).
func brokerRecordUnreadableMessage(verb string) string {
	return "the agent's runtime broker record could not be read; the agent was not " + verb
}

// brokerRecordReadError is errBrokerRecordUnreadable for an action (verb,
// "created" when empty) with the store error, which is kept for the server
// log only: Error() is the fixed message.
type brokerRecordReadError struct {
	verb string
	err  error
}

func (e *brokerRecordReadError) Error() string {
	if e.verb == "" {
		return errBrokerRecordUnreadable.Error()
	}
	return brokerRecordUnreadableMessage(e.verb)
}

func (e *brokerRecordReadError) Unwrap() []error {
	return []error{errBrokerRecordUnreadable, e.err}
}

// brokerRecordUnreadableText returns the fixed message for err, an
// errBrokerRecordUnreadable error.
func brokerRecordUnreadableText(err error) string {
	var readErr *brokerRecordReadError
	if errors.As(err, &readErr) {
		return readErr.Error()
	}
	return errBrokerRecordUnreadable.Error()
}

// mapPlacementBackstopBrokerReadError maps a broker-record read failure from
// placementBackstop to *brokerRecordReadError for verb, leaving placement
// refusals and non-store errors unchanged.
func mapPlacementBackstopBrokerReadError(err error, verb string) error {
	if err == nil {
		return nil
	}
	var refusal *RuntimeTargetRefusal
	if errors.As(err, &refusal) || errors.Is(err, errNoRuntimeBrokerAssigned) || errors.Is(err, errPlacementCheckNoStore) {
		return err
	}
	return &brokerRecordReadError{verb: verb, err: err}
}

// writeBrokerRecordReadError writes a 503 unavailable response for an
// errBrokerRecordUnreadable error and reports whether it did. The body
// carries only the fixed message; the underlying store error stays in the
// server log.
func writeBrokerRecordReadError(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errBrokerRecordUnreadable) {
		return false
	}
	writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, brokerRecordUnreadableText(err), nil)
	return true
}
