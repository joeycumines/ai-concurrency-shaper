package transcode

import (
	"encoding/json"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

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
