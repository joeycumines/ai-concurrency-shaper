package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// schemata is every dispatchable mutant compiled into one test binary per
// package.
type schemata struct {
	root     string
	dir      string // working directory for generated files and binaries
	module   string
	overlay  string
	mutants  []*mutant
	reachIDs map[string]int
	binaries map[string]string // test package -> binary
	rejected []rejection
}

type rejection struct {
	m      *mutant
	reason string
}

var compileError = regexp.MustCompile(`(?m)^(.+?\.go):(\d+):\d+: (.*)$`)

// buildSchemata compiles the test binaries, dropping mutants the compiler
// rejects. A dropped mutant is reported, never counted as caught.
func buildSchemata(ctx context.Context, root, dir string, mutants []*mutant, testPkgs []string) (*schemata, error) {
	module, err := output(ctx, root, "go", "list", "-m")
	if err != nil {
		return nil, err
	}
	s := &schemata{
		root: root, dir: dir, module: strings.TrimSpace(string(module)), mutants: mutants,
		reachIDs: map[string]int{}, binaries: map[string]string{},
	}
	for _, m := range mutants {
		if _, ok := s.reachIDs[reachKey(m)]; !ok {
			s.reachIDs[reachKey(m)] = len(s.reachIDs)
		}
	}
	const maxRounds = 12
	for range maxRounds {
		owners, err := s.writeOverlay()
		if err != nil {
			return nil, err
		}
		clean := true
		for _, pkg := range testPkgs {
			bin := filepath.Join(dir, strings.ReplaceAll(pkg, "/", "_")+".test")
			out, err := s.compile(ctx, pkg, bin)
			if err == nil {
				s.binaries[pkg] = bin
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			clean = false
			dropped, dropErr := s.drop(out, owners)
			if dropErr != nil {
				return nil, dropErr
			}
			if dropped == 0 {
				return nil, fmt.Errorf("compile %s: %w\n%s", pkg, err, out)
			}
			break
		}
		if clean {
			return s, nil
		}
	}
	return nil, errors.New("mutants still do not compile after repeated removal")
}

func (s *schemata) compile(ctx context.Context, pkg, bin string) (string, error) {
	// -e reports every error of a package instead of the first ten.
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-vet=off", "-gcflags="+s.module+"/...=-e", "-overlay", s.overlay, "-o", bin, "./"+pkg)
	cmd.Dir = s.root
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// drop removes the mutants owning the reported error lines.
func (s *schemata) drop(out string, owners map[string][]lineOwner) (int, error) {
	dropped := 0
	for _, match := range compileError.FindAllStringSubmatch(out, -1) {
		line, err := strconv.Atoi(match[2])
		if err != nil {
			return 0, err
		}
		file := match[1]
		if !filepath.IsAbs(file) {
			file = filepath.Join(s.root, file)
		}
		for _, owner := range owners[file] {
			if line >= owner.first && line <= owner.last && owner.m.compile {
				owner.m.compile = false
				s.rejected = append(s.rejected, rejection{owner.m, match[3]})
				dropped++
			}
		}
	}
	return dropped, nil
}

func (s *schemata) writeOverlay() (map[string][]lineOwner, error) {
	byFile := map[string][]*mutant{}
	packages := map[string]string{}
	for _, m := range s.mutants {
		// Every mutated package gets a selector, even with nothing to select:
		// its flags are part of the test binary's command line.
		if _, ok := packages[path.Dir(m.file)]; !ok {
			parsed, err := parseFile(m.mutated)
			if err != nil {
				return nil, err
			}
			packages[path.Dir(m.file)] = parsed.file.Name.Name
		}
		if m.compile && m.fn != "" {
			byFile[m.file] = append(byFile[m.file], m)
		}
	}
	replace := map[string]string{}
	owners := map[string][]lineOwner{}
	for file, group := range byFile {
		abs := filepath.Join(s.root, filepath.FromSlash(file))
		src, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		out, lines, err := schemataFile(src, group, s.reachIDs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		generated := filepath.Join(s.dir, strings.ReplaceAll(file, "/", "_"))
		if err := os.WriteFile(generated, out, 0o600); err != nil {
			return nil, err
		}
		replace[abs] = generated
		// The compiler names an overlaid file by either path.
		owners[abs], owners[generated] = lines, lines
	}
	for pkg, name := range packages {
		generated := filepath.Join(s.dir, strings.ReplaceAll(pkg, "/", "_")+"_"+selectorFile)
		if err := os.WriteFile(generated, []byte(selectorSource(name, len(s.reachIDs))), 0o600); err != nil {
			return nil, err
		}
		replace[filepath.Join(s.root, filepath.FromSlash(pkg), selectorFile)] = generated
	}
	overlay, err := writeOverlayFile(s.dir, "overlay.json", replace)
	s.overlay = overlay
	return owners, err
}

func writeOverlayFile(dir, name string, replace map[string]string) (string, error) {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(map[string]any{"Replace": replace}); err != nil {
		return "", err
	}
	file := filepath.Join(dir, name)
	return file, os.WriteFile(file, b.Bytes(), 0o600)
}

// buildSingle compiles a test binary for one mutant that cannot be dispatched:
// its change lies outside a function body or in a function that recovers.
func buildSingle(ctx context.Context, root, dir string, m *mutant, pkg string) (string, error) {
	generated := filepath.Join(dir, fmt.Sprintf("single%d.go", m.id))
	if err := os.WriteFile(generated, m.mutated, 0o600); err != nil {
		return "", err
	}
	overlay, err := writeOverlayFile(dir, fmt.Sprintf("single%d.json", m.id),
		map[string]string{filepath.Join(root, filepath.FromSlash(m.file)): generated})
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, fmt.Sprintf("single%d.%s.test", m.id, path.Base(pkg)))
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-vet=off", "-overlay", overlay, "-o", bin, "./"+pkg)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	return bin, nil
}

// output runs a command in dir and returns its standard output.
func output(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}
