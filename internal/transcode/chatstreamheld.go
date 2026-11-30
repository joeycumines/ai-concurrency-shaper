package transcode

import (
	"encoding/json"
	"fmt"
	"strings"
)

// A chat message has one content field and one tool_calls list, so content
// that arrives between the fragments of a tool call is not positioned inside
// the call: some upstreams interleave the two fields at will. The client
// dialects stream one block at a time and execute a call when its block
// closes, so closing it early would execute truncated arguments. Content is
// therefore held until every announced call has its complete arguments.

// deferContent reports whether the delta's content must wait for an open call.
func (s *chatResponsesStreamState) deferContent(delta *ChatStreamDelta) bool {
	return deltaContentLen(delta) > 0 && s.toolCallIncomplete()
}

func deltaContentLen(delta *ChatStreamDelta) int {
	n := 0
	for _, text := range []*string{delta.Content, delta.Refusal, delta.Reasoning, delta.ReasoningContent} {
		n += len(derefStr(text))
	}
	return n
}

func (s *chatResponsesStreamState) holdContent(delta *ChatStreamDelta) error {
	// The held bytes are charged again when they are converted; this bounds
	// them while they wait.
	s.heldBytes += deltaContentLen(delta)
	if s.heldBytes > maxStreamAccumulatedBytes {
		return s.wireError(fmt.Errorf(
			"chat content held behind an open tool call exceeds %d bytes", maxStreamAccumulatedBytes,
		))
	}
	if !s.heldContentNoted {
		if err := s.report.Note(
			FeatureChatContentDuringToolCall,
			"choices[].delta",
			"content that arrived while a tool call's arguments were incomplete was emitted after the call",
		); err != nil {
			return err
		}
		s.heldContentNoted = true
	}
	content := *delta
	content.ToolCalls = nil
	s.heldContent = append(s.heldContent, &content)
	return nil
}

// releaseContent seals the open calls and converts the held content in its
// arrival order.
func (s *chatResponsesStreamState) releaseContent() ([]ResponsesSSEEvent, error) {
	events := s.closePendingToolCalls()
	held := s.heldContent
	s.heldContent, s.heldBytes = nil, 0
	for _, delta := range held {
		content, err := s.convertContent(delta)
		if err != nil {
			return nil, err
		}
		events = append(events, content...)
	}
	return events, nil
}

// toolCallIncomplete reports whether an announced call may still receive
// arguments. A complete JSON object cannot be extended, so its call is over.
func (s *chatResponsesStreamState) toolCallIncomplete() bool {
	for _, pending := range s.pendingCalls {
		if pending.started && !pending.argumentsComplete() {
			return true
		}
	}
	return false
}

func (p *pendingToolCall) argumentsComplete() bool {
	// The verdict can only change when a fragment arrives, and content may
	// arrive many times between two fragments.
	if p.checkedLen != p.complete.Len() {
		p.checkedLen = p.complete.Len()
		arguments := strings.TrimSpace(p.complete.String())
		p.checkedComplete = strings.HasPrefix(arguments, "{") && json.Valid([]byte(arguments))
	}
	return p.checkedComplete
}

// continuesSealedCall reports whether a fragment addresses a call that was
// already sealed. An empty continuation says nothing and is ignored; anything
// else cannot be merged back.
func (s *chatResponsesStreamState) continuesSealedCall(call ChatToolCallDelta) (bool, error) {
	index := -1
	if call.Index != nil {
		index = *call.Index
	}
	sealed, ok := s.sealedIndexes[index]
	if !ok {
		return false, nil
	}
	if _, reopened := s.pendingCalls[index]; reopened {
		return false, nil
	}
	if id := derefStr(call.ID); id != "" && id != sealed.callID {
		return false, nil
	}
	if name := derefStr(call.Function.Name); name != "" && name != sealed.name {
		return false, nil // a new call that reuses the index
	}
	if strings.TrimSpace(call.Function.Arguments) == "" {
		return true, nil
	}
	if call.Index == nil {
		return false, s.wireError(fmt.Errorf(
			"chat tool call fragment without an index continues the sealed call %q", sealed.callID,
		))
	}
	return false, s.wireError(fmt.Errorf(
		"chat tool call fragment index %d continues the sealed call %q", index, sealed.callID,
	))
}
