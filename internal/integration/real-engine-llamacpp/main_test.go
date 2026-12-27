// Real llama.cpp engine suite: a genuine C++ inference server in both
// --reasoning-format modes behind the production scratch shaper image.
// Assertions cover wire validity, stream lifecycle, reasoning-field handling,
// usage presence, and cancellation -- never natural-language prose.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL  = "http://shaper:8080"
	metricsURL = "http://shaper:9090"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	if err := runHarnessctl("wait",
		"-metrics", metricsURL+"/metrics",
		"-http", "http://llama-deepseek:8081/health",
		"-http", "http://llama-legacy:8081/health",
		"-timeout", "180s",
	); err != nil {
		log.Fatalf("wait for dependencies: %v", err)
	}
	os.Exit(m.Run())
}

func runHarnessctl(args ...string) error {
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("harnessctl %v: %w (stdout %q stderr %q)", args, err, stdout.String(), stderr.String())
	}
	return nil
}

// clientDialect is one of the four client-facing wire dialects.
type clientDialect string

const (
	dialectMessages     clientDialect = "messages"
	dialectResponses    clientDialect = "responses"
	dialectGemini       clientDialect = "gemini"
	dialectInteractions clientDialect = "interactions"
)

// requestPath is the client path relative to the provider prefix.
func requestPath(dialect clientDialect, model string, stream bool) string {
	switch dialect {
	case dialectMessages:
		return "/v1/messages"
	case dialectResponses:
		return "/v1/responses"
	case dialectGemini:
		if stream {
			return "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + model + ":generateContent"
	case dialectInteractions:
		return "/v1beta/interactions"
	}
	return "/"
}

// requestBody renders a minimal text request for the dialect.
func requestBody(dialect clientDialect, model, prompt string, stream bool, maxTokens int) []byte {
	var body map[string]any
	switch dialect {
	case dialectMessages:
		body = map[string]any{"model": model, "max_tokens": maxTokens, "temperature": 0, "messages": []any{map[string]any{"role": "user", "content": prompt}}}
	case dialectResponses:
		body = map[string]any{"model": model, "max_output_tokens": maxTokens, "temperature": 0, "input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": prompt}}}}}
	case dialectGemini:
		body = map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": prompt}}}}, "generationConfig": map[string]any{"maxOutputTokens": maxTokens, "temperature": 0}}
	case dialectInteractions:
		body = map[string]any{"model": model, "input": []any{map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": prompt}}}}, "generation_config": map[string]any{"max_output_tokens": maxTokens, "temperature": 0}}
	}
	if stream && dialect != dialectGemini {
		body["stream"] = true
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return encoded
}

// httpResult is one completed exchange.
type httpResult struct {
	Status      int
	ContentType string
	Body        []byte
}

func postJSON(t *testing.T, url string, body []byte) httpResult {
	t.Helper()
	res, err := postJSONSafe(url, body)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return res
}

func postJSONSafe(url string, body []byte) (httpResult, error) {
	client := &http.Client{Timeout: 120 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return httpResult{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return httpResult{}, fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return httpResult{}, fmt.Errorf("read response: %w", err)
	}
	return httpResult{Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: data}, nil
}

// answer is the client-observable result of one exchange.
type answer struct {
	text         string
	terminals    int
	hasUsage     bool
	hasReasoning bool
	valid        bool
}

// parseAnswer validates a client response independently per dialect.
func parseAnswer(t *testing.T, dialect clientDialect, res httpResult, stream bool) answer {
	t.Helper()
	if stream || strings.Contains(res.ContentType, "text/event-stream") {
		return parseStreamAnswer(t, dialect, res.Body)
	}
	return parseJSONAnswer(t, dialect, res.Body)
}

func parseJSONAnswer(t *testing.T, dialect clientDialect, body []byte) answer {
	t.Helper()
	var out answer
	switch dialect {
	case dialectMessages:
		var doc struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("invalid Messages JSON: %v (%s)", err, truncate(body, 512))
		}
		for _, block := range doc.Content {
			if block.Type == "text" {
				out.text += block.Text
			}
			if block.Type == "thinking" || block.Type == "redacted_thinking" {
				out.hasReasoning = true
			}
		}
		out.hasUsage = len(doc.Usage) > 0 && string(doc.Usage) != "null"
		out.valid = doc.Content != nil
	case dialectResponses:
		var doc struct {
			Object string `json:"object"`
			Output []struct {
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("invalid Responses JSON: %v (%s)", err, truncate(body, 512))
		}
		for _, item := range doc.Output {
			if item.Type == "reasoning" {
				out.hasReasoning = true
			}
			if item.Type != "message" {
				continue
			}
			for _, part := range item.Content {
				if part.Type == "output_text" {
					out.text += part.Text
				}
			}
		}
		out.hasUsage = len(doc.Usage) > 0 && string(doc.Usage) != "null"
		out.valid = doc.Object == "response"
	case dialectGemini:
		var doc struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text    *string `json:"text"`
						Thought *bool   `json:"thought"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata json.RawMessage `json:"usageMetadata"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("invalid Gemini JSON: %v (%s)", err, truncate(body, 512))
		}
		for _, candidate := range doc.Candidates {
			for _, part := range candidate.Content.Parts {
				if part.Text != nil {
					out.text += *part.Text
				}
				if part.Thought != nil && *part.Thought {
					out.hasReasoning = true
				}
			}
		}
		out.hasUsage = len(doc.UsageMetadata) > 0 && string(doc.UsageMetadata) != "null"
		out.valid = len(doc.Candidates) > 0
	case dialectInteractions:
		var doc struct {
			Steps []struct {
				Type    string `json:"type"`
				Content []struct {
					Text *string `json:"text"`
				} `json:"content"`
			} `json:"steps"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("invalid Interactions JSON: %v (%s)", err, truncate(body, 512))
		}
		for _, step := range doc.Steps {
			if step.Type != "model_output" {
				continue
			}
			for _, content := range step.Content {
				if content.Text != nil {
					out.text += *content.Text
				}
			}
		}
		out.hasUsage = len(doc.Usage) > 0 && string(doc.Usage) != "null"
		out.valid = true
	}
	return out
}

func parseStreamAnswer(t *testing.T, dialect clientDialect, body []byte) answer {
	t.Helper()
	var out answer
	out.valid = true
	events := parseSSE(body)
	for _, event := range events {
		data := event.Data
		switch dialect {
		case dialectMessages:
			if event.Event == "message_stop" {
				out.terminals++
			}
			if event.Event == "content_block_delta" {
				var payload struct {
					Delta struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"delta"`
				}
				_ = json.Unmarshal([]byte(data), &payload)
				if payload.Delta.Type == "text_delta" {
					out.text += payload.Delta.Text
				}
				if payload.Delta.Type == "thinking_delta" {
					out.hasReasoning = true
				}
			}
			if event.Event == "error" {
				out.valid = false
			}
		case dialectResponses:
			if event.Event == "response.completed" {
				out.terminals++
			}
			if event.Event == "response.output_item.done" {
				var payload struct {
					Item struct {
						Type string `json:"type"`
					} `json:"item"`
				}
				_ = json.Unmarshal([]byte(data), &payload)
				if payload.Item.Type == "reasoning" {
					out.hasReasoning = true
				}
			}
			if event.Event == "response.output_text.delta" {
				var payload struct {
					Delta string `json:"delta"`
				}
				_ = json.Unmarshal([]byte(data), &payload)
				out.text += payload.Delta
			}
			if event.Event == "error" || event.Event == "response.failed" {
				out.valid = false
			}
		case dialectGemini:
			if data == "" || data == "[DONE]" {
				continue
			}
			var chunk struct {
				Candidates []struct {
					Content struct {
						Parts []struct {
							Text    *string `json:"text"`
							Thought *bool   `json:"thought"`
						} `json:"parts"`
					} `json:"content"`
					FinishReason *string `json:"finishReason"`
				} `json:"candidates"`
				Error json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				t.Fatalf("invalid Gemini stream chunk: %v (%s)", err, data)
			}
			if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
				out.valid = false
			}
			for _, candidate := range chunk.Candidates {
				if candidate.FinishReason != nil && *candidate.FinishReason != "" {
					out.terminals++
				}
				for _, part := range candidate.Content.Parts {
					if part.Text != nil {
						out.text += *part.Text
					}
					if part.Thought != nil && *part.Thought {
						out.hasReasoning = true
					}
				}
			}
		case dialectInteractions:
			var payload struct {
				EventType string `json:"event_type"`
			}
			_ = json.Unmarshal([]byte(data), &payload)
			if payload.EventType == "interaction.completed" {
				out.terminals++
			}
			if payload.EventType == "error" {
				out.valid = false
			}
		}
	}
	return out
}

