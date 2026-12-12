package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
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
	mapping.ReasoningCodec = codec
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
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if mapping.Auth.ForwardsInbound() {
		req.Header.Set("Authorization", "Bearer envelope-test-credential")
	}
	h.ServeHTTP(rec, req)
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
	codec, err := NewReasoningCodecWithSiblingKeys(nil, raw...)
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

var envelopeValue = regexp.MustCompile(EnvelopeEncodedFamily + `[A-Za-z0-9+/=]*`)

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
						if strings.Contains(string(received), EnvelopeEncodedFamily) || strings.Contains(string(received), SyntheticThinkingSignature) {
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
			if !strings.Contains(body, EnvelopeEncodedFamily) {
				t.Fatalf("the client was given no envelope: %s", body)
			}
			for name, edit := range map[string]func(*Mapping){
				"another principal": func(m *Mapping) {
					m.Auth = AuthPolicy{Mode: AuthBearer, Inbound: true, AnthropicVersion: "2023-06-01"}
				},
				"another account": func(m *Mapping) { m.ReasoningAccountDomain = "other" },
				"another model": func(m *Mapping) {
					m.ModelMap = ModelMap{Exact: map[string]ModelMapping{"m": {UpstreamModel: "n", ClientResponseModel: "m"}}}
				},
				"the key was removed": func(m *Mapping) { m.ReasoningCodec = nil },
			} {
				rec, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(r), edit)
				if rec.Code != http.StatusOK || strings.Contains(string(received), EnvelopeEncodedFamily) || strings.Contains(string(received), r.Blocks[0].Opaque) {
					t.Errorf("%s: status %d, upstream received %s", name, rec.Code, received)
				}
				strict := func(m *Mapping) {
					edit(m)
					delete(m.LossPolicy.Allowed, FeatureAuthenticatedThinking)
					delete(m.LossPolicy.Allowed, FeatureReasoningPrincipalMismatch)
				}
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
			// Forge the MAC while retaining the key identifier: flipping a
			// base64 character at a fixed offset changes the decoded key id
			// and would exercise unknown-key refusal instead of MAC
			// verification.
			forged := envelopeValue.ReplaceAllStringFunc(body, func(token string) string {
				return mutateEnvelope(t, token, func(raw []byte) { raw[EnvelopeInlineHeaderSize-EnvelopeMACSize] ^= 1 })
			})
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
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), EnvelopeEncodedFamily) || strings.Contains(string(received), "encrypted_content") {
				t.Errorf("%s stream=%v: %d\n%s\n%s", d.name(), stream, rec.Code, received, rec.Body)
			}
		}
	}
}

func mustEphemeralCodec(t *testing.T) *ReasoningCodec {
	t.Helper()
	codec, err := NewEphemeralReasoningCodec()
	if err != nil {
		t.Fatal(err)
	}
	return codec
}

// TestEphemeralEnvelopesSurviveSameProcessAndDegradeAcrossRestart proves the
// default codec's lifecycle: a conversation continues losslessly while the
// process lives, then a restart (a codec with a different ephemeral key) drops
// the artifact observably instead of refusing the turn. The explicit-key
// upgrade follows the same loss path, so enabling a persistent key never
// bricks a live session.
func TestEphemeralEnvelopesSurviveSameProcessAndDegradeAcrossRestart(t *testing.T) {
	for _, d := range envelopeDirections() {
		t.Run(d.name(), func(t *testing.T) {
			r := opaqueReplies(d.upstream.protocol)[0]
			ephemeral := mustEphemeralCodec(t)
			path, body := d.client.request(false)
			rec, _ := d.envelopeExchange(t, ephemeral, false, path, body, d.upstream.batch(r), nil)
			history := d.history(t, rec, false)
			path, body = d.continuation(history, r)

			// Same process and key: lossless replay.
			rec, received := d.envelopeExchange(t, ephemeral, false, path, body, d.upstream.batch(r), nil)
			if rec.Code != http.StatusOK || strings.Contains(string(received), EnvelopeEncodedFamily) {
				t.Fatalf("same-process replay: %d\n%s", rec.Code, received)
			}
			if got, want := readRequest(t, d.upstream.protocol, received), r.Blocks; !sameOpaque(got, want) {
				t.Fatalf("same-process replay lost the artifact:\n%+v\nwant %+v", got, want)
			}

			// A restart has a different ephemeral key: the loss, not a 400,
			// and the normal per-request log names the actionable cause.
			restarted := mustEphemeralCodec(t)
			var missLog bytes.Buffer
			func() {
				prevLog := log.Writer()
				log.SetOutput(&missLog)
				defer log.SetOutput(prevLog)
				rec, received = d.envelopeExchange(t, restarted, false, path, body, d.upstream.batch(r), nil)
			}()
			if rec.Code != http.StatusOK || strings.Contains(string(received), EnvelopeEncodedFamily) || strings.Contains(string(received), r.Blocks[0].Opaque) {
				t.Fatalf("restart: %d\n%s", rec.Code, received)
			}
			if !strings.Contains(missLog.String(), "[cause: ephemeral_key_mismatch]") {
				t.Fatalf("restart miss cause missing from the per-request log: %q", missLog.String())
			}
			// The same miss under a strict policy still refuses.
			strict := func(m *Mapping) { delete(m.LossPolicy.Allowed, FeatureAuthenticatedThinking) }
			if rec, _ := d.envelopeExchange(t, restarted, false, path, body, d.upstream.batch(r), strict); rec.Code != http.StatusBadRequest {
				t.Fatalf("restart under strict policy: %d", rec.Code)
			}

			// Upgrading to an explicit key degrades too, never 400s.
			upgraded := testReasoningCodec(t, strings.Repeat("e", 32))
			if rec, received := d.envelopeExchange(t, upgraded, false, path, body, d.upstream.batch(r), nil); rec.Code != http.StatusOK || strings.Contains(string(received), EnvelopeEncodedFamily) {
				t.Fatalf("ephemeral-to-explicit upgrade: %d\n%s", rec.Code, received)
			}
		})
	}
}

