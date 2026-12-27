package transcode

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// A modelAsk is what a client means to ask. The encoders spell it in each
// client dialect and the readers in modelAskReaders read it as each upstream
// would. Neither shares code with the converters under test.

type modelAsk struct {
	System    string
	Turns     []modelTurn // dialog, oldest first
	Tools     []modelTool
	Choice    string // "", auto, none, required, or a tool's name
	MaxTokens int64
	Temp      float64
	TopP      float64
	Stop      []string
	Schema    string
}

type modelTool struct{ Name, Description, Schema string }

// modelTurn is one unit of dialog.
type modelTurn struct {
	Who   string // user, assistant, call, result
	Text  string // text, arguments or result
	Image string // base64 PNG
	PDF   string // base64 PDF
	ID    string
	Name  string
	Error bool
}

func (d modelDirection) ask(ask modelAsk) (path, body string) {
	path, _ = d.client.request(false)
	encode := map[ClientProtocol]func(modelAsk) obj{
		ClientResponses: responsesAsk, ClientMessages: messagesAsk, ClientGemini: geminiAsk, ClientInteractions: interactionsAsk,
	}[d.client.protocol]
	return path, modelJSON(encode(ask))
}

func responsesAsk(a modelAsk) obj {
	out := obj{"model": "m", "instructions": a.System, "max_output_tokens": a.MaxTokens, "temperature": a.Temp, "top_p": a.TopP, "parallel_tool_calls": true}
	input := arr{}
	for _, t := range a.Turns {
		switch t.Who {
		case "user":
			content := arr{obj{"type": "input_text", "text": t.Text}}
			if t.Image != "" {
				content = append(content, obj{"type": "input_image", "image_url": "data:image/png;base64," + t.Image, "detail": "auto"})
			}
			if t.PDF != "" {
				content = append(content, obj{"type": "input_file", "filename": "a.pdf", "file_data": "data:application/pdf;base64," + t.PDF})
			}
			input = append(input, obj{"role": "user", "content": content})
		case "assistant":
			input = append(input, obj{"role": "assistant", "content": arr{obj{"type": "output_text", "text": t.Text, "annotations": arr{}}}})
		case "call":
			input = append(input, obj{"type": "function_call", "call_id": t.ID, "name": t.Name, "arguments": t.Text})
		case "result":
			input = append(input, obj{"type": "function_call_output", "call_id": t.ID, "output": t.Text})
		}
	}
	out["input"] = input
	if a.Tools != nil {
		tools := arr{}
		for _, t := range a.Tools {
			tools = append(tools, obj{"type": "function", "name": t.Name, "description": t.Description, "strict": false, "parameters": json.RawMessage(t.Schema)})
		}
		out["tools"] = tools
	}
	switch a.Choice {
	case "":
	case "auto", "none", "required":
		out["tool_choice"] = a.Choice
	default:
		out["tool_choice"] = obj{"type": "function", "name": a.Choice}
	}
	if a.Schema != "" {
		out["text"] = obj{"format": obj{"type": "json_schema", "name": "response", "schema": json.RawMessage(a.Schema), "strict": false}}
	}
	return out
}

func messagesAsk(a modelAsk) obj {
	out := obj{"model": "m", "system": a.System, "max_tokens": a.MaxTokens, "temperature": a.Temp, "top_p": a.TopP}
	if a.Stop != nil {
		out["stop_sequences"] = a.Stop
	}
	messages := arr{}
	add := func(role string, block obj) {
		if n := len(messages); n > 0 && str(sub(messages[n-1], "role")) == role {
			last := messages[n-1].(obj)
			last["content"] = append(list(last["content"]), any(block))
			return
		}
		messages = append(messages, obj{"role": role, "content": arr{block}})
	}
	for _, t := range a.Turns {
		switch t.Who {
		case "user":
			add("user", obj{"type": "text", "text": t.Text})
			if t.Image != "" {
				add("user", obj{"type": "image", "source": obj{"type": "base64", "media_type": "image/png", "data": t.Image}})
			}
			if t.PDF != "" {
				add("user", obj{"type": "document", "source": obj{"type": "base64", "media_type": "application/pdf", "data": t.PDF}})
			}
		case "assistant":
			add("assistant", obj{"type": "text", "text": t.Text})
		case "call":
			add("assistant", obj{"type": "tool_use", "id": t.ID, "name": t.Name, "input": json.RawMessage(t.Text)})
		case "result":
			add("user", obj{"type": "tool_result", "tool_use_id": t.ID, "content": t.Text, "is_error": t.Error})
		}
	}
	out["messages"] = messages
	if a.Tools != nil {
		tools := arr{}
		for _, t := range a.Tools {
			tools = append(tools, obj{"name": t.Name, "description": t.Description, "input_schema": json.RawMessage(t.Schema)})
		}
		out["tools"] = tools
	}
	switch a.Choice {
	case "":
	case "auto", "none":
		out["tool_choice"] = obj{"type": a.Choice}
	case "required":
		out["tool_choice"] = obj{"type": "any"}
	default:
		out["tool_choice"] = obj{"type": "tool", "name": a.Choice}
	}
	if a.Schema != "" {
		out["output_config"] = obj{"format": obj{"type": "json_schema", "schema": json.RawMessage(a.Schema)}}
	}
	return out
}

