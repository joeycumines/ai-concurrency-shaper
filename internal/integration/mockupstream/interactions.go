package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Gemini Interactions upstream: independent request validation and
// vendor-shaped JSON/SSE interaction resources.

type interactionsError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type interactionsErrorBody struct {
	Error interactionsError `json:"error"`
}

func interactionsErrorEnvelope(code, message string) interactionsErrorBody {
	return interactionsErrorBody{Error: interactionsError{Code: code, Message: message}}
}

type interactionsContent struct {
	Type string  `json:"type"`
	Text *string `json:"text,omitempty"`
}

type interactionsStep struct {
	Type      string                `json:"type"`
	Content   []interactionsContent `json:"content,omitempty"`
	Signature string                `json:"signature,omitempty"`
	Summary   []interactionsContent `json:"summary,omitempty"`
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Arguments json.RawMessage       `json:"arguments,omitempty"`
	CallID    string                `json:"call_id,omitempty"`
	Result    json.RawMessage       `json:"result,omitempty"`
}

type interactionsUsage struct {
	TotalInputTokens   *int64 `json:"total_input_tokens,omitempty"`
	TotalCachedTokens  *int64 `json:"total_cached_tokens,omitempty"`
	TotalOutputTokens  *int64 `json:"total_output_tokens,omitempty"`
	TotalThoughtTokens *int64 `json:"total_thought_tokens,omitempty"`
	TotalTokens        *int64 `json:"total_tokens,omitempty"`
}

type interactionsInteraction struct {
	ID                string             `json:"id"`
	Object            string             `json:"object,omitempty"`
	Model             string             `json:"model,omitempty"`
	Status            string             `json:"status"`
	Created           string             `json:"created,omitempty"`
	Updated           string             `json:"updated,omitempty"`
	Steps             []interactionsStep `json:"steps,omitempty"`
	Usage             *interactionsUsage `json:"usage,omitempty"`
	ContinuationToken string             `json:"continuation_token,omitempty"`
}

type interactionsEvent struct {
	EventType     string                   `json:"event_type"`
	EventID       string                   `json:"event_id,omitempty"`
	Interaction   *interactionsInteraction `json:"interaction,omitempty"`
	InteractionID string                   `json:"interaction_id,omitempty"`
	Status        string                   `json:"status,omitempty"`
	Index         *int                     `json:"index,omitempty"`
	Step          *interactionsStep        `json:"step,omitempty"`
	Delta         any                      `json:"delta,omitempty"`
	Usage         *interactionsUsage       `json:"usage,omitempty"`
}

type interactionsTextDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type interactionsSignatureDelta struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

type interactionsSummaryDelta struct {
	Type    string               `json:"type"`
	Content *interactionsContent `json:"content,omitempty"`
}

// ---- request side ----

type interactionsRequest struct {
	Model             string             `json:"model"`
	Input             json.RawMessage    `json:"input"`
	SystemInstruction *string            `json:"system_instruction"`
	Tools             []interactionsTool `json:"tools"`
	Store             *bool              `json:"store"`
	Stream            *bool              `json:"stream"`
	ContinuationToken json.RawMessage    `json:"continuation_token"`
}

type interactionsTool struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
}

type interactionsInputStep struct {
	Type      string                `json:"type"`
	Signature *string               `json:"signature"`
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Arguments json.RawMessage       `json:"arguments"`
	CallID    string                `json:"call_id"`
	Result    json.RawMessage       `json:"result"`
	Summary   []interactionsContent `json:"summary"`
	Content   []interactionsContent `json:"content"`
}

// interactionsBehavior is one profile's strictness/emission configuration.
type interactionsBehavior struct {
	allowFunctionStepSignatures bool
	emitFunctionStepSignatures  bool
	emitProviderStepSignatures  bool
	verifyReplayedSignatures    bool
}

func handleInteractionsCloud(ex *exchange) {
	handleInteractions(ex, interactionsBehavior{
		allowFunctionStepSignatures: true,
		emitFunctionStepSignatures:  true,
		emitProviderStepSignatures:  true,
		verifyReplayedSignatures:    true,
	})
}

func handleInteractionsDeveloper(ex *exchange) {
	handleInteractions(ex, interactionsBehavior{
		allowFunctionStepSignatures: false,
		emitFunctionStepSignatures:  false,
		emitProviderStepSignatures:  true,
		verifyReplayedSignatures:    true,
	})
}

