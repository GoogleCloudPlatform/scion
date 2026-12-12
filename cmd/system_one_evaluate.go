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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/spf13/cobra"
)

const (
	// Exit codes for `scion system-one evaluate` (design §4.5).
	systemOneEvalExitSuccess        = 0
	systemOneEvalExitClientError    = 1
	systemOneEvalExitUncertain      = 2
	systemOneEvalExitFailed         = 3
	systemOneEvalExitValidation     = 4
	systemOneEvalExitNotPermitted   = 5
	systemOneEvalExitRateLimited    = 75 // EX_TEMPFAIL
	systemOneEvalDefaultHTTPTimeout = 60 * time.Second
	maxSystemOneEvalSpecFileBytes   = 64 * 1024
	maxSystemOneEvalInputFileBytes  = 256 * 1024
)

type systemOneEvaluateFlags struct {
	specFile  string
	inputFile string
	text      string
	instance  string
	kind      string
	timeout   time.Duration
}

// systemOneEvaluateClientLoader resolves the Hub SystemOneService and target
// project ID. Tests replace this seam to run against an httptest Hub.
var systemOneEvaluateClientLoader = func(cmd *cobra.Command, wantJSON bool) (hubclient.SystemOneService, string, error) {
	hubCtx, err := requireHub(projectPath)
	if err != nil {
		return nil, "", err
	}
	if !wantJSON {
		PrintUsingHub(hubCtx.Endpoint)
	}
	projectID, err := GetProjectID(hubCtx)
	if err != nil {
		return nil, "", wrapHubError(err)
	}
	return hubCtx.Client.SystemOne(), projectID, nil
}

type systemOneEvaluateExitError struct {
	code           int
	msg            string
	reportedInJSON bool
	cause          error
}

func (e *systemOneEvaluateExitError) Error() string { return e.msg }
func (e *systemOneEvaluateExitError) ExitCode() int { return e.code }
func (e *systemOneEvaluateExitError) Unwrap() []error {
	var errs []error
	if e.cause != nil {
		errs = append(errs, e.cause)
	}
	if e.reportedInJSON {
		errs = append(errs, &jsonReportedError{msg: e.msg})
	}
	return errs
}

var systemOneEvaluateCmd = newSystemOneEvaluateCmd()

func newSystemOneEvaluateCmd() *cobra.Command {
	opts := &systemOneEvaluateFlags{}
	cmd := &cobra.Command{
		Use:   "evaluate",
		Short: "Evaluate a System One rule spec against input",
		Long: `Evaluate a System One rule envelope or bare spec against text or JSON input
using an instance enabled for standalone evaluation in the project.
See the scion-system-one skill for spec examples, metrics, and refusal codes.

Exit codes:
  0   Evaluation succeeded (class "success")
  2   Evaluation uncertain (class "uncertain")
  3   Evaluation failed (class "failed")
  4   Request refused: validation error (HTTP 400)
  5   Not permitted or not enabled (HTTP 401/403/404)
  75  Rate limited (HTTP 429; Retry-After printed)
  1   Client or transport error

Examples:
  # Evaluate the smallest bare binary spec via stdin (tip: send {} and read the validator path)
  printf '%s' '{"version":1,"questions":[{"id":"ok","type":"binary","instructions":"Is this ready?"}],"output":{"question":"ok"}}' \
    | scion system-one evaluate --spec - --kind judgment_bool --text "Ship this PR?" --json

  # Evaluate a rule envelope against a JSON input file
  scion system-one evaluate --spec rule.json --input input.json --json

  # Override instance and timeout
  scion system-one evaluate --spec spec.json --text - --instance gemini-flash --timeout 3s < msg.txt`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSystemOneEvaluate(cmd, opts)
		},
	}

	f := cmd.Flags()
	f.StringVar(&opts.specFile, "spec", "", "Path to System One rule envelope or bare spec (JSON or YAML, or '-' for stdin)")
	f.StringVar(&opts.inputFile, "input", "", `Path to JSON/YAML input file ({"text":...,"json":...}, or '-' for stdin)`)
	f.StringVar(&opts.text, "text", "", "Text input bound to input.text (pass '-' to read from stdin)")
	f.StringVar(&opts.instance, "instance", "", "Optional System One instance name (defaults to spec binding or project evaluation default)")
	f.StringVar(&opts.kind, "kind", "", "Optional consumer projection kind (filter, route, judgment_bool, judgment_choice, judgments)")
	f.DurationVar(&opts.timeout, "timeout", 0, "Optional evaluation timeout (e.g. 3s; sent as timeout_ms, clamped by the Hub)")

	return cmd
}

