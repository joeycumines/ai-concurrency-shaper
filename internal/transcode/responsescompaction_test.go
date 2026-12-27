package transcode

// Server-side compaction items of a Responses upstream: sealed into the
// exchange carrier, restored for a Responses target, and never leaked.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

// responsesCompactionBody is a complete Responses envelope carrying one
// compaction output item.
func responsesCompactionBody() string {
	return `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"m",` +
		`"output":[{"id":"cmp_1","type":"compaction","encrypted_content":"opaque-compaction"}],` +
		`"error":null,"incomplete_details":null,"instructions":null,"metadata":{},"parallel_tool_calls":true,` +
		`"temperature":1,"tool_choice":"auto","tools":[],"top_p":1,` +
		`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,` +
		`"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}`
}

// TestResponsesCompactionSealsAndRestores proves the compaction item crosses
// as an envelope and comes back as the compaction input for a Responses
// upstream.
func TestResponsesCompactionSealsAndRestores(t *testing.T) {
	codec := mustEphemeralCodec(t)
	context := testExchangeContext()
	context.ReasoningCodec = codec
	response, err := DecodeResponsesResponse([]byte(responsesCompactionBody()))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(response.Items) != 1 {
		t.Fatalf("items = %d, want the one compaction item", len(response.Items))
	}
	if _, ok := response.Items[0].(*CanonicalCompactionItem); !ok {
		t.Fatalf("decoded item = %T, want the canonical compaction item", response.Items[0])
	}
	var report ConversionReport
	items, err := sealCompactionItems(response.Items, context, &report)
	if err != nil {
		t.Fatal(err)
	}
	var token string
	for _, item := range items {
		reasoning, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoning.Raw, &carrier); err == nil {
			token = carrier.EncryptedContent
		}
	}
	if token == "" {
		t.Fatalf("no sealed carrier in %+v", items)
	}
	if strings.Contains(token, "opaque-compaction") {
		t.Fatal("the compaction payload leaked into the carrier")
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningResponsesCompaction {
		t.Fatalf("family = %q, want the Responses compaction family", family)
	}

	// A Responses target gets the compaction input back.
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalReasoning{Kind: family, Data: data}},
	}}}
	rendered, _, err := RenderResponsesRequest(request, testExchangeContext())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{`"type":"compaction"`, `"encrypted_content":"opaque-compaction"`, `"id":"cmp_1"`} {
		if !strings.Contains(string(rendered), want) {
			t.Fatalf("rendered input is missing %s: %s", want, rendered)
		}
	}
}

// TestResponsesNativeCompactionIsArtifactLoss proves a native (non-proxy)
// compaction input is a source artifact: it is loss-gated off a Responses
// target, never silently forwarded.
func TestResponsesNativeCompactionIsArtifactLoss(t *testing.T) {
	body := `{"model":"m","input":[{"type":"compaction","encrypted_content":"native-compaction"}],"stream":false}`
	result, _, err := DecodeResponsesRequest([]byte(body), LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}})
	if err != nil {
		t.Fatalf("approved decode: %v", err)
	}
	if len(result.Request.Artifacts.ResponsesCompactionItems) != 1 {
		t.Fatalf("artifacts = %+v, want the native compaction item", result.Request.Artifacts)
	}
	// Crossing protocols is decided at render: the strict policy refuses.
	if _, _, err := RenderChatRequest(result.Request, testExchangeContext(), ChatCapabilities{}); err == nil {
		t.Fatal("the strict policy accepted a native compaction artifact")
	}
}

// TestResponsesReasoningIDPolicyAndInclude proves the two provider-scope
// controls: the id policy omits only the replayed id, and the include switch
// suppresses the encrypted-reasoning include.
func TestResponsesReasoningIDPolicyAndInclude(t *testing.T) {
	artifact := []byte(`{"id":"rs_up_1","type":"reasoning","summary":[],"encrypted_content":"opaque"}`)
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalReasoning{Kind: reasoningResponsesItem, Data: artifact}},
	}}}
	for name, tc := range map[string]struct {
		policy  string
		include bool
	}{
		"preserve with include": {"", true},
		"omit without include":  {"omit", false},
	} {
		t.Run(name, func(t *testing.T) {
			context := testExchangeContext()
			context.ReasoningCodec = mustEphemeralCodec(t)
			context.ResponsesReasoningIDPolicy = tc.policy
			context.ExcludeEncryptedReasoningInclude = !tc.include
			rendered, _, err := RenderResponsesRequest(request, context)
			if err != nil {
				t.Fatal(err)
			}
			body := string(rendered)
			if got := strings.Contains(body, `"id":"rs_up_1"`); got != (tc.policy != "omit") {
				t.Fatalf("id present = %v, want %v: %s", got, tc.policy != "omit", body)
			}
			if !strings.Contains(body, `"encrypted_content":"opaque"`) {
				t.Fatalf("the id policy dropped encrypted_content: %s", body)
			}
			if got := strings.Contains(body, `reasoning.encrypted_content`); got != tc.include {
				t.Fatalf("include present = %v, want %v: %s", got, tc.include, body)
			}
		})
	}
}

