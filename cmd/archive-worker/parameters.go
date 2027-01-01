package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/tileforge/octoconv-worker-archive/internal/zippack"
)

type extractionParameters struct {
	Phase                 string                    `json:"phase"`
	PairCapabilityID      string                    `json:"pair_capability_id"`
	PairCapabilityVersion int                       `json:"pair_capability_version"`
	PairEngine            string                    `json:"pair_engine"`
	Source                string                    `json:"source"`
	Target                string                    `json:"target"`
	Operation             string                    `json:"operation"`
	Opts                  map[string]jsontext.Value `json:"opts"`
	Entries               []struct {
		Name string `json:"name"`
	} `json:"entries"`
	Next *int `json:"next"`
}

type archiveParameters struct {
	names  []string
	unpack bool
}

func (a assignmentJSON) archiveParameters() (archiveParameters, bool) {
	// Count keys even when their values are null. The v2 decoder also rejects
	// duplicate keys and matches struct fields case-sensitively.
	var modes map[string]jsontext.Value
	if json.Unmarshal(a.Parameters, &modes) != nil || len(modes) != 1 {
		return archiveParameters{}, false
	}
	if raw, ok := modes["paths"]; ok {
		var names []string
		if json.Unmarshal(raw, &names) != nil || len(names) != len(a.Inputs) || zippack.Validate(names) != nil {
			return archiveParameters{}, false
		}
		return archiveParameters{names: names}, true
	}

	var ex extractionParameters
	if json.Unmarshal(modes["archive_extraction"], &ex, json.RejectUnknownMembers(true)) != nil {
		return archiveParameters{}, false
	}
	if ex.Phase != "unpack" || ex.Next == nil || *ex.Next != 0 || ex.Opts == nil ||
		ex.PairCapabilityID == "" || ex.PairCapabilityVersion < 1 || ex.PairEngine == "" ||
		ex.Source == "" || ex.Target == "" {
		return archiveParameters{}, false
	}
	switch ex.Operation {
	case "convert", "render", "sanitize", "storyboard":
	default:
		return archiveParameters{}, false
	}
	if len(a.Inputs) != 1 || a.Inputs[0].Format != "zip" || len(ex.Entries) != len(a.Outputs) {
		return archiveParameters{}, false
	}
	names := make([]string, len(ex.Entries))
	for i, entry := range ex.Entries {
		if a.Outputs[i].Format != ex.Source {
			return archiveParameters{}, false
		}
		names[i] = entry.Name
	}
	if zippack.Validate(names) != nil {
		return archiveParameters{}, false
	}
	return archiveParameters{names: names, unpack: true}, true
}
