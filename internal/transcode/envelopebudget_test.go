package transcode

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// budgetTestContext builds a loss-permissive exchange context for budget tests.
func budgetTestContext(codec *ReasoningCodec, scope ExchangeScope, observer EnvelopeObserver, policy LossPolicy) *ExchangeContext {
	return &ExchangeContext{
		IDs:                    NewExchangeIDs(),
		LossPolicy:             policy,
		ReasoningCodec:         codec,
		ReasoningExchangeScope: scope,
		envelopeObserver:       observer,
	}
}

// TestEnvelopeBudgetDropsAndStopsOpening proves over-budget is the observable
// authenticated_thinking loss (size_limit_exceeded), the exchange stays
// servable, and no envelope after the breach is opened.
func TestEnvelopeBudgetDropsAndStopsOpening(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	token1, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	token2, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	token3, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	// Exactly one token's decoded bytes plus the fixed open overhead fit.
	codec.MaxRequestBytes = decodedEnvelopeLen(token1) + EnvelopeOpenOverheadBytes
	observer := &captureEnvelopeObserver{}
	context := budgetTestContext(codec, scope, observer, allLossesPolicy())
	request := &CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalReasoning{Token: token1},
			CanonicalReasoning{Token: token2},
			CanonicalReasoning{Token: token3},
		}},
	}}
	var report ConversionReport
	if err := resolveReasoning(request, context, &report); err != nil {
		t.Fatalf("over-budget failed the exchange: %v", err)
	}
	if len(observer.events) != 3 {
		t.Fatalf("envelope events = %+v, want one open and two drops", observer.events)
	}
	if observer.events[0].Outcome != EnvelopeOutcomeOK {
		t.Fatalf("first token outcome = %+v, want ok", observer.events[0])
	}
	for i, event := range observer.events[1:] {
		if event.Outcome != EnvelopeOutcomeMiss || event.Reason != ReasoningEnvelopeMissSizeLimit {
			t.Fatalf("dropped token %d event = %+v, want miss/size_limit_exceeded", i+2, event)
		}
	}
	var restored int
	for _, part := range request.Turns[1].Parts {
		reasoning, ok := part.(CanonicalReasoning)
		if !ok || reasoning.Token != "" {
			t.Fatalf("unexpected part after resolution: %#v", part)
		}
		restored++
	}
	if restored != 1 {
		t.Fatalf("restored reasoning parts = %d, want only the first token", restored)
	}
	var dropped int
	for _, loss := range report.Losses {
		if loss.Feature == FeatureAuthenticatedThinking && loss.Cause == ReasoningEnvelopeMissSizeLimit {
			dropped++
		}
	}
	if dropped != 2 {
		t.Fatalf("size-limit losses = %d, want 2 (one per dropped envelope): %+v", dropped, report.Losses)
	}
}

// TestEnvelopeBudgetStrictPolicyRefuses proves the budget loss is policy-gated:
// withdrawing authenticated_thinking refuses the request instead of dropping.
func TestEnvelopeBudgetStrictPolicyRefuses(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	token1, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	token2, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	codec.MaxRequestBytes = decodedEnvelopeLen(token1) + EnvelopeOpenOverheadBytes
	observer := &captureEnvelopeObserver{}
	context := budgetTestContext(codec, scope, observer, StrictLossPolicy())
	request := &CanonicalRequest{Turns: []CanonicalTurn{{
		Role: CanonicalAssistant, Parts: []CanonicalPart{
			CanonicalReasoning{Token: token1},
			CanonicalReasoning{Token: token2},
		},
	}}}
	var report ConversionReport
	err := resolveReasoning(request, context, &report)
	if err == nil {
		t.Fatal("strict policy accepted an over-budget drop")
	}
	if errors.Is(err, errEnvelopeBudgetExceeded) {
		t.Fatalf("budget sentinel escaped instead of the loss denial: %v", err)
	}
	if _, ok := errors.AsType[*UnsupportedFeatureError](err); !ok {
		t.Fatalf("error = %T %v, want an UnsupportedFeatureError", err, err)
	}
}

