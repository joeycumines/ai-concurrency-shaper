package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// A disabled flow log is a nil capture, so every method must accept one.
func TestFlowCaptureNilIsInert(t *testing.T) {
	var fl *flowCapture
	recorder := httptest.NewRecorder()
	if got := fl.wrapWriter(recorder); got != http.ResponseWriter(recorder) {
		t.Fatalf("nil wrapWriter = %T, want the writer unchanged", got)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	fl.setClientRequest(r)
	fl.setClientBody([]byte("x"))
	fl.setStreamClassified()
	fl.setCommitted(true)
	fl.setUpstreamRequest([]byte("x"), true)
	fl.setUpstreamTarget(r)
	fl.addReport("request", ConversionReport{})
	fl.setOutcome(Outcome{})
	fl.seal()
}

// A conversion failure inside a batch must surface: a swallowed error would
// report a partial batch as a successful conversion.
func TestStreamBatchConversionError(t *testing.T) {
	orphan := []ResponsesSSEEvent{ResponseTextDeltaEvent{
		Type: "response.output_text.delta", SequenceNumber: 1, ItemID: "absent", Delta: "x",
	}}
	newGemini := func() *geminiStreamClientState {
		return newGeminiStreamClientState(&ExchangeContext{}, UpstreamChatCompletions, StrictLossPolicy(), "resp_1", "m")
	}
	if _, err := convertGeminiEvents(newGemini(), orphan); err == nil {
		t.Fatal("convertGeminiEvents accepted a delta for an unknown item")
	}
	if _, err := newChatToGeminiConverter(nil, newGemini()).convertResponsesEvents(orphan); err == nil {
		t.Fatal("chatToGeminiConverter.convertResponsesEvents accepted a delta for an unknown item")
	}
	anthropic := newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
	if _, err := newChatToAnthropicConverter(nil, anthropic).convertResponsesEvents(orphan); err == nil {
		t.Fatal("chatToAnthropicConverter.convertResponsesEvents accepted a delta for an unknown item")
	}

	oversize := strings.Repeat("<", maxGeneratedSSEFrameBytes/6+1)
	_, err := marshalGeminiChunks([]geminiResponse{{ResponseID: oversize}})
	if _, ok := errors.AsType[*SSEBoundError](err); !ok {
		t.Fatalf("marshalGeminiChunks oversize error = %v, want SSEBoundError", err)
	}
}

// The done snapshot is reconciled by the state itself, independently of the
// lifecycle validator that runs before it.
func TestAnthropicPartDoneReconciliation(t *testing.T) {
	key := responsePartKey{ItemID: "item_1"}
	newState := func(partType string) *anthropicResponsesStreamState {
		s := newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
		s.addedItems[key.ItemID] = anthropicAddedItem{itemType: "message"}
		s.partBlocks[key] = 0
		s.partsSeen[key] = partType
		return s
	}
	if _, err := newState("output_text").textDone(ResponseTextDoneEvent{ItemID: "item_1", Text: "unseen"}); err == nil {
		t.Fatal("textDone accepted text that was never streamed")
	}
	if _, err := newState("refusal").refusalDone(ResponseRefusalDoneEvent{ItemID: "item_1", Refusal: "unseen"}); err == nil {
		t.Fatal("refusalDone accepted a refusal that was never streamed")
	}
}

func TestAnthropicResponsesState(t *testing.T) {
	state := newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
	if _, err := state.messageStart(ResponseEnvelope{ID: "resp_1", Model: "m"}); err == nil {
		t.Fatal("messageStart fabricated usage under the strict policy")
	}
	state = newAnthropicResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "msg_1", "m", 1)
	if _, err := state.errorEvent(ResponseErrorEvent{Message: "failed"}); err != nil {
		t.Fatal(err)
	}
	if !state.sawTerminal || !state.sawErrorEvent {
		t.Fatalf("errorEvent terminal state = %v, %v", state.sawTerminal, state.sawErrorEvent)
	}
}

func TestStreamFailureLatch(t *testing.T) {
	failure := errors.New("latched")
	chat := newChatResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	chat.streamError = failure
	gemini := newGeminiStreamClientState(&ExchangeContext{}, UpstreamChatCompletions, StrictLossPolicy(), "resp_1", "m")
	if _, err := newChatToGeminiConverter(chat, gemini).finalizeEOF(); !errors.Is(err, failure) {
		t.Fatalf("finalizeEOF error = %v, want the latched chat failure", err)
	}

	state := newGeminiResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	state.terminalDone = true
	turns := []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}}
	converter := newGeminiToResponsesConverter(state)
	if _, _, _, _, ok := converter.continuityTurns(turns, 0); !ok {
		t.Fatal("a completed stream recorded no continuity")
	}
	converter.streamError = failure
	if _, _, _, _, ok := converter.continuityTurns(turns, 0); ok {
		t.Fatal("a failed stream recorded continuity")
	}

	strict := newGeminiResponsesStreamState(&ExchangeContext{}, StrictLossPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	if err := strict.loseThought("parts[0]"); err == nil {
		t.Fatal("loseThought dropped a thought under the strict policy")
	}
	if strict.thoughtLossNoted {
		t.Fatal("a refused thought loss was recorded as noted")
	}
}

