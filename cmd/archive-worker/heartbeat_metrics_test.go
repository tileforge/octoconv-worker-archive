package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestOptionalResourceHeartbeat(t *testing.T) {
	for _, enabled := range []string{"0", "1"} {
		t.Run(enabled, func(t *testing.T) {
			t.Setenv("OCTOCONV_WORKER_METRICS", enabled)
			t.Setenv("OCTOCONV_WORKER_VERSION", "build-1")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			seen := make(chan bool, 1)
			c := protocolTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var message struct {
					Protocol   int `json:"protocol_version"`
					Extensions *struct {
						Resources struct {
							Version string `json:"version"`
							Uptime  *int64 `json:"uptime_seconds"`
						} `json:"resources"`
					} `json:"extensions"`
				}
				err := json.NewDecoder(r.Body).Decode(&message)
				ok := err == nil && message.Protocol == 2 && r.URL.Path == "/worker/v1/sessions/fixture/heartbeat"
				if enabled == "1" {
					ok = ok && message.Extensions != nil && message.Extensions.Resources.Version == "build-1" && message.Extensions.Resources.Uptime != nil
				} else {
					ok = ok && message.Extensions == nil
				}
				seen <- ok
				cancel()
			}))
			c.sessionID = "fixture"
			c.beatEvery = time.Millisecond
			c.heartbeatLoop(ctx)
			select {
			case ok := <-seen:
				if !ok {
					t.Fatal("unexpected heartbeat")
				}
			default:
				t.Fatal("no heartbeat")
			}
		})
	}
}
