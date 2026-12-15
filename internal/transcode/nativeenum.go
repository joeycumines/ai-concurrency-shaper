package transcode

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
)

// NativeEnumRefusedError reports that a natively served request carries an
// oversized tool-schema enum at Path and the route's loss policy does not
// approve truncating it under FeatureToolSchemaEnumSize. The caller refuses
// the exchange locally with a dialect-shaped error; the body is never
// mutated on this path.
type NativeEnumRefusedError struct {
	Path string
}

func (e *NativeEnumRefusedError) Error() string {
	return fmt.Sprintf(
		"transcode field %s uses unsupported feature %q",
		e.Path, string(FeatureToolSchemaEnumSize),
	)
}

// TruncateNativeRequestEnums truncates every oversized enum (both size
// arms tripped) found in a natively served request's tool schemas to the
// longest in-limit prefix, splicing only the schema value spans so every
// other byte — message content included — is preserved exactly. The
// tool-schema locations are dialect-specific: Chat
// tools[].function.parameters, Messages tools[].input_schema, Responses
// tools[].parameters (namespace children recursively at tools[].tools[]),
// Interactions tools[].parameters, and Gemini
// tools[].functionDeclarations[].parametersJsonSchema, including the
// original ProtoJSON field names function_declarations and
// parameters_json_schema. The Gemini OpenAPI
// parameters member, structured-output schemas, and every non-schema
// payload are deliberately untouched: those surfaces are owned by their
// own paths, and a member that merely mentions "enum" is never scanned.
//
// Truncation narrows the client's schema, so it is gated by the route's
// loss policy: when policy denies FeatureToolSchemaEnumSize and any enum
// is oversized, the returned *NativeEnumRefusedError names the first
// offending path and the body is returned unchanged. A schema whose enum
// rewrite cannot preserve narrowing returns an UnsafeEnumTruncationError.
// Every error returns the original body, including when an earlier tool's
// schema could have been rewritten. On successful truncation exactly one
// LossRecord is entered in report (when non-nil) under
// FeatureToolSchemaEnumSize at the first truncated path, mirroring the
// transcoded renderer's single aggregated loss.
func TruncateNativeRequestEnums(protocol NativeProtocol, body []byte, policy LossPolicy, report *ConversionReport) ([]byte, error) {
	// Fast path mirrors truncateOversizedEnums: no enum spelling anywhere
	// means nothing to scan. The \u arm catches escaped key spellings.
	if len(body) == 0 || (!bytes.Contains(body, []byte(`"enum"`)) && !bytes.Contains(body, []byte(`\u`))) {
		return body, nil
	}
	// Fast probe before the walk: when the policy denies the feature, an
	// oversized enum must name the denial, never a narrowing-safety error
	// the operator did not cause. The probe is read-only — it rewrites
	// nothing and reports no loss.
	denied := !policy.Allows(FeatureToolSchemaEnumSize)
	if denied {
		if path, unsafe := nativeEnumOversizedPath(protocol, body); unsafe {
			return body, &NativeEnumRefusedError{Path: path}
		}
	}
	out, changedPath, err := truncateNativeToolSchemas(protocol, body)
	if err != nil {
		return body, err
	}
	if changedPath == "" {
		return body, nil
	}
	if denied {
		return body, &NativeEnumRefusedError{Path: changedPath}
	}
	if report != nil {
		if err := report.Lose(policy, FeatureToolSchemaEnumSize, changedPath, toolSchemaEnumTruncateDetail); err != nil {
			return body, err
		}
	}
	return out, nil
}

