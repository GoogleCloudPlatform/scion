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

//go:build ignore

// gen_types reads the vendored Harbor ATIF-v2.0 Draft 2020-12 JSON Schemas
// under schemas/ and writes types_gen.go with deterministic type and field
// ordering matching the normative schemas.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type schemaFile struct {
	Name string
	Doc  schemaDoc
}

type schemaDoc struct {
	Defs map[string]schemaDef `json:"$defs"`
}

type schemaDef struct {
	Type        string                        `json:"type"`
	Description string                        `json:"description"`
	Ref         string                        `json:"$ref"`
	Properties  map[string]schemaPropertySpec `json:"properties"`
	Required    []string                      `json:"required"`
	AllOf       []schemaDef                   `json:"allOf"`
	// propOrder is populated by scanning raw JSON key order.
	propOrder []string
}

type schemaPropertySpec struct {
	Type        string              `json:"type"`
	Const       string              `json:"const"`
	Ref         string              `json:"$ref"`
	Description string              `json:"description"`
	Items       *schemaPropertySpec `json:"items"`
}

type defSource struct {
	file string
	name string
	// optionalOnly forces all fields to be optional/pointer (used for
	// Canonical* structs shared by both strict trajectories and partial events).
	optionalOnly bool
}

// generatedDefs lists every struct generated into types_gen.go in deterministic
// top-down reading order.
var generatedDefs = []defSource{
	// atif-record.schema.json
	{file: "atif-record.schema.json", name: "DocumentMeta"},
	{file: "atif-record.schema.json", name: "DocumentManifest"},
	{file: "atif-record.schema.json", name: "SessionRecord"},
	{file: "atif-record.schema.json", name: "Session"},
	{file: "atif-record.schema.json", name: "SessionPatch"},
	{file: "atif-record.schema.json", name: "Trajectory"},
	{file: "atif-record.schema.json", name: "ManifestTrajectory"},
	{file: "atif-record.schema.json", name: "ManifestTrajectoryRecord"},
	{file: "atif-record.schema.json", name: "TrajectoryPatch"},
	{file: "atif-record.schema.json", name: "Action"},
	{file: "atif-record.schema.json", name: "ActionEvent"},
	{file: "atif-record.schema.json", name: "Step"},
	{file: "atif-record.schema.json", name: "StepEvent"},
	{file: "atif-record.schema.json", name: "TrajectoryEvent"},

	// common-defs.schema.json
	{file: "common-defs.schema.json", name: "Principal"},
	{file: "common-defs.schema.json", name: "ErrorInfo"},
	{file: "common-defs.schema.json", name: "TruncationInfo"},
	{file: "common-defs.schema.json", name: "RedactionInfo"},
	{file: "common-defs.schema.json", name: "ReasoningContent"},
	{file: "common-defs.schema.json", name: "Citation"},
	{file: "common-defs.schema.json", name: "CompactionInfo"},
	{file: "common-defs.schema.json", name: "GranularTokenUsage"},
	{file: "common-defs.schema.json", name: "StepMetrics"},
	{file: "common-defs.schema.json", name: "FinalMetrics"},
	{file: "common-defs.schema.json", name: "ModelMetadata"},
	{file: "common-defs.schema.json", name: "SkillDefinition"},
	{file: "common-defs.schema.json", name: "McpServerDefinition"},
	{file: "common-defs.schema.json", name: "SubagentDefinition"},
	{file: "common-defs.schema.json", name: "ToolDefinition"},
	{file: "common-defs.schema.json", name: "AgentMetadata"},
	{file: "common-defs.schema.json", name: "AgentMetadataPatch"},
	{file: "common-defs.schema.json", name: "SandboxMetadata"},
	{file: "common-defs.schema.json", name: "VcsMetadata"},
	{file: "common-defs.schema.json", name: "EnvironmentDefinition"},
	{file: "common-defs.schema.json", name: "ApprovalInfo"},
	{file: "common-defs.schema.json", name: "EventBranch"},
	{file: "common-defs.schema.json", name: "ExtensionPayload"},

	// canonical-actions.schema.json
	{file: "canonical-actions.schema.json", name: "CanonicalMcpProvenance"},
	{file: "canonical-actions.schema.json", name: "MessageParticipant"},
	{file: "canonical-actions.schema.json", name: "CanonicalMultiAction", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSubagent", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalMessageSend", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalMessageRead", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalElicitation", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalTimer", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSyntheticContext", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalTaskStatus", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalTaskList", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalTaskStop", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalShellCommand", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalShellSendInput", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalScriptExec", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileRead", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileWrite", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileSearch", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileList", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileMove", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalFileDelete", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSearch", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalWebFetch", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSkillActivate", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSkillReference", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalSkillScript", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalGenerateMedia", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalExtension", optionalOnly: true},
	{file: "canonical-actions.schema.json", name: "CanonicalResourceDiscovery", optionalOnly: true},
}

// nonGeneratedDefs accounts for every $def across all 3 schema files that is
// intentionally not emitted as a struct in types_gen.go (primitives, enums,
// hand-written unions in unions.go, envelope wrappers, or composition helpers).
var nonGeneratedDefs = map[string]bool{
	// atif-record.schema.json (unified into AtifRecord in unions.go or composed)
	"atif-record.schema.json#MetaRecord":           true,
	"atif-record.schema.json#EventRecord":          true,
	"atif-record.schema.json#TrajectoryRecord":     true,
	"atif-record.schema.json#StepRecord":           true,
	"atif-record.schema.json#ExtensionRecord":      true,
	"atif-record.schema.json#TrajectoryProperties": true,

	// common-defs.schema.json (primitives, enums, maps, or hand-written in unions.go)
	"common-defs.schema.json#Timestamp":               true,
	"common-defs.schema.json#Sha256Urn":               true,
	"common-defs.schema.json#ArdUrn":                  true,
	"common-defs.schema.json#Modality":                true,
	"common-defs.schema.json#JsonObject":              true,
	"common-defs.schema.json#Extensions":              true,
	"common-defs.schema.json#DocumentType":            true,
	"common-defs.schema.json#AtifRecordType":          true,
	"common-defs.schema.json#TrajectoryLineageReason": true,
	"common-defs.schema.json#TrajectoryStatus":        true,
	"common-defs.schema.json#StepSource":              true,
	"common-defs.schema.json#StopReason":              true,
	"common-defs.schema.json#ActionExecutor":          true,
	"common-defs.schema.json#ActionType":              true,
	"common-defs.schema.json#CostSource":              true,
	"common-defs.schema.json#ContentPartType":         true,
	"common-defs.schema.json#OutputContentPartType":   true,
	"common-defs.schema.json#TruncationStrategy":      true,
	"common-defs.schema.json#RedactionStrategy":       true,
	"common-defs.schema.json#RedactionReason":         true,
	"common-defs.schema.json#FileScope":               true,
	"common-defs.schema.json#BlobReference":           true,
	"common-defs.schema.json#FieldModification":       true,
	"common-defs.schema.json#ModifiedFieldsMap":       true,
	"common-defs.schema.json#MediaSource":             true,
	"common-defs.schema.json#ContentPartBase":         true,
	"common-defs.schema.json#OutputContentPartBase":   true,
	"common-defs.schema.json#OutputContentPart":       true,
	"common-defs.schema.json#OutputContentPartEvent":  true,
	"common-defs.schema.json#ContentPart":             true,
	"common-defs.schema.json#ContentPartEvent":        true,
	"common-defs.schema.json#AgentMetadataProperties": true,

	// canonical-actions.schema.json (unions in unions.go or *Props/*Strict/*Partial helpers)
	"canonical-actions.schema.json#CanonicalActionType":             true,
	"canonical-actions.schema.json#CanonicalAction":                 true,
	"canonical-actions.schema.json#CanonicalActionStrict":           true,
	"canonical-actions.schema.json#CanonicalActionPartial":          true,
	"canonical-actions.schema.json#CanonicalVariantUnion":           true,
	"canonical-actions.schema.json#CanonicalMultiActionStrict":      true,
	"canonical-actions.schema.json#CanonicalMultiActionPartial":     true,
	"canonical-actions.schema.json#CanonicalElicitationProps":       true,
	"canonical-actions.schema.json#CanonicalSyntheticContextProps":  true,
	"canonical-actions.schema.json#CanonicalTaskStatusProps":        true,
	"canonical-actions.schema.json#CanonicalTaskStopProps":          true,
	"canonical-actions.schema.json#CanonicalShellCommandProps":      true,
	"canonical-actions.schema.json#CanonicalShellSendInputProps":    true,
	"canonical-actions.schema.json#CanonicalFileReadProps":          true,
	"canonical-actions.schema.json#CanonicalFileWriteProps":         true,
	"canonical-actions.schema.json#CanonicalFileSearchProps":        true,
	"canonical-actions.schema.json#CanonicalFileListProps":          true,
	"canonical-actions.schema.json#CanonicalFileMoveProps":          true,
	"canonical-actions.schema.json#CanonicalFileDeleteProps":        true,
	"canonical-actions.schema.json#CanonicalSearchProps":            true,
	"canonical-actions.schema.json#CanonicalWebFetchProps":          true,
	"canonical-actions.schema.json#CanonicalSkillActivateProps":     true,
	"canonical-actions.schema.json#CanonicalSkillReferenceProps":    true,
	"canonical-actions.schema.json#CanonicalSkillScriptProps":       true,
	"canonical-actions.schema.json#CanonicalGenerateMediaProps":     true,
	"canonical-actions.schema.json#CanonicalExtensionProps":         true,
	"canonical-actions.schema.json#CanonicalResourceDiscoveryProps": true,
}

// refToGoType maps schema $ref names that resolve to primitive, map, or
// hand-written union Go types.
var refToGoType = map[string]string{
	"Timestamp":               "string",
	"Sha256Urn":               "string",
	"ArdUrn":                  "string",
	"Modality":                "string",
	"JsonObject":              "map[string]any",
	"Extensions":              "map[string]map[string]any",
	"DocumentType":            "string",
	"AtifRecordType":          "string",
	"TrajectoryLineageReason": "string",
	"TrajectoryStatus":        "string",
	"StepSource":              "string",
	"StopReason":              "string",
	"ActionExecutor":          "string",
	"ActionType":              "string",
	"CostSource":              "string",
	"ContentPartType":         "string",
	"OutputContentPartType":   "string",
	"TruncationStrategy":      "string",
	"RedactionStrategy":       "string",
	"RedactionReason":         "string",
	"FileScope":               "string",
	"ModifiedFieldsMap":       "map[string]FieldModification",
	"ContentPart":             "ContentPart",
	"ContentPartEvent":        "ContentPart",
	"OutputContentPart":       "OutputContentPart",
	"OutputContentPartEvent":  "OutputContentPart",
	"CanonicalAction":         "CanonicalAction",
	"CanonicalActionStrict":   "CanonicalAction",
	"CanonicalActionPartial":  "CanonicalAction",
}

// intFields lists integer schema fields that use Go int instead of int64.
var intFields = map[string]bool{
	"Step.step_id":                           true,
	"StepEvent.step_id":                      true,
	"Trajectory.step_count":                  true,
	"Trajectory.first_step_id":               true,
	"Trajectory.parent_step_id":              true,
	"Trajectory.trajectory_depth":            true,
	"ManifestTrajectory.step_count":          true,
	"ManifestTrajectory.first_step_id":       true,
	"ManifestTrajectory.parent_step_id":      true,
	"ManifestTrajectory.trajectory_depth":    true,
	"FinalMetrics.total_steps":               true,
	"FinalMetrics.total_llm_calls":           true,
	"StepMetrics.retry_count":                true,
	"CompactionInfo.step_id_start":           true,
	"CompactionInfo.step_id_end":             true,
	"RedactionInfo.count":                    true,
	"CanonicalFileRead.line_start":           true,
	"CanonicalFileRead.line_end":             true,
	"CanonicalFileWrite.lines_added":         true,
	"CanonicalFileWrite.lines_deleted":       true,
	"CanonicalWebFetch.response_status":      true,
	"CanonicalGenerateMedia.candidate_count": true,
}

// int32Fields lists integer schema fields constrained to signed int32 wire range.
var int32Fields = map[string]bool{
	"CanonicalShellCommand.exit_code": true,
	"CanonicalScriptExec.exit_code":   true,
}

func main() {
	outPath := flag.String("out", "types_gen.go", "output Go source file path")
	flag.Parse()

	schemaNames := []string{
		"atif-record.schema.json",
		"common-defs.schema.json",
		"canonical-actions.schema.json",
	}
	schemas := make(map[string]schemaDoc, len(schemaNames))
	for _, name := range schemaNames {
		raw, err := os.ReadFile(filepath.Join("schemas", name))
		if err != nil {
			fatalf("read schemas/%s: %v", name, err)
		}
		var doc schemaDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			fatalf("parse schemas/%s: %v", name, err)
		}
		orders, err := extractDefPropertyOrders(raw)
		if err != nil {
			fatalf("extract property order from schemas/%s: %v", name, err)
		}
		for defName, def := range doc.Defs {
			def.propOrder = orders[defName]
			doc.Defs[defName] = def
		}
		schemas[name] = doc
	}

	// Verify every $def across all 3 schema files is accounted for.
	accounted := make(map[string]bool)
	for _, src := range generatedDefs {
		doc := schemas[src.file]
		if _, ok := doc.Defs[src.name]; !ok {
			fatalf("generatedDefs lists %s#%s which is missing from schema", src.file, src.name)
		}
		accounted[src.file+"#"+src.name] = true
	}
	for key := range nonGeneratedDefs {
		parts := strings.SplitN(key, "#", 2)
		doc, ok := schemas[parts[0]]
		if !ok {
			fatalf("nonGeneratedDefs references unknown file %q", parts[0])
		}
		if _, ok := doc.Defs[parts[1]]; !ok {
			fatalf("nonGeneratedDefs lists %s which is missing from schema", key)
		}
		accounted[key] = true
	}
	for _, fileName := range schemaNames {
		for defName := range schemas[fileName].Defs {
			key := fileName + "#" + defName
			if !accounted[key] {
				fatalf("schema %s contains unhandled $def %q: update gen_types.go", fileName, defName)
			}
		}
	}

	var buf bytes.Buffer
	buf.WriteString(`// Code generated by gen_types.go from schemas/*.schema.json (harbor-framework/atif python-v2.0.0 ATIF-v2.0); DO NOT EDIT.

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

package v2

// SchemaVersionV20 is the canonical ATIF v2.0 schema version string.
const SchemaVersionV20 = "ATIF-v2.0"

// DocumentType values for DocumentMeta.DocumentType.
const (
	DocumentTypeEvents       = "events"
	DocumentTypeTrajectories = "trajectories"
)

// AtifRecord.Type discriminator values.
const (
	RecordTypeMeta       = "meta"
	RecordTypeEvent      = "event"
	RecordTypeSession    = "session"
	RecordTypeTrajectory = "trajectory"
	RecordTypeStep       = "step"
	RecordTypeExtension  = "extension"
)
`)

	for _, src := range generatedDefs {
		props, propOrder, reqSet, desc := resolveDef(schemas, src.file, src.name)
		buf.WriteString("\n")
		if desc != "" {
			writeDocComment(&buf, src.name, desc)
		}
		fmt.Fprintf(&buf, "type %s struct {\n", src.name)
		for _, propName := range propOrder {
			spec := props[propName]
			required := reqSet[propName] && !src.optionalOnly
			goName := goFieldName(propName)
			goType, omitempty := resolveGoType(src.name, propName, spec, required)
			tag := propName
			if omitempty {
				tag += ",omitempty"
			}
			fmt.Fprintf(&buf, "\t%s %s `json:\"%s\"`\n", goName, goType, tag)
		}
		buf.WriteString("}\n")
	}

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		fatalf("format generated Go source: %v\n%s", err, buf.String())
	}
	if err := os.WriteFile(*outPath, formatted, 0o644); err != nil {
		fatalf("write %s: %v", *outPath, err)
	}
}

