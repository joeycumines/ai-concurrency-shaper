package transcode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The tests below hold a whole conversation: the upstream replies with opaque
// reasoning, the client replays exactly what it received, and the upstream must
// get its own artifact back, where it put it.

// history is the assistant turn a client keeps of a delivered reply.
func (d modelDirection) history(t *testing.T, rec *httptest.ResponseRecorder, stream bool) arr {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var doc obj
	var events []sseEvent
	if stream {
		events, _ = parseClientSSE(rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	switch d.client.protocol {
	case ClientResponses:
		if !stream {
			return list(doc["output"])
		}
		var items arr
		for _, e := range events {
			if e.name == "response.output_item.done" {
				items = append(items, e.doc["item"])
			}
		}
		return items
	case ClientMessages:
		if !stream {
			return list(doc["content"])
		}
		var blocks arr
		for _, e := range events {
			switch e.name {
			case "content_block_start":
				blocks = append(blocks, e.doc["content_block"])
			case "content_block_delta":
				block := blocks[len(blocks)-1].(obj)
				delta := e.doc["delta"].(obj)
				for _, field := range []string{"text", "thinking", "signature"} {
					if s := str(delta[field]); s != "" {
						block[field] = str(block[field]) + s
					}
				}
				block["args"] = str(block["args"]) + str(delta["partial_json"])
			}
		}
		for _, b := range blocks {
			block := b.(obj)
			if args := str(block["args"]); block["type"] == "tool_use" && args != "" {
				block["input"] = json.RawMessage(args)
			}
			delete(block, "args")
		}
		return blocks
	}
	if d.client.protocol == ClientInteractions {
		if !stream {
			return list(doc["steps"])
		}
		return interactionsModelSteps(new(assembledReply), events)
	}
	var parts arr
	chunks := arr{any(doc)}
	if stream {
		chunks = nil
		for _, e := range events {
			chunks = append(chunks, any(e.doc))
		}
	}
	for _, chunk := range chunks {
		for _, candidate := range list(sub(chunk, "candidates")) {
			parts = append(parts, list(sub(candidate, "content", "parts"))...)
		}
	}
	return parts
}

// continuation is the client's next request: its history and the results of
// the calls in it.
func (d modelDirection) continuation(history arr, reply modelReply) (path, body string) {
	path, first := d.client.request(false)
	var request obj
	if err := json.Unmarshal([]byte(first), &request); err != nil {
		panic(err)
	}
	var results arr
	for _, b := range reply.Blocks {
		if b.Kind != modelCall {
			continue
		}
		switch d.client.protocol {
		case ClientResponses:
			results = append(results, obj{"type": "function_call_output", "call_id": b.ID, "output": "ok"})
		case ClientMessages:
			results = append(results, obj{"type": "tool_result", "tool_use_id": b.ID, "content": "ok"})
		case ClientInteractions:
			results = append(results, obj{"type": "function_result", "call_id": b.ID, "name": b.Name, "result": "ok"})
		case ClientGemini:
			results = append(results, obj{"functionResponse": obj{"id": b.ID, "name": b.Name, "response": obj{"output": "ok"}}})
		}
	}
	switch d.client.protocol {
	case ClientResponses:
		request["input"] = append(append(list(request["input"]), history...), results...)
	case ClientInteractions:
		if results == nil {
			results = arr{obj{"type": "user_input", "content": interactionsModelText("next")}}
		}
		first := obj{"type": "user_input", "content": interactionsModelText("hi")}
		request["input"] = append(append(arr{first}, history...), results...)
	case ClientMessages:
		if results == nil {
			results = arr{obj{"type": "text", "text": "next"}}
		}
		request["messages"] = append(list(request["messages"]),
			obj{"role": "assistant", "content": history}, obj{"role": "user", "content": results})
	case ClientGemini:
		if results == nil {
			results = arr{obj{"text": "next"}}
		}
		request["contents"] = append(list(request["contents"]),
			obj{"role": "model", "parts": history}, obj{"role": "user", "parts": results})
	}
	return path, modelJSON(request)
}

// readRequest is the assistant turn an upstream reads in a request.
func readRequest(t *testing.T, upstream UpstreamProtocol, body []byte) (blocks []modelBlock) {
	t.Helper()
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	switch upstream {
	case UpstreamResponses:
		for _, item := range list(doc["input"]) {
			b := modelBlock{Kind: modelText, Opaque: str(sub(item, "encrypted_content"))}
			switch str(sub(item, "type")) {
			case "reasoning":
				b.Kind = modelReasoning
				for _, s := range list(sub(item, "summary")) {
					b.Text += str(sub(s, "text"))
				}
			case "function_call":
				b.Kind, b.ID, b.Name, b.Text = modelCall, str(sub(item, "call_id")), str(sub(item, "name")), str(sub(item, "arguments"))
			case "function_call_output":
				continue
			default:
				if str(sub(item, "role")) != "assistant" {
					continue
				}
				for _, part := range list(sub(item, "content")) {
					b.Text += str(sub(part, "text"))
				}
			}
			blocks = append(blocks, b)
		}
	case UpstreamMessages:
		for _, m := range list(doc["messages"]) {
			if str(sub(m, "role")) != "assistant" {
				continue
			}
			for _, block := range list(sub(m, "content")) {
				switch str(sub(block, "type")) {
				case "thinking":
					blocks = append(blocks, modelBlock{Kind: modelReasoning, Text: str(sub(block, "thinking")), Opaque: str(sub(block, "signature"))})
				case "tool_use":
					blocks = append(blocks, modelBlock{Kind: modelCall, ID: str(sub(block, "id")), Name: str(sub(block, "name")), Text: modelJSON(sub(block, "input"))})
				default:
					blocks = append(blocks, modelBlock{Kind: modelText, Text: str(sub(block, "text"))})
				}
			}
		}
	case UpstreamInteractions:
		for _, step := range list(doc["input"]) {
			var a assembledReply
			switch str(sub(step, "type")) {
			case "user_input", "function_result":
				continue
			}
			a.interactionStep(step)
			for _, b := range a.Blocks {
				b.Opaque = str(sub(step, "signature"))
				blocks = append(blocks, b)
			}
		}
	case UpstreamGemini:
		for _, c := range list(doc["contents"]) {
			if str(sub(c, "role")) != "model" {
				continue
			}
			for _, part := range list(sub(c, "parts")) {
				b := modelBlock{Kind: modelText, Text: str(sub(part, "text")), Opaque: str(sub(part, "thoughtSignature"))}
				if thought, _ := sub(part, "thought").(bool); thought {
					b.Kind = modelReasoning
				}
				if call, ok := sub(part, "functionCall").(obj); ok {
					b.Kind, b.ID, b.Name, b.Text = modelCall, str(call["id"]), str(call["name"]), modelJSON(call["args"])
				}
				blocks = append(blocks, b)
			}
		}
	}
	return blocks
}

// geminiReplayBlocks observes the Parts actually returned on the wire. A
// streamed signature belongs to its own Part, not to the concatenation of
// earlier unsigned thought fragments used for display. Unsigned thoughts are
// retained only when the configured display encoding made them ordinary text.
func geminiReplayBlocks(t *testing.T, reply string, stream, plaintextThoughts bool) []modelBlock {
	t.Helper()
	var documents arr
	if stream {
		events, _ := parseClientSSE(reply)
		for _, event := range events {
			documents = append(documents, event.doc)
		}
	} else {
		var document obj
		if err := json.Unmarshal([]byte(reply), &document); err != nil {
			t.Fatal(err)
		}
		documents = arr{document}
	}
	var contents arr
	for _, document := range documents {
		for _, candidate := range list(sub(document, "candidates")) {
			if content := sub(candidate, "content"); content != nil {
				contents = append(contents, content)
			}
		}
	}
	var replay []modelBlock
	for _, block := range readRequest(t, UpstreamGemini, []byte(modelJSON(obj{"contents": contents}))) {
		if block.Kind == modelReasoning && block.Opaque == "" {
			if !plaintextThoughts {
				continue
			}
			block.Kind = modelText
		}
		replay = append(replay, block)
	}
	return replay
}

// envelopeExchange runs one request with envelopes configured and returns what
// the client and the upstream received.
func (d modelDirection) envelopeExchange(t *testing.T, codec *ReasoningCodec, stream bool, path, body, reply string, edit func(*Mapping), limits ...BodyLimits) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	mapping := d.mapping()
	mapping.ReasoningCodec, mapping.ReasoningProvider, mapping.ReasoningAccount = codec, "provider", "account"
	if edit != nil {
		edit(&mapping)
	}
	contentType := "application/json"
	if stream {
		contentType = "text/event-stream"
	}
	var bodyLimits BodyLimits
	if len(limits) > 0 {
		bodyLimits = limits[0]
	}
	var received []byte
	h := NewTranscodeHandler(
		HandlerConfig{Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}, BodyLimits: bodyLimits},
		func(r *http.Request) (*http.Response, error) {
			received, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: &chunkReader{reply, 1 << 20},
			}, nil
		},
		nil,
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec, received
}

