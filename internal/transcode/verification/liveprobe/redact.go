package main

import (
	"encoding/json"
	"strings"
	"time"
)

// Observation is the redacted record written as a testcorpus fixture.
// It never carries raw prompts, model prose, headers, or credentials.
type Observation struct {
	Date            string         `json:"date"`
	Probe           string         `json:"probe"`
	EndpointClass   endpointClass  `json:"endpoint_class"`
	Direction       string         `json:"direction"`
	Model           string         `json:"model"`
	HTTPStatus      int            `json:"http_status"`
	Accepted        bool           `json:"accepted"`
	ErrorMessage    string         `json:"error_message,omitempty"`
	StructuralFacts map[string]any `json:"structural_facts,omitempty"`
	Usage           map[string]any `json:"usage,omitempty"`
}

// scrub replaces every loaded credential with [REDACTED] and truncates long text.
func scrub(s string, secrets []string, maxLen int) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	s = strings.TrimSpace(s)
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return s
}

func extractErrorMessage(body []byte, secrets []string) string {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err == nil {
		if msg, ok := doc["message"].(string); ok && msg != "" {
			return scrub(msg, secrets, 512)
		}
		if errObj, ok := doc["error"].(map[string]any); ok {
			if msg, ok := errObj["message"].(string); ok && msg != "" {
				return scrub(msg, secrets, 512)
			}
		}
		if errStr, ok := doc["error"].(string); ok && errStr != "" {
			return scrub(errStr, secrets, 512)
		}
	}
	return scrub(string(body), secrets, 512)
}

func buildObservation(now time.Time, p probeSpec, status int, body []byte, renderLosses []string, decodeErr error, secrets []string) Observation {
	obs := Observation{
		Date:          now.UTC().Format("2006-01-02"),
		Probe:         p.name,
		EndpointClass: p.endpoint,
		Direction:     p.direction,
		Model:         p.model,
		HTTPStatus:    status,
		Accepted:      status >= 200 && status < 300,
	}
	facts := map[string]any{}
	if len(renderLosses) > 0 {
		facts["render_losses"] = renderLosses
	}
	if !obs.Accepted {
		obs.ErrorMessage = extractErrorMessage(body, secrets)
		if len(facts) > 0 {
			obs.StructuralFacts = facts
		}
		return obs
	}

	if decodeErr != nil {
		facts["response_decoded_ok"] = false
		facts["response_decode_error"] = scrub(decodeErr.Error(), secrets, 256)
	} else if p.decodeResp != nil {
		facts["response_decoded_ok"] = true
	}

	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err == nil {
		extractStructuralFacts(p.endpoint, doc, facts)
		if u := extractUsage(doc); len(u) > 0 {
			obs.Usage = u
		}
	}
	if len(facts) > 0 {
		obs.StructuralFacts = facts
	}
	return obs
}

func extractStructuralFacts(ep endpointClass, doc map[string]any, facts map[string]any) {
	switch ep {
	case endpointGemini:
		cands, _ := doc["candidates"].([]any)
		facts["candidate_count"] = len(cands)
		if len(cands) > 0 {
			if c0, ok := cands[0].(map[string]any); ok {
				if fr, ok := c0["finishReason"].(string); ok {
					facts["finish_reason"] = fr
				}
				if content, ok := c0["content"].(map[string]any); ok {
					parts, _ := content["parts"].([]any)
					facts["part_count"] = len(parts)
					hasSig := false
					hasThought := false
					for _, raw := range parts {
						pm, _ := raw.(map[string]any)
						if sig, ok := pm["thoughtSignature"].(string); ok && sig != "" {
							hasSig = true
						}
						if t, ok := pm["thought"].(bool); ok && t {
							hasThought = true
						}
					}
					facts["has_thought_signature"] = hasSig
					facts["has_thought_part"] = hasThought
				}
			}
		}

	case endpointOpenRouterChat, endpointNVIDIAChat:
		choices, _ := doc["choices"].([]any)
		facts["choice_count"] = len(choices)
		if len(choices) > 0 {
			if c0, ok := choices[0].(map[string]any); ok {
				if fr, ok := c0["finish_reason"].(string); ok {
					facts["finish_reason"] = fr
				}
				if msg, ok := c0["message"].(map[string]any); ok {
					_, hasReasoning := msg["reasoning_content"]
					facts["has_reasoning_content"] = hasReasoning
					if tcs, ok := msg["tool_calls"].([]any); ok {
						facts["tool_call_count"] = len(tcs)
					}
				}
			}
		}

	case endpointOpenRouterResponses, endpointCopilotResponses:
		if st, ok := doc["status"].(string); ok {
			facts["status"] = st
		}
		if out, ok := doc["output"].([]any); ok {
			var types []string
			for _, item := range out {
				if im, ok := item.(map[string]any); ok {
					if t, ok := im["type"].(string); ok {
						types = append(types, t)
					}
				}
			}
			facts["output_item_types"] = types
		}

	case endpointOpenRouterMessages, endpointCopilotMessages:
		if sr, ok := doc["stop_reason"].(string); ok {
			facts["stop_reason"] = sr
		}
		if content, ok := doc["content"].([]any); ok {
			var types []string
			hasEmptyThinkingSig := false
			for _, blk := range content {
				if bm, ok := blk.(map[string]any); ok {
					if t, ok := bm["type"].(string); ok {
						types = append(types, t)
						if t == "thinking" {
							if sig, ok := bm["signature"].(string); ok && sig == "" {
								hasEmptyThinkingSig = true
							}
						}
					}
				}
			}
			facts["content_block_types"] = types
			if hasEmptyThinkingSig {
				facts["thinking_signature_empty"] = true
			}
		}
	}
}

func extractUsage(doc map[string]any) map[string]any {
	for _, key := range []string{"usage", "usageMetadata"} {
		if u, ok := doc[key].(map[string]any); ok {
			out := map[string]any{}
			for k, v := range u {
				switch v.(type) {
				case float64, int, bool, map[string]any:
					out[k] = v
				}
			}
			return out
		}
	}
	return nil
}