func resolveDef(schemas map[string]schemaDoc, fileName, defName string) (map[string]schemaPropertySpec, []string, map[string]bool, string) {
	def := schemas[fileName].Defs[defName]
	props := make(map[string]schemaPropertySpec)
	var order []string
	seen := make(map[string]bool)
	reqSet := make(map[string]bool)
	desc := def.Description

	addProps := func(p map[string]schemaPropertySpec, po []string, req []string) {
		for _, k := range po {
			if !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
			props[k] = p[k]
		}
		for _, r := range req {
			reqSet[r] = true
		}
	}

	if def.Ref != "" {
		refFile, refName := splitRef(fileName, def.Ref)
		rp, ro, rreq, rdesc := resolveDef(schemas, refFile, refName)
		addProps(rp, ro, mapKeys(rreq))
		if desc == "" {
			desc = rdesc
		}
	}
	for _, sub := range def.AllOf {
		if sub.Ref != "" {
			refFile, refName := splitRef(fileName, sub.Ref)
			rp, ro, rreq, rdesc := resolveDef(schemas, refFile, refName)
			addProps(rp, ro, mapKeys(rreq))
			if desc == "" {
				desc = rdesc
			}
		}
		if len(sub.Properties) > 0 {
			addProps(sub.Properties, sub.propOrder, sub.Required)
		} else {
			for _, r := range sub.Required {
				reqSet[r] = true
			}
		}
	}
	if len(def.Properties) > 0 {
		addProps(def.Properties, def.propOrder, def.Required)
	} else {
		for _, r := range def.Required {
			reqSet[r] = true
		}
	}
	return props, order, reqSet, desc
}

func mapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func splitRef(currentFile, ref string) (string, string) {
	if strings.HasPrefix(ref, "#/$defs/") {
		return currentFile, strings.TrimPrefix(ref, "#/$defs/")
	}
	parts := strings.SplitN(ref, "#/$defs/", 2)
	if len(parts) != 2 {
		fatalf("unsupported $ref %q in %s", ref, currentFile)
	}
	return parts[0], parts[1]
}

func resolveGoType(defName, propName string, spec schemaPropertySpec, required bool) (string, bool) {
	baseType := simpleType(defName, propName, spec)
	if !required {
		if isNillableGoType(baseType) {
			return baseType, true
		}
		return "*" + baseType, true
	}
	return baseType, false
}

func simpleType(defName, propName string, spec schemaPropertySpec) string {
	if spec.Ref != "" {
		_, refName := splitRef("", spec.Ref)
		if mapped, ok := refToGoType[refName]; ok {
			return mapped
		}
		return refName
	}
	if spec.Const != "" && spec.Type == "" {
		return "string"
	}
	switch spec.Type {
	case "string":
		return "string"
	case "integer":
		key := defName + "." + propName
		if int32Fields[key] {
			return "int32"
		}
		if intFields[key] {
			return "int"
		}
		return "int64"
	case "number":
		return "float64"
	case "boolean":
		return "bool"
	case "object":
		return "map[string]any"
	case "array":
		if spec.Items == nil {
			return "[]any"
		}
		return "[]" + simpleType(defName, propName, *spec.Items)
	default:
		fatalf("unsupported schema type %q on %s.%s", spec.Type, defName, propName)
		return ""
	}
}

