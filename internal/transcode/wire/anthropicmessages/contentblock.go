package anthropicmessages

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// ContentBlockType is the type of an Anthropic content block.
type ContentBlockType string

// ContentBlockType values.
const (
	ContentBlockTypeText             ContentBlockType = "text"
	ContentBlockTypeImage            ContentBlockType = "image"
	ContentBlockTypeDocument         ContentBlockType = "document"
	ContentBlockTypeToolUse          ContentBlockType = "tool_use"
	ContentBlockTypeToolResult       ContentBlockType = "tool_result"
	ContentBlockTypeThinking         ContentBlockType = "thinking"
	ContentBlockTypeRedactedThinking ContentBlockType = "redacted_thinking"
	// ContentBlockTypeCompaction is a server-side compaction block: a
	// CONTENT block in an upstream response, whose sealed payload a later
	// turn replays.
	ContentBlockTypeCompaction ContentBlockType = "compaction"
	// Server-side content the transcoder admits on the wire but never
	// forwards: the convert layer drops or rejects these under the
	// anthropic_server_tools loss key (a chat upstream executes no server
	// tools). mcp_tool_use / mcp_tool_result are client-side tools that
	// map 1:1 onto tool_use / tool_result; the remaining spellings are
	// server-executed or server references with no chat expression.
	ContentBlockTypeServerToolUse       ContentBlockType = "server_tool_use"
	ContentBlockTypeWebSearchToolResult ContentBlockType = "web_search_tool_result"
	ContentBlockTypeMCPToolUse          ContentBlockType = "mcp_tool_use"
	ContentBlockTypeMCPToolResult       ContentBlockType = "mcp_tool_result"
	ContentBlockTypeCodeExecution       ContentBlockType = "code_execution"
	ContentBlockTypeCodeExecutionResult ContentBlockType = "code_execution_tool_result"
	ContentBlockTypeContainerUpload     ContentBlockType = "container_upload"

	// Mid-conversation tool-change blocks (inline-tools-2026-09-15 /
	// mid-conversation-tool-changes-2026-07-01). They are content blocks in
	// the content array of a role:"system" message and change which tools the
	// model is offered from that point in the conversation onward, without
	// editing the tools array (so the cached prefix survives).
	ContentBlockTypeToolAddition ContentBlockType = "tool_addition"
	ContentBlockTypeToolRemoval  ContentBlockType = "tool_removal"
	// ContentBlockTypeMCPToolListing is a RESPONSE block (mcp-client-2026-09-15)
	// recording a server's fetched tool list, which pins that list when the
	// client sends the message back unchanged.
	ContentBlockTypeMCPToolListing ContentBlockType = "mcp_tool_listing"
	// ContentBlockTypeToolReference is a tool_result content block by which a
	// client-side tool search loads a deferred tool definition.
	ContentBlockTypeToolReference ContentBlockType = "tool_reference"
)

