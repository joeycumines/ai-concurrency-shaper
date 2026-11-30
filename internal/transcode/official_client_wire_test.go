package transcode

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Official-client wire-shape conformance WITHOUT committed SDK dependencies.
// This is NOT an "official SDK pass": it checks the byte-level shapes the
// official accumulators consume and models their two silent failure
// mechanisms — a positional index that is not the next one lands on the wrong
// item rather than throwing, and arguments that are not a JSON object fail only
// in user code. The SDKs themselves remain temporary/manual only.

// clientItem is one positional entry a client accumulator holds: a Responses
// output item, a Messages content block or a Gemini function-call part.
type clientItem struct {
	tool   bool
	name   string
	args   string
	closed bool
}

// clientAccumulator assembles tool calls the way the official clients do.
type clientAccumulator struct {
	items    []clientItem
	failures []string
}

func (a *clientAccumulator) fail(format string, args ...any) {
	a.failures = append(a.failures, fmt.Sprintf(format, args...))
}

// open appends an item. The clients append and later address items by position,
// so the wire index must be the next position.
func (a *clientAccumulator) open(index any, item clientItem) {
	if key := oracleBracketKey(index); key != fmt.Sprint(len(a.items)) {
		a.fail("index %q opened at position %d", key, len(a.items))
	}
	a.items = append(a.items, item)
}

// at returns the open item a frame addresses by position.
func (a *clientAccumulator) at(index any) *clientItem {
	key := oracleBracketKey(index)
	for i := range a.items {
		if fmt.Sprint(i) == key && !a.items[i].closed {
			return &a.items[i]
		}
	}
	a.fail("index %q addresses no open item", key)
	return &clientItem{}
}

func (a *clientAccumulator) addResponses(f emittedFrame) {
	index := f.Decoded["output_index"]
	item, _ := f.Decoded["item"].(map[string]any)
	switch f.Type {
	case "response.output_item.added":
		a.open(index, clientItem{tool: item["type"] == "function_call", name: fmt.Sprint(item["name"])})
	case "response.function_call_arguments.delta":
		delta, _ := f.Decoded["delta"].(string)
		a.at(index).args += delta
	case "response.function_call_arguments.done":
		// The done frame carries the whole value; a call that streamed no
		// fragment is materialized from it.
		whole, _ := f.Decoded["arguments"].(string)
		if call := a.at(index); call.args == "" {
			call.args = whole
		} else if call.args != whole {
			a.fail("arguments done %q differ from accumulated %q", whole, call.args)
		}
	case "response.output_item.done":
		a.at(index).closed = true
	}
}

func (a *clientAccumulator) addMessages(f emittedFrame) {
	index := f.Decoded["index"]
	switch f.Type {
	case "content_block_start":
		block, _ := f.Decoded["content_block"].(map[string]any)
		a.open(index, clientItem{tool: block["type"] == "tool_use", name: fmt.Sprint(block["name"])})
	case "content_block_delta":
		block := a.at(index)
		if delta, _ := f.Decoded["delta"].(map[string]any); delta["type"] == "input_json_delta" {
			fragment, _ := delta["partial_json"].(string)
			block.args += fragment
		}
	case "content_block_stop":
		a.at(index).closed = true
	}
}

func (a *clientAccumulator) addGemini(f emittedFrame) {
	candidates, _ := f.Decoded["candidates"].([]any)
	for _, candidate := range candidates {
		c, _ := candidate.(map[string]any)
		content, _ := c["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for _, part := range parts {
			p, _ := part.(map[string]any)
			call, ok := p["functionCall"].(map[string]any)
			if !ok {
				continue
			}
			args, err := json.Marshal(call["args"])
			if err != nil {
				a.fail("function call args: %v", err)
			}
			a.items = append(a.items, clientItem{tool: true, name: fmt.Sprint(call["name"]), args: string(args), closed: true})
		}
	}
}

// checkClientWireShapes assembles a trace as the client dialect's accumulator
// would and returns the assembled tool calls and every failure mode hit.
func checkClientWireShapes(client ClientProtocol, trace emittedTrace) (calls []clientItem, failures []string) {
	acc := &clientAccumulator{}
	terminal := false
	for _, f := range trace.Frames {
		if terminal {
			acc.fail("frame %q emitted after terminal", f.Type)
		}
		terminal = terminal || emittedTerminalLabel(f) != ""
		switch client {
		case ClientResponses:
			acc.addResponses(f)
		case ClientMessages:
			acc.addMessages(f)
		case ClientGemini:
			acc.addGemini(f)
		}
	}
	if !terminal {
		acc.fail("no client-visible terminal")
	}
	for _, item := range acc.items {
		if !item.closed {
			acc.fail("item %q never closed", item.name)
		}
		if !item.tool {
			continue
		}
		var object map[string]any
		if err := json.Unmarshal([]byte(item.args), &object); err != nil || object == nil {
			acc.fail("tool %s arguments are not a JSON object: %q", item.name, item.args)
		}
		calls = append(calls, item)
	}
	return calls, acc.failures
}

