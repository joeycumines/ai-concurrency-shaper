// Package preserve implements an independent translation-validation oracle over
// raw source and target JSON payloads. It imports neither internal/transcode
// nor its wire shadows, and has no testing dependency so runtime observe mode
// can import it directly.
package preserve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Dialect names one of the four supported wire formats.
type Dialect string

const (
	DialectMessages  Dialect = "messages"
	DialectResponses Dialect = "responses"
	DialectChat      Dialect = "chat"
	DialectGemini    Dialect = "gemini"
)

// ReportEntry mirrors one loss or note emitted by a converter without importing
// internal/transcode.
type ReportEntry struct {
	Feature string
	Path    string
	Note    bool
}

// ToolChoiceFacts summarizes the tool-calling constraint of a request.
type ToolChoiceFacts struct {
	Mode string // "", "auto", "none", "required", "forced"
	Name string // non-empty when Mode == "forced"
}

// ToolResultFacts summarizes one tool result in a request.
type ToolResultFacts struct {
	CallID  string
	Name    string
	IsError bool
	Text    string
}

// SystemTurnFacts records a system or developer instruction turn.
type SystemTurnFacts struct {
	Text        string
	MidDialog   bool
	DemotedRole bool
}

// RequestFacts is the independent normalized view of a wire request.
type RequestFacts struct {
	Dialect         Dialect
	SystemTurns     []SystemTurnFacts
	UserTexts       []string
	AssistantTexts  []string
	ToolNames       []string
	ToolCallIDs     []string
	ToolCallNames   []string
	ToolResults     []ToolResultFacts
	ToolChoice      ToolChoiceFacts
	StopSequences   []string
	MaxTokens       *int64
	HasThinking     bool
	HasRedacted     bool
	OrderedDialog   []string // "role:text" sequence for sibling-order checks
}

// ResponseFacts is the independent normalized view of a wire response.
type ResponseFacts struct {
	Dialect       Dialect
	Text          string
	Refusal       string
	ToolCallNames []string
	ToolCallIDs   []string
	FinishKind    string // "stop", "length", "tool_calls", "refusal", "other"
	HasThinking   bool
	InputTokens   *int64
	OutputTokens  *int64
}

func decodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func asInt64(v any) *int64 {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return &i
		}
		if f, err := strconv.ParseFloat(n.String(), 64); err == nil {
			i := int64(f)
			return &i
		}
	case float64:
		i := int64(n)
		return &i
	}
	return nil
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

// ParseRequest independently extracts RequestFacts from raw wire JSON.
func ParseRequest(d Dialect, raw []byte) (RequestFacts, error) {
	doc, err := decodeObject(raw)
	if err != nil {
		return RequestFacts{}, fmt.Errorf("parse %s request: %w", d, err)
	}
	f := RequestFacts{Dialect: d}
	switch d {
	case DialectMessages:
		parseMessagesRequest(doc, &f)
	case DialectResponses:
		parseResponsesRequest(doc, &f)
	case DialectChat:
		parseChatRequest(doc, &f)
	case DialectGemini:
		parseGeminiRequest(doc, &f)
	default:
		return RequestFacts{}, fmt.Errorf("unknown dialect %q", d)
	}
	return f, nil
}