// truncateNativeToolSchemas splices truncated schemas into body at the
// dialect's tool locations and reports the first truncated schema's loss
// path ("" when nothing was oversized).
func truncateNativeToolSchemas(protocol NativeProtocol, body []byte) ([]byte, string, error) {
	var changedPath string
	var truncErr error
	var tooDeep string
	truncate := func(schema []byte, path string) []byte {
		rewritten, changed, err := truncateOversizedEnums(schema)
		if err != nil {
			// The caller surfaces this as a local failure; keep the
			// element so the walk stays total and the error is the
			// truncator's own.
			if truncErr == nil {
				truncErr = fmt.Errorf("%s: %w", path, err)
			}
			return schema
		}
		if !changed {
			return schema
		}
		if changedPath == "" {
			changedPath = path
		}
		return rewritten
	}
	switch protocol {
	case NativeMessages:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			return spliceSchemaMember(tool, "input_schema", func(schema []byte) []byte {
				return truncate(schema, "tools[].input_schema.enum")
			}), true
		})
	case NativeChat:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			fn, ok := jsonMember(tool, "function")
			if !ok {
				return tool, true
			}
			rest := spliceSchemaMember(tool[fn.start:fn.end], "parameters", func(schema []byte) []byte {
				return truncate(schema, "tools[].function.parameters.enum")
			})
			return fn.splice(tool, rest), true
		})
	case NativeResponses:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			out, deep := truncateResponsesTool(tool, truncate)
			if tooDeep == "" {
				tooDeep = deep
			}
			return out, true
		})
	case NativeInteractions:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			return spliceSchemaMember(tool, "parameters", func(schema []byte) []byte {
				return truncate(schema, "tools[].parameters.enum")
			}), true
		})
	case NativeGemini:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			// Native Gemini forwards the entire ProtoJSON surface. Both
			// the JSON name and the original protobuf field name are
			// accepted; preserve whichever spelling the client used.
			for _, declarationsKey := range []string{"functionDeclarations", "function_declarations"} {
				tool = editMember(tool, declarationsKey, func(decl []byte) ([]byte, bool) {
					for _, parametersKey := range []string{"parametersJsonSchema", "parameters_json_schema"} {
						decl = spliceSchemaMember(decl, parametersKey, func(schema []byte) []byte {
							return truncate(schema, fmt.Sprintf("tools[].%s[].%s.enum", declarationsKey, parametersKey))
						})
					}
					return decl, true
				})
			}
			return tool, true
		})
	}
	if truncErr != nil {
		return body, changedPath, truncErr
	}
	if tooDeep != "" {
		// The walk stopped at its depth bound while deeper tool objects
		// (which may carry enums) remain: refuse instead of forwarding a
		// schema whose rewrite is incomplete and whose loss record would
		// not describe what was sent.
		return body, changedPath, &UnsafeEnumTruncationError{
			Path:   tooDeep + ".parameters.enum",
			Reason: fmt.Sprintf("namespace nesting exceeds the supported depth (%d)", maxNativeNamespaceDepth),
		}
	}
	return body, changedPath, nil
}

// truncateResponsesTool truncates a Responses function tool's parameters
// and, recursively, its namespace children's parameters. Namespace
// children nest below tools[].tools[], and the loss/refusal path names
// the actual depth so operator debugging lands on the right tool entry.
// The second result names a location beyond the walk's depth bound when
// deeper tool objects may carry enums the rewrite could not see.
func truncateResponsesTool(tool []byte, truncate func(schema []byte, path string) []byte) ([]byte, string) {
	return truncateResponsesToolAt(tool, truncate, "tools[]")
}

// maxNativeNamespaceDepth bounds Responses namespace recursion: each
// level previously re-spliced and re-copied the enclosing tool object,
// so crafted depth turned native truncation quadratic in depth. Real
// namespaces nest one level. Past the bound the walk stops descending but
// reports what it could not inspect: silently skipping deeper schemas
// would disable the enum policy (a denied enum forwarded, an approved
// rewrite incomplete).
const maxNativeNamespaceDepth = 32

func truncateResponsesToolAt(tool []byte, truncate func(schema []byte, path string) []byte, prefix string) ([]byte, string) {
	var tooDeep string
	tool = truncateResponsesToolDepth(tool, truncate, prefix, 0, &tooDeep)
	return tool, tooDeep
}

