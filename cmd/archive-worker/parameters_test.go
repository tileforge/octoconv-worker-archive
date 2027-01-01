package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const imageUnpack = `{"archive_extraction":{
	"phase":"unpack","pair_capability_id":"octoconv.convert.image","pair_capability_version":1,
	"pair_engine":"image","source":"png","target":"webp","operation":"convert",
	"opts":{},"entries":[{"name":"docs/photo.png"}],"next":0}}`

func TestProtocol_InvalidArchiveParameters(t *testing.T) {
	change := func(from, to string) string { return strings.Replace(imageUnpack, from, to, 1) }
	many := strings.Repeat(`{"name":"a"},`, 32) + `{"name":"b"}`
	cases := []struct {
		name string
		raw  string
	}{
		{"absent", ""},
		{"malformed", `{"paths":[`},
		{"null", `null`},
		{"empty", `{}`},
		{"unknown", `{"pack":["a"]}`},
		{"case", `{"Paths":["a"]}`},
		{"unknown pack field", `{"paths":["a"],"secret":true}`},
		{"duplicate pack field", `{"paths":["../a"],"pa\u0074hs":["a"]}`},
		{"empty paths", `{"paths":[]}`},
		{"paths count", `{"paths":["a","b"]}`},
		{"paths type", `{"paths":[null]}`},
		{"trailing", `{"paths":["a"]}{}`},
		{"mixed", `{"paths":["a"],` + imageUnpack[1:]},
		{"null pack with unpack", `{"paths":null,` + imageUnpack[1:]},
		{"extra field", `{"secret":true,` + imageUnpack[1:]},
		{"duplicate unpack", `{"archive_extraction":null,` + imageUnpack[1:]},
		{"null unpack", `{"archive_extraction":null}`},
		{"phase only", `{"archive_extraction":{"phase":"unpack"}}`},
		{"wrong phase", change(`"unpack"`, `"convert"`)},
		{"field case", change(`"phase"`, `"Phase"`)},
		{"unknown nested", change(`"next":0`, `"next":0,"key":"secret"`)},
		{"duplicate phase", change(`"phase":`, `"phase":"convert","phase":`)},
		{"empty id", change(`"octoconv.convert.image"`, `""`)},
		{"version zero", change(`"pair_capability_version":1`, `"pair_capability_version":0`)},
		{"fractional version", change(`"pair_capability_version":1`, `"pair_capability_version":1.2`)},
		{"missing engine", change(`"pair_engine":"image",`, "")},
		{"missing source", change(`"source":"png",`, "")},
		{"missing target", change(`"target":"webp",`, "")},
		{"wrong operation", change(`"convert"`, `"archive"`)},
		{"null opts", change("{}", "null")},
		{"array opts", change("{}", "[]")},
		{"duplicate in opts", change("{}", `{"x":{"a":0,"a":1}}`)},
		{"empty entries", change(`{"name":"docs/photo.png"}`, "")},
		{"too many entries", change(`{"name":"docs/photo.png"}`, many)},
		{"missing name", change(`"name":"docs/photo.png"`, "")},
		{"empty name", change("docs/photo.png", "")},
		{"unsafe name", change("docs/photo.png", "../photo.png")},
		{"extra entry field", change(`"name":`, `"key":"secret","name":`)},
		{"duplicate name key", change(`"name":`, `"name":"secret","name":`)},
		{"missing next", change(`,"next":0`, "")},
		{"null next", change(`"next":0`, `"next":null`)},
		{"nonzero next", change(`"next":0`, `"next":1`)},
		{"wrong output count", change(`"name":`, `"name":"other"},{"name":`)},
		{"wrong output format", change(`"png"`, `"jpg"`)},
	}
	// A premature attempt to create scratch space would fail with a different message.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var hits []recorded
			c := protocolTestClient(t, recordHandler(t, &mu, &hits, nil))
			asgn := archiveAssignment(c, "invalid", nil, 1)
			asgn.Parameters = []byte(tc.raw)
			if strings.Contains(tc.raw, "archive_extraction") {
				asgn.Inputs[0].Format = "zip"
				asgn.Outputs[0].Format = "png"
			}
			if err := c.runAssignment(t.Context(), asgn, controlJSON{}); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(hits) != 1 || hits[0].method != http.MethodPost || hits[0].path != "/worker/v1/attempts/invalid/fail" {
				t.Fatalf("expected only the failure report, got %+v", hits)
			}
			var fail failJSON
			want := failJSON{ProtocolVersion: 2, EngineCode: "engine_error", Message: "invalid archive parameters"}
			if err := json.Unmarshal(hits[0].body, &fail); err != nil || fail != want {
				t.Fatalf("failure = %+v, %v, want %+v", fail, err, want)
			}
		})
	}
}