// ContentBlock is one content block of an Anthropic message.
type ContentBlock struct {
	Type      ContentBlockType `json:"type"`
	Text      *string          `json:"text,omitempty"`
	Thinking  *string          `json:"thinking,omitempty"`
	Signature *string          `json:"signature,omitempty"`
	Data      *string          `json:"data,omitempty"` // redacted_thinking payload

	ToolUseID *string         `json:"tool_use_id,omitempty"`
	ID        *string         `json:"id,omitempty"`
	Name      *string         `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Content   *Content        `json:"content,omitempty"`
	IsError   *bool           `json:"is_error,omitempty"`
	Source    *Source         `json:"source,omitempty"`

	// Citations on text blocks:
	Citations []TextCitation `json:"citations,omitempty"`

	// CacheControl is the Anthropic prompt-cache marker (e.g.
	// {"type":"ephemeral"}) real clients (Claude Code) attach to text,
	// image, tool_use, and tool_result blocks. It is a caching performance
	// hint with no semantic content; chat upstreams cache automatically,
	// so it is accepted on the wire and not forwarded — the decode path
	// reports the drop observably (one deduped anthropic_controls note per
	// exchange).
	CacheControl any `json:"cache_control,omitempty"`

	// CompactionContent is the raw content member of a compaction block
	// (string or null), preserved exactly. It cannot share the tool_result
	// content field, so it is decoded per arm and marshaled explicitly.
	CompactionContent json.RawMessage `json:"-"`
	// EncryptedContent is the sealed payload of a compaction block.
	EncryptedContent *string `json:"encrypted_content,omitempty"`

	// ServerContent carries the raw JSON of an admitted-but-unforwardable
	// server-side block (server_tool_use, web_search_tool_result,
	// code_execution results, container_upload). The convert layer decides
	// its fate under the anthropic_server_tools loss key; the wire layer
	// never interprets it.
	ServerContent json.RawMessage `json:"-"`

	// ServerName is the MCP server that owns a mcp_tool_use block. The
	// contract requires it on every such block; it is decoded so a real
	// replayed conversation decodes instead of failing as unknown field.
	ServerName *string `json:"server_name,omitempty"`
	// MCPServerName is the server identified by an mcp_tool_listing. Its wire
	// spelling differs from an mcp_tool_use's server_name and must remain
	// distinct when a listing is marshaled for replay.
	MCPServerName *string `json:"mcp_server_name,omitempty"`

	// Tool is the `tool` payload of a tool_addition / tool_removal block, and
	// ToolChange is the discriminator of that payload (nil on every other
	// block type). ServerName is not reused for it: an MCP server named by a
	// tool-change reference is a different semantic from the server that owns
	// an mcp_tool_use, and conflating them would let one overwrite the other.
	Tool *ToolChange `json:"tool,omitempty"`

	// Caller names what invoked a tool_use: the model directly, or code running
	// in a server container.
	Caller *ToolCaller `json:"caller,omitempty"`

	// ToolName is the tool a tool_reference block loads.
	ToolName *string `json:"tool_name,omitempty"`

	// Tools is the fetched tool list of a response-side mcp_tool_listing
	// block, preserved as its raw JSON array so the client can be handed back
	// exactly what the server recorded.
	Tools json.RawMessage `json:"tools,omitempty"`
}

// ToolCaller is the caller of a tool_use block.
type ToolCaller struct {
	Type   string  `json:"type"`
	ToolID *string `json:"tool_id,omitempty"` // the server tool use that ran the code
}

// ToolCallerDirect is the model itself.
const ToolCallerDirect = "direct"

// Validate checks the caller union.
func (c ToolCaller) Validate() error {
	switch {
	case c.Type == ToolCallerDirect:
		if c.ToolID != nil {
			return errors.New("a direct tool_use caller has no tool_id")
		}
	case strings.HasPrefix(c.Type, "code_execution_"):
		if c.ToolID == nil || *c.ToolID == "" {
			return fmt.Errorf("tool_use caller %q has no tool_id", c.Type)
		}
	default:
		return fmt.Errorf("unknown tool_use caller type %q", c.Type)
	}
	return nil
}

// UnmarshalJSON decodes the tagged union per-arm: each type admits exactly
// its own fields with DisallowUnknownFields, so a block carrying another
// arm's fields is rejected at decode instead of having those fields silently
// discarded. The public struct keeps its broad shape for rendering; a
// decode-accepted block always validates. The type probe is a lenient
// unmarshal — the arm decode applies the strictness.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type ContentBlockType `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return err
	}

	var block ContentBlock
	switch probe.Type {
	case ContentBlockTypeText:
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			Text         *string          `json:"text"`
			Citations    []TextCitation   `json:"citations,omitempty"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("text block: %w", err)
		}
		block.Type = shadow.Type
		block.Text = shadow.Text
		block.Citations = shadow.Citations
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeImage, ContentBlockTypeDocument:
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			Source       *Source          `json:"source"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("%s block: %w", probe.Type, err)
		}
		block.Type = shadow.Type
		block.Source = shadow.Source
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeCompaction:
		var shadow struct {
			Type             ContentBlockType `json:"type"`
			Content          json.RawMessage  `json:"content"`
			EncryptedContent *string          `json:"encrypted_content,omitempty"`
			Signature        *string          `json:"signature,omitempty"`
			CacheControl     any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("compaction block: %w", err)
		}
		trimmed := bytes.TrimSpace(shadow.Content)
		if len(trimmed) != 0 && trimmed[0] != '"' && !bytes.Equal(trimmed, []byte("null")) {
			return fmt.Errorf("compaction block: content must be a string or null")
		}
		block.Type = shadow.Type
		block.CompactionContent = shadow.Content
		block.EncryptedContent = shadow.EncryptedContent
		block.Signature = shadow.Signature
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeToolUse:
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			ID           *string          `json:"id"`
			Name         *string          `json:"name"`
			Input        json.RawMessage  `json:"input"`
			CacheControl any              `json:"cache_control,omitempty"`
			Caller       *ToolCaller      `json:"caller,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("tool_use block: %w", err)
		}
		block.Type = shadow.Type
		block.ID = shadow.ID
		block.Name = shadow.Name
		block.Input = shadow.Input
		block.CacheControl = shadow.CacheControl
		block.Caller = shadow.Caller

	case ContentBlockTypeToolResult:
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			ToolUseID    *string          `json:"tool_use_id"`
			Content      *Content         `json:"content"`
			IsError      *bool            `json:"is_error"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("tool_result block: %w", err)
		}
		block.Type = shadow.Type
		block.ToolUseID = shadow.ToolUseID
		block.Content = shadow.Content
		block.IsError = shadow.IsError
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeThinking:
		// cache_control is intentionally NOT admitted on this arm (and the
		// redacted_thinking arm below), unlike text/image/document/tool_use/
		// tool_result: the official prompt-caching contract states "Thinking
		// blocks cannot be cached directly with cache_control" (Anthropic,
		// Build with Claude → Prompt caching, "What cannot be cached"), so a
		// block carrying it is a contract violation on the client side and
		// the typed unknown-field rejection below is the correct strict-side
		// behavior — pinned by TestThinkingBlockCacheControlRejected and
		// verified against the vendor's prompt-caching documentation.
		var shadow struct {
			Type      ContentBlockType `json:"type"`
			Thinking  *string          `json:"thinking"`
			Signature *string          `json:"signature"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("thinking block: %w", err)
		}
		block.Type = shadow.Type
		block.Thinking = shadow.Thinking
		block.Signature = shadow.Signature

	case ContentBlockTypeRedactedThinking:
		// Same contract exclusion as the thinking arm above:
		// thinking-family blocks are never directly cacheable, so
		// cache_control is rejected here too.
		var shadow struct {
			Type ContentBlockType `json:"type"`
			Data *string          `json:"data"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("redacted_thinking block: %w", err)
		}
		block.Type = shadow.Type
		block.Data = shadow.Data

	case ContentBlockTypeServerToolUse,
		ContentBlockTypeWebSearchToolResult,
		ContentBlockTypeCodeExecution,
		ContentBlockTypeCodeExecutionResult,
		ContentBlockTypeContainerUpload:
		// Server-executed content (or a server-side reference, for
		// container_upload) a chat upstream cannot express. Admit the
		// block with its raw bytes preserved; the convert layer drops or
		// rejects it under the anthropic_server_tools loss key. The
		// envelope shape is deliberately minimal (type only): server
		// spellings vary by tool (id/name/input on server_tool_use,
		// tool_use_id/content on results, file references on uploads),
		// and any per-arm field modeling would only widen the surface
		// that must stay unforwarded. wire.DecodeTolerant skips the
		// unmodeled fields instead of rejecting them.
		var shadow struct {
			Type ContentBlockType `json:"type"`
		}
		if err := wire.DecodeTolerant(data, &shadow); err != nil {
			return fmt.Errorf("%s block: %w", probe.Type, err)
		}
		block.Type = shadow.Type
		block.ServerContent = append(block.ServerContent[:0], data...)

	case ContentBlockTypeMCPToolUse:
		// MCP tools are client-side tools under a server spelling: decode
		// exactly the tool_use fields so the convert layer can map 1:1.
		//
		// server_name is REQUIRED by the contract on every mcp_tool_use and
		// names the MCP server that owns the tool. It is decoded and kept on
		// the block: omitting it from this STRICT shadow made the only shape
		// that occurs on the wire an unknown-field error, failing any
		// replayed conversation that contained a real mcp_tool_use.
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			ID           *string          `json:"id"`
			ServerName   *string          `json:"server_name"`
			Name         *string          `json:"name"`
			Input        json.RawMessage  `json:"input"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("mcp_tool_use block: %w", err)
		}
		block.Type = shadow.Type
		block.ID = shadow.ID
		block.ServerName = shadow.ServerName
		block.Name = shadow.Name
		block.Input = shadow.Input
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeMCPToolResult:
		// Same as above, mirroring the tool_result fields.
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			ToolUseID    *string          `json:"tool_use_id"`
			Content      *Content         `json:"content"`
			IsError      *bool            `json:"is_error"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("mcp_tool_result block: %w", err)
		}
		block.Type = shadow.Type
		block.ToolUseID = shadow.ToolUseID
		block.Content = shadow.Content
		block.IsError = shadow.IsError
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeToolAddition, ContentBlockTypeToolRemoval:
		// The mid-conversation tool-change blocks. `tool` is a discriminated
		// payload whose arms the ToolChange decoder validates strictly, so an
		// unknown arm or a member from another arm is malformed rather than a
		// silently dropped field. cache_control is admitted on the BLOCK (the
		// contract allows it on the block or in the definition, never both);
		// the convert layer decides whether it can be honoured.
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			Tool         *ToolChange      `json:"tool"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("%s block: %w", probe.Type, err)
		}
		block.Type = shadow.Type
		block.Tool = shadow.Tool
		block.CacheControl = shadow.CacheControl

	case ContentBlockTypeMCPToolListing:
		// Response-side: the server's fetched tool list, pinned by sending the
		// message back unchanged. mcp_server_name is required so the listing
		// can be attributed to its server.
		var shadow struct {
			Type          ContentBlockType `json:"type"`
			MCPServerName *string          `json:"mcp_server_name"`
			Tools         json.RawMessage  `json:"tools"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("mcp_tool_listing block: %w", err)
		}
		block.Type = shadow.Type
		block.MCPServerName = shadow.MCPServerName
		block.Tools = shadow.Tools

	case ContentBlockTypeToolReference:
		var shadow struct {
			Type         ContentBlockType `json:"type"`
			ToolName     *string          `json:"tool_name"`
			CacheControl any              `json:"cache_control,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("tool_reference block: %w", err)
		}
		block.Type = shadow.Type
		block.ToolName = shadow.ToolName
		block.CacheControl = shadow.CacheControl

	default:
		return fmt.Errorf("unknown anthropic content block type %q", probe.Type)
	}

	*b = block
	return b.Validate()
}

// Validate checks the block shape.
func (b ContentBlock) Validate() error {
	switch b.Type {
	case ContentBlockTypeText:
		if b.Text == nil {
			return errors.New("text block has no text")
		}
		for i, cit := range b.Citations {
			if err := cit.Validate(); err != nil {
				return fmt.Errorf("citation %d: %w", i, err)
			}
		}
	case ContentBlockTypeImage:
		if b.Source == nil {
			return errors.New("image block has no source")
		}
		return b.Source.Validate()
	case ContentBlockTypeDocument:
		if b.Source == nil {
			return errors.New("document block has no source")
		}
		return b.Source.Validate()
	case ContentBlockTypeToolUse:
		if b.ID == nil || *b.ID == "" {
			return errors.New("tool_use block has no id")
		}
		if b.Name == nil || *b.Name == "" {
			return errors.New("tool_use block has no name")
		}
		if len(b.Input) == 0 {
			return errors.New("tool_use block has no input")
		}
		if b.Caller != nil {
			if err := b.Caller.Validate(); err != nil {
				return err
			}
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(b.Input, &probe); err != nil {
			return errors.New("tool_use input is not a JSON object")
		}
	case ContentBlockTypeToolResult:
		if b.ToolUseID == nil || *b.ToolUseID == "" {
			return errors.New("tool_result block has no tool_use_id")
		}
		if b.Content == nil {
			return errors.New("tool_result block has no content")
		}
	case ContentBlockTypeThinking:
		// The signature is optional: open-weights gateways running an
		// Anthropic-compatible API emit thinking without one. The exchange
		// decides what an unsigned artifact can be replayed to.
		if b.Thinking == nil {
			return errors.New("thinking block requires thinking")
		}
	case ContentBlockTypeRedactedThinking:
		if b.Data == nil {
			return errors.New("redacted_thinking block has no data")
		}
	case ContentBlockTypeServerToolUse,
		ContentBlockTypeWebSearchToolResult,
		ContentBlockTypeCodeExecution,
		ContentBlockTypeCodeExecutionResult,
		ContentBlockTypeContainerUpload:
		if len(b.ServerContent) == 0 {
			return fmt.Errorf("%s block has no preserved content", b.Type)
		}
	case ContentBlockTypeMCPToolUse:
		if b.ID == nil || *b.ID == "" {
			return errors.New("mcp_tool_use block has no id")
		}
		if b.Name == nil || *b.Name == "" {
			return errors.New("mcp_tool_use block has no name")
		}
		if len(b.Input) == 0 {
			return errors.New("mcp_tool_use block has no input")
		}
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(b.Input, &probe); err != nil {
			return errors.New("mcp_tool_use input is not a JSON object")
		}
	case ContentBlockTypeMCPToolResult:
		if b.ToolUseID == nil || *b.ToolUseID == "" {
			return errors.New("mcp_tool_result block has no tool_use_id")
		}
		if b.Content == nil {
			return errors.New("mcp_tool_result block has no content")
		}
	case ContentBlockTypeToolAddition, ContentBlockTypeToolRemoval:
		if b.Tool == nil {
			return fmt.Errorf("%s block has no tool", b.Type)
		}
		// tool_definition is the inline-tools-2026-09-15 arm and is only legal
		// on an addition: a removal always names a tool by reference.
		if b.Type == ContentBlockTypeToolRemoval &&
			b.Tool.Type == ToolChangeTypeDefinition {
			return errors.New(
				"tool_removal cannot carry tool_definition (a removal names a tool by reference)",
			)
		}
		return b.Tool.Validate()
	case ContentBlockTypeMCPToolListing:
		if b.MCPServerName == nil || *b.MCPServerName == "" {
			return errors.New("mcp_tool_listing block has no mcp_server_name")
		}
		if b.ServerName != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "mcp_tool_listing cannot carry server_name"}
		}
		if err := validateMCPToolListing(b.Tools); err != nil {
			return fmt.Errorf("mcp_tool_listing: %w", err)
		}
	case ContentBlockTypeToolReference:
		if b.ToolName == nil || *b.ToolName == "" {
			return errors.New("tool_reference block has no tool_name")
		}
	case ContentBlockTypeCompaction:
		// The content member is a string or null, already shape-checked by
		// the arm decoder and preserved raw.
	default:
		return fmt.Errorf("unknown anthropic content block type %q", b.Type)
	}
	return nil
}

// Content is the content of an Anthropic message: either a plain string or
// an array of content blocks. Exactly one form is set.
type Content struct {
	ContentStr    *string
	ContentBlocks []ContentBlock
}

// Validate checks the union invariants and each block.
func (c Content) Validate() error {
	if c.ContentStr != nil && c.ContentBlocks != nil {
		return errors.New("anthropic content has both string and block variants")
	}
	if c.ContentStr == nil && c.ContentBlocks == nil {
		return errors.New("anthropic content has no selected variant")
	}
	for i, block := range c.ContentBlocks {
		if err := block.Validate(); err != nil {
			return fmt.Errorf("anthropic content block %d: %w", i, err)
		}
	}
	return nil
}

// MarshalJSON emits the active form, without a wrapper object.
func (c Content) MarshalJSON() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.ContentStr != nil {
		return json.Marshal(*c.ContentStr)
	}
	return json.Marshal(c.ContentBlocks)
}

// UnmarshalJSON decodes a string or an array of content blocks, rejecting
// invalid blocks at decode time so a decode-accepted value always validates.
func (c *Content) UnmarshalJSON(data []byte) error {
	data = wire.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return errors.New("anthropic content is null")
	}
	if data[0] == '"' {
		var str string
		if err := wire.Decode(data, &str); err != nil {
			return err
		}
		c.ContentStr = &str
		c.ContentBlocks = nil
		return c.Validate()
	}
	var blocks []ContentBlock
	if err := wire.Decode(data, &blocks); err != nil {
		return err
	}
	c.ContentBlocks = blocks
	c.ContentStr = nil
	return c.Validate()
}

// MarshalJSON keeps the flat representation for every arm but compaction,
// whose content member is a raw string-or-null the flat struct cannot carry.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if b.Type != ContentBlockTypeCompaction {
		type plain ContentBlock
		return json.Marshal(plain(b))
	}
	content := b.CompactionContent
	if len(content) == 0 {
		content = json.RawMessage("null")
	}
	return json.Marshal(struct {
		Type             ContentBlockType `json:"type"`
		Content          json.RawMessage  `json:"content"`
		EncryptedContent *string          `json:"encrypted_content,omitempty"`
		Signature        *string          `json:"signature,omitempty"`
		CacheControl     any              `json:"cache_control,omitempty"`
	}{Type: b.Type, Content: content, EncryptedContent: b.EncryptedContent, Signature: b.Signature, CacheControl: b.CacheControl})
}
