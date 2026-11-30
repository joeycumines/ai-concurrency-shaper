package preserve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
)

// DimensionSpec defines one conversation axis for the constrained covering array.
type DimensionSpec struct {
	Name   string
	Values []string
}

// CorpusCase is one deterministic generated test configuration.
type CorpusCase struct {
	Seed   int64
	Index  int
	Values map[string]string
}

// CoveringReport summarizes post-filter t-way coverage of the generated corpus.
type CoveringReport struct {
	Seed              int64
	Strength          int
	TotalTuples       int
	ValidTuples       int
	CoveredTuples     int
	CaseCount         int
	CoverageRatio     float64
	DeterministicHash string
}

// DefaultDimensions lists the conversation axes exercised by the oracle corpus.
func DefaultDimensions() []DimensionSpec {
	return []DimensionSpec{
		{Name: "system", Values: []string{"none", "leading", "mid"}},
		{Name: "tools", Values: []string{"none", "single", "parallel"}},
		{Name: "tool_error", Values: []string{"false", "true"}},
		{Name: "tool_choice", Values: []string{"auto", "required", "forced"}},
		{Name: "thinking", Values: []string{"none", "present"}},
		{Name: "controls", Values: []string{"default", "stop_and_max"}},
	}
}

func validAssignment(a map[string]string) bool {
	if a["tools"] == "none" && (a["tool_error"] == "true" || a["tool_choice"] != "auto") {
		return false
	}
	return true
}

// GenerateCoveringArray builds a deterministic constrained strength-2/3/4
// covering array using greedy tuple selection from a pinned seed, and reports
// the exact post-filter tuple coverage.
func GenerateCoveringArray(dims []DimensionSpec, strength int, seed int64) ([]CorpusCase, CoveringReport) {
	if strength < 2 {
		strength = 2
	}
	if strength > len(dims) {
		strength = len(dims)
	}
	// Enumerate all valid full assignments deterministically (6 dims = 216 total, small & exact).
	var allValid []map[string]string
	var enumerate func(idx int, cur map[string]string)
	enumerate = func(idx int, cur map[string]string) {
		if idx == len(dims) {
			if validAssignment(cur) {
				cp := make(map[string]string, len(cur))
				for k, v := range cur {
					cp[k] = v
				}
				allValid = append(allValid, cp)
			}
			return
		}
		for _, v := range dims[idx].Values {
			cur[dims[idx].Name] = v
			enumerate(idx+1, cur)
		}
	}
	enumerate(0, map[string]string{})

	// Enumerate all dimension index combinations of size `strength`.
	var combos [][]int
	var pick func(start int, cur []int)
	pick = func(start int, cur []int) {
		if len(cur) == strength {
			cp := make([]int, len(cur))
			copy(cp, cur)
			combos = append(combos, cp)
			return
		}
		for i := start; i < len(dims); i++ {
			pick(i+1, append(cur, i))
		}
	}
	pick(0, nil)

	tupleKey := func(a map[string]string, combo []int) string {
		var b []byte
		for _, idx := range combo {
			b = append(b, dims[idx].Name...)
			b = append(b, '=')
			b = append(b, a[dims[idx].Name]...)
			b = append(b, ';')
		}
		return string(b)
	}

	uncovered := map[string]bool{}
	for _, a := range allValid {
		for _, c := range combos {
			uncovered[tupleKey(a, c)] = true
		}
	}
	validTuples := len(uncovered)

	// Greedy covering selection with deterministic seed tie-breaking.
	var selected []CorpusCase
	for len(uncovered) > 0 {
		bestIdx := -1
		bestGain := 0
		for i := range allValid {
			cand := allValid[(i+int(seed%int64(len(allValid))))%len(allValid)]
			gain := 0
			for _, c := range combos {
				if uncovered[tupleKey(cand, c)] {
					gain++
				}
			}
			if gain > bestGain {
				bestGain = gain
				bestIdx = (i + int(seed%int64(len(allValid)))) % len(allValid)
			}
		}
		if bestIdx < 0 || bestGain == 0 {
			break
		}
		chosen := allValid[bestIdx]
		for _, c := range combos {
			delete(uncovered, tupleKey(chosen, c))
		}
		selected = append(selected, CorpusCase{
			Seed:   seed,
			Index:  len(selected),
			Values: chosen,
		})
	}

	raw, _ := json.Marshal(selected)
	sum := sha256.Sum256(raw)
	covered := validTuples - len(uncovered)
	ratio := 1.0
	if validTuples > 0 {
		ratio = float64(covered) / float64(validTuples)
	}
	return selected, CoveringReport{
		Seed:              seed,
		Strength:          strength,
		TotalTuples:       validTuples,
		ValidTuples:       validTuples,
		CoveredTuples:     covered,
		CaseCount:         len(selected),
		CoverageRatio:     ratio,
		DeterministicHash: hex.EncodeToString(sum[:]),
	}
}

// WilsonInterval computes the 95% Wilson score confidence interval for k/n.
func WilsonInterval(k, n int) (low, high float64) {
	if n == 0 {
		return 0, 1
	}
	const z = 1.959963984540054
	p := float64(k) / float64(n)
	nf := float64(n)
	denom := 1 + z*z/nf
	center := (p + z*z/(2*nf)) / denom
	half := (z * math.Sqrt((p*(1-p)+z*z/(4*nf))/nf)) / denom
	return math.Max(0, center-half), math.Min(1, center+half)
}
