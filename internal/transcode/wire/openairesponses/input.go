package openairesponses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// Input models the request-level input union: either a plain string or a
// list of input items. Exactly one arm is selected.
type Input struct {
	Text  *string
	Items InputItems // nil means the list arm is not selected
}

// Validate checks the union invariants and each selected item.
func (v Input) Validate() error {
	if v.Text != nil && v.Items != nil {
		return errors.New("responses input has both string and item-list variants")
	}
	if v.Text == nil && v.Items == nil {
		return errors.New("responses input has no selected variant")
	}
	for i, item := range v.Items {
		if item == nil {
			return fmt.Errorf("responses input item %d is nil", i)
		}
		if err := item.Validate(); err != nil {
			return fmt.Errorf("responses input item %d: %w", i, err)
		}
	}
	return nil
}

// UnmarshalJSON decodes the string or item-list arm.
func (v *Input) UnmarshalJSON(data []byte) error {
	data = wire.TrimSpace(data)
	if len(data) == 0 {
		return errors.New("empty responses input")
	}

	switch data[0] {
	case '"':
		var text string
		if err := wire.Decode(data, &text); err != nil {
			return err
		}
		v.Text = &text
		v.Items = nil
		return nil

	case '[':
		var items InputItems
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		v.Text = nil
		v.Items = items
		return nil

	default:
		return errors.New("responses input must be a string or item array")
	}
}

// MarshalJSON emits the selected arm.
func (v Input) MarshalJSON() ([]byte, error) {
	if err := v.Validate(); err != nil {
		return nil, err
	}
	if v.Text != nil {
		return json.Marshal(*v.Text)
	}
	return json.Marshal(v.Items)
}

// InputContentPart is one content part of an input message.
type InputContentPart interface {
	isInputContentPart()
	Validate() error
}

// Output-type parts join the input-part union directly:
// an assistant easy input message carries the same output_text/refusal
// shapes the response side produces, so the response wire types are reused
// instead of duplicated behind adapters. Legality is enforced at the
// consumers that know their context: EasyInputMessage.Validate admits them
// only for the assistant role, and FunctionOutput.Validate rejects them
// everywhere (a function_call_output payload takes input-type parts only).
func (*OutputText) isInputContentPart() {}

func (*OutputRefusal) isInputContentPart() {}

// outputPartTypeName reports the union-arm name of an output-type input
// part, or "" for any other part. The static arm name is reported — not the
// instance tag — so the typed rejection names the unsupported kind even for
// hand-built untagged values.
func outputPartTypeName(part InputContentPart) string {
	switch part.(type) {
	case *OutputText:
		return "output_text"
	case *OutputRefusal:
		return "refusal"
	default:
		return ""
	}
}

// InputText is an input_text content part.
type InputText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (InputText) isInputContentPart() {}

func (p InputText) Validate() error {
	if p.Type != "input_text" {
		return fmt.Errorf("input text type = %q, want input_text", p.Type)
	}
	return nil
}

// InputImage is an input_image content part. The official shape uses
// image_url (including base64 data URLs) or file_id — never a private
// image_data field.
type InputImage struct {
	Type     string `json:"type"`
	Detail   string `json:"detail"`
	ImageURL string `json:"image_url,omitempty"`
	FileID   string `json:"file_id,omitempty"`
}

func (InputImage) isInputContentPart() {}

func (p InputImage) Validate() error {
	if p.Type != "input_image" {
		return fmt.Errorf("input image type = %q, want input_image", p.Type)
	}
	// detail is optional on the wire; the official SDKs omit it and the API
	// defaults to auto. Empty is accepted and defaulted at render time.
	if p.Detail != "" {
		switch p.Detail {
		case "auto", "low", "high", "original":
		default:
			return fmt.Errorf("invalid input image detail %q", p.Detail)
		}
	}
	if (p.ImageURL == "") == (p.FileID == "") {
		return errors.New("input image requires exactly one of image_url or file_id")
	}
	return nil
}