func geminiAsk(a modelAsk) obj {
	config := obj{"maxOutputTokens": a.MaxTokens, "temperature": a.Temp, "topP": a.TopP}
	if a.Stop != nil {
		config["stopSequences"] = a.Stop
	}
	if a.Schema != "" {
		config["responseMimeType"], config["responseJsonSchema"] = "application/json", json.RawMessage(a.Schema)
	}
	out := obj{"generationConfig": config}
	if a.System != "" {
		out["systemInstruction"] = obj{"parts": arr{obj{"text": a.System}}}
	}
	contents := arr{}
	add := func(role string, part obj) {
		if n := len(contents); n > 0 && str(sub(contents[n-1], "role")) == role {
			last := contents[n-1].(obj)
			last["parts"] = append(list(last["parts"]), any(part))
			return
		}
		contents = append(contents, obj{"role": role, "parts": arr{part}})
	}
	for _, t := range a.Turns {
		switch t.Who {
		case "user":
			add("user", obj{"text": t.Text})
			if t.Image != "" {
				add("user", obj{"inlineData": obj{"mimeType": "image/png", "data": t.Image}})
			}
			if t.PDF != "" {
				add("user", obj{"inlineData": obj{"mimeType": "application/pdf", "data": t.PDF}})
			}
		case "assistant":
			add("model", obj{"text": t.Text})
		case "call":
			add("model", obj{"functionCall": obj{"id": t.ID, "name": t.Name, "args": json.RawMessage(t.Text)}})
		case "result":
			key := "output"
			if t.Error {
				key = "error"
			}
			add("user", obj{"functionResponse": obj{"id": t.ID, "name": t.Name, "response": obj{key: t.Text}}})
		}
	}
	out["contents"] = contents
	if a.Tools != nil {
		declarations := arr{}
		for _, t := range a.Tools {
			declarations = append(declarations, obj{"name": t.Name, "description": t.Description, "parametersJsonSchema": json.RawMessage(t.Schema)})
		}
		out["tools"] = arr{obj{"functionDeclarations": declarations}}
	}
	switch a.Choice {
	case "":
	case "auto", "none":
		out["toolConfig"] = obj{"functionCallingConfig": obj{"mode": strings.ToUpper(a.Choice)}}
	case "required":
		out["toolConfig"] = obj{"functionCallingConfig": obj{"mode": "ANY"}}
	default:
		out["toolConfig"] = obj{"functionCallingConfig": obj{"mode": "ANY", "allowedFunctionNames": arr{a.Choice}}}
	}
	return out
}

func interactionsAsk(a modelAsk) obj {
	config := obj{"max_output_tokens": a.MaxTokens, "temperature": a.Temp, "top_p": a.TopP}
	if a.Stop != nil {
		config["stop_sequences"] = a.Stop
	}
	out := obj{"model": "m", "generation_config": config, "store": false}
	if a.System != "" {
		out["system_instruction"] = a.System
	}
	input := arr{}
	for _, t := range a.Turns {
		switch t.Who {
		case "user":
			content := interactionsModelText(t.Text)
			if t.Image != "" {
				content = append(content, obj{"type": "image", "mime_type": "image/png", "data": t.Image})
			}
			if t.PDF != "" {
				content = append(content, obj{"type": "document", "mime_type": "application/pdf", "data": t.PDF})
			}
			input = append(input, obj{"type": "user_input", "content": content})
		case "assistant":
			input = append(input, obj{"type": "model_output", "content": interactionsModelText(t.Text)})
		case "call":
			input = append(input, obj{"type": "function_call", "id": t.ID, "name": t.Name, "arguments": json.RawMessage(t.Text)})
		case "result":
			input = append(input, obj{"type": "function_result", "call_id": t.ID, "name": t.Name, "is_error": t.Error, "result": t.Text})
		}
	}
	out["input"] = input
	if a.Tools != nil {
		tools := arr{}
		for _, t := range a.Tools {
			tools = append(tools, obj{"type": "function", "name": t.Name, "description": t.Description, "parameters": json.RawMessage(t.Schema)})
		}
		out["tools"] = tools
	}
	switch a.Choice {
	case "":
	case "auto", "none":
		config["tool_choice"] = a.Choice
	case "required":
		config["tool_choice"] = "any"
	default:
		config["tool_choice"] = obj{"allowed_tools": obj{"mode": "any", "tools": arr{a.Choice}}}
	}
	if a.Schema != "" {
		out["response_format"] = obj{"type": "text", "mime_type": "application/json", "schema": json.RawMessage(a.Schema)}
	}
	return out
}

func texts(v any, key string) (out []string) {
	if s, ok := v.(string); ok {
		return []string{s}
	}
	for _, p := range list(v) {
		out = append(out, str(sub(p, key)))
	}
	return out
}

func stopList(v any) (out []string) {
	for _, s := range list(v) {
		out = append(out, str(s))
	}
	return out
}

func flt(v any) float64 { f, _ := v.(float64); return f }

func schemaOf(v any) string {
	if v == nil {
		return ""
	}
	return modelJSON(v)
}