func truncateResponsesToolDepth(tool []byte, truncate func(schema []byte, path string) []byte, prefix string, depth int, tooDeep *string) []byte {
	tool = spliceSchemaMember(tool, "parameters", func(schema []byte) []byte {
		return truncate(schema, prefix+".parameters.enum")
	})
	if depth >= maxNativeNamespaceDepth {
		markNativeEnumDepth(tool, prefix, tooDeep)
		return tool
	}
	return editMember(tool, "tools", func(child []byte) ([]byte, bool) {
		return truncateResponsesToolDepth(child, truncate, prefix+".tools[]", depth+1, tooDeep), true
	})
}

// markNativeEnumDepth records that tool has namespace children beyond
// the walk's depth bound carrying something that could be an enum
// spelling. The check is deliberately conservative (an "enum" inside a
// description counts): the bounded walk cannot parse what it refuses to
// descend into, and a false refusal of an absurdly nested namespace is
// safer than silently skipping the policy.
func markNativeEnumDepth(tool []byte, prefix string, tooDeep *string) {
	if *tooDeep != "" {
		return
	}
	member, ok := jsonMember(tool, "tools")
	if !ok {
		return
	}
	children := tool[member.start:member.end]
	if bytes.Contains(children, []byte(`"enum"`)) || bytes.Contains(children, []byte(`\u`)) {
		*tooDeep = prefix + ".tools[]"
	}
}

// nativeEnumOversizedPath reports the first oversized-enum loss path in a
// native request without rewriting anything, plus whether one exists. It
// mirrors truncateNativeToolSchemas' locations so a denial names the same
// path the approved truncation would have reported. A schema whose
// narrowing proof would refuse still counts as oversized here: under a
// denying policy the refusal names the policy, not the proof.
func nativeEnumOversizedPath(protocol NativeProtocol, body []byte) (string, bool) {
	found := ""
	probe := func(schema []byte, path string) []byte {
		if found == "" && enumOversized(schema) {
			found = path
		}
		return schema
	}
	switch protocol {
	case NativeMessages:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			return spliceSchemaMember(tool, "input_schema", func(schema []byte) []byte {
				return probe(schema, "tools[].input_schema.enum")
			}), true
		})
	case NativeChat:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			fn, ok := jsonMember(tool, "function")
			if !ok {
				return tool, true
			}
			rest := spliceSchemaMember(tool[fn.start:fn.end], "parameters", func(schema []byte) []byte {
				return probe(schema, "tools[].function.parameters.enum")
			})
			return fn.splice(tool, rest), true
		})
	case NativeResponses:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			out, deep := probeResponsesTool(tool, probe, "tools[]")
			if found == "" && deep != "" {
				found = deep + ".parameters.enum"
			}
			return out, true
		})
	case NativeInteractions:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			return spliceSchemaMember(tool, "parameters", func(schema []byte) []byte {
				return probe(schema, "tools[].parameters.enum")
			}), true
		})
	case NativeGemini:
		body = editMember(body, "tools", func(tool []byte) ([]byte, bool) {
			for _, declarationsKey := range []string{"functionDeclarations", "function_declarations"} {
				tool = editMember(tool, declarationsKey, func(decl []byte) ([]byte, bool) {
					for _, parametersKey := range []string{"parametersJsonSchema", "parameters_json_schema"} {
						decl = spliceSchemaMember(decl, parametersKey, func(schema []byte) []byte {
							return probe(schema, fmt.Sprintf("tools[].%s[].%s.enum", declarationsKey, parametersKey))
						})
					}
					return decl, true
				})
			}
			return tool, true
		})
	}
	return found, found != ""
}

func probeResponsesTool(tool []byte, probe func(schema []byte, path string) []byte, prefix string) ([]byte, string) {
	var tooDeep string
	tool = probeResponsesToolDepth(tool, probe, prefix, 0, &tooDeep)
	return tool, tooDeep
}

