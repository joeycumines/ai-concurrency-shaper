package transcode

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Canonical IR round-trip analogue (LLM-Rosetta §1/§6.2 preserve vs strip).
// The papers define losslessness only for a DECLARED protected set and only
// when provider metadata is retained; strip mode may legitimately differ.
// This test states the protected set explicitly rather than claiming general
// wire equality, and checks that a continuity miss never fabricates history.

type roundTripProtected struct {
	clientModel string
	texts       []string
	toolIDs     []string
}

func protectedFromCanonical(req CanonicalRequest) roundTripProtected {
	out := roundTripProtected{clientModel: req.ClientModel}
	for _, turn := range req.Turns {
		for _, part := range turn.Parts {
			if p, ok := part.(CanonicalText); ok && p.Text != "" {
				out.texts = append(out.texts, p.Text)
			}
		}
	}
	for _, tool := range req.Tools {
		out.toolIDs = append(out.toolIDs, tool.Name)
	}
	return out
}

// sameProtected compares the declared protected set. Gemini's request body
// carries no model field: the path model is authoritative for that dialect,
// so clientModel is excluded from its round-trip comparison.
func sameProtected(a, b roundTripProtected, compareModel bool) bool {
	if compareModel && a.clientModel != b.clientModel {
		return false
	}
	if len(a.texts) != len(b.texts) || len(a.toolIDs) != len(b.toolIDs) {
		return false
	}
	for i := range a.texts {
		if a.texts[i] != b.texts[i] {
			return false
		}
	}
	for i := range a.toolIDs {
		if a.toolIDs[i] != b.toolIDs[i] {
			return false
		}
	}
	return true
}

// TestCanonicalRoundTripProtectedSet decodes a simple Messages client request
// to canonical IR, renders it to each supported upstream request dialect, and
// verifies that decoding the rendered document back preserves the declared
// protected set (model, text sequence, tool names) or records an exact loss.
func TestCanonicalRoundTripProtectedSet(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hello world"}],"tools":[{"name":"lookup","description":"look it up","input_schema":{"type":"object","properties":{}}}]}`)
	decoded, err := DecodeMessagesRequest(body, permissiveLossPolicy())
	if err != nil {
		t.Fatalf("decode messages request: %v", err)
	}
	original := protectedFromCanonical(decoded.Request)
	if len(original.texts) == 0 {
		t.Fatal("round-trip seed has no protected text")
	}

	policy := permissiveLossPolicy()
	context := &ExchangeContext{
		RequestedClientModel: "m",
		UpstreamModel:        "m",
		IDs:                  NewExchangeIDs(),
		LossPolicy:           policy,
		GeminiSignatures:     NewGeminiSignatureStore(GeminiSignatureConfig{}),
		GeminiSignatureScope: "roundtrip",
	}
	cases := []struct {
		name         string
		compareModel bool
		render       func(CanonicalRequest) ([]byte, error)
		decode       func([]byte) (roundTripProtected, error)
	}{
		{
			name: "messages_to_messages", compareModel: true,
			render: func(req CanonicalRequest) ([]byte, error) {
				data, _, err := RenderMessagesRequest(req, context)
				return data, err
			},
			decode: func(data []byte) (roundTripProtected, error) {
				res, err := DecodeMessagesRequest(data, policy)
				if err != nil {
					return roundTripProtected{}, err
				}
				return protectedFromCanonical(res.Request), nil
			},
		},
		{
			name: "messages_to_responses", compareModel: true,
			render: func(req CanonicalRequest) ([]byte, error) {
				data, _, err := RenderResponsesRequest(req, context)
				return data, err
			},
			decode: func(data []byte) (roundTripProtected, error) {
				res, _, err := DecodeResponsesRequest(data, policy)
				if err != nil {
					return roundTripProtected{}, err
				}
				return protectedFromCanonical(res.Request), nil
			},
		},
		{
			name: "messages_to_gemini", compareModel: false,
			render: func(req CanonicalRequest) ([]byte, error) {
				data, _, err := RenderGeminiRequest(req, context)
				return data, err
			},
			decode: func(data []byte) (roundTripProtected, error) {
				res, _, err := DecodeGeminiRequest(data, policy, UpstreamGemini)
				if err != nil {
					return roundTripProtected{}, err
				}
				return protectedFromCanonical(res.Request), nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := tc.render(decoded.Request)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			var shape map[string]any
			if err := json.Unmarshal(wire, &shape); err != nil {
				t.Fatalf("rendered wire is not JSON: %v", err)
			}
			got, err := tc.decode(wire)
			if err != nil {
				t.Fatalf("decode rendered wire: %v", err)
			}
			if !sameProtected(original, got, tc.compareModel) {
				t.Fatalf("protected set changed across round trip\noriginal: %+v\ngot:      %+v\nwire: %s", original, got, strings.TrimSpace(string(wire)))
			}
		})
	}
}

// TestContinuityMissNeverFabricatesHistory verifies the strip-mode analogue:
// resolving an unknown previous_response_id must leave the request's authored
// turns unchanged and report the miss, never synthesize retained history.
func TestContinuityMissNeverFabricatesHistory(t *testing.T) {
	store := NewContinuityStore(ContinuityConfig{Capacity: 8, TTL: time.Hour})
	// resolveContinuityChain is the production entry point; a miss must return
	// no turns and a false found flag, never synthesized history.
	turns, retained, found := resolveContinuityChain(store, "scope", "resp_unknown")
	if found || retained != 0 || len(turns) != 0 {
		t.Fatalf("continuity miss fabricated history: found=%v retained=%d turns=%d", found, retained, len(turns))
	}
}
