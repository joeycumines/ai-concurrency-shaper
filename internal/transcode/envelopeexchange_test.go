package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// decodeObj decodes one JSON object from a response body.
func decodeObj(t *testing.T, body []byte) obj {
	t.Helper()
	var out obj
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPrefixBindingSharesReplyHistory proves every envelope of an interleaved
// reply opens against the history before that reply, and that a changed earlier
// turn is still a mismatch for each of them.
func TestPrefixBindingSharesReplyHistory(t *testing.T) {
	codec := testReasoningCodec(t, "key")
	codec.BindPrefix = true
	c := newEnvelopeConversation(t, codec, "none", nil, modelReasoning, modelText, modelReasoning, modelCall)
	request := c.request(t)
	opening := obj{"type": "message", "role": "user", "content": "opening question"}
	request["input"] = arr{opening}
	for range 2 {
		request["input"] = append(list(request["input"]), c.answered(t, c.send(t, request))...)
	}

	c.send(t, request)
	if reasons := c.observer.missReasons(); len(reasons) != 0 {
		t.Fatalf("unchanged history missed: %v", reasons)
	}

	opening["content"] = "edited question"
	c.send(t, request)
	want := slices.Repeat([]string{EnvelopeReasonPrefixMismatch}, 4)
	if reasons := c.observer.missReasons(); !slices.Equal(reasons, want) {
		t.Fatalf("edited opening turn: miss reasons = %v, want %v", reasons, want)
	}
	opening["content"] = "opening question"

	// The second reply's envelopes also bind the first reply's own text.
	index := slices.IndexFunc(list(request["input"]), func(item any) bool {
		return str(item.(obj)["type"]) == "message" && str(item.(obj)["role"]) == "assistant"
	})
	if index < 0 {
		t.Fatal("no assistant message in the replayed history")
	}
	list(request["input"])[index] = obj{"type": "message", "role": "assistant", "content": "edited answer"}
	c.send(t, request)
	if reasons := c.observer.missReasons(); !slices.Equal(reasons, want[:2]) {
		t.Fatalf("edited first reply: miss reasons = %v, want %v", reasons, want[:2])
	}
}

// TestPrefixBindingFollowsInstructions proves a stored conversation keeps its
// reasoning when each request sends the same instructions, and that changed
// instructions are still a mismatch.
func TestPrefixBindingFollowsInstructions(t *testing.T) {
	for _, tc := range []struct {
		name, instructions string
		want               []string
	}{
		{"same instructions", "be brief", nil},
		{"changed instructions", "be verbose", []string{EnvelopeReasonPrefixMismatch, EnvelopeReasonPrefixMismatch}},
		{"no instructions", "", []string{EnvelopeReasonPrefixMismatch, EnvelopeReasonPrefixMismatch}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codec := testReasoningCodec(t, "key")
			codec.BindPrefix = true
			store := NewContinuityStore(ContinuityConfig{Capacity: 8, TTL: time.Hour})
			c := newEnvelopeConversation(t, codec, "none", store, modelReasoning, modelCall)
			request := c.request(t)
			delete(request, "store")
			request["instructions"] = "be brief"
			output := arr{obj{"type": "function_call_output", "call_id": c.reply.Blocks[1].ID, "output": "ok"}}
			for range 2 {
				request["previous_response_id"] = decodeObj(t, c.send(t, request).Body.Bytes())["id"]
				request["input"] = output
			}
			if tc.instructions == "" {
				delete(request, "instructions")
			} else {
				request["instructions"] = tc.instructions
			}
			c.send(t, request)
			if reasons := c.observer.missReasons(); !slices.Equal(reasons, tc.want) {
				t.Errorf("miss reasons = %v, want %v", reasons, tc.want)
			}
			if got, want := strings.Count(string(c.upstream), `"type":"thinking"`), 2-len(tc.want); got != want {
				t.Errorf("thinking blocks upstream = %d, want %d", got, want)
			}
		})
	}
}

// TestUnknownExplicitKeyReason proves an envelope under a key the codec does not
// hold is refused, whatever the loss policy allows, and is counted under its own
// reason.
func TestUnknownExplicitKeyReason(t *testing.T) {
	scope := testEnvelopeScope()
	token, _ := sealArtifact(t, testEnvelopeCodec(t, strings.Repeat("a", 32)), scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	observer := &captureEnvelopeObserver{}
	context := &ExchangeContext{
		LossPolicy: allLossesPolicy(), ReasoningCodec: testEnvelopeCodec(t, strings.Repeat("b", 32)),
		ReasoningExchangeScope: scope, envelopeObserver: observer,
	}
	request := &CanonicalRequest{Turns: []CanonicalTurn{{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: token}}}}}
	if err := resolveReasoning(request, context, &ConversionReport{}); !errors.Is(err, errInvalidReasoning) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	want := EnvelopeEvent{Op: EnvelopeOpOpen, Outcome: EnvelopeOutcomeReject, Reason: EnvelopeReasonUnknownExplicitKey, Bytes: len(token)}
	if len(observer.events) != 1 || observer.events[0] != want {
		t.Fatalf("events = %+v, want %+v", observer.events, want)
	}
}