// interactionsInputSteps decodes the input (a string or a step array).
func interactionsInputSteps(raw json.RawMessage) ([]json.RawMessage, error) {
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
		return []json.RawMessage{json.RawMessage(`{"type":"user_input","content":[{"type":"text","text":` + string(quoted) + `}]}`)}, nil
	}
	var steps []json.RawMessage
	if err := json.Unmarshal(trimmed, &steps); err != nil {
		return nil, err
	}
	return steps, nil
}

func handleInteractions(ex *exchange, b interactionsBehavior) {
	var req interactionsRequest
	if err := json.Unmarshal(ex.body, &req); err != nil {
		ex.reject(http.StatusBadRequest, "malformed request JSON", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid JSON payload received."))
		return
	}
	if req.Model == "" || len(trimJSONSpace(req.Input)) == 0 || string(trimJSONSpace(req.Input)) == "null" {
		missing := "model"
		if len(trimJSONSpace(req.Input)) == 0 || string(trimJSONSpace(req.Input)) == "null" {
			missing = "input"
		}
		ex.reject(http.StatusBadRequest, "missing required field "+missing, interactionsErrorEnvelope("INVALID_ARGUMENT", missing+": field required"))
		return
	}
	if req.Store != nil && *req.Store {
		ex.reject(http.StatusBadRequest, "store true on the Interactions upstream", interactionsErrorEnvelope("INVALID_ARGUMENT", "store must be false; send the full conversation in input"))
		return
	}
	steps, err := interactionsInputSteps(req.Input)
	if err != nil {
		ex.reject(http.StatusBadRequest, "invalid input", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid input."))
		return
	}
	for i, raw := range steps {
		var step interactionsInputStep
		if err := json.Unmarshal(raw, &step); err != nil {
			ex.reject(http.StatusBadRequest, "malformed input step", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid input step."))
			return
		}
		switch step.Type {
		case "function_call", "function_result":
			if step.Signature != nil && !b.allowFunctionStepSignatures {
				ex.reject(http.StatusBadRequest, "function step signature on developer profile", interactionsErrorEnvelope("INVALID_ARGUMENT",
					fmt.Sprintf("Invalid JSON payload received. Unknown name \"signature\" at 'input[%d]'", i)))
				return
			}
			if step.Signature != nil && b.verifyReplayedSignatures {
				var bind []byte
				if step.Type == "function_call" {
					bind = binding([]byte("call"), []byte(step.ID), []byte(step.Name), canonicalJSON(mustDecodeAny(step.Arguments)))
				} else {
					bind = binding([]byte("result"), []byte(step.CallID), canonicalJSON(mustDecodeAny(step.Result)))
				}
				if !ex.sim.verifySignature(ex.profile, *step.Signature, bind) {
					ex.reject(http.StatusBadRequest, "invalid replayed step signature", interactionsErrorEnvelope("INVALID_ARGUMENT", "The step signature is invalid."))
					return
				}
			}
		case "thought":
			if step.Signature != nil && b.verifyReplayedSignatures {
				bind := binding([]byte("thought"), []byte(stepText(step.Summary)))
				if !ex.sim.verifySignature(ex.profile, *step.Signature, bind) {
					ex.reject(http.StatusBadRequest, "invalid replayed thought signature", interactionsErrorEnvelope("INVALID_ARGUMENT", "The thought signature is invalid."))
					return
				}
			}
		default:
			if step.Signature != nil && b.verifyReplayedSignatures {
				bind := binding([]byte("provider"), []byte(step.Type), []byte(stepText(step.Content)))
				if !ex.sim.verifySignature(ex.profile, *step.Signature, bind) {
					ex.reject(http.StatusBadRequest, "invalid replayed provider signature", interactionsErrorEnvelope("INVALID_ARGUMENT", "The step signature is invalid."))
					return
				}
			}
		}
	}

	continuationToken := ""
	if raw := trimJSONSpace(req.ContinuationToken); len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &continuationToken); err != nil {
			ex.reject(http.StatusBadRequest, "malformed continuation_token", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid continuation token."))
			return
		}
	}
	if continuationToken != "" {
		canonical, err := geminiCanonicalRequest(ex.body)
		if err != nil {
			ex.reject(http.StatusBadRequest, "malformed request JSON", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid JSON payload received."))
			return
		}
		original, hop, ok := ex.profile.continuation()
		if !ok || string(original) != string(canonical) {
			ex.reject(http.StatusBadRequest, "continuation request does not match the original", interactionsErrorEnvelope("INVALID_ARGUMENT", "continuation request does not match the original request"))
			return
		}
		bind := binding([]byte("interactions-continuation"), []byte(fmt.Sprint(hop)), canonical)
		if !ex.sim.verifySignature(ex.profile, continuationToken, bind) {
			ex.reject(http.StatusBadRequest, "invalid continuation_token", interactionsErrorEnvelope("INVALID_ARGUMENT", "Invalid continuation token."))
			return
		}
		ex.profile.setContinuationHop(hop + 1)
	} else {
		canonical, err := geminiCanonicalRequest(ex.body)
		if err == nil {
			ex.profile.recordContinuation(canonical)
		}
	}

	ex.accept()
	ex.interactionsRespond(&req, b)
}

func stepText(contents []interactionsContent) string {
	var out strings.Builder
	for _, content := range contents {
		if content.Text != nil {
			out.WriteString(*content.Text)
		}
	}
	return out.String()
}

// interactionsRespond renders the scripted interaction.
func (ex *exchange) interactionsRespond(req *interactionsRequest, b interactionsBehavior) {
	stream := req.Stream != nil && *req.Stream
	switch ex.turn.Stream {
	case "force":
		stream = true
	case "forbid":
		stream = false
	}

	if ex.turn.isError() {
		status := ex.turn.statusOr(http.StatusTooManyRequests)
		body := ex.turn.ErrorBody
		if body == "" {
			body = `{"error":{"code":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted."}}`
		}
		ex.profile.finishRequest(ex.index, "scripted upstream error")
		ex.w.Header().Set("Content-Type", "application/json")
		ex.w.WriteHeader(status)
		_, _ = ex.w.Write([]byte(body))
		ex.profile.markCompleted(ex.index)
		return
	}

	var steps []interactionsStep
	if ex.turn.Thinking != nil {
		summary := []interactionsContent{{Type: "text", Text: new(ex.turn.Thinking.Text)}}
		sig := ex.sim.issueSignature(ex.profile, binding([]byte("thought"), []byte(ex.turn.Thinking.Text)))
		steps = append(steps, interactionsStep{Type: "thought", Signature: sig, Summary: summary})
	}
	offered := make([]toolSpec, 0)
	for _, tool := range req.Tools {
		if tool.Type == "function" {
			offered = append(offered, toolSpec{Name: tool.Name, Parameters: tool.Parameters})
		}
	}
	if ex.turn.Respond == "tool_call" && ex.turn.ToolSelect != nil {
		name, args, err := selectTool(ex.turn.ToolSelect, offered)
		if err != nil {
			ex.reject(http.StatusInternalServerError, "scripted tool call failed", map[string]any{
				"error":   "scripted tool call failed: " + err.Error(),
				"offered": toolNames(offered),
			})
			return
		}
		argsJSON, _ := json.Marshal(args)
		step := interactionsStep{Type: "function_call", ID: ex.simID("fc"), Name: name, Arguments: argsJSON}
		if b.emitFunctionStepSignatures {
			step.Signature = ex.sim.issueSignature(ex.profile, binding([]byte("call"), []byte(step.ID), []byte(name), canonicalJSON(args)))
		}
		steps = append(steps, step)
	} else {
		text := ex.turn.Text
		if text == "" {
			text = "The simulator answered the request."
		}
		steps = append(steps, interactionsStep{Type: "model_output", Content: []interactionsContent{{Type: "text", Text: &text}}})
	}
	for i, providerType := range ex.turn.ProviderSteps {
		// The step index keeps identities distinct when one turn carries
		// several provider steps.
		step := interactionsStep{Type: providerType, ID: ex.simID("prov", strconv.Itoa(i)), CallID: ex.simID("provcall", strconv.Itoa(i))}
		step.Content = []interactionsContent{{Type: "text", Text: new("provider step output: " + providerType)}}
		if b.emitProviderStepSignatures {
			step.Signature = ex.sim.issueSignature(ex.profile, binding([]byte("provider"), []byte(providerType), []byte(stepText(step.Content))))
		}
		steps = append(steps, step)
	}

	interaction := &interactionsInteraction{
		ID:      ex.simID("int"),
		Object:  "interaction",
		Model:   req.Model,
		Status:  "completed",
		Created: "2026-12-10T00:00:00Z",
		Updated: "2026-12-10T00:00:00Z",
		Steps:   steps,
		Usage:   ex.interactionsUsage(),
	}
	if ex.turn.continuationHopSet() {
		original, h, _ := ex.profile.continuation()
		token := ex.sim.issueSignature(ex.profile, binding([]byte("interactions-continuation"), []byte(fmt.Sprint(h)), original))
		interaction.Status = "requires_continuation"
		interaction.ContinuationToken = token
		interaction.Steps = nil
	}

	if !stream {
		if interaction.Status == "requires_continuation" {
			ex.writeJSON(http.StatusOK, interaction)
			return
		}
		if len(steps) == 1 && steps[0].Type == "model_output" && len(steps[0].Content) == 1 && steps[0].Content[0].Text != nil {
			usage := interaction.Usage
			if raw, ok := renderFixture(ex.profile.name, "text.json", map[string]string{
				"ID":                   fixtureString(interaction.ID),
				"MODEL":                fixtureString(req.Model),
				"TEXT":                 fixtureString(*steps[0].Content[0].Text),
				"TOTAL_INPUT_TOKENS":   itoa(*usage.TotalInputTokens),
				"TOTAL_CACHED_TOKENS":  itoa(*usage.TotalCachedTokens),
				"TOTAL_OUTPUT_TOKENS":  itoa(*usage.TotalOutputTokens),
				"TOTAL_THOUGHT_TOKENS": itoa(*usage.TotalThoughtTokens),
				"TOTAL_TOKENS":         itoa(*usage.TotalTokens),
			}); ok {
				ex.writeJSONRaw(http.StatusOK, raw)
				return
			}
		}
		ex.writeJSON(http.StatusOK, interaction)
		return
	}
	ex.startSSE()
	seq := 0
	emit := func(ev interactionsEvent) {
		ev.EventID = fmt.Sprintf("evt_%d", seq)
		seq++
		data, err := json.Marshal(ev)
		if err != nil {
			return
		}
		ex.sse(ev.EventType, string(data))
	}
	created := *interaction
	created.Status = "in_progress"
	created.Steps = nil
	created.Usage = nil
	emit(interactionsEvent{EventType: "interaction.created", Interaction: &created})
	if interaction.Status == "requires_continuation" {
		emit(interactionsEvent{EventType: "interaction.completed", Interaction: interaction})
		ex.finishStream()
		return
	}
	for i, step := range steps {
		index := i
		start := step
		switch step.Type {
		case "model_output":
			start.Content = nil
		case "thought":
			// The summary and signature arrive through deltas; the terminal
			// resource repeats both.
			start.Summary = nil
			start.Signature = ""
		}
		emit(interactionsEvent{EventType: "step.start", Index: &index, Step: &start})
		switch step.Type {
		case "model_output":
			for _, content := range step.Content {
				if content.Text == nil {
					continue
				}
				for _, chunk := range splitText(*content.Text, 2) {
					emit(interactionsEvent{EventType: "step.delta", Index: &index, Delta: interactionsTextDelta{Type: "text", Text: chunk}})
				}
			}
		case "thought":
			for _, content := range step.Summary {
				emit(interactionsEvent{EventType: "step.delta", Index: &index, Delta: interactionsSummaryDelta{Type: "thought_summary", Content: &content}})
			}
			if step.Signature != "" {
				emit(interactionsEvent{EventType: "step.delta", Index: &index, Delta: interactionsSignatureDelta{Type: "thought_signature", Signature: step.Signature}})
			}
		}
		emit(interactionsEvent{EventType: "step.stop", Index: &index})
		if ex.stopped {
			return
		}
	}
	completed := *interaction
	emit(interactionsEvent{EventType: "interaction.completed", Interaction: &completed})
	ex.finishStream()
}

func (ex *exchange) interactionsUsage() *interactionsUsage {
	input := int64(10 + len(ex.body)/64)
	output := int64(5)
	thought := int64(2)
	total := input + output + thought
	return &interactionsUsage{
		TotalInputTokens:   &input,
		TotalCachedTokens:  new(int64(0)),
		TotalOutputTokens:  &output,
		TotalThoughtTokens: &thought,
		TotalTokens:        &total,
	}
}