// readAsk reads a request as its upstream does.
func readAsk(upstream UpstreamProtocol, body []byte) (a modelAsk, err error) {
	var doc obj
	if err := json.Unmarshal(body, &doc); err != nil {
		return a, err
	}
	named := map[string]string{}
	pdf := func(data string) { a.Turns[len(a.Turns)-1].PDF = data }
	user := func(text, image string) {
		// Text and media of one message are one unit.
		if n := len(a.Turns); n > 0 && a.Turns[n-1].Who == "user" && text == "" && a.Turns[n-1].Image == "" {
			a.Turns[n-1].Image = image
			return
		}
		a.Turns = append(a.Turns, modelTurn{Who: "user", Text: text, Image: image})
	}
	add := func(t modelTurn) {
		if t.Who == "call" {
			named[t.ID] = t.Name
		}
		if t.Who == "result" {
			t.Name = named[t.ID]
		}
		a.Turns = append(a.Turns, t)
	}
	dataURL := func(s string) string { return strings.TrimPrefix(s, "data:image/png;base64,") }
	switch upstream {
	case UpstreamChatCompletions:
		for _, m := range list(doc["messages"]) {
			switch str(sub(m, "role")) {
			case "system", "developer":
				a.System += strings.Join(texts(sub(m, "content"), "text"), "")
			case "user":
				for _, t := range texts(sub(m, "content"), "text") {
					if t != "" {
						user(t, "")
					}
				}
				for _, p := range list(sub(m, "content")) {
					if url := str(sub(p, "image_url", "url")); url != "" {
						user("", dataURL(url))
					}
				}
			case "assistant":
				if text := strings.Join(texts(sub(m, "content"), "text"), ""); text != "" {
					add(modelTurn{Who: "assistant", Text: text})
				}
				for _, c := range list(sub(m, "tool_calls")) {
					add(modelTurn{Who: "call", ID: str(sub(c, "id")), Name: str(sub(c, "function", "name")), Text: str(sub(c, "function", "arguments"))})
				}
			case "tool":
				text := strings.Join(texts(sub(m, "content"), "text"), "")
				text, failed := strings.CutPrefix(text, "[tool_result_error]\n")
				add(modelTurn{Who: "result", ID: str(sub(m, "tool_call_id")), Text: text, Error: failed})
			}
		}
		for _, t := range list(doc["tools"]) {
			f := sub(t, "function")
			a.Tools = append(a.Tools, modelTool{str(sub(f, "name")), str(sub(f, "description")), schemaOf(sub(f, "parameters"))})
		}
		a.Choice = str(doc["tool_choice"]) + str(sub(doc, "tool_choice", "function", "name"))
		a.MaxTokens = num(doc["max_tokens"]) + num(doc["max_completion_tokens"])
		a.Temp, a.TopP, a.Stop = flt(doc["temperature"]), flt(doc["top_p"]), stopList(doc["stop"])
		a.Schema = schemaOf(sub(doc, "response_format", "json_schema", "schema"))
	case UpstreamResponses:
		a.System = str(doc["instructions"])
		for _, item := range list(doc["input"]) {
			switch str(sub(item, "type")) {
			case "function_call":
				add(modelTurn{Who: "call", ID: str(sub(item, "call_id")), Name: str(sub(item, "name")), Text: str(sub(item, "arguments"))})
			case "function_call_output":
				text := strings.Join(texts(sub(item, "output"), "text"), "")
				text, failed := strings.CutPrefix(text, "[tool_result_error]")
				add(modelTurn{Who: "result", ID: str(sub(item, "call_id")), Text: text, Error: failed})
			default:
				for _, p := range list(sub(item, "content")) {
					switch str(sub(item, "role")) {
					case "user":
						if data, ok := strings.CutPrefix(str(sub(p, "file_data")), "data:application/pdf;base64,"); ok {
							pdf(data)
							continue
						}
						user(str(sub(p, "text")), dataURL(str(sub(p, "image_url"))))
					case "assistant":
						add(modelTurn{Who: "assistant", Text: str(sub(p, "text"))})
					default:
						a.System += str(sub(p, "text"))
					}
				}
			}
		}
		for _, t := range list(doc["tools"]) {
			a.Tools = append(a.Tools, modelTool{str(sub(t, "name")), str(sub(t, "description")), schemaOf(sub(t, "parameters"))})
		}
		a.Choice = str(doc["tool_choice"]) + str(sub(doc, "tool_choice", "name"))
		a.MaxTokens, a.Temp, a.TopP = num(doc["max_output_tokens"]), flt(doc["temperature"]), flt(doc["top_p"])
		a.Schema = schemaOf(sub(doc, "text", "format", "schema"))
	case UpstreamMessages:
		a.System = strings.Join(texts(doc["system"], "text"), "")
		for _, m := range list(doc["messages"]) {
			content := list(sub(m, "content"))
			if text, ok := sub(m, "content").(string); ok {
				content = arr{obj{"type": "text", "text": text}}
			}
			for _, b := range content {
				switch str(sub(b, "type")) {
				case "text":
					if str(sub(m, "role")) == "user" {
						user(str(sub(b, "text")), "")
					} else {
						add(modelTurn{Who: "assistant", Text: str(sub(b, "text"))})
					}
				case "document":
					if str(sub(b, "source", "media_type")) == "application/pdf" {
						pdf(str(sub(b, "source", "data")))
					}
				case "image":
					user("", str(sub(b, "source", "data")))
				case "tool_use":
					add(modelTurn{Who: "call", ID: str(sub(b, "id")), Name: str(sub(b, "name")), Text: modelJSON(sub(b, "input"))})
				case "tool_result":
					failed, _ := sub(b, "is_error").(bool)
					add(modelTurn{Who: "result", ID: str(sub(b, "tool_use_id")), Text: strings.Join(texts(sub(b, "content"), "text"), ""), Error: failed})
				}
			}
		}
		for _, t := range list(doc["tools"]) {
			a.Tools = append(a.Tools, modelTool{str(sub(t, "name")), str(sub(t, "description")), schemaOf(sub(t, "input_schema"))})
		}
		switch kind := str(sub(doc, "tool_choice", "type")); kind {
		case "any":
			a.Choice = "required"
		case "tool":
			a.Choice = str(sub(doc, "tool_choice", "name"))
		default:
			a.Choice = kind
		}
		a.MaxTokens, a.Temp, a.TopP = num(doc["max_tokens"]), flt(doc["temperature"]), flt(doc["top_p"])
		a.Stop = stopList(doc["stop_sequences"])
		a.Schema = schemaOf(sub(doc, "output_config", "format", "schema"))
	case UpstreamGemini:
		a.System = strings.Join(texts(sub(doc, "systemInstruction", "parts"), "text"), "")
		for _, c := range list(doc["contents"]) {
			for _, p := range list(sub(c, "parts")) {
				switch {
				case sub(p, "functionCall") != nil:
					call := sub(p, "functionCall")
					add(modelTurn{Who: "call", ID: str(sub(call, "id")), Name: str(sub(call, "name")), Text: modelJSON(sub(call, "args"))})
				case sub(p, "functionResponse") != nil:
					r := sub(p, "functionResponse")
					failed := sub(r, "response", "error") != nil
					add(modelTurn{Who: "result", ID: str(sub(r, "id")), Text: str(sub(r, "response", "output")) + str(sub(r, "response", "error")), Error: failed})
				case str(sub(c, "role")) == "model":
					add(modelTurn{Who: "assistant", Text: str(sub(p, "text"))})
				case str(sub(p, "inlineData", "mimeType")) == "application/pdf":
					pdf(str(sub(p, "inlineData", "data")))
				default:
					user(str(sub(p, "text")), str(sub(p, "inlineData", "data")))
				}
			}
		}
		for _, group := range list(doc["tools"]) {
			for _, t := range list(sub(group, "functionDeclarations")) {
				a.Tools = append(a.Tools, modelTool{str(sub(t, "name")), str(sub(t, "description")), schemaOf(sub(t, "parametersJsonSchema"))})
			}
		}
		config := sub(doc, "toolConfig", "functionCallingConfig")
		a.Choice = strings.ToLower(str(sub(config, "mode")))
		if a.Choice == "any" {
			a.Choice = "required"
		}
		if names := stopList(sub(config, "allowedFunctionNames")); names != nil {
			a.Choice = strings.Join(names, ",")
		}
		generation := sub(doc, "generationConfig")
		a.MaxTokens, a.Temp, a.TopP = num(sub(generation, "maxOutputTokens")), flt(sub(generation, "temperature")), flt(sub(generation, "topP"))
		a.Stop = stopList(sub(generation, "stopSequences"))
		a.Schema = schemaOf(sub(generation, "responseJsonSchema"))
	case UpstreamInteractions:
		a.System = str(doc["system_instruction"])
		for _, s := range list(doc["input"]) {
			switch str(sub(s, "type")) {
			case "user_input":
				for _, c := range list(sub(s, "content")) {
					if str(sub(c, "mime_type")) == "application/pdf" {
						pdf(str(sub(c, "data")))
						continue
					}
					user(str(sub(c, "text")), str(sub(c, "data")))
				}
			case "model_output":
				for _, t := range texts(sub(s, "content"), "text") {
					add(modelTurn{Who: "assistant", Text: t})
				}
			case "function_call":
				add(modelTurn{Who: "call", ID: str(sub(s, "id")), Name: str(sub(s, "name")), Text: modelJSON(sub(s, "arguments"))})
			case "function_result":
				failed, _ := sub(s, "is_error").(bool)
				add(modelTurn{Who: "result", ID: str(sub(s, "call_id")), Text: strings.Join(texts(sub(s, "result"), "text"), ""), Error: failed})
			}
		}
		for _, t := range list(doc["tools"]) {
			a.Tools = append(a.Tools, modelTool{str(sub(t, "name")), str(sub(t, "description")), schemaOf(sub(t, "parameters"))})
		}
		config := sub(doc, "generation_config")
		a.Choice = str(sub(config, "tool_choice"))
		if a.Choice == "any" {
			a.Choice = "required"
		}
		if names := stopList(sub(config, "tool_choice", "allowed_tools", "tools")); names != nil {
			a.Choice = strings.Join(names, ",")
		}
		a.MaxTokens, a.Temp, a.TopP = num(sub(config, "max_output_tokens")), flt(sub(config, "temperature")), flt(sub(config, "top_p"))
		a.Stop = stopList(sub(config, "stop_sequences"))
		a.Schema = schemaOf(sub(doc, "response_format", "schema"))
		if store, _ := doc["store"].(bool); store || doc["store"] == nil {
			return a, fmt.Errorf("the request would be stored")
		}
	}
	return a, nil
}