// TestSiblingProviderEnvelopesDegradeRatherThanRefuse covers the multi-provider
// catalog-suite switch: two explicit keys in one process are legitimate but
// foreign to each other, so the artifact drops instead of failing the turn.
func TestSiblingProviderEnvelopesDegradeRatherThanRefuse(t *testing.T) {
	for _, d := range envelopeDirections() {
		t.Run(d.name(), func(t *testing.T) {
			r := opaqueReplies(d.upstream.protocol)[0]
			keyA, keyB := strings.Repeat("a", 32), strings.Repeat("b", 32)
			providerA := testReasoningCodec(t, keyA)
			providerB, err := NewReasoningCodecWithSiblingKeys([][]byte{[]byte(keyA)}, []byte(keyB))
			if err != nil {
				t.Fatal(err)
			}
			path, body := d.client.request(false)
			rec, _ := d.envelopeExchange(t, providerA, false, path, body, d.upstream.batch(r), nil)
			history := d.history(t, rec, false)
			path, body = d.continuation(history, r)
			rec, received := d.envelopeExchange(t, providerB, false, path, body, d.upstream.batch(r), nil)
			if rec.Code != http.StatusOK || strings.Contains(string(received), EnvelopeEncodedFamily) || strings.Contains(string(received), r.Blocks[0].Opaque) {
				t.Fatalf("sibling switch: %d\n%s", rec.Code, received)
			}
		})
	}
}

// TestInboundCredentialBindingSurvivesKeyRotation proves the multi-tenant
// property of inbound auth: client A's envelope is bound to A's credential, so
// B cannot replay it, while retaining the old key across a rotation still
// opens A's envelope. The credential never appears in the envelope.
func TestInboundCredentialBindingSurvivesKeyRotation(t *testing.T) {
	var d modelDirection
	for _, candidate := range modelDirections() {
		if candidate.client.protocol == ClientResponses && candidate.upstream.protocol == UpstreamMessages {
			d = candidate
			break
		}
	}
	if d.client.protocol == "" {
		t.Fatal("no Responses-to-Messages direction")
	}
	r := opaqueReplies(d.upstream.protocol)[0]
	_, body := d.client.request(false)

	oldKey, newKey := strings.Repeat("o", 32), strings.Repeat("n", 32)
	exchange := func(codec *ReasoningCodec, credential string, body string, reply string) (int, string, string) {
		t.Helper()
		mapping := d.mapping()
		mapping.ReasoningCodec = codec
		mapping.Auth = AuthPolicy{Mode: AuthBearer, Inbound: true, AnthropicVersion: "2023-06-01"}
		var received, auth string
		h := NewTranscodeHandler(HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
		}, func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			received, auth = string(raw), r.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}, nil)
		req := httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(body))
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, received, auth
	}

	// The first turn is captured through a recorder so the continuation
	// carries exactly what the client received.
	first := func(codec *ReasoningCodec, credential string) *httptest.ResponseRecorder {
		t.Helper()
		mapping := d.mapping()
		mapping.ReasoningCodec = codec
		mapping.Auth = AuthPolicy{Mode: AuthBearer, Inbound: true, AnthropicVersion: "2023-06-01"}
		h := NewTranscodeHandler(HandlerConfig{
			Mapping:  mapping,
			Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
		}, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(d.upstream.batch(r))),
			}, nil
		}, nil)
		req := httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+credential)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := first(testReasoningCodec(t, oldKey), "client-a")
	history := d.history(t, rec, false)
	_, continuation := d.continuation(history, r)
	if !strings.Contains(continuation, EnvelopeEncodedFamily) {
		t.Fatalf("client A received no envelope: %s", continuation)
	}

	// Client B cannot replay A's envelope: it authenticates as B upstream, but
	// the artifact is dropped as foreign.
	code, received, auth := exchange(testReasoningCodec(t, oldKey), "client-b", continuation, d.upstream.batch(r))
	if code != http.StatusOK || auth != "Bearer client-b" || strings.Contains(received, EnvelopeEncodedFamily) || strings.Contains(received, r.Blocks[0].Opaque) {
		t.Fatalf("client B replay: %d auth=%q\n%s", code, auth, received)
	}

	// Rotation [new, old] keeps client A's envelope open.
	rotated := testReasoningCodec(t, newKey, oldKey)
	code, received, auth = exchange(rotated, "client-a", continuation, d.upstream.batch(r))
	if code != http.StatusOK || auth != "Bearer client-a" || !strings.Contains(received, r.Blocks[0].Opaque) || strings.Contains(received, EnvelopeEncodedFamily) {
		t.Fatalf("rotated replay: %d auth=%q\n%s", code, auth, received)
	}

	// Retiring the old key is a cluster misconfiguration: the turn refuses.
	if code, _, _ := exchange(testReasoningCodec(t, newKey), "client-a", continuation, d.upstream.batch(r)); code != http.StatusBadRequest {
		t.Fatalf("retired key: %d, want 400", code)
	}

	// Empty inbound credentials fail authentication (and never reach upstream).
	if code, received, _ := exchange(rotated, "", continuation, d.upstream.batch(r)); code != http.StatusBadRequest || received != "" {
		t.Fatalf("empty inbound: %d\n%s", code, received)
	}
}

