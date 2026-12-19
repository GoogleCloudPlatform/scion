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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity" // register built-in antigravity converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"      // register built-in claude converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/codex"       // register built-in codex converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/geminicli"   // register built-in gemini-cli converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/musecode"    // register built-in muse-code converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode"    // register built-in opencode converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/pi"          // register built-in pi converter
	"github.com/spf13/cobra"
)

const (
	trajectoryConvertInterfaceVersionV1 = 1
	trajectoryConvertInterfaceVersionV2 = 2
)

type trajectoryConvertRequest struct {
	InterfaceVersion  int                         `json:"interface_version"`
	ATIFSchemaVersion string                      `json:"atif_schema_version,omitempty"`
	Harness           string                      `json:"harness"`
	HarnessVersion    string                      `json:"harness_version"`
	ParserVersion     string                      `json:"parser_version"`
	Mode              string                      `json:"mode"` // ignored (contract-v2/v3)
	Run               trajectoryConvertRunInfo    `json:"run"`
	Artifacts         []trajectoryConvertArtifact `json:"artifacts"`
	WorkDir           string                      `json:"work_dir,omitempty"`
	State             json.RawMessage             `json:"state"`
}

type trajectoryConvertRunInfo struct {
	RunID   string `json:"run_id"`
	AgentID string `json:"agent_id"`
}

type trajectoryConvertArtifact struct {
	Key            string `json:"key"`
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	SnapshotMethod string `json:"snapshot_method,omitempty"`
	Generation     int    `json:"generation"`
	Size           int64  `json:"size,omitempty"`
	ParsedOffset   int64  `json:"parsed_offset"`
	EndOffset      int64  `json:"end_offset"`
	FileOffsetBase int64  `json:"file_offset_base"`
}

type parsedOffsetsLine struct {
	Type    string           `json:"type"`
	Offsets map[string]int64 `json:"offsets"`
}

type stateLine struct {
	Type  string         `json:"type"`
	State map[string]any `json:"state"`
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
	expectedInterfaceVersion := trajectoryConvertInterfaceVersionV1
	if conv.ATIFSchemaVersion() == telemetrycontract.ATIFSchemaVersionV20 {
		expectedInterfaceVersion = trajectoryConvertInterfaceVersionV2
	}
	if req.InterfaceVersion != 0 && req.InterfaceVersion != expectedInterfaceVersion {
		return fmt.Errorf("unsupported interface_version %d for %s converter %q (want %d)",
			req.InterfaceVersion, conv.ATIFSchemaVersion(), conv.ParserVersion(), expectedInterfaceVersion)
	}
	if req.ATIFSchemaVersion != "" && req.ATIFSchemaVersion != conv.ATIFSchemaVersion() {
		return fmt.Errorf("request atif_schema_version %q does not match converter %q (%s)",
			req.ATIFSchemaVersion, conv.ParserVersion(), conv.ATIFSchemaVersion())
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
	trackers := make(map[trackerKey]*convert.SeekableLineTracker, len(req.Artifacts))
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()

	for _, art := range req.Artifacts {
		file, tracker, f, err := convert.OpenSpooledFile(convert.SpooledFileSpec{
			NativeRelativePath: art.Key,
			Path:               art.Path,
			Kind:               art.Kind,
			SnapshotMethod:     art.SnapshotMethod,
			Generation:         art.Generation,
			Size:               art.Size,
			EndOffset:          art.EndOffset,
			FileOffsetBase:     art.FileOffsetBase,
		})
		if err != nil {
			return err
		}
		opened = append(opened, f)
		trackers[trackerKey{key: art.Key, gen: art.Generation}] = tracker
		files = append(files, file)
	}

	bw := bufio.NewWriterSize(cmd.OutOrStdout(), 64*1024)
	writeRawLine := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if _, err := bw.Write(b); err != nil {
			return err
		}
		return bw.WriteByte('\n')
	}
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return writeRawLine(b)
	}

	in := convert.Input{
		Files:          files,
		HarnessVersion: req.HarnessVersion,
		RunID:          req.Run.RunID,
		AgentID:        req.Run.AgentID,
		WorkDir:        req.WorkDir,
	}

	err := conv.Convert(cmd.Context(), in, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		return writeRawLine(b)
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
