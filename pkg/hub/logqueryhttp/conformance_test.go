// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package logqueryhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const conformanceDir = "conformance/v1/"

type conformanceCase struct {
	Name        string          `json:"name"`
	Request     json.RawMessage `json:"request"`
	Want        []string        `json:"want"`
	HubEnforced bool            `json:"hubEnforced"`
}

type conformanceFile struct {
	Entries []Entry           `json:"entries"`
	Cases   []conformanceCase `json:"cases"`
	Refused []conformanceCase `json:"refused"`
}

func loadConformance(t *testing.T) conformanceFile {
	t.Helper()
	data, err := os.ReadFile(conformanceDir + "cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f conformanceFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Entries) == 0 || len(f.Cases) == 0 || len(f.Refused) == 0 {
		t.Fatal("cases.json has an empty section")
	}
	return f
}

// schemaCheck returns a function that validates a JSON body against a
// definition of the contract's schema.
func schemaCheck(t *testing.T) func(def string, body []byte) error {
	t.Helper()
	data, err := os.ReadFile(conformanceDir + "schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("schema.json", doc); err != nil {
		t.Fatal(err)
	}
	return func(def string, body []byte) error {
		t.Helper()
		sch, err := c.Compile("schema.json#/$defs/" + def)
		if err != nil {
			t.Fatal(err)
		}
		v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return sch.Validate(v)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestConformance_HubDropsWhatACarelessAdapterReturns serves every example
// entry, whatever the request, and checks that the client still returns only
// what the case allows, for a query and a tail.
func TestConformance_HubDropsWhatACarelessAdapterReturns(t *testing.T) {
	f := loadConformance(t)
	check := schemaCheck(t)
	newest := slices.Clone(f.Entries)
	slices.Reverse(newest)
	a := &adapter{caps: fullCaps(), handle: func(w http.ResponseWriter, r *http.Request) {
		def := "queryRequest"
		if r.URL.Path == "/base"+PathTail {
			def = "filter"
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		if err := check(def, body.Bytes()); err != nil {
			t.Errorf("the client's request %s: %v", body.String(), err)
		}
		if def == "queryRequest" {
			_ = json.NewEncoder(w).Encode(QueryResponse{Entries: newest})
			return
		}
		for _, e := range newest {
			_ = json.NewEncoder(w).Encode(TailLine{Entry: &e})
		}
	}}
	c := a.start(t)
	enforced := 0
	for _, tc := range f.Cases {
		if !tc.HubEnforced {
			continue
		}
		enforced++
		t.Run(tc.Name, func(t *testing.T) {
			var req QueryRequest
			if err := json.Unmarshal(tc.Request, &req); err != nil {
				t.Fatal(err)
			}
			entries, err := c.Query(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.InsertID)
			}
			if !slices.Equal(got, tc.Want) {
				t.Errorf("query = %v, want %v", got, tc.Want)
			}
			ch, stop, err := c.Tail(context.Background(), req.Filter)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			got = nil
			for e := range ch {
				got = append(got, e.InsertID)
			}
			if !slices.Equal(got, tc.Want) {
				t.Errorf("tail = %v, want %v", got, tc.Want)
			}
		})
	}
	if enforced == 0 {
		t.Error("no case is hubEnforced")
	}
}

// TestConformance_Files checks that the schema, the examples and the Go
// types describe the same contract.
func TestConformance_Files(t *testing.T) {
	f := loadConformance(t)
	check := schemaCheck(t)
	byID := map[string]Entry{}
	for _, e := range f.Entries {
		if _, dup := byID[e.InsertID]; dup {
			t.Errorf("duplicate insertId %q", e.InsertID)
		}
		byID[e.InsertID] = e
	}
	for _, tc := range f.Cases {
		if err := check("queryRequest", tc.Request); err != nil {
			t.Errorf("%s: request: %v", tc.Name, err)
		}
		dec := json.NewDecoder(bytes.NewReader(tc.Request))
		dec.DisallowUnknownFields()
		var req QueryRequest
		if err := dec.Decode(&req); err != nil {
			t.Errorf("%s: request: %v", tc.Name, err)
		}
		resp := QueryResponse{Entries: []Entry{}}
		for _, id := range tc.Want {
			e, ok := byID[id]
			if !ok {
				t.Errorf("%s: wants unknown entry %q", tc.Name, id)
			}
			resp.Entries = append(resp.Entries, e)
		}
		if err := check("queryResponse", mustJSON(t, resp)); err != nil {
			t.Errorf("%s: response: %v", tc.Name, err)
		}
	}
	for _, tc := range f.Refused {
		if check("queryRequest", tc.Request) == nil {
			t.Errorf("%s: the schema accepts a request adapters must refuse", tc.Name)
		}
	}

	now := time.Unix(1, 0).UTC()
	full := Filter{Log: "scion-agents", AgentID: "a", ProjectID: "p", BrokerID: "b", ParticipantID: "u", Hub: "h",
		Sources: []string{"hub"}, MinSeverity: "INFO", Search: "s"}
	for def, v := range map[string]any{
		"capabilities":  fullCaps(),
		"filter":        full,
		"queryRequest":  QueryRequest{Filter: full, Since: &now, Until: &now, Limit: 1},
		"tailLine":      TailLine{Error: &ErrorBody{Code: "c"}},
		"errorResponse": ErrorResponse{Error: ErrorBody{Code: "c", Message: "m"}},
		"entry": Entry{Timestamp: now, Severity: "INFO", InsertID: "i", LogName: "scion-agents",
			SourceLocation: &SourceLocation{File: "f"}},
	} {
		if err := check(def, mustJSON(t, v)); err != nil {
			t.Errorf("%s: %v", def, err)
		}
	}
	if err := check("entry", []byte(`{"timestamp":"2026-01-01T00:00:00Z","severity":"INFO","message":"m","insertId":"i"}`)); err == nil {
		t.Error("the schema accepts an entry without logName")
	}
}
