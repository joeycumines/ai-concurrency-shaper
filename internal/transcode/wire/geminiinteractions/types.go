// Package geminiinteractions models the Gemini Interactions API
// (POST /v1beta/interactions), from the types of google-genai 3.6.1.
//
// A request decodes strictly. A reply's envelope decodes tolerantly and its
// steps, contents and stream events strictly, as content does on every surface.
package geminiinteractions

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Raw is a member kept as it arrived. A null is an absent member.
type Raw json.RawMessage

// UnmarshalJSON keeps the bytes of any value but null.
func (r *Raw) UnmarshalJSON(data []byte) error {
	*r = nil
	if string(data) != "null" {
		*r = append(Raw(nil), data...)
	}
	return nil
}

// MarshalJSON renders the bytes.
func (r Raw) MarshalJSON() ([]byte, error) { return json.RawMessage(r).MarshalJSON() }

// Request is the create request. Members that no conversion carries are kept
// raw, so that their presence is seen.
type Request struct {
	Model                 string            `json:"model"`
	Input                 json.RawMessage   `json:"input,omitempty"`
	SystemInstruction     *string           `json:"system_instruction,omitempty"`
	Tools                 []Tool            `json:"tools,omitempty"`
	GenerationConfig      *GenerationConfig `json:"generation_config,omitempty"`
	ResponseFormat        json.RawMessage   `json:"response_format,omitempty"`
	ResponseMimeType      *string           `json:"response_mime_type,omitempty"`
	ResponseModalities    []string          `json:"response_modalities,omitempty"`
	PreviousInteractionID *string           `json:"previous_interaction_id,omitempty"`
	Store                 *bool             `json:"store,omitempty"`
	Stream                *bool             `json:"stream,omitempty"`
	Background            *bool             `json:"background,omitempty"`
	ServiceTier           *string           `json:"service_tier,omitempty"`
	Labels                map[string]string `json:"labels,omitempty"`
	SafetySettings        Raw               `json:"safety_settings,omitempty"`
	Agent                 Raw               `json:"agent,omitempty"`
	AgentConfig           Raw               `json:"agent_config,omitempty"`
	Environment           Raw               `json:"environment,omitempty"`
	WebhookConfig         Raw               `json:"webhook_config,omitempty"`
	ContinuationToken     Raw               `json:"continuation_token,omitempty"`
	CachedContent         Raw               `json:"cached_content,omitempty"`
}

