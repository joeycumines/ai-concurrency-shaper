package anthropicmessages

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// ToolChangeType is the discriminant of a tool-change block's `tool` payload.
type ToolChangeType string

// ToolChangeType values: the reference arms name a tool declared in the
// request's tools array, and tool_definition (tool_addition only, under the
// inline-tools beta) carries a full tools entry instead.
const (
	ToolChangeTypeReference           ToolChangeType = "tool_reference"
	ToolChangeTypeMCPReference        ToolChangeType = "mcp_tool_reference"
	ToolChangeTypeMCPToolsetReference ToolChangeType = "mcp_toolset_reference"
	ToolChangeTypeDefinition          ToolChangeType = "tool_definition"
)

// ToolChange is the `tool` payload of a tool_addition or tool_removal block.
// The reference arms name a tool the request already declared, so the arm's
// own fields are strict: an unknown field, a missing name, or a member from
// another arm is a malformed block rather than a silently discarded field.
type ToolChange struct {
	Type ToolChangeType
	// Name names the tool for tool_reference, and the member tool for
	// mcp_tool_reference.
	Name string
	// ServerName names the MCP server for mcp_tool_reference and
	// mcp_toolset_reference.
	ServerName string
	// Definition is the raw tools entry carried by tool_definition: a custom
	// tool, an Anthropic-defined client/server tool, or an mcp_toolset. It is
	// preserved byte-exact so the caller can decode it against whichever
	// tool schema it needs, never a generic envelope.
	Definition json.RawMessage
}

// UnmarshalJSON decodes the arm the discriminant names, rejecting both an
// unknown arm and a member that belongs to a different one.
func (t *ToolChange) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type ToolChangeType `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return err
	}
	var change ToolChange
	switch probe.Type {
	case ToolChangeTypeReference:
		var shadow struct {
			Type ToolChangeType `json:"type"`
			Name string         `json:"name"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("tool_reference: %w", err)
		}
		change.Type = shadow.Type
		change.Name = shadow.Name

	case ToolChangeTypeMCPReference:
		var shadow struct {
			Type       ToolChangeType `json:"type"`
			ServerName string         `json:"server_name"`
			Name       string         `json:"name"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("mcp_tool_reference: %w", err)
		}
		change.Type = shadow.Type
		change.ServerName = shadow.ServerName
		change.Name = shadow.Name

	case ToolChangeTypeMCPToolsetReference:
		var shadow struct {
			Type       ToolChangeType `json:"type"`
			ServerName string         `json:"server_name"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("mcp_toolset_reference: %w", err)
		}
		change.Type = shadow.Type
		change.ServerName = shadow.ServerName

	case ToolChangeTypeDefinition:
		var shadow struct {
			Type       ToolChangeType  `json:"type"`
			Definition json.RawMessage `json:"definition"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("tool_definition: %w", err)
		}
		change.Type = shadow.Type
		change.Definition = shadow.Definition

	default:
		return fmt.Errorf("unknown tool change type %q", probe.Type)
	}
	*t = change
	return t.Validate()
}

// MarshalJSON emits the arm's own fields. Validate first so a hand-built
// value cannot silently discard fields belonging to another arm.
func (t ToolChange) MarshalJSON() ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	switch t.Type {
	case ToolChangeTypeReference:
		return json.Marshal(struct {
			Type ToolChangeType `json:"type"`
			Name string         `json:"name"`
		}{t.Type, t.Name})
	case ToolChangeTypeMCPReference:
		return json.Marshal(struct {
			Type       ToolChangeType `json:"type"`
			ServerName string         `json:"server_name"`
			Name       string         `json:"name"`
		}{t.Type, t.ServerName, t.Name})
	case ToolChangeTypeMCPToolsetReference:
		return json.Marshal(struct {
			Type       ToolChangeType `json:"type"`
			ServerName string         `json:"server_name"`
		}{t.Type, t.ServerName})
	case ToolChangeTypeDefinition:
		return json.Marshal(struct {
			Type       ToolChangeType  `json:"type"`
			Definition json.RawMessage `json:"definition"`
		}{t.Type, t.Definition})
	default:
		return nil, fmt.Errorf("unknown tool change type %q", t.Type)
	}
}

// Validate checks the arm's required members and that a definition is exactly
// one JSON object. A reference arm requires the name it references, because a
// nameless reference can never resolve.
func (t ToolChange) Validate() error {
	switch t.Type {
	case ToolChangeTypeReference:
		if t.ServerName != "" || t.Definition != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "tool_reference cannot carry server_name or definition"}
		}
		if t.Name == "" {
			return errors.New("tool_reference has no name")
		}
	case ToolChangeTypeMCPReference:
		if t.Definition != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "mcp_tool_reference cannot carry definition"}
		}
		if t.ServerName == "" || t.Name == "" {
			return errors.New("mcp_tool_reference requires server_name and name")
		}
	case ToolChangeTypeMCPToolsetReference:
		if t.Name != "" || t.Definition != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "mcp_toolset_reference cannot carry name or definition"}
		}
		if t.ServerName == "" {
			return errors.New("mcp_toolset_reference has no server_name")
		}
	case ToolChangeTypeDefinition:
		if t.Name != "" || t.ServerName != "" {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "tool_definition cannot carry name or server_name outside definition"}
		}
		if err := validateJSONObject(t.Definition); err != nil {
			return fmt.Errorf("tool_definition: %w", err)
		}
	default:
		return fmt.Errorf("unknown tool change type %q", t.Type)
	}
	return nil
}

// validateJSONObject requires raw to be exactly one JSON object.
func validateJSONObject(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("value is empty")
	}
	if trimmed[0] != '{' {
		return errors.New("value is not a JSON object")
	}
	var probe map[string]json.RawMessage
	if err := wire.Decode(trimmed, &probe); err != nil {
		return err
	}
	return nil
}

// validateMCPToolListing checks the listing's content without replacing its
// raw bytes. The response and replay request share the same three tool fields;
// description may be null in the replay request.
func validateMCPToolListing(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("tools is empty")
	}
	if trimmed[0] != '[' {
		return errors.New("tools is not a JSON array")
	}
	var tools []struct {
		Name        string          `json:"name"`
		InputSchema json.RawMessage `json:"input_schema"`
		Description *string         `json:"description,omitempty"`
	}
	// A tool listing is provider state, not client-authored conversation
	// content: the convert layer drops it on both the response and replay
	// paths. The modeled fields are checked below (name, input_schema), and
	// DecodeTolerant still rejects duplicate keys, illegal nulls, malformed
	// syntax and type-corrupt modeled fields. Only unmodeled provider
	// extensions are skipped, so they cannot fail an exchange whose listing
	// carries nothing client-visible.
	if err := wire.DecodeTolerant(trimmed, &tools); err != nil {
		return err
	}
	for i, tool := range tools {
		if tool.Name == "" {
			return fmt.Errorf("tools[%d] has no name", i)
		}
		if err := validateJSONObject(tool.InputSchema); err != nil {
			return fmt.Errorf("tools[%d].input_schema: %w", i, err)
		}
	}
	return nil
}