// TestEnvelopeBudgetChargesReferenceStoredRecord proves a reference handle
// charges the stored record bytes it fetches, not merely the compact handle.
func TestEnvelopeBudgetChargesReferenceStoredRecord(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	codec.Mode = EnvelopeModeReference
	codec.Store = NewMemoryReferenceStore(MemoryReferenceConfig{TTL: time.Minute})
	artifact := []byte(`{"type":"thinking","thinking":"` + strings.Repeat("x", 4096) + `","signature":"opaque"}`)
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, artifact)
	// The handle plus overhead fits easily; only the fetched stored record
	// pushes this request over.
	codec.MaxRequestBytes = 1024
	if got := decodedEnvelopeLen(token) + EnvelopeOpenOverheadBytes; got >= codec.MaxRequestBytes {
		t.Fatalf("test setup: handle charge %d already reaches the %d byte budget", got, codec.MaxRequestBytes)
	}
	observer := &captureEnvelopeObserver{}
	context := budgetTestContext(codec, scope, observer, allLossesPolicy())
	request := &CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalReasoning{Token: token}},
	}}}
	var report ConversionReport
	if err := resolveReasoning(request, context, &report); err != nil {
		t.Fatalf("over-budget reference open failed the exchange: %v", err)
	}
	if reasons := observer.missReasons(); len(reasons) != 1 || reasons[0] != ReasoningEnvelopeMissSizeLimit {
		t.Fatalf("miss reasons = %v, want [%s]", reasons, ReasoningEnvelopeMissSizeLimit)
	}
	if len(request.Turns) != 0 {
		t.Fatalf("the over-budget reference envelope was restored: %+v", request.Turns)
	}
	found := false
	for _, loss := range report.Losses {
		if loss.Feature == FeatureAuthenticatedThinking && loss.Cause == ReasoningEnvelopeMissSizeLimit {
			found = true
		}
	}
	if !found {
		t.Fatalf("no size_limit_exceeded loss recorded: %+v", report.Losses)
	}
}

// TestEnvelopeBudgetChargesPrefixDigest proves prefix-binding digest work is
// part of the same budget, so a long history cannot amplify hash work after
// the count ceiling is removed.
func TestEnvelopeBudgetChargesPrefixDigest(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	codec.BindPrefix = true
	codec.MaxRequestBytes = 1 // any prefix digest work exhausts the budget
	observer := &captureEnvelopeObserver{}
	context := budgetTestContext(codec, scope, observer, allLossesPolicy())
	request := &CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: strings.Repeat("history ", 100)}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: token}}},
	}}
	var report ConversionReport
	if err := resolveReasoning(request, context, &report); err != nil {
		t.Fatalf("over-budget prefix digest failed the exchange: %v", err)
	}
	if reasons := observer.missReasons(); len(reasons) != 1 || reasons[0] != ReasoningEnvelopeMissSizeLimit {
		t.Fatalf("miss reasons = %v, want [%s]", reasons, ReasoningEnvelopeMissSizeLimit)
	}
}

// TestEnvelopeLimitExceededIsRejectedNotLost proves a token over the per-token
// encoded ceiling is a hard limit_exceeded refusal, matching the documented
// contract, rather than a policy-gated loss even when its size would also
// exceed the request work budget.
func TestEnvelopeLimitExceededIsRejectedNotLost(t *testing.T) {
	scope := testEnvelopeScope()
	for name, tc := range map[string]struct {
		budget int
		extra  int
	}{
		"default budget":         {budget: 8 << 20},
		"budget below the token": {budget: 1 << 20, extra: 1},
	} {
		t.Run(name, func(t *testing.T) {
			codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
			codec.MaxRequestBytes = tc.budget
			oversized := EnvelopeEncodedFamily + strings.Repeat("A", MaxEncodedBytes(1<<20, EnvelopeMaxRecordsPerEnvelope)+tc.extra)
			observer := &captureEnvelopeObserver{}
			context := budgetTestContext(codec, scope, observer, allLossesPolicy())
			request := &CanonicalRequest{Turns: []CanonicalTurn{{
				Role:  CanonicalAssistant,
				Parts: []CanonicalPart{CanonicalReasoning{Token: oversized}},
			}}}
			var report ConversionReport
			err := resolveReasoning(request, context, &report)
			if err == nil {
				t.Fatal("an over-encoded token was silently dropped")
			}
			if len(report.Losses) != 0 {
				t.Fatalf("an over-encoded token recorded losses: %+v", report.Losses)
			}
			if len(observer.events) != 1 || observer.events[0].Outcome != EnvelopeOutcomeReject || observer.events[0].Reason != EnvelopeReasonLimitExceeded {
				t.Fatalf("events = %+v, want one limit_exceeded rejection", observer.events)
			}
		})
	}
}

