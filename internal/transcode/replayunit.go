package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// ReplayRecordKind is the closed one-byte kind of a replay record. Each kind
// carries the reasoning artifact of one upstream dialect and restores it to
// the same dialect on replay.
type ReplayRecordKind uint8

const (
	ReplayAnthropicThinking         ReplayRecordKind = 1
	ReplayAnthropicRedactedThinking ReplayRecordKind = 2
	ReplayResponsesReasoning        ReplayRecordKind = 3
	ReplayResponsesCompaction       ReplayRecordKind = 4
	ReplayResponsesMessagePhase     ReplayRecordKind = 5
	ReplayGeminiSignedPart          ReplayRecordKind = 6
	ReplayGeminiCallSignature       ReplayRecordKind = 7
	ReplayInteractionsThoughtStep   ReplayRecordKind = 8
	ReplayInteractionsStepSignature ReplayRecordKind = 9
	ReplayAnthropicCompaction       ReplayRecordKind = 10
	ReplayChatReasoningText         ReplayRecordKind = 11
	ReplayChatReasoningDetails      ReplayRecordKind = 12
	ReplayChatExtraContentSignature ReplayRecordKind = 13
	ReplayInteractionsProviderStep  ReplayRecordKind = 14
)

// recordSpec is the closed field table of one record kind: fieldID values that
// must be present, and those that may be.
type recordSpec struct {
	required []uint8
	optional []uint8
}

// replayRecordSpecs is the authority on which fields a kind carries. A field
// not listed for its kind is malformed, and a required one missing is
// malformed.
var replayRecordSpecs = map[ReplayRecordKind]recordSpec{
	ReplayAnthropicThinking:         {required: []uint8{1}, optional: []uint8{2}},
	ReplayAnthropicRedactedThinking: {required: []uint8{1}},
	ReplayResponsesReasoning:        {required: []uint8{1, 2}},
	ReplayResponsesCompaction:       {required: []uint8{2}, optional: []uint8{1}},
	ReplayResponsesMessagePhase:     {required: []uint8{1}},
	ReplayGeminiSignedPart:          {required: []uint8{1}, optional: []uint8{2, 3}},
	ReplayGeminiCallSignature:       {required: []uint8{1}},
	ReplayInteractionsThoughtStep:   {required: []uint8{1}, optional: []uint8{2}},
	ReplayInteractionsStepSignature: {required: []uint8{1}, optional: []uint8{2}},
	ReplayAnthropicCompaction:       {optional: []uint8{1, 2, 3}},
	ReplayChatReasoningText:         {required: []uint8{1, 2}},
	ReplayChatReasoningDetails:      {required: []uint8{1}},
	ReplayChatExtraContentSignature: {required: []uint8{1, 2}},
	ReplayInteractionsProviderStep:  {required: []uint8{1}},
}

// registered reports whether this build knows the kind.
func (k ReplayRecordKind) registered() bool {
	_, ok := replayRecordSpecs[k]
	return ok
}

// validate checks one record's field set against its kind's table.
func (k ReplayRecordKind) validate(fields ReplayFields) error {
	spec, ok := replayRecordSpecs[k]
	if !ok {
		return fmt.Errorf("record kind %d is not registered in this build", k)
	}
	for id := range fields {
		allowed := false
		for _, want := range spec.required {
			if id == want {
				allowed = true
			}
		}
		for _, want := range spec.optional {
			if id == want {
				allowed = true
			}
		}
		if !allowed {
			return fmt.Errorf("record kind %d carries undefined field %d", k, id)
		}
	}
	for _, want := range spec.required {
		if _, present := fields[want]; !present {
			return fmt.Errorf("record kind %d is missing required field %d", k, want)
		}
	}
	return nil
}

// ReplayFields carries a record's field payloads by their one-byte fieldID.
type ReplayFields map[uint8][]byte

// Get returns one field's bytes.
func (f ReplayFields) Get(id uint8) ([]byte, bool) {
	data, ok := f[id]
	return data, ok
}

// ReplayAnchor places a record in the conversation so restoration targets the
// exact call, part, message or step it came from. Anchors are encoded with
// CanonicalJSON: sorted keys and omitted empty fields.
type ReplayAnchor struct {
	TurnPos    int    `json:"turn_pos,omitempty"`
	CallID     string `json:"call_id,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	FnName     string `json:"fn_name,omitempty"`
	ArgsSHA256 string `json:"args_sha256,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
	// PairedItemIDs lists the actual upstream ids of the sibling output items
	// that immediately followed the anchored item.
	PairedItemIDs []string `json:"paired_item_ids,omitempty"`
	// PairedItemTypes lists the item type of each paired id. An anchor without
	// it still decodes; its ids name no known type, so none is restored.
	PairedItemTypes []string `json:"paired_item_types,omitempty"`
	Phase           string   `json:"phase,omitempty"`
	// MsgOrdinal is a pointer because ordinal zero is meaningful.
	MsgOrdinal      *int   `json:"msg_ordinal,omitempty"`
	HasText         bool   `json:"has_text,omitempty"`
	Thought         bool   `json:"thought,omitempty"`
	TextInContent   bool   `json:"text_in_content,omitempty"`
	StepType        string `json:"step_type,omitempty"`
	StepID          string `json:"step_id,omitempty"`
	GeminiTextBytes *int   `json:"gemini_text_bytes,omitempty"`
	GeminiCalls     *int   `json:"gemini_calls,omitempty"`
}

