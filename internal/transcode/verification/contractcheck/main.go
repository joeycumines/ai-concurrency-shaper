// Command contractcheck compares operator-supplied dialect contract snapshots
// against the Go wire shadows and the committed adjudication table.
//
//	contractcheck [-root dir] [-adjudications file] -contract-dir <dir>
//
// Any snapshot field or union tag absent from the wire shadow and absent from
// the adjudication table fails the run, naming the exact path. Any entry
// adjudicated as "modeled" that is missing from the wire shadow also fails.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type adjudication struct {
	Path        string `json:"path"`
	Disposition string `json:"disposition"` // modeled | capability-gated | loss-keyed | typed-rejected | provider-extension
	Evidence    string `json:"evidence"`
}

var validDispositions = map[string]bool{
	"modeled":            true,
	"capability-gated":   true,
	"loss-keyed":         true,
	"typed-rejected":     true,
	"provider-extension": true,
}

var dialectPackages = map[string]string{
	"gemini":            "internal/transcode/wire/geminigeneratecontent",
	"openairesponses":   "internal/transcode/wire/openairesponses",
	"openaichat":        "internal/transcode/wire/openaichat",
	"anthropicmessages": "internal/transcode/wire/anthropicmessages",
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("contractcheck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root")
	contractDir := flags.String("contract-dir", "", "directory holding operator-supplied contract snapshots")
	adjPath := flags.String("adjudications", "", "path to adjudications.json (defaults to repo table)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *contractDir == "" {
		fmt.Fprintln(stderr, "usage: contractcheck [-root dir] [-adjudications file] -contract-dir <dir>")
		return 2
	}
	if *adjPath == "" {
		*adjPath = filepath.Join(*root, "internal", "transcode", "verification", "contractcheck", "adjudications.json")
	}

	adjs, err := loadAdjudications(*adjPath)
	if err != nil {
		fmt.Fprintf(stderr, "contractcheck: %v\n", err)
		return 2
	}

	shadows := map[string]*shadowSurface{}
	for dialect, pkg := range dialectPackages {
		surf, err := loadShadow(*root, pkg)
		if err != nil {
			fmt.Fprintf(stderr, "contractcheck: %v\n", err)
			return 2
		}
		shadows[dialect] = surf
	}

	snapshots, err := loadSnapshots(*contractDir)
	if err != nil {
		fmt.Fprintf(stderr, "contractcheck: %v\n", err)
		return 2
	}
	if len(snapshots) == 0 {
		fmt.Fprintf(stderr, "contractcheck: no recognised contract snapshots found in %s\n", *contractDir)
		return 2
	}

	failures := check(snapshots, shadows, adjs, stdout)
	for _, f := range failures {
		fmt.Fprintln(stderr, "FAIL:", f)
	}
	if len(failures) > 0 {
		return 1
	}
	return 0
}

func loadAdjudications(path string) (map[string]adjudication, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read adjudications: %w", err)
	}
	var list []adjudication
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse adjudications: %w", err)
	}
	out := map[string]adjudication{}
	for _, a := range list {
		if a.Path == "" || !validDispositions[a.Disposition] || strings.TrimSpace(a.Evidence) == "" {
			return nil, fmt.Errorf("invalid adjudication entry: %+v", a)
		}
		if _, dup := out[a.Path]; dup {
			return nil, fmt.Errorf("duplicate adjudication for %q", a.Path)
		}
		out[a.Path] = a
	}
	return out, nil
}

func loadSnapshots(dir string) ([]snapshotMeta, error) {
	var out []snapshotMeta
	if p := filepath.Join(dir, "gemini-discovery-v1beta.json"); fileExists(p) {
		m, err := loadGeminiDiscovery(p)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if p := filepath.Join(dir, "openai-responses-openapi.json"); fileExists(p) {
		m, err := loadOpenAPISnapshot("openairesponses", p, map[string][]string{
			"CreateResponse": {"Request"},
			"Response":       {"Response"},
		})
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if p := filepath.Join(dir, "openai-chat-openapi.json"); fileExists(p) {
		m, err := loadOpenAPISnapshot("openaichat", p, map[string][]string{
			"CreateChatCompletionRequest":  {"ChatRequest", "Request"},
			"CreateChatCompletionResponse": {"ChatResponse", "Response"},
		})
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if p := filepath.Join(dir, "anthropic-messages.json"); fileExists(p) {
		m, err := loadAnthropicSnapshot(p)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func check(snapshots []snapshotMeta, shadows map[string]*shadowSurface, adjs map[string]adjudication, stdout io.Writer) []string {
	var failures []string
	for _, snap := range snapshots {
		surf := shadows[snap.Dialect]
		modeled, adjudicated, missing := 0, 0, 0
		for _, item := range snap.Items {
			p := item.path()
			inShadow := false
			if item.Kind == "enum" {
				inShadow = surf.consts[item.Field]
			} else if len(item.ShadowType) > 0 {
				inShadow = surf.hasField(item.ShadowType, item.Field)
			} else {
				inShadow = surf.hasAnyField(item.Field)
			}

			if inShadow {
				modeled++
				continue
			}
			adj, ok := adjs[p]
			if !ok {
				missing++
				failures = append(failures, fmt.Sprintf("unadjudicated contract difference: %s", p))
				continue
			}
			if adj.Disposition == "modeled" {
				missing++
				failures = append(failures, fmt.Sprintf("modeled field missing from wire shadow: %s", p))
				continue
			}
			adjudicated++
		}
		fmt.Fprintf(stdout, "snapshot %s version=%s sha256=%s items=%d modeled=%d adjudicated=%d unadjudicated=%d\n",
			snap.Dialect, snap.Version, snap.SHA256[:12], len(snap.Items), modeled, adjudicated, missing)
	}

	// Also verify any "modeled" adjudication whose dialect was checked still exists in the shadow.
	checkedDialects := map[string]bool{}
	for _, s := range snapshots {
		checkedDialects[s.Dialect] = true
	}
	var paths []string
	for p := range adjs {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		a := adjs[p]
		if a.Disposition != "modeled" {
			continue
		}
		dialect, rest, ok := strings.Cut(p, ":")
		if !ok || !checkedDialects[dialect] {
			continue
		}
		_, field, ok := strings.Cut(rest, ".")
		if !ok {
			continue
		}
		if surf := shadows[dialect]; surf != nil && !surf.hasAnyField(field) {
			failures = append(failures, fmt.Sprintf("modeled field deleted from wire shadow: %s", p))
		}
	}
	return failures
}
