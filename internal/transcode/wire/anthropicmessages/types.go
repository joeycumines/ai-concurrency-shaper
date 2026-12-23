// Package anthropicmessages implements the pinned Anthropic Messages wire
// contract (source: anthropic-api 2023-06-01):
// distinct strict types for the request, the response, and the stream
// events.
//
// The package is deliberately self-contained: it imports only the shared
// wire package, never the transcode package, so the pinned contract types
// can never depend on transcode internals (no import cycle).
package anthropicmessages

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Role is the role of an Anthropic message.
type Role string

// Role values. RoleSystem covers the modern inline system-role message
// (Claude Code 2.1.x emits system turns inside the messages array).
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
)

// SourceType is the type of an image or document source.
type SourceType string

// SourceType values.
const (
	SourceTypeBase64 SourceType = "base64"
	SourceTypeURL    SourceType = "url"
)

// Source is the source of an image or document block.
type Source struct {
	Type      SourceType `json:"type"`
	MediaType string     `json:"media_type,omitempty"`
	Data      string     `json:"data,omitempty"`
	URL       string     `json:"url,omitempty"`
}

// Validate checks the source shape. media_type is required for base64
// sources; URL sources may omit it (the API derives it, e.g. application/pdf
// for documents), matching the official SDKs' URL source params.
func (s Source) Validate() error {
	switch s.Type {
	case SourceTypeBase64:
		if s.Data == "" {
			return errors.New("base64 source has no data")
		}
		if s.MediaType == "" {
			return errors.New("base64 source has no media_type")
		}
		// The source union is exclusive: a base64 source must not also
		// carry a url, and vice versa — an ambiguous source is rejected
		// instead of silently preferring one arm.
		if s.URL != "" {
			return errors.New("base64 source must not carry a url")
		}
	case SourceTypeURL:
		if s.URL == "" {
			return errors.New("url source has no url")
		}
		if s.Data != "" {
			return errors.New("url source must not carry base64 data")
		}
	default:
		return fmt.Errorf("unknown anthropic source type %q", s.Type)
	}
	return nil
}

// Message is a message in an Anthropic conversation.
type Message struct {
	Role    Role    `json:"role"`
	Content Content `json:"content"`
}

// Validate checks the message shape.
func (m Message) Validate() error {
	switch m.Role {
	case RoleUser, RoleAssistant, RoleSystem:
	default:
		return fmt.Errorf("unknown anthropic message role %q", m.Role)
	}
	return m.Content.Validate()
}

