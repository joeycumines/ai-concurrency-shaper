// Upstream chat reasoning replay suite: the driver hosts a scripted chat
// upstream and asserts what the proxy sends back on a replayed turn for each
// replay mode and client dialect.
package integration

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const upstreamAddr = ":18080"

// scripted is the process-wide scripted chat upstream.
var scripted = newScriptedUpstream()

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	listener, err := net.Listen("tcp", upstreamAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", upstreamAddr, err)
	}
	server := &http.Server{Handler: scripted}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("scripted upstream: %v", err)
		}
	}()
	defer server.Close()
	if err := runHarnessctl("wait", "-metrics", "http://shaper:9090/metrics", "-timeout", "120s"); err != nil {
		log.Fatalf("wait for shaper: %v", err)
	}
	os.Exit(m.Run())
}

// runHarnessctl executes the driver helper.
func runHarnessctl(args ...string) error {
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("harnessctl %v: %w (stdout %q stderr %q)", args, err, stdout.String(), stderr.String())
	}
	return nil
}

// scriptedUpstream serves a chat completion per provider path and records every
// request body.
type scriptedUpstream struct {
	mu       sync.Mutex
	requests map[string][]string
}

func newScriptedUpstream() *scriptedUpstream {
	return &scriptedUpstream{requests: map[string][]string{}}
}

func (u *scriptedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.requests[r.URL.Path] = append(u.requests[r.URL.Path], string(body))
	u.mu.Unlock()
	if strings.Contains(string(body), `"stream":true`) {
		// A streaming exchange reads an SSE chat stream. The extra-content
		// mount also gets a tool call carrying its own signature.
		callSignature := ""
		if strings.HasPrefix(r.URL.Path, "/replay-extra/") {
			callSignature = `,"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"call-thought"}}}]`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"hidden","reasoning":"hidden","reasoning_details":{"type":"reasoning.text","index":0,"text":"hid"},"extra_content":{"google":{"thought_signature":"opaque-thought"}}`+callSignature+`},"finish_reason":null}]}

data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: [DONE]

`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{
		"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{
			"role":"assistant","content":"answer",
			"reasoning_content":"hidden",
			"reasoning":"hidden",
			"reasoning_details":[{"type":"reasoning.text","index":0,"text":"hidden"}],
			"extra_content":{"google":{"thought_signature":"opaque-thought"}}
		}}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
	}`)
}

// last returns the most recent request body for a path.
func (u *scriptedUpstream) last(path string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	bodies := u.requests[path]
	if len(bodies) == 0 {
		return ""
	}
	return bodies[len(bodies)-1]
}