func isNillableGoType(goType string) bool {
	return strings.HasPrefix(goType, "[]") || strings.HasPrefix(goType, "map[") || strings.HasPrefix(goType, "*")
}

var acronyms = map[string]string{
	"id":   "ID",
	"ids":  "IDs",
	"usd":  "USD",
	"llm":  "LLM",
	"url":  "URL",
	"uri":  "URI",
	"urn":  "URN",
	"atif": "ATIF",
	"mcp":  "MCP",
	"vcs":  "VCS",
	"os":   "OS",
	"cwd":  "CWD",
	"pid":  "PID",
	"ms":   "MS",
}

func goFieldName(jsonName string) string {
	parts := strings.Split(jsonName, "_")
	for i, p := range parts {
		if acr, ok := acronyms[p]; ok {
			parts[i] = acr
		} else if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "")
}

func writeDocComment(buf *bytes.Buffer, typeName, desc string) {
	firstLine := strings.SplitN(strings.TrimSpace(desc), "\n", 2)[0]
	fmt.Fprintf(buf, "// %s: %s\n", typeName, firstLine)
}

// extractDefPropertyOrders parses raw schema JSON to recover the exact
// declaration order of keys under $defs.<DefName>.properties.
func extractDefPropertyOrders(raw []byte) (map[string][]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	orders := make(map[string][]string)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("expected top-level object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		if key != "$defs" {
			if err := skipValue(dec); err != nil {
				return nil, err
			}
			continue
		}
		if err := readDefsObject(dec, orders); err != nil {
			return nil, err
		}
	}
	return orders, nil
}