// Tool is a tool definition in an Anthropic request. InputSchema is the raw
// schema JSON: it is validated as exactly one JSON object and retained as raw
// bytes, so numbers are never decoded and remarshaled through a floating-point
// map. JSON rendering may normalize insignificant whitespace and escapes.
//
// Server-side tools (type-discriminated definitions such as
// web_search_20250305) are admitted on the wire with their raw bytes
// preserved; the convert layer drops or rejects them under the
// anthropic_server_tools loss key. A chat upstream executes no server
// tools, so they are never forwarded.
type Tool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description *string         `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// An mcp_toolset is identified by its server rather than a tool name.
	MCPServerName string `json:"mcp_server_name,omitempty"`

	// ServerParams carries the raw JSON of a server-side tool definition
	// (everything besides type/name/description/input_schema, e.g.
	// max_uses). Preserved for the loss report; never forwarded.
	ServerParams json.RawMessage `json:"-"`

	// CacheControl is the Anthropic prompt-cache marker real clients
	// (Claude Code) attach to tool definitions; a caching performance hint
	// accepted on the wire and not forwarded — the decode path reports the
	// drop observably (one deduped anthropic_controls note per exchange).
	CacheControl any `json:"cache_control,omitempty"`

	// DeferLoading is the Anthropic tool-search hint (Claude Code sets it on
	// MCP tools it would load on demand). Deferral needs the Anthropic
	// server-side tool search, which no transcoded target has, so the tool is
	// rendered eagerly and the decode path records one deduped note.
	DeferLoading *bool `json:"defer_loading,omitempty"`

	// EagerInputStreaming is the Anthropic fine-grained tool streaming hint
	// real SDKs set on tool definitions. No transcoded target streams tool
	// inputs, so the decode path records one deduped note when it asks for
	// eager streaming.
	EagerInputStreaming *bool `json:"eager_input_streaming,omitempty"`
}

// IsClientFunction recognizes the official optional "custom" discriminator
// and the "function" compatibility spelling. All three spellings take the
// same strict decode and validation path.
func (t Tool) IsClientFunction() bool {
	return t.Type == "" || t.Type == "custom" || t.Type == "function"
}

// UnmarshalJSON admits client functions strictly and other tool types with
// their raw bytes preserved for the convert layer's unsupported-feature
// decision. A type discriminator alone does not identify a server tool:
// "custom" is the official client-function spelling.
func (t *Tool) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type *string `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return err
	}
	// The SDK's optional "custom" discriminator is nullable; explicit null is
	// the untagged client arm. Presence-aware probing keeps a null type from
	// falling into the tolerant server-tool branch.
	typeName := ""
	if probe.Type != nil {
		typeName = *probe.Type
	}
	if (Tool{Type: typeName}).IsClientFunction() {
		var function struct {
			Type                *string         `json:"type"`
			Name                string          `json:"name"`
			Description         *string         `json:"description,omitempty"`
			InputSchema         json.RawMessage `json:"input_schema,omitempty"`
			CacheControl        any             `json:"cache_control,omitempty"`
			DeferLoading        *bool           `json:"defer_loading,omitempty"`
			EagerInputStreaming *bool           `json:"eager_input_streaming,omitempty"`
		}
		if err := wire.Decode(data, &function); err != nil {
			return err
		}
		*t = Tool{
			Name:                function.Name,
			Description:         function.Description,
			InputSchema:         function.InputSchema,
			CacheControl:        function.CacheControl,
			DeferLoading:        function.DeferLoading,
			EagerInputStreaming: function.EagerInputStreaming,
		}
		if function.Type != nil {
			t.Type = *function.Type
		}
		return t.Validate()
	}
	var server struct {
		Type          string          `json:"type"`
		Name          string          `json:"name"`
		MCPServerName string          `json:"mcp_server_name,omitempty"`
		Description   *string         `json:"description,omitempty"`
		InputSchema   json.RawMessage `json:"input_schema,omitempty"`
		CacheControl  any             `json:"cache_control,omitempty"`
		// MaxUses and every other server-side param ride inside
		// ServerParams below; only the envelope fields the convert layer
		// needs for the loss report are modeled. wire.Decode would reject
		// the unmodeled params, so the params are captured with a
		// tolerant decode instead.
		MaxUses *int `json:"max_uses,omitempty"`
	}
	if err := wire.DecodeTolerant(data, &server); err != nil {
		return fmt.Errorf("server tool definition: %w", err)
	}
	*t = Tool{
		Type:          server.Type,
		Name:          server.Name,
		MCPServerName: server.MCPServerName,
		Description:   server.Description,
		InputSchema:   server.InputSchema,
		ServerParams:  append(t.ServerParams[:0], data...),
		CacheControl:  server.CacheControl,
	}
	return t.Validate()
}

// Validate checks the tool shape.
func (t Tool) Validate() error {
	if t.Type == "mcp_toolset" {
		if t.MCPServerName == "" {
			return &wire.DecodeError{Kind: wire.DecodeMissingRequired, Path: "mcp_server_name", Message: "mcp_toolset has no mcp_server_name"}
		}
		if t.Name != "" {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "mcp_toolset cannot carry name"}
		}
		return nil
	}
	if t.Name == "" {
		return &wire.DecodeError{Kind: wire.DecodeMissingRequired, Path: "name", Message: "anthropic tool name is empty"}
	}
	if !t.IsClientFunction() {
		// A server-side definition needs only its identity: the params
		// are never forwarded, so presence-checking them would reject
		// shapes the convert layer is about to drop-or-reject anyway.
		return nil
	}
	if len(bytes.TrimSpace(t.InputSchema)) == 0 {
		return &wire.DecodeError{Kind: wire.DecodeMissingRequired, Path: "input_schema", Message: "anthropic tool has no input_schema"}
	}
	if bytes.Equal(bytes.TrimSpace(t.InputSchema), []byte("null")) {
		return &wire.DecodeError{Kind: wire.DecodeIllegalNull, Path: "input_schema", Message: "anthropic tool input_schema is null"}
	}
	if t.MCPServerName != "" {
		return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "a client function cannot carry mcp_server_name"}
	}
	if err := validateJSONObject(t.InputSchema); err != nil {
		return fmt.Errorf("input_schema: %w", err)
	}
	return nil
}

