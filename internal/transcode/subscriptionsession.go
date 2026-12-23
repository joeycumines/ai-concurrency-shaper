package transcode

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
)

// subscriptionSession derives a stable scoped affinity key and the current
// human turn's identity. Tool-result-only suffixes do not begin a new turn.
func subscriptionSession(req CanonicalRequest, exchange *ExchangeContext) (session, turn string, err error) {
	explicit := exchange.subscriptionClientSession
	if explicit == "" {
		if identity := req.Metadata["user_id"]; identity != "" {
			if _, suffix, ok := strings.Cut(identity, "_session_"); ok {
				explicit = suffix
			}
		}
	}
	var firstUser, lastUser int = -1, -1
	for i, candidate := range req.Turns {
		if candidate.Role != CanonicalUser {
			continue
		}
		for _, part := range candidate.Parts {
			switch value := part.(type) {
			case CanonicalFunctionResult, CanonicalReasoning, CanonicalThinkingPart:
				continue
			case CanonicalText:
				if value.Text == "" || (strings.HasPrefix(value.Text, "<system-reminder>") && strings.HasSuffix(value.Text, "</system-reminder>")) {
					continue
				}
			}
			if firstUser < 0 {
				firstUser = i
			}
			lastUser = i
			break
		}
	}
	scope := exchange.ReasoningExchangeScope
	fields := []string{scope.Principal, scope.AccountDomain, exchange.UpstreamModel}
	if explicit != "" {
		session = subscriptionUUID(append(fields, "explicit", explicit)...)
	} else {
		if firstUser < 0 {
			return "", "", nil
		}
		// Only the initial instruction prefix belongs in the session seed.
		opening := req
		opening.Turns = req.Turns[:firstUser+1]
		prefix, _, err := ComputePrefixDigest(&opening, len(opening.Turns))
		if err != nil {
			return "", "", err
		}
		session = subscriptionUUID(append(fields, "derived", hex.EncodeToString(prefix))...)
	}
	if lastUser < 0 {
		return session, "", nil
	}
	current := req
	current.Turns = req.Turns[:lastUser+1]
	digest, _, err := ComputePrefixDigest(&current, len(current.Turns))
	if err != nil {
		return "", "", err
	}
	turn = subscriptionUUID(session, "turn", hex.EncodeToString(digest))
	return session, turn, nil
}

// subscriptionUUID generates an RFC 9562 version 5 UUID for routing affinity.
// Its input is length-framed and includes the already scoped account domain.
// This is an affinity identifier, not a credential or a security MAC.
func subscriptionUUID(fields ...string) string {
	// Stable application namespace, distinct from public DNS/URL namespaces.
	namespace := [16]byte{0x13, 0x81, 0x79, 0xe2, 0x12, 0x09, 0x49, 0x2f, 0x91, 0x50, 0x48, 0x7d, 0x42, 0x15, 0xd5, 0x1a}
	h := sha1.New()
	h.Write(namespace[:])
	for _, field := range fields {
		h.Write(lenPrefixed(field))
	}
	value := h.Sum(nil)[:16]
	value[6] = (value[6] & 0x0f) | 0x50
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:])
}
