package transcode

import (
	"encoding/json"
	"fmt"
	"strings"
)

// assembledReply is what a client holds when an exchange ends. Problems lists
// every lifecycle rule of the client dialect that the delivered events broke.
type assembledReply struct {
	Blocks   []modelBlock
	Stop     string // end, length, filter
	Usage    modelUsage
	Failed   bool // ended in exactly one error
	Done     bool // ended in exactly one success terminal
	Problems []string
}

func (a *assembledReply) problem(format string, args ...any) {
	a.Problems = append(a.Problems, fmt.Sprintf(format, args...))
}

// append adds content, merging adjacent text: no dialect promises that a block
// boundary between two texts survives.
func (a *assembledReply) append(b modelBlock) {
	if b.Kind == modelRefusal {
		b.Kind = modelText
	}
	b.Opaque = ""
	if b.Kind != modelCall {
		if b.Text == "" {
			return
		}
		if n := len(a.Blocks); n > 0 && a.Blocks[n-1].Kind == b.Kind {
			a.Blocks[n-1].Text += b.Text
			return
		}
	}
	a.Blocks = append(a.Blocks, b)
}

type modelClient struct {
	protocol ClientProtocol
	path     string
	request  func(stream bool) (path, body string)
	stream   func(events []sseEvent) assembledReply
	batch    func(body []byte) assembledReply
}

type sseEvent struct {
	name string
	data string
	doc  obj
}

// parseClientSSE reads a delivered stream as the SSE specification does.
func parseClientSSE(body string) (events []sseEvent, problems []string) {
	if body != "" && !strings.HasSuffix(body, "\n\n") {
		problems = append(problems, "stream ends inside an event")
	}
	for block := range strings.SplitSeq(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		if block == "" {
			continue
		}
		var e sseEvent
		for line := range strings.SplitSeq(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				e.name = line[len("event: "):]
			case strings.HasPrefix(line, "data: "):
				e.data += line[len("data: "):]
			default:
				problems = append(problems, fmt.Sprintf("unexpected line %q", line))
			}
		}
		if e.data != "[DONE]" {
			if err := json.Unmarshal([]byte(e.data), &e.doc); err != nil {
				problems = append(problems, fmt.Sprintf("event %q: %v", e.data, err))
			}
		}
		events = append(events, e)
	}
	return events, problems
}

func str(v any) string { s, _ := v.(string); return s }
func num(v any) int64  { f, _ := v.(float64); return int64(f) }
func sub(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(obj)
		v = m[p]
	}
	return v
}
func list(v any) arr { l, _ := v.(arr); return l }

var modelClients = []modelClient{
	{ClientResponses, "/v1/responses", responsesModelRequest, accumulateResponses, assembleResponsesBatch},
	{ClientMessages, "/v1/messages", messagesModelRequest, accumulateMessagesReply, assembleMessagesBatch},
	{ClientGemini, "/v1beta/models/{model}:generateContent", geminiModelRequest, accumulateGemini, assembleGeminiBatch},
	{ClientInteractions, "/v1beta/interactions", interactionsModelRequest, accumulateInteractions, assembleInteractionsBatch},
}

// The requests declare the tools the generated replies call, one of them in a
// namespace where the dialect has one, and ask for reasoning to be visible.
func responsesModelRequest(stream bool) (string, string) {
	return "/v1/responses", modelJSON(obj{
		"model": "m", "stream": stream, "max_output_tokens": 64,
		"input": arr{obj{"role": "user", "content": arr{obj{"type": "input_text", "text": "hi"}}}},
		"tools": arr{
			obj{"type": "function", "name": "f", "strict": false, "parameters": obj{"type": "object"}},
			obj{"type": "function", "name": "g", "strict": false, "parameters": obj{"type": "object"}},
		},
	})
}

func messagesModelRequest(stream bool) (string, string) {
	return "/v1/messages", modelJSON(obj{
		"model": "m", "stream": stream, "max_tokens": 64,
		"messages": arr{obj{"role": "user", "content": "hi"}},
		"tools": arr{
			obj{"name": "f", "input_schema": obj{"type": "object"}},
			obj{"name": "g", "input_schema": obj{"type": "object"}},
		},
	})
}