// askable is what of an ask the client can spell and the upstream can carry;
// the rest is a named loss.
func (d modelDirection) askable(a modelAsk) modelAsk {
	turns := make([]modelTurn, len(a.Turns))
	copy(turns, a.Turns)
	for i := range turns {
		if d.client.protocol == ClientResponses {
			turns[i].Error = false
		}
		if d.upstream.protocol == UpstreamChatCompletions {
			turns[i].PDF = ""
		}
		if turns[i].Who == "call" {
			turns[i].Text = canonicalArgs(turns[i].Text)
		}
	}
	a.Turns = turns
	if d.client.protocol == ClientResponses || d.upstream.protocol == UpstreamResponses {
		a.Stop = nil
	}
	return a
}

// modelAsks varies one thing at a time, and everything at once.
func modelAsks() map[string]modelAsk {
	const schema = `{"properties":{"k":{"type":"string"}},"type":"object"}`
	tools := []modelTool{{"f", "does f <&>", schema}, {"g", "", `{"type":"object"}`}}
	hi := modelTurn{Who: "user", Text: "hi é😀"}
	base := modelAsk{Turns: []modelTurn{hi}, MaxTokens: 64, Temp: 0.25, TopP: 0.5}
	dialog := []modelTurn{
		hi,
		{Who: "assistant", Text: "let me see"},
		{Who: "call", ID: "c1", Name: "f", Text: `{"k":"é\"\\n"}`},
		{Who: "call", ID: "c2", Name: "g", Text: `{}`},
		{Who: "result", ID: "c1", Name: "f", Text: "fine"},
		{Who: "result", ID: "c2", Name: "g", Text: "broken", Error: true},
		{Who: "user", Text: "go on"},
		{Who: "assistant", Text: "done"},
		{Who: "user", Text: "thanks", Image: "iVBORw0KGgo="},
	}
	asks := map[string]modelAsk{"base": base}
	vary := func(name string, edit func(*modelAsk)) {
		a := base
		edit(&a)
		asks[name] = a
	}
	vary("system", func(a *modelAsk) { a.System = "be é" })
	vary("image", func(a *modelAsk) { a.Turns = []modelTurn{{Who: "user", Text: "see", Image: "iVBORw0KGgo="}} })
	vary("document", func(a *modelAsk) { a.Turns = []modelTurn{{Who: "user", Text: "read", PDF: "JVBERi0="}} })
	vary("dialog", func(a *modelAsk) { a.Turns, a.Tools = dialog, tools })
	vary("stop", func(a *modelAsk) { a.Stop = []string{"END", "é"} })
	vary("schema", func(a *modelAsk) { a.Schema = schema })
	for _, choice := range []string{"", "auto", "none", "required", "g"} {
		vary("choice "+choice, func(a *modelAsk) { a.Tools, a.Choice = tools, choice })
	}
	vary("all", func(a *modelAsk) {
		a.System, a.Turns, a.Tools, a.Choice, a.Stop = "be é", dialog, tools, "required", []string{"END"}
	})
	return asks
}