func init() {
	systemOneCmd.AddCommand(systemOneEvaluateCmd)
}

func systemOneEvaluateWantJSON(cmd *cobra.Command, _ *systemOneEvaluateFlags) bool {
	if isJSONOutput() {
		return true
	}
	if cmd != nil {
		if v, err := cmd.Flags().GetBool("json"); err == nil && v {
			return true
		}
	}
	return false
}

func runSystemOneEvaluate(cmd *cobra.Command, opts *systemOneEvaluateFlags) error {
	wantJSON := systemOneEvaluateWantJSON(cmd, opts)

	req, err := buildSystemOneEvaluateRequest(cmd, opts)
	if err != nil {
		return err
	}

	svc, projectID, err := systemOneEvaluateClientLoader(cmd, wantJSON)
	if err != nil {
		return &systemOneEvaluateExitError{
			code:  systemOneEvalExitClientError,
			msg:   err.Error(),
			cause: err,
		}
	}

	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpTimeout := systemOneEvalDefaultHTTPTimeout
	if opts.timeout > 0 && opts.timeout+15*time.Second > httpTimeout {
		httpTimeout = opts.timeout + 15*time.Second
	}
	ctx, cancel := context.WithTimeout(sigCtx, httpTimeout)
	defer cancel()

	resp, err := svc.Evaluate(ctx, projectID, req)
	if err != nil {
		return handleSystemOneEvaluateError(cmd, wantJSON, err)
	}

	return handleSystemOneEvaluateResponse(cmd, wantJSON, resp)
}

func buildSystemOneEvaluateRequest(cmd *cobra.Command, opts *systemOneEvaluateFlags) (*hubclient.SystemOneEvaluateRequest, error) {
	specPath := strings.TrimSpace(opts.specFile)
	if specPath == "" {
		return nil, newUsageError("--spec is required")
	}

	inputPath := strings.TrimSpace(opts.inputFile)
	textChanged := cmd != nil && cmd.Flags().Changed("text")
	if inputPath != "" && textChanged {
		return nil, newUsageError("cannot combine --input and --text")
	}
	if specPath == "-" && (inputPath == "-" || (textChanged && opts.text == "-")) {
		return nil, newUsageError("cannot read both --spec and input from stdin ('-')")
	}

	var timeoutMS int
	if cmd != nil && cmd.Flags().Changed("timeout") {
		if opts.timeout <= 0 {
			return nil, newUsageError("--timeout must be positive")
		}
		timeoutMS = int(opts.timeout.Milliseconds())
		if timeoutMS <= 0 {
			timeoutMS = 1
		}
	}

	specBytes, err := readBoundedInput(cmd, specPath, maxSystemOneEvalSpecFileBytes, "--spec")
	if err != nil {
		return nil, err
	}
	specRaw, err := decodeYAMLOrJSONToRawMessage(specBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid --spec: %w", err)
	}

	var input *hubclient.SystemOneEvaluateInput
	if inputPath != "" {
		inBytes, err := readBoundedInput(cmd, inputPath, maxSystemOneEvalInputFileBytes, "--input")
		if err != nil {
			return nil, err
		}
		parsed, err := decodeSystemOneEvaluateInput(inputPath, inBytes)
		if err != nil {
			return nil, err
		}
		input = parsed
	} else if textChanged {
		txt := opts.text
		if txt == "-" {
			inBytes, err := readBoundedInput(cmd, "-", maxSystemOneEvalInputFileBytes, "--text")
			if err != nil {
				return nil, err
			}
			txt = string(inBytes)
		}
		input = &hubclient.SystemOneEvaluateInput{Text: &txt}
	}

	ruleRaw, err := wrapBareSpecIfNeeded(specRaw, input)
	if err != nil {
		return nil, fmt.Errorf("invalid --spec: %w", err)
	}

	return &hubclient.SystemOneEvaluateRequest{
		V:         hubclient.SystemOneEvaluateVersion,
		Rule:      ruleRaw,
		Kind:      strings.TrimSpace(opts.kind),
		Input:     input,
		Instance:  strings.TrimSpace(opts.instance),
		TimeoutMS: timeoutMS,
	}, nil
}

