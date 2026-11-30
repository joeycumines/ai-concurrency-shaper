package transcode

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

type modelDirection struct {
	client   modelClient
	upstream modelUpstream
}

func (d modelDirection) name() string {
	return string(d.client.protocol) + "<-" + string(d.upstream.protocol)
}

func (d modelDirection) mapping() Mapping {
	caps := ChatCapabilities{
		ProviderReasoningThinking: true, ImageInput: true, StructuredOutputs: true, StopSequences: true, ParallelToolCalls: true,
	}
	return Mapping{
		ClientRoute:      RouteKey{Method: http.MethodPost, Path: d.client.path},
		ClientProtocol:   d.client.protocol,
		UpstreamProtocol: d.upstream.protocol,
		UpstreamPath:     d.upstream.path,
		ModelMap:         ModelMap{AllowIdentity: true},
		Auth:             AuthPolicy{Mode: AuthNone},
		LossPolicy:       allLossesPolicy(),
		ChatCapabilities: caps,
	}
}

func allLossesPolicy() LossPolicy {
	p := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, key := range RegisteredLossKeys() {
		p.Allowed[key] = struct{}{}
	}
	return p
}

// modelDirections is every pair a mapping may configure, so a new direction is
// checked as soon as it validates.
func modelDirections() (out []modelDirection) {
	for _, c := range modelClients {
		for _, u := range modelUpstreams {
			if d := (modelDirection{c, u}); d.mapping().Validate() == nil {
				out = append(out, d)
			}
		}
	}
	return out
}

// chunkReader delivers at most size bytes per read.
type chunkReader struct {
	data string
	size int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.data == "" {
		return 0, io.EOF
	}
	n := min(len(p), len(r.data), r.size)
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}
func (r *chunkReader) Close() error { return nil }

// exchange runs one request through the production handler.
func (d modelDirection) exchange(t testing.TB, stream bool, upstreamBody string, readSize int) (*httptest.ResponseRecorder, Outcome) {
	t.Helper()
	contentType := "application/json"
	if stream {
		contentType = "text/event-stream"
	}
	var outcome Outcome
	h := NewTranscodeHandler(
		HandlerConfig{Mapping: d.mapping(), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {contentType}},
				Body:       &chunkReader{upstreamBody, readSize},
			}, nil
		},
		func(o Outcome) { outcome = o },
	)
	path, body := d.client.request(stream)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec, outcome
}

// assemble reads a delivered reply as the client does. An HTTP error is a
// failure the client sees, like an error event.
func (d modelDirection) assemble(rec *httptest.ResponseRecorder, stream bool) assembledReply {
	if rec.Code != http.StatusOK {
		return assembledReply{Failed: true}
	}
	if !stream {
		return d.client.batch(rec.Body.Bytes())
	}
	events, problems := parseClientSSE(rec.Body.String())
	a := d.client.stream(events)
	a.Problems = append(a.Problems, problems...)
	return a
}

// expected is the reply as the upstream dialect states it.
func (d modelDirection) expected(r modelReply) assembledReply {
	a := assembledReply{Stop: r.Stop, Usage: r.Usage, Done: true}
	for _, b := range r.Blocks {
		a.append(b)
	}
	if d.upstream.protocol == UpstreamGemini && r.Stop == "filter" {
		// The dialect ends a refusal with a finish reason and no words; the
		// client is told in words (gemini_finish_refusal).
		a.append(modelBlock{Kind: modelText, Text: "the provider stopped the response (finishReason SAFETY)"})
	}
	return a
}

// comparable drops reasoning a direction lost by name, and the order of fields
// that a chat upstream does not have, from a reply.
func (d modelDirection) comparable(a assembledReply, keepReasoning bool) assembledReply {
	var kinds [modelKinds][]modelBlock
	out := assembledReply{Stop: a.Stop, Usage: a.Usage}
	for _, b := range a.Blocks {
		switch {
		case b.Kind == modelReasoning && !keepReasoning:
		case d.upstream.protocol == UpstreamChatCompletions:
			kinds[b.Kind] = append(kinds[b.Kind], b)
		default:
			out.append(b)
		}
	}
	for _, blocks := range kinds {
		for _, b := range blocks {
			out.append(b)
		}
	}
	return out
}

func (a assembledReply) hasReasoning() bool {
	for _, b := range a.Blocks {
		if b.Kind == modelReasoning {
			return true
		}
	}
	return false
}