// post sends one JSON request and returns status and body.
func post(t *testing.T, target, body string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Post(target, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, string(data)
}

// thinkingSignature returns the first thinking block signature of a Messages reply.
func thinkingSignatures(t *testing.T, body string) []string {
	t.Helper()
	var doc struct {
		Content []struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode messages reply: %v: %.400s", err, body)
	}
	var out []string
	for _, block := range doc.Content {
		if block.Type == "thinking" && block.Signature != "" {
			out = append(out, block.Signature)
		}
	}
	return out
}

// TestMessagesChatReasoningReplay drives a Messages client against a chat
// upstream once per replay mode and asserts the replayed provider member.
func TestMessagesChatReasoningReplay(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     []string
		// member is the ONE provider member this mode may send: the contract
		// is "restores exactly its own member", so every other member must be
		// absent from the replayed upstream request.
		member string
	}{
		{"replay-off", nil, ""},
		{"replay-content", []string{`"reasoning_content":"hidden"`}, `"reasoning_content":`},
		{"replay-reasoning", []string{`"reasoning":"hidden"`}, `"reasoning":`},
		{"replay-details", []string{`"reasoning_details":[`}, `"reasoning_details":[`},
		{"replay-extra", []string{`"extra_content":{"google":{"thought_signature":"opaque-thought"}}`}, `"extra_content":`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			base := "http://shaper:8080/" + tc.provider
			status, body := post(t, base+"/v1/messages",
				`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
			if status != http.StatusOK {
				t.Fatalf("turn 1: %d %s", status, body)
			}
			signatures := thinkingSignatures(t, body)
			if len(signatures) == 0 {
				t.Fatalf("turn 1 returned no sealed signature: %s", body)
			}
			var envelope string
			for _, signature := range signatures {
				if strings.HasPrefix(signature, "YWNzLWVudmVsb3Bl") {
					envelope = signature
				}
			}
			if tc.provider == "replay-off" {
				// Nothing is sealed, so there is nothing to replay; the next
				// turn must simply carry no reasoning upstream.
				if envelope != "" {
					t.Fatalf("off sealed an envelope: %v", signatures)
				}
				status, body = post(t, base+"/v1/messages",
					`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"answer"},{"role":"user","content":"again"}]}`)
				if status != http.StatusOK {
					t.Fatalf("turn 2: %d %s", status, body)
				}
				sent := scripted.last("/" + tc.provider + "/v1/chat/completions")
				for _, forbidden := range []string{"reasoning_content", "reasoning_details", "extra_content"} {
					if strings.Contains(sent, forbidden) {
						t.Errorf("off sent %s upstream: %.800s", forbidden, sent)
					}
				}
				return
			}
			if envelope == "" {
				t.Fatalf("turn 1 returned no envelope: %v", signatures)
			}
			replay := `{"model":"m","max_tokens":64,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
				`{"role":"user","content":"again"}]}`
			status, body = post(t, base+"/v1/messages", replay)
			if status != http.StatusOK {
				t.Fatalf("turn 2: %d %s", status, body)
			}
			sent := scripted.last("/" + tc.provider + "/v1/chat/completions")
			for _, want := range tc.want {
				if !strings.Contains(sent, want) {
					t.Errorf("the replayed upstream request is missing %s: %.800s", want, sent)
				}
			}
			for _, foreign := range []string{`"reasoning_content":`, `"reasoning":`, `"reasoning_details":[`, `"extra_content":`} {
				if foreign == tc.member {
					continue
				}
				if strings.Contains(sent, foreign) {
					t.Errorf("mode %s leaked %s upstream: %.800s", tc.provider, foreign, sent)
				}
			}
		})
	}
}

// responsesEnvelope returns the first sealed envelope in a Responses reply.
func responsesEnvelope(t *testing.T, body string) string {
	t.Helper()
	var doc struct {
		Output []struct {
			EncryptedContent string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode responses reply: %v: %.400s", err, body)
	}
	for _, item := range doc.Output {
		if strings.HasPrefix(item.EncryptedContent, "YWNzLWVudmVsb3Bl") {
			return item.EncryptedContent
		}
	}
	return ""
}

// TestResponsesChatReasoningReplay is the Responses-client mirror of the
// Messages matrix.
func TestResponsesChatReasoningReplay(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     []string
		// member is the ONE provider member this mode may send.
		member string
	}{
		{"replay-off", nil, ""},
		{"replay-content", []string{`"reasoning_content":"hidden"`}, `"reasoning_content":`},
		{"replay-reasoning", []string{`"reasoning":"hidden"`}, `"reasoning":`},
		{"replay-details", []string{`"reasoning_details":[`}, `"reasoning_details":[`},
		{"replay-extra", []string{`"thought_signature":"opaque-thought"`}, `"thought_signature":`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			base := "http://shaper:8080/" + tc.provider
			status, body := post(t, base+"/v1/responses", `{"model":"m","input":"hi"}`)
			if status != http.StatusOK {
				t.Fatalf("turn 1: %d %s", status, body)
			}
			envelope := responsesEnvelope(t, body)
			if tc.provider == "replay-off" {
				if envelope != "" {
					t.Fatalf("off sealed an envelope: %s", envelope)
				}
				return
			}
			if envelope == "" {
				t.Fatalf("turn 1 returned no envelope: %s", body)
			}
			replay := `{"model":"m","input":[{"type":"message","role":"user","content":"hi"},` +
				`{"type":"reasoning","summary":[],"encrypted_content":"` + envelope + `"},` +
				`{"type":"message","role":"user","content":"again"}]}`
			status, body = post(t, base+"/v1/responses", replay)
			if status != http.StatusOK {
				t.Fatalf("turn 2: %d %s", status, body)
			}
			sent := scripted.last("/" + tc.provider + "/v1/chat/completions")
			for _, want := range tc.want {
				if !strings.Contains(sent, want) {
					t.Errorf("the replayed upstream request is missing %s: %.800s", want, sent)
				}
			}
			for _, foreign := range []string{`"reasoning_content":`, `"reasoning":`, `"reasoning_details":[`, `"thought_signature":`} {
				if foreign == tc.member {
					continue
				}
				if strings.Contains(sent, foreign) {
					t.Errorf("mode %s leaked %s upstream: %.800s", tc.provider, foreign, sent)
				}
			}
		})
	}
}

