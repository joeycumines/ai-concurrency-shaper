package transcode

import (
	"io"
	"slices"
	"strings"
	"testing"
)

// TestSSEReaderPairsEveryFollowingSibling proves a reasoning carrier collects
// the ids of ALL following sibling announcements - a parallel-call turn
// announces its calls consecutively before any of their deltas, and a single
// peeking frame recorded only the first, so a later pruned sibling left the
// reasoning unpaired - while every frame is still delivered in order.
func TestSSEReaderPairsEveryFollowingSibling(t *testing.T) {
	stream := strings.Join([]string{
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"token"}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_A","type":"function_call","name":"a","arguments":""}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_B","type":"function_call","name":"b","arguments":""}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","output_index":3,"delta":"x"}`,
		``,
	}, "\n")
	reader := NewSSEReaderWithLimits(strings.NewReader(stream), 0, 0)
	reader.pairResponses = true
	first, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	want := []pairedItemID{{Type: "function_call", ID: "fc_A"}, {Type: "function_call", ID: "fc_B"}}
	if got := first.PairedItemIDs; !slices.Equal(got, want) {
		t.Fatalf("paired ids = %v, want %v", got, want)
	}
	var order []string
	for {
		frame, err := reader.Next()
		// The parser delivers a final frame together with io.EOF: consume it
		// before honoring EOF.
		if frame.Data != nil {
			order = append(order, string(frame.Data))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(order) != 3 ||
		!strings.Contains(order[0], "fc_A") ||
		!strings.Contains(order[1], "fc_B") ||
		!strings.Contains(order[2], "output_text.delta") {
		t.Fatalf("frame order = %v, want A, B, delta", order)
	}
}