// opaqueReplies are the replies whose artifacts must survive: reasoning before
// text and calls, interleaved, alone, and signed calls where the dialect signs
// them.
func opaqueReplies(upstream UpstreamProtocol) []modelReply {
	var out []modelReply
	for _, kinds := range [][]modelKind{
		{modelReasoning, modelCall}, {modelReasoning, modelText}, {modelReasoning, modelText, modelCall},
		{modelReasoning, modelCall, modelReasoning, modelCall}, {modelText, modelReasoning, modelCall, modelCall},
	} {
		r := modelReply{Blocks: modelBlocksOf(kinds...), Stop: "end", Usage: modelUsage{Input: 11, Cached: 4, Output: 7, Reasoning: 2}}
		if upstream == UpstreamGemini {
			for i := range r.Blocks {
				if r.Blocks[i].Kind == modelCall {
					r.Blocks[i].Opaque = fmt.Sprintf("Y2FsbA%d", i)
					break // Gemini signs the first of parallel calls
				}
			}
		}
		out = append(out, r)
	}
	return out
}

func testReasoningCodec(t testing.TB, keys ...string) *ReasoningCodec {
	t.Helper()
	var raw [][]byte
	for _, k := range keys {
		raw = append(raw, []byte(k))
	}
	codec, err := NewReasoningCodec(raw...)
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

var envelopeValue = regexp.MustCompile(reasoningEnvelopePrefix + `[A-Za-z0-9+/=]*`)

func envelopeDirections() (out []modelDirection) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamChatCompletions { // it issues nothing opaque
			out = append(out, d)
		}
	}
	return out
}