// diff reports how two replies differ for a client that executes them.
func (d modelDirection) diff(got, want assembledReply) string {
	// Reasoning may be lost under a named loss, but never altered.
	keep := got.hasReasoning()
	got, want = d.comparable(got, keep), d.comparable(want, keep)
	switch {
	case !sameBlocks(got.Blocks, want.Blocks):
		return fmt.Sprintf("content %+v, want %+v", got.Blocks, want.Blocks)
	case d.stop(got.Stop) != d.stop(want.Stop):
		return fmt.Sprintf("stop %q, want %q", got.Stop, want.Stop)
	case got.Usage != want.Usage:
		return fmt.Sprintf("usage %+v, want %+v", got.Usage, want.Usage)
	}
	return ""
}

// stop is a stop reason as the direction can state it: an interaction that
// ends early has one status, whatever ended it.
func (d modelDirection) stop(reason string) string {
	if reason == "filter" && (d.client.protocol == ClientInteractions || d.upstream.protocol == UpstreamInteractions) {
		return "length"
	}
	return reason
}

func modelBlocksOf(kinds ...modelKind) (out []modelBlock) {
	for i, k := range kinds {
		b := modelBlock{Kind: k, Text: fmt.Sprintf("t%d é<&>\"\\\n😀", i)}
		if k == modelCall {
			b.ID, b.Name = fmt.Sprintf("call_%d", i), []string{"f", "g"}[i%2]
			b.Text = []string{`{"k":"é\"\\n","n":[1,{}]}`, `{}`}[i%2]
		}
		if k == modelReasoning {
			b.Opaque = fmt.Sprintf("b3BhcXVl%d", i)
		}
		out = append(out, b)
	}
	return out
}

// modelReplies enumerates every block sequence up to a length.
func modelReplies(length int) (out []modelReply) {
	sequences := [][]modelKind{{}}
	for at := 0; at < len(sequences); at++ {
		if len(sequences[at]) == length {
			continue
		}
		for k := modelKind(0); k < modelKinds; k++ {
			sequences = append(sequences, append(sequences[at][:len(sequences[at]):len(sequences[at])], k))
		}
	}
	for _, kinds := range sequences[1:] {
		for _, stop := range []string{"end", "length", "filter"} {
			out = append(out, modelReply{Blocks: modelBlocksOf(kinds...), Stop: stop, Usage: modelUsage{Input: 11, Cached: 4, Output: 7, Reasoning: 2}})
		}
	}
	return out
}

func (r modelReply) has(kind modelKind) bool {
	for _, b := range r.Blocks {
		if b.Kind == kind {
			return true
		}
	}
	return false
}

func (r modelReply) String() string {
	var b strings.Builder
	for _, block := range r.Blocks {
		b.WriteByte("trxc"[block.Kind])
	}
	return b.String() + "/" + r.Stop
}

func TestEveryReplyReachesTheClientWhole(t *testing.T) {
	for _, d := range modelDirections() {
		t.Run(d.name(), func(t *testing.T) {
			t.Parallel()
			for _, r := range modelReplies(3) {
				if d.orderless(r) {
					continue
				}
				want := d.expected(r)
				recBatch, _ := d.exchange(t, false, d.upstream.batch(r), 1<<20)
				batch := d.assemble(recBatch, false)
				if diff := d.diff(batch, want); diff != "" || !batch.Done || len(batch.Problems) != 0 {
					t.Errorf("%s batch: %s %v\n%s", r, diff, batch.Problems, recBatch.Body)
					continue
				}
				for _, split := range []modelSplit{splitWhole, splitHalves, splitRunes} {
					rec, outcome := d.exchange(t, true, strings.Join(d.upstream.stream(r, split), ""), 1<<20)
					got := d.assemble(rec, true)
					if diff := d.diff(got, want); diff != "" || !got.Done || got.Failed || len(got.Problems) != 0 {
						t.Errorf("%s stream: %s done=%v %v\n%s", r, diff, got.Done, got.Problems, rec.Body)
						break
					}
					if diff := d.diff(got, batch); diff != "" || got.hasReasoning() != batch.hasReasoning() {
						t.Errorf("%s stream differs from batch: %s\nstream %+v\nbatch %+v", r, diff, got.Blocks, batch.Blocks)
						break
					}
					if !outcome.DownstreamComplete || outcome.LocalFailure {
						t.Errorf("%s outcome %+v", r, outcome)
					}
				}
			}
		})
	}
}

var generatedID = regexp.MustCompile(`(resp|msg|fc|rs|call|gcall|item|interaction)_[0-9a-f]{16,}(_\d+)?|"created_at":\d+|"(created|updated)":"[^"]*"`)