// InputFile is an input_file content part.
type InputFile struct {
	Type     string `json:"type"`
	FileID   string `json:"file_id,omitempty"`
	FileData string `json:"file_data,omitempty"`
	FileURL  string `json:"file_url,omitempty"`
	Filename string `json:"filename,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

func (InputFile) isInputContentPart() {}

func (p InputFile) Validate() error {
	if p.Type != "input_file" {
		return fmt.Errorf("input file type = %q, want input_file", p.Type)
	}

	selected := 0
	if p.FileID != "" {
		selected++
	}
	if p.FileData != "" {
		selected++
	}
	if p.FileURL != "" {
		selected++
	}
	if selected != 1 {
		return errors.New(
			"input file requires exactly one of file_id, file_data, or file_url",
		)
	}

	if p.Detail != "" {
		switch p.Detail {
		case "auto", "low", "high":
		default:
			return fmt.Errorf("invalid input file detail %q", p.Detail)
		}
	}
	return nil
}

// InputContentParts is the array arm of message content.
type InputContentParts []InputContentPart

// UnmarshalJSON decodes each part through its tagged variant.
func (p *InputContentParts) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := wire.Decode(data, &raw); err != nil {
		return err
	}

	out := make(InputContentParts, 0, len(raw))
	for i, item := range raw {
		part, err := DecodeInputContentPart(item)
		if err != nil {
			return fmt.Errorf("content part %d: %w", i, err)
		}
		out = append(out, part)
	}
	*p = out
	return nil
}

// MarshalJSON validates and emits every part.
func (p InputContentParts) MarshalJSON() ([]byte, error) {
	raw := make([]json.RawMessage, 0, len(p))
	for i, part := range p {
		if part == nil {
			return nil, fmt.Errorf("content part %d is nil", i)
		}
		if err := part.Validate(); err != nil {
			return nil, fmt.Errorf("content part %d: %w", i, err)
		}
		b, err := json.Marshal(part)
		if err != nil {
			return nil, err
		}
		raw = append(raw, b)
	}
	return json.Marshal(raw)
}

// DecodeInputContentPart dispatches on the type tag. Unknown part types
// produce a wire.UnsupportedTypeError identifying the exact type.
//
// Output-type parts (output_text, refusal) are decoded through the same
// OutputText/OutputRefusal types the response side uses — reused via the
// input-part marker below rather than thin adapters — because the field
// shapes are identical and the canonical mapping reads only .Text/.Refusal.
// This dispatcher has no context, so the consumers gate
// legality: EasyInputMessage.Validate admits output parts only for the
// assistant role, and FunctionOutput.Validate rejects them everywhere.
func DecodeInputContentPart(data []byte) (InputContentPart, error) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return nil, err
	}
	if probe.Type == "" {
		return nil, &wire.DecodeError{
			Kind:    wire.DecodeMissingRequired,
			Path:    "type",
			Message: "input content part requires a type tag",
		}
	}

	var part InputContentPart
	switch probe.Type {
	case "input_text":
		part = &InputText{}
	case "input_image":
		part = &InputImage{}
	case "input_file":
		part = &InputFile{}
	case "output_text":
		part = &OutputText{}
	case "refusal":
		part = &OutputRefusal{}
	default:
		return nil, &wire.UnsupportedTypeError{
			Protocol: "responses",
			Path:     "input[].content[].type",
			Type:     probe.Type,
		}
	}

	if err := wire.Decode(data, part); err != nil {
		return nil, err
	}
	// Decode-side normalization: real clients omit the
	// annotations key on output_text parts; a decoded absent array is the
	// same empty array. Validate itself stays strict for hand-built values.
	if text, ok := part.(*OutputText); ok && text.Annotations == nil {
		text.Annotations = []Annotation{}
	}
	if err := part.Validate(); err != nil {
		return nil, err
	}
	return part, nil
}

// InputMessageContent is a string-or-parts union for message content.
type InputMessageContent struct {
	Text  *string
	Parts InputContentParts
}

// Validate checks the union invariants.
func (c InputMessageContent) Validate() error {
	if c.Text != nil && c.Parts != nil {
		return errors.New("message content has both string and part-list variants")
	}
	if c.Text == nil && c.Parts == nil {
		return errors.New("message content has no selected variant")
	}
	for i, part := range c.Parts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("message content part %d: %w", i, err)
		}
	}
	return nil
}

// UnmarshalJSON decodes the string or part-list arm.
func (c *InputMessageContent) UnmarshalJSON(data []byte) error {
	data = wire.TrimSpace(data)
	if len(data) == 0 {
		return errors.New("empty message content")
	}
	if data[0] == '"' {
		var text string
		if err := wire.Decode(data, &text); err != nil {
			return err
		}
		c.Text = &text
		c.Parts = nil
		return nil
	}
	if data[0] == '[' {
		var parts InputContentParts
		if err := json.Unmarshal(data, &parts); err != nil {
			return err
		}
		c.Text = nil
		c.Parts = parts
		return nil
	}
	return errors.New("message content must be a string or content-part array")
}

// MarshalJSON emits the selected arm.
func (c InputMessageContent) MarshalJSON() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Text != nil {
		return json.Marshal(*c.Text)
	}
	return json.Marshal(c.Parts)
}

// InputItem is one tagged variant of the request input item union.
type InputItem interface {
	isInputItem()
	Validate() error
}

// EasyInputMessage is an easy input message without an ID.
type EasyInputMessage struct {
	// ID is the optional item identity real Responses clients (e.g. the
	// Codex CLI) attach to user/developer messages. No target dialect
	// carries input item identity; the field is accepted on the wire and
	// the decode path reports the drop observably (one deduped
	// previous_response_id note per exchange, like every other input item
	// identity: previous output messages, function calls, and function
	// call outputs).
	ID      string              `json:"id,omitempty"`
	Type    string              `json:"type,omitempty"`
	Role    InputRole           `json:"role"`
	Content InputMessageContent `json:"content"`
	Phase   string              `json:"phase,omitempty"`
}

func (*EasyInputMessage) isInputItem() {}

func (m *EasyInputMessage) Validate() error {
	if m.Type != "" && m.Type != "message" {
		return fmt.Errorf("message type = %q", m.Type)
	}
	switch m.Role {
	case InputRoleUser,
		InputRoleAssistant,
		InputRoleSystem,
		InputRoleDeveloper:
	default:
		return fmt.Errorf("invalid easy-message role %q", m.Role)
	}
	if m.Phase != "" && m.Phase != "commentary" && m.Phase != "final_answer" {
		return fmt.Errorf("invalid assistant phase %q", m.Phase)
	}
	// Output-type parts are assistant output: legal only on an assistant
	// easy message. Other roles keep the typed rejection
	// the union dispatch produced before output arms were added.
	if m.Role != InputRoleAssistant {
		for i, part := range m.Content.Parts {
			if name := outputPartTypeName(part); name != "" {
				return &wire.UnsupportedTypeError{
					Protocol: "responses",
					Path:     fmt.Sprintf("input[].content[%d].type", i),
					Type:     name,
				}
			}
		}
	}
	return m.Content.Validate()
}

// PreviousOutputMessage is a previous model output message reused as input.
// It is not the same wire variant as an easy input message: it carries an
// ID, status, assistant role, and output content.
type PreviousOutputMessage struct {
	ID      string             `json:"id"`
	Type    string             `json:"type"`
	Role    string             `json:"role"`
	Status  ItemStatus         `json:"status"`
	Phase   string             `json:"phase,omitempty"`
	Content OutputContentParts `json:"content"`
}

func (*PreviousOutputMessage) isInputItem() {}

func (m *PreviousOutputMessage) Validate() error {
	if m.ID == "" {
		return errors.New("previous output message id is empty")
	}
	if m.Type != "message" {
		return fmt.Errorf("previous output message type = %q", m.Type)
	}
	if m.Role != "assistant" {
		return fmt.Errorf("previous output message role = %q", m.Role)
	}
	// Status is optional on a previous-output history item: real codex resume
	// traffic sends "status": "" (field 2026-08-24). The three sibling
	// input items (FunctionCallInput, FunctionCallOutputInput, ReasoningInput)
	// treat an absent status as legal; a non-empty value that is not a known
	// status is still a typed rejection.
	if m.Status != "" && !ValidStatus(m.Status) {
		return fmt.Errorf("invalid previous output status %q", m.Status)
	}
	return m.Content.Validate()
}

// FunctionCallInput is a function_call input item.
type FunctionCallInput struct {
	ID        string     `json:"id,omitempty"`
	Type      string     `json:"type"`
	Status    ItemStatus `json:"status,omitempty"`
	CallID    string     `json:"call_id"`
	Name      string     `json:"name"`
	Arguments string     `json:"arguments"`
	// Namespace is the optional tool-group qualifier; Name stays the bare child name.
	Namespace string `json:"namespace,omitempty"`
}

func (*FunctionCallInput) isInputItem() {}

func (c *FunctionCallInput) Validate() error {
	if c.Type != "function_call" {
		return fmt.Errorf("function call type = %q", c.Type)
	}
	if c.CallID == "" {
		return errors.New("function call call_id is empty")
	}
	if c.Name == "" {
		return errors.New("function call name is empty")
	}
	if c.Status != "" && !ValidStatus(c.Status) {
		return fmt.Errorf("invalid function call status %q", c.Status)
	}
	// Arguments is whatever text the model produced; it may not be JSON.
	return nil
}

// FunctionOutput is the output arm of a function_call_output item: either a
// plain string or an array of input content parts.
type FunctionOutput struct {
	Text  *string
	Parts InputContentParts
}

// Validate checks the union invariants.
func (o FunctionOutput) Validate() error {
	if o.Text != nil && o.Parts != nil {
		return errors.New("function output has both string and part-list variants")
	}
	if o.Text == nil && o.Parts == nil {
		return errors.New("function output has no selected variant")
	}
	// A function_call_output payload takes input-type parts only: the
	// output_text/refusal arms exist for assistant message history, never
	// for tool results (the typed rejection the
	// union dispatch produced before those arms existed is preserved).
	for i, part := range o.Parts {
		if name := outputPartTypeName(part); name != "" {
			return &wire.UnsupportedTypeError{
				Protocol: "responses",
				Path:     fmt.Sprintf("output[%d].type", i),
				Type:     name,
			}
		}
	}
	for i, part := range o.Parts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("function output part %d: %w", i, err)
		}
	}
	return nil
}

// UnmarshalJSON decodes the string or part-list arm.
func (o *FunctionOutput) UnmarshalJSON(data []byte) error {
	data = wire.TrimSpace(data)
	if len(data) == 0 {
		return errors.New("empty function output")
	}
	if data[0] == '"' {
		var text string
		if err := wire.Decode(data, &text); err != nil {
			return err
		}
		o.Text = &text
		o.Parts = nil
		return nil
	}
	if data[0] == '[' {
		var parts InputContentParts
		if err := json.Unmarshal(data, &parts); err != nil {
			return err
		}
		o.Text = nil
		o.Parts = parts
		return nil
	}
	return errors.New("function output must be a string or input-part array")
}

// MarshalJSON emits the selected arm.
func (o FunctionOutput) MarshalJSON() ([]byte, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if o.Text != nil {
		return json.Marshal(*o.Text)
	}
	return json.Marshal(o.Parts)
}

// FunctionCallOutputInput is a function_call_output input item. An item
// without a call_id answers no call: Codex delivers untrusted context that way
// (codex-rs ResponseItem::FunctionCallOutput), naming its source.
type FunctionCallOutputInput struct {
	ID     string         `json:"id,omitempty"`
	Type   string         `json:"type"`
	Status ItemStatus     `json:"status,omitempty"`
	CallID string         `json:"call_id,omitempty"`
	Name   string         `json:"name,omitempty"`
	Output FunctionOutput `json:"output"`
	// Namespace is the optional tool-group qualifier; Name stays the bare child name.
	Namespace string `json:"namespace,omitempty"`
}

func (*FunctionCallOutputInput) isInputItem() {}

func (o *FunctionCallOutputInput) Validate() error {
	if o.Type != "function_call_output" {
		return fmt.Errorf("function call output type = %q", o.Type)
	}
	if o.CallID == "" && o.Name == "" {
		return errors.New("function call output has neither call_id nor name")
	}
	if o.Status != "" && !ValidStatus(o.Status) {
		return fmt.Errorf("invalid function call output status %q", o.Status)
	}
	return o.Output.Validate()
}

// ReasoningSummary is one summary entry of a reasoning item.
type ReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ReasoningText is one reasoning_text content entry. Signature tolerates an
// explicit null (codex-tui sends it, observed 2026-09-08): null decodes to
// empty and omitempty omits the key from pass-through rendering.
type ReasoningText struct {
	Type      string              `json:"type"`
	Text      string              `json:"text"`
	Signature wire.NullOmitString `json:"signature,omitempty"`
}

// ReasoningInput is a reasoning input item. Codex omits the id when it did not
// store the response (codex-rs ResponseItem::Reasoning). Summary must be present (use an
// empty array); content and encrypted_content are provider-opaque and only
// ever passed through unchanged.
type ReasoningInput struct {
	ID               string              `json:"id,omitempty"`
	Type             string              `json:"type"`
	Status           ItemStatus          `json:"status,omitempty"`
	Summary          []ReasoningSummary  `json:"summary"`
	Content          []ReasoningText     `json:"content,omitempty"`
	EncryptedContent wire.NullOmitString `json:"encrypted_content,omitempty"`
}

func (*ReasoningInput) isInputItem() {}

func (r *ReasoningInput) Validate() error {
	if r.Type != "reasoning" {
		return fmt.Errorf("reasoning item type = %q", r.Type)
	}
	if r.Summary == nil {
		return errors.New("reasoning summary must be present; use an empty array")
	}
	if r.Status != "" && !ValidStatus(r.Status) {
		return fmt.Errorf("invalid reasoning status %q", r.Status)
	}
	for i, summary := range r.Summary {
		if summary.Type != "summary_text" {
			return fmt.Errorf("reasoning summary %d type = %q", i, summary.Type)
		}
	}
	for i, content := range r.Content {
		if content.Type != "reasoning_text" {
			return fmt.Errorf("reasoning content %d type = %q", i, content.Type)
		}
	}
	return nil
}

// CompactionTriggerInput asks the upstream to compact the conversation. The
// official Codex CLI sends it by default (remote_compaction_v2).
type CompactionTriggerInput struct {
	Type string `json:"type"`
}

func (*CompactionTriggerInput) isInputItem() {}

func (c *CompactionTriggerInput) Validate() error {
	if c.Type != "compaction_trigger" {
		return fmt.Errorf("compaction trigger type = %q", c.Type)
	}
	return nil
}

// ConfigurationUpdateInput changes reasoning or text configuration
// mid-conversation.
type ConfigurationUpdateInput struct {
	Type      string          `json:"type"`
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
	Text      json.RawMessage `json:"text,omitempty"`
}

func (*ConfigurationUpdateInput) isInputItem() {}

func (c *ConfigurationUpdateInput) Validate() error {
	if c.Type != "configuration_update" {
		return fmt.Errorf("configuration update type = %q", c.Type)
	}
	return nil
}

// CompactionInput is a server-side compaction item in the input list: an
// opaque sealed payload a previous turn produced. The proxy never interprets
// it; only the upstream that issued it can.
type CompactionInput struct {
	ID               string `json:"id,omitempty"`
	Type             string `json:"type"`
	EncryptedContent string `json:"encrypted_content"`
}

func (*CompactionInput) isInputItem() {}

func (c *CompactionInput) Validate() error {
	if c.Type != "compaction" {
		return fmt.Errorf("compaction input type = %q", c.Type)
	}
	if c.EncryptedContent == "" {
		return errors.New("compaction input encrypted_content is empty")
	}
	return nil
}

// ItemReferenceInput is an item_reference input item.
type ItemReferenceInput struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func (*ItemReferenceInput) isInputItem() {}

func (r *ItemReferenceInput) Validate() error {
	if r.Type != "item_reference" {
		return fmt.Errorf("item reference type = %q", r.Type)
	}
	if r.ID == "" {
		return errors.New("item reference id is empty")
	}
	return nil
}

// InputItems is the item-list arm of the request input union.
// AdditionalToolsInput carries tool definitions inside the input list, the
// shape the Responses-Lite surface requires instead of top-level tools. The
// proxy only renders it: inbound clients cannot send it (there is no decoder
// case), because the canonical IR has no place for tools that are not the
// request's tool list.
type AdditionalToolsInput struct {
	Type  string `json:"type"`
	Role  string `json:"role"`
	ID    string `json:"id,omitempty"`
	Tools []Tool `json:"tools"`
}

func (*AdditionalToolsInput) isInputItem() {}

func (i *AdditionalToolsInput) Validate() error {
	if i.Type != "additional_tools" {
		return fmt.Errorf("additional tools type = %q", i.Type)
	}
	if i.Role != "developer" {
		return fmt.Errorf("additional tools role = %q", i.Role)
	}
	if len(i.Tools) == 0 {
		return errors.New("additional tools carries no tools")
	}
	for index := range i.Tools {
		if err := i.Tools[index].Validate(); err != nil {
			return fmt.Errorf("additional tools[%d]: %w", index, err)
		}
	}
	return nil
}

type InputItems []InputItem

// UnmarshalJSON decodes each item through its tagged variant.
func (items *InputItems) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := wire.Decode(data, &raw); err != nil {
		return err
	}

	out := make(InputItems, 0, len(raw))
	for i, itemData := range raw {
		item, err := DecodeInputItem(itemData)
		if err != nil {
			return fmt.Errorf("input item %d: %w", i, err)
		}
		out = append(out, item)
	}
	*items = out
	return nil
}

// MarshalJSON validates and emits every item.
func (items InputItems) MarshalJSON() ([]byte, error) {
	raw := make([]json.RawMessage, 0, len(items))
	for i, item := range items {
		if item == nil {
			return nil, fmt.Errorf("input item %d is nil", i)
		}
		if err := item.Validate(); err != nil {
			return nil, fmt.Errorf("input item %d: %w", i, err)
		}
		b, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		raw = append(raw, b)
	}
	return json.Marshal(raw)
}

// DecodeInputItem dispatches on the type tag. A message whose role is
// assistant and carries an ID or status is a previous output message; any
// other message is an easy input message. Unknown item types produce a
// wire.UnsupportedTypeError identifying the exact type.
func DecodeInputItem(data []byte) (InputItem, error) {
	// The type tag is OPTIONAL for input items (the easy input message
	// omits it and defaults to "message"), so a type-less OBJECT is legal —
	// only a null or empty payload is corrupt.
	if len(wire.TrimSpace(data)) == 0 || bytes.Equal(wire.TrimSpace(data), []byte("null")) {
		return nil, &wire.DecodeError{
			Kind:    wire.DecodeMissingRequired,
			Path:    "type",
			Message: "input item is null or empty",
		}
	}
	var probe struct {
		Type   string     `json:"type"`
		Role   InputRole  `json:"role"`
		ID     string     `json:"id"`
		Status ItemStatus `json:"status"`
	}
	if err := wire.DecodeTolerant(data, &probe); err != nil {
		return nil, err
	}

	var item InputItem
	switch probe.Type {
	case "", "message":
		if probe.Role == InputRoleAssistant &&
			(probe.ID != "" || probe.Status != "") {
			item = &PreviousOutputMessage{}
		} else {
			item = &EasyInputMessage{}
		}

	case "function_call":
		item = &FunctionCallInput{}

	case "function_call_output":
		item = &FunctionCallOutputInput{}

	case "compaction":
		item = &CompactionInput{}

	case "compaction_trigger":
		item = &CompactionTriggerInput{}

	case "configuration_update":
		item = &ConfigurationUpdateInput{}

	case "reasoning":
		item = &ReasoningInput{}

	case "item_reference":
		item = &ItemReferenceInput{}

	default:
		return nil, &wire.UnsupportedTypeError{
			Protocol: "responses",
			Path:     "input[].type",
			Type:     probe.Type,
		}
	}

	if err := wire.Decode(data, item); err != nil {
		return nil, err
	}
	if err := item.Validate(); err != nil {
		return nil, err
	}
	return item, nil
}