// GenerationConfig holds the generation controls.
type GenerationConfig struct {
	Temperature       *float64        `json:"temperature,omitempty"`
	TopP              *float64        `json:"top_p,omitempty"`
	MaxOutputTokens   *int            `json:"max_output_tokens,omitempty"`
	StopSequences     []string        `json:"stop_sequences,omitempty"`
	Seed              *int64          `json:"seed,omitempty"`
	ThinkingLevel     *string         `json:"thinking_level,omitempty"`
	ThinkingSummaries *string         `json:"thinking_summaries,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	SpeechConfig      Raw             `json:"speech_config,omitempty"`
	ImageConfig       Raw             `json:"image_config,omitempty"`
	VideoConfig       Raw             `json:"video_config,omitempty"`
	TranscriptConfig  Raw             `json:"transcription_config,omitempty"`
}

// ToolChoiceConfig is the object form of tool_choice.
type ToolChoiceConfig struct {
	AllowedTools *AllowedTools `json:"allowed_tools,omitempty"`
}

// AllowedTools narrows a tool choice.
type AllowedTools struct {
	Mode  string   `json:"mode,omitempty"`
	Tools []string `json:"tools,omitempty"`
}

// Tool is one declared tool. Only functions are modeled; Raw holds any other.
type Tool struct {
	Type             string          `json:"type"`
	Name             string          `json:"name,omitempty"`
	Description      string          `json:"description,omitempty"`
	Parameters       json.RawMessage `json:"parameters,omitempty"`
	DeferLoading     *bool           `json:"defer_loading,omitempty"`
	ShortDescription *string         `json:"short_description,omitempty"`
}

var providerTools = map[string]bool{
	"code_execution": true, "computer_use": true, "file_search": true, "google_maps": true, "google_search": true,
	"mcp_server": true, "retrieval": true, "tool_search": true, "url_context": true,
}

// UnmarshalJSON decodes the tool union strictly on its type.
func (t *Tool) UnmarshalJSON(data []byte) error {
	kind, err := unionType(data, "tool")
	if err != nil {
		return err
	}
	if providerTools[kind] {
		*t = Tool{Type: kind}
		return nil
	}
	if kind != "function" {
		return fmt.Errorf("tool type %q is unknown", kind)
	}
	type plain Tool
	var out plain
	if err := wire.Decode(data, &out); err != nil {
		return err
	}
	if out.Name == "" {
		return errors.New("a function tool has no name")
	}
	*t = Tool(out)
	return nil
}

// TextFormat is the text response format.
type TextFormat struct {
	Type     string          `json:"type"`
	MimeType string          `json:"mime_type,omitempty"`
	Schema   json.RawMessage `json:"schema,omitempty"`
}

// Content is one content value. Type selects the members that are valid.
type Content struct {
	Type        string  `json:"type"`
	Text        *string `json:"text,omitempty"`
	Annotations Raw     `json:"annotations,omitempty"`
	Data        string  `json:"data,omitempty"`
	URI         string  `json:"uri,omitempty"`
	MimeType    string  `json:"mime_type,omitempty"`
	Resolution  Raw     `json:"resolution,omitempty"`
	Processing  Raw     `json:"processing,omitempty"`
	Channels    Raw     `json:"channels,omitempty"`
	SampleRate  Raw     `json:"sample_rate,omitempty"`
	Name        Raw     `json:"name,omitempty"`
	// Signature is the opaque signature the provider attaches to a content
	// part. It is carried so a vendor-valid response decodes instead of being
	// called corrupt wire; the conversion decides its loss policy.
	Signature *string `json:"signature,omitempty"`
}

// ContentType reports whether a type names a content.
func ContentType(kind string) bool {
	switch kind {
	case "text", "image", "audio", "document", "video":
		return true
	}
	return false
}

// UnmarshalJSON decodes the content union strictly on its type.
func (c *Content) UnmarshalJSON(data []byte) error {
	kind, err := unionType(data, "content")
	if err != nil {
		return err
	}
	if kind == "function" {
		// A tool definition that a tool search returned; valid in a result.
		*c = Content{Type: kind}
		return nil
	}
	type plain Content
	var out plain
	if err := wire.Decode(data, &out); err != nil {
		return err
	}
	v := Content(out)
	if v.Annotations != nil && string(v.Annotations) == "[]" {
		v.Annotations = nil
	}
	media := v.Data != "" || v.URI != "" || v.MimeType != "" || v.Resolution != nil || v.Processing != nil
	audio := v.Channels != nil || v.SampleRate != nil
	switch kind {
	case "text":
		if v.Text == nil {
			return errors.New("text content has no text")
		}
		if media || audio || v.Name != nil {
			return errors.New("text content carries media members")
		}
	default:
		if !ContentType(kind) {
			return fmt.Errorf("content type %q is unknown", kind)
		}
		if v.Text != nil || v.Annotations != nil || (audio && kind != "audio") || (v.Name != nil && kind != "video") {
			return fmt.Errorf("%s content carries members of another type", kind)
		}
		if (v.Data == "") == (v.URI == "") {
			return fmt.Errorf("%s content needs exactly one of data and uri", kind)
		}
	}
	*c = v
	return nil
}

// Step is one step of an interaction. Type selects the members that are valid.
type Step struct {
	Type      string
	Content   []Content       // user_input, model_output
	Error     Raw             // model_output
	Signature string          // thought
	Summary   []Content       // thought
	ID        string          // function_call
	Name      string          // function_call, function_result
	Arguments json.RawMessage // function_call
	CallID    string          // function_result
	Result    json.RawMessage // function_result
	IsError   bool            // function_result
	// Raw is the step's original JSON, so a built-in provider step can be
	// sealed whole and re-inserted unchanged. It is never rendered directly.
	Raw json.RawMessage
}

type (
	contentStep struct {
		Type    string    `json:"type"`
		Content []Content `json:"content,omitempty"`
		Error   Raw       `json:"error,omitempty"`
	}
	thoughtStep struct {
		Type      string    `json:"type"`
		Signature *string   `json:"signature,omitempty"`
		Summary   []Content `json:"summary,omitempty"`
	}
	callStep struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		// Signature is the Cloud step signature. Strictly validated here and
		// omitted on marshal when empty, so Developer payloads stay clean.
		Signature *string `json:"signature,omitempty"`
	}
	resultStep struct {
		Type    string          `json:"type"`
		CallID  string          `json:"call_id"`
		Name    string          `json:"name,omitempty"`
		IsError bool            `json:"is_error,omitempty"`
		Result  json.RawMessage `json:"result"`
		// Signature is the Cloud step signature, as on a call step.
		Signature *string `json:"signature,omitempty"`
	}
)

var providerSteps = map[string]bool{
	"code_execution_call": true, "code_execution_result": true, "file_search_call": true, "file_search_result": true,
	"google_maps_call": true, "google_maps_result": true, "google_search_call": true, "google_search_result": true,
	"mcp_server_tool_call": true, "mcp_server_tool_result": true, "processing_call": true, "processing_result": true,
	"retrieval_call": true, "retrieval_result": true, "tool_search_call": true, "tool_search_result": true,
	"url_context_call": true, "url_context_result": true,
}

// Provider reports a step the provider's own tools made.
func (s Step) Provider() bool { return providerSteps[s.Type] }

// UnmarshalJSON decodes the step union strictly on its type.
func (s *Step) UnmarshalJSON(data []byte) error {
	kind, err := unionType(data, "step")
	if err != nil {
		return err
	}
	*s = Step{Type: kind, Raw: append(json.RawMessage(nil), data...)}
	switch kind {
	case "user_input", "model_output":
		var v contentStep
		if err := wire.Decode(data, &v); err != nil {
			return err
		}
		if kind == "user_input" && v.Error != nil {
			return errors.New("a user_input step carries an error")
		}
		s.Content, s.Error = v.Content, v.Error
	case "thought":
		var v thoughtStep
		if err := wire.Decode(data, &v); err != nil {
			return err
		}
		s.Summary = v.Summary
		if v.Signature != nil {
			s.Signature = *v.Signature
		}
	case "function_call":
		var v callStep
		if err := wire.Decode(data, &v); err != nil {
			return err
		}
		if v.ID == "" || v.Name == "" {
			return errors.New("a function_call step needs id and name")
		}
		s.ID, s.Name, s.Arguments = v.ID, v.Name, v.Arguments
		if v.Signature != nil {
			s.Signature = *v.Signature
		}
	case "function_result":
		var v resultStep
		if err := wire.Decode(data, &v); err != nil {
			return err
		}
		if v.CallID == "" || v.Result == nil {
			return errors.New("a function_result step needs call_id and result")
		}
		s.CallID, s.Name, s.IsError, s.Result = v.CallID, v.Name, v.IsError, v.Result
		if v.Signature != nil {
			s.Signature = *v.Signature
		}
	default:
		if !providerSteps[kind] {
			return fmt.Errorf("step type %q is unknown", kind)
		}
		// Built-in steps vary by provider: decode the shared identity members
		// tolerantly and keep every unknown member in Raw.
		var probe struct {
			Signature *string `json:"signature"`
			ID        string  `json:"id"`
			CallID    string  `json:"call_id"`
		}
		if err := wire.DecodeTolerant(data, &probe); err == nil {
			if probe.Signature != nil {
				s.Signature = *probe.Signature
			}
			s.ID, s.CallID = probe.ID, probe.CallID
		}
	}
	return nil
}

// MarshalJSON renders the members of the step's type.
func (s Step) MarshalJSON() ([]byte, error) {
	switch s.Type {
	case "user_input", "model_output":
		return json.Marshal(contentStep{s.Type, s.Content, s.Error})
	case "thought":
		v := thoughtStep{Type: s.Type, Summary: s.Summary}
		if s.Signature != "" {
			v.Signature = &s.Signature
		}
		return json.Marshal(v)
	case "function_call":
		v := callStep{Type: s.Type, ID: s.ID, Name: s.Name, Arguments: s.Arguments}
		if s.Signature != "" {
			v.Signature = &s.Signature
		}
		return json.Marshal(v)
	case "function_result":
		v := resultStep{Type: s.Type, CallID: s.CallID, Name: s.Name, IsError: s.IsError, Result: s.Result}
		if s.Signature != "" {
			v.Signature = &s.Signature
		}
		return json.Marshal(v)
	default:
		if providerSteps[s.Type] && len(s.Raw) > 0 && json.Valid(s.Raw) {
			return s.Raw, nil
		}
	}
	return nil, fmt.Errorf("a %q step cannot be rendered", s.Type)
}

// Failure is the message of a step that ended in an error.
func (s Step) Failure() (string, bool) {
	if s.Error == nil {
		return "", false
	}
	var v struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(s.Error, &v) != nil || v.Message == "" {
		return "a step of the interaction ended in an error", true
	}
	return v.Message, true
}

// Text returns the concatenated text of contents and whether they are all text.
func Text(contents []Content) (text string, all bool) {
	all = true
	for _, c := range contents {
		if c.Type != "text" {
			all = false
			continue
		}
		text += *c.Text
	}
	return text, all
}

// Interaction is the interaction resource. A stream's lifecycle events carry it
// without steps.
type Interaction struct {
	ID                string  `json:"id"`
	Object            string  `json:"object,omitempty"`
	Model             string  `json:"model,omitempty"`
	Status            string  `json:"status"`
	Created           string  `json:"created,omitempty"`
	Updated           string  `json:"updated,omitempty"`
	Steps             []Step  `json:"steps,omitempty"`
	Usage             *Usage  `json:"usage,omitempty"`
	Errors            []Error `json:"errors,omitempty"`
	ServiceTier       *string `json:"service_tier,omitempty"`
	ContinuationToken Raw     `json:"continuation_token,omitempty"`
}

// Usage counts tokens. Thought tokens are beside output tokens, not in them.
type Usage struct {
	TotalInputTokens    *int64 `json:"total_input_tokens,omitempty"`
	TotalCachedTokens   *int64 `json:"total_cached_tokens,omitempty"`
	TotalOutputTokens   *int64 `json:"total_output_tokens,omitempty"`
	TotalThoughtTokens  *int64 `json:"total_thought_tokens,omitempty"`
	TotalToolUseTokens  *int64 `json:"total_tool_use_tokens,omitempty"`
	TotalTokens         *int64 `json:"total_tokens,omitempty"`
	InputByModality     Raw    `json:"input_tokens_by_modality,omitempty"`
	CachedByModality    Raw    `json:"cached_tokens_by_modality,omitempty"`
	OutputByModality    Raw    `json:"output_tokens_by_modality,omitempty"`
	ToolUseByModality   Raw    `json:"tool_use_tokens_by_modality,omitempty"`
	GroundingToolCounts Raw    `json:"grounding_tool_count,omitempty"`
}

// Error is an error of the API, in an HTTP body and in a stream.
type Error struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// ErrorBody is the HTTP error body.
type ErrorBody struct {
	Error Error `json:"error"`
}

// Event is one stream event. EventType selects the members that are valid.
type Event struct {
	EventType     string       `json:"event_type"`
	EventID       string       `json:"event_id,omitempty"`
	Interaction   *Interaction `json:"interaction,omitempty"`
	InteractionID string       `json:"interaction_id,omitempty"`
	Status        string       `json:"status,omitempty"`
	Index         *int         `json:"index,omitempty"`
	Step          *Step        `json:"step,omitempty"`
	Delta         *Delta       `json:"delta,omitempty"`
	Usage         *Usage       `json:"usage,omitempty"`
	Error         *Error       `json:"error,omitempty"`
}

// Delta is the increment of a step. Type selects the members that are valid.
type Delta struct {
	Type      string   `json:"type"`
	Text      *string  `json:"text,omitempty"`      // text
	Arguments *string  `json:"arguments,omitempty"` // arguments_delta
	Signature *string  `json:"signature,omitempty"` // thought_signature
	Content   *Content `json:"content,omitempty"`   // thought_summary
}

// UnmarshalJSON decodes the delta union strictly on its type. A delta of a
// provider tool, an annotation or a medium keeps its type alone.
func (d *Delta) UnmarshalJSON(data []byte) error {
	kind, err := unionType(data, "delta")
	if err != nil {
		return err
	}
	*d = Delta{Type: kind}
	switch kind {
	case "text", "arguments_delta", "thought_signature", "thought_summary":
	case "audio", "document", "image", "video", "text_annotation_delta", "function_result":
		return nil
	default:
		if !providerSteps[kind] {
			return fmt.Errorf("delta type %q is unknown", kind)
		}
		return nil
	}
	type plain Delta
	var out plain
	if err := wire.Decode(data, &out); err != nil {
		return err
	}
	members := 0
	for _, present := range []bool{out.Text != nil, out.Arguments != nil, out.Signature != nil, out.Content != nil} {
		if present {
			members++
		}
	}
	want := map[string]bool{
		"text": out.Text != nil, "arguments_delta": out.Arguments != nil || members == 0,
		"thought_signature": out.Signature != nil || members == 0, "thought_summary": out.Content != nil || members == 0,
	}
	if !want[kind] || members > 1 {
		return fmt.Errorf("a %s delta carries members of another type", kind)
	}
	*d = Delta(out)
	return nil
}

// unionType reads the discriminator of a union value.
func unionType(data []byte, what string) (string, error) {
	var v struct {
		Type string `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &v); err != nil {
		return "", err
	}
	if v.Type == "" {
		return "", fmt.Errorf("a %s has no type", what)
	}
	return v.Type, nil
}

