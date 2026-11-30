package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContractCheckDetectsNewSnapshotFieldAndDeletedShadowField(t *testing.T) {
	tmp := t.TempDir()

	// Create a minimal fake repo tree with all four shadow packages.
	for _, pkg := range dialectPackages {
		dir := filepath.Join(tmp, filepath.FromSlash(pkg))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := "package p\ntype Request struct { Model string `json:\"model\"` }\n"
		if err := os.WriteFile(filepath.Join(dir, "types.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	contractDir := filepath.Join(tmp, "contracts")
	if err := os.MkdirAll(contractDir, 0o755); err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(contractDir, "anthropic-messages.json")
	if err := os.WriteFile(snapPath, []byte(`{"version":"2026-10-21","schemas":{"Request":["model","safeguards"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	adjPath := filepath.Join(tmp, "adjudications.json")
	adjJSON := `[
		{"path":"anthropicmessages:Request.model","disposition":"modeled","evidence":"core request model"},
		{"path":"anthropicmessages:Request.safeguards","disposition":"typed-rejected","evidence":"client fallback"}
	]`
	if err := os.WriteFile(adjPath, []byte(adjJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Clean case passes.
	var stdout, stderr bytes.Buffer
	code := run([]string{"-root", tmp, "-contract-dir", contractDir, "-adjudications", adjPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected clean pass, got %d; stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	// 2. Adding a new field to the snapshot fails naming that exact path.
	if err := os.WriteFile(snapPath, []byte(`{"version":"2026-10-21","schemas":{"Request":["model","safeguards","brand_new_field"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"-root", tmp, "-contract-dir", contractDir, "-adjudications", adjPath}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "anthropicmessages:Request.brand_new_field") {
		t.Fatalf("expected failure naming brand_new_field, got code=%d stderr=%s", code, stderr.String())
	}

	// 3. Deleting a modeled field from the wire shadow fails naming that exact path.
	if err := os.WriteFile(snapPath, []byte(`{"version":"2026-10-21","schemas":{"Request":["model","safeguards"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	shadowFile := filepath.Join(tmp, filepath.FromSlash(dialectPackages["anthropicmessages"]), "types.go")
	if err := os.WriteFile(shadowFile, []byte("package p\ntype Request struct {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"-root", tmp, "-contract-dir", contractDir, "-adjudications", adjPath}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "anthropicmessages:Request.model") {
		t.Fatalf("expected failure naming deleted modeled field Request.model, got code=%d stderr=%s", code, stderr.String())
	}
}