// An unknown reasoning item registers itself, so the rejected identity is one
// that collides with an item already at the same output index.
func TestResponsesFSMReasoningIdentity(t *testing.T) {
	fsm := newResponsesStreamFSM()
	mustValidateFSM(t, fsm, fsmCreated(0), fsmMessageAdded(1, 0, "m1"))
	if err := fsm.reasoningDelta(ResponseReasoningSummaryTextDeltaEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDelta error = %v, want duplicate output index", err)
	}
	if err := fsm.reasoningDone(ResponseReasoningSummaryPartDoneEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDone error = %v, want duplicate output index", err)
	}
}

func TestCatalogErrorPath(t *testing.T) {
	handler := catalogFixture(t)
	badQuery := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	badQuery.URL.RawQuery = "format=%zz"
	if _, err := handler.catalogShapeFor(badQuery); err == nil {
		t.Fatal("catalogShapeFor accepted a malformed query")
	}
	if _, err := marshalCatalogDocument(make(chan int), 0); err == nil {
		t.Fatal("marshalCatalogDocument accepted an unmarshalable document")
	}
	rec := httptest.NewRecorder()
	handler.serveSingleModel(rec, httptest.NewRequest(http.MethodGet, "/v1/models/kimi-k3?format=bogus", nil), "kimi-k3")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("single model with an unknown format = %d, want 400", rec.Code)
	}

	oversize := bytes.Repeat([]byte("x"), int(handler.limits.ErrorResponseBytes)+1)
	for _, shape := range []CatalogShape{CatalogShapeAnthropic, CatalogShapeOpenAI} {
		rec := httptest.NewRecorder()
		handler.writeErrorBody(rec, shape, http.StatusInternalServerError, oversize)
		var body struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if got := body.Type == "error"; got != (shape == CatalogShapeAnthropic) {
			t.Fatalf("%s fallback error body = %s", shape, rec.Body)
		}
	}
}

func TestRequestRenderHelper(t *testing.T) {
	image := CanonicalImage{MediaType: "image/png", Base64: "aGk="}
	content, err := canonicalPartsToResponsesContent(CanonicalUser, []CanonicalPart{image})
	if err != nil || len(content.Parts) != 1 {
		t.Fatalf("image content = %+v, %v", content, err)
	}
	if _, err := canonicalPartsToResponsesContent(CanonicalUser, []CanonicalPart{CanonicalImage{}}); err == nil {
		t.Fatal("an image without data was rendered")
	}

	file, err := canonicalDocumentToResponsesInputFile(CanonicalDocument{Base64: "aGk=", Filename: "a.pdf"})
	if err != nil || file.FileData != "aGk=" {
		t.Fatalf("inline document = %+v, %v", file, err)
	}

	if got := responsesInputRoleFromCanonical(CanonicalUser); got != ResponsesInputRoleUser {
		t.Fatalf("user role = %q", got)
	}

	block, err := messagesMediaBlock(image, "content[0]")
	if err != nil || block.Source == nil || block.Source.Data != "aGk=" {
		t.Fatalf("media block = %+v, %v", block, err)
	}
	if block, err := messagesMediaBlock(CanonicalImage{MediaType: "image/png", URL: "https://media.test/a.png"}, "content[0]"); err != nil ||
		block.Source == nil || block.Source.URL != "https://media.test/a.png" {
		t.Fatalf("url media block = %+v, %v", block, err)
	}
	if _, err := messagesMediaBlock(CanonicalImage{URL: "https://media.test/a.png"}, "content[0]"); err == nil {
		t.Fatal("a url source without a media type was rendered")
	}
	result, err := messagesResultContent([]CanonicalPart{image}, "content[0]")
	if err != nil || len(result.ContentBlocks) != 1 {
		t.Fatalf("tool result content = %+v, %v", result, err)
	}
	if _, err := messagesToolResultBlock(
		CanonicalFunctionResult{CallID: "call_1", Parts: []CanonicalPart{CanonicalRefusal{Text: "no"}}}, "content[0]",
	); err == nil {
		t.Fatal("a tool result part without a Messages form was rendered")
	}

	var out anthropicmessages.Request
	var report ConversionReport
	if err := renderMessagesMetadata(CanonicalRequest{Metadata: map[string]string{"user_id": "u"}}, &ExchangeContext{}, &out, &report); err != nil {
		t.Fatal(err)
	}
	if out.Metadata["user_id"] != "u" {
		t.Fatalf("metadata = %v", out.Metadata)
	}

	if got := anyMap(nil); got != nil {
		t.Fatalf("anyMap(nil) = %v", got)
	}
	if got := anyMap(map[string]string{"k": "v"}); got["k"] != "v" {
		t.Fatalf("anyMap = %v", got)
	}

	unnamed := CanonicalToolChoice{Mode: "named"}
	if _, err := canonicalToolChoiceToChat(unnamed); err == nil {
		t.Fatal("a named chat tool choice without a name was rendered")
	}
	if _, err := canonicalToolChoiceToResponses(unnamed); err == nil {
		t.Fatal("a named responses tool choice without a name was rendered")
	}
}

