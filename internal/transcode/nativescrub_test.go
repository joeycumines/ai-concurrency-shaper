package transcode

import (
	"encoding/base64"
	"testing"
)

func TestScrubNativeReasoning(t *testing.T) {
	const marker = `{"type":"thinking","thinking":"s","signature":"` + SyntheticThinkingSignature + `"}`
	for name, tc := range map[string]struct{ in, want string }{
		"no marker": {
			`{ "messages" : [ {"role":"user","content":"hi"} ] }`,
			`{ "messages" : [ {"role":"user","content":"hi"} ] }`,
		},
		"every other byte is kept": {
			`{"z":1.50, "messages": [ {"content": [` + marker + `, {"type":"thinking","thinking":"r","signature":"real"},{"type":"tool_use","id":"t","name":"f","input":{"b":"<&>","a":1e2}}] ,"role":"assistant"} ], "a":"<"}`,
			`{"z":1.50, "messages": [ {"content": [{"type":"thinking","thinking":"r","signature":"real"},{"type":"tool_use","id":"t","name":"f","input":{"b":"<&>","a":1e2}}] ,"role":"assistant"} ], "a":"<"}`,
		},
		"layout around a dropped block is kept": {
			"{\"messages\":[\n {\"content\":[\n  1,\n  " + marker + ",\n  2\n ]},\n 3\n]}",
			"{\"messages\":[\n {\"content\":[\n  1,\n  2\n ]},\n 3\n]}",
		},
		"last and repeated blocks": {
			`{"messages":[{"content":[ ` + marker + ` , ` + marker + `, 1 , 2 , ` + marker + ` ]}]}`,
			`{"messages":[{"content":[ 1 , 2 ]}]}`,
		},
		"an escaped spelling": {
			`{"messages":[{"content":[{"type":"thinking","thinking":"s","signature":"shaper\u002dsynth-thinking-1"},1]}]}`,
			`{"messages":[{"content":[1]}]}`,
		},
		"a message left empty is removed": {
			`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[` + marker + `]},{"role":"user","content":"b"}]}`,
			`{"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}]}`,
		},
		"the marker as ordinary text stays": {
			`{"messages":[{"role":"user","content":[{"type":"text","text":"` + SyntheticThinkingSignature + `"}]}]}`,
			`{"messages":[{"role":"user","content":[{"type":"text","text":"` + SyntheticThinkingSignature + `"}]}]}`,
		},
		"an already empty message is the client's": {
			`{"messages":[{"role":"assistant","content":[]},{"role":"assistant","content":[` + marker + `,{"type":"text","text":"x"}]}]}`,
			`{"messages":[{"role":"assistant","content":[]},{"role":"assistant","content":[{"type":"text","text":"x"}]}]}`,
		},
		"another shape is left to the upstream": {
			`{"messages":"` + SyntheticThinkingSignature + `"}`,
			`{"messages":"` + SyntheticThinkingSignature + `"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := string(ScrubNativeReasoning(NativeMessages, []byte(tc.in), nil)); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestScrubNativeEnvelopes(t *testing.T) {
	env := EnvelopeEncodedFamily + "payload"
	for name, tc := range map[string]struct {
		protocol NativeProtocol
		in, want string
	}{
		"messages": {
			NativeMessages,
			`{"messages":[{"content":[{"type":"thinking","thinking":"","signature":"` + env + `"},{"type":"tool_use","input":{"z":1,"a":2}}]}]}`,
			`{"messages":[{"content":[{"type":"tool_use","input":{"z":1,"a":2}}]}]}`,
		},
		"responses": {
			NativeResponses,
			`{"input":[{"type":"reasoning","summary":[],"encrypted_content":"` + env + `"}, {"type":"reasoning","encrypted_content":"real"}]}`,
			`{"input":[{"type":"reasoning","encrypted_content":"real"}]}`,
		},
		"gemini thought": {
			NativeGemini,
			`{"contents":[{"role":"model","parts":[{"thought":true,"text":"","thoughtSignature":"` + env + `"}]},{"role":"user","parts":[{"text":"x"}]}]}`,
			`{"contents":[{"role":"user","parts":[{"text":"x"}]}]}`,
		},
		"gemini call keeps itself": {
			NativeGemini,
			`{"contents":[{"parts":[ { "thoughtSignature" : "` + env + `" , "functionCall":{"args":{"b":1,"a":2}} }, {"functionCall":{},"thoughtSignature":"` + env + `"},{"thoughtSignature":"` + env + `"}]}]}`,
			`{"contents":[{"parts":[ { "functionCall":{"args":{"b":1,"a":2}} }, {"functionCall":{}}]}]}`,
		},
		"compaction keeps its content but loses the proxy signature": {
			NativeMessages,
			`{"messages":[{"content":[{"type":"compaction","content":"summary","encrypted_content":"provider-state","signature":"` + env + `"}]}]}`,
			`{"messages":[{"content":[{"type":"compaction","content":"summary","encrypted_content":"provider-state"}]}]}`,
		},
		"compaction keeps its summary but loses the proxy state": {
			NativeMessages,
			`{"messages":[{"role":"assistant","content":[ {"type":"compaction", "encrypted_content" : "` + env + `", "content":"a <summary>"} ]}]}`,
			`{"messages":[{"role":"assistant","content":[ {"type":"compaction", "content":"a <summary>"} ]}]}`,
		},
		"compaction that is only the proxy state is removed": {
			NativeMessages,
			`{"messages":[{"role":"assistant","content":[{"type":"compaction","content":null,"encrypted_content":"` + env + `"}]},{"role":"user","content":"x"}]}`,
			`{"messages":[{"role":"user","content":"x"}]}`,
		},
		"reasoning nested in a tool result": {
			NativeMessages,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[ {"type":"thinking","thinking":"","signature":"` + env + `"}, {"type":"text","text":"<ok>"} ],"is_error":false}]}]}`,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[ {"type":"text","text":"<ok>"} ],"is_error":false}]}]}`,
		},
		"a tool result left empty still answers its call": {
			NativeMessages,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"redacted_thinking","data":"` + env + `"}]},{"type":"mcp_tool_result","content":[{"type":"thinking","signature":"` + env + `"}],"tool_use_id":"m"}]}]}`,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t"},{"type":"mcp_tool_result","tool_use_id":"m"}]}]}`,
		},
		"another tool result is untouched": {
			NativeMessages,
			`{"messages":[{"content":[{"type":"tool_result","tool_use_id":"t","content":[]},{"type":"tool_result","tool_use_id":"u","content":"` + env + `"}]}]}`,
			`{"messages":[{"content":[{"type":"tool_result","tool_use_id":"t","content":[]},{"type":"tool_result","tool_use_id":"u","content":"` + env + `"}]}]}`,
		},
		"responses opaque state under any item type": {
			NativeResponses,
			`{"input":[{"type":"compaction_summary","encrypted_content":"` + env + `"}, {"encrypted_content":"` + env + `"}, {"type":"context_compaction","encrypted_content":"real"}]}`,
			`{"input":[{"type":"context_compaction","encrypted_content":"real"}]}`,
		},
		"responses conversation items keep themselves": {
			NativeResponses,
			`{"input":[{"type":"message","role":"user","encrypted_content":"` + env + `","content":"a <b>"},{"type":"function_call","call_id":"c","name":"f","arguments":"{}","encrypted_content":"` + env + `"},{"type":"function_call_output","encrypted_content":"` + env + `","call_id":"c","output":"o"}]}`,
			`{"input":[{"type":"message","role":"user","content":"a <b>"},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"o"}]}`,
		},
		"another spelling of a name does not hide one": {
			NativeMessages,
			`{"messages":[{"content":[{"type":"thinking","signature":"` + env + `","Signature":"x"},{"type":"thinking","Type":7,"signature":"` + env + `"},{"type":"redacted_thinking","data":"` + env + `"},1]}]}`,
			`{"messages":[{"content":[1]}]}`,
		},
		"nor does one in responses": {
			NativeResponses,
			`{"input":[{"type":"reasoning","encrypted_content":"` + env + `","ENCRYPTED_CONTENT":"x"},{"type":"compaction","encrypted_content":"` + env + `"},1]}`,
			`{"input":[1]}`,
		},
		"gemini reads two spellings": {
			NativeGemini,
			`{"contents":[{"parts":[{"thought":true,"thought_signature":"` + env + `"},{"text":"a","Thought":"no","thoughtSignature":"` + env + `"}]}]}`,
			`{"contents":[{"parts":[{"text":"a","Thought":"no"}]}]}`,
		},
		"interactions": {
			NativeInteractions,
			`{"input":[{"type":"thought","signature":"` + env + `"}, {"type":"thought","signature":"c2ln"},{"type":"user_input","content":"x"}]}`,
			`{"input":[{"type":"thought","signature":"c2ln"},{"type":"user_input","content":"x"}]}`,
		},
		"chat carries none": {NativeChat, `{"messages":[{"content":"` + env + `"}]}`, `{"messages":[{"content":"` + env + `"}]}`},
	} {
		if got := string(ScrubNativeReasoning(tc.protocol, []byte(tc.in), nil)); got != tc.want {
			t.Errorf("%s\ngot  %s\nwant %s", name, got, tc.want)
		}
	}
}

