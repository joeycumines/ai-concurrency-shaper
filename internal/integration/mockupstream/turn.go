package main

// thinking is a scripted reasoning block.
type thinking struct {
	Text    string `json:"text"`
	Display string `json:"display,omitempty"` // omitted (default) | summarized | updates
}

// toolSelect chooses a tool from the CURRENT request's tool list by ordered
// candidate name and builds its arguments from the declared schema.
type toolSelect struct {
	Candidates []string       `json:"candidates"`
	Args       map[string]any `json:"args"`
}

// turn is one scripted upstream answer. Turns are consumed one per upstream
// request; an exhausted script answers defaultTurn().
type turn struct {
	Respond               string      `json:"respond,omitempty"` // text (default) | tool_call | error
	Text                  string      `json:"text,omitempty"`
	Thinking              *thinking   `json:"thinking,omitempty"`
	Redacted              bool        `json:"redacted,omitempty"`
	ToolSelect            *toolSelect `json:"toolSelect,omitempty"`
	Compaction            string      `json:"compaction,omitempty"` // threshold | on_demand
	ContinuationHops      int         `json:"continuationHops,omitempty"`
	EmptyThinkingHop      bool        `json:"emptyThinkingHop,omitempty"`
	InlineData            bool        `json:"inlineData,omitempty"`
	Phases                []string    `json:"phases,omitempty"`
	HoldAfterChunk        int         `json:"holdAfterChunk,omitempty"`
	Status                int         `json:"status,omitempty"`
	ErrorBody             string      `json:"errorBody,omitempty"`
	LlamaReasoningFormat  string      `json:"llamaReasoningFormat,omitempty"` // deepseek | deepseek-legacy | none
	Stream                string      `json:"stream,omitempty"`               // auto (default) | force | forbid
	ItemExtension         bool        `json:"itemExtension,omitempty"`
	PlaceholderAcceptance string      `json:"placeholderAcceptance,omitempty"` // raw | base64 | both
	RequireRotatedAuth    bool        `json:"requireRotatedAuth,omitempty"`
	FinishReason          string      `json:"finishReason,omitempty"`
	ProviderSteps         []string    `json:"providerSteps,omitempty"`
	EmptyToolCalls        bool        `json:"emptyToolCalls,omitempty"`
	// InBandStatus scripts an SSE error frame carrying this status after the
	// response committed, the shape the subscription backend uses.
	InBandStatus int `json:"inBandStatus,omitempty"`
	// RateLimits scripts an in-band codex.rate_limits telemetry frame, the
	// quota shape the subscription backend sends alongside inference.
	RateLimits bool `json:"rateLimits,omitempty"`
	// MalformedFrame scripts an invalid WebSocket text frame in place of a
	// generation reply.
	MalformedFrame bool `json:"malformedFrame,omitempty"`

	// continuationHop is runtime-only: set on the copy handed to a request
	// that answers a Gemini CONTINUATION hop.
	continuationHop bool
}

func defaultTurn() turn {
	return turn{Respond: "text", Text: "default upstream reply"}
}

// continuationHop marks a runtime copy of a turn that answers with a
// CONTINUATION hop (never serialized in scripts).
func (t turn) continuationHopSet() bool { return t.continuationHop }

// isError reports whether the turn scripts an HTTP error.
func (t turn) isError() bool { return t.Respond == "error" }

// statusOr returns the scripted status or a default.
func (t turn) statusOr(def int) int {
	if t.Status != 0 {
		return t.Status
	}
	return def
}