// DecodeRequest decodes a client request strictly.
func DecodeRequest(body []byte) (Request, error) {
	var req Request
	err := wire.Decode(body, &req)
	return req, err
}

// DecodeInteraction decodes an upstream reply.
func DecodeInteraction(body []byte) (Interaction, error) {
	var v Interaction
	if err := wire.DecodeTolerant(body, &v); err != nil {
		return v, err
	}
	if v.Status == "" {
		return v, errors.New("interaction has no status")
	}
	return v, nil
}

// DecodeEvent decodes one upstream stream event and checks that it carries the
// members of its type.
func DecodeEvent(data []byte) (Event, error) {
	var e Event
	if err := wire.DecodeTolerant(data, &e); err != nil {
		return e, err
	}
	var ok bool
	switch e.EventType {
	case "interaction.created", "interaction.completed":
		ok = e.Interaction != nil && e.Interaction.ID != "" && e.Interaction.Status != ""
	case "interaction.status_update":
		ok = e.InteractionID != "" && e.Status != ""
	case "step.start":
		ok = e.Index != nil && e.Step != nil
	case "step.delta":
		ok = e.Index != nil && e.Delta != nil
	case "step.stop":
		ok = e.Index != nil
	case "error":
		ok = true
	default:
		return e, fmt.Errorf("stream event type %q is unknown", e.EventType)
	}
	if !ok {
		return e, fmt.Errorf("a %s event lacks its required members", e.EventType)
	}
	return e, nil
}
