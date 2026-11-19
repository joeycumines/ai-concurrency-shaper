package transcode

import (
	"errors"
	"strings"
	"testing"
)

// TestChatStreamWireErrorProtocolClass is a named behavioral detector for the
// production mutation that changes chatResponsesStreamState.wireError's
// upstream protocol/status classification. The exchange must classify corrupt
// Chat wire as an UPSTREAM Chat failure at status 200, never as a Responses
// protocol failure or a local conversion error.
func TestChatStreamWireErrorProtocolClass(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(),
		StrictLossPolicy(),
		ChatCapabilities{},
		"resp_1", "m", 1, nil,
	)
	err := state.wireError(errors.New("corrupt"))
	var wireErr *UpstreamWireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("wireError returned %T, want *UpstreamWireError", err)
	}
	if wireErr.Protocol != UpstreamChatCompletions {
		t.Fatalf("wireError protocol = %s, want %s", wireErr.Protocol, UpstreamChatCompletions)
	}
	if wireErr.Status != 200 {
		t.Fatalf("wireError status = %d, want 200", wireErr.Status)
	}
	if !strings.Contains(wireErr.Error(), "corrupt") {
		t.Fatalf("wireError lost the source error text: %v", wireErr)
	}
}
