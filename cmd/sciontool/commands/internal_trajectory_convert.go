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

package commands

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude" // register built-in claude converter
	"github.com/spf13/cobra"
)

const trajectoryConvertInterfaceVersion = 1

type trajectoryConvertRequest struct {
	InterfaceVersion int                         `json:"interface_version"`
	Harness          string                      `json:"harness"`
	HarnessVersion   string                      `json:"harness_version"`
	ParserVersion    string                      `json:"parser_version"`
	Mode             string                      `json:"mode"` // ignored (contract-v2/v3)
	Run              trajectoryConvertRunInfo    `json:"run"`
	Artifacts        []trajectoryConvertArtifact `json:"artifacts"`
	State            json.RawMessage             `json:"state"`
}

type trajectoryConvertRunInfo struct {
	RunID   string `json:"run_id"`
	AgentID string `json:"agent_id"`
}

type trajectoryConvertArtifact struct {
	Key            string `json:"key"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	Generation     int    `json:"generation"`
	ParsedOffset   int64  `json:"parsed_offset"`
	EndOffset      int64  `json:"end_offset"`
	FileOffsetBase int64  `json:"file_offset_base"`
}

// usageRecordLine embeds telemetrycontract.UsageRecordInput so wire fields stay
// in lockstep with the L1 contract without duplication (O5).
type usageRecordLine struct {
	Type string `json:"type"`
	telemetrycontract.UsageRecordInput
}

type atifStepLine struct {
	Type      string        `json:"type"`
	SessionID string        `json:"session_id"`
	Step      *atifv18.Step `json:"step"`
}

type sessionMetaLine struct {
	Type               string         `json:"type"`
	SessionID          string         `json:"session_id"`
	NativeRelativePath string         `json:"native_relative_path"`
	Agent              atifv18.Agent  `json:"agent"`
	IsSubagent         bool           `json:"is_subagent"`
	ParentSessionID    *string        `json:"parent_session_id"`
	Stats              map[string]any `json:"stats,omitempty"`
}

type parsedOffsetsLine struct {
	Type    string           `json:"type"`
	Offsets map[string]int64 `json:"offsets"`
}

type stateLine struct {
	Type  string         `json:"type"`
	State map[string]any `json:"state"`
}

// lastNewlineTracker wraps an io.Reader and tracks the byte offset immediately
// after the last '\n' consumed, so parsed_offsets always sits on a line
// boundary and excludes any ignored partial trailing line (O4).
type lastNewlineTracker struct {
	r              io.Reader
	baseOffset     int64
	bytesRead      int64
	lastNewlineEnd int64
}

func (t *lastNewlineTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		if idx := bytes.LastIndexByte(p[:n], '\n'); idx >= 0 {
			t.lastNewlineEnd = t.baseOffset + t.bytesRead + int64(idx) + 1
		}
		t.bytesRead += int64(n)
	}
	return n, err
}

func (t *lastNewlineTracker) ParsedOffset() int64 {
	if t.lastNewlineEnd > 0 {
		return t.lastNewlineEnd
	}
	return t.baseOffset
}

func newInternalTrajectoryConvertCmd() *cobra.Command {
	var (
		harnessFlag       string
		parserVersionFlag string
	)

	cmd := &cobra.Command{
		Use:    "trajectory-convert",
		Short:  "Convert native harness trajectory files into Track 2 L1 JSONL records",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInternalTrajectoryConvert(cmd, harnessFlag, parserVersionFlag)
		},
	}

	cmd.Flags().StringVar(&harnessFlag, "harness", "", "Harness name (required, e.g. claude)")
	cmd.Flags().StringVar(&parserVersionFlag, "parser-version", "", "Expected parser version (e.g. claude-1)")
	_ = cmd.MarkFlagRequired("harness")

	return cmd
}

func runInternalTrajectoryConvert(cmd *cobra.Command, harnessFlag, parserVersionFlag string) error {
	harness := strings.TrimSpace(harnessFlag)
	if harness == "" {
		return errors.New("--harness is required")
	}
	parserVersion := strings.TrimSpace(parserVersionFlag)
	if parserVersion != "" {
		if err := telemetrycontract.ValidateParserVersion(parserVersion); err != nil {
			return err
		}
	}

	conv, ok := convert.Lookup(harness, parserVersion)
	if !ok {
		if parserVersion != "" {
			return fmt.Errorf("no built-in converter registered for harness %q parser_version %q", harness, parserVersion)
		}
		return fmt.Errorf("no built-in converter registered for harness %q", harness)
	}

	var req trajectoryConvertRequest
	dec := json.NewDecoder(cmd.InOrStdin())
	if err := dec.Decode(&req); err != nil {
		return fmt.Errorf("decode stdin request: %w", err)
	}
	if req.InterfaceVersion != 0 && req.InterfaceVersion != trajectoryConvertInterfaceVersion {
		return fmt.Errorf("unsupported interface_version %d (want %d)", req.InterfaceVersion, trajectoryConvertInterfaceVersion)
	}
	if req.Harness != "" && req.Harness != harness {
		return fmt.Errorf("request harness %q does not match --harness %q", req.Harness, harness)
	}
	if req.ParserVersion != "" && req.ParserVersion != conv.ParserVersion() {
		return fmt.Errorf("request parser_version %q does not match converter %q", req.ParserVersion, conv.ParserVersion())
	}

	type trackerKey struct {
		key string
		gen int
	}
	files := make([]convert.File, 0, len(req.Artifacts))
	trackers := make(map[trackerKey]*lastNewlineTracker, len(req.Artifacts))
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()

	for _, art := range req.Artifacts {
		if art.Path == "" {
			return fmt.Errorf("artifact %q has empty path", art.Key)
		}
		f, err := os.Open(art.Path)
		if err != nil {
			return fmt.Errorf("open artifact %q (%s): %w", art.Key, art.Path, err)
		}
		opened = append(opened, f)

		tracker := &lastNewlineTracker{
			r:          f,
			baseOffset: art.FileOffsetBase,
		}
		trackers[trackerKey{key: art.Key, gen: art.Generation}] = tracker

		files = append(files, convert.File{
			NativeRelativePath: art.Key,
			Generation:         art.Generation,
			Reader:             tracker,
			EndOffset:          art.EndOffset,
		})
	}

	bw := bufio.NewWriterSize(cmd.OutOrStdout(), 64*1024)
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if len(b) > telemetrycontract.MaxNormalizerLineBytes {
			return fmt.Errorf("emitted JSONL line exceeds MaxNormalizerLineBytes (%d > %d)", len(b), telemetrycontract.MaxNormalizerLineBytes)
		}
		if _, err := bw.Write(b); err != nil {
			return err
		}
		return bw.WriteByte('\n')
	}

	in := convert.Input{
		Files:          files,
		HarnessVersion: req.HarnessVersion,
		RunID:          req.Run.RunID,
		AgentID:        req.Run.AgentID,
	}

	err := conv.Convert(cmd.Context(), in, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeUsage:
			if rec.Usage == nil {
				return nil
			}
			return writeLine(usageRecordLine{
				Type:             convert.RecordTypeUsage,
				UsageRecordInput: *rec.Usage,
			})
		case convert.RecordTypeATIFStep:
			if rec.ATIFStep == nil {
				return nil
			}
			return writeLine(atifStepLine{
				Type:      convert.RecordTypeATIFStep,
				SessionID: rec.SessionID,
				Step:      rec.ATIFStep,
			})
		case convert.RecordTypeSessionMeta:
			if rec.SessionMeta == nil {
				return nil
			}
			m := rec.SessionMeta
			return writeLine(sessionMetaLine{
				Type:               convert.RecordTypeSessionMeta,
				SessionID:          m.SessionID,
				NativeRelativePath: m.NativeRelativePath,
				Agent:              m.Agent,
				IsSubagent:         m.IsSubagent,
				ParentSessionID:    m.ParentSessionID,
				Stats:              m.Stats,
			})
		default:
			return fmt.Errorf("unknown converter record type %q", rec.Type)
		}
	})
	if err != nil {
		return err
	}

	offsets := make(map[string]int64, len(req.Artifacts))
	maxGenByKey := make(map[string]int, len(req.Artifacts))
	for _, art := range req.Artifacts {
		if tr, ok := trackers[trackerKey{key: art.Key, gen: art.Generation}]; ok {
			prevGen, seen := maxGenByKey[art.Key]
			if !seen || art.Generation >= prevGen {
				maxGenByKey[art.Key] = art.Generation
				offsets[art.Key] = tr.ParsedOffset()
			}
		}
	}

	// Emit parsed_offsets and state per contract v1 §2 / contract-v2 §F.
	if err := writeLine(parsedOffsetsLine{
		Type:    "parsed_offsets",
		Offsets: offsets,
	}); err != nil {
		return err
	}
	if err := writeLine(stateLine{
		Type:  "state",
		State: map[string]any{},
	}); err != nil {
		return err
	}

	if err := bw.Flush(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	return nil
}

func init() {
	internalCmd.AddCommand(newInternalTrajectoryConvertCmd())
}