// TestInboundAuthMissingCredentialRejectsBeforeEnvelopeOpen proves that an
// unauthenticated request on an inbound-auth route fails immediately before
// envelope opening: it exposes no MAC oracle between authentic and tampered
// envelopes, never increments envelope-miss metrics or logs approved losses,
// and never masks missing credentials behind a strict authenticated_thinking
// refusal.
func TestInboundAuthMissingCredentialRejectsBeforeEnvelopeOpen(t *testing.T) {
	var d modelDirection
	for _, candidate := range modelDirections() {
		if candidate.client.protocol == ClientResponses && candidate.upstream.protocol == UpstreamMessages {
			d = candidate
			break
		}
	}
	if d.client.protocol == "" {
		t.Fatal("no Responses-to-Messages direction")
	}
	r := opaqueReplies(d.upstream.protocol)[0]
	_, firstBody := d.client.request(false)

	codec := testReasoningCodec(t, strings.Repeat("k", 32))
	newHandler := func(strict bool, met *metrics.Collector, received *string) *TranscodeHandler {
		mapping := d.mapping()
		mapping.ReasoningCodec = codec
		mapping.Auth = AuthPolicy{Mode: AuthBearer, Inbound: true, AnthropicVersion: "2023-06-01"}
		if strict {
			delete(mapping.LossPolicy.Allowed, FeatureAuthenticatedThinking)
		}
		return NewTranscodeHandler(HandlerConfig{
			Mapping:          mapping,
			Upstream:         &url.URL{Scheme: "https", Host: "upstream.example"},
			EnvelopeObserver: observeEnvelopes(met),
		}, func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			*received = string(raw)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(d.upstream.batch(r))),
			}, nil
		}, nil)
	}

	var firstReceived string
	req := httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(firstBody))
	req.Header.Set("Authorization", "Bearer client-a")
	rec := httptest.NewRecorder()
	newHandler(false, nil, &firstReceived).ServeHTTP(rec, req)
	history := d.history(t, rec, false)
	_, authenticContinuation := d.continuation(history, r)
	if !strings.Contains(authenticContinuation, EnvelopeEncodedFamily) {
		t.Fatalf("client A received no envelope: %s", authenticContinuation)
	}

	at := strings.Index(authenticContinuation, EnvelopeEncodedFamily) + len(EnvelopeEncodedFamily) + 10
	flipped := "A"
	if authenticContinuation[at] == 'A' {
		flipped = "B"
	}
	tamperedContinuation := authenticContinuation[:at] + flipped + authenticContinuation[at+1:]

	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%v", strict), func(t *testing.T) {
			var responses [2]string
			for i, body := range []string{authenticContinuation, tamperedContinuation} {
				met := metrics.NewCollector()
				var received string
				h := newHandler(strict, met, &received)
				var logBuf bytes.Buffer
				func() {
					prev := log.Writer()
					log.SetOutput(&logBuf)
					defer log.SetOutput(prev)
					unauthRec := httptest.NewRecorder()
					h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(body)))
					if unauthRec.Code != http.StatusBadRequest {
						t.Fatalf("case %d: status = %d, want 400: %s", i, unauthRec.Code, unauthRec.Body)
					}
					responses[i] = unauthRec.Body.String()
				}()
				if received != "" {
					t.Fatalf("case %d: unauthenticated request reached upstream: %s", i, received)
				}
				if !strings.Contains(responses[i], "no inbound credential was supplied") {
					t.Fatalf("case %d: error = %s, want missing inbound credential", i, responses[i])
				}
				if strings.Contains(responses[i], "not authentic") || strings.Contains(responses[i], string(FeatureAuthenticatedThinking)) {
					t.Fatalf("case %d: error leaked envelope state: %s", i, responses[i])
				}
				if snap := met.Snapshot().EnvelopeMisses; len(snap) != 0 {
					t.Fatalf("case %d: unauthenticated request recorded envelope misses: %+v", i, snap)
				}
				if strings.Contains(logBuf.String(), "approved loss") || strings.Contains(logBuf.String(), ReasoningEnvelopeMissForeignScope) {
					t.Fatalf("case %d: unauthenticated request logged an envelope loss: %s", i, logBuf.String())
				}
			}
			if responses[0] != responses[1] {
				t.Fatalf("authentic vs tampered unauthenticated responses differ (oracle):\nauthentic: %s\ntampered:  %s", responses[0], responses[1])
			}
		})
	}
}