// addressStore fails every write with an error that names its address.
type addressStore struct{ failingReferenceStore }

func (addressStore) Put(context.Context, string, []byte, time.Duration) error {
	return errors.New("dial tcp redis.internal:6379: connection refused")
}

// TestSealFailureIsLogged proves the operator sees why reasoning did not reach
// the client, without the store's own error text or the artifact.
func TestSealFailureIsLogged(t *testing.T) {
	small := testReasoningCodec(t, "key")
	small.MaxArtifactBytes = 1
	for _, tc := range []struct {
		reason string
		codec  *ReasoningCodec
	}{
		{EnvelopeReasonReferenceStore, referenceCodec(t, addressStore{}, EnvelopeModeReference)},
		{ReasoningEnvelopeMissSizeLimit, small},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(previous) })

			c := newEnvelopeConversation(t, tc.codec, "none", nil, modelReasoning, modelText, modelReasoning, modelCall)
			c.send(t, c.request(t))
			if got := strings.Count(logged.String(), "reasoning envelope not sealed: "+tc.reason+"\n"); got != 1 {
				t.Errorf("seal failure lines = %d, want 1: %s", got, &logged)
			}
			for _, block := range c.reply.Blocks {
				if block.Kind == modelReasoning && (strings.Contains(logged.String(), block.Text) || strings.Contains(logged.String(), block.Opaque)) {
					t.Errorf("the log discloses the artifact: %s", &logged)
				}
			}
			if strings.Contains(logged.String(), "redis.internal") {
				t.Errorf("the log discloses the store address: %s", &logged)
			}
		})
	}
}

// blockingStore holds one operation until its context ends.
type blockingStore struct {
	ReasoningReferenceStore
	block   string
	entered chan struct{}
}

func (s *blockingStore) wait(ctx context.Context, operation string) error {
	if s.block != operation {
		return nil
	}
	close(s.entered)
	<-ctx.Done()
	return ctx.Err()
}

func (s *blockingStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := s.wait(ctx, "put"); err != nil {
		return err
	}
	return s.ReasoningReferenceStore.Put(ctx, key, value, ttl)
}

func (s *blockingStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := s.wait(ctx, "get"); err != nil {
		return nil, false, err
	}
	return s.ReasoningReferenceStore.Get(ctx, key)
}

func (s *blockingStore) CompareAndDelete(ctx context.Context, key string, expected []byte) (bool, error) {
	if err := s.wait(ctx, "delete"); err != nil {
		return false, err
	}
	return s.ReasoningReferenceStore.CompareAndDelete(ctx, key, expected)
}

// TestReferenceStoreFollowsClient proves a store operation ends when the client
// leaves. The departure is an abort: it is not counted against the store, and
// one that comes before the upstream request sends none.
func TestReferenceStoreFollowsClient(t *testing.T) {
	for _, tc := range []struct {
		operation string
		upstream  bool
	}{{"get", false}, {"delete", false}, {"put", true}} {
		t.Run(tc.operation, func(t *testing.T) {
			store := &blockingStore{ReasoningReferenceStore: NewMemoryReferenceStore(MemoryReferenceConfig{}), entered: make(chan struct{})}
			codec := referenceCodec(t, store, EnvelopeModeReference)
			codec.SingleUse = true
			c := newEnvelopeConversation(t, codec, "none", nil, modelReasoning, modelCall)
			request := c.request(t)
			request["input"] = append(list(request["input"]), c.answered(t, c.send(t, request))...)

			store.block = tc.operation
			c.observer.events, c.upstream = nil, nil
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, sink := WithOutcomeSink(ctx)
			path, _ := c.direction.client.request(false)
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(modelJSON(request))).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer envelope-test-credential")
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.handler.ServeHTTP(httptest.NewRecorder(), r)
			}()
			<-store.entered
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the store operation outlived the client")
			}
			if got := c.upstream != nil; got != tc.upstream {
				t.Errorf("upstream request sent = %v, want %v", got, tc.upstream)
			}
			for _, event := range c.observer.events {
				if event.Outcome != EnvelopeOutcomeOK {
					t.Errorf("the departure was counted as %+v", event)
				}
			}
			if outcome, recorded := sink.Load(); !tc.upstream && (!recorded || !outcome.ClientAborted) {
				t.Errorf("outcome = %+v, recorded %v; want a client abort", outcome, recorded)
			}
		})
	}
}
