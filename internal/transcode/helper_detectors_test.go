package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminigeneratecontent"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/openairesponses"
)

// Direct behavioral detectors for small production helpers whose output is
// not observed by the broader converter tests. Each assertion names the real
// contract so a source mutation of that helper fails by name.

func TestHelperDetectors_PureHelpers(t *testing.T) {
	now := nowUnix()
	if now != math.Trunc(now) || now <= 0 {
		t.Fatalf("nowUnix() = %v, want positive whole seconds", now)
	}
	if got := derefInt(nil); got != 0 {
		t.Fatalf("derefInt(nil) = %d", got)
	}
	n := 42
	if got := derefInt(&n); got != 42 {
		t.Fatalf("derefInt(&42) = %d", got)
	}
	if got, err := ParseNativeProtocol("gemini"); err != nil || got != NativeGemini {
		t.Fatalf("ParseNativeProtocol(gemini) = %q %v", got, err)
	}
	if _, err := ParseNativeProtocol("bogus"); err == nil {
		t.Fatal("ParseNativeProtocol accepted unknown protocol")
	}
	if !ReservedHeaderName("authorization") || !ReservedHeaderName("Authorization") {
		t.Fatal("ReservedHeaderName missed authorization")
	}
	if ReservedHeaderName("x-custom-header") {
		t.Fatal("ReservedHeaderName reported an unreserved name")
	}
	if got := saturatingUsageDifference(10, 3); got != 7 {
		t.Fatalf("saturatingUsageDifference(10,3) = %d", got)
	}
	if got := saturatingUsageDifference(3, 10); got != 0 {
		t.Fatalf("saturatingUsageDifference(3,10) = %d", got)
	}
	if !isContextCancellationError(context.Canceled) || !isContextCancellationError(context.DeadlineExceeded) {
		t.Fatal("isContextCancellationError missed a context error")
	}
	if isContextCancellationError(errors.New("other")) {
		t.Fatal("isContextCancellationError accepted a non-cancellation error")
	}
	var present wire.Field[bool]
	present.Present = true
	present.Value = true
	if p := fieldBoolPtr(present); p == nil || !*p {
		t.Fatalf("fieldBoolPtr did not preserve true: %v", p)
	}
	if p := fieldBoolPtr(wire.Field[bool]{}); p != nil {
		t.Fatalf("fieldBoolPtr on absent field = %v, want nil", p)
	}
	cause := errors.New("cause")
	te := truncatedError{text: "truncated", err: cause}
	if te.Error() != "truncated" || !errors.Is(te, cause) {
		t.Fatalf("truncatedError = %q %v", te.Error(), errors.Unwrap(te))
	}
	sbe := &SSEBoundError{Bound: 100}
	if !strings.Contains(sbe.Error(), "100") {
		t.Fatalf("SSEBoundError = %q", sbe.Error())
	}
}

func TestHelperDetectors_Clones(t *testing.T) {
	loss := map[Feature]struct{}{FeatureTopK: {}}
	lossClone := cloneLossSet(loss)
	delete(loss, FeatureTopK)
	if _, ok := lossClone[FeatureTopK]; !ok {
		t.Fatal("cloneLossSet aliased the source map")
	}
	models := ModelMap{Exact: map[string]ModelMapping{"m": {}}}
	modelsClone := cloneModelMapValues(models)
	delete(models.Exact, "m")
	if _, ok := modelsClone.Exact["m"]; !ok {
		t.Fatal("cloneModelMapValues aliased the source map")
	}
	query := map[string]struct{}{"k": {}}
	queryClone := cloneQuerySet(query)
	delete(query, "k")
	if _, ok := queryClone["k"]; !ok {
		t.Fatal("cloneQuerySet aliased the source map")
	}
}

func TestHelperDetectors_Context(t *testing.T) {
	ctx, sink := WithOutcomeSink(context.Background())
	if sink == nil || OutcomeSinkFromContext(ctx) == nil {
		t.Fatal("WithOutcomeSink lost the sink")
	}
	if out := LocalFailureOutcome(); !out.LocalFailure || out.Provenance != ProvenanceLocalStreamValidationError {
		t.Fatalf("LocalFailureOutcome = %+v, want a local failure", out)
	}
	if q, err := parseClientQuery("beta=1&api-version=foo"); err != nil || q.Get("beta") != "1" || q.Get("api-version") != "foo" {
		t.Fatalf("parseClientQuery = %v %v", q, err)
	}
}