// TestOmittedDisplayEmptyThinkingRoundTrips proves a thinking block with empty
// text and a populated signature (Anthropic's omitted display) survives every
// client dialect in streaming and non-streaming alike.
func TestOmittedDisplayEmptyThinkingRoundTrips(t *testing.T) {
	for _, d := range envelopeDirections() {
		if d.upstream.protocol != UpstreamMessages {
			continue
		}
		r := modelReply{Blocks: []modelBlock{{Kind: modelReasoning, Text: "", Opaque: "omitted-signature"}}, Stop: "end"}
		for streamed, reply := range map[bool]string{false: d.upstream.batch(r), true: strings.Join(d.upstream.stream(r, splitHalves), "")} {
			t.Run(fmt.Sprintf("%s/stream=%v", d.name(), streamed), func(t *testing.T) {
				path, body := d.client.request(streamed)
				rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), streamed, path, body, reply, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("turn 1: %d %s", rec.Code, rec.Body)
				}
				history := d.history(t, rec, streamed)
				nextPath, nextBody := d.continuation(history, r)
				_, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, nextPath, nextBody, d.upstream.batch(r), nil)
				text := string(received)
				if !strings.Contains(text, `"thinking":""`) || !strings.Contains(text, "omitted-signature") {
					t.Fatalf("the replayed upstream request lost the empty thinking block: %.600s", text)
				}
			})
		}
	}
}

// TestPairedReasoningIDsReplayTogether proves a restored reasoning item keeps
// its recorded sibling ids, so a strict Responses upstream accepts the pair.
func TestPairedReasoningIDsReplayTogether(t *testing.T) {
	for _, d := range envelopeDirections() {
		if d.upstream.protocol != UpstreamResponses || d.client.protocol != ClientMessages {
			continue
		}
		r := modelReply{Blocks: []modelBlock{
			{Kind: modelReasoning, Text: "kept", Opaque: "opaque-reasoning"},
			{Kind: modelText, Text: "answer"},
		}, Stop: "end"}
		path, body := d.client.request(false)
		rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(r), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("turn 1: %d %s", rec.Code, rec.Body)
		}
		history := d.history(t, rec, false)
		nextPath, nextBody := d.continuation(history, r)
		_, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, nextPath, nextBody, d.upstream.batch(r), nil)
		text := string(received)
		var replay struct {
			Input []map[string]json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(received, &replay); err != nil {
			t.Fatalf("decode replayed request: %v: %.400s", err, text)
		}
		var reasoningID string
		reasoningPos := -1
		for i, item := range replay.Input {
			var kind string
			_ = json.Unmarshal(item["type"], &kind)
			if kind == "reasoning" {
				reasoningID = string(item["id"])
				reasoningPos = i
			}
		}
		if reasoningPos < 0 || reasoningID == "" {
			t.Fatalf("no reasoning item in the replay: %.400s", text)
		}
		if reasoningPos+1 >= len(replay.Input) {
			t.Fatalf("the reasoning item has no following item: %.400s", text)
		}
		var following string
		_ = json.Unmarshal(replay.Input[reasoningPos+1]["id"], &following)
		if !strings.HasPrefix(following, "msg_") {
			t.Fatalf("the paired item id = %q, want the recorded upstream message id: %.400s", following, text)
		}
	}
}
