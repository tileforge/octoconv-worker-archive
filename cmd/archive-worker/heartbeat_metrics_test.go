package main

import (
	"context"
	"encoding/json"
	"io"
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
							Version     string   `json:"version"`
							Uptime      *int64   `json:"uptime_seconds"`
							CPUPercent  *float64 `json:"cpu_percent"`
							MemoryBytes *int64   `json:"memory_bytes"`
						} `json:"resources"`
					} `json:"extensions"`
				}
				raw, err := io.ReadAll(r.Body)
				if err == nil {
					err = json.Unmarshal(raw, &message)
				}
				ok := err == nil && message.Protocol == 2 && r.URL.Path == "/worker/v1/sessions/fixture/heartbeat"
				if enabled == "1" {
					ok = ok && message.Extensions != nil
					if ok {
						res := message.Extensions.Resources
						ok = res.Version == "build-1" && res.Uptime != nil && *res.Uptime >= 0 &&
							(res.CPUPercent == nil || *res.CPUPercent >= 0) &&
							(res.MemoryBytes == nil || *res.MemoryBytes >= 0)
					}
				} else {
					ok = ok && string(raw) == `{"protocol_version":2}`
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
