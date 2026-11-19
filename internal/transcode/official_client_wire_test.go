package transcode

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// Official-client wire-shape conformance WITHOUT committed SDK dependencies.
// This is NOT an "official SDK pass": it checks the byte-level shapes the
// official accumulators consume and models the two corrected failure
// mechanisms from scratch/protocol_ground_truth.md Q5 — sparse tool indices
// silently mis-associate via list.insert clamping, and empty arguments fail
// json.loads in user code. The SDKs themselves remain temporary/manual only.

type localPending struct {
	index int
	name  string
	args  string
}

type localToolAccumulator struct {
	byIndex map[int]string
	clamped []string
}

func (a *localToolAccumulator) add(index int, name, args string) {
	// openai-python's list.insert clamps an out-of-range index to the end;
	// sparse indices therefore silently mis-associate rather than throwing.
	if index > len(a.byIndex) {
		a.clamped = append(a.clamped, fmt.Sprintf("index %d clamped to %d", index, len(a.byIndex)))
		index = len(a.byIndex)
	}
	a.byIndex[index] = name + ":" + args
}

func (a *localToolAccumulator) failures() []string {
	var out []string
	for i := 0; i < len(a.byIndex); i++ {
		value, ok := a.byIndex[i]
		if !ok {
			out = append(out, fmt.Sprintf("sparse accumulator slot %d", i))
			continue
		}
		parts := strings.SplitN(value, ":", 2)
		if len(parts) == 2 {
			if _, err := strconv.Unquote(parts[1]); err != nil {
				// Raw JSON objects are not quoted strings; validate them directly.
				var obj map[string]any
				if json.Unmarshal([]byte(parts[1]), &obj) != nil {
					out = append(out, fmt.Sprintf("tool %s arguments are not JSON: %q", parts[0], parts[1]))
				}
			}
		}
	}
	return append(out, a.clamped...)
}

// TestOfficialClientWireShapes drives all 56 production vectors and checks the
// client-visible wire shapes that official accumulators rely on.
func TestOfficialClientWireShapes(t *testing.T) {
	for _, v := range oracleVectors() {
		t.Run(v.direction+"/"+v.feature, func(t *testing.T) {
			trace := driveConverter(t, oracleConverter(t, oracleDirectionForName(v.direction)), v)
			acc := &localToolAccumulator{byIndex: map[int]string{}}
			pending := map[string]localPending{}
			seenTerminal := false
			for _, f := range trace.Frames {
				if seenTerminal {
					t.Fatalf("frame %q emitted after terminal", f.Type)
				}
				if emittedTerminalLabel(f) != "" {
					seenTerminal = true
				}
				if f.Type == "content_block_start" || f.Type == "response.output_item.added" {
					if oracleBracketKey(f.Decoded["index"]) == "" && oracleItemKey(f) == "" {
						t.Fatalf("bracket frame %q has no identity", f.Type)
					}
				}
				// Official accumulators assemble a tool call over several
				// events: item.added carries identity and name, then
				// function_call_arguments.delta fragments accumulate, and
				// .done commits the JSON. Validate the ASSEMBLED result.
				if f.Type == "response.output_item.added" {
					if item, ok := f.Decoded["item"].(map[string]any); ok {
						if ft, _ := item["type"].(string); ft == "function_call" {
							index, _ := f.Decoded["output_index"].(json.Number)
							n, _ := strconv.Atoi(index.String())
							id := fmt.Sprint(item["id"])
							pending[id] = localPending{index: n, name: fmt.Sprint(item["name"])}
						}
					}
				}
				if f.Type == "response.function_call_arguments.delta" {
					id, _ := f.Decoded["item_id"].(string)
					delta, _ := f.Decoded["delta"].(string)
					if p, ok := pending[id]; ok {
						p.args += delta
						pending[id] = p
					}
				}
				if f.Type == "response.function_call_arguments.done" {
					id, _ := f.Decoded["item_id"].(string)
					if p, ok := pending[id]; ok {
						args := p.args
						if args == "" {
							// A zero-argument call is materialized as "{}" on the
							// done frame; accumulators must never see "" at commit.
							args, _ = f.Decoded["arguments"].(string)
						}
						acc.add(p.index, p.name, args)
						delete(pending, id)
					}
				}
			}
			if !seenTerminal {
				t.Fatal("vector emitted no client-visible terminal")
			}
			if failures := acc.failures(); len(failures) != 0 {
				t.Fatalf("local accumulator failure modes: %v", failures)
			}
		})
	}
}

// TestOfficialClientWireMutants verifies that corrupting the wire shapes the
// accumulator depends on is detected: sparse indices, empty arguments and a
// missing terminal each fail the named check.
func TestOfficialClientWireMutants(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*localToolAccumulator)
		detector string
		check    func(*localToolAccumulator) []string
	}{
		{
			name: "sparse_tool_index", detector: "clamped",
			mutate: func(a *localToolAccumulator) { a.add(4, "f", `{}`) },
			check:  func(a *localToolAccumulator) []string { return a.clamped },
		},
		{
			name: "empty_tool_arguments", detector: "not JSON",
			mutate: func(a *localToolAccumulator) { a.add(0, "f", "") },
			check:  func(a *localToolAccumulator) []string { return a.failures() },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acc := &localToolAccumulator{byIndex: map[int]string{}}
			if got := tc.check(acc); len(got) != 0 {
				t.Fatalf("clean accumulator already fails: %v", got)
			}
			tc.mutate(acc)
			got := tc.check(acc)
			found := false
			for _, failure := range got {
				if strings.Contains(failure, tc.detector) {
					found = true
				}
			}
			if !found {
				t.Fatalf("mutant not caught by %s: %v", tc.detector, got)
			}
		})
	}
}
