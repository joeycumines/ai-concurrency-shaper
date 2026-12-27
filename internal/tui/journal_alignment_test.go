package tui

// The Network view is a projection of the journal: every recorded exchange
// appears exactly once, in recording order, on its own row carrying the
// journal entry's method and status.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
)

// TestNetworkViewAlignsWithJournal proves each journal exchange owns one
// rendered row with its own method and status, in recording order.
func TestNetworkViewAlignsWithJournal(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width = 120
	m.height = 40
	m.tab = tabNetwork
	m.journal = journal.New(8, 1024)
	now := time.Now()
	want := []struct{ name, method, status string }{
		{"health", http.MethodGet, "200"},
		{"messages", http.MethodPost, "429"},
		{"responses", http.MethodPost, "500"},
	}
	for i, entry := range want {
		m.journal.Record(&journal.Entry{
			ID:         uint64(i + 1),
			Method:     entry.method,
			URL:        mustParseURL("https://upstream.example/v1/" + entry.name),
			StatusCode: map[string]int{"200": http.StatusOK, "429": http.StatusTooManyRequests, "500": http.StatusInternalServerError}[entry.status],
			Timing: journal.Timing{
				QueueStart: now, QueueEnd: now,
				ResponseHeaders: now.Add(time.Millisecond), ResponseComplete: now.Add(2 * time.Millisecond),
			},
		})
	}
	m.networkFiltered = m.computeVisibleNetworkEntries()

	rendered := stripANSI(m.renderContentWithScrollbar())
	// Rows share one line: each name is followed, within its own fixed-width
	// columns, by its method and status, and the names appear in order.
	position := 0
	for _, expected := range want {
		offset := strings.Index(rendered[position:], expected.name)
		if offset < 0 {
			t.Fatalf("%s is missing after offset %d:\n%s", expected.name, position, rendered)
		}
		start := position + offset
		window := rendered[start:]
		if len(window) > 40 {
			window = window[:40]
		}
		if !strings.Contains(window, expected.method) || !strings.Contains(window, expected.status) {
			t.Fatalf("row for %s does not carry %s %s within its columns: %q",
				expected.name, expected.method, expected.status, window)
		}
		position = start + len(expected.name)
	}
}
