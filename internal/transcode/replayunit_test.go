package transcode

import (
	"strings"
	"testing"
)

func TestReplayAnchorRoundTrip(t *testing.T) {
	zero := 0
	anchor := ReplayAnchor{
		TurnPos:    2,
		CallID:     "call-1",
		FnName:     "lookup",
		MsgOrdinal: &zero,
		HasText:    true,
		PairedItemIDs: []string{
			"msg_1", "fc_1",
		},
		PairedItemTypes: []string{"message", "function_call"},
	}
	raw, err := anchor.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"msg_ordinal":0`) {
		t.Fatalf("ordinal zero was omitted: %s", raw)
	}
	if !strings.Contains(string(raw), `"has_text":true`) {
		t.Fatalf("boolean anchor member was omitted: %s", raw)
	}
	decoded, err := DecodeReplayAnchor(raw)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.TurnPos != 2 || decoded.CallID != "call-1" || decoded.MsgOrdinal == nil || *decoded.MsgOrdinal != 0 ||
		!decoded.HasText || len(decoded.PairedItemIDs) != 2 || decoded.PairedItemIDs[1] != "fc_1" ||
		len(decoded.PairedItemTypes) != 2 || decoded.PairedItemTypes[1] != "function_call" {
		t.Fatalf("round trip = %+v", decoded)
	}

	t.Run("empty anchor encodes to an empty object", func(t *testing.T) {
		raw, err := (ReplayAnchor{}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != `{}` {
			t.Fatalf("empty anchor = %s", raw)
		}
	})

	t.Run("non-canonical bytes are refused", func(t *testing.T) {
		if _, err := DecodeReplayAnchor([]byte(`{"turn_pos":1, "call_id":"x"}`)); err == nil {
			t.Fatal("non-canonical anchor accepted")
		}
		if _, err := DecodeReplayAnchor([]byte(`{"turn_pos":1,"call_id":"x"}`)); err == nil {
			t.Fatal("unsorted anchor accepted")
		}
	})

	t.Run("paired ids without types still decode", func(t *testing.T) {
		decoded, err := DecodeReplayAnchor([]byte(`{"paired_item_ids":["msg_1"]}`))
		if err != nil {
			t.Fatal(err)
		}
		if items := decoded.pairedItems(); len(items) != 1 || items[0] != (pairedItemID{ID: "msg_1"}) {
			t.Fatalf("paired items = %+v, want the id with no type", items)
		}
	})

	t.Run("mismatched paired types are refused", func(t *testing.T) {
		if _, err := DecodeReplayAnchor([]byte(`{"paired_item_ids":["msg_1"],"paired_item_types":["message","function_call"]}`)); err == nil {
			t.Fatal("anchor with more types than ids accepted")
		}
	})

	t.Run("unknown anchor member is refused", func(t *testing.T) {
		if _, err := DecodeReplayAnchor([]byte(`{"bogus":1}`)); err == nil {
			t.Fatal("unknown anchor member accepted")
		}
	})
}

func TestReplayRecordFieldTable(t *testing.T) {
	cases := []struct {
		name    string
		kind    ReplayRecordKind
		fields  ReplayFields
		wantErr bool
	}{
		{"thinking with signature", ReplayAnthropicThinking, ReplayFields{1: []byte("t"), 2: []byte("s")}, false},
		{"thinking without signature (unsigned upstream)", ReplayAnthropicThinking, ReplayFields{1: []byte("t")}, false},
		{"thinking missing text", ReplayAnthropicThinking, ReplayFields{2: []byte("s")}, true},
		{"thinking carrying an undefined field", ReplayAnthropicThinking, ReplayFields{1: []byte("t"), 3: []byte("x")}, true},
		{"reasoning needs both fields", ReplayResponsesReasoning, ReplayFields{1: []byte("{}")}, true},
		{"compaction needs its encrypted content", ReplayResponsesCompaction, ReplayFields{1: []byte("id")}, true},
		{"compaction with only encrypted content", ReplayResponsesCompaction, ReplayFields{2: []byte("enc")}, false},
		{"anthropic compaction may carry nothing", ReplayAnthropicCompaction, ReplayFields{}, false},
		{"unregistered kind", ReplayRecordKind(15), ReplayFields{1: []byte("x")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.kind.validate(tc.fields)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validate(%d, %v) = %v, wantErr %v", tc.kind, tc.fields, err, tc.wantErr)
			}
		})
	}
}
