package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeNativeResponsesAgentContext(t *testing.T) {
	body := []byte(`{
  "model": "wire-resp",
  "stream": true,
  "input": [
    {"type":"message","id":"msg_1","role":"developer","content":[{"type":"input_text","text":"keep me"}]},
    {"type":"function_call_output","call_id":"call_1","output":"paired"},
    {"type":"function_call_output","id":"fco_1","name":"goal_objective","namespace":"agent","output":"ship it"},
    {"type":"function_call_output","name":"browser_info","output":[{"type":"input_text","text":"tab one"}]},
    {"type":"function_call_output","name":"mixed","output":[{"type":"input_text","text":"left"},{"type":"input_image","image_url":"data:image/png;base64,aW1n","detail":"high"},{"type":"input_text","text":"right"}]},
    {"type":"function_call_output","output":"anonymous"},
    {"type":"function_call_output","name":"null_call","call_id":null,"output":"x"},
    {"type":"function_call_output","name":"extra","call_id":"","output":"y","unknown":true},
    {"type":"function_call_output","name":"empty_call","call_id":"","output":"z"},
    {"type":"function_call_output","name":"object_output","output":{"a":1}},
    {"type":"function_call","name":"unpaired_call","arguments":"{}"}
  ]
}`)
	report := &ConversionReport{}
	out := NormalizeNativeResponsesAgentContext(body, report)

	var doc struct {
		Model string            `json:"model"`
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if doc.Model != "wire-resp" || len(doc.Input) != 11 {
		t.Fatalf("document changed outside rewritten input items: %s", out)
	}
	// Untouched bytes survive exactly (including the whitespace around the
	// input array and every item this rewrite does not own).
	for _, fragment := range []string{
		`"model": "wire-resp"`,
		"\"stream\": true",
		`{"type":"function_call_output","call_id":"call_1","output":"paired"}`,
		`{"type":"function_call_output","output":"anonymous"}`,
		`{"type":"function_call_output","name":"null_call","call_id":null,"output":"x"}`,
		`{"type":"function_call_output","name":"extra","call_id":"","output":"y","unknown":true}`,
		`{"type":"function_call_output","name":"object_output","output":{"a":1}}`,
		`{"type":"function_call","name":"unpaired_call","arguments":"{}"}`} {
		if !strings.Contains(string(out), fragment) {
			t.Errorf("output lost untouched fragment %q:\n%s", fragment, out)
		}
	}

	item := func(index int) map[string]json.RawMessage {
		t.Helper()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(doc.Input[index], &fields); err != nil {
			t.Fatalf("input[%d] is not an object: %v", index, err)
		}
		return fields
	}
	stringField := func(fields map[string]json.RawMessage, key string) string {
		t.Helper()
		var value string
		if err := json.Unmarshal(fields[key], &value); err != nil {
			t.Fatalf("%s is not a string: %v (%s)", key, err, fields[key])
		}
		return value
	}
	contentTexts := func(fields map[string]json.RawMessage) []string {
		t.Helper()
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(fields["content"], &parts); err != nil {
			t.Fatalf("content is not a part list: %v (%s)", err, fields["content"])
		}
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			out = append(out, part.Type+":"+part.Text)
		}
		return out
	}

	goal := item(2)
	if stringField(goal, "type") != "message" || stringField(goal, "role") != "user" {
		t.Fatalf("goal item = %s", doc.Input[2])
	}
	if _, present := goal["id"]; present {
		t.Fatalf("goal message retained the function-output item id: %s", doc.Input[2])
	}
	if got := contentTexts(goal); len(got) != 1 || got[0] != "input_text:<external_goal_objective>ship it</external_goal_objective>" {
		t.Fatalf("goal content = %v", got)
	}

	browser := item(3)
	if got := contentTexts(browser); len(got) != 1 || got[0] != "input_text:<external_browser_info>tab one</external_browser_info>" {
		t.Fatalf("single-part content = %v", got)
	}

	mixed := item(4)
	if got := contentTexts(mixed); len(got) != 5 ||
		got[0] != "input_text:<external_mixed>" ||
		got[1] != "input_text:left" ||
		got[3] != "input_text:right" ||
		got[4] != "input_text:</external_mixed>" {
		t.Fatalf("multi-part content = %v", got)
	}
	if !strings.Contains(string(mixed["content"]), `"type":"input_image"`) {
		t.Fatalf("multi-part content lost image part: %s", mixed["content"])
	}

	if len(report.Losses) != 5 {
		t.Fatalf("report = %+v, want 5 notes", report.Losses)
	}
	if loss := report.Losses[0]; loss.Feature != FeaturePreviousResponseID || loss.Path != "input[].id" || loss.Kind != NoteRecord {
		t.Fatalf("first report entry = %+v, want item-id Note", loss)
	}
	for _, loss := range report.Losses[1:] {
		if loss.Feature != FeatureAgentContextOutput || loss.Kind != NoteRecord {
			t.Fatalf("report entry = %+v, want agent-context Note", loss)
		}
	}
	if got := report.Losses[1].Path; got != "input[2]" {
		t.Fatalf("first agent-context note path = %q, want input[2]", got)
	}
}