// TestScrubNativeInteractionsNested proves nested multi-turn content[] steps
// are scrubbed: a thought step is dropped whole, another step keeps its
// identity and loses only the signature, and an emptied turn is dropped.
func TestScrubNativeInteractionsNested(t *testing.T) {
	env := EnvelopeEncodedFamily + "payload"
	for name, tc := range map[string]struct{ in, want string }{
		"nested turn": {
			`{"input":[{"type":"user_input","content":[{"type":"thought","signature":"` + env + `"},{"type":"function_call","id":"c","name":"f","arguments":{},"signature":"` + env + `"}]}]}`,
			`{"input":[{"type":"user_input","content":[{"type":"function_call","id":"c","name":"f","arguments":{}}]}]}`,
		},
		"provider step keeps itself": {
			`{"input":[{"type":"google_search_call","id":"s","signature":"` + env + `"}]}`,
			`{"input":[{"type":"google_search_call","id":"s"}]}`,
		},
		"emptied turn is dropped": {
			`{"input":[{"type":"user_input","content":[{"type":"thought","signature":"` + env + `"}]},{"type":"user_input","content":"x"}]}`,
			`{"input":[{"type":"user_input","content":"x"}]}`,
		},
	} {
		if got := string(ScrubNativeReasoning(NativeInteractions, []byte(tc.in), nil)); got != tc.want {
			t.Errorf("%s\ngot  %s\nwant %s", name, got, tc.want)
		}
	}
}

