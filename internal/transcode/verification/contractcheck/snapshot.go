package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

// snapshotItem represents one contract surface item extracted from a vendor
// snapshot (a property on a schema, an enum value, or a union/event tag).
type snapshotItem struct {
	Dialect    string
	Schema     string
	Field      string
	Kind       string // "property" | "enum"
	ShadowType []string
}

func (it snapshotItem) path() string {
	return it.Dialect + ":" + it.Schema + "." + it.Field
}

type snapshotMeta struct {
	Dialect string
	File    string
	Version string
	SHA256  string
	Items   []snapshotItem
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// loadGeminiDiscovery parses a Google Discovery v1beta JSON document.
func loadGeminiDiscovery(path string) (snapshotMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshotMeta{}, err
	}
	var doc struct {
		Revision string `json:"revision"`
		Schemas  map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Enum       []string                   `json:"enum"`
		} `json:"schemas"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return snapshotMeta{}, fmt.Errorf("parse gemini discovery %s: %w", path, err)
	}
	meta := snapshotMeta{
		Dialect: "gemini",
		File:    path,
		Version: doc.Revision,
		SHA256:  sha256Hex(data),
	}
	// Map Gemini Discovery schema names to the Go shadow struct names.
	mapping := []struct {
		schema  string
		structs []string
	}{
		{"GenerateContentRequest", []string{"GenerateContentRequest", "Request"}},
		{"GenerateContentResponse", []string{"GenerateContentResponse", "Response"}},
		{"Candidate", []string{"Candidate"}},
		{"Content", []string{"Content"}},
		{"Part", []string{"Part"}},
		{"FunctionResponse", []string{"FunctionResponse"}},
		{"FunctionCall", []string{"FunctionCall"}},
		{"GenerationConfig", []string{"GenerationConfig"}},
		{"ThinkingConfig", []string{"ThinkingConfig"}},
		{"Tool", []string{"Tool"}},
		{"FunctionDeclaration", []string{"FunctionDeclaration"}},
		{"ToolConfig", []string{"ToolConfig"}},
		{"UsageMetadata", []string{"UsageMetadata"}},
	}
	for _, m := range mapping {
		s, ok := doc.Schemas[m.schema]
		if !ok {
			continue
		}
		var props []string
		for k := range s.Properties {
			props = append(props, k)
		}
		slices.Sort(props)
		for _, prop := range props {
			meta.Items = append(meta.Items, snapshotItem{
				Dialect:    "gemini",
				Schema:     m.schema,
				Field:      prop,
				Kind:       "property",
				ShadowType: m.structs,
			})
		}
	}
	return meta, nil
}

// loadOpenAPISnapshot parses an OpenAPI 3.x JSON document (OpenAI Responses,
// Open Responses, or OpenAI Chat Completions).
func loadOpenAPISnapshot(dialect, path string, schemaMap map[string][]string) (snapshotMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshotMeta{}, err
	}
	var doc struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]json.RawMessage `json:"properties"`
				Enum       []string                   `json:"enum"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return snapshotMeta{}, fmt.Errorf("parse openapi %s: %w", path, err)
	}
	meta := snapshotMeta{
		Dialect: dialect,
		File:    path,
		Version: doc.Info.Version,
		SHA256:  sha256Hex(data),
	}
	var names []string
	for name := range schemaMap {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		s, ok := doc.Components.Schemas[name]
		if !ok {
			continue
		}
		var props []string
		for k := range s.Properties {
			props = append(props, k)
		}
		slices.Sort(props)
		for _, prop := range props {
			meta.Items = append(meta.Items, snapshotItem{
				Dialect:    dialect,
				Schema:     name,
				Field:      prop,
				Kind:       "property",
				ShadowType: schemaMap[name],
			})
		}
		for _, e := range s.Enum {
			meta.Items = append(meta.Items, snapshotItem{
				Dialect:    dialect,
				Schema:     name,
				Field:      e,
				Kind:       "enum",
				ShadowType: schemaMap[name],
			})
		}
	}
	return meta, nil
}

// loadAnthropicSnapshot parses a compact JSON contract snapshot for Anthropic
// Messages (derived from /api/messages/create + migration-2026-10-21).
func loadAnthropicSnapshot(path string) (snapshotMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshotMeta{}, err
	}
	var doc struct {
		Version string              `json:"version"`
		Schemas map[string][]string `json:"schemas"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return snapshotMeta{}, fmt.Errorf("parse anthropic snapshot %s: %w", path, err)
	}
	meta := snapshotMeta{
		Dialect: "anthropicmessages",
		File:    path,
		Version: doc.Version,
		SHA256:  sha256Hex(data),
	}
	structMap := map[string][]string{
		"Request":      {"Request"},
		"Response":     {"Response"},
		"ContentBlock": {"ContentBlock"},
		"Tool":         {"Tool"},
		"Usage":        {"Usage"},
	}
	var names []string
	for name := range doc.Schemas {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fields := slices.Clone(doc.Schemas[name])
		slices.Sort(fields)
		for _, f := range fields {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			meta.Items = append(meta.Items, snapshotItem{
				Dialect:    "anthropicmessages",
				Schema:     name,
				Field:      f,
				Kind:       "property",
				ShadowType: structMap[name],
			})
		}
	}
	return meta, nil
}