// decodeSystemOneEvaluateInput parses --input bytes into a SystemOneEvaluateInput.
// JSON input (explicit .json extension or valid JSON detected on stdin/other paths)
// is decoded directly via encoding/json so input.json bytes pass through without
// a YAML round-trip that would reorder object keys or lose numeric precision.
// YAML conversion is used only for non-JSON input.
func decodeSystemOneEvaluateInput(inputPath string, data []byte) (*hubclient.SystemOneEvaluateInput, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("--input is empty")
	}

	var parsed hubclient.SystemOneEvaluateInput
	isJSONFile := inputPath != "-" && strings.EqualFold(filepath.Ext(inputPath), ".json")
	if isJSONFile || json.Valid(trimmed) {
		if err := decodeJSONStrict(trimmed, &parsed, "--input"); err != nil {
			return nil, err
		}
		return &parsed, nil
	}

	if err := decodeYAMLOrJSONStrict(trimmed, &parsed, "--input"); err != nil {
		return nil, err
	}
	return &parsed, nil
}

func decodeJSONStrict(data []byte, out any, label string) error {
	jdec := json.NewDecoder(bytes.NewReader(data))
	jdec.DisallowUnknownFields()
	if err := jdec.Decode(out); err != nil {
		return fmt.Errorf("invalid %s: %w", label, err)
	}
	var trailing any
	if err := jdec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("invalid %s: unexpected trailing data after JSON value", label)
		}
		return fmt.Errorf("invalid %s: %w", label, err)
	}
	return nil
}

// wrapBareSpecIfNeeded passes through a rule envelope unchanged (any JSON
// object containing a top-level "spec" field), and wraps a bare System One
// spec in a v1 rule envelope with dialect "system_one" and inputs derived from
// the provided input fields (design §4.3).
func wrapBareSpecIfNeeded(raw json.RawMessage, input *hubclient.SystemOneEvaluateInput) (json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("spec must be a JSON object: %w", err)
	}
	if _, hasSpec := top["spec"]; hasSpec {
		return raw, nil
	}

	var inputs []string
	if input != nil {
		if input.Text != nil {
			inputs = append(inputs, spec.EvaluateFieldText)
		}
		trimmedJSON := bytes.TrimSpace(input.JSON)
		if len(trimmedJSON) > 0 && !bytes.Equal(trimmedJSON, []byte("null")) {
			inputs = append(inputs, spec.EvaluateFieldJSON)
		}
	}
	if len(inputs) == 0 {
		inputs = []string{spec.EvaluateFieldText}
	}

	env := struct {
		Dialect string          `json:"dialect"`
		Spec    json.RawMessage `json:"spec"`
		Inputs  []string        `json:"inputs"`
	}{
		Dialect: "system_one",
		Spec:    raw,
		Inputs:  inputs,
	}
	wrapped, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(wrapped), nil
}

