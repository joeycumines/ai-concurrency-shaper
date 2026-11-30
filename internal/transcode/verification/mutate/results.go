package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// results is an append-only record of finished verdicts, so an interrupted run
// resumes and an unchanged mutant is not rerun.
type results struct {
	mu    sync.Mutex
	file  *os.File
	known map[string]verdict
}

func openResults(name string) (*results, error) {
	r := &results{known: map[string]verdict{}}
	if name == "" {
		return r, nil
	}
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	r.file = f
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			// A run killed mid-write leaves a partial last line: not a verdict.
			if len(line) > 0 {
				_, err = f.WriteString("\n")
				return r, err
			}
			return r, nil
		}
		if err != nil {
			return nil, err
		}
		var v verdict
		if json.Unmarshal(line, &v) == nil && v.Key != "" {
			r.known[v.Key] = v
		}
	}
}

func (r *results) lookup(key string) (verdict, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.known[key]
	return v, ok
}

// record stores a conclusive verdict. A timeout or an error may be the
// machine's fault, so it is always retried.
func (r *results) record(v verdict) error {
	if v.Status == timedOut || v.Status == broken {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.known[v.Key] = v
	if r.file == nil {
		return nil
	}
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = r.file.Write(append(line, '\n'))
	return err
}

// environmentDigest hashes the toolchain and this command, whose rules decide
// what a verdict means.
func environmentDigest(ctx context.Context, root string) (string, error) {
	env, err := output(ctx, root, "go", "env", "GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "GOEXPERIMENT", "CGO_ENABLED")
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write(env)
	data, err := os.ReadFile(exe)
	if err != nil {
		return "", err
	}
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// sourcesDigest hashes what can change a test package's verdicts: the module
// files in its test dependency closure, test data included. A test that reads
// any other file escapes it.
func sourcesDigest(ctx context.Context, root, pkg string) (string, error) {
	out, err := output(ctx, root, "go", "list", "-deps", "-test", "-f",
		`{{if and .Module .Module.Main}}{{.Dir}}{{end}}`, "./"+pkg)
	if err != nil {
		return "", err
	}
	dirs := strings.Fields(string(out))
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	h := sha256.New()
	for _, name := range []string{"go.mod", "go.sum"} {
		// A module without dependencies has no go.sum.
		if err := hashFile(h, filepath.Join(root, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				if entry.Name() == "testdata" {
					if err := hashTree(h, filepath.Join(dir, "testdata")); err != nil {
						return "", err
					}
				}
				continue
			}
			if err := hashFile(h, filepath.Join(dir, entry.Name())); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashTree(h io.Writer, dir string) error {
	return filepath.WalkDir(dir, func(p string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return hashFile(h, p)
	})
}

func hashFile(h io.Writer, name string) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(h, "%s\x00%d\x00%s", name, len(data), data)
	return err
}
