// Manual live-vendor conformance suite. It is opt-in: it runs only when the
// operator supplies live vendor endpoints, keys, and models, and it writes
// redacted captures of every transcoded exchange (native passthrough is not
// captured). It asserts that each live vendor
// accepts every replayed turn, in every client dialect, across a 3-turn tool
// loop with reasoning replay.
package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const shaperURL = "http://shaper:8080"

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	if err := runHarnessctl("wait", "-metrics", "http://shaper:9090/metrics", "-timeout", "60s"); err != nil {
		log.Fatalf("wait for shaper: %v", err)
	}
	code := m.Run()
	if err := redactCaptures("/captures"); err != nil {
		log.Printf("redact captures: %v", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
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

// vendor describes one operator-configured live upstream.
type vendor struct {
	name     string
	provider string
	baseVar  string
	keyVar   string
	modelVar string
}

var vendors = []vendor{
	{name: "anthropic", provider: "live-anthropic", baseVar: "LIVE_ANTHROPIC_BASE_URL", keyVar: "LIVE_ANTHROPIC_KEY", modelVar: "LIVE_ANTHROPIC_MODEL"},
	{name: "openai", provider: "live-openai", baseVar: "LIVE_OPENAI_BASE_URL", keyVar: "LIVE_OPENAI_KEY", modelVar: "LIVE_OPENAI_MODEL"},
	{name: "gemini", provider: "live-gemini", baseVar: "LIVE_GEMINI_BASE_URL", keyVar: "LIVE_GEMINI_KEY", modelVar: "LIVE_GEMINI_MODEL"},
	{name: "chat", provider: "live-chat", baseVar: "LIVE_CHAT_BASE_URL", keyVar: "LIVE_CHAT_KEY", modelVar: "LIVE_CHAT_MODEL"},
}

func (v vendor) configured() bool {
	return os.Getenv(v.baseVar) != "" && os.Getenv(v.keyVar) != "" && os.Getenv(v.modelVar) != ""
}

// clientPath is the client path relative to the provider prefix.
func clientPath(dialect clientDialect, model string) string {
	switch dialect {
	case dialectMessages:
		return "/v1/messages"
	case dialectResponses:
		return "/v1/responses"
	case dialectGemini:
		return "/v1beta/models/" + model + ":generateContent"
	case dialectInteractions:
		return "/v1beta/interactions"
	}
	return "/"
}

const toolName = "get_weather"

func toolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"location": map[string]any{"type": "string", "description": "City name"},
		},
		"required": []string{"location"},
	}
}

// conversation is the client-side history of one vendor direction.
type conversation struct {
	dialect clientDialect
	model   string
	history []json.RawMessage
}

func (c *conversation) appendUser(text string) {
	quoted, _ := json.Marshal(text)
	switch c.dialect {
	case dialectMessages, dialectResponses:
		c.history = append(c.history, json.RawMessage(`{"role":"user","content":`+string(quoted)+`}`))
	case dialectGemini:
		c.history = append(c.history, json.RawMessage(`{"role":"user","parts":[{"text":`+string(quoted)+`}]}`))
	case dialectInteractions:
		c.history = append(c.history, json.RawMessage(`{"type":"user_input","content":[{"type":"text","text":`+string(quoted)+`}]}`))
	}
}

