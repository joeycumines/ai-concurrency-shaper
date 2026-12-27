package transcode

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// ExchangeScope is the single canonical scope shared by envelopes, the
// reference store, the Gemini signature store, and the previous_response_id
// continuity store. The three axes are independent: a caller's identity, the
// upstream account, and the target's compatibility group.
type ExchangeScope struct {
	Principal        string
	AccountDomain    string
	UpstreamProtocol UpstreamProtocol
	TargetCompat     string
}

// ExchangeScopeFor assembles the single canonical scope for one exchange. The
// target compatibility is the explicit reasoning group when set, else the
// exact upstream protocol and resolved model.
func ExchangeScopeFor(principal, accountDomain string, protocol UpstreamProtocol, model, group string) ExchangeScope {
	return ExchangeScope{
		Principal:        principal,
		AccountDomain:    accountDomain,
		UpstreamProtocol: protocol,
		TargetCompat:     TargetCompat(protocol, model, group),
	}
}

// TargetCompat names the target's replay compatibility. An explicit group
// broadens it deliberately; the default is the exact protocol and model.
func TargetCompat(protocol UpstreamProtocol, model, group string) string {
	if group != "" {
		return "group:" + group
	}
	return string(protocol) + "\x00" + model
}

// accountDomainSeed separates the account hash from every other use.
const accountDomainSeed = "acs-account-v2\x00"

// Subscription replay remains bound to the mount and upstream user/account
// across access-token refresh. Credential revisions are deliberately omitted.
func subscriptionAccountDomain(base, mount string, credential auth.ChatGPTCredential) string {
	h := sha256.New()
	h.Write([]byte("acs-subscription-account\x00"))
	for _, field := range []string{base, mount, credential.AccountID, credential.UserID} {
		h.Write(lenPrefixed(field))
	}
	return "subscription:" + hex.EncodeToString(h.Sum(nil))
}

// NormalizedTarget identifies the upstream endpoint a route talks to: the
// lower-cased scheme and host, a non-default port, the provider base path, and
// the mapping's upstream route path. Path-scoped tenants on one host (Vertex
// projects, gateway accounts) therefore never share an account domain.
func NormalizedTarget(upstream *url.URL, mappingPath string) string {
	if upstream == nil {
		return "\x00" + mappingPath
	}
	scheme := strings.ToLower(upstream.Scheme)
	host := strings.ToLower(upstream.Hostname())
	port := upstream.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimSuffix(upstream.EscapedPath(), "/") + "\x00" + mappingPath
}