// parseSSE splits an SSE body into events.
func parseSSE(body []byte) []struct{ Event, Data string } {
	var events []struct{ Event, Data string }
	for block := range strings.SplitSeq(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var event struct{ Event, Data string }
		var data []string
		for line := range strings.SplitSeq(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				event.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		event.Data = strings.Join(data, "\n")
		events = append(events, event)
	}
	return events
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// engineOutcome is the pinned CURRENT behaviour of one case.
type engineOutcome struct {
	status     int
	errorEvent bool
	emptyText  bool
}

// enginePins records cases whose current behaviour differs from the default
// (a 200 answer carrying text). Filled only from observed runs.
var enginePins = map[string]engineOutcome{
	"gemini_to_chat_deepseek/json":         {status: 502},
	"gemini_to_chat_deepseek/stream":       {status: 200, errorEvent: true, emptyText: true},
	"gemini_to_chat_legacy/json":           {status: 502},
	"gemini_to_chat_legacy/stream":         {status: 200, errorEvent: true, emptyText: true},
	"gemini_to_messages_engine/json":       {status: 502},
	"gemini_to_messages_engine/stream":     {status: 200, errorEvent: true, emptyText: true},
	"gemini_to_responses_engine/stream":    {status: 200, errorEvent: true, emptyText: true},
	"interactions_to_chat_deepseek/json":   {status: 502},
	"interactions_to_chat_deepseek/stream": {status: 200, errorEvent: true, emptyText: true},
	"interactions_to_chat_legacy/json":     {status: 502},
	"interactions_to_chat_legacy/stream":   {status: 200, errorEvent: true, emptyText: true},
	"messages_to_responses_engine/stream":  {status: 200, errorEvent: true, emptyText: true},
	// The unsigned thinking block now crosses, so this stream completes with
	// text instead of a dialect error event.
	"responses_to_messages_engine/stream": {status: 200},
}

// expectEngine resolves one case's pin.
func expectEngine(key string) engineOutcome {
	if o, ok := enginePins[key]; ok {
		return o
	}
	return engineOutcome{status: 200}
}

// realEngineCase is one direction to exercise.
type realEngineCase struct {
	name     string
	dialect  clientDialect
	provider string
	model    string
}

var prompt = "In one short sentence, what is the capital of France?"

var realEngineCases = []realEngineCase{
	{name: "messages_to_chat_deepseek", dialect: dialectMessages, provider: "chat-deepseek", model: "model-chat-deepseek"},
	{name: "responses_to_chat_deepseek", dialect: dialectResponses, provider: "chat-deepseek", model: "model-chat-deepseek"},
	{name: "gemini_to_chat_deepseek", dialect: dialectGemini, provider: "chat-deepseek", model: "model-chat-deepseek"},
	{name: "interactions_to_chat_deepseek", dialect: dialectInteractions, provider: "chat-deepseek", model: "model-chat-deepseek"},
	{name: "messages_to_chat_legacy", dialect: dialectMessages, provider: "chat-legacy", model: "model-chat-legacy"},
	{name: "responses_to_chat_legacy", dialect: dialectResponses, provider: "chat-legacy", model: "model-chat-legacy"},
	{name: "gemini_to_chat_legacy", dialect: dialectGemini, provider: "chat-legacy", model: "model-chat-legacy"},
	{name: "interactions_to_chat_legacy", dialect: dialectInteractions, provider: "chat-legacy", model: "model-chat-legacy"},
	{name: "responses_to_messages_engine", dialect: dialectResponses, provider: "messages-engine", model: "model-messages-engine"},
	{name: "gemini_to_messages_engine", dialect: dialectGemini, provider: "messages-engine", model: "model-messages-engine"},
	{name: "messages_to_responses_engine", dialect: dialectMessages, provider: "responses-engine", model: "model-responses-engine"},
	{name: "gemini_to_responses_engine", dialect: dialectGemini, provider: "responses-engine", model: "model-responses-engine"},
}

// TestRealEngineTranscoding drives every listed direction in both modes.
func TestRealEngineTranscoding(t *testing.T) {
	for _, testCase := range realEngineCases {
		for _, stream := range []bool{false, true} {
			t.Run(testCase.name+"/"+streamName(stream), func(t *testing.T) {
				key := testCase.name + "/" + streamName(stream)
				want := expectEngine(key)
				res := postJSON(t, shaperURL+"/"+testCase.provider+requestPath(testCase.dialect, testCase.model, stream),
					requestBody(testCase.dialect, testCase.model, prompt, stream, 256))
				observed := engineOutcome{status: res.Status}
				var got answer
				if res.Status == 200 {
					got = parseAnswer(t, testCase.dialect, res, stream)
					observed.errorEvent = !got.valid
					observed.emptyText = strings.TrimSpace(got.text) == ""
				}
				if observed != want {
					t.Errorf("PIN %s status=%d errorEvent=%v emptyText=%v (pinned %d %v %v; body %s)",
						key, observed.status, observed.errorEvent, observed.emptyText,
						want.status, want.errorEvent, want.emptyText, truncate(res.Body, 600))
					return
				}
				switch key {
				case "messages_to_chat_deepseek/json", "messages_to_chat_legacy/json",
					"messages_to_chat_deepseek/stream", "messages_to_chat_legacy/stream":
					// Qwen3 always reasons in thinking mode; the engine's
					// reasoning must reach the Messages client as a thinking
					// block rather than being merged into visible text.
					if !got.hasReasoning {
						t.Errorf("%s: client answer carried no thinking block: %s", key, truncate(res.Body, 1024))
					}
				}
				if res.Status == 200 && !observed.errorEvent {
					if stream && got.terminals != 1 {
						t.Errorf("stream carried %d terminal events, want exactly 1", got.terminals)
					}
					if !stream && !got.hasUsage {
						t.Errorf("non-streaming answer carried no usage: %s", truncate(res.Body, 1024))
					}
					// Reasoning must never leak into visible text as raw tags.
					if strings.Contains(got.text, "</think>") || strings.Contains(got.text, "<think>") {
						t.Errorf("visible text contains a raw reasoning tag: %q", got.text)
					}
				}
			})
		}
	}
}

// TestRealEngineNativePassthrough exercises llama-server's own /v1/chat/completions,
// /v1/messages, and /v1/responses through native routes.
func TestRealEngineNativePassthrough(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		body := []byte(`{"model":"model-chat-deepseek","max_tokens":256,"temperature":0,"messages":[{"role":"user","content":"` + prompt + `"}]}`)
		res := postJSON(t, shaperURL+"/chat-deepseek/v1/chat/completions", body)
		if want := expectEngine("native_chat"); res.Status != want.status {
			t.Errorf("PIN native_chat status=%d (pinned %d; body %s)", res.Status, want.status, truncate(res.Body, 600))
			return
		}
		var doc struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(res.Body, &doc); err != nil {
			t.Fatalf("invalid chat JSON: %v", err)
		}
		if len(doc.Choices) == 0 || doc.Choices[0].Message.Content == "" {
			t.Errorf("native chat answer carried no content: %s", truncate(res.Body, 1024))
		}
	})
	t.Run("messages", func(t *testing.T) {
		body := []byte(`{"model":"model-messages-engine","max_tokens":256,"messages":[{"role":"user","content":"` + prompt + `"}]}`)
		res := postJSON(t, shaperURL+"/messages-engine/v1/messages", body)
		if want := expectEngine("native_messages"); res.Status != want.status {
			t.Errorf("PIN native_messages status=%d (pinned %d; body %s)", res.Status, want.status, truncate(res.Body, 600))
			return
		}
		if res.Status == 200 {
			if got := parseJSONAnswer(t, dialectMessages, res.Body); !got.valid {
				t.Errorf("native Messages answer is not a valid Messages document: %s", truncate(res.Body, 1024))
			}
		}
	})
	t.Run("responses", func(t *testing.T) {
		body := []byte(`{"model":"model-responses-engine","input":[{"role":"user","content":[{"type":"input_text","text":"` + prompt + `"}]}],"max_output_tokens":256}`)
		res := postJSON(t, shaperURL+"/responses-engine/v1/responses", body)
		if want := expectEngine("native_responses"); res.Status != want.status {
			t.Errorf("PIN native_responses status=%d (pinned %d; body %s)", res.Status, want.status, truncate(res.Body, 600))
			return
		}
		if res.Status == 200 {
			if got := parseJSONAnswer(t, dialectResponses, res.Body); !got.valid {
				t.Errorf("native Responses answer is not a valid Responses document: %s", truncate(res.Body, 1024))
			}
		}
	})
}