// TestScrubNativeGeminiCarriers proves a proxy-emitted empty-text carrier is
// dropped while real content survives.
func TestScrubNativeGeminiCarriers(t *testing.T) {
	env := EnvelopeEncodedFamily + "payload"
	in := `{"contents":[{"parts":[` +
		`{"thoughtSignature":"` + env + `","text":""},` +
		`{"thoughtSignature":"` + env + `","thought":false,"text":""},` +
		`{"thoughtSignature":"` + env + `","text":"kept"},` +
		`{"thoughtSignature":"` + env + `","thought":false,"text":"kept"}]}]}`
	want := `{"contents":[{"parts":[{"text":"kept"},{"thought":false,"text":"kept"}]}]}`
	if got := string(ScrubNativeReasoning(NativeGemini, []byte(in), nil)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestScrubNativeReportsKinds proves the closed kind vocabulary is reported
// for each owned value.
func TestScrubNativeReportsKinds(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(katInline)
	if err != nil {
		t.Fatal(err)
	}
	unsupported := append([]byte(nil), raw...)
	unsupported[len(EnvelopeFamily)] = 0x7f
	tokens := map[string]string{
		"synthetic":           SyntheticThinkingSignature,
		"v2":                  katInline,
		"reference":           katRefToken,
		"unsupported_version": base64.StdEncoding.EncodeToString(unsupported),
		"malformed":           EnvelopeEncodedFamily + "payload",
	}
	body := `{"messages":[{"content":[`
	first := true
	for _, token := range tokens {
		if !first {
			body += ","
		}
		first = false
		body += `{"type":"thinking","signature":"` + token + `"}`
	}
	body += `]}]}`
	counts := map[string]int{}
	ScrubNativeReasoning(NativeMessages, []byte(body), func(kind string) { counts[kind]++ })
	for kind := range tokens {
		if counts[kind] != 1 {
			t.Errorf("kind %q reported %d times, want 1 (all: %v)", kind, counts[kind], counts)
		}
	}
}

// TestDropNativeMembersReportsOnlyPresentMembers proves the drop reports the
// names actually removed so callers never note a rewrite that did not happen.
func TestDropNativeMembersReportsOnlyPresentMembers(t *testing.T) {
	body := []byte(`{"model":"m","prompt_cache_key":"cache","keep":true}`)
	out, dropped := DropNativeMembers(body, "prompt_cache_key", "prompt_cache_retention")
	if got, want := string(out), `{"model":"m","keep":true}`; got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
	if len(dropped) != 1 || dropped[0] != "prompt_cache_key" {
		t.Fatalf("dropped = %v, want only prompt_cache_key", dropped)
	}
	unchanged, none := DropNativeMembers(body, "prompt_cache_retention")
	if string(unchanged) != string(body) || len(none) != 0 {
		t.Fatalf("absent member changed the body or reported a drop: %s %v", unchanged, none)
	}
}