// AccountDomain derives the account axis from the upstream target and the
// already-frozen auth policy. It never retains a raw credential: a static
// secret contributes only a hash of its value, and a rotating source a hash of
// its documented source spelling.
func AccountDomain(upstream *url.URL, mappingPath string, protocol UpstreamProtocol, policy AuthPolicy, explicit, dynamicSpec string) string {
	if explicit != "" {
		return "explicit:" + explicit
	}
	target := NormalizedTarget(upstream, mappingPath)
	digest := func(extra ...string) string {
		h := sha256.New()
		h.Write([]byte(accountDomainSeed))
		h.Write(lenPrefixed(string(protocol)))
		h.Write(lenPrefixed(target))
		for _, field := range extra {
			h.Write(lenPrefixed(field))
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	switch {
	case policy.ForwardsInbound():
		// The forwarded credential is the client's own and is never retained:
		// the caller axis already names the client (the verified principal, or
		// the inbound credential itself in auto mode), so the account axis is
		// the target. Two requests sharing one principal but carrying
		// different upstream credentials are the same caller by definition.
		return "inbound:" + target + "\x00" + string(protocol)
	case policy.Secret != nil:
		if _, dynamic := policy.Secret.(auth.DynamicSecretSource); dynamic {
			return "dynamic:" + digest(dynamicSpec)
		}
		// A frozen source never fails; a hand-built one that does binds the
		// target alone rather than silently pretending to a credential.
		value, err := policy.Secret.Secret(context.Background())
		if err != nil {
			return "unresolved:" + digest()
		}
		return "static:" + digest(value)
	case policy.Signer != nil:
		// An external signer exposes no stable secret bytes to hash: its
		// identity is the target it signs for.
		return "signer:" + digest()
	default:
		return "none:" + digest()
	}
}

// lenPrefixed encodes one string as 8-byte big-endian length followed by its
// bytes, so no concatenation of fields is ambiguous.
func lenPrefixed(s string) []byte {
	out := make([]byte, 8+len(s))
	binary.BigEndian.PutUint64(out, uint64(len(s)))
	copy(out[8:], s)
	return out
}

// scopeTag derives one 16-byte inner scope tag for a domain.
func scopeTag(scopeKey []byte, domain byte, fields ...string) (tag [EnvelopeScopeTagSize]byte) {
	h := hmac.New(sha256.New, scopeKey)
	h.Write([]byte{domain, 0x00})
	for _, field := range fields {
		h.Write(lenPrefixed(field))
	}
	copy(tag[:], h.Sum(nil))
	return tag
}

// InnerTags derives the three split inner tags for this scope. They are inside
// the ciphertext and are verified only after the outer MAC passes.
func (s ExchangeScope) InnerTags(scopeKey []byte) (principal, account, target [EnvelopeScopeTagSize]byte) {
	principal = scopeTag(scopeKey, 'p', s.Principal)
	account = scopeTag(scopeKey, 'a', s.AccountDomain)
	target = scopeTag(scopeKey, 't', string(s.UpstreamProtocol), s.TargetCompat)
	return principal, account, target
}

// prefixDigestDomain separates the prefix digest from every other hash.
const prefixDigestDomain = "acs-prefix-v2\x00"

// ComputePrefixDigest binds an envelope to the visible history that precedes
// turn k. It excludes proxy reasoning carriers and synthetic thinking parts
// (CanonicalReasoning, CanonicalThinkingPart), cache-control markers (the IR
// never carries them this far: decoders record and drop them), and transient
// upstream-only response item ids, so key rotation, reference-handle
// re-sealing, synthetic markers, and cache-breakpoint moves never alter the
// digest of the same visible history. Binding only history BEFORE turn k keeps
// retries and post-turn forks valid while an altered preceding history loses.
// The second return is the number of bytes hashed, the work a caller charges to
// the envelope work budget so repeated digests cannot amplify a request.
func ComputePrefixDigest(request *CanonicalRequest, k int) ([]byte, int, error) {
	if request == nil {
		return nil, 0, fmt.Errorf("prefix digest: no request")
	}
	if k < 0 || k > len(request.Turns) {
		return nil, 0, fmt.Errorf("prefix digest: turn %d out of range (%d turns)", k, len(request.Turns))
	}

	system := make([]any, 0)
	// Only history before turn k: a mid-conversation system turn after the
	// envelope's position must not invalidate it (retries and post-turn forks
	// stay valid).
	for _, turn := range request.Turns[:k] {
		if turn.Role == CanonicalSystem || turn.Role == CanonicalDeveloper {
			projected, err := projectTurnForPrefix(turn)
			if err != nil {
				return nil, 0, err
			}
			system = append(system, projected)
		}
	}

	tools := make([]any, 0, len(request.Tools))
	for _, tool := range request.Tools {
		schema, err := CanonicalJSONMember(tool.JSONSchema)
		if err != nil {
			// An absent schema is the documented empty object.
			schema = map[string]any{}
		}
		strict := false
		if tool.Strict != nil {
			strict = *tool.Strict
		}
		tools = append(tools, map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
			"schema":      schema,
			"strict":      strict,
		})
	}

	turns := make([]any, 0, k)
	for _, turn := range request.Turns[:k] {
		projected, err := projectTurnForPrefix(turn)
		if err != nil {
			return nil, 0, err
		}
		turns = append(turns, projected)
	}

	h := sha256.New()
	domain := []byte(prefixDigestDomain)
	h.Write(domain)
	work := len(domain)
	for _, section := range []any{system, tools, turns} {
		encoded, err := CanonicalJSONValue(section)
		if err != nil {
			return nil, 0, fmt.Errorf("prefix digest: %w", err)
		}
		prefixed := lenPrefixed(string(encoded))
		h.Write(prefixed)
		work += len(prefixed)
	}
	return h.Sum(nil), work, nil
}

// projectTurnForPrefix encodes one turn for the prefix digest.
func projectTurnForPrefix(turn CanonicalTurn) (map[string]any, error) {
	parts := make([]any, 0, len(turn.Parts))
	for _, part := range turn.Parts {
		projected, keep, err := projectPartForPrefix(part)
		if err != nil {
			return nil, err
		}
		if keep {
			parts = append(parts, projected)
		}
	}
	return map[string]any{"role": string(turn.Role), "parts": parts}, nil
}

// projectPartForPrefix encodes one content part, dropping proxy-owned carriers
// and provider reasoning. Transient upstream-only response item ids are not
// included; semantic call ids are.
func projectPartForPrefix(part CanonicalPart) (any, bool, error) {
	switch p := part.(type) {
	case CanonicalReasoning, CanonicalThinkingPart:
		return nil, false, nil
	case CanonicalText:
		return map[string]any{"type": "text", "text": p.Text}, true, nil
	case CanonicalRefusal:
		return map[string]any{"type": "refusal", "text": p.Text}, true, nil
	case CanonicalImage:
		return map[string]any{"type": "image", "media_type": p.MediaType, "url": p.URL, "base64": p.Base64, "detail": p.Detail}, true, nil
	case CanonicalDocument:
		return map[string]any{"type": "document", "media_type": p.MediaType, "url": p.URL, "base64": p.Base64, "file_id": p.FileID, "filename": p.Filename}, true, nil
	case CanonicalFunctionCall:
		arguments, err := CanonicalJSONMember(p.Arguments)
		if err != nil {
			return nil, false, fmt.Errorf("prefix digest: call arguments: %w", err)
		}
		return map[string]any{
			"type":      "call",
			"call_id":   p.CallID,
			"name":      p.Name,
			"namespace": p.Namespace,
			"arguments": arguments,
		}, true, nil
	case CanonicalFunctionResult:
		parts := make([]any, 0, len(p.Parts))
		for _, nested := range p.Parts {
			projected, keep, err := projectPartForPrefix(nested)
			if err != nil {
				return nil, false, err
			}
			if keep {
				parts = append(parts, projected)
			}
		}
		return map[string]any{"type": "result", "call_id": p.CallID, "is_error": p.IsError, "parts": parts}, true, nil
	default:
		return nil, false, fmt.Errorf("prefix digest: unhandled part type %T", part)
	}
}