func TestEveryRequestReachesTheUpstreamWhole(t *testing.T) {
	for _, d := range modelDirections() {
		for name, ask := range modelAsks() {
			t.Run(d.name()+"/"+name, func(t *testing.T) {
				path, body := d.ask(ask)
				rec, received := d.envelopeExchange(t, nil, false, path, body, d.upstream.batch(modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("refused: %d %s\n%s", rec.Code, rec.Body, body)
				}
				got, err := readAsk(d.upstream.protocol, received)
				if err != nil {
					t.Fatal(err)
				}
				want := d.askable(ask)
				if got = d.askable(got); !reflect.DeepEqual(got, want) {
					t.Fatalf("upstream read\n%+v\nclient asked\n%+v\nfrom %s\nsent %s", got, want, body, received)
				}
			})
		}
	}
}

// What a direction cannot carry is refused unless its loss is approved.
func TestUncarriedInteractionsMembersAreNamed(t *testing.T) {
	var direction modelDirection
	for _, d := range modelDirections() {
		if d.client.protocol == ClientInteractions && d.upstream.protocol == UpstreamChatCompletions {
			direction = d
		}
	}
	serve := func(extra obj, policy LossPolicy) int {
		request := obj{"model": "m", "input": "hi"}
		maps.Copy(request, extra)
		rec, _ := direction.envelopeExchange(t, nil, false, "/v1beta/interactions", modelJSON(request),
			direction.upstream.batch(modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}),
			func(m *Mapping) { m.LossPolicy = policy })
		return rec.Code
	}
	for name, extra := range map[string]obj{
		"store": {"store": true}, "service_tier": {"service_tier": "flex"}, "safety": {"safety_settings": arr{}},
		"seed": {"generation_config": obj{"seed": 1}}, "thinking": {"generation_config": obj{"thinking_level": "low"}},
		"previous": {"previous_interaction_id": "v1_x"}, "provider tool": {"tools": arr{obj{"type": "google_search"}}},
		"thought":       {"input": arr{obj{"type": "thought", "signature": "c2ln"}, obj{"type": "user_input", "content": interactionsModelText("x")}}},
		"provider step": {"input": arr{obj{"type": "google_search_call", "id": "x"}, obj{"type": "user_input", "content": interactionsModelText("x")}}},
	} {
		if code := serve(extra, allLossesPolicy()); code != http.StatusOK {
			t.Errorf("%s with the loss approved: %d", name, code)
		}
		if code := serve(extra, LossPolicy{}); code != http.StatusBadRequest {
			t.Errorf("%s without the loss approved: %d", name, code)
		}
	}
	for name, extra := range map[string]obj{
		"agent": {"agent": "deep-research"}, "background": {"background": true}, "continuation": {"continuation_token": "x"},
		"cached": {"cached_content": "x"}, "audio": {"response_modalities": arr{"audio"}}, "unknown": {"nope": 1},
		"no input": {"input": nil}, "empty": {"input": arr{}}, "unknown step": {"input": arr{obj{"type": "nope"}}},
		"two media": {"input": obj{"type": "image", "data": "aA==", "uri": "https://x/y"}},
		"several":   {"generation_config": obj{"tool_choice": obj{"allowed_tools": obj{"mode": "any", "tools": arr{"f", "g"}}}}},
	} {
		if code := serve(extra, allLossesPolicy()); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want a refusal", name, code)
		}
	}
	for _, member := range []string{
		"agent", "agent_config", "environment", "webhook_config", "continuation_token", "cached_content", "background", "store",
		"service_tier", "safety_settings", "system_instruction", "previous_interaction_id", "response_format", "response_mime_type",
		"generation_config", "tools", "labels",
	} {
		if code := serve(obj{member: nil}, LossPolicy{}); code != http.StatusOK {
			t.Errorf("%s null: status %d", member, code)
		}
	}
	if code := serve(obj{"generation_config": obj{"tool_choice": nil, "speech_config": nil, "seed": nil}}, LossPolicy{}); code != http.StatusOK {
		t.Errorf("null generation members: status %d", code)
	}
	found := obj{"input": arr{
		obj{"type": "function_call", "id": "c", "name": "f", "arguments": obj{}},
		obj{"type": "function_result", "call_id": "c", "result": arr{obj{"type": "function", "name": "g"}, obj{"type": "text", "text": "x", "annotations": arr{}}}},
	}}
	if code := serve(found, allLossesPolicy()); code != http.StatusOK {
		t.Errorf("a tool definition in a result: status %d", code)
	}
	if code := serve(found, LossPolicy{}); code != http.StatusBadRequest {
		t.Errorf("a tool definition in a result without the loss approved: status %d", code)
	}
	for name, input := range map[string]any{
		"content":  obj{"type": "text", "text": "hi"},
		"contents": arr{obj{"type": "text", "text": "hi"}, obj{"type": "image", "mime_type": "image/png", "data": "iVBORw0KGgo="}},
		"results": arr{
			obj{"type": "function_call", "id": "c", "name": "f", "arguments": obj{}},
			obj{"type": "function_call", "id": "d", "name": "f", "arguments": obj{}},
			obj{"type": "function_result", "call_id": "c", "result": obj{"a": 1}},
			obj{"type": "function_result", "call_id": "d", "result": interactionsModelText("x")},
		},
	} {
		if code := serve(obj{"input": input}, allLossesPolicy()); code != http.StatusOK {
			t.Errorf("%s: status %d", name, code)
		}
	}
}

