package main

import (
	"encoding/json"
	"fmt"
	"sort"
)

// toolSpec is one function tool as the current request declared it.
type toolSpec struct {
	Name       string
	Parameters json.RawMessage
}

// toolSchema is the JSON-schema subset the simulator understands when
// building a scripted tool call's arguments.
type toolSchema struct {
	Type       string                     `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
}

// selectTool picks the first candidate the request actually offers and builds
// its arguments from the declared schema. A candidate miss or an unfilled
// required property is a script error the request reports as HTTP 500 with a
// diagnostic naming the offered tools and their schemas.
func selectTool(spec *toolSelect, offered []toolSpec) (string, map[string]any, error) {
	if len(spec.Candidates) == 0 {
		return "", nil, fmt.Errorf("toolSelect has no candidates")
	}
	for _, candidate := range spec.Candidates {
		for _, tool := range offered {
			if tool.Name != candidate {
				continue
			}
			args, err := buildToolArgs(tool, spec.Args)
			if err != nil {
				return "", nil, err
			}
			return candidate, args, nil
		}
	}
	return "", nil, fmt.Errorf("no candidate tool is offered by the request (candidates %v, offered %v)", spec.Candidates, toolNames(offered))
}

func toolNames(offered []toolSpec) []string {
	names := make([]string, 0, len(offered))
	for _, tool := range offered {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func buildToolArgs(tool toolSpec, scripted map[string]any) (map[string]any, error) {
	var schema toolSchema
	if len(tool.Parameters) > 0 {
		if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
			return nil, fmt.Errorf("tool %q declares an undecodable parameter schema: %v", tool.Name, err)
		}
	}
	out := make(map[string]any, len(scripted))
	for _, property := range schema.Required {
		value, ok := scripted[property]
		if !ok {
			return nil, fmt.Errorf("tool %q requires property %q but the script supplies no value (schema %s)", tool.Name, property, string(tool.Parameters))
		}
		out[property] = value
	}
	for property, value := range scripted {
		if _, done := out[property]; done {
			continue
		}
		if _, declared := schema.Properties[property]; declared {
			out[property] = value
		}
	}
	return out, nil
}
