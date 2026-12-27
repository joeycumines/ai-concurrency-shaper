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
	return p.argumentsScan.complete(p.complete.String())
}

// toolArgumentScan recognizes a complete object without reparsing every
// accumulated prefix. It scans each byte once to find the outer closing brace,
// then asks the JSON decoder to validate the complete object once. Invalid
// arguments stay model output and are handled by the target renderer at finish.
type toolArgumentScan struct {
	offset   int
	depth    int
	started  bool
	inString bool
	escaped  bool
	closed   bool
	valid    bool
	invalid  bool
}

func (s *toolArgumentScan) complete(arguments string) bool {
	for ; s.offset < len(arguments); s.offset++ {
		b := arguments[s.offset]
		if s.invalid {
			return false
		}
		if !s.started || s.closed {
			if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
				continue
			}
			if s.closed || b != '{' {
				s.invalid = true
				return false
			}
			s.started = true
		}
		if s.inString {
			switch {
			case s.escaped:
				s.escaped = false
			case b == '\\':
				s.escaped = true
			case b == '"':
				s.inString = false
			}
			continue
		}
		switch b {
		case '"':
			s.inString = true
		case '{', '[':
			s.depth++
		case '}', ']':
			s.depth--
			if s.depth == 0 {
				s.closed = true
			}
		}
	}
	if s.closed && !s.valid && !s.invalid {
		s.valid = json.Valid([]byte(arguments))
		s.invalid = !s.valid
	}
	return s.valid && !s.invalid
}

// continuesSealedCall reports whether a fragment addresses a call that was
// already sealed, and which one when it says. An empty continuation says nothing
// and is ignored; anything else cannot be merged back.
func (s *chatResponsesStreamState) continuesSealedCall(call ChatToolCallDelta) (sealed *pendingToolCall, ignore bool, err error) {
	id, name := derefStr(call.ID), derefStr(call.Function.Name)
	if id != "" {
		for _, closed := range s.closedCalls {
			if closed.callID == id {
				sealed = closed
				break
			}
		}
	}
	if call.Index != nil {
		pending, indexed := s.pendingCalls[*call.Index], s.sealedIndexes[*call.Index]
		if sealed != nil && (pending != nil || indexed != nil && indexed != sealed) {
			return nil, false, s.wireError(fmt.Errorf("chat tool call fragment index %d reuses the id %q of a sealed call", *call.Index, id))
		}
		if sealed == nil && pending == nil {
			sealed = indexed
			if sealed != nil && (id != "" && id != sealed.callID || name != "" && name != sealed.name) {
				return nil, false, nil // a new call reuses the index
			}
		}
	}
	if sealed == nil {
		// An omitted index is not the synthetic key of a previous call.
		// An identity-free empty tail is inert once every call has closed;
		// other fragments resolve by id, index or the sole pending call.
		return nil, call.Index == nil && len(s.pendingCalls) == 0 && len(s.closedCalls) > 0 &&
			id == "" && name == "" && strings.TrimSpace(call.Function.Arguments) == "", nil
	}
	if name != "" && name != sealed.name {
		return nil, false, s.wireError(fmt.Errorf("chat tool call name changed from %q to %q after the call was sealed", sealed.name, name))
	}
	if strings.TrimSpace(call.Function.Arguments) == "" {
		return sealed, true, nil
	}
	return nil, false, s.wireError(fmt.Errorf("chat tool call fragment continues the sealed call %q", sealed.callID))
}