func parseMessagesRequest(doc map[string]any, f *RequestFacts) {
	f.MaxTokens = asInt64(doc["max_tokens"])
	for _, s := range asSlice(doc["stop_sequences"]) {
		if str := asString(s); str != "" {
			f.StopSequences = append(f.StopSequences, str)
		}
	}
	switch sys := doc["system"].(type) {
	case string:
		if sys != "" {
			f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: sys})
		}
	case []any:
		for _, item := range sys {
			if m := asMap(item); m != nil && asString(m["text"]) != "" {
				f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: asString(m["text"])})
			}
		}
	}
	for _, t := range asSlice(doc["tools"]) {
		if m := asMap(t); m != nil && asString(m["name"]) != "" {
			f.ToolNames = append(f.ToolNames, asString(m["name"]))
		}
	}
	if tc := asMap(doc["tool_choice"]); tc != nil {
		switch asString(tc["type"]) {
		case "auto":
			f.ToolChoice.Mode = "auto"
		case "none":
			f.ToolChoice.Mode = "none"
		case "any":
			f.ToolChoice.Mode = "required"
		case "tool":
			f.ToolChoice.Mode = "forced"
			f.ToolChoice.Name = asString(tc["name"])
		}
	}
	sawDialog := false
	for _, rawMsg := range asSlice(doc["messages"]) {
		msg := asMap(rawMsg)
		if msg == nil {
			continue
		}
		role := asString(msg["role"])
		if role == "system" {
			text := extractMessagesText(msg["content"])
			if text != "" {
				f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: text, MidDialog: sawDialog})
			}
			continue
		}
		sawDialog = true
		switch c := msg["content"].(type) {
		case string:
			recordDialogText(f, role, c)
		case []any:
			for _, rawBlk := range c {
				blk := asMap(rawBlk)
				if blk == nil {
					continue
				}
				switch asString(blk["type"]) {
				case "text":
					recordDialogText(f, role, asString(blk["text"]))
				case "thinking":
					f.HasThinking = true
				case "redacted_thinking":
					f.HasThinking = true
					f.HasRedacted = true
				case "tool_use":
					f.ToolCallIDs = append(f.ToolCallIDs, asString(blk["id"]))
					f.ToolCallNames = append(f.ToolCallNames, asString(blk["name"]))
				case "tool_result":
					isErr, _ := blk["is_error"].(bool)
					f.ToolResults = append(f.ToolResults, ToolResultFacts{
						CallID:  asString(blk["tool_use_id"]),
						IsError: isErr,
						Text:    extractMessagesText(blk["content"]),
					})
				}
			}
		}
	}
}

func extractMessagesText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m := asMap(item); m != nil && asString(m["type"]) == "text" {
				parts = append(parts, asString(m["text"]))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func parseResponsesRequest(doc map[string]any, f *RequestFacts) {
	f.MaxTokens = asInt64(doc["max_output_tokens"])
	if inst := asString(doc["instructions"]); inst != "" {
		f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: inst})
	}
	for _, t := range asSlice(doc["tools"]) {
		if m := asMap(t); m != nil && asString(m["name"]) != "" {
			f.ToolNames = append(f.ToolNames, asString(m["name"]))
		}
	}
	switch tc := doc["tool_choice"].(type) {
	case string:
		f.ToolChoice.Mode = tc
	case map[string]any:
		if asString(tc["type"]) == "function" && asString(tc["name"]) != "" {
			f.ToolChoice.Mode = "forced"
			f.ToolChoice.Name = asString(tc["name"])
		}
	}
	sawDialog := false
	switch inp := doc["input"].(type) {
	case string:
		recordDialogText(f, "user", inp)
	case []any:
		for _, rawItem := range inp {
			item := asMap(rawItem)
			if item == nil {
				continue
			}
			typ := asString(item["type"])
			role := asString(item["role"])
			switch {
			case typ == "reasoning":
				f.HasThinking = true
			case typ == "function_call":
				sawDialog = true
				f.ToolCallIDs = append(f.ToolCallIDs, asString(item["call_id"]))
				f.ToolCallNames = append(f.ToolCallNames, asString(item["name"]))
			case typ == "function_call_output":
				sawDialog = true
				outText := extractResponsesOutputText(item["output"])
				f.ToolResults = append(f.ToolResults, ToolResultFacts{
					CallID:  asString(item["call_id"]),
					Name:    asString(item["name"]),
					IsError: strings.Contains(outText, "[tool_result_error]"),
					Text:    outText,
				})
			case role == "system" || role == "developer":
				text := extractResponsesContentText(item["content"])
				if text != "" {
					f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: text, MidDialog: sawDialog})
				}
			default:
				sawDialog = true
				text := extractResponsesContentText(item["content"])
				if text != "" {
					recordDialogText(f, role, text)
				}
			}
		}
	}
}

