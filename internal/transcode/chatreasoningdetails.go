package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// detailEntryOverhead is charged against the capture bound for every merged
// entry, so entries that carry no text are not free.
const detailEntryOverhead = 64

// chatReasoningDetails merges streamed reasoning_details fragments.
type chatReasoningDetails struct {
	indexed map[int]*chatReasoningDetail
	// unindexed holds the entries whose fragments carry no index, in arrival
	// order.
	unindexed []*chatReasoningDetail
	// size is the bytes retained, and overflow records that they outgrew the
	// bound and were released.
	size     int
	overflow bool
	// last is the most recent fragment, so its redelivery is recognized.
	last json.RawMessage
}

// chatReasoningDetail is one merged entry.
type chatReasoningDetail struct {
	index *int
	// text accumulates the members that concatenate; members holds the rest.
	text    map[string]*strings.Builder
	members map[string]any
}

// emptyReasoningDetails reports whether a reasoning_details member carries no
// entry: absent, null, or an empty array.
func emptyReasoningDetails(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	return trimmed[0] == '[' && bytes.Equal(bytes.TrimSpace(trimmed[1:]), []byte("]"))
}

// mergeReasoningDetailsFragment folds one streamed details array into the
// merge: text, summary, and data concatenate; signature, id, and format take the
// last non-empty value; other members keep the first value; and a shared index
// must agree on its identity.
func (s *chatResponsesStreamState) mergeReasoningDetailsFragment(raw json.RawMessage) error {
	if s.details.overflow || emptyReasoningDetails(raw) {
		return nil
	}
	// A delta may carry one entry object or an array of them.
	trimmed := bytes.TrimSpace(raw)
	if trimmed[0] == '{' {
		trimmed = slices.Concat([]byte("["), trimmed, []byte("]"))
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return s.wireError(fmt.Errorf("reasoning_details: %w", err))
	}
	for _, entry := range entries {
		if err := s.details.merge(entry); err != nil {
			return s.wireError(err)
		}
		if s.details.size > s.replayCaptureLimit() {
			s.details = chatReasoningDetails{overflow: true}
			return nil
		}
	}
	s.details.last = raw
	return nil
}

// merge folds one fragment into the entry it belongs to.
func (d *chatReasoningDetails) merge(fragment map[string]json.RawMessage) error {
	detail, err := d.entry(fragment)
	if err != nil {
		return err
	}
	for name, value := range fragment {
		if name == "index" {
			continue
		}
		var text string
		isString := json.Unmarshal(value, &text) == nil
		switch name {
		case "type", "id", "format":
			if !isString {
				return fmt.Errorf("reasoning_details %s is not a string", name)
			}
			existing, _ := detail.members[name].(string)
			if existing != "" && text != "" && existing != text {
				return fmt.Errorf("reasoning_details index %d disagrees on %s", *detail.index, name)
			}
			if text != "" {
				d.set(detail, name, text, len(text)-len(existing))
			}
		case "text", "summary", "data":
			if !isString {
				return fmt.Errorf("reasoning_details %s is not a string", name)
			}
			builder := detail.text[name]
			if builder == nil {
				builder = &strings.Builder{}
				detail.text[name] = builder
			}
			builder.WriteString(text)
			d.size += len(text)
		case "signature":
			if text != "" {
				existing, _ := detail.members[name].(string)
				d.set(detail, name, text, len(text)-len(existing))
			}
		default:
			if _, present := detail.members[name]; !present {
				d.set(detail, name, value, len(name)+len(value))
			}
		}
	}
	return nil
}

// set stores one member and charges what it added.
func (d *chatReasoningDetails) set(detail *chatReasoningDetail, name string, value any, added int) {
	detail.members[name] = value
	d.size += added
}

// entry returns the merged entry a fragment belongs to, opening it as needed.
// The index is optional on the wire: a fragment without one continues the entry
// before it or opens another.
func (d *chatReasoningDetails) entry(fragment map[string]json.RawMessage) (*chatReasoningDetail, error) {
	var index *int
	if raw, ok := fragment["index"]; ok {
		if err := json.Unmarshal(raw, &index); err != nil {
			return nil, errors.New("a reasoning_details entry has a non-numeric index")
		}
	}
	if index == nil {
		if n := len(d.unindexed); n > 0 && d.unindexed[n-1].continuedBy(fragment) {
			return d.unindexed[n-1], nil
		}
	} else if detail := d.indexed[*index]; detail != nil {
		return detail, nil
	}
	detail := &chatReasoningDetail{index: index, text: make(map[string]*strings.Builder), members: make(map[string]any)}
	d.size += detailEntryOverhead
	if index == nil {
		d.unindexed = append(d.unindexed, detail)
		return detail, nil
	}
	if d.indexed == nil {
		d.indexed = make(map[int]*chatReasoningDetail)
	}
	d.indexed[*index] = detail
	return detail, nil
}

// continuedBy reports whether a fragment without an index extends this entry. A
// signature ends the text it signs, an encrypted entry is opaque and whole, and a
// different type, id or format names another entry.
func (d *chatReasoningDetail) continuedBy(fragment map[string]json.RawMessage) bool {
	const encrypted = "reasoning.encrypted"
	if _, signed := d.members["signature"]; signed || d.members["type"] == encrypted {
		return false
	}
	for _, name := range []string{"type", "id", "format"} {
		var text string
		if raw, ok := fragment[name]; !ok || json.Unmarshal(raw, &text) != nil || text == "" {
			continue // Nothing to compare; merge refuses a malformed member.
		}
		existing, _ := d.members[name].(string)
		if existing != "" && existing != text || name == "type" && text == encrypted {
			return false
		}
	}
	return true
}

// render returns the merged entries, or nil when there are none: the indexed
// ones in ascending index order, then the others in arrival order.
func (d *chatReasoningDetails) render() ([]byte, error) {
	details := make([]*chatReasoningDetail, 0, len(d.indexed)+len(d.unindexed))
	for _, index := range slices.Sorted(maps.Keys(d.indexed)) {
		details = append(details, d.indexed[index])
	}
	details = append(details, d.unindexed...)
	if len(details) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(details))
	for _, detail := range details {
		entry := maps.Clone(detail.members)
		for name, builder := range detail.text {
			entry[name] = builder.String()
		}
		if detail.index != nil {
			entry["index"] = *detail.index
		}
		out = append(out, entry)
	}
	return json.Marshal(out)
}
