package transcode

import (
	"encoding/json"
	"fmt"
)

// The Interactions side of the reply model.

func interactionsStatusOf(r modelReply) string {
	switch {
	case r.Stop != "end":
		return "incomplete" // the only status for any early end
	case r.calls() > 0:
		return "requires_action"
	}
	return "completed"
}

func encodeInteractionsUsage(u modelUsage) obj {
	return obj{
		"total_input_tokens": u.Input, "total_cached_tokens": u.Cached, "total_output_tokens": u.Output - u.Reasoning,
		"total_thought_tokens": u.Reasoning, "total_tokens": u.Input + u.Output,
	}
}

func encodeInteraction(r modelReply, status string) obj {
	return obj{
		"id": "v1_up", "object": "interaction", "model": "m", "status": status,
		"created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:00:00Z",
	}
}

func interactionsModelText(text string) arr { return arr{obj{"type": "text", "text": text}} }

func interactionsModelStep(b modelBlock) obj {
	switch b.Kind {
	case modelReasoning:
		step := obj{"type": "thought", "summary": interactionsModelText(b.Text)}
		if b.Opaque != "" {
			step["signature"] = b.Opaque
		}
		return step
	case modelCall:
		return obj{"type": "function_call", "id": b.ID, "name": b.Name, "arguments": json.RawMessage(b.Text)}
	}
	return obj{"type": "model_output", "content": interactionsModelText(b.Text)}
}

func encodeInteractionsBatch(r modelReply) string {
	doc := encodeInteraction(r, interactionsStatusOf(r))
	steps := arr{}
	for _, b := range r.Blocks {
		steps = append(steps, interactionsModelStep(b))
	}
	doc["steps"], doc["usage"] = steps, encodeInteractionsUsage(r.Usage)
	return modelJSON(doc)
}

func encodeInteractionsStream(r modelReply, split modelSplit) (out []string) {
	emit := func(name string, v obj) {
		v["event_type"] = name
		v["event_id"] = fmt.Sprintf("e%d", len(out))
		out = append(out, namedEvent(name, v))
	}
	emit("interaction.created", obj{"interaction": encodeInteraction(r, "in_progress")})
	emit("interaction.status_update", obj{"interaction_id": "v1_up", "status": "in_progress"})
	for i, b := range r.Blocks {
		delta := func(d obj) { emit("step.delta", obj{"index": i, "delta": d}) }
		start := obj{"type": "model_output"}
		switch b.Kind {
		case modelReasoning:
			start = obj{"type": "thought"}
		case modelCall:
			start = obj{"type": "function_call", "id": b.ID, "name": b.Name, "arguments": obj{}}
		}
		emit("step.start", obj{"index": i, "step": start})
		for _, s := range split(b.Text) {
			switch b.Kind {
			case modelReasoning:
				delta(obj{"type": "thought_summary", "content": obj{"type": "text", "text": s}})
			case modelCall:
				delta(obj{"type": "arguments_delta", "arguments": s})
			default:
				delta(obj{"type": "text", "text": s})
			}
		}
		if b.Opaque != "" {
			delta(obj{"type": "thought_signature", "signature": b.Opaque})
		}
		emit("step.stop", obj{"index": i})
	}
	done := encodeInteraction(r, interactionsStatusOf(r))
	done["usage"] = encodeInteractionsUsage(r.Usage)
	emit("interaction.completed", obj{"interaction": done})
	return append(out, "event: done\ndata: [DONE]\n\n")
}

func interactionsModelRequest(stream bool) (string, string) {
	return "/v1beta/interactions", modelJSON(obj{
		"model": "m", "stream": stream, "input": "hi", "store": false,
		"tools": arr{
			obj{"type": "function", "name": "f", "parameters": obj{"type": "object"}},
			obj{"type": "function", "name": "g", "parameters": obj{"type": "object"}},
		},
		"generation_config": obj{"max_output_tokens": 64, "thinking_summaries": "auto"},
	})
}

func (a *assembledReply) interactionStep(step any) {
	contents := func(key string) (text string) {
		for _, c := range list(sub(step, key)) {
			text += str(sub(c, "text"))
		}
		return text
	}
	switch kind := str(sub(step, "type")); kind {
	case "model_output":
		a.append(modelBlock{Kind: modelText, Text: contents("content")})
	case "thought":
		a.append(modelBlock{Kind: modelReasoning, Text: contents("summary")})
	case "function_call":
		a.append(modelBlock{Kind: modelCall, ID: str(sub(step, "id")), Name: str(sub(step, "name")), Text: modelJSON(sub(step, "arguments"))})
	default:
		a.problem("step type %q", kind)
	}
}