// TestOfficialClientWireShapes drives all 56 production vectors and checks the
// client-visible wire shapes that official accumulators rely on.
func TestOfficialClientWireShapes(t *testing.T) {
	for _, v := range oracleVectors() {
		t.Run(v.direction+"/"+v.feature, func(t *testing.T) {
			d := oracleDirectionForName(v.direction)
			trace := driveConverter(t, oracleConverter(t, d), v)
			calls, failures := checkClientWireShapes(d.client, trace)
			if len(failures) != 0 {
				t.Fatalf("client accumulator failure modes: %v", failures)
			}
			if want := len(sourceToolIDs(v)); len(calls) != want {
				t.Fatalf("client assembled %d tool calls, want %d: %+v", len(calls), want, calls)
			}
			if v.feature == "zero_arg_tool" && calls[0].args != "{}" {
				t.Fatalf("zero-argument call assembled %q", calls[0].args)
			}
		})
	}
}

// TestOfficialClientWireMutants corrupts real emitted traces in each client
// dialect and requires checkClientWireShapes to name the failure.
func TestOfficialClientWireMutants(t *testing.T) {
	set := func(typ, key string, value any) func(*emittedTrace) {
		return func(tr *emittedTrace) {
			for i := range tr.Frames {
				if tr.Frames[i].Type == typ {
					tr.Frames[i].Decoded[key] = value
				}
			}
		}
	}
	drop := func(typ string) func(*emittedTrace) {
		return func(tr *emittedTrace) {
			tr.Frames = slices.DeleteFunc(tr.Frames, func(f emittedFrame) bool { return f.Type == typ })
		}
	}
	dropTerminal := func(tr *emittedTrace) {
		tr.Frames = slices.DeleteFunc(tr.Frames, func(f emittedFrame) bool { return emittedTerminalLabel(f) != "" })
	}
	geminiArgs := func(value any) func(*emittedTrace) {
		return func(tr *emittedTrace) {
			for i := range tr.Frames {
				replaceGeminiArgs(tr.Frames[i].Decoded, value)
			}
		}
	}
	for _, tc := range []struct {
		name      string
		direction string
		feature   string
		mutate    func(*emittedTrace)
		want      string
	}{
		{"responses_sparse_index", "responses_chat", "parallel_tools", set("response.output_item.added", "output_index", json.Number("4")), "opened at position"},
		{"responses_duplicate_index", "responses_chat", "parallel_tools", set("response.output_item.added", "output_index", json.Number("0")), "opened at position 1"},
		{"responses_empty_arguments", "responses_chat", "zero_arg_tool", set("response.function_call_arguments.done", "arguments", ""), "not a JSON object"},
		{"responses_string_arguments", "responses_chat", "zero_arg_tool", set("response.function_call_arguments.done", "arguments", `"hello"`), "not a JSON object"},
		{"responses_raw_string_arguments", "responses_chat", "zero_arg_tool", set("response.function_call_arguments.done", "arguments", "`not json`"), "not a JSON object"},
		{"responses_null_arguments", "responses_chat", "zero_arg_tool", set("response.function_call_arguments.done", "arguments", "null"), "not a JSON object"},
		{"responses_done_mismatch", "responses_chat", "parallel_tools", set("response.function_call_arguments.done", "arguments", "{}"), "differ from accumulated"},
		{"responses_unclosed_call", "responses_chat", "zero_arg_tool", drop("response.output_item.done"), "never closed"},
		{"responses_missing_terminal", "responses_chat", "text", dropTerminal, "no client-visible terminal"},
		{"messages_sparse_index", "messages_chat", "parallel_tools", set("content_block_start", "index", json.Number("4")), "opened at position"},
		{"messages_lost_arguments", "messages_chat", "parallel_tools", drop("content_block_delta"), "not a JSON object"},
		{"messages_unclosed_block", "messages_chat", "zero_arg_tool", drop("content_block_stop"), "never closed"},
		{"messages_missing_terminal", "messages_chat", "text", dropTerminal, "no client-visible terminal"},
		{"gemini_string_arguments", "gemini_chat", "zero_arg_tool", geminiArgs("hello"), "not a JSON object"},
		{"gemini_null_arguments", "gemini_chat", "zero_arg_tool", geminiArgs(nil), "not a JSON object"},
		{"gemini_missing_terminal", "gemini_chat", "text", dropTerminal, "no client-visible terminal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := oracleDirectionForName(tc.direction)
			v := oracleVector{direction: tc.direction, feature: tc.feature}
			v.frames, v.sentinel = oracleFrames(tc.direction, tc.feature)
			trace := cloneEmittedTrace(driveConverter(t, oracleConverter(t, d), v))
			if _, failures := checkClientWireShapes(d.client, trace); len(failures) != 0 {
				t.Fatalf("clean trace already fails: %v", failures)
			}
			tc.mutate(&trace)
			_, failures := checkClientWireShapes(d.client, trace)
			if !slices.ContainsFunc(failures, func(f string) bool { return strings.Contains(f, tc.want) }) {
				t.Fatalf("mutant not caught by %q: %v", tc.want, failures)
			}
		})
	}
}

func replaceGeminiArgs(value any, args any) {
	switch v := value.(type) {
	case map[string]any:
		if call, ok := v["functionCall"].(map[string]any); ok {
			call["args"] = args
		}
		for _, nested := range v {
			replaceGeminiArgs(nested, args)
		}
	case []any:
		for _, nested := range v {
			replaceGeminiArgs(nested, args)
		}
	}
}