func TestOpaqueReasoningReturnsToItsUpstream(t *testing.T) {
	for _, d := range envelopeDirections() {
		for _, stream := range []bool{false, true} {
			for _, show := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/show=%v", d.name(), stream, show), func(t *testing.T) {
					edit := func(m *Mapping) { m.ChatCapabilities.ProviderReasoningThinking = show }
					for _, r := range opaqueReplies(d.upstream.protocol) {
						reply := d.upstream.batch(r)
						if stream {
							reply = strings.Join(d.upstream.stream(r, splitHalves), "")
						}
						path, body := d.client.request(stream)
						rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), stream, path, body, reply, edit)
						history := d.history(t, rec, stream)
						path, body = d.continuation(history, r)
						// A new codec over the same key: nothing is remembered.
						rec, received := d.envelopeExchange(t, testReasoningCodec(t, "new key", "key"), false, path, body, d.upstream.batch(r), edit)
						if rec.Code != http.StatusOK {
							t.Fatalf("%s: continuation refused: %s\n%s", r, rec.Body, body)
						}
						if strings.Contains(string(received), reasoningEnvelopePrefix) || strings.Contains(string(received), SyntheticThinkingSignature) {
							t.Fatalf("%s: the upstream received a value this proxy owns\n%s", r, received)
						}
						got := readRequest(t, d.upstream.protocol, received)
						want := r.Blocks
						if d.upstream.protocol == UpstreamGemini {
							want = geminiReplayBlocks(t, reply, stream, false)
						}
						if !sameOpaque(got, want) {
							t.Fatalf("%s: upstream read\n%+v\nit had said\n%+v\nclient kept\n%s", r, got, r.Blocks, modelJSON(history))
						}
					}
				})
			}
		}
	}
}