func TestStreamsDoNotDependOnReadBoundaries(t *testing.T) {
	for _, d := range modelDirections() {
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: modelBlocksOf(modelReasoning, modelText, modelCall), Stop: "end", Usage: modelUsage{Input: 11, Cached: 4, Output: 7, Reasoning: 2}}
			for _, body := range []string{
				strings.Join(d.upstream.stream(r, splitHalves), ""),
				strings.ReplaceAll(strings.Join(d.upstream.stream(r, splitHalves), ""), "\n", "\r\n"),
			} {
				var want string
				for _, size := range []int{1 << 20, 1, 2, 3, 7, 64} {
					rec, _ := d.exchange(t, true, body, size)
					got := generatedID.ReplaceAllString(rec.Body.String(), "ID")
					if want == "" {
						want = got
					}
					if got != want {
						t.Fatalf("reads of %d bytes change the stream\n%s\n%s", size, got, want)
					}
				}
			}
		})
	}
}

// A stream cut before its terminal is a failure the client can see, and never
// a success, whatever was delivered before the cut.
func TestTruncatedStreamsNeverSucceed(t *testing.T) {
	for _, d := range modelDirections() {
		t.Run(d.name(), func(t *testing.T) {
			t.Parallel()
			for _, r := range modelReplies(2) {
				events := d.upstream.stream(r, splitHalves)
				// A chat or gemini reply is complete once its finish arrived; what
				// follows is accounting.
				end := len(events)
				for end > 0 && !strings.Contains(events[end-1], `"finish_reason":"`) && !strings.Contains(events[end-1], `"finishReason"`) &&
					!strings.Contains(events[end-1], "message_stop") && !strings.Contains(events[end-1], "interaction.completed") && !strings.Contains(events[end-1], `"type":"response.`+responsesStatus(r)+`"`) {
					end--
				}
				for cut := range end {
					rec, outcome := d.exchange(t, true, strings.Join(events[:cut], ""), 1<<20)
					got := d.assemble(rec, true)
					if got.Done || !got.Failed || len(got.Problems) != 0 {
						t.Fatalf("%s cut at %d: done=%v failed=%v %v\n%s", r, cut, got.Done, got.Failed, got.Problems, rec.Body)
					}
					if outcome.LocalFailure {
						t.Fatalf("%s cut at %d: outcome %+v blames the proxy", r, cut, outcome)
					}
				}
			}
		})
	}
}

// faultyStreams damages a stream by one event: lost, repeated, or overtaken.
func faultyStreams(events []string) (out map[string][]string) {
	out = map[string][]string{}
	for i := range events {
		out[fmt.Sprintf("drop %d", i)] = append(append([]string{}, events[:i]...), events[i+1:]...)
		out[fmt.Sprintf("repeat %d", i)] = append(append(append([]string{}, events[:i+1]...), events[i]), events[i+1:]...)
		if i+1 < len(events) {
			swapped := append([]string{}, events...)
			swapped[i], swapped[i+1] = swapped[i+1], swapped[i]
			out[fmt.Sprintf("swap %d", i)] = swapped
		}
	}
	return out
}

// checkFault holds a damaged stream to the one rule that matters: whatever the
// proxy does with it, a success the client sees is a reply the upstream's own
// client would have seen, and the delivered events are always well formed.
func (d modelDirection) checkFault(t testing.TB, r modelReply, fault string, events []string) {
	t.Helper()
	body := strings.Join(events, "")
	rec, outcome := d.exchange(t, true, body, 1<<20)
	got := d.assemble(rec, true)
	if len(got.Problems) != 0 || got.Done == got.Failed {
		t.Errorf("%s, %s: done=%v failed=%v %v\n%s", r, fault, got.Done, got.Failed, got.Problems, rec.Body)
		return
	}
	if !got.Done {
		return
	}
	parsed, _ := parseClientSSE(body)
	read := d.upstream.read(parsed)
	if d.upstream.protocol == UpstreamGemini && read.Stop == "filter" {
		read.append(modelBlock{Kind: modelText, Text: "the provider stopped the response (finishReason SAFETY)"})
	}
	if d.diff(got, d.expected(r)) == "" {
		return // the damage did not touch what the reply says
	}
	if diff := d.diff(got, read); diff != "" || !read.Done {
		t.Errorf("%s, %s: succeeded with %s\n%s\nfrom\n%s", r, fault, diff, rec.Body, body)
	}
	if !outcome.DownstreamComplete {
		t.Errorf("%s, %s: outcome %+v", r, fault, outcome)
	}
}

// orderless reports a reply whose order a chat upstream cannot express.
func (d modelDirection) orderless(r modelReply) bool {
	return d.upstream.protocol == UpstreamChatCompletions && r.has(modelText) && r.has(modelRefusal)
}

func TestDamagedStreamsNeverSucceedWithAnotherReply(t *testing.T) {
	for _, d := range modelDirections() {
		t.Run(d.name(), func(t *testing.T) {
			t.Parallel()
			for _, r := range modelReplies(2) {
				if d.orderless(r) {
					continue
				}
				for fault, events := range faultyStreams(d.upstream.stream(r, splitHalves)) {
					d.checkFault(t, r, fault, events)
				}
			}
		})
	}
}