func handleSystemOneEvaluateError(cmd *cobra.Command, wantJSON bool, err error) error {
	var evalAPIErr *hubclient.SystemOneEvaluateAPIError
	hasEvalAPIErr := errors.As(err, &evalAPIErr)

	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return &systemOneEvaluateExitError{
			code:  systemOneEvalExitClientError,
			msg:   err.Error(),
			cause: err,
		}
	}

	code := systemOneEvaluateHTTPExitCode(apiErr.StatusCode)
	retryAfter := ""
	if hasEvalAPIErr && evalAPIErr.RetryAfter != "" {
		retryAfter = evalAPIErr.RetryAfter
	} else if apiErr.RetryAfterSeconds > 0 {
		retryAfter = strconv.Itoa(apiErr.RetryAfterSeconds)
	}

	if wantJSON {
		out := cmd.OutOrStdout()
		if err := writeSystemOneEvaluateErrorJSON(out, evalAPIErr, apiErr); err != nil {
			return &systemOneEvaluateExitError{
				code:  systemOneEvalExitClientError,
				msg:   fmt.Sprintf("failed to write error JSON: %v", err),
				cause: err,
			}
		}
		if apiErr.StatusCode == http.StatusTooManyRequests && retryAfter != "" {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Retry-After: %s\n", retryAfter)
		}
		return &systemOneEvaluateExitError{
			code:           code,
			msg:            apiErr.Error(),
			reportedInJSON: true,
			cause:          err,
		}
	}

	msg := apiErr.Error()
	if apiErr.StatusCode == http.StatusTooManyRequests && retryAfter != "" {
		msg = fmt.Sprintf("%s (Retry-After: %s)", msg, retryAfter)
	}
	return &systemOneEvaluateExitError{
		code:  code,
		msg:   msg,
		cause: err,
	}
}

func writeSystemOneEvaluateErrorJSON(out io.Writer, evalAPIErr *hubclient.SystemOneEvaluateAPIError, apiErr *apiclient.APIError) error {
	if evalAPIErr != nil {
		trimmed := bytes.TrimSpace(evalAPIErr.RawBody)
		if len(trimmed) > 0 && json.Valid(trimmed) {
			if _, err := out.Write(trimmed); err != nil {
				return err
			}
			_, err := out.Write([]byte("\n"))
			return err
		}
	}

	envelope := struct {
		Error struct {
			Code      string                 `json:"code"`
			Message   string                 `json:"message"`
			Details   map[string]interface{} `json:"details,omitempty"`
			RequestID string                 `json:"requestId,omitempty"`
		} `json:"error"`
	}{}
	envelope.Error.Code = apiErr.Code
	envelope.Error.Message = apiErr.Message
	envelope.Error.Details = apiErr.Details
	envelope.Error.RequestID = apiErr.RequestID
	return writeJSONTo(out, envelope)
}

func systemOneEvaluateHTTPExitCode(status int) int {
	switch status {
	case http.StatusBadRequest:
		return systemOneEvalExitValidation
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return systemOneEvalExitNotPermitted
	case http.StatusTooManyRequests:
		return systemOneEvalExitRateLimited
	default:
		return systemOneEvalExitClientError
	}
}

func systemOneEvaluateClassExitCode(class string) int {
	switch systemoneruntime.Class(class) {
	case systemoneruntime.ClassSuccess:
		return systemOneEvalExitSuccess
	case systemoneruntime.ClassUncertain:
		return systemOneEvalExitUncertain
	case systemoneruntime.ClassFailed:
		return systemOneEvalExitFailed
	default:
		return systemOneEvalExitClientError
	}
}