func probeResponsesToolDepth(tool []byte, probe func(schema []byte, path string) []byte, prefix string, depth int, tooDeep *string) []byte {
	tool = spliceSchemaMember(tool, "parameters", func(schema []byte) []byte {
		return probe(schema, prefix+".parameters.enum")
	})
	if depth >= maxNativeNamespaceDepth {
		markNativeEnumDepth(tool, prefix, tooDeep)
		return tool
	}
	return editMember(tool, "tools", func(child []byte) ([]byte, bool) {
		return probeResponsesToolDepth(child, probe, prefix+".tools[]", depth+1, tooDeep), true
	})
}

// enumOversized reports whether the schema carries an enum over both arms
// of the size rule, ignoring narrowing safety: the denial probe only asks
// whether a rewrite would have been attempted at all.
func enumOversized(raw []byte) bool {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte(`"enum"`)) && !bytes.Contains(raw, []byte(`\u`))) {
		return false
	}
	document, err := readSchemaDocument(raw)
	if err != nil {
		return false
	}
	for _, node := range document.nodes {
		if member := node.member("enum"); member != nil {
			if _, changed := enumPrefix(raw[member.value.start:member.value.end]); changed {
				return true
			}
		}
	}
	return false
}

// spliceSchemaMember replaces the value span of member key in object with
// rewrite(value), preserving every other byte of object exactly. An absent
// member leaves object unchanged; a rewrite that returns the input leaves
// it unchanged too (the splice is byte-identical by construction either
// way, but the early return keeps the common path allocation-free).
func spliceSchemaMember(object []byte, key string, rewrite func(schema []byte) []byte) []byte {
	member, ok := jsonMember(object, key)
	if !ok {
		return object
	}
	value := object[member.start:member.end]
	rewritten := rewrite(value)
	if bytes.Equal(rewritten, value) {
		return object
	}
	return member.splice(object, rewritten)
}

// LogNativeConversionReport logs a native path's conversion report as one
// aggregated line, sharing the transcoded handler's entry formatting so
// both paths read identically. Native is not transcoding, so the prefix is
// "native:" and the stage is always the request stage. The request's
// method and path are log-sanitized like every other operator line.
func LogNativeConversionReport(report ConversionReport, r *http.Request) {
	if len(report.Losses) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(report.Losses))
	var entries []string
	anyNote := false
	for _, loss := range report.Losses {
		key := fmt.Sprintf("%s at %s", loss.Feature, loss.Path)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if loss.Kind == LossRecord {
			entries = append(entries, key)
		} else {
			anyNote = true
			if loss.Detail != "" {
				entries = append(entries, fmt.Sprintf("note: %s: %s", key, loss.Detail))
			} else {
				entries = append(entries, fmt.Sprintf("note: %s", key))
			}
		}
	}
	if len(entries) == 0 {
		return
	}
	if report.Dropped > 0 {
		entries = append(entries, fmt.Sprintf(
			"note: report_overflow: %d further entries dropped after the bound (the report-overflow bound)",
			report.Dropped,
		))
	}
	header := "approved loss(es)"
	if anyNote {
		header = "loss(es)/note(s)"
	}
	method, path := "", ""
	if r != nil {
		method, path = r.Method, r.URL.Path
	}
	log.Printf(
		"native: %s %s: request %s: %s",
		logSafeText(method), logSafeText(path), header, strings.Join(entries, ", "),
	)
}

// LogSafeText renders text safe for one operator log line, for callers
// outside the transcode package that log native-path failures.
func LogSafeText(s string) string {
	return logSafeText(s)
}

// IsNativeEnumRefused reports whether err is a NativeEnumRefusedError.
func IsNativeEnumRefused(err error) (*NativeEnumRefusedError, bool) {
	if refused, ok := errors.AsType[*NativeEnumRefusedError](err); ok {
		return refused, true
	}
	return nil, false
}
