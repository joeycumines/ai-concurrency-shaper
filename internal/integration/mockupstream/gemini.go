package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
)

// Gemini GenerateContent upstream (gemini-gc-strict-v4): validates replayed
// function-call thought signatures, continuation requests, and signed part
// structure, and emits vendor-shaped JSON/SSE responses.

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type geminiFunctionResponse struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type geminiPart struct {
	Text             *string                 `json:"text,omitempty"`
	Thought          *bool                   `json:"thought,omitempty"`
	ThoughtSignature *string                 `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiCandidate struct {
	Content           *geminiContent `json:"content,omitempty"`
	FinishReason      *string        `json:"finishReason,omitempty"`
	FinishMessage     *string        `json:"finishMessage,omitempty"`
	Index             *int64         `json:"index,omitempty"`
	ContinuationToken *string        `json:"continuationToken,omitempty"`
}

type geminiUsage struct {
	PromptTokenCount        *int64 `json:"promptTokenCount,omitempty"`
	CachedContentTokenCount *int64 `json:"cachedContentTokenCount,omitempty"`
	CandidatesTokenCount    *int64 `json:"candidatesTokenCount,omitempty"`
	ThoughtsTokenCount      *int64 `json:"thoughtsTokenCount,omitempty"`
	TotalTokenCount         *int64 `json:"totalTokenCount,omitempty"`
}

type geminiResponse struct {
	Candidates    []geminiCandidate `json:"candidates,omitempty"`
	UsageMetadata *geminiUsage      `json:"usageMetadata,omitempty"`
	ModelVersion  string            `json:"modelVersion,omitempty"`
	ResponseID    string            `json:"responseId,omitempty"`
}

type geminiErrorEnvelope struct {
	Error geminiErrorBody `json:"error"`
}

type geminiErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func geminiError(code int, status, message string) geminiErrorEnvelope {
	return geminiErrorEnvelope{Error: geminiErrorBody{Code: code, Message: message, Status: status}}
}

// ---- request side ----

type geminiRequest struct {
	Contents          []geminiContent `json:"contents"`
	SystemInstruction json.RawMessage `json:"systemInstruction"`
	Tools             []geminiTool    `json:"tools"`
	GenerationConfig  json.RawMessage `json:"generationConfig"`
	ContinuationToken json.RawMessage `json:"continuationToken"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiFunctionDeclaration struct {
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
	// ParametersJSONSchema is the full JSON Schema spelling; the shaper
	// renders tool schemas with it, so it is as authoritative as parameters.
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
}

const (
	geminiSignatureMessage = "Function call is missing a thought_signature in functionCall parts. This is required for tools to work correctly, and missing thought_signature may lead to degraded model behavior."
	geminiPlaceholderRaw   = "skip_thought_signature_validator"
)

// handleGeminiStrict implements the gemini-gc-strict-v4 profile.
func handleGeminiStrict(ex *exchange) {
	model, action, ok := splitModelAction(lastPathSegment(ex.path))
	if !ok || (action != "generateContent" && action != "streamGenerateContent") {
		ex.reject(http.StatusNotFound, "unknown gemini operation", geminiError(404, "NOT_FOUND", "The requested operation is not supported."))
		return
	}
	stream := action == "streamGenerateContent"
	// The real API answers a stream request without alt=sse as a JSON array of
	// chunks, so a client that forgets the parameter observes that shape.
	sseRequested := ex.query.Get("alt") == "sse"

	var req geminiRequest
	if err := json.Unmarshal(ex.body, &req); err != nil {
		ex.reject(http.StatusBadRequest, "malformed request JSON", geminiError(400, "INVALID_ARGUMENT", "Invalid JSON payload received."))
		return
	}

	if len(req.Contents) == 0 {
		ex.reject(http.StatusBadRequest, "missing required field contents", geminiError(400, "INVALID_ARGUMENT", "contents: field required"))
		return
	}

	// Continuation verification: the request must canonically equal the
	// original apart from the token, and the token must be ours.
	continuationToken := ""
	if raw := trimJSONSpace(req.ContinuationToken); len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &continuationToken); err != nil {
			ex.reject(http.StatusBadRequest, "malformed continuationToken", geminiError(400, "INVALID_ARGUMENT", "Invalid continuation token."))
			return
		}
	}
	if continuationToken != "" {
		canonical, err := geminiCanonicalRequest(ex.body)
		if err != nil {
			ex.reject(http.StatusBadRequest, "malformed request JSON", geminiError(400, "INVALID_ARGUMENT", "Invalid JSON payload received."))
			return
		}
		original, hop, ok := ex.profile.continuation()
		if !ok || string(original) != string(canonical) {
			ex.reject(http.StatusBadRequest, "continuation request does not match the original", geminiError(400, "INVALID_ARGUMENT", "continuation request does not match the original request"))
			return
		}
		bind := binding([]byte("continuation"), []byte(fmt.Sprint(hop)), canonical)
		if !ex.sim.verifySignature(ex.profile, continuationToken, bind) {
			ex.reject(http.StatusBadRequest, "invalid continuationToken", geminiError(400, "INVALID_ARGUMENT", "Invalid continuation token."))
			return
		}
		if ex.turn.RequireRotatedAuth {
			previous := ex.profile.previousAPIKey()
			current := ex.header("x-goog-api-key")
			if current == "" || current == previous {
				ex.reject(http.StatusUnauthorized, "continuation hop did not rotate its credential",
					geminiError(401, "UNAUTHENTICATED", "API key must be provided and must rotate between continuation hops."))
				return
			}
		}
		ex.profile.setContinuationHop(hop + 1)
	} else {
		canonical, err := geminiCanonicalRequest(ex.body)
		if err == nil {
			ex.profile.recordContinuation(canonical)
		}
	}
	ex.profile.recordAPIKey(ex.header("x-goog-api-key"))

	// A function call replayed in the current turn must carry a valid
	// thought signature on the first part of each step.
	currentTurnStart := 0
	for i, content := range req.Contents {
		if content.Role != "user" {
			continue
		}
		onlyFunctionResponse := len(content.Parts) > 0
		for _, part := range content.Parts {
			if part.FunctionResponse == nil {
				onlyFunctionResponse = false
				break
			}
		}
		if !onlyFunctionResponse {
			currentTurnStart = i + 1
		}
	}
	for _, content := range req.Contents[currentTurnStart:] {
		previousWasFunctionCall := false
		for _, part := range content.Parts {
			if part.FunctionCall == nil {
				previousWasFunctionCall = false
				if part.ThoughtSignature != nil && part.Text != nil && *part.Text != "" {
					// A signed text part is a single signed unit; merging it
					// with another signed unit is refused below.
				}
				continue
			}
			firstOfStep := !previousWasFunctionCall
			previousWasFunctionCall = true
			if !firstOfStep || part.ThoughtSignature == nil {
				if firstOfStep {
					ex.reject(http.StatusBadRequest, "function call missing thought_signature", geminiError(400, "INVALID_ARGUMENT", geminiSignatureMessage))
					return
				}
				continue
			}
			argsCanonical := canonicalJSON(mustDecodeAny(part.FunctionCall.Args))
			bind := binding([]byte(part.FunctionCall.Name), argsCanonical)
			if !ex.sim.verifySignature(ex.profile, *part.ThoughtSignature, bind) {
				ex.reject(http.StatusBadRequest, "function call thought_signature invalid", geminiError(400, "INVALID_ARGUMENT", geminiSignatureMessage))
				return
			}
		}
	}
	// A part may carry at most one content payload alongside a signature.
	for i, content := range req.Contents {
		for j, part := range content.Parts {
			if part.ThoughtSignature == nil {
				continue
			}
			payloads := 0
			if part.Text != nil {
				payloads++
			}
			if part.FunctionCall != nil {
				payloads++
			}
			if part.FunctionResponse != nil {
				payloads++
			}
			if part.InlineData != nil {
				payloads++
			}
			if payloads > 1 {
				ex.reject(http.StatusBadRequest, "signed part merged with another payload",
					geminiError(400, "INVALID_ARGUMENT", fmt.Sprintf("Invalid part at contents[%d].parts[%d]: a signed part cannot be merged with another part.", i, j)))
				return
			}
		}
	}

	// Placeholder acceptance: a placeholder is legal only in the scripted
	// encodings (raw | base64 | both). The default follows the product's
	// documented placeholder, the raw literal.
	acceptance := ex.turn.PlaceholderAcceptance
	if acceptance == "" {
		acceptance = "raw"
	}
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part.ThoughtSignature == nil {
				continue
			}
			if *part.ThoughtSignature == geminiPlaceholderRaw {
				if acceptance == "base64" {
					ex.reject(http.StatusBadRequest, "raw placeholder not accepted", geminiError(400, "INVALID_ARGUMENT", geminiSignatureMessage))
					return
				}
				continue
			}
			if decoded, err := base64.StdEncoding.DecodeString(*part.ThoughtSignature); err == nil && string(decoded) == geminiPlaceholderRaw {
				if acceptance == "raw" {
					ex.reject(http.StatusBadRequest, "base64 placeholder not accepted", geminiError(400, "INVALID_ARGUMENT", geminiSignatureMessage))
					return
				}
			}
		}
	}

	ex.accept()
	ex.geminiRespond(&req, model, stream, sseRequested)
}