// ToolChoice configures tool selection.
type ToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse *bool  `json:"disable_parallel_tool_use,omitempty"`
}

// StopReason is the reason the model stopped generating.
type StopReason string

// StopReason values.
const (
	StopReasonEndTurn      StopReason = "end_turn"
	StopReasonMaxTokens    StopReason = "max_tokens"
	StopReasonStopSequence StopReason = "stop_sequence"
	StopReasonToolUse      StopReason = "tool_use"
	StopReasonPauseTurn    StopReason = "pause_turn"
	StopReasonRefusal      StopReason = "refusal"
	// StopReasonCompaction ends a turn whose output is a server-side
	// compaction block.
	StopReasonCompaction StopReason = "compaction"
)

// StopDetails carries the refusal stop details of a response.
type StopDetails struct {
	Type             string  `json:"type"`
	Category         *string `json:"category,omitempty"`
	Explanation      *string `json:"explanation,omitempty"`
	RecommendedModel *string `json:"recommended_model,omitempty"`
}

// OutputTokensDetails breaks down output tokens.
type OutputTokensDetails struct {
	ThinkingTokens int `json:"thinking_tokens"`
}

// Usage is the token usage of an Anthropic response. The cache token fields
// are always present on the wire (zero when unused), matching the real API.
type Usage struct {
	InputTokens              int                  `json:"input_tokens"`
	CacheCreationInputTokens int                  `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int                  `json:"cache_read_input_tokens"`
	OutputTokens             int                  `json:"output_tokens"`
	OutputTokensDetails      *OutputTokensDetails `json:"output_tokens_details,omitempty"`
}

// MessageDeltaUsage carries cumulative updates: absent optional fields leave
// the preceding usage unchanged. The output count is required on every update.
//
// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/message_delta_usage.py
type MessageDeltaUsage struct {
	InputTokens              *int                 `json:"input_tokens,omitempty"`
	CacheCreationInputTokens *int                 `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     *int                 `json:"cache_read_input_tokens,omitempty"`
	OutputTokens             int                  `json:"output_tokens"`
	OutputTokensDetails      *OutputTokensDetails `json:"output_tokens_details,omitempty"`
}

// Response is an Anthropic messages API response.
//
// StopReason and StopSequence are nullable fields that are ALWAYS present on
// the wire: they serialize as explicit null before generation completes (the
// message_start payload) and carry their real values in message_delta or the
// completed non-stream response. They are pointers WITHOUT omitempty for
// exactly this reason.
type Response struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   *StopReason    `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        *Usage         `json:"usage,omitempty"`
	StopDetails  *StopDetails   `json:"stop_details,omitempty"`
	// InputTransformations is the upstream envelope extension reporting what
	// it changed about replayed input. It is parsed tolerantly, never refused.
	InputTransformations json.RawMessage `json:"input_transformations,omitempty"`
}

// Request is an Anthropic messages API request (the pinned subset the
// transcoder maps; unsupported fields are rejected by strict decoding).
type Request struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	Messages      []Message       `json:"messages"`
	System        *Content        `json:"system,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Stream        *bool           `json:"stream,omitempty"`
	Thinking      *ThinkingConfig `json:"thinking,omitempty"`
	Tools         []Tool          `json:"tools,omitempty"`
	ToolChoice    *ToolChoice     `json:"tool_choice,omitempty"`
	Metadata      map[string]any  `json:"metadata,omitempty"`

	// ContextManagement directs server-side conversation trimming. No target
	// has an equivalent.
	ContextManagement any `json:"context_management,omitempty"`

	// Safeguards asks the server to run Anthropic's safety classifiers (for
	// example dangerous tool use) with client-supplied context. The entries
	// are vendor-owned and opaque: the proxy never interprets them, it only
	// observes their presence. A Messages-serving upstream receives the
	// document unchanged; a transcoded target cannot run the classifier and
	// records an observable loss.
	Safeguards SafeguardList `json:"safeguards,omitempty"`

	// OutputConfig holds the structured-output format beside controls (effort,
	// task_budget) no target reproduces, so its members stay apart and each
	// takes its own decision.
	OutputConfig map[string]json.RawMessage `json:"output_config,omitempty"`
}

// OutputFormat is output_config.format.
type OutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

// Safeguard is one requested server-side safety check: a vendor-owned object
// such as {"type":"dangerous_tool_use","classifier_context":{...}}. Its
// members stay opaque - the proxy never interprets them - but it must be a
// JSON object: a null entry is malformed wire, not an empty check.
type Safeguard map[string]any