func TestExchangePlumbing(t *testing.T) {
	var nilStore *ContinuityStore
	if nilStore.Capacity() != 0 || nilStore.TTL() != 0 {
		t.Fatalf("nil continuity store = %d, %s", nilStore.Capacity(), nilStore.TTL())
	}
	store := NewContinuityStore(ContinuityConfig{Capacity: 7, TTL: time.Minute})
	if store.Capacity() != 7 || store.TTL() != time.Minute {
		t.Fatalf("continuity store = %d, %s", store.Capacity(), store.TTL())
	}

	if _, err := BuildConvertedRequest(context.Background(), "BAD METHOD", "http://upstream.test", nil, nil); err == nil {
		t.Fatal("BuildConvertedRequest accepted an invalid method")
	}

	if got := effectiveAcceptPreference([]acceptRange{{mediaType: "*/*"}}, "application/json", "application/*"); got.acceptable {
		t.Fatal("a zero-quality wildcard is acceptable")
	}

	if got := saturatingUsageSum(0, 5); got != 5 {
		t.Fatalf("saturatingUsageSum(0, 5) = %d", got)
	}

	_, _, err := decodeGeminiResponse([]byte("{"), ChatCapabilities{}, StrictLossPolicy(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "gemini response: ") {
		t.Fatalf("malformed gemini response error = %v", err)
	}

	original := Mapping{ProfileMap: ProfileMap{Profiles: map[string]ProfileMapping{"p": {}}}}
	clone := cloneMapping(original)
	clear(original.ProfileMap.Profiles)
	if len(clone.ProfileMap.Profiles) != 1 {
		t.Fatal("cloneMapping aliases the profile map")
	}

	signatures := NewGeminiSignatureStore(GeminiSignatureConfig{})
	handler := &TranscodeHandler{cfg: HandlerConfig{
		Mapping:              Mapping{UpstreamProtocol: UpstreamGemini},
		Upstream:             &url.URL{Scheme: "http", Host: "upstream.test"},
		GeminiSignatures:     signatures,
		GeminiSignatureScope: "scope",
	}}
	handler.cfg.Mapping.ClientRoute.Path = "/v1/messages"
	if got := handler.ClientPath(); got != "/v1/messages" {
		t.Fatalf("ClientPath = %q", got)
	}
	var response CanonicalResponse
	response.Source.GeminiCallSignatures = map[string]string{"call_1": "opaque"}
	handler.storeGeminiCallSignatures(&ExchangeContext{}, response)
	if got, ok := signatures.Get("scope", "call_1"); !ok || got != "opaque" {
		t.Fatalf("stored signature = %q, %v", got, ok)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	if _, err := handler.buildUpstreamRequest(r, nil, &ExchangeContext{UpstreamModel: "a/b"}); err == nil {
		t.Fatal("buildUpstreamRequest accepted a model that is not a bare id")
	}
}

func TestStateBookkeeping(t *testing.T) {
	store := NewContinuityStore(ContinuityConfig{})
	turns := []CanonicalTurn{{Role: CanonicalUser}}
	store.Record("route", "first", turns, 0, false)
	store.Record("route", "second", turns, 0, false)
	store.removeLocked(continuityKey("route", "second"))
	if want := []string{continuityKey("route", "first")}; !reflect.DeepEqual(store.order, want) {
		t.Fatalf("order after removal = %q, want %q", store.order, want)
	}

	budget := streamBudget{partsBudget: 1}
	if err := budget.addPart(); err != nil {
		t.Fatal(err)
	}
	if err := budget.addPart(); err == nil {
		t.Fatal("addPart exceeded its bound")
	}

	budget.toolCallsBudget = 1
	if err := budget.addToolCall(); err != nil {
		t.Fatal(err)
	}
	if err := budget.addToolCall(); err == nil {
		t.Fatal("addToolCall exceeded its bound")
	}

	if sum, ok := checkedAdd(2, 3); sum != 5 || !ok {
		t.Fatalf("checkedAdd(2, 3) = %d, %v", sum, ok)
	}

	if err := flushResponse(&failingFlushRecorder{}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("flush error = %v, want the writer's failure", err)
	}

	body := &signerAttemptBody{ReadCloser: io.NopCloser(strings.NewReader("x"))}
	if err := body.Close(); err != nil || !body.consumed {
		t.Fatalf("closed signer body consumed = %v, %v", body.consumed, err)
	}
}