// sameOpaque compares what an upstream reads back with what it said.
func sameOpaque(got, want []modelBlock) bool {
	mergeText := func(blocks []modelBlock) []modelBlock {
		var merged []modelBlock
		for _, b := range blocks {
			// A client may keep ordinary text fragments apart. Signed Parts
			// always retain their own text and boundaries.
			if n := len(merged); n > 0 && b.Kind == modelText && b.Opaque == "" && merged[n-1].Kind == modelText && merged[n-1].Opaque == "" {
				merged[n-1].Text += b.Text
				continue
			}
			merged = append(merged, b)
		}
		return merged
	}
	got, want = mergeText(got), mergeText(want)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		g, w := got[i], want[i]
		if g.Kind == modelCall && w.Kind == modelCall {
			g.Text, w.Text = canonicalArgs(g.Text), canonicalArgs(w.Text)
		}
		if g != w {
			return false
		}
	}
	return true
}

func TestForeignReasoningIsLostAndForgedReasoningRefused(t *testing.T) {
	for _, d := range envelopeDirections() {
		t.Run(d.name(), func(t *testing.T) {
			r := opaqueReplies(d.upstream.protocol)[0]
			path, body := d.client.request(false)
			rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(r), nil)
			history := d.history(t, rec, false)
			path, body = d.continuation(history, r)
			if !strings.Contains(body, reasoningEnvelopePrefix) {
				t.Fatalf("the client was given no envelope: %s", body)
			}
			for name, edit := range map[string]func(*Mapping){
				"another provider": func(m *Mapping) { m.ReasoningProvider = "other" },
				"another account":  func(m *Mapping) { m.ReasoningAccount = "other" },
				"another model": func(m *Mapping) {
					m.ModelMap = ModelMap{Exact: map[string]ModelMapping{"m": {UpstreamModel: "n", ClientResponseModel: "m"}}}
				},
				"the key was removed": func(m *Mapping) { m.ReasoningCodec = nil },
			} {
				rec, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(r), edit)
				if rec.Code != http.StatusOK || strings.Contains(string(received), reasoningEnvelopePrefix) || strings.Contains(string(received), r.Blocks[0].Opaque) {
					t.Errorf("%s: status %d, upstream received %s", name, rec.Code, received)
				}
				strict := func(m *Mapping) { edit(m); delete(m.LossPolicy.Allowed, FeatureAuthenticatedThinking) }
				if rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(r), strict); rec.Code != http.StatusBadRequest {
					t.Errorf("%s under a policy that forbids the loss: status %d", name, rec.Code)
				}
			}
			// Google's SDKs return a signature in the other base64 alphabet, and
			// may drop the padding.
			respelled := envelopeValue.ReplaceAllStringFunc(body, func(s string) string {
				return strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(s), "=")
			})
			if rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, respelled, d.upstream.batch(r), nil); rec.Code != http.StatusOK {
				t.Errorf("a respelled envelope was refused: %s", rec.Body)
			}
			at := strings.Index(body, reasoningEnvelopePrefix) + len(reasoningEnvelopePrefix) + 10
			flipped := "A"
			if body[at] == 'A' {
				flipped = "B"
			}
			forged := body[:at] + flipped + body[at+1:]
			if rec, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, forged, "", nil); rec.Code != http.StatusBadRequest || received != nil {
				t.Errorf("a forged envelope was accepted: %d", rec.Code)
			}
			if rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "another key"), false, path, body, "", nil); rec.Code != http.StatusBadRequest {
				t.Errorf("an envelope under an unknown key was accepted: %d", rec.Code)
			}
		})
	}
}

// Without a key nothing about an exchange changes.
func TestNoKeyMeansNoEnvelope(t *testing.T) {
	for _, d := range envelopeDirections() {
		r := opaqueReplies(d.upstream.protocol)[2]
		for _, stream := range []bool{false, true} {
			reply := d.upstream.batch(r)
			if stream {
				reply = strings.Join(d.upstream.stream(r, splitHalves), "")
			}
			path, body := d.client.request(stream)
			rec, received := d.envelopeExchange(t, nil, stream, path, body, reply, nil)
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), reasoningEnvelopePrefix) || strings.Contains(string(received), "encrypted_content") {
				t.Errorf("%s stream=%v: %d\n%s\n%s", d.name(), stream, rec.Code, received, rec.Body)
			}
		}
	}
}