// SafeguardList is the request's safeguards array. A JSON null is refused
// rather than read as absence, matching the strict client contract.
type SafeguardList []Safeguard

// UnmarshalJSON refuses null: an absent field is absence, an explicit null is
// malformed wire.
func (l *SafeguardList) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("safeguards must be an array, not null")
	}
	var list []Safeguard
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	*l = list
	return nil
}

// UnmarshalJSON refuses a null or non-object entry while keeping every member
// opaque, so a new classifier or context member is accepted.
func (s *Safeguard) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("safeguards entries must be objects, not null")
	}
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		return err
	}
	if entry == nil {
		return errors.New("safeguards entries must be objects")
	}
	*s = entry
	return nil
}

// ThinkingConfig is the Anthropic Messages thinking request configuration.
// The official contract is:
//
//	{"type": "enabled", "budget_tokens": N, "display": "summarized"|"omitted"|"updates"|null}
//	{"type": "disabled"}
//	{"type": "between_tools"}
//	{"type": "adaptive", "display": "summarized"|"omitted"|"updates"|null}
//
// "adaptive" (used by Claude Code 2.1.x effort picker) delegates the
// thinking decision to the model/server, and "between_tools" (Claude Sonnet
// 5.5) turns off up-front thinking while keeping the progress updates models
// write between tool calls. display works on BOTH the enabled and the
// adaptive arm; its "updates" member is beta-gated by the
// thinking-display-updates-2026-08-18 Anthropic-Beta header (claude-cli 2.x
// sends it), and it is invalid on disabled, which has nothing to display, and
// on between_tools, which accepts no other field. Each arm is decoded through
// its own strict shape, so an illegal member is rejected even when its value
// is null. The transcode layer also validates the canonical representation.
type ThinkingConfig struct {
	Type         string  `json:"type"`
	BudgetTokens *int    `json:"budget_tokens,omitempty"`
	Display      *string `json:"display,omitempty"`
	// BlockBinding is the replayed-thinking prefix check control. It is valid
	// only on the enabled and adaptive arms.
	BlockBinding *ThinkingBlockBinding `json:"block_binding,omitempty"`
}

// ThinkingBlockBinding is the block_binding control: what the upstream does
// with a replayed thinking block whose preceding prefix does not match.
type ThinkingBlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior"`
}