func geminiModelRequest(stream bool) (string, string) {
	path := "/v1beta/models/m:generateContent"
	if stream {
		path = "/v1beta/models/m:streamGenerateContent?alt=sse"
	}
	return path, modelJSON(obj{
		"contents": arr{obj{"role": "user", "parts": arr{obj{"text": "hi"}}}},
		"tools": arr{obj{"functionDeclarations": arr{
			obj{"name": "f", "parameters": obj{"type": "OBJECT"}},
			obj{"name": "g", "parameters": obj{"type": "OBJECT"}},
		}}},
		"generationConfig": obj{"maxOutputTokens": 64, "thinkingConfig": obj{"includeThoughts": true}},
	})
}

func responsesBlocks(output arr) (blocks []modelBlock) {
	for _, item := range output {
		switch str(sub(item, "type")) {
		case "message":
			for _, part := range list(sub(item, "content")) {
				blocks = append(blocks, modelBlock{Kind: modelText, Text: str(sub(part, "text")) + str(sub(part, "refusal"))})
			}
		case "reasoning":
			for _, part := range list(sub(item, "summary")) {
				blocks = append(blocks, modelBlock{Kind: modelReasoning, Text: str(sub(part, "text"))})
			}
		case "function_call":
			blocks = append(blocks, modelBlock{Kind: modelCall, ID: str(sub(item, "call_id")), Name: str(sub(item, "name")), Text: str(sub(item, "arguments"))})
		}
	}
	return blocks
}

func (a *assembledReply) responsesTerminal(response any) {
	a.Done = true
	a.Stop = "end"
	if reason := str(sub(response, "incomplete_details", "reason")); reason == "max_output_tokens" {
		a.Stop = "length"
	} else if reason == "content_filter" {
		a.Stop = "filter"
	}
	if status := str(sub(response, "status")); (status == "completed") != (a.Stop == "end") {
		a.problem("status %q with incomplete_details %v", status, sub(response, "incomplete_details"))
	}
	// The SDK types these as required.
	for _, field := range []string{"id", "object", "created_at", "model", "output", "parallel_tool_calls", "tool_choice", "tools"} {
		if sub(response, field) == nil {
			a.problem("terminal response has no %s", field)
		}
	}
	if num(sub(response, "created_at")) == 0 {
		a.problem("terminal response has no creation time")
	}
	usage := sub(response, "usage")
	if usage != nil && (sub(usage, "input_tokens_details") == nil || sub(usage, "output_tokens_details") == nil) {
		a.problem("terminal usage is incomplete: %v", usage)
	}
	a.Usage = modelUsage{
		Input: num(sub(usage, "input_tokens")), Cached: num(sub(usage, "input_tokens_details", "cached_tokens")),
		Output: num(sub(usage, "output_tokens")), Reasoning: num(sub(usage, "output_tokens_details", "reasoning_tokens")),
	}
}

func assembleResponsesBatch(body []byte) (a assembledReply) {
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		a.problem("%v", err)
		return a
	}
	for _, b := range responsesBlocks(list(doc["output"])) {
		a.append(b)
	}
	a.responsesTerminal(doc)
	return a
}