// TestResponsesContextManagementRejected proves the context-management control
// is a typed unsupported feature on transcoded exchanges (a native route
// forwards it byte-exact and never decodes it).
func TestResponsesContextManagementRejected(t *testing.T) {
	body := `{"model":"m","input":"hi","context_management":{"type":"auto"}}`
	_, _, err := DecodeResponsesRequest([]byte(body), StrictLossPolicy())
	var unsupported *UnsupportedFeatureError
	if !errors.As(err, &unsupported) || unsupported.Path != "context_management" {
		t.Fatalf("err = %v, want a typed unsupported-feature error naming context_management", err)
	}
}

// TestResponsesControlItemsDecodeAsLosses proves a compaction trigger and a
// configuration update are policy-gated losses under an approving policy and
// hard refusals under strict, never opaque parse failures.
func TestResponsesControlItemsDecodeAsLosses(t *testing.T) {
	body := `{"model":"m","input":[{"type":"compaction_trigger"},` +
		`{"type":"configuration_update","reasoning":{"effort":"high"}}],"stream":false}`
	policy := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureResponsesCompactionTrigger:   {},
		FeatureResponsesConfigurationUpdate: {},
	}}
	result, _, err := DecodeResponsesRequest([]byte(body), policy)
	if err != nil {
		t.Fatalf("approved decode: %v", err)
	}
	seen := map[Feature]bool{}
	for _, loss := range result.Report.Losses {
		seen[loss.Feature] = true
	}
	if !seen[FeatureResponsesCompactionTrigger] || !seen[FeatureResponsesConfigurationUpdate] {
		t.Fatalf("losses = %+v, want both control losses", result.Report.Losses)
	}
	if _, _, err := DecodeResponsesRequest([]byte(body), StrictLossPolicy()); err == nil {
		t.Fatal("the strict policy accepted the control items")
	}
}

// TestReasoningItemWithoutEncryptedContentIsNotSealed proves a summary-only
// reasoning item keeps its visible mapping and never produces a carrier.
func TestReasoningItemWithoutEncryptedContentIsNotSealed(t *testing.T) {
	context := &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             allLossesPolicy(),
		ReasoningCodec:         testEnvelopeCodec(t, strings.Repeat("k", 32)),
		ReasoningExchangeScope: testEnvelopeScope(),
	}
	item := &ResponsesReasoningOutputItem{
		ID: "rs_1", Type: "reasoning", Status: ResponsesItemCompleted,
		Summary: []ResponsesReasoningSummary{{Type: "summary_text", Text: "shown"}},
	}
	if token, ok := context.reasoningItemToken(item, nil); ok || token != "" {
		t.Fatalf("a summary-only reasoning item was sealed: %q", token)
	}
}

// TestResponsesRenderCarriesMessagePhase proves a turn's phase renders on a
// previous-output message, so a mixed commentary/final_answer history keeps
// both values.
func TestResponsesRenderCarriesMessagePhase(t *testing.T) {
	request := CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "go"}}},
		{Role: CanonicalAssistant, Phase: Optional[string]{Value: "commentary", Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "first"}}},
		{Role: CanonicalAssistant, Phase: Optional[string]{Value: "final_answer", Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "second"}}},
	}}
	rendered, _, err := RenderResponsesRequest(request, testExchangeContext())
	if err != nil {
		t.Fatal(err)
	}
	body := string(rendered)
	if !strings.Contains(body, `"phase":"commentary"`) || !strings.Contains(body, `"phase":"final_answer"`) {
		t.Fatalf("phases missing from the input: %s", body)
	}
}

