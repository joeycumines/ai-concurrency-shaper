package main

import (
	"bytes"
	"strings"
)

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

// trimJSONSpace trims the JSON whitespace set from both ends of a raw value.
func trimJSONSpace(raw []byte) []byte {
	return bytes.TrimFunc(raw, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r':
			return true
		}
		return false
	})
}

// lastPathSegment returns the final path segment of a URL path.
func lastPathSegment(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[i+1:]
	}
	return path
}

// splitModelAction splits "<model>:<action>" from a Gemini path segment.
func splitModelAction(segment string) (model, action string, ok bool) {
	i := strings.LastIndexByte(segment, ':')
	if i <= 0 || i == len(segment)-1 {
		return "", "", false
	}
	return segment[:i], segment[i+1:], true
}