// Interactions errors reach a client in its own words, and a client of the
// Interactions API reads every other upstream's errors in its.
func TestInteractionsErrors(t *testing.T) {
	serve := func(d modelDirection, reply string) *httptest.ResponseRecorder {
		h := NewTranscodeHandler(HandlerConfig{Mapping: d.mapping(), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
			func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Content-Type": {"application/json"}}, Body: &chunkReader{reply, 1 << 20}}, nil
			}, nil)
		path, body := d.client.request(false)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return rec
	}
	for _, d := range modelDirections() {
		var replies []string
		switch {
		case d.upstream.protocol == UpstreamInteractions:
			replies = []string{`{"error":{"code":"resource_exhausted","message":"slow down"}}`, `{"error":{"code":429,"message":"slow down","status":"RESOURCE_EXHAUSTED"}}`}
		case d.client.protocol == ClientInteractions:
			replies = []string{`{"error":{"message":"slow down","type":"rate_limit_error","code":"resource_exhausted"}}`}
		}
		for _, reply := range replies {
			rec := serve(d, reply)
			var doc obj
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusTooManyRequests || !strings.Contains(str(sub(doc, "error", "message")), "slow down") {
				t.Errorf("%s: %d %s", d.name(), rec.Code, rec.Body)
			}
			if d.client.protocol == ClientInteractions && str(sub(doc, "error", "code")) == "" {
				t.Errorf("%s: error has no code: %s", d.name(), rec.Body)
			}
		}
	}
}

// A follow-up that names a retained interaction is sent whole, and store:false
// retains nothing.
func TestInteractionsContinuity(t *testing.T) {
	for _, d := range modelDirections() {
		if d.client.protocol != ClientInteractions {
			continue
		}
		for _, stream := range []bool{false, true} {
			for _, store := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/stream=%v/store=%v", d.name(), stream, store), func(t *testing.T) {
					r := modelReply{Blocks: modelBlocksOf(modelText, modelCall), Stop: "end"}
					reply, contentType := d.upstream.batch(r), "application/json"
					if stream {
						reply, contentType = strings.Join(d.upstream.stream(r, splitHalves), ""), "text/event-stream"
					}
					var received []byte
					h := NewTranscodeHandler(
						HandlerConfig{
							Mapping: d.mapping(), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
							Continuity: NewContinuityStore(ContinuityConfig{}), ContinuityKey: "k",
						},
						func(r *http.Request) (*http.Response, error) {
							received, _ = io.ReadAll(r.Body)
							return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: &chunkReader{reply, 1 << 20}}, nil
						}, nil)
					serve := func(body obj) string {
						body["generation_config"] = obj{"max_output_tokens": 64}
						rec := httptest.NewRecorder()
						h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1beta/interactions", strings.NewReader(modelJSON(body))))
						if rec.Code != http.StatusOK {
							t.Fatalf("%d %s", rec.Code, rec.Body)
						}
						var doc obj
						if !stream {
							if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
								t.Fatal(err)
							}
							return str(doc["id"])
						}
						events, _ := parseClientSSE(rec.Body.String())
						return str(sub(events[0].doc, "interaction", "id"))
					}
					id := serve(obj{"model": "m", "stream": stream, "input": "first", "store": store})
					call := r.Blocks[1]
					if !store {
						// The result would name a call nobody can resend.
						serve(obj{"model": "m", "stream": stream, "input": "next", "previous_interaction_id": id})
						if strings.Contains(string(received), "first") {
							t.Fatalf("a conversation that must not be stored was: %s", received)
						}
						return
					}
					serve(obj{
						"model": "m", "stream": stream, "previous_interaction_id": id,
						"input": arr{obj{"type": "function_result", "call_id": call.ID, "name": call.Name, "result": "ok"}},
					})
					got, err := readAsk(d.upstream.protocol, received)
					if err != nil {
						t.Fatal(err)
					}
					var who []string
					for _, turn := range got.Turns {
						who = append(who, turn.Who)
					}
					if strings.Join(who, " ") != "user assistant call result" || got.Turns[3].ID != call.ID {
						t.Fatalf("upstream read %+v", got.Turns)
					}
				})
			}
		}
	}
}