func readDefsObject(dec *json.Decoder, orders map[string][]string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("expected $defs object")
	}
	for dec.More() {
		defTok, err := dec.Token()
		if err != nil {
			return err
		}
		defName, _ := defTok.(string)
		props, err := readDefPropertiesOrder(dec)
		if err != nil {
			return err
		}
		if len(props) > 0 {
			orders[defName] = props
		}
	}
	_, err = dec.Token() // closing '}'
	return err
}

func readDefPropertiesOrder(dec *json.Decoder) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("expected def object")
	}
	var propOrder []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		if key != "properties" {
			if err := skipValue(dec); err != nil {
				return nil, err
			}
			continue
		}
		ptok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if d, ok := ptok.(json.Delim); !ok || d != '{' {
			return nil, fmt.Errorf("expected properties object")
		}
		for dec.More() {
			pk, err := dec.Token()
			if err != nil {
				return nil, err
			}
			propOrder = append(propOrder, pk.(string))
			if err := skipValue(dec); err != nil {
				return nil, err
			}
		}
		if _, err := dec.Token(); err != nil { // closing '}'
			return nil, err
		}
	}
	_, err = dec.Token() // closing '}'
	return propOrder, err
}

func skipValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	depth := 1
	for depth > 0 {
		t, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if dd, ok := t.(json.Delim); ok {
			switch dd {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
		_ = d
	}
	return nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "gen_types: "+format+"\n", args...)
	os.Exit(1)
}