func accumulateResponses(events []sseEvent) (a assembledReply) {
	type item struct {
		doc  obj
		args string
		text []string
		sum  []string
		done bool
	}
	var items []*item
	at := func(e sseEvent) *item {
		i := int(num(e.doc["output_index"]))
		if i < 0 || i >= len(items) || items[i].done {
			a.problem("%s addresses no open item %d", e.name, i)
			return &item{text: make([]string, 8), sum: make([]string, 8)}
		}
		if id := str(e.doc["item_id"]); id != "" && id != str(items[i].doc["id"]) {
			a.problem("%s item_id %q is not item %d", e.name, id, i)
		}
		return items[i]
	}
	grow := func(s []string, i any) []string {
		for len(s) <= int(num(i)) {
			s = append(s, "")
		}
		return s
	}
	for n, e := range events {
		if a.Done || a.Failed {
			a.problem("%s after the terminal", e.name)
		}
		if e.name != str(e.doc["type"]) {
			a.problem("event %q has type %q", e.name, e.doc["type"])
		}
		if e.name != "error" && num(e.doc["sequence_number"]) != int64(n) {
			a.problem("%s has sequence_number %v, want %d", e.name, e.doc["sequence_number"], n)
		}
		if n == 0 && e.name != "response.created" && e.name != "error" {
			a.problem("stream starts with %s", e.name)
		}
		switch e.name {
		case "response.output_item.added":
			if int(num(e.doc["output_index"])) != len(items) {
				a.problem("item %v opened at position %d", e.doc["output_index"], len(items))
			}
			doc, _ := e.doc["item"].(obj)
			items = append(items, &item{doc: doc})
		case "response.output_text.delta", "response.refusal.delta":
			it := at(e)
			it.text = grow(it.text, e.doc["content_index"])
			it.text[num(e.doc["content_index"])] += str(e.doc["delta"])
		case "response.output_text.done", "response.refusal.done":
			it := at(e)
			it.text = grow(it.text, e.doc["content_index"])
			if got := it.text[num(e.doc["content_index"])]; got != str(e.doc["text"])+str(e.doc["refusal"]) {
				a.problem("%s %v differs from its deltas %q", e.name, e.doc, got)
			}
		case "response.reasoning_summary_text.delta":
			it := at(e)
			it.sum = grow(it.sum, e.doc["summary_index"])
			it.sum[num(e.doc["summary_index"])] += str(e.doc["delta"])
		case "response.function_call_arguments.delta":
			at(e).args += str(e.doc["delta"])
		case "response.function_call_arguments.done":
			if it := at(e); it.args != "" && it.args != str(e.doc["arguments"]) {
				a.problem("arguments %q differ from their deltas %q", e.doc["arguments"], it.args)
			} else {
				it.args = str(e.doc["arguments"])
			}
		case "response.output_item.done":
			it := at(e)
			it.done = true
			final, _ := e.doc["item"].(obj)
			if str(final["id"]) != str(it.doc["id"]) || str(final["type"]) != str(it.doc["type"]) {
				a.problem("item closed as %v, opened as %v", final, it.doc)
			}
			var parts []modelBlock
			switch str(it.doc["type"]) {
			case "function_call":
				parts = append(parts, modelBlock{Kind: modelCall, ID: str(it.doc["call_id"]), Name: str(it.doc["name"]), Text: it.args})
				if str(final["call_id"]) != str(it.doc["call_id"]) || str(final["name"]) != str(it.doc["name"]) {
					a.problem("call closed as %v, opened as %v", final, it.doc)
				}
			case "reasoning":
				for _, s := range it.sum {
					parts = append(parts, modelBlock{Kind: modelReasoning, Text: s})
				}
			default:
				for _, s := range it.text {
					parts = append(parts, modelBlock{Kind: modelText, Text: s})
				}
			}
			if got, want := mergedBlocks(responsesBlocks(arr{final})), mergedBlocks(parts); !sameBlocks(got, want) {
				a.problem("done item %v differs from its events %v", got, want)
			}
			for _, b := range parts {
				a.append(b)
			}
		case "response.completed", "response.incomplete":
			for i, it := range items {
				if !it.done {
					a.problem("item %d never closed", i)
				}
			}
			a.responsesTerminal(e.doc["response"])
			if got := mergedBlocks(responsesBlocks(list(sub(e.doc, "response", "output")))); !sameBlocks(got, a.Blocks) {
				a.problem("terminal output %v differs from the stream %v", got, a.Blocks)
			}
		case "response.failed", "error":
			a.Failed = true
		}
	}
	return a
}

func mergedBlocks(blocks []modelBlock) []modelBlock {
	var a assembledReply
	for _, b := range blocks {
		a.append(b)
	}
	return a.Blocks
}

func sameBlocks(a, b []modelBlock) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Kind == modelCall && y.Kind == modelCall {
			x.Text, y.Text = canonicalArgs(x.Text), canonicalArgs(y.Text)
		}
		if x != y {
			return false
		}
	}
	return true
}

// canonicalArgs compares arguments as the JSON value the client executes.
func canonicalArgs(s string) string {
	if s == "" {
		return "{}" // a call without arguments
	}
	var v obj
	if json.Unmarshal([]byte(s), &v) != nil || v == nil {
		return "not an object: " + s
	}
	return modelJSON(v)
}

func (a *assembledReply) messagesStop(reason string) {
	switch reason {
	case "end_turn", "tool_use", "stop_sequence":
		a.Stop = "end"
	case "max_tokens":
		a.Stop = "length"
	case "refusal":
		a.Stop = "filter"
	default:
		a.problem("stop_reason %q", reason)
	}
	if calls := (modelReply{Blocks: a.Blocks}).calls(); a.Stop == "end" && (calls > 0) != (reason == "tool_use") {
		a.problem("stop_reason %q with %d calls", reason, calls)
	}
}