func extractResponsesContentText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m := asMap(item); m != nil {
				if t := asString(m["text"]); t != "" {
					parts = append(parts, t)
				} else if r := asString(m["refusal"]); r != "" {
					parts = append(parts, r)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func extractResponsesOutputText(out any) string {
	switch v := out.(type) {
	case string:
		return v
	case []any:
		return extractResponsesContentText(v)
	}
	return ""
}

func parseChatRequest(doc map[string]any, f *RequestFacts) {
	if mt := asInt64(doc["max_completion_tokens"]); mt != nil {
		f.MaxTokens = mt
	} else {
		f.MaxTokens = asInt64(doc["max_tokens"])
	}
	switch stop := doc["stop"].(type) {
	case string:
		if stop != "" {
			f.StopSequences = append(f.StopSequences, stop)
		}
	case []any:
		for _, s := range stop {
			if str := asString(s); str != "" {
				f.StopSequences = append(f.StopSequences, str)
			}
		}
	}
	for _, t := range asSlice(doc["tools"]) {
		if m := asMap(t); m != nil {
			if fn := asMap(m["function"]); fn != nil && asString(fn["name"]) != "" {
				f.ToolNames = append(f.ToolNames, asString(fn["name"]))
			}
		}
	}
	switch tc := doc["tool_choice"].(type) {
	case string:
		f.ToolChoice.Mode = tc
	case map[string]any:
		if fn := asMap(tc["function"]); fn != nil && asString(fn["name"]) != "" {
			f.ToolChoice.Mode = "forced"
			f.ToolChoice.Name = asString(fn["name"])
		}
	}
	sawDialog := false
	for _, rawMsg := range asSlice(doc["messages"]) {
		msg := asMap(rawMsg)
		if msg == nil {
			continue
		}
		role := asString(msg["role"])
		text := extractMessagesText(msg["content"])
		switch role {
		case "system", "developer":
			if text != "" {
				f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: text, MidDialog: sawDialog})
			}
		case "tool":
			sawDialog = true
			f.ToolResults = append(f.ToolResults, ToolResultFacts{
				CallID:  asString(msg["tool_call_id"]),
				IsError: strings.Contains(text, "[tool_result_error]"),
				Text:    text,
			})
		default:
			sawDialog = true
			if text != "" {
				recordDialogText(f, role, text)
			}
			for _, rawTC := range asSlice(msg["tool_calls"]) {
				if tc := asMap(rawTC); tc != nil {
					f.ToolCallIDs = append(f.ToolCallIDs, asString(tc["id"]))
					if fn := asMap(tc["function"]); fn != nil {
						f.ToolCallNames = append(f.ToolCallNames, asString(fn["name"]))
					}
				}
			}
		}
	}
}