// UnmarshalJSON applies the selected arm's field set before decoding into the
// common representation. A broad shadow would turn display:null into absence
// even on disabled and between_tools, where the field itself is illegal.
func (t *ThinkingConfig) UnmarshalJSON(data []byte) error {
	var probe struct {
		Type string `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return err
	}
	var config ThinkingConfig
	switch probe.Type {
	case "enabled":
		var shadow struct {
			Type         string                `json:"type"`
			BudgetTokens *int                  `json:"budget_tokens"`
			Display      *string               `json:"display,omitempty"`
			BlockBinding *ThinkingBlockBinding `json:"block_binding,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("thinking enabled: %w", err)
		}
		config = ThinkingConfig{Type: shadow.Type, BudgetTokens: shadow.BudgetTokens, Display: shadow.Display, BlockBinding: shadow.BlockBinding}
	case "adaptive":
		var shadow struct {
			Type         string                `json:"type"`
			Display      *string               `json:"display,omitempty"`
			BlockBinding *ThinkingBlockBinding `json:"block_binding,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("thinking adaptive: %w", err)
		}
		config = ThinkingConfig{Type: shadow.Type, Display: shadow.Display, BlockBinding: shadow.BlockBinding}
	case "disabled", "between_tools":
		var shadow struct {
			Type         string                `json:"type"`
			BlockBinding *ThinkingBlockBinding `json:"block_binding,omitempty"`
		}
		if err := wire.Decode(data, &shadow); err != nil {
			return fmt.Errorf("thinking %s: %w", probe.Type, err)
		}
		config = ThinkingConfig{Type: shadow.Type, BlockBinding: shadow.BlockBinding}
	default:
		return fmt.Errorf("thinking type %q is invalid (want enabled, disabled, between_tools, or adaptive)", probe.Type)
	}
	if err := config.Validate(); err != nil {
		return err
	}
	*t = config
	return nil
}

// Validate checks the wire union. Unlike the canonical representation, an
// enabled wire arm requires budget_tokens because it is emitted to the API.
func (t ThinkingConfig) Validate() error {
	switch t.Type {
	case "enabled":
		if t.BudgetTokens == nil {
			return errors.New("thinking type enabled requires budget_tokens")
		}
		if *t.BudgetTokens <= 0 {
			return errors.New("thinking budget_tokens must be positive")
		}
	case "adaptive":
		if t.BudgetTokens != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: "thinking adaptive cannot carry budget_tokens"}
		}
	case "disabled", "between_tools":
		if t.BudgetTokens != nil || t.Display != nil || t.BlockBinding != nil {
			return &wire.DecodeError{Kind: wire.DecodeContradictoryUnion, Message: fmt.Sprintf("thinking %s accepts no other field", t.Type)}
		}
	default:
		return fmt.Errorf("thinking type %q is invalid (want enabled, disabled, between_tools, or adaptive)", t.Type)
	}
	if t.Display != nil {
		switch *t.Display {
		case "summarized", "omitted", "updates":
		default:
			return fmt.Errorf("thinking display %q is invalid (want summarized, omitted, or updates)", *t.Display)
		}
	}
	if err := ValidateThinkingBlockBinding(t.BlockBinding); err != nil {
		return err
	}
	return nil
}

// ValidateThinkingBlockBinding checks the block_binding control's closed enum.
func ValidateThinkingBlockBinding(binding *ThinkingBlockBinding) error {
	if binding == nil {
		return nil
	}
	switch binding.PrefixMismatchBehavior {
	case "error", "drop_block":
		return nil
	default:
		return fmt.Errorf("thinking block_binding prefix_mismatch_behavior %q is invalid (want error or drop_block)", binding.PrefixMismatchBehavior)
	}
}

func (t ThinkingConfig) MarshalJSON() ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	type shadow ThinkingConfig
	return json.Marshal(shadow(t))
}

// StreamEventType is the type of an Anthropic SSE event.
type StreamEventType string

// StreamEventType values.
const (
	StreamEventTypeMessageStart      StreamEventType = "message_start"
	StreamEventTypeMessageStop       StreamEventType = "message_stop"
	StreamEventTypeContentBlockStart StreamEventType = "content_block_start"
	StreamEventTypeContentBlockDelta StreamEventType = "content_block_delta"
	StreamEventTypeContentBlockStop  StreamEventType = "content_block_stop"
	StreamEventTypeMessageDelta      StreamEventType = "message_delta"
	StreamEventTypePing              StreamEventType = "ping"
	StreamEventTypeError             StreamEventType = "error"
)

// StreamDeltaType is the type of an Anthropic stream delta.
type StreamDeltaType string

// StreamDeltaType values.
const (
	StreamDeltaTypeTextDelta      StreamDeltaType = "text_delta"
	StreamDeltaTypeInputJSONDelta StreamDeltaType = "input_json_delta"
	StreamDeltaTypeThinkingDelta  StreamDeltaType = "thinking_delta"
	StreamDeltaTypeSignatureDelta StreamDeltaType = "signature_delta"
	StreamDeltaTypeCitationsDelta StreamDeltaType = "citations_delta"
)

// StreamDelta is the delta payload of an Anthropic SSE event.
type StreamDelta struct {
	Type         StreamDeltaType `json:"type,omitempty"`
	Text         *string         `json:"text,omitempty"`
	PartialJSON  *string         `json:"partial_json,omitempty"`
	Thinking     *string         `json:"thinking,omitempty"`
	Signature    *string         `json:"signature,omitempty"`
	Citation     *TextCitation   `json:"citation,omitempty"`
	StopReason   *StopReason     `json:"stop_reason,omitempty"`
	StopSequence *string         `json:"stop_sequence,omitempty"`
}

// StreamError is the nested error object of an Anthropic error event. The
// official stream error contract requires it.
type StreamError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// StreamEvent is one SSE event of an Anthropic messages stream. The tagged
// event shapes share one struct because every field is optional on the wire;
// per-event requiredness is enforced by the consuming stream state machine.
type StreamEvent struct {
	Type         StreamEventType    `json:"type"`
	Message      *Response          `json:"message,omitempty"`
	Index        *int               `json:"index,omitempty"`
	ContentBlock *ContentBlock      `json:"content_block,omitempty"`
	Delta        *StreamDelta       `json:"delta,omitempty"`
	Usage        *MessageDeltaUsage `json:"usage,omitempty"`
	Error        *StreamError       `json:"error,omitempty"`
}