// render builds the next request, recording the prompt in the history.
func (c *conversation) render(prompt string, withTools bool) []byte {
	c.appendUser(prompt)
	history := make([]any, len(c.history))
	for i, item := range c.history {
		history[i] = item
	}
	var body map[string]any
	switch c.dialect {
	case dialectMessages:
		body = map[string]any{"model": c.model, "max_tokens": 256, "messages": history}
		if withTools {
			body["tools"] = []any{map[string]any{"name": toolName, "description": "Get the current weather for a location", "input_schema": toolSchema()}}
		}
	case dialectResponses:
		body = map[string]any{"model": c.model, "max_output_tokens": 256, "input": history}
		if withTools {
			body["tools"] = []any{map[string]any{"type": "function", "name": toolName, "description": "Get the current weather for a location", "parameters": toolSchema()}}
		}
	case dialectGemini:
		body = map[string]any{"contents": history, "generationConfig": map[string]any{"maxOutputTokens": 256}}
		if withTools {
			body["tools"] = []any{map[string]any{"functionDeclarations": []any{map[string]any{"name": toolName, "description": "Get the current weather for a location", "parameters": toolSchema()}}}}
		}
	case dialectInteractions:
		body = map[string]any{"model": c.model, "input": history, "generation_config": map[string]any{"max_output_tokens": 256}}
		if withTools {
			body["tools"] = []any{map[string]any{"type": "function", "name": toolName, "description": "Get the current weather for a location", "parameters": toolSchema()}}
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return encoded
}

// turn is one consumed assistant answer.
type turn struct {
	text      string
	toolCalls []toolCall
	blocks    []json.RawMessage
}

type toolCall struct {
	ID   string
	Name string
}

// consume decodes the assistant answer independently per dialect.
func (c *conversation) consume(body []byte) (turn, error) {
	var out turn
	switch c.dialect {
	case dialectMessages:
		var doc struct {
			Content []json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return out, err
		}
		for _, raw := range doc.Content {
			var probe struct {
				Type string `json:"type"`
				Text string `json:"text"`
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			_ = json.Unmarshal(raw, &probe)
			if probe.Type == "text" {
				out.text += probe.Text
			}
			if probe.Type == "tool_use" {
				out.toolCalls = append(out.toolCalls, toolCall{ID: probe.ID, Name: probe.Name})
			}
			out.blocks = append(out.blocks, raw)
		}
	case dialectResponses:
		var doc struct {
			Output []json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return out, err
		}
		for _, raw := range doc.Output {
			var probe struct {
				Type    string `json:"type"`
				CallID  string `json:"call_id"`
				Name    string `json:"name"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			_ = json.Unmarshal(raw, &probe)
			if probe.Type == "message" {
				for _, content := range probe.Content {
					out.text += content.Text
				}
			}
			if probe.Type == "function_call" {
				out.toolCalls = append(out.toolCalls, toolCall{ID: probe.CallID, Name: probe.Name})
			}
			out.blocks = append(out.blocks, raw)
		}
	case dialectGemini:
		var doc struct {
			Candidates []struct {
				Content struct {
					Parts []json.RawMessage `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return out, err
		}
		if len(doc.Candidates) > 0 {
			for _, raw := range doc.Candidates[0].Content.Parts {
				var probe struct {
					Text         *string `json:"text"`
					FunctionCall *struct {
						Name string `json:"name"`
					} `json:"functionCall"`
				}
				_ = json.Unmarshal(raw, &probe)
				if probe.FunctionCall != nil {
					out.toolCalls = append(out.toolCalls, toolCall{Name: probe.FunctionCall.Name})
				} else if probe.Text != nil {
					out.text += *probe.Text
				}
				out.blocks = append(out.blocks, raw)
			}
		}
	case dialectInteractions:
		var doc struct {
			Steps []json.RawMessage `json:"steps"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return out, err
		}
		for _, raw := range doc.Steps {
			var probe struct {
				Type    string `json:"type"`
				ID      string `json:"id"`
				Name    string `json:"name"`
				Content []struct {
					Text *string `json:"text"`
				} `json:"content"`
			}
			_ = json.Unmarshal(raw, &probe)
			switch probe.Type {
			case "model_output":
				for _, content := range probe.Content {
					if content.Text != nil {
						out.text += *content.Text
					}
				}
			case "function_call":
				out.toolCalls = append(out.toolCalls, toolCall{ID: probe.ID, Name: probe.Name})
			}
			out.blocks = append(out.blocks, raw)
		}
	}
	return out, nil
}

// appendAssistant records the assistant answer in the client history.
func (c *conversation) appendAssistant(t turn) {
	switch c.dialect {
	case dialectMessages:
		content, _ := json.Marshal(blocksToAny(t.blocks))
		c.history = append(c.history, json.RawMessage(`{"role":"assistant","content":`+string(content)+`}`))
	case dialectResponses:
		c.history = append(c.history, t.blocks...)
	case dialectGemini:
		parts, _ := json.Marshal(blocksToAny(t.blocks))
		c.history = append(c.history, json.RawMessage(`{"role":"model","parts":`+string(parts)+`}`))
	case dialectInteractions:
		c.history = append(c.history, t.blocks...)
	}
}

// appendToolResults records tool results for the calls of the last turn.
func (c *conversation) appendToolResults(calls []toolCall, results []string) {
	if len(calls) == 0 {
		return
	}
	switch c.dialect {
	case dialectMessages:
		blocks := make([]any, 0, len(calls))
		for i, call := range calls {
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": call.ID, "content": results[i]})
		}
		content, _ := json.Marshal(blocks)
		c.history = append(c.history, json.RawMessage(`{"role":"user","content":`+string(content)+`}`))
	case dialectResponses:
		for i, call := range calls {
			quoted, _ := json.Marshal(results[i])
			callID, _ := json.Marshal(call.ID)
			c.history = append(c.history, json.RawMessage(`{"type":"function_call_output","call_id":`+string(callID)+`,"output":`+string(quoted)+`}`))
		}
	case dialectGemini:
		parts := make([]any, 0, len(calls))
		for i, call := range calls {
			parts = append(parts, map[string]any{"functionResponse": map[string]any{"name": call.Name, "response": map[string]any{"result": results[i]}}})
		}
		encoded, _ := json.Marshal(parts)
		c.history = append(c.history, json.RawMessage(`{"role":"user","parts":`+string(encoded)+`}`))
	case dialectInteractions:
		for i, call := range calls {
			result, _ := json.Marshal(map[string]any{"result": results[i]})
			callID, _ := json.Marshal(call.ID)
			name, _ := json.Marshal(call.Name)
			c.history = append(c.history, json.RawMessage(`{"type":"function_result","call_id":`+string(callID)+`,"name":`+string(name)+`,"result":`+string(result)+`}`))
		}
	}
}

func blocksToAny(blocks []json.RawMessage) []any {
	out := make([]any, len(blocks))
	for i, block := range blocks {
		out[i] = block
	}
	return out
}

// post sends one request.
func post(url string, body []byte) (int, []byte, error) {
	client := &http.Client{Timeout: 180 * time.Second}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

// TestLiveVendorConformance drives every configured vendor through all four
// client dialects with a 3-turn tool loop and reasoning replay.
func TestLiveVendorConformance(t *testing.T) {
	var configured []vendor
	for _, v := range vendors {
		if v.configured() {
			configured = append(configured, v)
		} else {
			t.Logf("%s: not configured (set %s, %s, %s to include it)", v.name, v.baseVar, v.keyVar, v.modelVar)
		}
	}
	if len(configured) == 0 {
		t.Fatalf("no live vendor is configured: set LIVE_<VENDOR>_BASE_URL, LIVE_<VENDOR>_KEY and LIVE_<VENDOR>_MODEL")
	}
	for _, v := range configured {
		v := v
		t.Run(v.name, func(t *testing.T) {
			for _, dialect := range []clientDialect{dialectMessages, dialectResponses, dialectGemini, dialectInteractions} {
				dialect := dialect
				t.Run(string(dialect), func(t *testing.T) {
					runVendorDirection(t, v, dialect)
				})
			}
		})
	}
}

// runVendorDirection drives one 3-turn exchange and asserts the vendor
// accepts every replayed turn.
func runVendorDirection(t *testing.T, v vendor, dialect clientDialect) {
	conv := &conversation{dialect: dialect, model: "live-" + v.name + "-model"}
	prompts := []string{
		"Use the get_weather tool for Tokyo, then report the result.",
		"What did the tool return?",
		"Summarize in one sentence.",
	}
	for turnIndex, prompt := range prompts {
		body := conv.render(prompt, true)
		status, response, err := post(shaperURL+"/"+v.provider+clientPath(dialect, conv.model), body)
		if err != nil {
			t.Fatalf("turn %d: %v", turnIndex+1, err)
		}
		if status != http.StatusOK {
			t.Fatalf("turn %d: vendor refused the replayed request: status %d body %s", turnIndex+1, status, truncate(response, 1500))
		}
		assertNoReasoningRemoval(t, turnIndex+1, response)
		answer, err := conv.consume(response)
		if err != nil {
			t.Fatalf("turn %d: decode vendor answer: %v", turnIndex+1, err)
		}
		conv.appendAssistant(answer)
		if turnIndex == 0 && len(answer.toolCalls) == 0 {
			t.Fatalf("turn 1 produced no tool call, so the tool loop was never exercised: %s", truncate(response, 1200))
		}
		if len(answer.toolCalls) > 0 {
			results := make([]string, len(answer.toolCalls))
			for i := range results {
				results[i] = `{"temperature":21,"conditions":"sunny"}`
			}
			conv.appendToolResults(answer.toolCalls, results)
		}
	}
}

// assertNoReasoningRemoval fails when the vendor reports that it removed
// replayed reasoning for a reason the proxy did not cause.
func assertNoReasoningRemoval(t *testing.T, turnIndex int, body []byte) {
	t.Helper()
	if !bytes.Contains(body, []byte("input_transformations")) {
		return
	}
	var doc struct {
		InputTransformations []struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"input_transformations"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return
	}
	for _, transformation := range doc.InputTransformations {
		if transformation.Type == "reasoning_removed" {
			t.Errorf("turn %d: vendor removed replayed reasoning: reason=%q (body %s)", turnIndex, transformation.Reason, truncate(body, 1200))
		}
	}
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// redactCaptures rewrites every captured exchange with credentials, org and
// project identifiers, and emails replaced by fixed placeholders, writing
// <vendor>-<scenario>.redacted.json files. Raw captures never leave the
// gitignored directory.
func redactCaptures(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var secrets []string
	for _, name := range []string{"LIVE_ANTHROPIC_KEY", "LIVE_OPENAI_KEY", "LIVE_GEMINI_KEY", "LIVE_CHAT_KEY"} {
		if value := os.Getenv(name); value != "" {
			secrets = append(secrets, value)
		}
	}
	sort.Strings(secrets)
	emailPattern := regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	// The redacted output lives in its own directory: nothing unredacted is
	// ever produced for sharing.
	redactedDir := filepath.Join(dir, "redacted")
	if err := os.MkdirAll(redactedDir, 0o700); err != nil {
		return err
	}
	counterPattern := regexp.MustCompile(`-(\d+)\.redacted\.json$`)
	count := 0
	for _, existing := range mustReadDir(redactedDir) {
		match := counterPattern.FindStringSubmatch(existing)
		if match == nil {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(match[1], "%d", &n); err == nil && n >= count {
			count = n + 1
		}
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".redacted.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return err
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("%s: %w", entry.Name(), err)
		}
		doc = redactValue(doc, secrets, emailPattern)
		encoded, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		vendorName := vendorFromCapture(doc)
		out := filepath.Join(redactedDir, fmt.Sprintf("%s-%03d.redacted.json", vendorName, count))
		if err := os.WriteFile(out, append(encoded, '\n'), 0o644); err != nil {
			return err
		}
		count++
	}
	return nil
}

// vendorFromCapture recovers the vendor name from the model surrogate, which
// survives the router's provider-prefix stripping, and the client path.
func vendorFromCapture(doc any) string {
	text, err := json.Marshal(doc)
	if err != nil {
		return "vendor"
	}
	vendor := "vendor"
	for _, name := range []string{"anthropic", "openai", "gemini", "chat"} {
		if bytes.Contains(text, []byte(`"live-`+name+`-model"`)) || bytes.Contains(text, []byte("/live-"+name+"/")) {
			vendor = name
			break
		}
	}
	scenario := "exchange"
	for _, candidate := range []string{"messages", "responses", "gemini", "interactions", "chat"} {
		if bytes.Contains(text, []byte("/"+candidate)) {
			scenario = candidate
			break
		}
	}
	return vendor + "-" + scenario
}

// redactValue recursively replaces credentials, sensitive header values,
// organization/project identifiers, and emails.
func redactValue(value any, secrets []string, emailPattern *regexp.Regexp) any {
	switch typed := value.(type) {
	case map[string]any:
		// A captured body stored base64 (exactly when it is not valid UTF-8)
		// is decoded, redacted byte-wise, and re-encoded so no secret
		// survives inside it.
		if encoded, ok := typed["base64"].(string); ok {
			if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil {
				for _, secret := range secrets {
					decoded = bytes.ReplaceAll(decoded, []byte(secret), []byte("REDACTED"))
				}
				var nested any = string(decoded)
				nested = redactValue(nested, secrets, emailPattern)
				decoded = []byte(nested.(string))
				typed["base64"] = base64.StdEncoding.EncodeToString(decoded)
			}
		}
		out := make(map[string]any, len(typed))
		for key, member := range typed {
			if sensitiveKey(key) {
				out[key] = "REDACTED"
				continue
			}
			out[key] = redactValue(member, secrets, emailPattern)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, member := range typed {
			out[i] = redactValue(member, secrets, emailPattern)
		}
		return out
	case string:
		for _, secret := range secrets {
			typed = strings.ReplaceAll(typed, secret, "REDACTED")
		}
		typed = emailPattern.ReplaceAllString(typed, "redacted@example.invalid")
		typed = orgIDPattern.ReplaceAllString(typed, "REDACTED")
		return typed
	default:
		return value
	}
}

// orgIDPattern matches organization/project identifiers embedded in text.
var orgIDPattern = regexp.MustCompile(`\b(?:org|proj|project)[-_][A-Za-z0-9]{4,}\b`)

// mustReadDir lists a directory, returning nil when it is absent.
func mustReadDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// sensitiveKey reports header/field names whose values are never shared.
func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	if lower == "token" || strings.HasSuffix(lower, "_token") || strings.HasSuffix(lower, "-token") {
		return true
	}
	for _, needle := range []string{
		"authorization", "api-key", "apikey", "api_key", "x-goog-api-key",
		"secret", "password", "cookie", "organization", "project", "user-agent", "bearer",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