func TestHelperDetectors_WireAndSchema(t *testing.T) {
	// TopLevelModel extracts the model member, rejects illegal nulls, and
	// distinguishes absence from empty via TopLevelModelPresent.
	if m, err := TopLevelModel([]byte(`{"model":"m1"}`)); err != nil || m != "m1" {
		t.Fatalf("TopLevelModel = %q %v", m, err)
	}
	if m, present, err := TopLevelModelPresent([]byte(`{"model":""}`)); err != nil || !present || m != "" {
		t.Fatalf("TopLevelModelPresent(empty) = %q %v %v", m, present, err)
	}
	if _, _, err := TopLevelModelPresent([]byte(`{"model":null}`)); err == nil {
		t.Fatal("TopLevelModelPresent accepted an illegal null model")
	}
	// wire.Field presence is authoritative for omitempty.
	var absent wire.Field[string]
	if !absent.IsZero() {
		t.Fatal("absent Field should be zero")
	}
	absent.Present = true
	if absent.IsZero() {
		t.Fatal("present Field should not be zero")
	}
	// trimSpaceJSON removes JSON whitespace only.
	if got := string(wire.TrimSpace([]byte(" \n\t{}\r "))); got != "{}" {
		t.Fatalf("wire.TrimSpace = %q", got)
	}
}

func TestHelperDetectors_ContextAndComponents(t *testing.T) {
	// committed stream context flag round-trip.
	if CommittedStreamFromContext(context.Background()) {
		t.Fatal("unmarked context reported committed stream")
	}
	ctx := WithCommittedStreamContext(context.Background())
	if !CommittedStreamFromContext(ctx) {
		t.Fatal("WithCommittedStreamContext lost the flag")
	}
	// signatures are keyed by scope and call id, distinct for distinct inputs.
	k1 := geminiSignatureKey("chat", "call-1")
	k2 := geminiSignatureKey("chat", "call-2")
	if k1 == k2 || k1 == "" {
		t.Fatalf("geminiSignatureKey collision: %q %q", k1, k2)
	}
}

func TestHelperDetectors_WireShapes(t *testing.T) {
	// malformed query must be rejected.
	if _, err := parseClientQuery("%zz"); err == nil {
		t.Fatal("parseClientQuery accepted a malformed query")
	}
	// JSON string rendering must produce a quoted string.
	var buf bytes.Buffer
	writeJSONString(&buf, "hello")
	if got := buf.String(); got != `"hello"` {
		t.Fatalf("writeJSONString = %s", got)
	}
	// mapped URL keeps the upstream path and drops raw path.
	base, _ := url.Parse("http://example.com/base")
	mapped, err := BuildMappedURL(base, "/v1/messages", nil, nil)
	if err != nil || mapped.Path != "/base/v1/messages" {
		t.Fatalf("BuildMappedURL = %v %v", mapped, err)
	}
}

func TestHelperDetectors_ErrorAndItemClassification(t *testing.T) {
	// SSE bound errors are classified as upstream body failures.
	if !isSSEBoundError(&SSEBoundError{Bound: 10}) {
		t.Fatal("isSSEBoundError missed a bound error")
	}
	if isSSEBoundError(errors.New("other")) {
		t.Fatal("isSSEBoundError accepted a non-bound error")
	}
	// reasoning item classification must use the concrete item type.
	if isGeminiReasoningItem(&openResponsesItem{}) {
		t.Fatal("empty item classified as reasoning")
	}
	if !isGeminiReasoningItem(&openResponsesItem{item: &ResponsesReasoningOutputItem{}}) {
		t.Fatal("reasoning item not classified as reasoning")
	}
	// static secret returns the configured value.
	s := staticSecretSource("secret")
	if got, err := s.Secret(context.Background()); err != nil || got != "secret" {
		t.Fatalf("staticSecretSource.Secret = %q %v", got, err)
	}
}

