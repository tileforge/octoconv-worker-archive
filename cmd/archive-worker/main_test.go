package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
	t.Run("manifest contract", func(t *testing.T) {
		assertArchiveManifest(t, raw)
	})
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
	type objectSchema struct {
		Type       string                     `json:"type"`
		Additional *bool                      `json:"additionalProperties"`
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	type arraySchema struct {
		Type     string          `json:"type"`
		MinItems int             `json:"minItems"`
		MaxItems int             `json:"maxItems"`
		Items    json.RawMessage `json:"items"`
	}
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
				objectSchema
				OneOf []objectSchema `json:"oneOf"`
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
	if len(cap.Outputs) != 1 || cap.Outputs[0].Role != "primary" || cap.Outputs[0].Min != 1 || cap.Outputs[0].Max != 32 {
		t.Fatalf("outputs %+v", cap.Outputs)
	}
	if len(cap.Formats) != 1 || cap.Formats[0].From != "files" || cap.Formats[0].To != "zip" {
		t.Fatalf("formats %+v", cap.Formats)
	}
	schema := cap.ParameterSchema
	if schema.Type != "object" || len(schema.OneOf) != 2 ||
		schema.Additional != nil || schema.Required != nil || schema.Properties != nil {
		t.Fatalf("parameter schema %+v", schema)
	}

	// Each branch requires its sole property and rejects all others, including
	// the property from the other branch.
	modes := make(map[string]json.RawMessage, 2)
	for _, branch := range schema.OneOf {
		if branch.Type != "object" || branch.Additional == nil || *branch.Additional ||
			len(branch.Required) != 1 || len(branch.Properties) != 1 {
			t.Fatalf("parameter branch %+v", branch)
		}
		key := branch.Required[0]
		property, ok := branch.Properties[key]
		if !ok || modes[key] != nil {
			t.Fatalf("invalid or duplicate parameter branch for %q", key)
		}
		modes[key] = property
	}

	var paths arraySchema
	if err := json.Unmarshal(modes["paths"], &paths); err != nil {
		t.Fatalf("paths schema: %v", err)
	}
	var pathItem struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(paths.Items, &pathItem); err != nil {
		t.Fatalf("path item schema: %v", err)
	}
	if paths.Type != "array" || paths.MinItems != 1 || paths.MaxItems != 32 || pathItem.Type != "string" {
		t.Fatalf("paths must contain 1–32 strings, got %+v with item type %q", paths, pathItem.Type)
	}

	var extraction objectSchema
	if err := json.Unmarshal(modes["archive_extraction"], &extraction); err != nil {
		t.Fatalf("archive_extraction schema: %v", err)
	}
	if extraction.Type != "object" || extraction.Additional == nil || *extraction.Additional {
		t.Fatalf("archive_extraction schema %+v", extraction)
	}
	for _, key := range []string{"phase", "pair_capability_id", "pair_capability_version", "pair_engine",
		"source", "target", "operation", "opts", "entries", "next"} {
		if !slices.Contains(extraction.Required, key) || extraction.Properties[key] == nil {
			t.Fatalf("archive_extraction must require %q", key)
		}
	}
	var phase struct {
		Const string `json:"const"`
	}
	if err := json.Unmarshal(extraction.Properties["phase"], &phase); err != nil || phase.Const != "unpack" {
		t.Fatalf("archive_extraction phase must be unpack, got %q (%v)", phase.Const, err)
	}
	var operation struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(extraction.Properties["operation"], &operation); err != nil {
		t.Fatalf("operation schema: %v", err)
	}
	slices.Sort(operation.Enum)
	if !slices.Equal(operation.Enum, []string{"convert", "render", "sanitize", "storyboard"}) {
		t.Fatalf("unexpected archive operations %v", operation.Enum)
	}
	var entries arraySchema
	if err := json.Unmarshal(extraction.Properties["entries"], &entries); err != nil {
		t.Fatalf("entries schema: %v", err)
	}
	var entry objectSchema
	if err := json.Unmarshal(entries.Items, &entry); err != nil {
		t.Fatalf("entry schema: %v", err)
	}
	var name struct {
		Type      string `json:"type"`
		MinLength int    `json:"minLength"`
	}
	if err := json.Unmarshal(entry.Properties["name"], &name); err != nil {
		t.Fatalf("entry name schema: %v", err)
	}
	if entries.Type != "array" || entries.MinItems != 1 || entries.MaxItems != 32 ||
		entry.Type != "object" || entry.Additional == nil || *entry.Additional ||
		len(entry.Required) != 1 || entry.Required[0] != "name" || len(entry.Properties) != 1 ||
		name.Type != "string" || name.MinLength != 1 {
		t.Fatalf("entries must contain 1–32 objects with a non-empty name, got %+v with item schema %+v", entries, entry)
	}
}