func messagesModelUsage(u any) modelUsage {
	cached := num(sub(u, "cache_read_input_tokens"))
	return modelUsage{
		Input: num(sub(u, "input_tokens")) + cached + num(sub(u, "cache_creation_input_tokens")), Cached: cached,
		Output: num(sub(u, "output_tokens")), Reasoning: num(sub(u, "output_tokens_details", "thinking_tokens")),
	}
}

func assembleMessagesBatch(body []byte) (a assembledReply) {
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		a.problem("%v", err)
		return a
	}
	for _, block := range list(doc["content"]) {
		switch str(sub(block, "type")) {
		case "text":
			a.append(modelBlock{Kind: modelText, Text: str(sub(block, "text"))})
		case "thinking":
			a.append(modelBlock{Kind: modelReasoning, Text: str(sub(block, "thinking"))})
		case "tool_use":
			a.append(modelBlock{Kind: modelCall, ID: str(sub(block, "id")), Name: str(sub(block, "name")), Text: modelJSON(sub(block, "input"))})
		}
	}
	a.messagesStop(str(doc["stop_reason"]))
	a.Usage = messagesModelUsage(doc["usage"])
	a.Done = true
	return a
}

func accumulateMessagesReply(events []sseEvent) (a assembledReply) {
	type block struct {
		doc  obj
		text string
		sig  string
		done bool
	}
	var blocks []*block
	var usage obj
	stop, started := "", false
	for _, e := range events {
		if a.Done || a.Failed {
			a.problem("%s after the terminal", e.name)
		}
		if e.name != str(e.doc["type"]) {
			a.problem("event %q has type %q", e.name, e.doc["type"])
		}
		if !started && e.name != "message_start" && e.name != "error" {
			a.problem("stream starts with %s", e.name)
		}
		if strings.HasPrefix(e.name, "content_block") && stop != "" {
			a.problem("%s after message_delta", e.name)
		}
		i := int(num(e.doc["index"]))
		switch e.name {
		case "message_start":
			started = true
			usage, _ = sub(e.doc, "message", "usage").(obj)
		case "content_block_start":
			if i != len(blocks) {
				a.problem("block %d opened at position %d", i, len(blocks))
			}
			for _, b := range blocks {
				if !b.done {
					a.problem("block %d opened inside another", i)
				}
			}
			doc, _ := e.doc["content_block"].(obj)
			blocks = append(blocks, &block{doc: doc, text: str(doc["text"]) + str(doc["thinking"])})
		case "content_block_delta", "content_block_stop":
			if i < 0 || i >= len(blocks) || blocks[i].done {
				a.problem("%s addresses no open block %d", e.name, i)
				continue
			}
			b := blocks[i]
			if e.name == "content_block_stop" {
				b.done = true
				switch str(b.doc["type"]) {
				case "tool_use":
					if b.text == "" {
						b.text = "{}"
					}
					a.append(modelBlock{Kind: modelCall, ID: str(b.doc["id"]), Name: str(b.doc["name"]), Text: b.text})
				case "thinking":
					if b.sig == "" {
						a.problem("thinking block %d closed without a signature", i)
					}
					a.append(modelBlock{Kind: modelReasoning, Text: b.text})
				default:
					a.append(modelBlock{Kind: modelText, Text: b.text})
				}
				continue
			}
			want := map[string]string{"text": "text_delta", "thinking": "thinking_delta", "tool_use": "input_json_delta"}[str(b.doc["type"])]
			switch kind := str(sub(e.doc, "delta", "type")); kind {
			case want:
				b.text += str(sub(e.doc, "delta", "text")) + str(sub(e.doc, "delta", "thinking")) + str(sub(e.doc, "delta", "partial_json"))
			case "signature_delta":
				b.sig += str(sub(e.doc, "delta", "signature"))
			default:
				a.problem("%s on a %s block", kind, b.doc["type"])
			}
		case "message_delta":
			for i, b := range blocks {
				if !b.done {
					a.problem("block %d never closed", i)
				}
			}
			stop = str(sub(e.doc, "delta", "stop_reason"))
			a.messagesStop(stop)
			// Counts are cumulative and optional, so a later one replaces.
			if usage == nil {
				usage = obj{}
			}
			if u, ok := e.doc["usage"].(obj); ok {
				for k, v := range u {
					if v != nil {
						usage[k] = v
					}
				}
			}
		case "message_stop":
			if stop == "" {
				a.problem("message_stop without a stop_reason")
			}
			a.Usage = messagesModelUsage(usage)
			a.Done = true
		case "error":
			a.Failed = true
		}
	}
	return a
}