// TestResponsesInputTransformationsNoted proves the Responses dialect's
// upstream transformation report reaches the metric and a Note.
func TestResponsesInputTransformationsNoted(t *testing.T) {
	context := testExchangeContext()
	collector := metrics.NewCollector()
	context.transformationObserved = collector.IncReasoningTransformation
	var report ConversionReport
	if err := noteUpstreamTransformations(context, &report, TransformationDialectResponses, "input_transformations",
		json.RawMessage(`[{"reason":"prefix_mismatch"},{"reason":"brand_new"}]`)); err != nil {
		t.Fatalf("note: %v", err)
	}
	counts := collector.Snapshot().ReasoningTransformations
	if counts["responses\x00prefix_mismatch"] != 1 || counts["responses\x00other"] != 1 {
		t.Fatalf("transformations = %+v, want one known and one other", counts)
	}
	notes := 0
	for _, loss := range report.Losses {
		if strings.Contains(loss.Detail, "upstream_reasoning_transformation:") {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("notes = %d, want 2: %+v", notes, report.Losses)
	}
}

// TestMessagePhaseSealsAndRestores proves a per-message phase crosses as a
// sealed carrier and comes back onto the matching message, so a mixed
// commentary/final_answer history round-trips.
func TestMessagePhaseSealsAndRestores(t *testing.T) {
	codec := mustEphemeralCodec(t)
	context := testExchangeContext()
	context.ReasoningCodec = codec
	items := []CanonicalResponseItem{
		&CanonicalMessageItem{Role: CanonicalAssistant, Phase: Optional[string]{Value: "commentary", Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "one"}}},
		&CanonicalMessageItem{Role: CanonicalAssistant, Phase: Optional[string]{Value: "final_answer", Set: true}, Parts: []CanonicalPart{CanonicalText{Text: "two"}}},
	}
	var report ConversionReport
	sealed, err := sealMessagePhases(items, context, &report)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != 4 {
		t.Fatalf("sealed items = %d, want each message followed by its carrier", len(sealed))
	}
	var restored []CanonicalReasoning
	for _, item := range sealed {
		reasoning, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoning.Raw, &carrier); err != nil {
			t.Fatal(err)
		}
		family, data, err := openArtifact(t, codec, ExchangeScope{}, carrier.EncryptedContent)
		if err != nil {
			t.Fatal(err)
		}
		if family != reasoningResponsesMessagePhase {
			t.Fatalf("family = %q, want the message-phase family", family)
		}
		restored = append(restored, CanonicalReasoning{Kind: family, Data: data})
	}
	if len(restored) != 2 {
		t.Fatalf("restored carriers = %d, want 2", len(restored))
	}
	// The carriers follow their messages in the replayed history.
	request := CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "one"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{restored[0]}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "two"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{restored[1]}},
	}}
	rendered, _, err := RenderResponsesRequest(request, testExchangeContext())
	if err != nil {
		t.Fatal(err)
	}
	body := string(rendered)
	commentary := strings.Index(body, `"phase":"commentary"`)
	finalAnswer := strings.Index(body, `"phase":"final_answer"`)
	if commentary < 0 || finalAnswer < 0 || commentary > finalAnswer {
		t.Fatalf("phases missing or misordered: %s", body)
	}
}

// TestMessagePhaseRecordIsConsumedOffResponses proves a restored phase record
// crossing to a Messages target is a named loss, never a thinking block after
// the message text (which would break the upstream's thinking run).
func TestMessagePhaseRecordIsConsumedOffResponses(t *testing.T) {
	phase, err := json.Marshal(map[string]any{"ordinal": 0, "phase": "commentary"})
	if err != nil {
		t.Fatal(err)
	}
	limit := 64
	request := CanonicalRequest{
		ClientModel:     "claude-x",
		MaxOutputTokens: &limit,
		Turns: []CanonicalTurn{{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalText{Text: "answer"},
			CanonicalReasoning{Kind: reasoningResponsesMessagePhase, Data: phase},
		}}},
	}
	context := testExchangeContext()
	context.LossPolicy = allLossesPolicy()
	context.ModelMaxOutputTokens = &limit
	rendered, report, err := RenderMessagesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rendered), `"thinking"`) {
		t.Fatalf("the phase record was emitted as a thinking block: %s", rendered)
	}
	recorded := false
	for _, loss := range report.Losses {
		recorded = recorded || loss.Feature == FeatureOutputPhase
	}
	if !recorded {
		t.Fatalf("no output_phase loss recorded: %+v", report.Losses)
	}
}