func mustDecodeAny(raw []byte) any {
	var v any
	dec := json.NewDecoder(bytesReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return map[string]any{}
	}
	return v
}

// geminiCanonicalRequest canonicalizes the request with continuationToken
// removed.
func geminiCanonicalRequest(body []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytesReader(body))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if object, ok := v.(map[string]any); ok {
		delete(object, "continuationToken")
		delete(object, "continuation_token")
	}
	return canonicalJSON(v), nil
}

// geminiRespond renders the scripted answer, or a continuation hop.
func (ex *exchange) geminiRespond(req *geminiRequest, model string, stream, sseRequested bool) {
	switch ex.turn.Stream {
	case "force":
		stream = true
	case "forbid":
		stream = false
	}
	// Without alt=sse a stream request is answered as a JSON array.
	wrapArray := stream && !sseRequested
	if wrapArray {
		stream = false
	}

	offered := make([]toolSpec, 0)
	for _, tool := range req.Tools {
		for _, decl := range tool.FunctionDeclarations {
			spec := toolSpec{Name: decl.Name, Parameters: decl.Parameters}
			if len(spec.Parameters) == 0 {
				spec.Parameters = decl.ParametersJSONSchema
			}
			offered = append(offered, spec)
		}
	}

	if ex.turn.isError() {
		status := ex.turn.statusOr(http.StatusTooManyRequests)
		body := ex.turn.ErrorBody
		if body == "" {
			body = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`
		}
		ex.profile.finishRequest(ex.index, "scripted upstream error")
		ex.w.Header().Set("Content-Type", "application/json")
		ex.w.WriteHeader(status)
		_, _ = ex.w.Write([]byte(body))
		ex.profile.markCompleted(ex.index)
		return
	}

	if ex.turn.continuationHopSet() {
		original, hop, _ := ex.profile.continuation()
		bind := binding([]byte("continuation"), []byte(fmt.Sprint(hop)), original)
		token := ex.sim.issueSignature(ex.profile, bind)
		var parts []geminiPart
		if ex.turn.EmptyThinkingHop {
			empty := ""
			sig := ex.sim.issueSignature(ex.profile, binding([]byte("hop"), []byte(fmt.Sprint(hop))))
			thought := true
			parts = append(parts, geminiPart{Text: &empty, Thought: &thought, ThoughtSignature: &sig})
		}
		reason := "CONTINUATION"
		resp := geminiResponse{
			Candidates: []geminiCandidate{{
				Content:           &geminiContent{Role: "model", Parts: parts},
				FinishReason:      &reason,
				Index:             new(int64(0)),
				ContinuationToken: &token,
			}},
			UsageMetadata: ex.geminiUsage(hop),
			ModelVersion:  model,
			ResponseID:    ex.simID("resp"),
		}
		if wrapArray {
			data, err := json.Marshal([]geminiResponse{resp})
			if err != nil {
				return
			}
			ex.writeJSONRaw(http.StatusOK, data)
			return
		}
		ex.emitGemini(resp, stream, true)
		return
	}

	parts := make([]geminiPart, 0, 2)
	if ex.turn.Thinking != nil {
		thought := true
		text := ex.turn.Thinking.Text
		sig := ex.sim.issueSignature(ex.profile, binding([]byte("thought"), []byte(text)))
		parts = append(parts, geminiPart{Text: &text, Thought: &thought, ThoughtSignature: &sig})
	}
	finish := ex.turn.FinishReason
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
		sig := ex.sim.issueSignature(ex.profile, binding([]byte(name), canonicalJSON(args)))
		parts = append(parts, geminiPart{
			ThoughtSignature: &sig,
			FunctionCall:     &geminiFunctionCall{Name: name, Args: argsJSON},
		})
		if finish == "" {
			finish = "STOP"
		}
	} else if ex.turn.InlineData {
		data := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nmockupstream-inline"))
		sig := ex.sim.issueSignature(ex.profile, binding([]byte("inline"), []byte(data)))
		parts = append(parts, geminiPart{
			ThoughtSignature: &sig,
			InlineData:       &geminiInlineData{MimeType: "image/png", Data: data},
		})
		if finish == "" {
			finish = "STOP"
		}
	} else {
		text := ex.turn.Text
		if text == "" {
			text = "The simulator answered the request."
		}
		parts = append(parts, geminiPart{Text: &text})
		if finish == "" {
			finish = "STOP"
		}
	}

	if stream {
		// Stream one part per chunk, keeping every field the non-streaming
		// response carries (a thought part keeps its thought flag and
		// signature).
		ex.startSSE()
		for _, part := range parts {
			if part.Text != nil && *part.Text != "" && part.FunctionCall == nil {
				chunk := geminiResponse{Candidates: []geminiCandidate{{
					Content: &geminiContent{Role: "model", Parts: []geminiPart{{Text: part.Text, Thought: part.Thought, ThoughtSignature: part.ThoughtSignature}}},
					Index:   new(int64(0)),
				}}}
				ex.emitGeminiChunk(chunk)
			} else {
				chunk := geminiResponse{Candidates: []geminiCandidate{{
					Content: &geminiContent{Role: "model", Parts: []geminiPart{part}},
					Index:   new(int64(0)),
				}}}
				ex.emitGeminiChunk(chunk)
			}
			if ex.stopped {
				return
			}
		}
		empty := ""
		sig := ex.sim.issueSignature(ex.profile, binding([]byte("final"), []byte(finish)))
		final := geminiResponse{
			Candidates: []geminiCandidate{{
				Content:      &geminiContent{Role: "model", Parts: []geminiPart{{Text: &empty, ThoughtSignature: &sig}}},
				FinishReason: &finish,
				Index:        new(int64(0)),
			}},
			UsageMetadata: ex.geminiUsage(0),
			ModelVersion:  model,
			ResponseID:    ex.simID("resp"),
		}
		ex.emitGeminiChunk(final)
		ex.finishStream()
		return
	}

	resp := geminiResponse{
		Candidates: []geminiCandidate{{
			Content:      &geminiContent{Role: "model", Parts: parts},
			FinishReason: &finish,
			Index:        new(int64(0)),
		}},
		UsageMetadata: ex.geminiUsage(0),
		ModelVersion:  model,
		ResponseID:    ex.simID("resp"),
	}
	if !wrapArray && ex.turn.FinishReason == "" && len(parts) == 1 && parts[0].Text != nil && parts[0].FunctionCall == nil && parts[0].InlineData == nil && parts[0].ThoughtSignature == nil {
		usage := resp.UsageMetadata
		if raw, ok := renderFixture(ex.profile.name, "text.json", map[string]string{
			"MODEL":                      fixtureString(model),
			"ID":                         fixtureString(resp.ResponseID),
			"TEXT":                       fixtureString(*parts[0].Text),
			"PROMPT_TOKEN_COUNT":         itoa(*usage.PromptTokenCount),
			"CACHED_CONTENT_TOKEN_COUNT": itoa(*usage.CachedContentTokenCount),
			"CANDIDATES_TOKEN_COUNT":     itoa(*usage.CandidatesTokenCount),
			"THOUGHTS_TOKEN_COUNT":       itoa(*usage.ThoughtsTokenCount),
			"TOTAL_TOKEN_COUNT":          itoa(*usage.TotalTokenCount),
		}); ok {
			ex.writeJSONRaw(http.StatusOK, raw)
			return
		}
	}
	if wrapArray {
		data, err := json.Marshal([]geminiResponse{resp})
		if err != nil {
			return
		}
		ex.writeJSONRaw(http.StatusOK, data)
		return
	}
	ex.writeJSON(http.StatusOK, resp)
}

// geminiUsage builds the per-hop usage metadata: identical prompt count,
// growing cache count, per-hop output and thought counts.
func (ex *exchange) geminiUsage(hop int) *geminiUsage {
	prompt := int64(10 + len(ex.body)/64)
	cached := int64(hop * 100)
	candidates := int64(3)
	thoughts := int64(2)
	total := prompt + cached + candidates + thoughts
	return &geminiUsage{
		PromptTokenCount:        &prompt,
		CachedContentTokenCount: &cached,
		CandidatesTokenCount:    &candidates,
		ThoughtsTokenCount:      &thoughts,
		TotalTokenCount:         &total,
	}
}

func (ex *exchange) emitGeminiChunk(chunk geminiResponse) {
	data, err := json.Marshal(chunk)
	if err != nil {
		return
	}
	ex.sse("", string(data))
}

// emitGemini renders a complete response either as JSON or as one SSE data
// frame.
func (ex *exchange) emitGemini(resp geminiResponse, stream, _ bool) {
	if !stream {
		ex.writeJSON(http.StatusOK, resp)
		return
	}
	ex.startSSE()
	ex.emitGeminiChunk(resp)
	ex.finishStream()
}
