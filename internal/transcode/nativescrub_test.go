package transcode

import "testing"

func TestScrubNativeThinking(t *testing.T) {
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
			if got := string(ScrubNativeThinking([]byte(tc.in))); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