// geminiEnvelope returns the first sealed envelope in a Gemini reply's parts.
func geminiEnvelope(t *testing.T, body string) string {
	t.Helper()
	var doc struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					ThoughtSignature string `json:"thoughtSignature"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode gemini reply: %v: %.400s", err, body)
	}
	for _, candidate := range doc.Candidates {
		for _, part := range candidate.Content.Parts {
			if strings.HasPrefix(part.ThoughtSignature, "YWNzLWVudmVsb3Bl") {
				return part.ThoughtSignature
			}
		}
	}
	return ""
}

// geminiReplayTurn renders the model turn a Gemini client sends back: the
// exact content parts it received (text, calls and carrier), not just the
// carrier. A client that replays less than it saw loses anchored reasoning.
func geminiReplayTurn(t *testing.T, body string) string {
	t.Helper()
	var parts []json.RawMessage
	collect := func(doc string) {
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []json.RawMessage `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(doc), &chunk); err != nil {
			t.Fatalf("decode gemini reply: %v: %.400s", err, doc)
		}
		for _, candidate := range chunk.Candidates {
			parts = append(parts, candidate.Content.Parts...)
		}
	}
	if strings.Contains(body, "data: ") {
		for line := range strings.SplitSeq(body, "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok && strings.TrimSpace(payload) != "[DONE]" {
				collect(payload)
			}
		}
	} else {
		collect(body)
	}
	if len(parts) == 0 {
		t.Fatalf("the reply carried no parts: %.400s", body)
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	return `{"role":"model","parts":` + string(encoded) + `}`
}

