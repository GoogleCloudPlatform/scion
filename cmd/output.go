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

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// isJSONOutput returns true if the output format is set to JSON (via --format json or --json).
func isJSONOutput() bool {
	return outputFormat == "json" || outputJSONFlag
}

// statusf prints an informational/progress message to stderr.
// This keeps stdout clean for structured output (JSON, tabwriter, etc.)
// while still showing progress to the user in their terminal.
// When --format json is active, the message is suppressed entirely.
func statusf(format string, a ...interface{}) {
	if isJSONOutput() {
		return
	}
	fmt.Fprintf(os.Stderr, format, a...)
}

// statusln prints an informational/progress line to stderr.
// See statusf for details.
func statusln(a ...interface{}) {
	if isJSONOutput() {
		return
	}
	fmt.Fprintln(os.Stderr, a...)
}

// outputJSON pretty-prints a value as JSON to stdout.
func outputJSON(v interface{}) error {
	return writeJSONTo(os.Stdout, v)
}

// writeJSONTo writes v to out as indented JSON.
func writeJSONTo(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

type apiErrorJSONEnvelope struct {
	Error apiErrorJSONBody `json:"error"`
}

type apiErrorJSONBody struct {
	Code      string                 `json:"code"`
	Message   string                 `json:"message"`
	Details   map[string]interface{} `json:"details,omitempty"`
	RequestID string                 `json:"request_id,omitempty"`
}

// writeAPIErrorJSON writes a Hub API error as a JSON envelope to out.
//
// When rawBody is valid JSON, its bytes are preserved without altering or
// reordering existing fields; if rawBody is a JSON object with an "error"
// object that lacks a "request_id" field and apiErr carries a non-empty
// RequestID (for example from X-Request-ID), "request_id" is appended inside
// "error". When rawBody is empty or not valid JSON, a fallback
// {"error":{"code","message","details"?,"request_id"?}} envelope is written.
func writeAPIErrorJSON(out io.Writer, rawBody []byte, apiErr *apiclient.APIError) error {
	requestID := ""
	if apiErr != nil {
		requestID = apiErr.RequestID
	}
	if body, ok := injectRequestIDIntoErrorJSON(rawBody, requestID); ok {
		if _, err := out.Write(body); err != nil {
			return err
		}
		_, err := out.Write([]byte("\n"))
		return err
	}

	var envelope apiErrorJSONEnvelope
	if apiErr != nil {
		envelope.Error.Code = apiErr.Code
		envelope.Error.Message = apiErr.Message
		envelope.Error.Details = apiErr.Details
		envelope.Error.RequestID = apiErr.RequestID
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(envelope)
}

// injectRequestIDIntoErrorJSON preserves rawBody when it is valid JSON,
// appending "request_id" inside the top-level "error" object only when
// requestID is non-empty and "error.request_id" is absent.
func injectRequestIDIntoErrorJSON(rawBody []byte, requestID string) ([]byte, bool) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, false
	}
	if requestID == "" {
		return trimmed, true
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return trimmed, true
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return trimmed, true
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return trimmed, true
		}
		key, ok := keyTok.(string)
		if !ok {
			return trimmed, true
		}
		if key != "error" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return trimmed, true
			}
			continue
		}

		valTok, err := dec.Token()
		if err != nil {
			return trimmed, true
		}
		if delim, ok := valTok.(json.Delim); !ok || delim != '{' {
			return trimmed, true
		}

		hasFields := false
		hasRequestID := false
		for dec.More() {
			nestedKeyTok, err := dec.Token()
			if err != nil {
				return trimmed, true
			}
			nestedKey, ok := nestedKeyTok.(string)
			if !ok {
				return trimmed, true
			}
			hasFields = true
			if nestedKey == "request_id" {
				hasRequestID = true
			}
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return trimmed, true
			}
		}

		closeTok, err := dec.Token()
		if err != nil {
			return trimmed, true
		}
		if delim, ok := closeTok.(json.Delim); !ok || delim != '}' {
			return trimmed, true
		}
		if hasRequestID {
			return trimmed, true
		}

		closeIdx := int(dec.InputOffset()) - 1
		if closeIdx < 0 || closeIdx >= len(trimmed) || trimmed[closeIdx] != '}' {
			return trimmed, true
		}
		insertPos := closeIdx
		for insertPos > 0 && (trimmed[insertPos-1] == ' ' || trimmed[insertPos-1] == '\t' || trimmed[insertPos-1] == '\n' || trimmed[insertPos-1] == '\r') {
			insertPos--
		}

		var idBuf bytes.Buffer
		enc := json.NewEncoder(&idBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(requestID); err != nil {
			return trimmed, true
		}
		encodedID := bytes.TrimSuffix(idBuf.Bytes(), []byte("\n"))

		var out bytes.Buffer
		out.Grow(len(trimmed) + len(encodedID) + len(`,"request_id":`))
		out.Write(trimmed[:insertPos])
		if hasFields {
			out.WriteByte(',')
		}
		out.WriteString(`"request_id":`)
		out.Write(encodedID)
		out.Write(trimmed[insertPos:])
		return out.Bytes(), true
	}

	return trimmed, true
}

