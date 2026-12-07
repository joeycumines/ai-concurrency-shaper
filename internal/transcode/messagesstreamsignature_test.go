package transcode

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestMessagesInitialSignaturesRespectAggregateBudget(t *testing.T) {
	state := newAnthropicUpstreamResponsesStreamState("resp_1", "m", permissiveLossPolicy())
	state.ctx = testStreamContext()
	state.ctx.ReasoningCodec = testReasoningCodec(t, "key")
	startData := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(anthropicStartSSE, "\n", 2)[1], "data: "))
	start, err := decodeAnthropicStreamFrame(SSEEvent{Event: "message_start", Data: []byte(startData)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = state.Convert(start); err != nil {
		t.Fatal(err)
	}
	// Each frame fits the normal line and frame bounds; their accumulated
	// signatures exceed the stream-wide bound, even before any block closes.
	signature := strings.Repeat("c2ln", 200*1024)
	for i := range 6 {
		data := []byte(fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":"","signature":"%s"}}`, i, signature))
		if len(data)+64 >= DefaultSSEFrameBytes || len(data)+8 >= DefaultSSELineBytes {
			t.Fatal("fixture exceeds frame/line limit")
		}
		event, err := decodeAnthropicStreamFrame(SSEEvent{Event: "content_block_start", Data: data})
		if err != nil {
			t.Fatalf("wire fixture rejected: %v", err)
		}
		_, err = state.Convert(event)
		if i < 5 {
			if err != nil {
				t.Fatalf("signature %d refused within the aggregate bound: %v", i, err)
			}
			continue
		}
		if _, ok := errors.AsType[*UpstreamWireError](err); !ok {
			t.Fatalf("aggregate overflow error = %T %v; want upstream wire failure", err, err)
		}
		if _, err := state.Convert(AnthropicStreamEvent{Type: AnthropicStreamEventTypeMessageStop}); err == nil {
			t.Fatal("stream succeeded after a signature budget failure")
		}
	}
}
