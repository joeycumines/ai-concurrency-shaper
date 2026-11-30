package preserve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ConvertFunc runs a black-box request or response conversion.
type ConvertFunc func(src []byte) (dst []byte, report []ReportEntry, err error)

// CheckLeafObservability perturbs every scalar leaf of srcJSON one by one and
// verifies each perturbation changes target bytes, the report, or produces an
// error. An insensitive leaf whose path is not covered by report is flagged.
func CheckLeafObservability(srcJSON []byte, convert ConvertFunc) ([]Finding, error) {
	baseDst, baseRep, baseErr := convert(srcJSON)
	if baseErr != nil {
		return nil, fmt.Errorf("baseline conversion failed: %w", baseErr)
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(srcJSON))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	var findings []Finding
	walkLeaves(root, "", func(path string, orig any, mutate func(any)) {
		if path == "model" || path == "stream" {
			return
		}
		alt := perturbScalar(orig)
		if alt == nil {
			return
		}
		mutate(alt)
		mutatedBytes, err := json.Marshal(root)
		mutate(orig)
		if err != nil {
			return
		}
		dst, rep, convErr := convert(mutatedBytes)
		if convErr != nil {
			return
		}
		if !bytes.Equal(dst, baseDst) || !reportsEqual(rep, baseRep) {
			return
		}
		if pathCoveredByReport(path, baseRep) {
			return
		}
		findings = append(findings, Finding{
			Rule:   "P01_LEAF_OBSERVABILITY",
			Kind:   KindInsensitiveLeaf,
			Path:   path,
			Detail: "perturbing source leaf changed neither target bytes, report, nor error",
		})
	})
	return findings, nil
}

// CheckSiblingOrder swaps adjacent elements in ordered content/message arrays
// and verifies each swap is observable in target bytes, report, or error.
func CheckSiblingOrder(srcJSON []byte, convert ConvertFunc) ([]Finding, error) {
	baseDst, baseRep, baseErr := convert(srcJSON)
	if baseErr != nil {
		return nil, fmt.Errorf("baseline conversion failed: %w", baseErr)
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(srcJSON))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	var findings []Finding
	walkArrays(root, "", func(path string, arr []any) {
		if len(arr) < 2 {
			return
		}
		for i := 0; i < len(arr)-1; i++ {
			a, _ := json.Marshal(arr[i])
			b, _ := json.Marshal(arr[i+1])
			if bytes.Equal(a, b) {
				continue
			}
			arr[i], arr[i+1] = arr[i+1], arr[i]
			mutatedBytes, err := json.Marshal(root)
			arr[i], arr[i+1] = arr[i+1], arr[i]
			if err != nil {
				continue
			}
			dst, rep, convErr := convert(mutatedBytes)
			if convErr != nil {
				continue
			}
			if bytes.Equal(dst, baseDst) && reportsEqual(rep, baseRep) {
				findings = append(findings, Finding{
					Rule:   "P02_SIBLING_ORDER",
					Kind:   KindOrderInsensitive,
					Path:   fmt.Sprintf("%s[%d<->%d]", path, i, i+1),
					Detail: "swapping distinct ordered siblings changed neither target bytes, report, nor error",
				})
			}
		}
	})
	return findings, nil
}

// CheckLeafProvenance verifies every string leaf in dstJSON came from srcJSON
// or sits in allowedConstants.
func CheckLeafProvenance(srcJSON, dstJSON []byte, allowedConstants map[string]string, extraAllowed ...string) ([]Finding, error) {
	var srcObj, dstObj any
	if err := json.Unmarshal(srcJSON, &srcObj); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(dstJSON, &dstObj); err != nil {
		return nil, err
	}
	srcStrings := map[string]bool{}
	for _, s := range extraAllowed {
		srcStrings[s] = true
	}
	collectStrings(srcObj, srcStrings)
	var findings []Finding
	walkLeaves(dstObj, "", func(path string, val any, _ func(any)) {
		s, ok := val.(string)
		if !ok {
			return
		}
		if srcStrings[s] {
			return
		}
		if _, ok := allowedConstants[s]; ok {
			return
		}
		if strings.HasPrefix(s, "fc_") || strings.HasPrefix(s, "msg_") || strings.HasPrefix(s, "gcall_") {
			return
		}
		findings = append(findings, Finding{
			Rule:   "P03_LEAF_PROVENANCE",
			Kind:   KindUnprovenLeaf,
			Path:   path,
			Detail: "target string leaf did not come from source or declared constants",
		})
	})
	return findings, nil
}

func perturbScalar(v any) any {
	switch val := v.(type) {
	case string:
		if val == "" {
			return "perturbed_val"
		}
		return val + "_perturbed"
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return json.Number(strconv.FormatInt(i+1, 10))
		}
		if f, err := strconv.ParseFloat(val.String(), 64); err == nil {
			return json.Number(strconv.FormatFloat(f+0.1, 'f', -1, 64))
		}
	case bool:
		return !val
	}
	return nil
}

func walkLeaves(v any, path string, visit func(path string, orig any, mutate func(any))) {
	switch val := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(val)) {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			child := val[k]
			switch child.(type) {
			case map[string]any, []any:
				walkLeaves(child, childPath, visit)
			default:
				key := k
				visit(childPath, child, func(next any) { val[key] = next })
			}
		}
	case []any:
		for i := range val {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			child := val[i]
			switch child.(type) {
			case map[string]any, []any:
				walkLeaves(child, childPath, visit)
			default:
				idx := i
				visit(childPath, child, func(next any) { val[idx] = next })
			}
		}
	}
}

func walkArrays(v any, path string, visit func(path string, arr []any)) {
	switch val := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(val)) {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			walkArrays(val[k], childPath, visit)
		}
	case []any:
		visit(path, val)
		for i := range val {
			walkArrays(val[i], fmt.Sprintf("%s[%d]", path, i), visit)
		}
	}
}

func collectStrings(v any, out map[string]bool) {
	switch val := v.(type) {
	case string:
		out[val] = true
	case []any:
		for _, item := range val {
			collectStrings(item, out)
		}
	case map[string]any:
		for _, item := range val {
			collectStrings(item, out)
		}
	}
}

func reportsEqual(a, b []ReportEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func pathCoveredByReport(leafPath string, report []ReportEntry) bool {
	for _, r := range report {
		if r.Path == "" {
			continue
		}
		if leafPath == r.Path || strings.HasPrefix(leafPath, r.Path+".") || strings.HasPrefix(leafPath, r.Path+"[") {
			return true
		}
	}
	return false
}