// Content that addresses another step than the open one is refused: placing it
// would be a guess.
func TestInteractionsStreamsAddressTheOpenStep(t *testing.T) {
	r := modelReply{Blocks: modelBlocksOf(modelText, modelCall), Stop: "end"}
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for i, event := range d.upstream.stream(r, splitHalves) {
			if !strings.Contains(event, `"index":`) {
				continue
			}
			events := d.upstream.stream(r, splitHalves)
			events[i] = regexp.MustCompile(`"index":\d`).ReplaceAllString(event, `"index":7`)
			rec, outcome := d.exchange(t, true, strings.Join(events, ""), 1<<20)
			if got := d.assemble(rec, true); got.Done || !got.Failed || outcome.LocalFailure {
				t.Errorf("%s: event %d with another index: %+v", d.name(), i, got)
			}
		}
	}
}

// A step that failed is a failure of the interaction, whole or streamed.
func TestFailedInteractionStepsNeverSucceed(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		step := obj{"type": "model_output", "content": interactionsModelText("partial"), "error": obj{"code": 13, "message": "boom"}}
		r := modelReply{Stop: "end"}
		doc := encodeInteraction(r, "completed")
		doc["steps"] = arr{step}
		events := encodeInteractionsStream(r, splitWhole)
		stream := events[0] + namedEvent("step.start", obj{"event_type": "step.start", "index": 0, "step": step}) +
			namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}) + strings.Join(events[2:], "")
		for streamed, reply := range map[bool]string{false: modelJSON(doc), true: stream} {
			rec, outcome := d.exchange(t, streamed, reply, 1<<20)
			if got := d.assemble(rec, streamed); got.Done || !got.Failed || outcome.LocalFailure || !strings.Contains(rec.Body.String(), "boom") {
				t.Errorf("%s stream=%v: %+v %+v\n%s", d.name(), streamed, got, outcome, rec.Body)
			}
		}
		// A null error is none.
		step["error"] = nil
		if rec, _ := d.exchange(t, false, modelJSON(doc), 1<<20); rec.Code != http.StatusOK {
			t.Errorf("%s: a null error: %s", d.name(), rec.Body)
		}
	}
}

// A thought comes back as it was issued, whatever its summary holds, and an
// artifact too large to carry is lost by name.
func TestInteractionsThoughtsAreKeptWhole(t *testing.T) {
	summary := arr{obj{"type": "text", "text": "a"}, obj{"type": "image", "mime_type": "image/png", "data": "iVBORw0KGgo="}, obj{"type": "text", "text": "b"}}
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
		events := encodeInteractionsStream(r, splitWhole)
		var deltas string
		for _, content := range append(append(arr{}, summary...), nil) {
			delta := obj{"type": "thought_summary", "content": content}
			if content == nil {
				delta = obj{"type": "thought_signature", "signature": "c2ln"}
			}
			deltas += namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0, "delta": delta})
		}
		stream := events[0] + namedEvent("step.start", obj{"event_type": "step.start", "index": 0, "step": obj{"type": "thought"}}) + deltas +
			namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}) +
			strings.ReplaceAll(strings.Join(events[2:], ""), `"index":0`, `"index":1`)
		doc := encodeInteraction(r, "completed")
		doc["steps"] = arr{obj{"type": "thought", "signature": "c2ln", "summary": summary}, obj{"type": "model_output", "content": interactionsModelText(r.Blocks[0].Text)}}
		for streamed, reply := range map[bool]string{false: modelJSON(doc), true: stream} {
			path, body := d.client.request(streamed)
			rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), streamed, path, body, reply, nil)
			path, body = d.continuation(d.history(t, rec, streamed), r)
			_, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, encodeInteractionsBatch(r), nil)
			var sent obj
			if err := json.Unmarshal(received, &sent); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, step := range list(sent["input"]) {
				if str(sub(step, "type")) == "thought" {
					got = modelJSON(sub(step, "summary"))
				}
			}
			if got != modelJSON(summary) {
				t.Errorf("%s stream=%v: summary returned as %s", d.name(), streamed, got)
			}
		}
	}
}