func (a *assembledReply) interactionTerminal(v any) {
	for _, field := range []string{"id", "status", "model", "created", "updated"} {
		if sub(v, field) == nil {
			a.problem("interaction has no %s", field)
		}
	}
	calls := (modelReply{Blocks: a.Blocks}).calls()
	switch status := str(sub(v, "status")); {
	case status == "incomplete":
		a.Stop, a.Done = "length", true
	case status == "completed" && calls == 0, status == "requires_action" && calls > 0:
		a.Stop, a.Done = "end", true
	case status == "failed":
		a.Failed = true
	default:
		a.problem("status %q with %d calls", status, calls)
	}
	u := sub(v, "usage")
	reasoning := num(sub(u, "total_thought_tokens"))
	a.Usage = modelUsage{
		Input: num(sub(u, "total_input_tokens")), Cached: num(sub(u, "total_cached_tokens")),
		Output: num(sub(u, "total_output_tokens")) + reasoning, Reasoning: reasoning,
	}
}

func assembleInteractionsBatch(body []byte) (a assembledReply) {
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		a.problem("%v", err)
		return a
	}
	for _, step := range list(doc["steps"]) {
		a.interactionStep(step)
	}
	a.interactionTerminal(doc)
	return a
}

// interactionsModelSteps rebuilds the steps of a stream as the SDK's
// accumulation example does.
func interactionsModelSteps(a *assembledReply, events []sseEvent) (steps arr) {
	args, open, started, ended := "", -1, false, false
	for _, e := range events {
		if e.data == "[DONE]" {
			if !a.Done && !a.Failed {
				a.problem("[DONE] before the terminal")
			}
			ended = true
			continue
		}
		if a.Done || a.Failed || ended {
			a.problem("%s after the terminal", e.name)
		}
		if e.name != str(e.doc["event_type"]) {
			a.problem("event %q has type %q", e.name, e.doc["event_type"])
		}
		if !started && e.name != "interaction.created" && e.name != "error" {
			a.problem("stream starts with %s", e.name)
		}
		i := int(num(e.doc["index"]))
		switch e.name {
		case "interaction.created":
			if started {
				a.problem("created twice")
			}
			started = true
			if s := str(sub(e.doc, "interaction", "status")); s != "in_progress" {
				a.problem("created with status %q", s)
			}
		case "interaction.status_update":
		case "step.start":
			if open >= 0 || i != len(steps) {
				a.problem("step %d opened at position %d with %d open", i, len(steps), open)
			}
			step, _ := e.doc["step"].(obj)
			open, args = i, ""
			steps = append(steps, step)
		case "step.delta", "step.stop":
			if i != open {
				a.problem("%s addresses step %d, open is %d", e.name, i, open)
				continue
			}
			step := steps[i].(obj)
			if e.name == "step.stop" {
				if args != "" {
					var value any
					if json.Unmarshal([]byte(args), &value) != nil {
						a.problem("arguments %q", args)
					}
					step["arguments"] = value
				}
				a.interactionStep(step)
				open = -1
				continue
			}
			want := map[string]string{"text": "model_output", "thought_summary": "thought", "thought_signature": "thought", "arguments_delta": "function_call"}
			kind := str(sub(e.doc, "delta", "type"))
			if want[kind] != str(step["type"]) {
				a.problem("%s on a %s step", kind, step["type"])
				continue
			}
			// Adjacent text is one content, as the API's own replies have it.
			add := func(key, text string) {
				contents := list(step[key])
				if len(contents) == 0 {
					contents = interactionsModelText("")
				}
				last := contents[len(contents)-1].(obj)
				last["text"] = str(last["text"]) + text
				step[key] = contents
			}
			switch kind {
			case "text":
				add("content", str(sub(e.doc, "delta", "text")))
			case "thought_summary":
				add("summary", str(sub(e.doc, "delta", "content", "text")))
			case "thought_signature":
				step["signature"] = str(step["signature"]) + str(sub(e.doc, "delta", "signature"))
			case "arguments_delta":
				args += str(sub(e.doc, "delta", "arguments"))
			}
		case "interaction.completed":
			if open >= 0 {
				a.problem("step %d never closed", open)
			}
			a.interactionTerminal(e.doc["interaction"])
		case "error":
			a.Failed = true
		default:
			a.problem("event %q", e.name)
		}
	}
	if a.Done && !ended {
		a.problem("no [DONE] after the terminal")
	}
	return steps
}

func accumulateInteractions(events []sseEvent) (a assembledReply) {
	interactionsModelSteps(&a, events)
	return a
}
