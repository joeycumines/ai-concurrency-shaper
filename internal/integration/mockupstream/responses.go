package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

// OpenAI Responses upstream: independent request validation and
// vendor-shaped JSON/SSE responses.

type responsesErrorEnvelope struct {
	Error responsesErrorBody `json:"error"`
}

type responsesErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    *string `json:"code"`
}

func responsesError(message, typ string, param, code *string) responsesErrorEnvelope {
	return responsesErrorEnvelope{Error: responsesErrorBody{Message: message, Type: typ, Param: param, Code: code}}
}

type responsesSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesReasoningText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesReasoningItem struct {
	ID               string                   `json:"id"`
	Type             string                   `json:"type"`
	Status           string                   `json:"status"`
	Summary          []responsesSummary       `json:"summary"`
	Content          []responsesReasoningText `json:"content,omitempty"`
	EncryptedContent *string                  `json:"encrypted_content,omitempty"`
	Format           json.RawMessage          `json:"format,omitempty"`
}

type responsesOutputText struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

type responsesOutputMessage struct {
	ID      string                `json:"id"`
	Type    string                `json:"type"`
	Role    string                `json:"role"`
	Status  string                `json:"status"`
	Phase   string                `json:"phase,omitempty"`
	Content []responsesOutputText `json:"content"`
}

type responsesFunctionCall struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type responsesCompactionItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	EncryptedContent string `json:"encrypted_content"`
}

type responsesInputDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type responsesOutputDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

type responsesUsage struct {
	InputTokens         int64                   `json:"input_tokens"`
	InputTokensDetails  *responsesInputDetails  `json:"input_tokens_details"`
	OutputTokens        int64                   `json:"output_tokens"`
	OutputTokensDetails *responsesOutputDetails `json:"output_tokens_details"`
	TotalTokens         int64                   `json:"total_tokens"`
}

