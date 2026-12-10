package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// sample is one parsed Prometheus text-exposition sample.
type sample struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	Value  string            `json:"value"`
}

// runScrape implements the `scrape` subcommand: fetch a metrics endpoint and
// print the samples of one family.
func runScrape(args []string) error {
	fs := newFlagSet("scrape")
	url := fs.String("url", "", "metrics endpoint URL")
	family := fs.String("family", "", "metric family name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *url == "" || *family == "" {
		return fmt.Errorf("-url and -family are required")
	}
	client := &http.Client{}
	resp, err := client.Get(*url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", *url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	var samples []sample
	for _, line := range strings.Split(string(body), "\n") {
		entry, ok := parseExpositionLine(line)
		if !ok {
			continue
		}
		if entry.Name != *family && !strings.HasPrefix(entry.Name, *family+"_") {
			continue
		}
		samples = append(samples, entry)
	}
	writeJSON(os.Stdout, samples)
	return nil
}

// parseExpositionLine parses `name{labels} value` (timestamp ignored).
func parseExpositionLine(line string) (sample, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return sample{}, false
	}
	entry := sample{Labels: map[string]string{}}
	open := strings.IndexByte(line, '{')
	space := strings.IndexAny(line, " \t")
	if open >= 0 && (space < 0 || open < space) {
		entry.Name = line[:open]
		close := strings.LastIndexByte(line, '}')
		if close < open {
			return sample{}, false
		}
		for _, pair := range splitLabelPairs(line[open+1 : close]) {
			key, value, ok := strings.Cut(pair, "=")
			if !ok {
				continue
			}
			unquoted, err := strconv.Unquote(value)
			if err != nil {
				unquoted = strings.Trim(value, `"`)
			}
			entry.Labels[strings.TrimSpace(key)] = unquoted
		}
		rest := strings.Fields(line[close+1:])
		if len(rest) == 0 {
			return sample{}, false
		}
		entry.Value = rest[0]
	} else {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return sample{}, false
		}
		entry.Name = fields[0]
		entry.Value = fields[1]
	}
	if entry.Name == "" {
		return sample{}, false
	}
	return entry, true
}

// splitLabelPairs splits `a="1",b="2"` honoring quoted commas.
func splitLabelPairs(s string) []string {
	var out []string
	inQuote := false
	escaped := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case ',':
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// runPromQL implements the `promql` subcommand.
func runPromQL(args []string) error {
	fs := newFlagSet("promql")
	base := fs.String("url", "", "Prometheus base URL")
	query := fs.String("query", "", "PromQL expression")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" || *query == "" {
		return fmt.Errorf("-url and -query are required")
	}
	client := &http.Client{}
	resp, err := client.Get(strings.TrimRight(*base, "/") + "/api/v1/query?query=" + url.QueryEscape(*query))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var payload struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
		Error  string          `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&payload); err != nil {
		return err
	}
	if payload.Status != "success" {
		return fmt.Errorf("prometheus query failed: %s", payload.Error)
	}
	fmt.Println(string(payload.Data))
	return nil
}
