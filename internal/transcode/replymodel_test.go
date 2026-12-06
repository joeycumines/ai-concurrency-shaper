package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// A modelReply is what an upstream means to say. The encoders below spell it
// in each upstream dialect and the accumulators in replyaccumulate_test.go
// rebuild it as each client's SDK would. Neither shares code with the
// converters under test, so a converter is right exactly when the reply that
// comes out is the reply that went in.

type modelKind byte

const (
	modelText modelKind = iota
	modelReasoning
	modelRefusal
	modelCall
	modelKinds
)

type modelBlock struct {
	Kind modelKind
	Text string // text, reasoning, refusal; the JSON arguments of a call
	ID   string
	Name string

	// Opaque is what the upstream attached for itself: a signature or a
	// ciphertext.
	Opaque string
}

type modelReply struct {
	Blocks []modelBlock
	Stop   string // end, length, filter
	Usage  modelUsage
}

// modelUsage counts cached input inside Input and reasoning inside Output.
type modelUsage struct{ Input, Cached, Output, Reasoning int64 }

func (r modelReply) calls() (n int) {
	for _, b := range r.Blocks {
		if b.Kind == modelCall {
			n++
		}
	}
	return n
}

// modelSplit cuts a string into the fragments a stream delivers.
type modelSplit func(string) []string

func splitWhole(s string) []string { return []string{s} }

func splitRunes(s string) (out []string) {
	for _, r := range s {
		out = append(out, string(r))
	}
	if out == nil {
		out = []string{""}
	}
	return out
}

func splitHalves(s string) []string {
	runes := []rune(s)
	half := len(runes) / 2
	return []string{string(runes[:half]), string(runes[half:])}
}

type modelUpstream struct {
	protocol UpstreamProtocol
	path     string
	// stream returns whole SSE events, so a fault can be injected between them.
	stream func(modelReply, modelSplit) []string
	batch  func(modelReply) string
	// read is what the upstream's own client would make of a stream.
	read func([]sseEvent) assembledReply
}

var modelUpstreams = []modelUpstream{
	{UpstreamChatCompletions, "/v1/chat/completions", encodeChatStream, encodeChatBatch, accumulateChat},
	{UpstreamResponses, "/v1/responses", encodeResponsesStream, encodeResponsesBatch, accumulateResponses},
	{UpstreamMessages, "/v1/messages", encodeMessagesStream, encodeMessagesBatch, accumulateMessagesReply},
	{UpstreamGemini, "/v1beta", encodeGeminiStream, encodeGeminiBatch, accumulateGemini},
	{UpstreamInteractions, "/v1beta/interactions", encodeInteractionsStream, encodeInteractionsBatch, accumulateInteractions},
}

func modelJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSpace(buf.String())
}

func namedEvent(name string, v any) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", name, modelJSON(v))
}

func dataEvent(v any) string { return "data: " + modelJSON(v) + "\n\n" }

type obj = map[string]any
type arr = []any

func chatUsage(u modelUsage) obj {
	return obj{
		"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Input + u.Output,
		"prompt_tokens_details":     obj{"cached_tokens": u.Cached},
		"completion_tokens_details": obj{"reasoning_tokens": u.Reasoning},
	}
}

func chatFinish(r modelReply) string {
	switch {
	case r.Stop == "length":
		return "length"
	case r.Stop == "filter":
		return "content_filter"
	case r.calls() > 0:
		return "tool_calls"
	}
	return "stop"
}

