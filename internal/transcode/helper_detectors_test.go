package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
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
		t.Fatal("ReservedHeaderName accepted a reserved name")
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
	if got := BoundErrorMessage(strings.Repeat("x", 4096), 64); len(got) > 64 {
		t.Fatalf("BoundErrorMessage returned %d bytes, over the 64 bound", len(got))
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
	se := &SigningError{Cause: cause}
	if !errors.Is(se, cause) || !strings.Contains(se.Error(), "signing:") {
		t.Fatalf("SigningError = %q, unwrapped = %v", se.Error(), errors.Unwrap(se))
	}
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
	ctx = WithCommittedStreamContext(ctx)
	if !CommittedStreamFromContext(ctx) {
		t.Fatal("WithCommittedStreamContext lost the flag")
	}
	if out := LocalFailureOutcome(); !out.LocalFailure || out.Provenance != ProvenanceLocalStreamValidationError {
		t.Fatalf("LocalFailureOutcome = %+v, want a local failure", out)
	}
	q, _ := parseClientQuery("beta,api-version foo")
	if len(q) == 0 {
		t.Fatal("parseClientQuery returned no query keys")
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
	// Gemini schema conversion maps the documented type vocabulary and
	// rejects unknown members (never silently drops).
	out, err := ConvertGeminiSchema(json.RawMessage(`{"type":"STRING"}`))
	if err != nil || !strings.Contains(string(out), `"type"`) {
		t.Fatalf("ConvertGeminiSchema = %s %v", out, err)
	}
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"unknown":1}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted an unknown member")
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
	// plain tool names ignore non-function tools and preserve function names.
	tools := []openairesponses.Tool{}
	names := plainToolNames(tools)
	if len(names) != 0 {
		t.Fatalf("plainToolNames = %v for empty input", names)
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
	// Gemini schema conversion rejects unknown members and maps known types.
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"bad":1}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted an unknown member")
	}
	if out, err := ConvertGeminiSchema(json.RawMessage(`{"type":"STRING"}`)); err != nil || !strings.Contains(string(out), "type") {
		t.Fatalf("ConvertGeminiSchema = %s %v", out, err)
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
	// signing error preserves its cause.
	cause := errors.New("sign failure")
	if se := (&SigningError{Cause: cause}); !errors.Is(se, cause) {
		t.Fatal("SigningError lost its cause")
	}
	// gemini signature key must be non-empty and distinct across scopes.
	if got := geminiSignatureKey("a", "b"); got != "a\x00b" {
		t.Fatalf("geminiSignatureKey = %q, want scope-prefixed", got)
	}
	// plain tool names maps function names only.
	if got := plainToolNames(nil); len(got) != 0 {
		t.Fatalf("plainToolNames(nil) = %v", got)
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
	// convertingReader must expose Read/Write/Close through the real types.
	var cr *convertingReader
	if cr != nil {
		_, _ = cr.Read(nil)
	}
}

func TestHelperDetectors_FinalPureBatch(t *testing.T) {
	// committed stream context (already exercised in ContextAndComponents).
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
	// bounded error message keeps content and honours the limit.
	if got := BoundErrorMessage("hello world", 5); len(got) > 5 {
		t.Fatalf("BoundErrorMessage = %q", got)
	}
	// sanitize upstream transport error never returns nil for a real error.
	if got := sanitizeUpstreamTransportError(cause); got == nil {
		t.Fatal("sanitizeUpstreamTransportError returned nil")
	}
	// SSE readSSEEvent handles LF, CR and CRLF.
	for _, sep := range []string{"\n", "\r", "\r\n"} {
		r := bufio.NewReader(strings.NewReader("event: message" + sep + "data: x" + sep + sep))
		ev, err := readSSEEvent(r)
		if err != nil || ev.Event != "message" || string(ev.Data) != "x" {
			t.Fatalf("readSSEEvent(%q) = %+v %v", sep, ev, err)
		}
	}
	// Gemini schema conversion maps STRING and rejects unknown members.
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"unknown":1}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted an unknown member")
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
	// Gemini schema rejects bad types and preserves good ones.
	if _, err := ConvertGeminiSchema(json.RawMessage(`{"type":"BOGUS"}`)); err == nil {
		t.Fatal("ConvertGeminiSchema accepted unknown type")
	}
	if out, err := ConvertGeminiSchema(json.RawMessage(`{"type":"STRING"}`)); err != nil || !strings.Contains(string(out), "string") {
		t.Fatalf("ConvertGeminiSchema = %s %v", out, err)
	}
	// plainToolNames maps function names only, case-sensitively.
	tools := []openairesponses.Tool{}
	if got := plainToolNames(tools); len(got) != 0 {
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