// TestGeminiChatReasoningReplay is the Gemini-client matrix.
func TestGeminiChatReasoningReplay(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     []string
	}{
		{"replay-off", nil},
		{"replay-content", []string{`"reasoning_content":"hidden"`}},
		{"replay-reasoning", []string{`"reasoning":"hidden"`}},
		{"replay-details", []string{`"reasoning_details":[`}},
		{"replay-extra", []string{`"thought_signature":"opaque-thought"`}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			base := "http://shaper:8080/" + tc.provider
			status, body := post(t, base+"/v1beta/models/m:generateContent",
				`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
			if status != http.StatusOK {
				t.Fatalf("turn 1: %d %s", status, body)
			}
			envelope := geminiEnvelope(t, body)
			if tc.provider == "replay-off" {
				if envelope != "" {
					t.Fatalf("off sealed an envelope: %s", envelope)
				}
				return
			}
			if envelope == "" {
				t.Fatalf("turn 1 returned no envelope: %s", body)
			}
			replay := `{"contents":[{"role":"user","parts":[{"text":"hi"}]},` +
				geminiReplayTurn(t, body) + `,` +
				`{"role":"user","parts":[{"text":"again"}]}]}`
			status, body = post(t, base+"/v1beta/models/m:generateContent", replay)
			if status != http.StatusOK {
				t.Fatalf("turn 2: %d %s", status, body)
			}
			sent := scripted.last("/" + tc.provider + "/v1/chat/completions")
			for _, want := range tc.want {
				if !strings.Contains(sent, want) {
					t.Errorf("the replayed upstream request is missing %s: %.800s", want, sent)
				}
			}
		})
	}
}

// TestInteractionsChatReasoningReplay is the Interactions-client matrix.
func TestInteractionsChatReasoningReplay(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     []string
	}{
		{"replay-off", nil},
		{"replay-content", []string{`"reasoning_content":"hidden"`}},
		{"replay-reasoning", []string{`"reasoning":"hidden"`}},
		{"replay-details", []string{`"reasoning_details":[`}},
		{"replay-extra", []string{`"thought_signature":"opaque-thought"`}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			base := "http://shaper:8080/" + tc.provider
			status, body := post(t, base+"/v1beta/interactions",
				`{"model":"m","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`)
			if status != http.StatusOK {
				t.Fatalf("turn 1: %d %s", status, body)
			}
			var doc struct {
				Steps []struct {
					Type      string `json:"type"`
					Signature string `json:"signature"`
				} `json:"steps"`
			}
			if err := json.Unmarshal([]byte(body), &doc); err != nil {
				t.Fatalf("decode interactions reply: %v: %.400s", err, body)
			}
			envelope := ""
			for _, step := range doc.Steps {
				if strings.HasPrefix(step.Signature, "YWNzLWVudmVsb3Bl") {
					envelope = step.Signature
				}
			}
			if tc.provider == "replay-off" {
				if envelope != "" {
					t.Fatalf("off sealed an envelope: %s", envelope)
				}
				return
			}
			if envelope == "" {
				t.Fatalf("turn 1 returned no envelope: %s", body)
			}
			replay := `{"model":"m","input":[` +
				`{"type":"user_input","content":[{"type":"text","text":"hi"}]},` +
				`{"type":"thought","signature":"` + envelope + `"},` +
				`{"type":"user_input","content":[{"type":"text","text":"again"}]}]}`
			status, body = post(t, base+"/v1beta/interactions", replay)
			if status != http.StatusOK {
				t.Fatalf("turn 2: %d %s", status, body)
			}
			sent := scripted.last("/" + tc.provider + "/v1/chat/completions")
			for _, want := range tc.want {
				if !strings.Contains(sent, want) {
					t.Errorf("the replayed upstream request is missing %s: %.800s", want, sent)
				}
			}
		})
	}
}

// messagesEnvelope returns the first sealed envelope signature in a Messages
// reply.
func messagesEnvelope(t *testing.T, body string) string {
	t.Helper()
	for _, signature := range thinkingSignatures(t, body) {
		if strings.HasPrefix(signature, "YWNzLWVudmVsb3Bl") {
			return signature
		}
	}
	return ""
}

// TestChatBackendSwitchDropsForeignRecord proves a record sealed by one
// upstream account is not replayed to another mount with the same mode, while
// its own backend still restores it.
func TestChatBackendSwitchDropsForeignRecord(t *testing.T) {
	status, body := post(t, "http://shaper:8080/replay-content/v1/messages",
		`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := messagesEnvelope(t, body)
	if envelope == "" {
		t.Fatalf("turn 1 returned no envelope: %s", body)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
		`{"role":"user","content":"again"}]}`

	// The same mode on another upstream account drops the record.
	status, body = post(t, "http://shaper:8080/replay-content-b/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("cross-backend turn: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content-b/v1/chat/completions"); strings.Contains(sent, "reasoning_content") {
		t.Fatalf("a foreign record reached the second backend: %.800s", sent)
	}

	// Its own backend still restores it.
	status, body = post(t, "http://shaper:8080/replay-content/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("own-backend turn: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content/v1/chat/completions"); !strings.Contains(sent, "reasoning_content") {
		t.Fatalf("the record was not restored by its own backend: %.800s", sent)
	}
}

// TestMessagesChatReasoningReplayStream proves the stream capture seals the
// reasoning too: a streamed turn's envelope restores on the next request.
func TestMessagesChatReasoningReplayStream(t *testing.T) {
	base := "http://shaper:8080/replay-content"
	status, body := post(t, base+"/v1/messages",
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		var names []string
		for line := range strings.SplitSeq(body, "\n") {
			if after, ok := strings.CutPrefix(line, "event: "); ok {
				names = append(names, after)
			}
		}
		tail := body
		if i := strings.Index(body, "event: error"); i >= 0 {
			tail = body[i:]
		}
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		t.Fatalf("the streamed turn sealed no envelope; events: %v; tail: %s", names, tail)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
		`{"role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content/v1/chat/completions"); !strings.Contains(sent, `"reasoning_content":"hidden"`) {
		t.Fatalf("the streamed reasoning was not restored: %.800s", sent)
	}
}