func (a *assembledReply) geminiChunk(doc obj) {
	candidates := list(doc["candidates"])
	if len(candidates) > 0 {
		for _, part := range list(sub(candidates[0], "content", "parts")) {
			if call, ok := sub(part, "functionCall").(obj); ok {
				a.append(modelBlock{Kind: modelCall, ID: str(call["id"]), Name: str(call["name"]), Text: modelJSON(call["args"])})
				continue
			}
			kind := modelText
			if thought, _ := sub(part, "thought").(bool); thought {
				kind = modelReasoning
			}
			a.append(modelBlock{Kind: kind, Text: str(sub(part, "text"))})
		}
		switch finish := str(sub(candidates[0], "finishReason")); finish {
		case "":
		case "STOP":
			a.Stop, a.Done = "end", true
		case "MAX_TOKENS":
			a.Stop, a.Done = "length", true
		case "SAFETY", "PROHIBITED_CONTENT":
			a.Stop, a.Done = "filter", true
		default:
			a.problem("finishReason %q", finish)
		}
	}
	if u := doc["usageMetadata"]; u != nil {
		reasoning := num(sub(u, "thoughtsTokenCount"))
		a.Usage = modelUsage{
			Input: num(sub(u, "promptTokenCount")), Cached: num(sub(u, "cachedContentTokenCount")),
			Output: num(sub(u, "candidatesTokenCount")) + reasoning, Reasoning: reasoning,
		}
	}
}

func assembleGeminiBatch(body []byte) (a assembledReply) {
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		a.problem("%v", err)
		return a
	}
	a.geminiChunk(doc)
	return a
}

func accumulateGemini(events []sseEvent) (a assembledReply) {
	for _, e := range events {
		if a.Done || a.Failed {
			a.problem("chunk after the terminal: %s", e.data)
		}
		if e.name != "" {
			a.problem("gemini stream carries event %q", e.name)
		}
		if e.doc["error"] != nil {
			a.Failed = true
			continue
		}
		a.geminiChunk(e.doc)
	}
	return a
}

// accumulateChat reads a chat stream as the OpenAI SDK does.
func accumulateChat(events []sseEvent) (a assembledReply) {
	var kinds [modelKinds]string
	var calls []*modelBlock
	finish := ""
	for _, e := range events {
		if e.data == "[DONE]" {
			break
		}
		if u := e.doc["usage"]; u != nil {
			a.Usage = modelUsage{
				Input: num(sub(u, "prompt_tokens")), Cached: num(sub(u, "prompt_tokens_details", "cached_tokens")),
				Output: num(sub(u, "completion_tokens")), Reasoning: num(sub(u, "completion_tokens_details", "reasoning_tokens")),
			}
		}
		choices := list(e.doc["choices"])
		if len(choices) == 0 {
			continue
		}
		delta := sub(choices[0], "delta")
		kinds[modelText] += str(sub(delta, "content"))
		kinds[modelReasoning] += str(sub(delta, "reasoning_content"))
		kinds[modelRefusal] += str(sub(delta, "refusal"))
		for _, c := range list(sub(delta, "tool_calls")) {
			i := int(num(sub(c, "index")))
			for len(calls) <= i {
				calls = append(calls, &modelBlock{Kind: modelCall})
			}
			calls[i].ID += str(sub(c, "id"))
			calls[i].Name += str(sub(c, "function", "name"))
			calls[i].Text += str(sub(c, "function", "arguments"))
		}
		if f := str(sub(choices[0], "finish_reason")); f != "" {
			finish = f
		}
	}
	for kind, text := range kinds[:modelCall] {
		a.append(modelBlock{Kind: modelKind(kind), Text: text})
	}
	for _, c := range calls {
		a.append(*c)
	}
	a.Done = finish != ""
	a.Stop = map[string]string{"length": "length", "content_filter": "filter"}[finish]
	if a.Stop == "" {
		a.Stop = "end"
	}
	return a
}