// outputNDJSON writes v to out as a single compact JSON line (NDJSON)
// without HTML escaping, and flushes out if it implements Flush() error.
func outputNDJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if flusher, ok := out.(interface{ Flush() error }); ok {
		return flusher.Flush()
	}
	return nil
}

// jsonReportedError is returned by a command that has already written its
// result, failures included, as JSON on stdout. The process still exits 1,
// but Execute prints no "Error:" banner, so a JSON consumer reading stdout,
// or stdout and stderr together, sees only the JSON document.
type jsonReportedError struct{ msg string }

func (e *jsonReportedError) Error() string { return e.msg }

// isReportedInJSON reports whether err was already reported in JSON output.
func isReportedInJSON(err error) bool {
	var r *jsonReportedError
	return errors.As(err, &r)
}

// outputJSONResult writes v as JSON on stdout. If failed is true it then
// returns a jsonReportedError with msg, so the command exits non-zero, as
// it does in text mode, without printing anything more.
func outputJSONResult(v interface{}, failed bool, msg string) error {
	if err := outputJSON(v); err != nil {
		return err
	}
	if failed {
		return &jsonReportedError{msg: msg}
	}
	return nil
}

// ActionResult is a standard JSON shape for action command results.
type ActionResult struct {
	Status   string                 `json:"status"`
	Command  string                 `json:"command"`
	Agent    string                 `json:"agent,omitempty"`
	Message  string                 `json:"message,omitempty"`
	Warnings []string               `json:"warnings,omitempty"`
	Details  map[string]interface{} `json:"details,omitempty"`
}

// outputActionResult outputs an ActionResult as JSON or plain text depending on format.
func outputActionResult(r ActionResult) error {
	if isJSONOutput() {
		return outputJSON(r)
	}
	if r.Message != "" {
		fmt.Println(r.Message)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
	}
	return nil
}

// jsonNoOpCommands lists commands where --format json is silently accepted but ignored.
// These commands produce unstructured output (e.g. raw terminal captures) where JSON
// formatting doesn't apply, but callers passing --format json globally should not get errors.
var jsonNoOpCommands = map[string]bool{
	"scion look": true,
}

// interactiveOnlyCommands maps command paths to the reason they cannot support --format json.
var interactiveOnlyCommands = map[string]string{
	"scion attach":                    "it requires an interactive terminal session",
	"scion logs":                      "it produces streaming output",
	"scion runtime-broker start":      "it runs a long-running server process",
	"scion broker start":              "it runs a long-running server process",
	"scion runtime-broker stop":       "it manages a daemon process",
	"scion broker stop":               "it manages a daemon process",
	"scion runtime-broker register":   "it requires interactive prompts",
	"scion broker register":           "it requires interactive prompts",
	"scion runtime-broker deregister": "it requires interactive prompts",
	"scion broker deregister":         "it requires interactive prompts",
	"scion runtime-broker provide":    "it requires interactive prompts",
	"scion broker provide":            "it requires interactive prompts",
	"scion runtime-broker withdraw":   "it requires interactive prompts",
	"scion broker withdraw":           "it requires interactive prompts",
	"scion server start":              "it runs a long-running server process",
	"scion server stop":               "it manages a server process",
	"scion cdw":                       "it is a shell integration command",
	"scion hub auth login":            "it requires interactive browser authentication",
	"scion hub auth logout":           "it manages authentication state",
}