func parseGeminiRequest(doc map[string]any, f *RequestFacts) {
	if gc := asMap(doc["generationConfig"]); gc != nil {
		f.MaxTokens = asInt64(gc["maxOutputTokens"])
		for _, s := range asSlice(gc["stopSequences"]) {
			if str := asString(s); str != "" {
				f.StopSequences = append(f.StopSequences, str)
			}
		}
	}
	if si := asMap(doc["systemInstruction"]); si != nil {
		var parts []string
		for _, p := range asSlice(si["parts"]) {
			if pm := asMap(p); pm != nil && asString(pm["text"]) != "" {
				parts = append(parts, asString(pm["text"]))
			}
		}
		if len(parts) > 0 {
			f.SystemTurns = append(f.SystemTurns, SystemTurnFacts{Text: strings.Join(parts, "\n")})
		}
	}
	for _, t := range asSlice(doc["tools"]) {
		if tm := asMap(t); tm != nil {
			for _, fd := range asSlice(tm["functionDeclarations"]) {
				if fdm := asMap(fd); fdm != nil && asString(fdm["name"]) != "" {
					f.ToolNames = append(f.ToolNames, asString(fdm["name"]))
				}
			}
		}
	}
	if tc := asMap(doc["toolConfig"]); tc != nil {
		if fcc := asMap(tc["functionCallingConfig"]); fcc != nil {
			switch asString(fcc["mode"]) {
			case "AUTO":
				f.ToolChoice.Mode = "auto"
			case "NONE":
				f.ToolChoice.Mode = "none"
			case "ANY":
				allowed := asSlice(fcc["allowedFunctionNames"])
				if len(allowed) == 1 {
					f.ToolChoice.Mode = "forced"
					f.ToolChoice.Name = asString(allowed[0])
				} else {
					f.ToolChoice.Mode = "required"
				}
			}
		}
	}
	for _, rawC := range asSlice(doc["contents"]) {
		c := asMap(rawC)
		if c == nil {
			continue
		}
		role := asString(c["role"])
		if role == "model" {
			role = "assistant"
		}
		for _, rawP := range asSlice(c["parts"]) {
			p := asMap(rawP)
			if p == nil {
				continue
			}
			if thought, _ := p["thought"].(bool); thought {
				f.HasThinking = true
				continue
			}
			if txt := asString(p["text"]); txt != "" {
				recordDialogText(f, role, txt)
			}
			if fc := asMap(p["functionCall"]); fc != nil {
				f.ToolCallIDs = append(f.ToolCallIDs, asString(fc["id"]))
				f.ToolCallNames = append(f.ToolCallNames, asString(fc["name"]))
			}
			if fr := asMap(p["functionResponse"]); fr != nil {
				respObj := asMap(fr["response"])
				isErr := false
				txt := ""
				if respObj != nil {
					if _, hasErr := respObj["error"]; hasErr {
						isErr = true
					}
					b, _ := json.Marshal(respObj)
					txt = string(b)
				}
				f.ToolResults = append(f.ToolResults, ToolResultFacts{
					CallID:  asString(fr["id"]),
					Name:    asString(fr["name"]),
					IsError: isErr,
					Text:    txt,
				})
			}
		}
	}
}

func recordDialogText(f *RequestFacts, role, text string) {
	if text == "" {
		return
	}
	if role == "assistant" {
		f.AssistantTexts = append(f.AssistantTexts, text)
	} else {
		f.UserTexts = append(f.UserTexts, text)
	}
	f.OrderedDialog = append(f.OrderedDialog, role+":"+text)
}

