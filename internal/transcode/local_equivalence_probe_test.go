package transcode

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification"
)

// Local active-learning-style equivalence probe, without AALpy or any live
// vendor. The System Under Learning is THIS repo's
// frameConverter; the oracle is the abstract lifecycle model. Generated input
// sequences are queried against the converter and their observable bracket /
// terminal traces are checked against the same properties the model proves.
// It runs only under --integration and never claims to learn vendor behavior.

func probeChatOperation(operation int, step int) ChatStreamResponse {
	delta := ChatStreamDelta{}
	chunk := ChatStreamResponse{
		ID: "chatcmpl-probe", Object: "chat.completion.chunk",
		Created: 1710000000, Model: "m",
		Choices: []ChatChoice{{Index: 0, Delta: &delta}},
	}
	switch operation % 6 {
	case 0:
		delta.Role = new("assistant")
	case 1:
		delta.Content = new(fmt.Sprintf("t%d", step))
	case 2:
		chunk.Choices[0].FinishReason = new("stop")
	case 3:
		delta.ToolCalls = []ChatToolCallDelta{{
			Index: new(0), ID: new("call_p"), Function: ChatToolCallFunction{
				Name: new("probe"), Arguments: `{}`,
			},
		}}
	case 4:
		chunk.Choices[0].FinishReason = new("tool_calls")
	case 5:
		chunk.Choices = nil
	}
	return chunk
}

// probeSequences deterministically enumerates every four-operation sequence
// (1296 queries) rather than learning adaptively: the abstract alphabet is
// small enough that exhaustive local probing is stronger than L* sampling.
func probeSequences() [][]int {
	var out [][]int
	for a := 0; a < 6; a++ {
		for b := 0; b < 6; b++ {
			for c := 0; c < 6; c++ {
				for d := 0; d < 6; d++ {
					out = append(out, []int{a, b, c, d})
				}
			}
		}
	}
	return out
}

func TestIntegrationLocalEquivalenceProbe(t *testing.T) {
	if !*integrationFlag {
		return
	}
	// Keep the verification alphabet referenced explicitly: the probe's six
	// chat operations abstract into the model's 12-symbol alphabet via the
	// same start/delta/tool/finish/usage boundaries the converters implement.
	if _, ok := verification.InputIndex("tool_start"); !ok {
		t.Fatal("verification alphabet lost tool_start")
	}

	queries := 0
	for _, ops := range probeSequences() {
		converter := newChatToResponsesConverter(newChatResponsesStreamState(
			testStreamContext(),
			permissiveLossPolicy(),
			ChatCapabilities{},
			"resp_probe", "m", 1, nil,
		))
		frames := make([]frameEvent, 0, len(ops)+2)
		terminalBatches := 0
		for i, op := range ops {
			data, err := json.Marshal(probeChatOperation(op, i))
			if err != nil {
				t.Fatalf("marshal probe chunk: %v", err)
			}
			batch, err := converter.Convert(SSEEvent{Data: data})
			if err != nil {
				break // an invalid source sequence is a legal rejection
			}
			if batch.Terminal {
				terminalBatches++
			}
			for _, e := range batch.Events {
				frames = append(frames, frameEvent{Type: e.Type, Data: e.Data})
			}
		}
		if final, err := converter.FinalizeEOF(); err == nil {
			if final.Terminal {
				terminalBatches++
			}
			for _, e := range final.Events {
				frames = append(frames, frameEvent{Type: e.Type, Data: e.Data})
			}
		}
		trace := emittedTrace{Terminals: terminalBatches}
		for _, f := range frames {
			frame := decodeEmittedFrame(t, oracleVector{direction: "responses_chat"}, f)
			if label := emittedTerminalLabel(frame); label != "" {
				trace.TerminalHits = append(trace.TerminalHits, label)
			}
			trace.Frames = append(trace.Frames, frame)
		}
		if len(trace.Frames) == 0 {
			continue // rejected/empty trace: no lifecycle to check
		}
		if violations := checkEmittedBrackets(trace); len(violations) != 0 {
			t.Fatalf("probe sequence %v violated the model's bracket property: %v", ops, violations)
		}
		if len(trace.TerminalHits) == 0 {
			continue // aborted or truncated: the terminal property is not exercised
		}
		if violations := checkEmittedTerminals(trace); len(violations) != 0 {
			t.Fatalf("probe sequence %v violated the model's terminal property: %v", ops, violations)
		}
		queries++
	}
	// Anti-vacuity: a materially large number of traces must reach a terminal
	// and therefore both checks.
	if queries < 100 {
		t.Fatalf("local SUL probe checked only %d terminal traces, want at least 100", queries)
	}
	t.Logf("local SUL probe: %d converter traces satisfied the lifecycle invariants", queries)
}
