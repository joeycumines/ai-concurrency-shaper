package geminiinteractions

import "testing"

func TestLifecycleEventsRequireIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"created", `{"event_type":"interaction.created","interaction":{"id":"i","status":"in_progress"}}`, true},
		{"completed", `{"event_type":"interaction.completed","interaction":{"id":"i","status":"completed"}}`, true},
		{"status update", `{"event_type":"interaction.status_update","interaction_id":"i","status":"in_progress"}`, true},
		{"created without id", `{"event_type":"interaction.created","interaction":{"status":"in_progress"}}`, false},
		{"completed without id", `{"event_type":"interaction.completed","interaction":{"status":"completed"}}`, false},
		{"status update without id", `{"event_type":"interaction.status_update","status":"in_progress"}`, false},
		{"created empty id", `{"event_type":"interaction.created","interaction":{"id":"","status":"in_progress"}}`, false},
		{"completed empty id", `{"event_type":"interaction.completed","interaction":{"id":"","status":"completed"}}`, false},
		{"status update empty id", `{"event_type":"interaction.status_update","interaction_id":"","status":"in_progress"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeEvent([]byte(tc.body))
			if (err == nil) != tc.ok {
				t.Fatalf("DecodeEvent(%s) = %v, want success=%v", tc.body, err, tc.ok)
			}
		})
	}
}
