package tui

// The Network view is a projection of the journal: every recorded exchange
// appears once, in recording order, with the journal's own method and path.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
)

// TestNetworkViewAlignsWithJournal proves the rendered Network rows carry
// exactly the journal's exchanges, in order.
func TestNetworkViewAlignsWithJournal(t *testing.T) {
	m := NewModelForProviders([]ProviderMeta{{Concurrency: 4}})
	m.width = 120
	m.height = 40
	m.tab = tabNetwork
	m.journal = journal.New(8, 1024)
	now := time.Now()
	entries := []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/health", http.StatusOK},
		{http.MethodPost, "/v1/messages", http.StatusTooManyRequests},
		{http.MethodPost, "/v1/responses", http.StatusInternalServerError},
	}
	for i, entry := range entries {
		m.journal.Record(&journal.Entry{
			ID:         uint64(i + 1),
			Method:     entry.method,
			URL:        mustParseURL("https://upstream.example" + entry.path),
			StatusCode: entry.status,
			Timing: journal.Timing{
				QueueStart: now, QueueEnd: now,
				ResponseHeaders: now.Add(time.Millisecond), ResponseComplete: now.Add(2 * time.Millisecond),
			},
		})
	}
	m.networkFiltered = m.computeVisibleNetworkEntries()

	rendered := stripANSI(m.renderContentWithScrollbar())
	// One row per exchange, in order, naming the path's last segment with the
	// journal's method and status.
	last := -1
	for _, want := range []struct{ name, method, status string }{
		{"health", http.MethodGet, "200"},
		{"messages", http.MethodPost, "429"},
		{"responses", http.MethodPost, "500"},
	} {
		position := strings.Index(rendered, want.name)
		if position < 0 || position < last {
			t.Fatalf("journal entry %s %s is missing or out of order in the Network view:\n%s", want.method, want.name, rendered)
		}
		row := rendered[position:]
		if !strings.Contains(row[:min(len(row), 80)], want.method) || !strings.Contains(row[:min(len(row), 80)], want.status) {
			t.Fatalf("row for %s does not carry %s %s:\n%s", want.name, want.method, want.status, row[:min(len(row), 120)])
		}
		last = position
	}
}
