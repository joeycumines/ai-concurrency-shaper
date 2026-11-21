package transcode

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminigeneratecontent"
)

func TestGeminiStreamUpstreamErrorClassificationDetectors(t *testing.T) {
	state := newGeminiResponsesStreamState(
		testStreamContext(), StrictLossPolicy(), ChatCapabilities{},
		"resp_1", "m", 1, nil,
	)
	err := state.wireError(errors.New("corrupt gemini wire"))
	var wireErr *UpstreamWireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("wireError returned %T, want *UpstreamWireError", err)
	}
	if wireErr.Protocol != UpstreamGemini {
		t.Fatalf("wireError protocol = %s, want %s", wireErr.Protocol, UpstreamGemini)
	}
	if wireErr.Status != 200 {
		t.Fatalf("wireError status = %d, want 200", wireErr.Status)
	}
	if !strings.Contains(wireErr.Error(), "corrupt gemini wire") {
		t.Fatalf("wireError lost its cause: %v", wireErr)
	}
}

func TestGeminiStreamUpstreamAccumulatedBoundsDetectors(t *testing.T) {
	state := newGeminiResponsesStreamState(
		testStreamContext(), StrictLossPolicy(), ChatCapabilities{},
		"resp_1", "m", 1, nil,
	)
	near := strings.Repeat("x", maxStreamAccumulatedBytes-1)
	var b strings.Builder
	b.WriteString(near)
	if err := state.checkAccumulated(&b, 2, "text"); err == nil {
		t.Fatal("checkAccumulated accepted a delta past the per-buffer bound")
	}
	if state.totalAccumulated != 0 {
		t.Fatalf("rejected delta changed accumulated total to %d", state.totalAccumulated)
	}
	state.totalAccumulated = maxStreamTotalAccumulatedBytes - 1
	b.Reset()
	if err := state.checkAccumulated(&b, 2, "text"); err == nil {
		t.Fatal("checkAccumulated accepted a delta past the exchange total")
	}
}

// A failed Chat-to-Gemini stream must end with a Gemini error envelope, not
// an empty frame. The converter is built through the production mapping path
// so this detector binds the exact composition used on a real route.
func TestChatToGeminiConverterErrorEventDetector(t *testing.T) {
	c := oracleConverter(t, oracleDirectionForName("gemini_chat"))
	frame, ok := c.ErrorEvent(errors.New("stream failed"))
	if !ok {
		t.Fatal("ErrorEvent reported no frame for a failed stream")
	}
	var env geminigeneratecontent.ErrorEnvelope
	if err := json.Unmarshal(frame.Data, &env); err != nil {
		t.Fatalf("ErrorEvent frame is not a Gemini error envelope: %v (%s)", err, frame.Data)
	}
	if env.Error.Code != http.StatusBadGateway {
		t.Fatalf("error envelope code = %d, want %d", env.Error.Code, http.StatusBadGateway)
	}
	if !strings.Contains(env.Error.Message, "stream failed") {
		t.Fatalf("error envelope lost the failure text: %+v", env.Error)
	}
}