// TestMessagePhaseRestoresInEveryResponse proves a sealed phase, whose ordinal
// counts messages within one response, returns to its message in every response
// of the conversation, not only the first.
func TestMessagePhaseRestoresInEveryResponse(t *testing.T) {
	phase := func(ordinal, value string) CanonicalReasoning {
		return CanonicalReasoning{Kind: reasoningResponsesMessagePhase, Data: []byte(`{"ordinal":` + ordinal + `,"phase":"` + value + `"}`)}
	}
	user := CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "go"}}}
	request := CanonicalRequest{Turns: []CanonicalTurn{
		user,
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "one"}, phase("0", "final_answer")}},
		user,
		{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalText{Text: "two"}, phase("0", "commentary"),
			CanonicalText{Text: "three"}, phase("1", "final_answer"),
		}},
		user,
	}}
	// The strict policy refuses any phase the renderer could not place.
	rendered, _, err := RenderResponsesRequest(request, testExchangeContext())
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Input []struct {
			Role  string `json:"role"`
			Phase string `json:"phase"`
		} `json:"input"`
	}
	if err := json.Unmarshal(rendered, &body); err != nil {
		t.Fatal(err)
	}
	var phases []string
	for _, item := range body.Input {
		if item.Role == "assistant" {
			phases = append(phases, item.Phase)
		}
	}
	if want := []string{"final_answer", "commentary", "final_answer"}; !slices.Equal(phases, want) {
		t.Fatalf("phases = %q, want %q: %s", phases, want, rendered)
	}
}

// TestSealedMessagePhaseIsNotALoss proves an exchange that carries the phase in
// a sealed carrier is served under a policy that denies the phase loss, both as
// one JSON reply and as a stream whose terminal repeats the message.
func TestSealedMessagePhaseIsNotALoss(t *testing.T) {
	policy := allLossesPolicy()
	delete(policy.Allowed, FeatureOutputPhase)
	context := testExchangeContext()
	context.LossPolicy = policy
	context.ReasoningCodec = mustEphemeralCodec(t)

	t.Run("batch", func(t *testing.T) {
		response, err := DecodeResponsesResponse([]byte(strings.Replace(responsesCompactionBody(),
			`{"id":"cmp_1","type":"compaction","encrypted_content":"opaque-compaction"}`,
			`{"id":"msg_1","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"hi","annotations":[]}]}`, 1)))
		if err != nil {
			t.Fatal(err)
		}
		var report ConversionReport
		if response.Items, err = sealMessagePhases(response.Items, context, &report); err != nil {
			t.Fatal(err)
		}
		if _, _, err := RenderMessagesResponse(response, context); err != nil {
			t.Fatalf("a carried phase was refused as a loss: %v", err)
		}
	})

	t.Run("stream", func(t *testing.T) {
		message := `{"id":"msg_1","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[]}`
		envelope := func(status, output string) string {
			return `{"id":"resp_1","object":"response","created_at":1,"status":"` + status + `","model":"m","output":[` + output + `],` +
				`"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}`
		}
		var body strings.Builder
		for _, data := range []string{
			`{"type":"response.created","sequence_number":0,"response":` + envelope("in_progress", "") + `}`,
			`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":` + message + `}`,
			`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":` + message + `}`,
			`{"type":"response.completed","sequence_number":3,"response":` + envelope("completed", message) + `}`,
		} {
			body.WriteString("data: " + data + "\n\n")
		}
		mapping := messagesMapping(t, UpstreamResponses)
		mapping.ModelMap = ModelMap{AllowIdentity: true}
		mapping.LossPolicy = policy
		mapping.ReasoningCodec = context.ReasoningCodec
		handler := NewTranscodeHandler(HandlerConfig{
			Mapping:  mapping,
			Upstream: mustParseURL(t, "https://upstream.example"),
		}, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body.String()))}, nil
		}, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"m","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)))
		got := rec.Body.String()
		if !strings.Contains(got, "signature_delta") || !strings.Contains(got, "message_stop") || strings.Contains(got, "event: error") {
			t.Fatalf("stream = %s, want the sealed carrier and a success terminal", got)
		}
	})
}