func TestNormalizeNativeResponsesAgentContextEdgeShapes(t *testing.T) {
	body := []byte(`{"model":"m","input":[` +
		`{"type":"function_call_output","id":"","name":"goal_objective","namespace":"agent","status":"completed","output":"ship it"},` +
		`{"type":"function_call_output","name":"empty_output","output":[]},` +
		`{"type":"function_call_output","name":"file","output":[{"type":"input_file","file_id":"file_1","detail":"low"}]},` +
		`{"type":"function_call_output","name":"bad_status","status":null,"output":"x"},` +
		`{"type":"function_call_output","name":"bad_namespace","namespace":123,"output":"x"},` +
		`{"type":"function_call_output","name":"output_part","output":[{"type":"output_text","text":"x"}]}` +
		`]}`)
	report := &ConversionReport{}
	out := NormalizeNativeResponsesAgentContext(body, report)
	var doc struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if len(doc.Input) != 6 {
		t.Fatalf("input items = %d, want 6: %s", len(doc.Input), out)
	}
	messageText := func(index int) []string {
		t.Helper()
		var fields struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(doc.Input[index], &fields); err != nil {
			t.Fatalf("input[%d] = %s: %v", index, doc.Input[index], err)
		}
		if fields.Type != "message" || fields.Role != "user" {
			t.Fatalf("input[%d] = %s, want user message", index, doc.Input[index])
		}
		got := make([]string, 0, len(fields.Content))
		for _, part := range fields.Content {
			got = append(got, part.Type+":"+part.Text)
		}
		return got
	}
	if got := messageText(0); len(got) != 1 || got[0] != "input_text:<external_goal_objective>ship it</external_goal_objective>" {
		t.Fatalf("empty-id item content = %v", got)
	}
	if got := messageText(1); len(got) != 2 || got[0] != "input_text:<external_empty_output>" || got[1] != "input_text:</external_empty_output>" {
		t.Fatalf("empty-array item content = %v", got)
	}
	if got := messageText(2); len(got) != 3 ||
		got[0] != "input_text:<external_file>" || got[1] != "input_file:" || got[2] != "input_text:</external_file>" ||
		!strings.Contains(string(doc.Input[2]), `"file_id":"file_1"`) {
		t.Fatalf("file item content = %v (%s)", got, doc.Input[2])
	}
	for _, index := range []int{3, 4, 5} {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(doc.Input[index], &fields)
		var typ string
		_ = json.Unmarshal(fields["type"], &typ)
		if typ != "function_call_output" {
			t.Fatalf("invalid input[%d] was rewritten: %s", index, doc.Input[index])
		}
	}
	if len(report.Losses) != 3 {
		t.Fatalf("report = %+v, want 3 agent-context Notes", report.Losses)
	}
	for _, loss := range report.Losses {
		if loss.Feature != FeatureAgentContextOutput || loss.Kind != NoteRecord {
			t.Fatalf("report entry = %+v, want agent-context Note", loss)
		}
	}
}

func TestNormalizeNativeResponsesAgentContextNoInput(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","input":"plain text"}`,
		`{"model":"m"}`,
		`{"model":"m","input":`,
		`{"model":"m","input":[{"type":"function_call_output"}]}`,
		`{"model":"m","input":[{"type":"function_call_output","name":"n","call_id":"c","output":"ok"}]}`,
	} {
		report := &ConversionReport{}
		out := NormalizeNativeResponsesAgentContext([]byte(body), report)
		if string(out) != body {
			t.Errorf("body changed: %s -> %s", body, out)
		}
		if len(report.Losses) != 0 {
			t.Errorf("report = %+v, want none", report.Losses)
		}
	}
}