type responsesIncomplete struct {
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type responsesTransformation struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

type responsesEnvelope struct {
	ID                   string                    `json:"id"`
	Object               string                    `json:"object"`
	CreatedAt            int64                     `json:"created_at"`
	Status               string                    `json:"status"`
	Model                string                    `json:"model"`
	Output               []any                     `json:"output"`
	Error                *responsesErrorBody       `json:"error"`
	IncompleteDetails    *responsesIncomplete      `json:"incomplete_details"`
	Instructions         *string                   `json:"instructions"`
	Metadata             map[string]string         `json:"metadata"`
	ParallelToolCalls    *bool                     `json:"parallel_tool_calls"`
	Temperature          *float64                  `json:"temperature"`
	ToolChoice           any                       `json:"tool_choice"`
	Tools                []any                     `json:"tools"`
	TopP                 *float64                  `json:"top_p"`
	Usage                *responsesUsage           `json:"usage,omitempty"`
	InputTransformations []responsesTransformation `json:"input_transformations,omitempty"`
	XProvider            string                    `json:"x_provider,omitempty"`
}

type responsesEvent struct {
	Type           string             `json:"type"`
	SequenceNumber int                `json:"sequence_number"`
	OutputIndex    *int               `json:"output_index,omitempty"`
	ItemID         string             `json:"item_id,omitempty"`
	Item           any                `json:"item,omitempty"`
	Delta          string             `json:"delta,omitempty"`
	Text           string             `json:"text,omitempty"`
	ContentIndex   *int               `json:"content_index,omitempty"`
	Part           any                `json:"part,omitempty"`
	SummaryIndex   *int               `json:"summary_index,omitempty"`
	Arguments      string             `json:"arguments,omitempty"`
	Response       *responsesEnvelope `json:"response,omitempty"`
}

// responsesTextDeltaEvent carries the logprobs array the official schema
// requires on output-text deltas.
type responsesTextDeltaEvent struct {
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
	OutputIndex    int    `json:"output_index"`
	ItemID         string `json:"item_id"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	Logprobs       []any  `json:"logprobs"`
}

// responsesTextDoneEvent carries the logprobs array required on output-text
// done events.
type responsesTextDoneEvent struct {
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
	OutputIndex    int    `json:"output_index"`
	ItemID         string `json:"item_id"`
	ContentIndex   int    `json:"content_index"`
	Text           string `json:"text"`
	Logprobs       []any  `json:"logprobs"`
}

// ---- request side ----

type responsesRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       json.RawMessage `json:"instructions"`
	Stream             *bool           `json:"stream"`
	Store              *bool           `json:"store"`
	PreviousResponseID *string         `json:"previous_response_id"`
	Include            []string        `json:"include"`
	Tools              []responsesTool `json:"tools"`
	Reasoning          json.RawMessage `json:"reasoning"`
	SafetyIdentifier   *string         `json:"safety_identifier"`
}

type responsesTool struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
}

type responsesInputItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Role             string          `json:"role"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	EncryptedContent *string         `json:"encrypted_content"`
	Content          json.RawMessage `json:"content"`
	Summary          json.RawMessage `json:"summary"`
}

// responsesBehavior is one profile's strictness/emission configuration.
type responsesBehavior struct {
	statelessStore        bool
	rejectReplayedIDs     bool
	requireInclude        bool
	noEncryptedContent    bool
	openResponsesHeader   bool
	providerExtensions    bool
	strictPairs           bool
	safetyIdentifierCheck bool
}

func handleResponsesGPT62Strict(ex *exchange) {
	handleResponses(ex, responsesBehavior{
		statelessStore:        true,
		strictPairs:           true,
		safetyIdentifierCheck: true,
	})
}

func handleResponsesAzureStateless(ex *exchange) {
	handleResponses(ex, responsesBehavior{
		rejectReplayedIDs: true,
	})
}

func handleResponsesMetaIncludeRequired(ex *exchange) {
	handleResponses(ex, responsesBehavior{
		requireInclude: true,
	})
}

func handleResponsesOpenResponsesVLLM(ex *exchange) {
	handleResponses(ex, responsesBehavior{
		noEncryptedContent:  true,
		openResponsesHeader: true,
		providerExtensions:  true,
	})
}

// parseResponsesInput returns the input items (a bare string input becomes one
// user message item).
func parseResponsesInput(raw json.RawMessage) ([]json.RawMessage, error) {
	trimmed := trimJSONSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		quoted, _ := json.Marshal(text)
		return []json.RawMessage{json.RawMessage(`{"role":"user","content":` + string(quoted) + `}`)}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	return items, nil
}

var knownResponsesInputTypes = map[string]bool{
	"":                     true, // easy input message (role + content)
	"message":              true,
	"reasoning":            true,
	"function_call":        true,
	"function_call_output": true,
	"item_reference":       true,
	"compaction":           true,
	// The Codex subscription surface carries tool definitions as an input
	// item (Responses-Lite) instead of the top-level tools field.
	"additional_tools": true,
}

// validateResponsesItems decodes the input items and validates their types,
// rejecting the exchange on the first violation. It reports whether a
// compaction trigger was seen and whether the request survived.
func validateResponsesItems(ex *exchange, items []json.RawMessage) ([]responsesInputItem, bool, bool) {
	decoded := make([]responsesInputItem, len(items))
	hasCompactionTrigger := false
	for i, raw := range items {
		var item responsesInputItem
		if err := json.Unmarshal(raw, &item); err != nil {
			ex.reject(http.StatusBadRequest, "malformed input item", responsesError("Invalid input item: "+err.Error(), "invalid_request_error", new(fmt.Sprintf("input[%d]", i)), new("invalid_value")))
			return nil, false, false
		}
		if !knownResponsesInputTypes[item.Type] {
			if item.Type == "compaction_trigger" {
				hasCompactionTrigger = true
			} else if item.Type == "configuration_update" {
				// Accepted: the scripted mid-conversation change is recorded
				// by the request log itself.
			} else {
				ex.reject(http.StatusBadRequest, "unknown input item type", responsesError(fmt.Sprintf("Invalid value: '%s'. Supported values are ...", item.Type), "invalid_request_error", new(fmt.Sprintf("input[%d].type", i)), new("invalid_value")))
				return nil, false, false
			}
		}
		decoded[i] = item
	}
	return decoded, hasCompactionTrigger, true
}

func handleResponses(ex *exchange, b responsesBehavior) {
	if ex.turn.isError() {
		status := ex.turn.statusOr(http.StatusTooManyRequests)
		body := ex.turn.ErrorBody
		if body == "" {
			typ := "rate_limit_error"
			if status >= 500 {
				typ = "server_error"
			}
			body = fmt.Sprintf(`{"error":{"message":"scripted upstream error %d","type":"%s","param":null,"code":null}}`, status, typ)
		}
		ex.profile.finishRequest(ex.index, "scripted upstream error")
		ex.w.Header().Set("Content-Type", "application/json")
		ex.w.WriteHeader(status)
		_, _ = ex.w.Write([]byte(body))
		ex.profile.markCompleted(ex.index)
		return
	}
	var req responsesRequest
	if err := json.Unmarshal(ex.body, &req); err != nil {
		ex.reject(http.StatusBadRequest, "malformed request JSON", responsesError("malformed request JSON: "+err.Error(), "invalid_request_error", nil, nil))
		return
	}
	if req.Model == "" || len(trimJSONSpace(req.Input)) == 0 || string(trimJSONSpace(req.Input)) == "null" {
		missing := "model"
		if len(trimJSONSpace(req.Input)) == 0 || string(trimJSONSpace(req.Input)) == "null" {
			missing = "input"
		}
		ex.reject(http.StatusBadRequest, "missing required field "+missing, responsesError(missing+": field required", "invalid_request_error", new(missing), nil))
		return
	}
	items, err := parseResponsesInput(req.Input)
	if err != nil {
		ex.reject(http.StatusBadRequest, "invalid input", responsesError("invalid input: "+err.Error(), "invalid_request_error", new("input"), nil))
		return
	}
	if b.statelessStore {
		if req.Store != nil && *req.Store {
			ex.reject(http.StatusBadRequest, "store true on a stateless profile", responsesError("This endpoint is stateless; 'store' must be false.", "invalid_request_error", new("store"), nil))
			return
		}
		if req.PreviousResponseID != nil && *req.PreviousResponseID != "" {
			ex.reject(http.StatusBadRequest, "previous_response_id on a stateless profile", responsesError("Previous response ids are not supported by this endpoint.", "invalid_request_error", new("previous_response_id"), nil))
			return
		}
	}

	convDigest := responsesConversationDigest(items)
	var transformations []responsesTransformation
	dropReplayedReasoning := false
	hasCompactionTrigger := false

	// First pass: validate item types.
	decoded, hasCompactionTrigger, ok := validateResponsesItems(ex, items)
	if !ok {
		return
	}

	// Safety identifier consistency: a changed identifier invalidates every
	// replayed reasoning item.
	if b.safetyIdentifierCheck {
		if prior, ok := ex.profile.safetyIdentifier(convDigest); ok {
			current := ""
			if req.SafetyIdentifier != nil {
				current = *req.SafetyIdentifier
			}
			if prior != current {
				dropReplayedReasoning = true
				// The new identifier becomes the conversation's identity, so
				// reasoning issued under it is not invalidated forever.
				ex.profile.recordSafetyIdentifier(convDigest, current)
				transformations = append(transformations, responsesTransformation{Type: "reasoning_removed", Reason: "end_user_mismatch"})
			}
		} else {
			current := ""
			if req.SafetyIdentifier != nil {
				current = *req.SafetyIdentifier
			}
			ex.profile.recordSafetyIdentifier(convDigest, current)
		}
	}

	for i, item := range decoded {
		if dropReplayedReasoning && item.Type == "reasoning" {
			continue
		}
		switch item.Type {
		case "reasoning":
			if b.rejectReplayedIDs && item.ID != "" {
				ex.reject(http.StatusBadRequest, "replayed reasoning id on a stateless profile", responsesError(
					fmt.Sprintf("Item with id '%s' not found. Items are not persisted when store is set to false.", item.ID),
					"invalid_request_error", new("input"), nil))
				return
			}
			if item.EncryptedContent != nil && *item.EncryptedContent != "" {
				bind := binding([]byte(convDigest))
				if !ex.sim.verifySignature(ex.profile, *item.EncryptedContent, bind) {
					ex.reject(http.StatusBadRequest, "invalid replayed encrypted_content", responsesError(
						"The encrypted reasoning content is invalid or was produced for a different conversation.",
						"invalid_request_error", new(fmt.Sprintf("input[%d].encrypted_content", i)), new("invalid_value")))
					return
				}
			}
			if b.strictPairs {
				if paired := ex.profile.pairedItems(item.ID); len(paired) > 0 {
					present := make(map[string]bool)
					for _, later := range decoded[i+1:] {
						present[later.ID] = true
					}
					for _, id := range paired {
						if !present[id] {
							ex.reject(http.StatusBadRequest, "reasoning item without its paired item", responsesError(
								fmt.Sprintf("Item '%s' of type 'reasoning' was provided without its required following item.", item.ID),
								"invalid_request_error", new("input"), nil))
							return
						}
					}
				}
				if storedPrefix, ok := ex.profile.reasoningPrefix(item.ID); ok {
					current := responsesPrefixDigest(items, i)
					if storedPrefix != current {
						transformations = append(transformations, responsesTransformation{Type: "reasoning_removed", Reason: "prefix_mismatch"})
					}
				}
			}
		case "compaction":
			if item.EncryptedContent != nil && *item.EncryptedContent != "" {
				bind := binding([]byte(convDigest))
				if !ex.sim.verifySignature(ex.profile, *item.EncryptedContent, bind) {
					ex.reject(http.StatusBadRequest, "invalid replayed compaction content", responsesError(
						"The encrypted compaction content is invalid or was produced for a different conversation.",
						"invalid_request_error", new(fmt.Sprintf("input[%d].encrypted_content", i)), new("invalid_value")))
					return
				}
			}
		default:
			if b.strictPairs && !dropReplayedReasoning && item.ID != "" {
				if owner, ok := ex.profile.pairedOwner(item.ID); ok {
					found := false
					for _, earlier := range decoded[:i] {
						if earlier.Type == "reasoning" && earlier.ID == owner {
							found = true
							break
						}
					}
					if !found {
						ex.reject(http.StatusBadRequest, "item without its preceding reasoning item", responsesError(
							fmt.Sprintf("Item '%s' was provided without its required preceding reasoning item.", item.ID),
							"invalid_request_error", new("input"), nil))
						return
					}
				}
			}
		}
	}

	ex.accept()
	resp := &responsesTurnRequest{
		req:             &req,
		items:           items,
		behavior:        b,
		transformations: transformations,
		hasCompaction:   hasCompactionTrigger,
		conversationKey: convDigest,
	}
	ex.responsesRespond(resp)
}

// responsesConversationDigest keys one conversation by its first input item.
func responsesConversationDigest(items []json.RawMessage) string {
	if len(items) == 0 {
		return "empty"
	}
	return fmt.Sprintf("%x", digestOf(items[0]))
}

// responsesPrefixDigest hashes the canonical bytes of items[:upTo].
func responsesPrefixDigest(items []json.RawMessage, upTo int) [32]byte {
	var out [32]byte
	raw := make([]byte, 0, 64)
	for _, item := range items[:upTo] {
		part := digestOf(item)
		raw = append(raw, part[:]...)
	}
	sum := digestOf(raw)
	copy(out[:], sum[:])
	return out
}

// responsesTurnRequest bundles everything one scripted turn needs.
type responsesTurnRequest struct {
	req             *responsesRequest
	items           []json.RawMessage
	behavior        responsesBehavior
	transformations []responsesTransformation
	hasCompaction   bool
	conversationKey string
}

// responsesOutput builds the scripted output items and usage.
func (ex *exchange) responsesOutput(t *responsesTurnRequest) ([]any, responsesUsage) {
	prefix := responsesPrefixDigest(t.items, len(t.items))
	var output []any

	// Reasoning first.
	if ex.turn.Thinking != nil || t.req.Reasoning != nil || ex.turn.Redacted {
		itemID := ex.simID("rs")
		summaryText := "The simulator considered the request."
		if ex.turn.Thinking != nil {
			summaryText = ex.turn.Thinking.Text
		}
		var encrypted *string
		if !t.behavior.noEncryptedContent {
			include := !t.behavior.requireInclude
			for _, inc := range t.req.Include {
				if inc == "reasoning.encrypted_content" {
					include = true
				}
			}
			if include {
				bind := binding([]byte(t.conversationKey))
				sig := ex.sim.issueSignature(ex.profile, bind)
				encrypted = &sig
			}
		}
		item := responsesReasoningItem{
			ID:               itemID,
			Type:             "reasoning",
			Status:           "completed",
			Summary:          []responsesSummary{{Type: "summary_text", Text: summaryText}},
			EncryptedContent: encrypted,
		}
		if t.behavior.noEncryptedContent {
			item.Summary = []responsesSummary{}
			item.Content = []responsesReasoningText{{Type: "reasoning_text", Text: summaryText}}
		}
		if ex.turn.ItemExtension {
			item.Format = json.RawMessage(`"openresponses-v1"`)
		}
		output = append(output, item)
	}

	var followingIDs []string
	reasoningID := ""
	if len(output) > 0 {
		if rs, ok := output[0].(responsesReasoningItem); ok {
			reasoningID = rs.ID
		}
	}

	if ex.turn.Respond == "tool_call" && ex.turn.ToolSelect != nil {
		offered := make([]toolSpec, 0, len(t.req.Tools))
		for _, tool := range t.req.Tools {
			if tool.Type == "function" {
				offered = append(offered, toolSpec{Name: tool.Name, Parameters: tool.Parameters})
			}
		}
		name, args, err := selectTool(ex.turn.ToolSelect, offered)
		if err != nil {
			ex.reject(http.StatusInternalServerError, "scripted tool call failed", map[string]any{
				"error":   "scripted tool call failed: " + err.Error(),
				"offered": toolNames(offered),
			})
			return nil, responsesUsage{}
		}
		argsJSON, _ := json.Marshal(args)
		callID := ex.callID("call", name)
		itemID := ex.simID("fc")
		followingIDs = append(followingIDs, itemID)
		output = append(output, responsesFunctionCall{
			ID:        itemID,
			Type:      "function_call",
			Status:    "completed",
			CallID:    callID,
			Name:      name,
			Arguments: string(argsJSON),
		})
	} else {
		text := ex.turn.Text
		if text == "" {
			text = "The simulator answered the request."
		}
		phases := ex.turn.Phases
		if len(phases) == 0 {
			phases = []string{""}
		}
		for i, phase := range phases {
			content := text
			if i < len(phases)-1 {
				content = "Considering the request."
			}
			itemID := ex.simID("msg", strconv.Itoa(i))
			followingIDs = append(followingIDs, itemID)
			output = append(output, responsesOutputMessage{
				ID:      itemID,
				Type:    "message",
				Role:    "assistant",
				Status:  "completed",
				Phase:   phase,
				Content: []responsesOutputText{{Type: "output_text", Text: content, Annotations: []any{}}},
			})
		}
	}

	if reasoningID != "" && len(followingIDs) > 0 {
		ex.profile.recordPair(reasoningID, followingIDs)
		ex.profile.recordReasoningPrefix(reasoningID, prefix)
	}

	switch ex.turn.Compaction {
	case "threshold", "on_demand":
		cmpID := ex.simID("cmp")
		bind := binding([]byte(t.conversationKey))
		sig := ex.sim.issueSignature(ex.profile, bind)
		output = append(output, responsesCompactionItem{ID: cmpID, Type: "compaction", EncryptedContent: sig})
	}
	if t.hasCompaction && ex.turn.Compaction == "" {
		cmpID := ex.simID("cmp")
		bind := binding([]byte(t.conversationKey))
		sig := ex.sim.issueSignature(ex.profile, bind)
		output = append(output, responsesCompactionItem{ID: cmpID, Type: "compaction", EncryptedContent: sig})
	}

	outputTokens := int64(8 + len(ex.turn.Text)/4)
	usage := responsesUsage{
		InputTokens:         int64(10 + len(ex.body)/64),
		InputTokensDetails:  &responsesInputDetails{CachedTokens: 0},
		OutputTokens:        outputTokens,
		OutputTokensDetails: &responsesOutputDetails{ReasoningTokens: 6},
		TotalTokens:         int64(10+len(ex.body)/64) + outputTokens,
	}
	return output, usage
}

// responsesRespond renders the non-streaming body or the SSE event sequence.
func (ex *exchange) responsesRespond(t *responsesTurnRequest) {
	stream := t.req.Stream != nil && *t.req.Stream
	switch ex.turn.Stream {
	case "force":
		stream = true
	case "forbid":
		stream = false
	}
	output, usage := ex.responsesOutput(t)
	if output == nil && t.turnRejected(ex) {
		return
	}

	envelope := &responsesEnvelope{
		ID:                   ex.simID("resp"),
		Object:               "response",
		CreatedAt:            1710000000,
		Status:               "completed",
		Model:                t.req.Model,
		Output:               output,
		Instructions:         nil,
		Metadata:             map[string]string{},
		ParallelToolCalls:    new(true),
		Temperature:          new(0.7),
		ToolChoice:           "auto",
		Tools:                []any{},
		TopP:                 new(float64(1)),
		Usage:                &usage,
		InputTransformations: t.transformations,
	}
	if t.behavior.providerExtensions {
		envelope.XProvider = "vllm"
	}
	if t.req.Instructions != nil {
		var instructions string
		if err := json.Unmarshal(t.req.Instructions, &instructions); err == nil {
			envelope.Instructions = &instructions
		}
	}
	if ex.turn.Respond == "tool_call" {
		envelope.Status = "completed"
	}

	if !stream {
		if len(output) == 1 && len(t.transformations) == 0 {
			if message, ok := output[0].(responsesOutputMessage); ok && len(message.Content) == 1 {
				if raw, ok := renderFixture(ex.profile.name, "text.json", map[string]string{
					"ID":               fixtureString(envelope.ID),
					"MODEL":            fixtureString(t.req.Model),
					"TEXT":             fixtureString(message.Content[0].Text),
					"INPUT_TOKENS":     itoa(usage.InputTokens),
					"OUTPUT_TOKENS":    itoa(usage.OutputTokens),
					"REASONING_TOKENS": itoa(usage.OutputTokensDetails.ReasoningTokens),
					"TOTAL_TOKENS":     itoa(usage.TotalTokens),
					"CACHED_TOKENS":    itoa(usage.InputTokensDetails.CachedTokens),
				}); ok {
					if t.behavior.openResponsesHeader {
						ex.w.Header().Set("OpenResponses-Version", "2026-10-01")
					}
					ex.writeJSONRaw(http.StatusOK, raw)
					return
				}
			}
		}
		if t.behavior.openResponsesHeader {
			ex.w.Header().Set("OpenResponses-Version", "2026-10-01")
		}
		ex.writeJSON(http.StatusOK, envelope)
		return
	}

	ex.startSSE()
	seq := 0
	emit := func(ev responsesEvent) {
		ev.SequenceNumber = seq
		seq++
		data, err := json.Marshal(ev)
		if err != nil {
			return
		}
		ex.sse(ev.Type, string(data))
	}
	emitPayload := func(name string, payload any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		ex.sse(name, string(data))
	}

	inProgress := *envelope
	inProgress.Status = "in_progress"
	inProgress.Output = []any{}
	inProgress.Usage = nil
	emit(responsesEvent{Type: "response.created", Response: &inProgress})
	emit(responsesEvent{Type: "response.in_progress", Response: &inProgress})
	if ex.turn.RateLimits {
		// Transport telemetry, not a model event: the proxy consumes it and
		// the client must never see it.
		emitPayload("codex.rate_limits", map[string]any{
			"type": "codex.rate_limits", "plan_type": "plus",
			"rate_limits": map[string]any{
				"limit_id":  "codex",
				"primary":   map[string]any{"used_percent": 33.7, "window_minutes": 300},
				"secondary": map[string]any{"used_percent": 6.2, "window_minutes": 10080},
			},
			"credits": map[string]any{"has_credits": false, "unlimited": false, "balance": "0"},
		})
	}
	if ex.turn.InBandStatus != 0 {
		emitPayload("error", map[string]any{
			"type":   "error",
			"status": ex.turn.InBandStatus,
			"error":  map[string]any{"message": "scripted in-band error", "type": "upstream_error"},
		})
		ex.finishStream()
		return
	}

	for outputIndex, item := range output {
		idx := outputIndex
		switch value := item.(type) {
		case responsesReasoningItem:
			incomplete := value
			incomplete.EncryptedContent = nil
			incomplete.Status = "in_progress"
			emit(responsesEvent{Type: "response.output_item.added", OutputIndex: &idx, Item: incomplete})
			if len(value.Summary) > 0 {
				emit(responsesEvent{Type: "response.reasoning_summary_part.added", OutputIndex: &idx, ItemID: value.ID, SummaryIndex: new(0), Part: responsesSummary{Type: "summary_text", Text: ""}})
				for _, chunk := range splitText(value.Summary[0].Text, 2) {
					emit(responsesEvent{Type: "response.reasoning_summary_text.delta", OutputIndex: &idx, ItemID: value.ID, SummaryIndex: new(0), Delta: chunk})
				}
				emit(responsesEvent{Type: "response.reasoning_summary_text.done", OutputIndex: &idx, ItemID: value.ID, SummaryIndex: new(0), Text: value.Summary[0].Text})
				emit(responsesEvent{Type: "response.reasoning_summary_part.done", OutputIndex: &idx, ItemID: value.ID, SummaryIndex: new(0), Part: value.Summary[0]})
			}
			emit(responsesEvent{Type: "response.output_item.done", OutputIndex: &idx, Item: value})
		case responsesOutputMessage:
			added := value
			added.Content = []responsesOutputText{}
			emit(responsesEvent{Type: "response.output_item.added", OutputIndex: &idx, Item: added})
			for ci, part := range value.Content {
				contentIndex := ci
				emit(responsesEvent{Type: "response.content_part.added", OutputIndex: &idx, ItemID: value.ID, ContentIndex: &contentIndex, Part: responsesOutputText{Type: "output_text", Text: "", Annotations: []any{}}})
				for _, chunk := range splitText(part.Text, 2) {
					emitPayload("response.output_text.delta", responsesTextDeltaEvent{
						Type:           "response.output_text.delta",
						SequenceNumber: seq,
						OutputIndex:    idx,
						ItemID:         value.ID,
						ContentIndex:   contentIndex,
						Delta:          chunk,
						Logprobs:       []any{},
					})
					seq++
				}
				emitPayload("response.output_text.done", responsesTextDoneEvent{
					Type:           "response.output_text.done",
					SequenceNumber: seq,
					OutputIndex:    idx,
					ItemID:         value.ID,
					ContentIndex:   contentIndex,
					Text:           part.Text,
					Logprobs:       []any{},
				})
				seq++
				emit(responsesEvent{Type: "response.content_part.done", OutputIndex: &idx, ItemID: value.ID, ContentIndex: &contentIndex, Part: part})
			}
			emit(responsesEvent{Type: "response.output_item.done", OutputIndex: &idx, Item: value})
		case responsesFunctionCall:
			added := value
			added.Arguments = ""
			emit(responsesEvent{Type: "response.output_item.added", OutputIndex: &idx, Item: added})
			emit(responsesEvent{Type: "response.function_call_arguments.delta", OutputIndex: &idx, ItemID: value.ID, Delta: value.Arguments})
			emit(responsesEvent{Type: "response.function_call_arguments.done", OutputIndex: &idx, ItemID: value.ID, Arguments: value.Arguments})
			emit(responsesEvent{Type: "response.output_item.done", OutputIndex: &idx, Item: value})
		case responsesCompactionItem:
			emit(responsesEvent{Type: "response.output_item.added", OutputIndex: &idx, Item: value})
			emit(responsesEvent{Type: "response.output_item.done", OutputIndex: &idx, Item: value})
		}
		if ex.stopped {
			return
		}
	}

	emit(responsesEvent{Type: "response.completed", Response: envelope})
	ex.finishStream()
}

// turnRejected reports whether the turn was already rejected while building output.
func (t *responsesTurnRequest) turnRejected(ex *exchange) bool {
	return ex.profile.requestRejected(ex.index)
}