// TestRealEngineCancel proves a canceled stream releases its slot.
func TestRealEngineCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialect := dialectMessages
	model := "model-chat-deepseek"
	beforeAborted := abortedRequests(t)
	body := requestBody(dialect, model, "Write a long paragraph about rivers.", true, 2048)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, shaperURL+"/chat-deepseek"+requestPath(dialect, model, true), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	go func() {
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			return
		}
		buf := make([]byte, 256)
		_, _ = resp.Body.Read(buf)
		_ = resp.Body.Close()
	}()
	started := time.Now()
	for activeSessions(t) == 0 {
		if time.Since(started) > 20*time.Second {
			t.Fatalf("the streamed request never became active")
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if activeSessions(t) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shaper_active did not return to 0 after cancel")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := abortedRequests(t); got <= beforeAborted {
		t.Errorf("shaper_aborted_total = %v, want more than %v after a client cancel", got, beforeAborted)
	}
}

// abortedRequests reads the shaper_aborted_total counter.
func abortedRequests(t *testing.T) float64 {
	t.Helper()
	cmd := exec.Command("harnessctl", "scrape", "-url", metricsURL+"/metrics", "-family", "shaper_aborted_total")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("scrape shaper_aborted_total: %v", err)
	}
	var samples []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(out, &samples); err != nil {
		t.Fatalf("decode scrape: %v", err)
	}
	var total float64
	for _, sample := range samples {
		var value float64
		if _, err := fmt.Sscanf(sample.Value, "%g", &value); err != nil {
			t.Fatalf("unparsable aborted sample %q: %v", sample.Value, err)
		}
		total += value
	}
	return total
}

// activeSessions reads the shaper_active gauge.
func activeSessions(t *testing.T) float64 {
	t.Helper()
	cmd := exec.Command("harnessctl", "scrape", "-url", metricsURL+"/metrics", "-family", "shaper_active")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("scrape shaper_active: %v", err)
	}
	var samples []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(out, &samples); err != nil {
		t.Fatalf("decode scrape: %v", err)
	}
	var total float64
	for _, sample := range samples {
		var value float64
		fmt.Sscanf(sample.Value, "%g", &value)
		total += value
	}
	return total
}

func streamName(stream bool) string {
	if stream {
		return "stream"
	}
	return "json"
}