func TestOversizedReasoningIsLostByName(t *testing.T) {
	for _, d := range envelopeDirections() {
		r := modelReply{Blocks: modelBlocksOf(modelReasoning, modelText), Stop: "end"}
		// The artifact exceeds its own bound. Permit larger source frames so
		// the loss decision is exercised even when the dialect sends the
		// whole artifact in one event.
		r.Blocks[0].Opaque = strings.Repeat("QUFB", DefaultMaxEnvelopeArtifactBytes/4*6/10)
		r.Blocks[0].Text = strings.Repeat("abcd", DefaultMaxEnvelopeArtifactBytes/4*6/10)
		split := splitHalves
		if d.upstream.protocol == UpstreamGemini {
			// Each Gemini Part owns its signature. Splitting this thought
			// would put only half its text in the signed Part, below the bound.
			split = splitWhole
		}
		limits := BodyLimits{SSELineBytes: 2 << 20, SSEFrameBytes: 2 << 20}
		for streamed, reply := range map[bool]string{false: d.upstream.batch(r), true: strings.Join(d.upstream.stream(r, split), "")} {
			t.Run(fmt.Sprintf("%s/stream=%v", d.name(), streamed), func(t *testing.T) {
				path, body := d.client.request(streamed)
				rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), streamed, path, body, reply, requireReasoningPreservation, limits)
				if got := d.assemble(rec, streamed); got.Done {
					t.Fatal("succeeded without its reasoning")
				}
				named := false
				for _, feature := range reasoningPreservationFeatures {
					named = named || strings.Contains(rec.Body.String(), string(feature))
				}
				if !named {
					t.Fatalf("refused without naming the reasoning loss: %.300s", rec.Body)
				}
				rec, _ = d.envelopeExchange(t, testReasoningCodec(t, "key"), streamed, path, body, reply, nil, limits)
				if got := d.assemble(rec, streamed); !got.Done || len(got.Problems) != 0 {
					t.Errorf("refused although the loss is approved: %.300s", rec.Body)
				}
			})
		}
	}
}

var reasoningPreservationFeatures = []Feature{
	FeatureAuthenticatedThinking, FeatureGeminiResponseThoughtSignature,
	FeatureReasoningSummary, FeatureProviderReasoningText, FeatureGeminiThoughtSignature,
}

func requireReasoningPreservation(m *Mapping) {
	for _, feature := range reasoningPreservationFeatures {
		delete(m.LossPolicy.Allowed, feature)
	}
}

func TestGeminiSignedPartBoundExcludesUnsignedThoughts(t *testing.T) {
	r := modelReply{Blocks: modelBlocksOf(modelReasoning, modelText), Stop: "end"}
	// Combined text and signature exceed the artifact bound, but only the
	// last half of the text belongs to the signed Part. That Part fits both
	// the artifact bound and the default source frame bound.
	r.Blocks[0].Opaque = strings.Repeat("QUFB", DefaultMaxEnvelopeArtifactBytes/4*6/10)
	r.Blocks[0].Text = strings.Repeat("abcd", DefaultMaxEnvelopeArtifactBytes/4*6/10)
	reply := strings.Join(encodeGeminiStream(r, splitHalves), "")
	want := geminiReplayBlocks(t, reply, true, false)
	next := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
	for _, d := range envelopeDirections() {
		if d.upstream.protocol != UpstreamGemini {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			path, body := d.client.request(true)
			rec, _ := d.envelopeExchange(t, testReasoningCodec(t, "key"), true, path, body, reply, requireReasoningPreservation)
			if got := d.assemble(rec, true); !got.Done || len(got.Problems) != 0 {
				t.Fatalf("refused a signed Part within the artifact bound: %.300s", rec.Body)
			}
			path, body = d.continuation(d.history(t, rec, true), r)
			// Readable summaries use the usual replay loss policy; the signed
			// Part itself must survive unchanged in the upstream request.
			rec, received := d.envelopeExchange(t, testReasoningCodec(t, "key"), false, path, body, d.upstream.batch(next), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("continuation refused: %.300s", rec.Body)
			}
			if !sameOpaque(readRequest(t, d.upstream.protocol, received), want) {
				t.Fatal("replay changed or lost the signed Part")
			}
		})
	}
}

// Instructions are scoped to the request that gives them.
func TestInstructionsAreNotInherited(t *testing.T) {
	for _, d := range modelDirections() {
		var next func(string, string) obj
		switch d.client.protocol {
		case ClientResponses:
			next = func(text, previous string) obj {
				out := obj{"model": "m", "input": "hi", "max_output_tokens": 64}
				if text != "" {
					out["instructions"] = text
				}
				if previous != "" {
					out["previous_response_id"] = previous
				}
				return out
			}
		case ClientInteractions:
			next = func(text, previous string) obj {
				out := obj{"model": "m", "input": "hi", "generation_config": obj{"max_output_tokens": 64}}
				if text != "" {
					out["system_instruction"] = text
				}
				if previous != "" {
					out["previous_interaction_id"] = previous
				}
				return out
			}
		default:
			continue
		}
		var received []byte
		h := NewTranscodeHandler(
			HandlerConfig{
				Mapping: d.mapping(), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
				Continuity: NewContinuityStore(ContinuityConfig{}), ContinuityKey: "k",
			},
			func(r *http.Request) (*http.Response, error) {
				received, _ = io.ReadAll(r.Body)
				reply := d.upstream.batch(modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"})
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: &chunkReader{reply, 1 << 20}}, nil
			}, nil)
		id := ""
		for _, turn := range []struct{ instructions, want string }{{"BE A", "BE A"}, {"BE B", "BE B"}, {"", ""}} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, d.client.path, strings.NewReader(modelJSON(next(turn.instructions, id)))))
			var doc obj
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", d.name(), rec.Code, rec.Body)
			}
			id = str(doc["id"])
			if got, err := readAsk(d.upstream.protocol, received); err != nil || got.System != turn.want {
				t.Errorf("%s: upstream read %q (%v), want %q", d.name(), got.System, err, turn.want)
			}
		}
	}
}
