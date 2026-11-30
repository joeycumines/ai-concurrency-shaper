// Command flowreplay reads unredacted -transcode-flowlog-dir records and
// replays them offline through the current build's decoders, renderers, and
// preserve oracle, outputting privacy-safe divergence fingerprints only.
//
//	flowreplay -dir <flowlog-dir>
//
// WARNING: flowlog directories contain unredacted prompts and responses. This
// tool never prints prompt content, tool arguments, headers, or credentials.
package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification/preserve"
)

type flowRecord struct {
	ClientProtocol   string          `json:"client_protocol"`
	UpstreamProtocol string          `json:"upstream_protocol"`
	ClientPath       string          `json:"client_path"`
	UpstreamURL      string          `json:"upstream_url"`
	ClientBody       json.RawMessage `json:"client_body"`
	UpstreamBody     json.RawMessage `json:"upstream_body"`
}

type flowBodyEnvelope struct {
	Text   string `json:"text"`
	Base64 string `json:"base64"`
	Bytes  int    `json:"bytes"`
}

func extractBodyBytes(raw json.RawMessage) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var env flowBodyEnvelope
	if err := json.Unmarshal(raw, &env); err == nil {
		if env.Text != "" {
			return []byte(env.Text)
		}
		if env.Base64 != "" {
			if decoded, derr := base64.StdEncoding.DecodeString(env.Base64); derr == nil {
				return decoded
			}
		}
		if env.Bytes > 0 {
			return nil
		}
	}
	return []byte(trimmed)
}

func inferClientProtocol(rec flowRecord) string {
	if rec.ClientProtocol != "" {
		return rec.ClientProtocol
	}
	p := strings.ToLower(rec.ClientPath)
	switch {
	case strings.Contains(p, "/messages"):
		return string(transcode.ClientMessages)
	case strings.Contains(p, "/responses"):
		return string(transcode.ClientResponses)
	case strings.Contains(p, "generatecontent"):
		return string(transcode.ClientGemini)
	case strings.Contains(p, "/interactions"):
		return string(transcode.ClientGeminiInteractions)
	default:
		return ""
	}
}

func inferUpstreamProtocol(rec flowRecord) string {
	if rec.UpstreamProtocol != "" {
		return rec.UpstreamProtocol
	}
	u := strings.ToLower(rec.UpstreamURL)
	switch {
	case strings.Contains(u, "/chat/completions"):
		return string(transcode.UpstreamChatCompletions)
	case strings.Contains(u, "/responses"):
		return string(transcode.UpstreamResponses)
	case strings.Contains(u, "/messages"):
		return string(transcode.UpstreamMessages)
	case strings.Contains(u, "generatecontent"):
		return string(transcode.UpstreamGemini)
	case strings.Contains(u, "/interactions"):
		return string(transcode.UpstreamGeminiInteractions)
	default:
		return ""
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("flowreplay", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "directory containing JSON flowlog records")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *dir == "" {
		fmt.Fprintln(stderr, "usage: flowreplay -dir <flowlog-dir>")
		return 2
	}
	entries, err := os.ReadDir(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "flowreplay: read dir: %v\n", err)
		return 2
	}

	policy := transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{}}
	for _, k := range transcode.RegisteredLossKeys() {
		policy.Allowed[k] = struct{}{}
	}

	counts := map[string]int{}
	total := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(*dir, entry.Name()))
		if err != nil {
			continue
		}
		var rec flowRecord
		if err := json.Unmarshal(raw, &rec); err != nil || len(rec.ClientBody) == 0 {
			continue
		}
		total++
		fps := replayOne(rec, policy)
		for _, fp := range fps {
			counts[fp]++
		}
	}

	var keys []string
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	fmt.Fprintf(stdout, "replayed=%d distinct_fingerprints=%d\n", total, len(keys))
	for _, k := range keys {
		fmt.Fprintf(stdout, "%6d %s\n", counts[k], k)
	}
	if len(keys) > 0 {
		return 1
	}
	return 0
}

func replayOne(rec flowRecord, policy transcode.LossPolicy) []string {
	clientProto := inferClientProtocol(rec)
	upstreamProto := inferUpstreamProtocol(rec)
	clientBody := extractBodyBytes(rec.ClientBody)
	srcD := preserve.Dialect(clientProto)
	dstD := preserve.Dialect(upstreamProto)
	if dstD == "chat-completions" {
		dstD = preserve.DialectChat
	}

	ctx := &transcode.ExchangeContext{UpstreamModel: "replay-model", LossPolicy: policy}
	caps := transcode.ChatCapabilities{ParallelToolCalls: true, ImageInput: true, StructuredOutputs: true, StopSequences: true}

	var req transcode.CanonicalRequest
	var decReport transcode.ConversionReport
	var err error
	switch transcode.ClientProtocol(clientProto) {
	case transcode.ClientMessages:
		dec, derr := transcode.DecodeMessagesRequest(clientBody, policy)
		req, decReport, err = dec.Request, dec.Report, derr
	case transcode.ClientResponses:
		dec, _, derr := transcode.DecodeResponsesRequest(clientBody, policy)
		req, decReport, err = dec.Request, dec.Report, derr
	case transcode.ClientGemini:
		dec, _, derr := transcode.DecodeGeminiRequest(clientBody, policy, transcode.UpstreamProtocol(upstreamProto))
		req, decReport, err = dec.Request, dec.Report, derr
	default:
		return []string{fmt.Sprintf("decode|%s->%s|unsupported_client", srcD, dstD)}
	}
	if err != nil {
		return []string{fmt.Sprintf("decode|%s->%s|decode_error", srcD, dstD)}
	}

	var dstBody []byte
	var renReport transcode.ConversionReport
	switch transcode.UpstreamProtocol(upstreamProto) {
	case transcode.UpstreamChatCompletions:
		dstBody, renReport, err = transcode.RenderChatRequest(req, ctx, caps)
	case transcode.UpstreamResponses:
		dstBody, renReport, err = transcode.RenderResponsesRequest(req, ctx)
	case transcode.UpstreamMessages:
		dstBody, renReport, err = transcode.RenderMessagesRequest(req, ctx)
	case transcode.UpstreamGemini:
		dstBody, renReport, err = transcode.RenderGeminiRequest(req, ctx)
	default:
		return []string{fmt.Sprintf("render|%s->%s|unsupported_upstream", srcD, dstD)}
	}
	if err != nil {
		return []string{fmt.Sprintf("render|%s->%s|render_error", srcD, dstD)}
	}

	var rep []preserve.ReportEntry
	for _, l := range append(decReport.Losses, renReport.Losses...) {
		rep = append(rep, preserve.ReportEntry{
			Feature: string(l.Feature),
			Path:    l.Path,
			Note:    l.Kind == transcode.NoteRecord,
		})
	}
	findings, err := preserve.CheckRequest(srcD, dstD, clientBody, dstBody, rep)
	if err != nil {
		return []string{fmt.Sprintf("preserve|%s->%s|parse_error", srcD, dstD)}
	}
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Fingerprint("request", srcD, dstD))
	}
	return out
}
