package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefuseLegacyStores(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("REDIS_ADDR", "")
	if err := refuseLegacyStores(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_URL", "postgres://db.example/octo")
	if err := refuseLegacyStores(); err == nil {
		t.Fatal("database url")
	}
	dialFiles(t)
	t.Setenv("DATABASE_URL", "postgres://db.example/octo")
	if _, err := loadArchiveDial(); err == nil || err.Error() != "DATABASE_URL and REDIS_ADDR are not used" {
		t.Fatalf("database dial %v", err)
	}

	t.Setenv("DATABASE_URL", "")
	t.Setenv("REDIS_ADDR", "redis.example:6379")
	if err := refuseLegacyStores(); err == nil {
		t.Fatal("redis")
	}
	if _, err := loadArchiveDial(); err == nil || err.Error() != "DATABASE_URL and REDIS_ADDR are not used" {
		t.Fatalf("redis dial %v", err)
	}
}

func TestManifestOperationArchiveOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "schema", "manifest-archive-zip.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := manifestOperation(raw)
	if err != nil || got != "archive" {
		t.Fatalf("operation %q %v", got, err)
	}
	assertArchiveManifest(t, raw)
	for _, body := range []string{
		`{"capabilities":[{"legacy":{"operation":"convert","engine":"archive"}}]}`,
		`{"capabilities":[{"legacy":{"operation":"render","engine":"archive"}}]}`,
		`{"capabilities":[{"legacy":{"operation":"archive","engine":"pandoc"}}]}`,
		`{"capabilities":[{"legacy":{"operation":"convert","engine":"pandoc"}}]}`,
		`{"capabilities":[{"legacy":{"operation":"render","engine":"html"}}]}`,
	} {
		if _, err := manifestOperation([]byte(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

func TestProcessSourcesStayArchive(t *testing.T) {
	mainRaw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	dockerRaw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	readRaw, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(mainRaw), string(dockerRaw), string(readRaw)} {
		if strings.Contains(text, "PANDOC_") || strings.Contains(strings.ToLower(text), "landlock") {
			t.Fatal("converter or sandbox reference")
		}
		if strings.Contains(text, "weasyprint") || strings.Contains(text, "poppler") {
			t.Fatal("converter package")
		}
	}
	readme := string(readRaw)
	for _, phrase := range []string{
		"ARCHIVE_PROTOCOL_CORE_URL",
		"ARCHIVE_PROTOCOL_CLIENT_CERT",
		"ARCHIVE_PROTOCOL_CLIENT_KEY",
		"ARCHIVE_PROTOCOL_CLIENT_CA",
		"ARCHIVE_PROTOCOL_WORKER_ID",
		"ARCHIVE_PROTOCOL_MANIFEST_PATH",
		"DATABASE_URL",
		"REDIS_ADDR",
		"ARCHIVE_WORKER_CONCURRENCY",
		"not approved",
	} {
		if !strings.Contains(readme, phrase) {
			t.Fatalf("readme missing %s", phrase)
		}
	}
	docker := string(dockerRaw)
	for _, phrase := range []string{
		"golang:1.27.3-bookworm",
		"debian:bookworm-slim",
		"CGO_ENABLED=0",
		"ca-certificates",
		"USER nobody",
		"archive-worker",
	} {
		if !strings.Contains(docker, phrase) {
			t.Fatalf("dockerfile missing %s", phrase)
		}
	}
}

func assertArchiveManifest(t *testing.T, raw []byte) {
	t.Helper()
	var doc struct {
		Capabilities []struct {
			ID              string `json:"id"`
			Version         int    `json:"version"`
			ClientOperation string `json:"client_operation"`
			Legacy          struct {
				Operation string `json:"operation"`
				Engine    string `json:"engine"`
			} `json:"legacy"`
			Inputs []struct {
				Role string `json:"role"`
				Min  int    `json:"min"`
				Max  int    `json:"max"`
			} `json:"inputs"`
			Outputs []struct {
				Role string `json:"role"`
				Min  int    `json:"min"`
				Max  int    `json:"max"`
			} `json:"outputs"`
			Formats []struct {
				From string `json:"from"`
				To   string `json:"to"`
			} `json:"formats"`
			ParameterSchema struct {
				Type       string   `json:"type"`
				Additional *bool    `json:"additionalProperties"`
				Required   []string `json:"required"`
				Properties struct {
					Paths struct {
						Type     string `json:"type"`
						MinItems int    `json:"minItems"`
						MaxItems int    `json:"maxItems"`
						Items    struct {
							Type string `json:"type"`
						} `json:"items"`
					} `json:"paths"`
				} `json:"properties"`
			} `json:"parameter_schema"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Capabilities) != 1 {
		t.Fatalf("capabilities %d", len(doc.Capabilities))
	}
	cap := doc.Capabilities[0]
	if cap.ID != "octoconv.archive.zip" || cap.Version != 1 || cap.ClientOperation != "archive" {
		t.Fatalf("capability %+v", cap)
	}
	if cap.Legacy.Operation != "archive" || cap.Legacy.Engine != "archive" {
		t.Fatalf("legacy %+v", cap.Legacy)
	}
	if len(cap.Inputs) != 1 || cap.Inputs[0].Role != "source" || cap.Inputs[0].Min != 1 || cap.Inputs[0].Max != 32 {
		t.Fatalf("inputs %+v", cap.Inputs)
	}
	if len(cap.Outputs) != 1 || cap.Outputs[0].Role != "primary" || cap.Outputs[0].Min != 1 || cap.Outputs[0].Max != 1 {
		t.Fatalf("outputs %+v", cap.Outputs)
	}
	if len(cap.Formats) != 1 || cap.Formats[0].From != "files" || cap.Formats[0].To != "zip" {
		t.Fatalf("formats %+v", cap.Formats)
	}
	schema := cap.ParameterSchema
	if schema.Type != "object" || schema.Additional == nil || *schema.Additional {
		t.Fatal("parameter schema")
	}
	if len(schema.Required) != 1 || schema.Required[0] != "paths" {
		t.Fatalf("required %+v", schema.Required)
	}
	paths := schema.Properties.Paths
	if paths.Type != "array" || paths.MinItems != 1 || paths.MaxItems != 32 || paths.Items.Type != "string" {
		t.Fatalf("paths %+v", paths)
	}
}
