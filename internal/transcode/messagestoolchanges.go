package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// messagesInlineTool keeps the decoded definition beside its source path.
// No content slice is filtered: reporting, validation and replay all retain
// the coordinates the client actually sent.
type messagesInlineTool struct {
	tool anthropicmessages.Tool
	path string
}

// validateMessagesToolChanges checks source-only relationships before losses
// can erase them. A provider-defined tool dropped by policy still owns its
// original name and cannot become an unrelated custom function later.
func validateMessagesToolChanges(envelope *anthropicmessages.Request) ([]messagesInlineTool, error) {
	type sourceTool struct {
		kind          string
		typeName      string
		firstTypeName string
		path          string
		declarations  int
	}
	registry := make(map[string]sourceTool)
	register := func(tool anthropicmessages.Tool, path string, initial bool) error {
		// An MCP toolset has server identity rather than a function name. It is
		// validated by its own wire arm and remains an unsupported inline form.
		if tool.Name == "" {
			return nil
		}
		kind := messagesToolKind(tool)
		typeName := tool.Type
		if tool.IsClientFunction() {
			typeName = "custom"
		}
		previous, exists := registry[tool.Name]
		if exists && previous.kind != kind {
			return &wire.DecodeError{
				Kind: wire.DecodeContradictoryUnion,
				Path: path + ".name",
				Message: fmt.Sprintf("tool %q has type %q but was declared as %q at %s (tool_name_conflict)",
					tool.Name, typeName, previous.firstTypeName, previous.path),
			}
		}
		if exists && !initial && previous.declarations > 1 {
			return &wire.DecodeError{
				Kind:    wire.DecodeContradictoryUnion,
				Path:    path + ".name",
				Message: fmt.Sprintf("inline definition of tool %q is ambiguous because tools[] declares that name more than once", tool.Name),
			}
		}
		count := 1
		firstTypeName := typeName
		if initial && exists {
			// Ordinary duplicate tools remain the upstream's decision, as on
			// the other request decoders. Only an inline replacement needs an
			// unambiguous earlier definition to supersede.
			count += previous.declarations
			// Keep the first declaration's identity: it is the origin a later
			// conflicting definition should cite, not the last duplicate.
			path = previous.path
			firstTypeName = previous.firstTypeName
		}
		registry[tool.Name] = sourceTool{
			kind:          kind,
			typeName:      typeName,
			firstTypeName: firstTypeName,
			path:          path,
			declarations:  count,
		}
		return nil
	}
	for i, tool := range envelope.Tools {
		if err := register(tool, fmt.Sprintf("tools[%d]", i), true); err != nil {
			return nil, err
		}
	}

	var inline []messagesInlineTool
	var checkContent func(AnthropicContent, string, bool, bool, bool) error
	checkContent = func(content AnthropicContent, path string, nested, changesAllowed, listingAllowed bool) error {
		for i, block := range content.ContentBlocks {
			blockPath := fmt.Sprintf("%s[%d]", path, i)
			switch block.Type {
			case AnthropicContentBlockTypeToolAddition, AnthropicContentBlockTypeToolRemoval:
				if !changesAllowed {
					return &wire.DecodeError{
						Kind:    wire.DecodeContradictoryUnion,
						Path:    blockPath,
						Message: "tool changes are allowed only as top-level content of a system message in messages[]",
					}
				}
				if block.Tool.Type == anthropicmessages.ToolChangeTypeReference {
					// Availability may be removed and restored without destroying
					// a declaration. A reference must nevertheless name a tool
					// declared at this position, never a future definition.
					if _, exists := registry[block.Tool.Name]; !exists {
						return &wire.DecodeError{
							Kind:    wire.DecodeMalformed,
							Path:    blockPath + ".tool.name",
							Message: fmt.Sprintf("tool %q is not declared at this position (tool_reference_unresolved)", block.Tool.Name),
						}
					}
					continue
				}
				if block.Tool.Type != anthropicmessages.ToolChangeTypeDefinition {
					// MCP members require provider server/tool-list context the
					// canonical request cannot represent. Their structurally valid
					// references remain the explicit tool-change loss decision;
					// do not invent member resolution from a bare server name.
					continue
				}
				var tool anthropicmessages.Tool
				if err := wire.Decode(block.Tool.Definition, &tool); err != nil {
					return fmt.Errorf("%s.tool.definition: %w", blockPath, err)
				}
				if block.CacheControl != nil && tool.CacheControl != nil {
					return &wire.DecodeError{
						Kind:    wire.DecodeContradictoryUnion,
						Path:    blockPath + ".cache_control",
						Message: "cache_control may be set on the tool_addition block or its definition, never both",
					}
				}
				if tool.DeferLoading != nil && *tool.DeferLoading && tool.CacheControl != nil {
					return &wire.DecodeError{
						Kind:    wire.DecodeContradictoryUnion,
						Path:    blockPath + ".tool.definition.cache_control",
						Message: "a deferred tool definition cannot carry cache_control",
					}
				}
				if err := register(tool, blockPath+".tool.definition", false); err != nil {
					return err
				}
				inline = append(inline, messagesInlineTool{tool: tool, path: blockPath})

			case AnthropicContentBlockTypeToolReference:
				if !nested {
					return &wire.DecodeError{
						Kind:    wire.DecodeContradictoryUnion,
						Path:    blockPath,
						Message: "a tool reference may be sent only as tool_result content",
					}
				}

			case AnthropicContentBlockTypeMCPToolListing:
				if !listingAllowed {
					return &wire.DecodeError{
						Kind:    wire.DecodeContradictoryUnion,
						Path:    blockPath,
						Message: "an MCP tool listing may be replayed only as top-level assistant message content",
					}
				}
			}
			if block.Content != nil {
				if err := checkContent(*block.Content, blockPath+".content", true, false, false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if envelope.System != nil {
		if err := envelope.System.Validate(); err != nil {
			return nil, fmt.Errorf("messages system: %w", err)
		}
		if err := checkContent(*envelope.System, "system", false, false, false); err != nil {
			return nil, err
		}
	}
	for i, message := range envelope.Messages {
		if err := message.Validate(); err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		if err := checkContent(message.Content, fmt.Sprintf("messages[%d].content", i), false,
			message.Role == AnthropicMessageRoleSystem, message.Role == AnthropicMessageRoleAssistant); err != nil {
			return nil, err
		}
	}
	if err := validateToolChangePlacement(envelope.Messages); err != nil {
		return nil, err
	}
	return inline, nil
}

// messagesToolKind distinguishes tool families before any approved drop. The
// official tool directory versions provider-defined tools with _YYYYMMDD; changing
// that date within a known family is a version update, not a different kind.
// Unknown discriminants remain exact, and no predefined kind aliases a function.
func messagesToolKind(tool anthropicmessages.Tool) string {
	if tool.IsClientFunction() {
		return "client:custom"
	}
	kind := tool.Type
	if split := strings.LastIndexByte(kind, '_'); split >= 0 && len(kind)-split-1 == 8 {
		version := kind[split+1:]
		dated := true
		for _, digit := range version {
			if digit < '0' || digit > '9' {
				dated = false
				break
			}
		}
		if dated {
			switch kind[:split] {
			case "advisor", "bash", "code_execution", "computer", "memory",
				"text_editor", "tool_search_tool_bm25", "tool_search_tool_regex", "web_fetch", "web_search":
				kind = kind[:split]
			}
		}
	}
	return "provider:" + kind
}

// validateToolChangePlacement applies the inline-tools boundary contract to a
// consecutive group of system messages containing a change. Text-only system
// groups keep the decoder's existing placement support.
func validateToolChangePlacement(messages []anthropicmessages.Message) error {
	for i := 0; i < len(messages); {
		if messages[i].Role != AnthropicMessageRoleSystem {
			i++
			continue
		}
		start := i
		changePath := ""
		for i < len(messages) && messages[i].Role == AnthropicMessageRoleSystem {
			for j, block := range messages[i].Content.ContentBlocks {
				if changePath == "" && (block.Type == AnthropicContentBlockTypeToolAddition || block.Type == AnthropicContentBlockTypeToolRemoval) {
					changePath = fmt.Sprintf("messages[%d].content[%d]", i, j)
				}
			}
			i++
		}
		if changePath == "" {
			continue
		}
		// The general system-message contract also permits a paused assistant
		// turn ending in a server-tool result, but the tool-change beta
		// explicitly excludes that boundary: only text can be appended there.
		if start == 0 || messages[start-1].Role != AnthropicMessageRoleUser {
			return &wire.DecodeError{
				Kind:    wire.DecodeContradictoryUnion,
				Path:    changePath,
				Message: "a tool-change system group must follow a user message; only text system messages may follow a paused assistant server-tool result",
			}
		}
		if i < len(messages) && messages[i].Role != AnthropicMessageRoleAssistant {
			return &wire.DecodeError{
				Kind:    wire.DecodeContradictoryUnion,
				Path:    changePath,
				Message: "a tool-change system group must precede an assistant message or end the conversation",
			}
		}
	}
	return nil
}

// normalizeMessagesTools uses one conversion path for declared and inline
// functions. A name index bounds replacement work linearly in the tool count.
func normalizeMessagesTools(declared []anthropicmessages.Tool, inline []messagesInlineTool, policy LossPolicy, result *DecodeResult) error {
	indices := make(map[string]int)
	for i, tool := range declared {
		if !tool.IsClientFunction() {
			if err := result.Report.Lose(policy, FeatureAnthropicServerTools, fmt.Sprintf("tools[%d]", i),
				fmt.Sprintf("the %q provider-defined tool has no portable function schema", tool.Type)); err != nil {
				return err
			}
			continue
		}
		canonical, err := canonicalMessagesFunctionTool(tool)
		if err != nil {
			return fmt.Errorf("messages tools[%d]: %w", i, err)
		}
		indices[tool.Name] = len(result.Request.Tools)
		result.Request.Tools = append(result.Request.Tools, canonical)
	}
	for _, definition := range inline {
		if !definition.tool.IsClientFunction() {
			return &UnrepresentableError{
				Protocol: "messages",
				Path:     definition.path + ".tool.definition",
				Detail:   fmt.Sprintf("the %q provider-defined tool definition has no portable function schema", definition.tool.Type),
			}
		}
		canonical, err := canonicalMessagesFunctionTool(definition.tool)
		if err != nil {
			return fmt.Errorf("%s.tool.definition: %w", definition.path, err)
		}
		detail := fmt.Sprintf("tool %q defined mid-conversation is offered for the whole request (the target has one global tool list, so the availability point cannot be expressed)", canonical.Name)
		previous, exists := indices[canonical.Name]
		redefined := false
		if exists {
			same, err := sameMessagesFunctionDefinition(result.Request.Tools[previous], canonical)
			if err != nil {
				return fmt.Errorf("%s.tool.definition.input_schema: %w", definition.path, err)
			}
			if same {
				detail = fmt.Sprintf("tool %q repeats the earlier function definition; it remains offered for the whole request (the target cannot express an inline availability point)", canonical.Name)
			} else {
				detail = fmt.Sprintf("tool %q is redefined mid-conversation; the newest definition serves the whole request, including turns authored against the earlier definition (the target cannot express an inline availability point)", canonical.Name)
				redefined = true
			}
		}
		if redefined {
			// A genuine supersession loses the historical meaning of the
			// earlier definition (turns authored against it are reinterpreted
			// under the newest schema), so it is a policy-gated loss, not just
			// a Note: a strict policy must be able to refuse it.
			if err := result.Report.Lose(
				policy,
				FeatureAnthropicToolChanges,
				definition.path+".tool.definition",
				"the redefined tool replaces the earlier definition for the whole request, so turns authored against the earlier definition lose their original interpretation",
			); err != nil {
				return err
			}
		}
		// The runtime logger deduplicates feature/path pairs. One combined
		// decision must describe both hoisting and any actual supersession.
		if err := result.Report.Note(FeatureAnthropicToolChanges, definition.path, detail); err != nil {
			return err
		}
		if exists {
			result.Request.Tools[previous] = canonical
		} else {
			indices[canonical.Name] = len(result.Request.Tools)
			result.Request.Tools = append(result.Request.Tools, canonical)
		}
	}
	return nil
}

func canonicalMessagesFunctionTool(tool anthropicmessages.Tool) (CanonicalTool, error) {
	if err := tool.Validate(); err != nil {
		return CanonicalTool{}, err
	}
	if _, err := decodeJSONObject(string(tool.InputSchema)); err != nil {
		return CanonicalTool{}, fmt.Errorf("input_schema: %w", err)
	}
	description := ""
	if tool.Description != nil {
		description = *tool.Description
	}
	return CanonicalTool{Name: tool.Name, Description: description, JSONSchema: tool.InputSchema}, nil
}

// sameMessagesFunctionDefinition ignores JSON object ordering, whitespace and
// numeric lexemes when recognizing a repeated definition: 1, 1.0 and 1e0 are
// the same schema number. UseNumber preserves each token so a large integer
// never collapses through float64; equalJSONValues compares tokens by exact
// value with bounded work (no unbounded big-integer expansion of a
// client-supplied exponent).
func sameMessagesFunctionDefinition(a, b CanonicalTool) (bool, error) {
	if a.Name != b.Name || a.Description != b.Description {
		return false, nil
	}
	if bytes.Equal(a.JSONSchema, b.JSONSchema) {
		return true, nil
	}
	// encoding/json replaces unpaired UTF-16 surrogates and invalid UTF-8
	// with U+FFFD. The raw schema sent upstream retains its original bytes,
	// so equality of that lossy decoded view cannot establish an unchanged
	// definition. Identical raw schemas already matched above; otherwise
	// conservatively require the redefinition decision.
	if !jsonStringsDecodeLosslessly(a.JSONSchema) || !jsonStringsDecodeLosslessly(b.JSONSchema) {
		return false, nil
	}
	var values [2]any
	for i, schema := range []json.RawMessage{a.JSONSchema, b.JSONSchema} {
		decoder := json.NewDecoder(bytes.NewReader(schema))
		decoder.UseNumber()
		if err := decoder.Decode(&values[i]); err != nil {
			return false, err
		}
	}
	return equalJSONValues(values[0], values[1]), nil
}

// A message containing only these blocks carries provider tool state rather
// than conversation content. Its hoisting or loss decisions account for the
// state; no empty text turn is manufactured when the state disappears.
func carriesOnlyToolState(blocks []anthropicmessages.ContentBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		switch block.Type {
		case AnthropicContentBlockTypeToolAddition, AnthropicContentBlockTypeToolRemoval, AnthropicContentBlockTypeMCPToolListing:
		default:
			return false
		}
	}
	return true
}
