package transcode

import "testing"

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
			if got := string(ScrubNativeReasoning(NativeMessages, []byte(tc.in))); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestScrubNativeEnvelopes(t *testing.T) {
	// Both envelope generations are proxy-owned, so native scrubbing must
	// recognise either without holding a key.
	for _, prefix := range []string{reasoningEnvelopePrefixV1, reasoningEnvelopePrefixV2} {
		env := prefix + "payload"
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
			if got := string(ScrubNativeReasoning(tc.protocol, []byte(tc.in))); got != tc.want {
				t.Errorf("%s\ngot  %s\nwant %s", name, got, tc.want)
			}
		}
	}
}