// setPairedItems records the sibling items that followed the anchored item.
func (a *ReplayAnchor) setPairedItems(items []pairedItemID) {
	a.PairedItemIDs, a.PairedItemTypes = nil, nil
	for _, item := range items {
		a.PairedItemIDs = append(a.PairedItemIDs, item.ID)
		a.PairedItemTypes = append(a.PairedItemTypes, item.Type)
	}
}

// pairedItems returns the recorded sibling items. The type is empty when the
// anchor does not record it.
func (a ReplayAnchor) pairedItems() []pairedItemID {
	items := make([]pairedItemID, len(a.PairedItemIDs))
	for i, id := range a.PairedItemIDs {
		items[i].ID = id
		if i < len(a.PairedItemTypes) {
			items[i].Type = a.PairedItemTypes[i]
		}
	}
	return items
}

// callKey returns the identity of the tool call the anchor names.
func (a ReplayAnchor) callKey() GeminiSignatureKey {
	return GeminiSignatureKey{CallID: a.CallID, Namespace: a.Namespace, Function: a.FnName, ArgsSHA256: a.ArgsSHA256}
}

// Encode returns the canonical JSON bytes stored inside a record.
func (a ReplayAnchor) Encode() ([]byte, error) {
	return CanonicalJSONValue(anchorMembers(a))
}

// anchorMembers converts the anchor to the generic value CanonicalJSON sorts
// and encodes, dropping empty fields exactly as the anchor grammar specifies.
func anchorMembers(a ReplayAnchor) map[string]any {
	members := map[string]any{}
	put := func(key string, value any) { members[key] = value }
	if a.TurnPos != 0 {
		put("turn_pos", json.Number(strconv.Itoa(a.TurnPos)))
	}
	if a.CallID != "" {
		put("call_id", a.CallID)
	}
	if a.Namespace != "" {
		put("namespace", a.Namespace)
	}
	if a.FnName != "" {
		put("fn_name", a.FnName)
	}
	if a.ArgsSHA256 != "" {
		put("args_sha256", a.ArgsSHA256)
	}
	if a.ItemID != "" {
		put("item_id", a.ItemID)
	}
	if len(a.PairedItemIDs) > 0 {
		items := make([]any, len(a.PairedItemIDs))
		for i, id := range a.PairedItemIDs {
			items[i] = id
		}
		put("paired_item_ids", items)
	}
	if len(a.PairedItemTypes) > 0 {
		types := make([]any, len(a.PairedItemTypes))
		for i, itemType := range a.PairedItemTypes {
			types[i] = itemType
		}
		put("paired_item_types", types)
	}
	if a.Phase != "" {
		put("phase", a.Phase)
	}
	if a.MsgOrdinal != nil {
		put("msg_ordinal", json.Number(strconv.Itoa(*a.MsgOrdinal)))
	}
	if a.HasText {
		put("has_text", true)
	}
	if a.Thought {
		put("thought", true)
	}
	if a.TextInContent {
		put("text_in_content", true)
	}
	if a.StepType != "" {
		put("step_type", a.StepType)
	}
	if a.StepID != "" {
		put("step_id", a.StepID)
	}
	if a.GeminiTextBytes != nil {
		put("gemini_text_bytes", json.Number(strconv.Itoa(*a.GeminiTextBytes)))
	}
	if a.GeminiCalls != nil {
		put("gemini_calls", json.Number(strconv.Itoa(*a.GeminiCalls)))
	}
	return members
}

// DecodeReplayAnchor parses canonical anchor bytes. The bytes must be exactly
// the canonical encoding, so a record cannot smuggle a non-canonical anchor.
func DecodeReplayAnchor(raw []byte) (ReplayAnchor, error) {
	var a ReplayAnchor
	canonical, err := CanonicalJSON(raw)
	if err != nil {
		return a, fmt.Errorf("anchor: %w", err)
	}
	if string(canonical) != string(raw) {
		return a, fmt.Errorf("anchor: not canonical JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&a); err != nil {
		return a, fmt.Errorf("anchor: %w", err)
	}
	if (a.GeminiTextBytes == nil) != (a.GeminiCalls == nil) || (a.GeminiTextBytes != nil && (*a.GeminiTextBytes < 0 || *a.GeminiCalls < 0)) {
		return ReplayAnchor{}, fmt.Errorf("anchor: invalid Gemini carrier position")
	}
	if len(a.PairedItemTypes) != 0 && len(a.PairedItemTypes) != len(a.PairedItemIDs) {
		return ReplayAnchor{}, fmt.Errorf("anchor: %d paired item types for %d paired item ids", len(a.PairedItemTypes), len(a.PairedItemIDs))
	}
	return a, nil
}

// ReplayUnit is one decoded replay record: its kind, the anchor that places
// it, and its fields with each field's original base64 encoding tag.
type ReplayUnit struct {
	Kind    ReplayRecordKind
	Anchor  ReplayAnchor
	Fields  ReplayFields
	EncTags map[uint8]byte
}

// field returns one field's bytes and encoding tag.
func (u ReplayUnit) field(id uint8) ([]byte, byte) {
	tag, ok := u.EncTags[id]
	if !ok {
		tag = EnvelopeEncodingUTF8
	}
	return u.Fields[id], tag
}

// setField stores one field with its encoding tag.
func (u *ReplayUnit) setField(id uint8, encTag byte, data []byte) {
	if u.Fields == nil {
		u.Fields = ReplayFields{}
	}
	if u.EncTags == nil {
		u.EncTags = map[uint8]byte{}
	}
	u.Fields[id] = data
	u.EncTags[id] = encTag
}