// TestEnvelopeMalformedOverBudgetStaysRefused proves a malformed token keeps
// its structural refusal even when the work budget is already exhausted; the
// budget must not turn a client-dialect error into a policy-gated loss.
func TestEnvelopeMalformedOverBudgetStaysRefused(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	codec.MaxRequestBytes = 1
	observer := &captureEnvelopeObserver{}
	context := budgetTestContext(codec, scope, observer, allLossesPolicy())
	request := &CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalReasoning{Token: EnvelopeEncodedFamily}},
	}}}
	var report ConversionReport
	if err := resolveReasoning(request, context, &report); err == nil {
		t.Fatal("a malformed token was silently dropped as a budget loss")
	}
	if len(report.Losses) != 0 {
		t.Fatalf("a malformed token recorded losses: %+v", report.Losses)
	}
	if len(observer.events) != 1 || observer.events[0].Outcome != EnvelopeOutcomeReject || observer.events[0].Reason != EnvelopeReasonMalformed {
		t.Fatalf("events = %+v, want one malformed rejection", observer.events)
	}
}

// countingFailingStore fails every operation and counts the lookups.
type countingFailingStore struct {
	failingReferenceStore
	gets int
}

func (s *countingFailingStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	s.gets++
	return s.failingReferenceStore.Get(ctx, key)
}

// TestReferenceStoreFailureEndsLookups proves a request stops calling the
// reference store after its first failure, so an unresponsive store costs one
// operation timeout instead of one for each envelope. Every reference is still
// the named loss, and a tampered handle is still refused.
func TestReferenceStoreFailureEndsLookups(t *testing.T) {
	scope := testEnvelopeScope()
	sealing := referenceCodec(t, NewMemoryReferenceStore(MemoryReferenceConfig{}), EnvelopeModeReference)
	var parts []CanonicalPart
	for range 3 {
		token, _ := sealArtifact(t, sealing, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
		parts = append(parts, CanonicalReasoning{Token: token})
	}
	resolve := func(parts []CanonicalPart) (*countingFailingStore, *captureEnvelopeObserver, error) {
		store := &countingFailingStore{}
		observer := &captureEnvelopeObserver{}
		exchange := budgetTestContext(referenceCodec(t, store, EnvelopeModeReference), scope, observer, allLossesPolicy())
		// Two turns: the failure is remembered for the request, not the turn.
		request := &CanonicalRequest{Turns: []CanonicalTurn{
			{Role: CanonicalAssistant, Parts: parts[:2]},
			{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "next"}}},
			{Role: CanonicalAssistant, Parts: parts[2:]},
		}}
		var report ConversionReport
		return store, observer, resolveReasoning(request, exchange, &report)
	}

	store, observer, err := resolve(parts)
	if err != nil {
		t.Fatalf("a store outage failed the exchange: %v", err)
	}
	if store.gets != 1 {
		t.Fatalf("the failing store was called %d times, want 1", store.gets)
	}
	want := []string{EnvelopeReasonReferenceStore, EnvelopeReasonReferenceStore, EnvelopeReasonReferenceStore}
	if reasons := observer.missReasons(); !slices.Equal(reasons, want) {
		t.Fatalf("miss reasons = %v, want %v", reasons, want)
	}

	token := []byte(parts[2].(CanonicalReasoning).Token)
	last := len(token) - 1
	if token[last] == 'A' {
		token[last] = 'B'
	} else {
		token[last] = 'A'
	}
	parts[2] = CanonicalReasoning{Token: string(token)}
	if _, _, err := resolve(parts); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("a tampered handle during an outage = %v, want a refusal", err)
	}
}
