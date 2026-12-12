// Package spec embeds the pinned IRI Facility API v2 OpenAPI document.
package spec

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// SourceRepository and SourceCommit identify where all_spec_v2.yaml came from.
const (
	SourceRepository = "https://github.com/doe-iri/iri-facility-api-docs"
	SourceCommit     = "dd6be3096c3125c06ea7b41bd81bebc16859a0ed"
	SourcePath       = "specification-v2/openapi/all_spec_v2.yaml"
)

//go:embed all_spec_v2.yaml
var raw []byte

// YAML returns the pinned document exactly as published.
func YAML() []byte { return raw }

var (
	jsonOnce sync.Once
	jsonDoc  []byte
	jsonErr  error
)

// JSON returns the pinned document converted to JSON.
func JSON() ([]byte, error) {
	jsonOnce.Do(func() {
		var doc any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			jsonErr = fmt.Errorf("parse embedded spec: %w", err)
			return
		}
		norm, err := normalize(doc)
		if err != nil {
			jsonErr = err
			return
		}
		jsonDoc, jsonErr = json.Marshal(norm)
	})
	return jsonDoc, jsonErr
}

// Document returns a fresh copy of the pinned document as JSON values
// (map[string]any, []any, string, float64, bool, nil). Callers may modify it.
func Document() (map[string]any, error) {
	b, err := JSON()
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// normalize turns YAML-decoded values into values encoding/json accepts:
// every mapping key becomes a string and timestamps become RFC 3339 text.
func normalize(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			n, err := normalize(val)
			if err != nil {
				return nil, err
			}
			out[k] = n
		}
		return out, nil
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			n, err := normalize(val)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(k)] = n
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			n, err := normalize(val)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
		return out, nil
	case time.Time:
		return t.Format(time.RFC3339Nano), nil
	default:
		return v, nil
	}
}