// TestMessagesChatReasoningDetailsStream proves the streamed details merge
// seals and restores end to end.
func TestMessagesChatReasoningDetailsStream(t *testing.T) {
	base := "http://shaper:8080/replay-details"
	status, body := post(t, base+"/v1/messages",
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
		`{"role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-details/v1/chat/completions"); !strings.Contains(sent, `"reasoning_details":[`) {
		t.Fatalf("the streamed details were not restored: %.800s", sent)
	}
}

// TestGeminiChatReasoningDetailsStream is the Gemini-client mirror of the
// streamed details case.
func TestGeminiChatReasoningDetailsStream(t *testing.T) {
	base := "http://shaper:8080/replay-details"
	// The Gemini client streams on its own operation path.
	status, body := post(t, base+"/v1beta/models/m:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"contents":[{"role":"user","parts":[{"text":"hi"}]},` +
		geminiReplayTurn(t, body) + `,` +
		`{"role":"user","parts":[{"text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/models/m:generateContent", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-details/v1/chat/completions"); !strings.Contains(sent, `"reasoning_details":[`) {
		t.Fatalf("the streamed details were not restored: %.800s", sent)
	}
}

// TestInteractionsChatReasoningDetailsStream is the Interactions-client mirror
// of the streamed details case.
func TestInteractionsChatReasoningDetailsStream(t *testing.T) {
	base := "http://shaper:8080/replay-details"
	status, body := post(t, base+"/v1beta/interactions",
		`{"model":"m","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"user_input","content":[{"type":"text","text":"hi"}]},` +
		`{"type":"thought","signature":"` + envelope + `"},` +
		`{"type":"user_input","content":[{"type":"text","text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/interactions", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-details/v1/chat/completions"); !strings.Contains(sent, `"reasoning_details":[`) {
		t.Fatalf("the streamed details were not restored: %.800s", sent)
	}
}

// TestResponsesChatReasoningDetailsStream is the Responses-client mirror of the
// streamed details case.
func TestResponsesChatReasoningDetailsStream(t *testing.T) {
	base := "http://shaper:8080/replay-details"
	status, body := post(t, base+"/v1/responses",
		`{"model":"m","input":"hi","stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"hi"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"` + envelope + `"},` +
		`{"type":"message","role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/responses", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-details/v1/chat/completions"); !strings.Contains(sent, `"reasoning_details":[`) {
		t.Fatalf("the streamed details were not restored: %.800s", sent)
	}
}

// TestGeminiChatReasoningReplayStream proves the Gemini client's streamed
// reasoning text seals and restores too.
func TestGeminiChatReasoningReplayStream(t *testing.T) {
	base := "http://shaper:8080/replay-content"
	status, body := post(t, base+"/v1beta/models/m:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"contents":[{"role":"user","parts":[{"text":"hi"}]},` +
		geminiReplayTurn(t, body) + `,` +
		`{"role":"user","parts":[{"text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/models/m:generateContent", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content/v1/chat/completions"); !strings.Contains(sent, `"reasoning_content":"hidden"`) {
		t.Fatalf("the streamed reasoning was not restored: %.800s", sent)
	}
}

// TestInteractionsChatReasoningReplayStream proves the Interactions client's
// streamed reasoning text seals and restores too.
func TestInteractionsChatReasoningReplayStream(t *testing.T) {
	base := "http://shaper:8080/replay-content"
	status, body := post(t, base+"/v1beta/interactions",
		`{"model":"m","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"user_input","content":[{"type":"text","text":"hi"}]},` +
		`{"type":"thought","signature":"` + envelope + `"},` +
		`{"type":"user_input","content":[{"type":"text","text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/interactions", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content/v1/chat/completions"); !strings.Contains(sent, `"reasoning_content":"hidden"`) {
		t.Fatalf("the streamed reasoning was not restored: %.800s", sent)
	}
}

// TestResponsesChatReasoningReplayStream proves the Responses client's streamed
// reasoning text seals and restores too.
func TestResponsesChatReasoningReplayStream(t *testing.T) {
	base := "http://shaper:8080/replay-content"
	status, body := post(t, base+"/v1/responses", `{"model":"m","input":"hi","stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"hi"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"` + envelope + `"},` +
		`{"type":"message","role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/responses", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-content/v1/chat/completions"); !strings.Contains(sent, `"reasoning_content":"hidden"`) {
		t.Fatalf("the streamed reasoning was not restored: %.800s", sent)
	}
}

// TestMessagesChatExtraContentStream proves a streamed Google signature seals
// and restores end to end.
func TestMessagesChatExtraContentStream(t *testing.T) {
	base := "http://shaper:8080/replay-extra"
	status, body := post(t, base+"/v1/messages",
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
		`{"role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-extra/v1/chat/completions"); !strings.Contains(sent, `"thought_signature":"opaque-thought"`) {
		t.Fatalf("the streamed signature was not restored: %.800s", sent)
	}
}

// TestGeminiChatExtraContentStream is the Gemini-client mirror of the streamed
// signature case.
func TestGeminiChatExtraContentStream(t *testing.T) {
	base := "http://shaper:8080/replay-extra"
	status, body := post(t, base+"/v1beta/models/m:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"contents":[{"role":"user","parts":[{"text":"hi"}]},` +
		geminiReplayTurn(t, body) + `,` +
		`{"role":"user","parts":[{"text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/models/m:generateContent", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-extra/v1/chat/completions"); !strings.Contains(sent, `"thought_signature":"opaque-thought"`) {
		t.Fatalf("the streamed signature was not restored: %.800s", sent)
	}
}

// TestInteractionsChatExtraContentStream is the Interactions-client mirror of
// the streamed signature case.
func TestInteractionsChatExtraContentStream(t *testing.T) {
	base := "http://shaper:8080/replay-extra"
	status, body := post(t, base+"/v1beta/interactions",
		`{"model":"m","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"user_input","content":[{"type":"text","text":"hi"}]},` +
		`{"type":"thought","signature":"` + envelope + `"},` +
		`{"type":"user_input","content":[{"type":"text","text":"again"}]}]}`
	status, body = post(t, base+"/v1beta/interactions", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-extra/v1/chat/completions"); !strings.Contains(sent, `"thought_signature":"opaque-thought"`) {
		t.Fatalf("the streamed signature was not restored: %.800s", sent)
	}
}

// TestResponsesChatExtraContentStream is the Responses-client mirror of the
// streamed signature case.
func TestResponsesChatExtraContentStream(t *testing.T) {
	base := "http://shaper:8080/replay-extra"
	status, body := post(t, base+"/v1/responses", `{"model":"m","input":"hi","stream":true}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","input":[` +
		`{"type":"message","role":"user","content":"hi"},` +
		`{"type":"reasoning","summary":[],"encrypted_content":"` + envelope + `"},` +
		`{"type":"message","role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/responses", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-extra/v1/chat/completions"); !strings.Contains(sent, `"thought_signature":"opaque-thought"`) {
		t.Fatalf("the streamed signature was not restored: %.800s", sent)
	}
}

// TestMessagesChatReasoningModeStream proves the other text spelling streams
// too: the active mode names the restored member.
func TestMessagesChatReasoningModeStream(t *testing.T) {
	base := "http://shaper:8080/replay-reasoning"
	status, body := post(t, base+"/v1/messages",
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelope := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindString(body)
	if envelope == "" {
		t.Fatalf("the streamed turn sealed no envelope: %s", body)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelope + `"}]},` +
		`{"role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	if sent := scripted.last("/replay-reasoning/v1/chat/completions"); !strings.Contains(sent, `"reasoning":"hidden"`) {
		t.Fatalf("the streamed reasoning was not restored into its member: %.800s", sent)
	}
}

// TestMessagesChatCallSignatureStream proves a streamed tool call's Google
// signature seals and restores alongside the message-level one.
func TestMessagesChatCallSignatureStream(t *testing.T) {
	base := "http://shaper:8080/replay-extra"
	status, body := post(t, base+"/v1/messages",
		`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("turn 1: %d %s", status, body)
	}
	envelopes := regexp.MustCompile(`YWNzLWVudmVsb3Bl[A-Za-z0-9+/=]*`).FindAllString(body, -1)
	if len(envelopes) < 2 {
		t.Fatalf("the streamed turn sealed %d envelopes, want the message and call ones: %s", len(envelopes), body)
	}
	replay := `{"model":"m","max_tokens":64,"messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + envelopes[0] + `"},` +
		`{"type":"tool_use","id":"call-1","name":"lookup","input":{}},` +
		`{"type":"thinking","thinking":"","signature":"` + envelopes[len(envelopes)-1] + `"}]},` +
		`{"role":"user","content":"again"}]}`
	status, body = post(t, base+"/v1/messages", replay)
	if status != http.StatusOK {
		t.Fatalf("turn 2: %d %s", status, body)
	}
	sent := scripted.last("/replay-extra/v1/chat/completions")
	if !strings.Contains(sent, `"thought_signature":"opaque-thought"`) ||
		!strings.Contains(sent, `"thought_signature":"call-thought"`) {
		t.Fatalf("a signature was not restored: %.800s", sent)
	}
}