func TestHelperDetectors_IRMarkersAndSSE(t *testing.T) {
	// canonical part/item interface markers must be implemented by the right types.
	var p any = CanonicalText{Text: "x"}
	if _, ok := p.(interface{ isCanonicalPart() }); !ok {
		t.Fatal("CanonicalText lost its part marker")
	}
	var item any = &CanonicalMessageItem{}
	if _, ok := item.(interface{ isCanonicalResponseItem() }); !ok {
		t.Fatal("CanonicalMessageItem lost its item marker")
	}
	// SSE bound error message names the bound.
	if e := (&SSEBoundError{Bound: 123}).Error(); e != "SSE frame exceeds the maximum size of 123 bytes" {
		t.Fatalf("SSEBoundError.Error = %q", e)
	}
	// gemini signature key must be non-empty and distinct across scopes.
	if got := geminiSignatureKey("a", "b"); got != "a\x00b" {
		t.Fatalf("geminiSignatureKey = %q, want scope-prefixed", got)
	}
}

func TestHelperDetectors_Wrappers(t *testing.T) {
	// nil capture must pass the body through untouched.
	var fl *flowCapture
	body := io.NopCloser(strings.NewReader("x"))
	if got := fl.wrapUpstreamBody(body, &http.Response{StatusCode: 200}); got != body {
		t.Fatal("nil flowCapture did not pass the body through")
	}
	// a capture with a real response wraps the body for teeing.
	fl = &flowCapture{}
	wrapped := fl.wrapUpstreamBody(body, &http.Response{StatusCode: 200, Header: http.Header{}})
	var buf [1]byte
	if _, err := wrapped.Read(buf[:]); err != nil || buf[0] != 'x' {
		t.Fatalf("wrapped body read = %q %v", buf, err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped body close: %v", err)
	}
}

func TestHelperDetectors_FinalPureBatch(t *testing.T) {
	ctx := WithCommittedStreamContext(context.Background())
	if !CommittedStreamFromContext(ctx) {
		t.Fatal("committed stream flag lost")
	}
	// signing transport error and unwrap.
	cause := errors.New("boom")
	se := &SigningError{Cause: cause}
	if se.Error() != "signing: boom" || errors.Unwrap(se) != cause {
		t.Fatalf("SigningError = %q %v", se.Error(), errors.Unwrap(se))
	}
	// SSE readSSEEvent handles LF, CR and CRLF.
	for _, sep := range []string{"\n", "\r", "\r\n"} {
		r := bufio.NewReader(strings.NewReader("event: message" + sep + "data: x" + sep + sep))
		ev, err := readSSEEvent(r)
		if err != nil || ev.Event != "message" || string(ev.Data) != "x" {
			t.Fatalf("readSSEEvent(%q) = %+v %v", sep, ev, err)
		}
	}
}

func TestHelperDetectors_FinalBehavior(t *testing.T) {
	// bounded error message must keep the short content and cap the long one.
	if got := BoundErrorMessage("hello", 100); got != "hello" {
		t.Fatalf("BoundErrorMessage = %q", got)
	}
	if got := BoundErrorMessage(strings.Repeat("x", 100), 10); len(got) > 10 {
		t.Fatalf("BoundErrorMessage too long: %d", len(got))
	}
	// sanitize always returns a non-nil error for a real error.
	if got := sanitizeUpstreamTransportError(errors.New("upstream")); got == nil {
		t.Fatal("sanitize returned nil")
	}
	// Gemini schema rejects unknown members and bad types, and preserves good
	// ones.
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"unknown":1}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted an unknown member")
	}
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"type":"BOGUS"}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted unknown type")
	}
	if out, err := ConvertGeminiSchema(json.RawMessage(`{"type":"STRING"}`)); err != nil || !strings.Contains(string(out), "string") {
		t.Fatalf("ConvertGeminiSchema = %s %v", out, err)
	}
	// plainToolNames maps function names only, case-sensitively.
	tools := []openairesponses.Tool{
		{Type: "function", Name: "lookup"}, {Type: "function", Name: "Lookup"}, {Type: "function"},
		{Type: "namespace", Name: "ns", Tools: []openairesponses.Tool{{Type: "function", Name: "child"}}},
	}
	if got := plainToolNames(tools); !maps.Equal(got, map[string]struct{}{"lookup": {}, "Lookup": {}}) {
		t.Fatalf("plainToolNames = %v", got)
	}
	// Gemini raw payload presence is false for an empty part.
	if geminiRawPayloadPresent(geminigeneratecontent.Part{}) {
		t.Fatal("empty Gemini part reported raw payload")
	}
}