// TestPairedItemIDsKeepTheirItemType proves a restored sibling id is applied
// only to an item of the type it named: when the client dropped that item, the
// group is undone observably instead of giving a call the message's id.
func TestPairedItemIDsKeepTheirItemType(t *testing.T) {
	call := CanonicalFunctionCall{CallID: "call_1", Name: "f", Arguments: json.RawMessage(`{}`)}
	compaction := CanonicalReasoning{Kind: reasoningResponsesCompaction, Data: []byte(`{"id":"cmp_1","type":"compaction","encrypted_content":"c"}`)}
	for _, tc := range []struct {
		name   string
		paired []pairedItemID
		parts  []CanonicalPart
		want   []string
		lost   bool
	}{
		{"message and call replayed", []pairedItemID{{"message", "id_a"}, {"function_call", "id_b"}},
			[]CanonicalPart{CanonicalText{Text: "x"}, call}, []string{"rs_1", "id_a", "id_b"}, false},
		{"message dropped by the client", []pairedItemID{{"message", "id_a"}}, []CanonicalPart{call}, []string{"", ""}, true},
		{"compaction keeps its own id", []pairedItemID{{"compaction", "cmp_1"}, {"function_call", "id_b"}},
			[]CanonicalPart{compaction, call}, []string{"rs_1", "cmp_1", "id_b"}, false},
		{"anchor without types", []pairedItemID{{"", "id_b"}}, []CanonicalPart{call}, []string{"", ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := testExchangeContext()
			context.LossPolicy = allLossesPolicy()
			context.ReasoningCodec = mustEphemeralCodec(t)
			token, ok := context.sealReasoningPaired(reasoningResponsesItem,
				[]byte(`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"}`), tc.paired)
			if !ok {
				t.Fatal("the reasoning item was not sealed")
			}
			family, data, err := openArtifact(t, context.ReasoningCodec, ExchangeScope{}, token)
			if err != nil {
				t.Fatal(err)
			}
			rendered, report, err := RenderResponsesRequest(CanonicalRequest{Turns: []CanonicalTurn{{
				Role:  CanonicalAssistant,
				Parts: append([]CanonicalPart{CanonicalReasoning{Kind: family, Data: data}}, tc.parts...),
			}}}, context)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Input []struct {
					ID string `json:"id"`
				} `json:"input"`
			}
			if err := json.Unmarshal(rendered, &body); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range body.Input {
				ids = append(ids, item.ID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Errorf("ids = %q, want %q: %s", ids, tc.want, rendered)
			}
			if got := reportHasAt(report, FeatureAuthenticatedThinking, "input[]"); got != tc.lost {
				t.Errorf("pairing loss recorded = %v, want %v: %+v", got, tc.lost, report.Losses)
			}
		})
	}
}

// TestGeminiTargetRecordsEveryInputPhase proves a phase on an instruction turn
// is as observable as one on a dialog turn.
func TestGeminiTargetRecordsEveryInputPhase(t *testing.T) {
	for _, role := range []string{"system", "developer", "user"} {
		t.Run(role, func(t *testing.T) {
			policy := allLossesPolicy()
			result, _, err := DecodeResponsesRequest([]byte(`{"model":"m","input":[`+
				`{"role":"`+role+`","phase":"commentary","content":"first"},{"role":"user","content":"hi"}]}`), policy)
			if err != nil {
				t.Fatal(err)
			}
			context := testExchangeContext()
			context.LossPolicy = policy
			context.UpstreamModel = "g"
			_, report, err := RenderGeminiRequest(result.Request, context)
			if err != nil {
				t.Fatal(err)
			}
			if !reportHasFeature(report, FeatureOutputPhase) {
				t.Fatalf("the phase was dropped without a record: %+v", report.Losses)
			}
		})
	}
}

// TestResponseFailedErrorBody proves a response.failed event answered as an
// HTTP error body yields the upstream's own code and message, not the document.
func TestResponseFailedErrorBody(t *testing.T) {
	body := `{"type":"response.failed","response":{"id":"r","status":"failed","instructions":"private",` +
		`"error":{"code":"rate_limit_exceeded","message":"try again in 11s"}}}`
	got, err := ReadCanonicalUpstreamError(&http.Response{
		StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)),
	}, UpstreamResponses, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != http.StatusBadGateway || got.Code != "rate_limit_exceeded" || got.Message != "try again in 11s" {
		t.Fatalf("error = %+v, want the nested code and message", got)
	}
}
