package main

import (
	"io"
	"net/http"
	"testing"
)

func TestProtocol_PullArchiveParameters(t *testing.T) {
	for _, tc := range []struct {
		name, fields, want string
		malformed          bool
	}{
		{"legacy pack", `"parameters":{"paths":["a"]}`, `{"paths":["a"]}`, false},
		{"unpack", `"parameters":` + imageUnpack, imageUnpack, false},
		{"absent", `"future":{}`, "", false},
		{"null", `"parameters":null`, "null", false},
		{"duplicate parameters", `"parameters":{"secret":1},"parameters":{"paths":["a"]}`, "", true},
		{"duplicate paths", `"parameters":{"paths":["secret"],"paths":["a"]}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := protocolTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/worker/v1/sessions/test/pull" {
					t.Errorf("unexpected request to %s", r.URL.Path)
				}
				_, _ = io.WriteString(w, `{"protocol_version":2,"future":true,"assignments":[{
					"attempt_id":"a","attempt_token":"secret","extensions":{"future":{}},`+tc.fields+`
				}],"control":{"cancel_attempt_ids":[]}}`)
			}))
			c.sessionID = "test"
			pull, err := c.pull(t.Context())
			if tc.malformed {
				if err == nil || err.Error() != "invalid pull response" || len(pull.Assignments) != 0 {
					t.Fatalf("expected invalid pull response, got %d assignments, %v", len(pull.Assignments), err)
				}
				return
			}
			if err != nil || len(pull.Assignments) != 1 {
				t.Fatalf("got %d assignments, %v", len(pull.Assignments), err)
			}
			if got := pull.Assignments[0].Parameters; string(got) != tc.want {
				t.Fatalf("parameters = %s, want %s", got, tc.want)
			}
		})
	}
}
