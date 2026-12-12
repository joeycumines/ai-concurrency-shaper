package transcode

// Versioned JSON encoding of a continuity chain: the canonical turns a
// previous_response_id resolves to, persisted by the Redis-backed continuity
// store. Every CanonicalPart type is a tagged union member, so a chain
// round-trips without losing a field the next exchange would replay.

import (
	"encoding/json"
	"fmt"
)

// ContinuityCodecVersion is the current document version.
const ContinuityCodecVersion = 1

// continuityRecordDocument is one persisted chain.
type continuityRecordDocument struct {
	Version int              `json:"version"`
	Depth   int              `json:"depth,omitempty"`
	Turns   []continuityTurn `json:"turns"`
}

// continuityTurn is one turn.
type continuityTurn struct {
	Role  string           `json:"role"`
	Parts []continuityPart `json:"parts"`
	// Phase is the Responses message phase; phase_set keeps an empty explicit
	// value distinct from absence.
	Phase    string `json:"phase,omitempty"`
	PhaseSet bool   `json:"phase_set,omitempty"`
}

// continuityPart is one tagged part. Only the fields of its type are set.
type continuityPart struct {
	Type string `json:"type"`

	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`

	MediaType string `json:"media_type,omitempty"`
	URL       string `json:"url,omitempty"`
	Base64    string `json:"base64,omitempty"`
	Detail    string `json:"detail,omitempty"`
	FileID    string `json:"file_id,omitempty"`
	Filename  string `json:"filename,omitempty"`

	ItemID           string          `json:"item_id,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Namespace        string          `json:"namespace,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	ThoughtSignature string          `json:"thought_signature,omitempty"`

	IsError bool             `json:"is_error,omitempty"`
	Parts   []continuityPart `json:"parts,omitempty"`

	Kind  string `json:"kind,omitempty"`
	Data  []byte `json:"data,omitempty"`
	Token string `json:"token,omitempty"`
}

// Continuity part type tags.
const (
	continuityText     = "text"
	continuityRefusal  = "refusal"
	continuityThinking = "thinking"
	continuityImage    = "image"
	continuityDocument = "document"
	continuityCall     = "call"
	continuityResult   = "result"
	continuityReason   = "reasoning"
)

// EncodeContinuityTurns serializes a chain for storage with its resolution
// depth.
func EncodeContinuityTurns(turns []CanonicalTurn, depth int) ([]byte, error) {
	doc := continuityRecordDocument{Version: ContinuityCodecVersion, Depth: depth}
	for _, turn := range turns {
		encoded := continuityTurn{Role: string(turn.Role), Phase: turn.Phase.Value, PhaseSet: turn.Phase.Set}
		for _, part := range turn.Parts {
			value, err := encodeContinuityPart(part)
			if err != nil {
				return nil, err
			}
			encoded.Parts = append(encoded.Parts, value)
		}
		doc.Turns = append(doc.Turns, encoded)
	}
	return json.Marshal(doc)
}

// encodeContinuityPart converts one canonical part to its tagged form.
func encodeContinuityPart(part CanonicalPart) (continuityPart, error) {
	switch value := part.(type) {
	case CanonicalText:
		return continuityPart{Type: continuityText, Text: value.Text}, nil
	case CanonicalRefusal:
		return continuityPart{Type: continuityRefusal, Text: value.Text}, nil
	case CanonicalThinkingPart:
		return continuityPart{Type: continuityThinking, Text: value.Text, Signature: value.Signature}, nil
	case CanonicalImage:
		return continuityPart{Type: continuityImage, MediaType: value.MediaType, URL: value.URL, Base64: value.Base64, Detail: value.Detail}, nil
	case CanonicalDocument:
		return continuityPart{Type: continuityDocument, MediaType: value.MediaType, URL: value.URL, Base64: value.Base64, FileID: value.FileID, Filename: value.Filename}, nil
	case CanonicalFunctionCall:
		return continuityPart{
			Type: continuityCall, ItemID: value.ItemID, CallID: value.CallID, Name: value.Name,
			Namespace: value.Namespace, Arguments: value.Arguments, ThoughtSignature: value.ThoughtSignature,
		}, nil
	case CanonicalFunctionResult:
		encoded := continuityPart{Type: continuityResult, CallID: value.CallID, IsError: value.IsError}
		for _, nested := range value.Parts {
			part, err := encodeContinuityPart(nested)
			if err != nil {
				return continuityPart{}, err
			}
			encoded.Parts = append(encoded.Parts, part)
		}
		return encoded, nil
	case CanonicalReasoning:
		return continuityPart{Type: continuityReason, Kind: string(value.Kind), Data: value.Data, Token: value.Token}, nil
	default:
		return continuityPart{}, fmt.Errorf("continuity codec: unhandled part type %T", part)
	}
}

// DecodeContinuityTurns restores a chain and its depth, refusing unknown
// versions or types.
func DecodeContinuityTurns(data []byte) ([]CanonicalTurn, int, error) {
	var doc continuityRecordDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, 0, fmt.Errorf("continuity codec: %w", err)
	}
	if doc.Version != ContinuityCodecVersion {
		return nil, 0, fmt.Errorf("continuity codec: unsupported version %d", doc.Version)
	}
	turns := make([]CanonicalTurn, 0, len(doc.Turns))
	for _, encoded := range doc.Turns {
		turn := CanonicalTurn{
			Role:  CanonicalRole(encoded.Role),
			Phase: Optional[string]{Value: encoded.Phase, Set: encoded.PhaseSet},
		}
		for _, part := range encoded.Parts {
			decoded, err := decodeContinuityPart(part)
			if err != nil {
				return nil, 0, err
			}
			turn.Parts = append(turn.Parts, decoded)
		}
		turns = append(turns, turn)
	}
	return turns, doc.Depth, nil
}

// decodeContinuityPart restores one tagged part.
func decodeContinuityPart(part continuityPart) (CanonicalPart, error) {
	switch part.Type {
	case continuityText:
		return CanonicalText{Text: part.Text}, nil
	case continuityRefusal:
		return CanonicalRefusal{Text: part.Text}, nil
	case continuityThinking:
		return CanonicalThinkingPart{Text: part.Text, Signature: part.Signature}, nil
	case continuityImage:
		return CanonicalImage{MediaType: part.MediaType, URL: part.URL, Base64: part.Base64, Detail: part.Detail}, nil
	case continuityDocument:
		return CanonicalDocument{MediaType: part.MediaType, URL: part.URL, Base64: part.Base64, FileID: part.FileID, Filename: part.Filename}, nil
	case continuityCall:
		return CanonicalFunctionCall{
			ItemID: part.ItemID, CallID: part.CallID, Name: part.Name, Namespace: part.Namespace,
			Arguments: part.Arguments, ThoughtSignature: part.ThoughtSignature,
		}, nil
	case continuityResult:
		result := CanonicalFunctionResult{CallID: part.CallID, IsError: part.IsError}
		for _, nested := range part.Parts {
			decoded, err := decodeContinuityPart(nested)
			if err != nil {
				return nil, err
			}
			result.Parts = append(result.Parts, decoded)
		}
		return result, nil
	case continuityReason:
		return CanonicalReasoning{Token: part.Token, Kind: reasoningFamily(part.Kind), Data: part.Data}, nil
	default:
		return nil, fmt.Errorf("continuity codec: unknown part type %q", part.Type)
	}
}