// A namespaced tool reaches a flat upstream under a flat name, and its call
// comes back under the name and namespace the client declared.
func TestNamespacedCallsReturnToTheirNamespace(t *testing.T) {
	for _, d := range modelDirections() {
		if d.client.protocol != ClientResponses {
			continue
		}
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", d.name(), stream), func(t *testing.T) {
				d := d
				d.client.request = func(stream bool) (string, string) {
					child := obj{"type": "function", "name": "read", "strict": false, "parameters": obj{"type": "object"}}
					return "/v1/responses", modelJSON(obj{
						"model": "m", "stream": stream, "max_output_tokens": 64,
						"input": arr{obj{"role": "user", "content": arr{obj{"type": "input_text", "text": "hi"}}}},
						"tools": arr{
							obj{"type": "namespace", "name": "a", "description": "", "tools": arr{child}},
							obj{"type": "namespace", "name": "b", "description": "", "tools": arr{child}},
						},
					})
				}
				path, body := d.client.request(stream)
				_, sent := d.envelopeExchange(t, nil, stream, path, body, "", nil)
				var flat []string
				for _, name := range regexp.MustCompile(`"name":"([^"]*read[^"]*)"`).FindAllStringSubmatch(string(sent), -1) {
					flat = append(flat, name[1])
				}
				if len(flat) != 2 || flat[0] == flat[1] {
					t.Fatalf("tools sent as %v in %s", flat, sent)
				}
				r := modelReply{Stop: "end", Blocks: []modelBlock{
					{Kind: modelCall, ID: "c1", Name: flat[1], Text: "{}"}, {Kind: modelCall, ID: "c2", Name: flat[0], Text: "{}"},
				}}
				reply := d.upstream.batch(r)
				if stream {
					reply = strings.Join(d.upstream.stream(r, splitHalves), "")
				}
				rec, _ := d.envelopeExchange(t, nil, stream, path, body, reply, nil)
				var got []string
				for _, item := range d.history(t, rec, stream) {
					got = append(got, str(sub(item, "namespace"))+"/"+str(sub(item, "name")))
				}
				if strings.Join(got, " ") != "b/read a/read" {
					t.Fatalf("calls returned as %v\n%s", got, rec.Body)
				}
			})
		}
	}
}

// FuzzReplies decodes a reply, a direction and a fault from bytes, so a failure
// shrinks to the smallest exchange that shows it.
func FuzzReplies(f *testing.F) {
	f.Add([]byte{0, 0, 1, 3, 0, 2, 1, 1, 'a', 3, 4, '{', '}'})
	directions := modelDirections()
	f.Fuzz(func(t *testing.T, data []byte) {
		next := func() int {
			if len(data) == 0 {
				return 0
			}
			b := data[0]
			data = data[1:]
			return int(b)
		}
		d := directions[next()%len(directions)]
		split := []modelSplit{splitWhole, splitHalves, splitRunes}[next()%3]
		fault := next()
		r := modelReply{Stop: []string{"end", "length", "filter"}[next()%3], Usage: modelUsage{Input: int64(next()), Output: int64(next())}}
		r.Usage.Cached, r.Usage.Reasoning = r.Usage.Input/2, r.Usage.Output/3
		for n := next() % 6; n > 0; n-- {
			b := modelBlock{Kind: modelKind(next() % int(modelKinds)), ID: fmt.Sprintf("call_%d", n), Name: "f"}
			size := min(next()%16, len(data))
			text := strings.ToValidUTF8(string(data[:size]), "?") + "."
			data = data[size:]
			if b.Text = text; b.Kind == modelCall {
				b.Text = modelJSON(obj{text: arr{text, 1}})
			} else {
				b.ID, b.Name = "", ""
			}
			if b.Kind == modelReasoning {
				b.Opaque = "b3BhcXVl"
			}
			r.Blocks = append(r.Blocks, b)
		}
		if len(r.Blocks) == 0 || d.orderless(r) {
			return
		}
		events := d.upstream.stream(r, split)
		if fault > 0 {
			for name, damaged := range faultyStreams(events) {
				d.checkFault(t, r, name, damaged)
			}
			return
		}
		rec, _ := d.exchange(t, true, strings.Join(events, ""), 1+len(data))
		got := d.assemble(rec, true)
		if diff := d.diff(got, d.expected(r)); diff != "" || !got.Done || len(got.Problems) != 0 {
			t.Fatalf("%s %s: %s %v\n%s", d.name(), r, diff, got.Problems, rec.Body)
		}
	})
}
