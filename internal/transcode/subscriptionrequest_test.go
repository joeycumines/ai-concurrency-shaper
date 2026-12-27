package transcode

import (
	"encoding/json"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// TestSubscriptionResponsesLiteShaping proves the Lite surface carries the
// tools and base instructions inside input and pins the reasoning context,
// while the Classic surface keeps the top-level fields.
func TestSubscriptionResponsesLiteShaping(t *testing.T) {
	strict, parallel := true, true
	request := CanonicalRequest{
		Turns: []CanonicalTurn{
			{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: "be brief"}}},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}},
		},
		Tools:         []CanonicalTool{{Name: "lookup", Description: "Look up.", JSONSchema: json.RawMessage(`{"type":"object","properties":{}}`), Strict: &strict}},
		ParallelTools: &parallel,
	}
	policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureParallelToolCalls: {}}}
	context := &ExchangeContext{
		UpstreamModel:          "opaque",
		LossPolicy:             policy,
		subscriptionCredential: auth.ChatGPTCredential{AccessToken: "token"},
		subscriptionLite:       true,
	}
	body, report, err := RenderResponsesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	var lite struct {
		Instructions      json.RawMessage `json:"instructions"`
		Tools             json.RawMessage `json:"tools"`
		ParallelToolCalls *bool           `json:"parallel_tool_calls"`
		Reasoning         struct {
			Context string `json:"context"`
		} `json:"reasoning"`
		Input []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &lite); err != nil {
		t.Fatal(err)
	}
	if lite.Instructions != nil || lite.Tools != nil {
		t.Errorf("top-level instructions/tools reached a Lite upstream: %s", body)
	}
	if lite.ParallelToolCalls == nil || *lite.ParallelToolCalls {
		t.Errorf("parallel_tool_calls = %v, want false", lite.ParallelToolCalls)
	}
	if lite.Reasoning.Context != "all_turns" {
		t.Errorf("reasoning.context = %q", lite.Reasoning.Context)
	}
	if len(lite.Input) < 3 ||
		lite.Input[0].Type != "additional_tools" || lite.Input[0].Role != "developer" ||
		len(lite.Input[0].Tools) != 1 || lite.Input[0].Tools[0].Name != "lookup" {
		t.Fatalf("the tool definitions are not the first input item: %s", body)
	}
	if lite.Input[1].Role != "developer" || len(lite.Input[1].Content) != 1 || lite.Input[1].Content[0].Text != "be brief" {
		t.Fatalf("the base instructions are not the second input item: %s", body)
	}
	if !reportHasAt(report, FeatureParallelToolCalls, "parallel_tool_calls") {
		t.Errorf("the serialized tool calls were not recorded: %+v", report.Losses)
	}

	// With no tool to call, the setting is inert: serializing it loses nothing.
	inert := request
	inert.Tools = nil
	context.LossPolicy = StrictLossPolicy()
	if _, report, err := RenderResponsesRequest(inert, context); err != nil {
		t.Errorf("a strict policy refused an inert parallel setting: %v (%+v)", err, report.Losses)
	}
	context.LossPolicy = policy

	// Classic keeps the top-level shape.
	context.subscriptionLite = false
	classic, _, err := RenderResponsesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Instructions *string           `json:"instructions"`
		Tools        []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(classic, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Instructions == nil || *envelope.Instructions != "be brief" || len(envelope.Tools) != 1 {
		t.Fatalf("classic shape changed: %s", classic)
	}
}

// TestSubscriptionRequestControlsAreDroppedObservably proves the subscription
// adapter removes the controls the backend rejects, records each one under the
// subscription loss key, and refuses under a strict policy.
func TestSubscriptionRequestControlsAreDroppedObservably(t *testing.T) {
	maxTokens, temperature, topP := 128, 0.5, 0.9
	truncation, user, previous := "auto", "user_1", "resp_1"
	var topLogprobs int64 = 2
	request := CanonicalRequest{
		Turns:           []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
		MaxOutputTokens: &maxTokens,
		Temperature:     &temperature,
		TopP:            &topP,
		Metadata:        map[string]string{"trace": "1"},
	}
	policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureSubscriptionRequestControls: {}}}
	context := &ExchangeContext{
		UpstreamModel:          "opaque",
		LossPolicy:             policy,
		subscriptionCredential: auth.ChatGPTCredential{AccessToken: "token"},
		OriginalResponsesRequest: &ResponsesRequestEcho{
			PreviousResponseID: &previous,
			Truncation:         &truncation,
			TopLogprobs:        &topLogprobs,
			User:               &user,
		},
	}
	body, report, err := RenderResponsesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"max_output_tokens", "temperature", "top_p", "metadata", "truncation", "top_logprobs", "previous_response_id"} {
		if _, ok := decoded[name]; ok {
			t.Errorf("%s reached a subscription upstream: %s", name, body)
		}
	}
	if string(decoded["store"]) != "false" || string(decoded["stream"]) != "true" {
		t.Errorf("subscription request must be stateless and streaming: %s", body)
	}
	for _, path := range []string{"max_output_tokens", "temperature", "top_p", "metadata", "truncation", "top_logprobs", "previous_response_id"} {
		if !reportHasAt(report, FeatureSubscriptionRequestControls, path) {
			t.Errorf("no loss recorded at %s: %+v", path, report.Losses)
		}
	}

	context.LossPolicy = StrictLossPolicy()
	if _, _, err := RenderResponsesRequest(request, context); err == nil {
		t.Fatal("a strict policy accepted dropping the controls")
	}
}