func TestHelperDetectors_CanonicalUnionMarkers(t *testing.T) {
	cp := reflect.TypeOf((*CanonicalPart)(nil)).Elem()
	ci := reflect.TypeOf((*CanonicalResponseItem)(nil)).Elem()
	for _, tc := range []struct {
		iface reflect.Type
		impl  any
		name  string
	}{
		{cp, CanonicalText{}, "CanonicalText"},
		{cp, CanonicalRefusal{}, "CanonicalRefusal"},
		{cp, CanonicalThinkingPart{}, "CanonicalThinkingPart"},
		{cp, CanonicalImage{}, "CanonicalImage"},
		{cp, CanonicalDocument{}, "CanonicalDocument"},
		{cp, CanonicalFunctionCall{}, "CanonicalFunctionCall"},
		{cp, CanonicalFunctionResult{}, "CanonicalFunctionResult"},
		{ci, &CanonicalMessageItem{}, "CanonicalMessageItem"},
	} {
		if !reflect.TypeOf(tc.impl).Implements(tc.iface) {
			t.Fatalf("%s lost its canonical union marker", tc.name)
		}
	}
}

// Unwrap is the exported contract that lets http.ResponseController reach a
// wrapped statusRecorder's FlushError path. A direct assertion is required:
// the wrapper's own Flush fallback reaches the same delegate, so a flush-only
// test cannot observe a broken Unwrap.
func TestTeeResponseWriterUnwrapDetector(t *testing.T) {
	base := &flushCountingWriter{ResponseWriter: httptest.NewRecorder()}
	recorder := &flushRecorder{ResponseWriter: base}
	wrapped := (&flowCapture{dir: t.TempDir()}).wrapWriter(recorder)
	tee, ok := wrapped.(*teeResponseWriter)
	if !ok {
		t.Fatalf("wrapped writer = %T, want *teeResponseWriter", wrapped)
	}
	if tee.Unwrap() != recorder {
		t.Fatalf("Unwrap = %T, want the wrapped recorder %T", tee.Unwrap(), recorder)
	}
}

// Union marker methods must be inert: every canonical part and item is
// converted through these interfaces on every request, so a marker that
// panics or otherwise has side effects breaks all transcoding. Call them
// directly on real values so a body-level regression is observable.
func TestCanonicalUnionMarkerInertnessDetectors(t *testing.T) {
	var part CanonicalPart = CanonicalText{Text: "x"}
	part.isCanonicalPart()
	var item CanonicalResponseItem = &CanonicalMessageItem{}
	item.isCanonicalResponseItem()
}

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
func TestStreamBatchConversionErrorDetectors(t *testing.T) {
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
func TestAnthropicPartDoneReconciliationDetectors(t *testing.T) {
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

func TestAnthropicResponsesStateDetectors(t *testing.T) {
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

func TestStreamFailureLatchDetectors(t *testing.T) {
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
func TestResponsesFSMReasoningIdentityDetectors(t *testing.T) {
	fsm := newResponsesStreamFSM()
	mustValidateFSM(t, fsm, fsmCreated(0), fsmMessageAdded(1, 0, "m1"))
	if err := fsm.reasoningDelta(ResponseReasoningSummaryTextDeltaEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDelta error = %v, want duplicate output index", err)
	}
	if err := fsm.reasoningDone(ResponseReasoningSummaryPartDoneEvent{ItemID: "rs_1"}); err == nil || !strings.Contains(err.Error(), "duplicate output index") {
		t.Fatalf("reasoningDone error = %v, want duplicate output index", err)
	}
}

func TestCatalogErrorPathDetectors(t *testing.T) {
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

func TestRequestRenderHelperDetectors(t *testing.T) {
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

func TestExchangePlumbingDetectors(t *testing.T) {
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

func TestStateBookkeepingDetectors(t *testing.T) {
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