// ParseResponse independently extracts ResponseFacts from raw wire JSON.
func ParseResponse(d Dialect, raw []byte) (ResponseFacts, error) {
	doc, err := decodeObject(raw)
	if err != nil {
		return ResponseFacts{}, fmt.Errorf("parse %s response: %w", d, err)
	}
	f := ResponseFacts{Dialect: d}
	switch d {
	case DialectMessages:
		f.FinishKind = normalizeFinish(asString(doc["stop_reason"]))
		for _, rawBlk := range asSlice(doc["content"]) {
			blk := asMap(rawBlk)
			if blk == nil {
				continue
			}
			switch asString(blk["type"]) {
			case "text":
				f.Text += asString(blk["text"])
			case "thinking", "redacted_thinking":
				f.HasThinking = true
			case "tool_use":
				f.ToolCallIDs = append(f.ToolCallIDs, asString(blk["id"]))
				f.ToolCallNames = append(f.ToolCallNames, asString(blk["name"]))
			}
		}
		if u := asMap(doc["usage"]); u != nil {
			f.InputTokens = asInt64(u["input_tokens"])
			f.OutputTokens = asInt64(u["output_tokens"])
		}
	case DialectChat:
		if choices := asSlice(doc["choices"]); len(choices) > 0 {
			if c0 := asMap(choices[0]); c0 != nil {
				f.FinishKind = normalizeFinish(asString(c0["finish_reason"]))
				if msg := asMap(c0["message"]); msg != nil {
					f.Text = extractMessagesText(msg["content"])
					f.Refusal = asString(msg["refusal"])
					if asString(msg["reasoning_content"]) != "" || asString(msg["reasoning"]) != "" {
						f.HasThinking = true
					}
					for _, rawTC := range asSlice(msg["tool_calls"]) {
						if tc := asMap(rawTC); tc != nil {
							f.ToolCallIDs = append(f.ToolCallIDs, asString(tc["id"]))
							if fn := asMap(tc["function"]); fn != nil {
								f.ToolCallNames = append(f.ToolCallNames, asString(fn["name"]))
							}
						}
					}
				}
			}
		}
		if u := asMap(doc["usage"]); u != nil {
			f.InputTokens = asInt64(u["prompt_tokens"])
			f.OutputTokens = asInt64(u["completion_tokens"])
		}
	case DialectResponses:
		f.FinishKind = normalizeFinish(asString(doc["status"]))
		if inc := asMap(doc["incomplete_details"]); inc != nil {
			f.FinishKind = normalizeFinish(asString(inc["reason"]))
		}
		for _, rawOut := range asSlice(doc["output"]) {
			out := asMap(rawOut)
			if out == nil {
				continue
			}
			switch asString(out["type"]) {
			case "reasoning":
				f.HasThinking = true
			case "function_call":
				f.ToolCallIDs = append(f.ToolCallIDs, asString(out["call_id"]))
				f.ToolCallNames = append(f.ToolCallNames, asString(out["name"]))
			case "message":
				for _, rawP := range asSlice(out["content"]) {
					if p := asMap(rawP); p != nil {
						switch asString(p["type"]) {
						case "output_text", "text":
							f.Text += asString(p["text"])
						case "refusal":
							f.Refusal += asString(p["refusal"])
						}
					}
				}
			}
		}
		if len(f.ToolCallIDs) > 0 && f.FinishKind == "stop" {
			f.FinishKind = "tool_calls"
		}
		if u := asMap(doc["usage"]); u != nil {
			f.InputTokens = asInt64(u["input_tokens"])
			f.OutputTokens = asInt64(u["output_tokens"])
		}
	case DialectGemini:
		if cands := asSlice(doc["candidates"]); len(cands) > 0 {
			if c0 := asMap(cands[0]); c0 != nil {
				f.FinishKind = normalizeFinish(asString(c0["finishReason"]))
				if content := asMap(c0["content"]); content != nil {
					for _, rawP := range asSlice(content["parts"]) {
						if p := asMap(rawP); p != nil {
							if thought, _ := p["thought"].(bool); thought {
								f.HasThinking = true
								continue
							}
							f.Text += asString(p["text"])
							if fc := asMap(p["functionCall"]); fc != nil {
								f.ToolCallIDs = append(f.ToolCallIDs, asString(fc["id"]))
								f.ToolCallNames = append(f.ToolCallNames, asString(fc["name"]))
							}
						}
					}
				}
			}
		}
		if len(f.ToolCallNames) > 0 && f.FinishKind == "stop" {
			f.FinishKind = "tool_calls"
		}
		if u := asMap(doc["usageMetadata"]); u != nil {
			f.InputTokens = asInt64(u["promptTokenCount"])
			f.OutputTokens = asInt64(u["candidatesTokenCount"])
		}
	}
	return f, nil
}

func normalizeFinish(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop", "end_turn", "completed", "stop_sequence":
		return "stop"
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	case "tool_calls", "tool_use":
		return "tool_calls"
	case "content_filter", "refusal", "safety", "recitation":
		return "refusal"
	default:
		return "other"
	}
}

func containsAll(haystack, needles []string) bool {
	for _, n := range needles {
		if !slices.Contains(haystack, n) {
			return false
		}
	}
	return true
}