func encodeChatStream(r modelReply, split modelSplit) (out []string) {
	chunk := func(choices arr, usage any) {
		c := obj{"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1710000000, "model": "m", "choices": choices}
		if usage != nil {
			c["usage"] = usage
		}
		out = append(out, dataEvent(c))
	}
	delta := func(d obj, finish any) {
		chunk(arr{obj{"index": 0, "delta": d, "finish_reason": finish}}, nil)
	}
	delta(obj{"role": "assistant", "content": ""}, nil)
	call := 0
	for _, b := range r.Blocks {
		switch b.Kind {
		case modelText, modelReasoning, modelRefusal:
			field := map[modelKind]string{modelText: "content", modelReasoning: "reasoning_content", modelRefusal: "refusal"}[b.Kind]
			for _, s := range split(b.Text) {
				delta(obj{field: s}, nil)
			}
		case modelCall:
			delta(obj{"tool_calls": arr{obj{"index": call, "id": b.ID, "type": "function", "function": obj{"name": b.Name, "arguments": ""}}}}, nil)
			for _, s := range split(b.Text) {
				delta(obj{"tool_calls": arr{obj{"index": call, "function": obj{"arguments": s}}}}, nil)
			}
			call++
		}
	}
	delta(obj{}, chatFinish(r))
	chunk(arr{}, chatUsage(r.Usage))
	return append(out, "data: [DONE]\n\n")
}

func encodeChatBatch(r modelReply) string {
	message := obj{"role": "assistant", "content": nil}
	var calls arr
	join := func(field string, text string) {
		old, _ := message[field].(string)
		message[field] = old + text
	}
	for _, b := range r.Blocks {
		switch b.Kind {
		case modelText:
			join("content", b.Text)
		case modelReasoning:
			join("reasoning_content", b.Text)
		case modelRefusal:
			join("refusal", b.Text)
		case modelCall:
			calls = append(calls, obj{"id": b.ID, "type": "function", "function": obj{"name": b.Name, "arguments": b.Text}})
		}
	}
	if calls != nil {
		message["tool_calls"] = calls
	}
	return modelJSON(obj{
		"id": "chatcmpl-1", "object": "chat.completion", "created": 1710000000, "model": "m",
		"choices": arr{obj{"index": 0, "message": message, "finish_reason": chatFinish(r)}},
		"usage":   chatUsage(r.Usage),
	})
}

func responsesItem(i int, b modelBlock, status string) obj {
	switch b.Kind {
	case modelReasoning:
		summary := arr{}
		for _, part := range splitHalves(b.Text) {
			summary = append(summary, obj{"type": "summary_text", "text": part})
		}
		item := obj{"id": fmt.Sprintf("rs_%d", i), "type": "reasoning", "status": status, "summary": summary}
		if b.Opaque != "" {
			item["encrypted_content"] = b.Opaque
		}
		return item
	case modelCall:
		return obj{"id": fmt.Sprintf("fc_%d", i), "type": "function_call", "status": status, "call_id": b.ID, "name": b.Name, "arguments": b.Text}
	}
	return obj{"id": fmt.Sprintf("msg_%d", i), "type": "message", "role": "assistant", "status": status, "content": arr{responsesPart(b)}}
}

func responsesPart(b modelBlock) obj {
	if b.Kind == modelRefusal {
		return obj{"type": "refusal", "refusal": b.Text}
	}
	return obj{"type": "output_text", "text": b.Text, "annotations": arr{}}
}

func responsesEnvelope(r modelReply, status string, final bool) obj {
	env := obj{
		"id": "resp_up", "object": "response", "created_at": 1710000000, "status": status, "error": nil,
		"incomplete_details": nil, "instructions": nil, "max_output_tokens": nil, "model": "m", "output": arr{},
		"parallel_tool_calls": true, "previous_response_id": nil, "temperature": 1, "tool_choice": "auto", "tools": arr{},
		"top_p": 1, "metadata": obj{}, "usage": nil,
	}
	if !final {
		return env
	}
	output := arr{}
	for i, b := range r.Blocks {
		output = append(output, responsesItem(i, b, "completed"))
	}
	env["output"] = output
	env["usage"] = obj{
		"input_tokens": r.Usage.Input, "input_tokens_details": obj{"cached_tokens": r.Usage.Cached},
		"output_tokens": r.Usage.Output, "output_tokens_details": obj{"reasoning_tokens": r.Usage.Reasoning},
		"total_tokens": r.Usage.Input + r.Usage.Output,
	}
	switch r.Stop {
	case "length":
		env["incomplete_details"] = obj{"reason": "max_output_tokens"}
	case "filter":
		env["incomplete_details"] = obj{"reason": "content_filter"}
	}
	return env
}

func responsesStatus(r modelReply) string {
	if r.Stop == "end" {
		return "completed"
	}
	return "incomplete"
}

func encodeResponsesStream(r modelReply, split modelSplit) (out []string) {
	seq := 0
	emit := func(name string, v obj) {
		v["type"], v["sequence_number"] = name, seq
		seq++
		out = append(out, namedEvent(name, v))
	}
	emit("response.created", obj{"response": responsesEnvelope(r, "in_progress", false)})
	emit("response.in_progress", obj{"response": responsesEnvelope(r, "in_progress", false)})
	for i, b := range r.Blocks {
		item := responsesItem(i, b, "completed")
		id := item["id"]
		open := responsesItem(i, modelBlock{Kind: b.Kind, ID: b.ID, Name: b.Name}, "in_progress")
		switch b.Kind {
		case modelReasoning:
			open["summary"] = arr{}
		case modelText, modelRefusal:
			open["content"] = arr{}
		}
		emit("response.output_item.added", obj{"output_index": i, "item": open})
		at := func(v obj) obj {
			v["item_id"], v["output_index"] = id, i
			return v
		}
		switch b.Kind {
		case modelReasoning:
			for n, part := range splitHalves(b.Text) {
				emit("response.reasoning_summary_part.added", at(obj{"summary_index": n, "part": obj{"type": "summary_text", "text": ""}}))
				for _, s := range split(part) {
					emit("response.reasoning_summary_text.delta", at(obj{"summary_index": n, "delta": s}))
				}
				emit("response.reasoning_summary_text.done", at(obj{"summary_index": n, "text": part}))
				emit("response.reasoning_summary_part.done", at(obj{"summary_index": n, "part": obj{"type": "summary_text", "text": part}}))
			}
		case modelCall:
			for _, s := range split(b.Text) {
				emit("response.function_call_arguments.delta", at(obj{"delta": s}))
			}
			emit("response.function_call_arguments.done", at(obj{"arguments": b.Text}))
		default:
			emit("response.content_part.added", at(obj{"content_index": 0, "part": responsesPart(modelBlock{Kind: b.Kind})}))
			for _, s := range split(b.Text) {
				if b.Kind == modelRefusal {
					emit("response.refusal.delta", at(obj{"content_index": 0, "delta": s}))
				} else {
					emit("response.output_text.delta", at(obj{"content_index": 0, "delta": s, "logprobs": arr{}}))
				}
			}
			if b.Kind == modelRefusal {
				emit("response.refusal.done", at(obj{"content_index": 0, "refusal": b.Text}))
			} else {
				emit("response.output_text.done", at(obj{"content_index": 0, "text": b.Text, "logprobs": arr{}}))
			}
			emit("response.content_part.done", at(obj{"content_index": 0, "part": responsesPart(b)}))
		}
		emit("response.output_item.done", obj{"output_index": i, "item": item})
	}
	status := responsesStatus(r)
	emit("response."+status, obj{"response": responsesEnvelope(r, status, true)})
	return out
}

func encodeResponsesBatch(r modelReply) string {
	return modelJSON(responsesEnvelope(r, responsesStatus(r), true))
}

func modelMessagesStop(r modelReply) string {
	switch {
	case r.Stop == "length":
		return "max_tokens"
	case r.Stop == "filter":
		return "refusal"
	case r.calls() > 0:
		return "tool_use"
	}
	return "end_turn"
}

func encodeMessagesUsage(u modelUsage) obj {
	return obj{
		"input_tokens": u.Input - u.Cached, "cache_read_input_tokens": u.Cached, "cache_creation_input_tokens": 0,
		"output_tokens": u.Output, "output_tokens_details": obj{"thinking_tokens": u.Reasoning},
	}
}

func encodeMessagesStream(r modelReply, split modelSplit) (out []string) {
	emit := func(name string, v obj) {
		v["type"] = name
		out = append(out, namedEvent(name, v))
	}
	start := encodeMessagesUsage(r.Usage)
	start["output_tokens"] = 0
	emit("message_start", obj{"message": obj{
		"id": "msg_up", "type": "message", "role": "assistant", "model": "m", "content": arr{},
		"stop_reason": nil, "stop_sequence": nil, "usage": start,
	}})
	for i, b := range r.Blocks {
		var block obj
		var field, kind string
		switch b.Kind {
		case modelReasoning:
			block, kind, field = obj{"type": "thinking", "thinking": "", "signature": ""}, "thinking_delta", "thinking"
		case modelCall:
			block, kind, field = obj{"type": "tool_use", "id": b.ID, "name": b.Name, "input": obj{}}, "input_json_delta", "partial_json"
		default:
			block, kind, field = obj{"type": "text", "text": ""}, "text_delta", "text"
		}
		emit("content_block_start", obj{"index": i, "content_block": block})
		for _, s := range split(b.Text) {
			emit("content_block_delta", obj{"index": i, "delta": obj{"type": kind, field: s}})
		}
		if b.Kind == modelReasoning {
			emit("content_block_delta", obj{"index": i, "delta": obj{"type": "signature_delta", "signature": b.Opaque}})
		}
		emit("content_block_stop", obj{"index": i})
	}
	emit("message_delta", obj{"delta": obj{"stop_reason": modelMessagesStop(r), "stop_sequence": nil}, "usage": encodeMessagesUsage(r.Usage)})
	emit("message_stop", obj{})
	return out
}

func encodeMessagesBatch(r modelReply) string {
	content := arr{}
	for _, b := range r.Blocks {
		switch b.Kind {
		case modelReasoning:
			content = append(content, obj{"type": "thinking", "thinking": b.Text, "signature": b.Opaque})
		case modelCall:
			content = append(content, obj{"type": "tool_use", "id": b.ID, "name": b.Name, "input": json.RawMessage(b.Text)})
		default:
			content = append(content, obj{"type": "text", "text": b.Text})
		}
	}
	return modelJSON(obj{
		"id": "msg_up", "type": "message", "role": "assistant", "model": "m", "content": content,
		"stop_reason": modelMessagesStop(r), "stop_sequence": nil, "usage": encodeMessagesUsage(r.Usage),
	})
}

func geminiFinish(r modelReply) string {
	switch r.Stop {
	case "length":
		return "MAX_TOKENS"
	case "filter":
		return "SAFETY"
	}
	return "STOP"
}

func geminiModelUsage(u modelUsage) obj {
	return obj{
		"promptTokenCount": u.Input, "cachedContentTokenCount": u.Cached, "candidatesTokenCount": u.Output - u.Reasoning,
		"thoughtsTokenCount": u.Reasoning, "totalTokenCount": u.Input + u.Output,
	}
}

func geminiModelPart(b modelBlock, text string) obj {
	part := obj{"text": text}
	switch b.Kind {
	case modelReasoning:
		part["thought"] = true
	case modelCall:
		part = obj{"functionCall": obj{"id": b.ID, "name": b.Name, "args": json.RawMessage(b.Text)}}
	}
	if b.Opaque != "" {
		part["thoughtSignature"] = b.Opaque
	}
	return part
}

func encodeGeminiStream(r modelReply, split modelSplit) (out []string) {
	emit := func(parts arr, finish string) {
		candidate := obj{"index": 0, "content": obj{"role": "model", "parts": parts}}
		if finish != "" {
			candidate["finishReason"] = finish
		}
		out = append(out, dataEvent(obj{
			"candidates": arr{candidate}, "usageMetadata": geminiModelUsage(r.Usage), "modelVersion": "m", "responseId": "r",
		}))
	}
	for _, b := range r.Blocks {
		if b.Kind == modelCall {
			emit(arr{geminiModelPart(b, "")}, "")
			continue
		}
		fragments := split(b.Text)
		for n, s := range fragments {
			part := b
			if n < len(fragments)-1 {
				part.Opaque = "" // the signature comes with the last fragment
			}
			emit(arr{geminiModelPart(part, s)}, "")
		}
	}
	emit(arr{}, geminiFinish(r))
	return out
}

func encodeGeminiBatch(r modelReply) string {
	parts := arr{}
	for _, b := range r.Blocks {
		parts = append(parts, geminiModelPart(b, b.Text))
	}
	return modelJSON(obj{
		"candidates":    arr{obj{"index": 0, "content": obj{"role": "model", "parts": parts}, "finishReason": geminiFinish(r)}},
		"usageMetadata": geminiModelUsage(r.Usage), "modelVersion": "m", "responseId": "r",
	})
}