func handleSystemOneEvaluateResponse(cmd *cobra.Command, wantJSON bool, resp *hubclient.SystemOneEvaluateResponse) error {
	if resp == nil {
		return &systemOneEvaluateExitError{
			code: systemOneEvalExitClientError,
			msg:  "evaluation returned an empty response",
		}
	}
	if resp.V != hubclient.SystemOneEvaluateVersion {
		return &systemOneEvaluateExitError{
			code: systemOneEvalExitClientError,
			msg:  fmt.Sprintf("unsupported evaluation response version %d (expected %d)", resp.V, hubclient.SystemOneEvaluateVersion),
		}
	}

	exitCode := systemOneEvaluateClassExitCode(resp.Class)
	out := cmd.OutOrStdout()

	if wantJSON {
		if len(resp.RawBody) > 0 {
			if _, err := out.Write(resp.RawBody); err != nil {
				return &systemOneEvaluateExitError{
					code:  systemOneEvalExitClientError,
					msg:   err.Error(),
					cause: err,
				}
			}
			if _, err := out.Write([]byte("\n")); err != nil {
				return &systemOneEvaluateExitError{
					code:  systemOneEvalExitClientError,
					msg:   err.Error(),
					cause: err,
				}
			}
		} else if err := writeJSONTo(out, resp); err != nil {
			return &systemOneEvaluateExitError{
				code:  systemOneEvalExitClientError,
				msg:   err.Error(),
				cause: err,
			}
		}
		if exitCode != systemOneEvalExitSuccess {
			return &systemOneEvaluateExitError{
				code:           exitCode,
				msg:            formatSystemOneEvaluateOutcomeError(resp),
				reportedInJSON: true,
			}
		}
		return nil
	}

	renderSystemOneEvaluateHuman(out, resp)
	if exitCode != systemOneEvalExitSuccess {
		return &systemOneEvaluateExitError{
			code: exitCode,
			msg:  formatSystemOneEvaluateOutcomeError(resp),
		}
	}
	return nil
}

func formatSystemOneEvaluateOutcomeError(resp *hubclient.SystemOneEvaluateResponse) string {
	if resp.Reason != "" {
		return fmt.Sprintf("evaluation returned class %q (%s)", resp.Class, resp.Reason)
	}
	return fmt.Sprintf("evaluation returned class %q", resp.Class)
}

func renderSystemOneEvaluateHuman(out io.Writer, resp *hubclient.SystemOneEvaluateResponse) {
	if resp == nil {
		return
	}
	_, _ = fmt.Fprintf(out, "Class:    %s\n", resp.Class)
	if resp.Reason != "" {
		_, _ = fmt.Fprintf(out, "Reason:   %s\n", resp.Reason)
	}
	if resp.Outcome != nil {
		switch {
		case resp.Outcome.Bool != nil:
			_, _ = fmt.Fprintf(out, "Outcome:  %s (%t)\n", resp.Outcome.Kind, *resp.Outcome.Bool)
		case resp.Outcome.String != "":
			_, _ = fmt.Fprintf(out, "Outcome:  %s (%s)\n", resp.Outcome.Kind, resp.Outcome.String)
		default:
			_, _ = fmt.Fprintf(out, "Outcome:  %s\n", resp.Outcome.Kind)
		}
	}
	if len(resp.Answers) > 0 {
		_, _ = fmt.Fprintln(out, "Answers:")
		qids := make([]string, 0, len(resp.Answers))
		for qid := range resp.Answers {
			qids = append(qids, qid)
		}
		sort.Strings(qids)
		for _, qid := range qids {
			ans := resp.Answers[qid]
			val := ans.Status
			switch {
			case ans.Bool != nil:
				val = fmt.Sprintf("%t", *ans.Bool)
			case ans.Choice != nil:
				val = *ans.Choice
			case ans.Level != nil:
				val = *ans.Level
			}
			_, _ = fmt.Fprintf(out, "  %s (%s): %s\n", qid, ans.Primitive, val)
		}
	}
	_, _ = fmt.Fprintf(out, "Elapsed:  %dms\n", resp.Timing.ElapsedMS)
	if resp.Usage != nil {
		_, _ = fmt.Fprintf(out, "Tokens:   input=%d output=%d\n", resp.Usage.InputTokens, resp.Usage.OutputTokens)
	} else {
		_, _ = fmt.Fprintln(out, "Tokens:   unreported")
	}
}
