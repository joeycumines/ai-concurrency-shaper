package transcode

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// readRequestBody reads and bounds the client request body.
var errRequestBodyTooLarge = errors.New("request body too large")

// errDecodedRequestTooLarge marks a decoded/rendered request that amplified
// beyond the decoded-request body limit. It renders as 413 RequestEntityTooLarge
// in the client dialect, not the generic conversion 400.
var errDecodedRequestTooLarge = errors.New("decoded request exceeds the decoded-request body limit")

// errEchoTooLarge marks a Responses request whose echo exceeds the echo
// bound (checkEchoSize): the echo renders into every response envelope at up
// to 6x JSON escaping, so it is bounded as a fail-closed resource limit. It
// renders as 413 like the decoded-request bound.
var errEchoTooLarge = errors.New("responses request echo exceeds the echo body limit")

func (h *TranscodeHandler) readRequestBody(r *http.Request) ([]byte, error) {
	limit := h.cfg.BodyLimits.AcceptedRequestBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errRequestBodyTooLarge
	}
	return body, nil
}

// convertRequest decodes the source request into the canonical IR and renders
// the target request body, building the exchange context.
func (h *TranscodeHandler) convertRequest(
	r *http.Request,
	body []byte,
) ([]byte, *ExchangeContext, error) {
	policy := h.cfg.Mapping.LossPolicy
	mapping := h.cfg.Mapping

	// Extract the client credential once, before conversion: the same value
	// authenticates the target request and binds reasoning envelopes to the
	// client that supplied it. The value is held only on the exchange.
	var inbound Credential
	if mapping.Auth.ForwardsInbound() {
		var err error
		inbound, err = ExtractInboundCredential(r.Header)
		if err != nil {
			return nil, nil, err
		}
		if inbound.Value == "" {
			return nil, nil, fmt.Errorf("%w: no inbound credential was supplied", errAuthInboundCredential)
		}
	}

	// The principal is the verified identity when the pre-admission gate ran;
	// otherwise a forwarded inbound credential names the caller, and a
	// provider-keyed route is one shared trust domain.
	principal := PrincipalFromContext(r.Context())
	if principal == "" && mapping.Auth.ForwardsInbound() {
		principal = "inbound:" + inbound.Value
	}

	context := &ExchangeContext{
		IDs:          NewExchangeIDs(),
		LossPolicy:   policy,
		Capabilities: mapping.ChatCapabilities,
		// Stream intent precedence: the request body's
		// stream field, when explicitly present, is authoritative; only when
		// absent does the client Accept header select the representation
		// (parsed below with full media-range and q-value semantics — q=0
		// excludes, malformed ranges are ignored). The response media type
		// must agree with the resolved intent.
		StreamIntent:                     AcceptIsEventStream(r.Header.Get("Accept")),
		GeminiSignatures:                 h.cfg.GeminiSignatures,
		GeminiSignatureScope:             h.cfg.GeminiSignatureScope,
		ReasoningCodec:                   h.pinReasoningCodec(),
		GeminiSignaturePlaceholder:       mapping.GeminiSignaturePlaceholder,
		AnthropicBlockBinding:            mapping.AnthropicBlockBinding,
		ResponsesReasoningIDPolicy:       mapping.ResponsesReasoningIDPolicy,
		ExcludeEncryptedReasoningInclude: mapping.ExcludeEncryptedReasoningInclude,
		inboundCredential:                inbound,
		envelopeObserver:                 h.cfg.EnvelopeObserver,
		transformationObserved:           h.cfg.TransformationObserver,
	}
	context.continuityMappingKey = h.continuityMappingKey(principal)
	// The thinking-run cascade repairs Anthropic linkage gaps only.
	if mapping.UpstreamProtocol == UpstreamMessages {
		context.AnthropicThinkingCascade = mapping.AnthropicThinkingCascade
		if context.AnthropicThinkingCascade == "" {
			context.AnthropicThinkingCascade = "prune-prefix"
		}
	}

	// Resolve the client model through the mapping once the decoded request
	// reveals it. The client-facing alias is returned in the response; the
	// upstream model is used on the outbound request. Profile-aware
	// resolution: if the client model matches a profile name, use the
	// profile's model and tier; otherwise fall through to ModelMap.Resolve.
	resolveMapped := func(clientModel string, report *ConversionReport) error {
		// Try profile resolution first.
		if profileModel, profileTier, ok := h.cfg.Mapping.ProfileMap.ResolveProfile(clientModel); ok {
			// Profile found. Resolve the profile's target model through ModelMap.
			mappingModel, err := h.cfg.Mapping.ModelMap.Resolve(profileModel)
			if err != nil {
				return fmt.Errorf("profile %q targets unmapped model %q: %w", clientModel, profileModel, err)
			}
			// Profile model is mapped. Record Note if tier collapsed.
			if profileTier != "" && mappingModel.ReasoningTier != "" && profileTier != mappingModel.ReasoningTier {
				if err := report.Note(
					FeatureProfileRouting,
					"model",
					fmt.Sprintf("profile %q requested tier %q but model mapping pins tier %q", clientModel, profileTier, mappingModel.ReasoningTier),
				); err != nil {
					return err
				}
				context.ResolvedReasoningTier = mappingModel.ReasoningTier
			} else if profileTier != "" {
				context.ResolvedReasoningTier = profileTier
			} else {
				context.ResolvedReasoningTier = mappingModel.ReasoningTier
			}
			context.RequestedClientModel = clientModel
			context.UpstreamModel = mappingModel.UpstreamModel
			context.ModelMaxOutputTokens = mappingModel.MaxOutput
			resolveExchangeScope(context, mapping, h.accountDomain, principal, mappingModel)
			return nil
		}
		// No profile match. Fall through to ModelMap.Resolve.
		mappingModel, err := h.cfg.Mapping.ModelMap.Resolve(clientModel)
		if err != nil {
			return err
		}
		context.RequestedClientModel = mappingModel.ClientResponseModel
		context.UpstreamModel = mappingModel.UpstreamModel
		context.ResolvedReasoningTier = mappingModel.ReasoningTier
		context.ModelMaxOutputTokens = mappingModel.MaxOutput
		resolveExchangeScope(context, mapping, h.accountDomain, principal, mappingModel)
		return nil
	}
	// A Gemini upstream carries the model in the URL path, so the resolved
	// model must be a bare id. Identity mapping passes the client's own
	// spelling through (the Gemini SDK writes "models/gemini-2.5-pro"), so
	// the check runs on the resolved model and fails the request as a
	// conversion error naming the model, never as an opaque URL-build fault.
	resolveModel := func(clientModel string, report *ConversionReport) error {
		if err := resolveMapped(clientModel, report); err != nil {
			return err
		}
		if mapping.UpstreamProtocol == UpstreamGemini && !ValidCatalogIdent(context.UpstreamModel) {
			return fmt.Errorf(
				"model %q resolves to upstream model %q, which is not a bare Gemini model id (no models/ prefix, no '/' or ':')",
				clientModel,
				context.UpstreamModel,
			)
		}
		context.GeminiSignatureScope = h.cfg.GeminiSignatures.ExchangeScope(h.cfg.GeminiSignatureScope, context.reasoningScope())
		return nil
	}

	// Query selection and its loss report share one policy with outbound
	// URL construction, so a reported drop cannot still reach the upstream.
	_, queryReport, err := h.mappedClientQuery(r)
	if err != nil {
		return nil, nil, err
	}

	switch mapping.ClientProtocol {
	case ClientResponses:
		result, echo, err := DecodeResponsesRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		// The request body's stream field, when explicitly present, is
		// authoritative over the Accept header: an
		// explicit stream:false is never merged into streaming.
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		// Write the resolved intent back into the canonical request so the
		// upstream renderer emits the stream value matching the negotiated
		// mode: an Accept-only stream request must not
		// ask the upstream for JSON while the handler expects SSE.
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.OriginalResponsesRequest = echo
		context.ToolNames = result.ToolNames
		result.Request.ClientModel = context.UpstreamModel

		// Opt-in continuity (statefulness decision: OFF by default — a nil
		// store skips this entirely and previous_response_id keeps its
		// existing observable loss at render). When the store is set and
		// the request carries a previous_response_id, resolve the retained
		// conversation and prepend it ahead of the request's own turns; a
		// miss (unknown, expired, or foreign id) falls through to the
		// existing loss, never a failure.
		if h.cfg.Continuity != nil && echo.PreviousResponseID != nil &&
			*echo.PreviousResponseID != "" {
			if _, err := h.continueFrom(*echo.PreviousResponseID, &result, context); err != nil {
				return nil, nil, err
			}
		}
		// The retained chain must include the reconstructed history, so the
		// record call in convertResponse stores the post-merge turns.
		context.RequestTurns = inheritedTurns(result)

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for responses client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientMessages:
		result, err := DecodeMessagesRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		// The request body's stream field, when explicitly present, is
		// authoritative over the Accept header: an
		// explicit stream:false is never merged into streaming.
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		// Write the resolved intent back into the canonical request so the
		// upstream renderer emits the stream value matching the negotiated
		// mode: an Accept-only stream request must not
		// ask the upstream for JSON while the handler expects SSE.
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.OriginalMessagesRequest = &MessagesRequestContext{
			MaxTokens: derefInt(result.Request.MaxOutputTokens),
			Metadata:  result.Request.Metadata,
		}
		result.Request.ClientModel = context.UpstreamModel

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for messages client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientGemini:
		match, ok := MatchGeminiRequestPath(r.Method, r.URL.Path)
		if !ok {
			return nil, nil, errors.New("request path does not match a Gemini generateContent route")
		}
		if err := geminiClientQuery(match, r.URL.RawQuery); err != nil {
			return nil, nil, err
		}
		result, facts, err := DecodeGeminiRequest(body, policy, mapping.UpstreamProtocol)
		if err != nil {
			return nil, nil, err
		}
		if err := geminiBodyModel(facts, match.Model, &result.Report); err != nil {
			return nil, nil, err
		}
		// The route alone selects the representation: streamGenerateContent
		// streams and generateContent returns JSON, whatever the Accept header
		// says.
		stream := match.Operation == GeminiStream
		context.StreamIntent = stream
		result.Request.Stream = stream
		if err := resolveModel(match.Model, &result.Report); err != nil {
			return nil, nil, err
		}
		context.GeminiIncludeThoughts = facts.IncludeThoughts
		context.RequestTurns = result.Request.Turns
		result.Request.ClientModel = context.UpstreamModel

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(
				result.Request,
				context,
				h.cfg.Mapping.ChatCapabilities,
			)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamInteractions:
			rendered, report, err = RenderInteractionsRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf(
				"unsupported upstream protocol %q for gemini client",
				mapping.UpstreamProtocol,
			)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	case ClientInteractions:
		result, facts, err := DecodeInteractionsRequest(body, policy)
		if err != nil {
			return nil, nil, err
		}
		if result.StreamSet {
			context.StreamIntent = result.Request.Stream
		}
		result.Request.Stream = context.StreamIntent
		if err := resolveModel(result.Request.ClientModel, &result.Report); err != nil {
			return nil, nil, err
		}
		context.GeminiIncludeThoughts = facts.Summaries
		context.NoStore = facts.NoStore
		result.Request.ClientModel = context.UpstreamModel
		if facts.Previous != "" {
			found, err := h.continueFrom(facts.Previous, &result, context)
			if err != nil {
				return nil, nil, err
			}
			if !found {
				if err := result.Report.Lose(policy, FeaturePreviousResponseID, "previous_interaction_id",
					"the stored conversation is not available here"); err != nil {
					return nil, nil, err
				}
			}
		}
		context.RequestTurns = inheritedTurns(result)

		if err := resolveReasoning(&result.Request, context, &result.Report); err != nil {
			return nil, nil, err
		}
		var rendered []byte
		var report ConversionReport
		switch mapping.UpstreamProtocol {
		case UpstreamChatCompletions:
			rendered, report, err = RenderChatRequest(result.Request, context, h.cfg.Mapping.ChatCapabilities)
		case UpstreamResponses:
			rendered, report, err = RenderResponsesRequest(result.Request, context)
		case UpstreamMessages:
			rendered, report, err = RenderMessagesRequest(result.Request, context)
		case UpstreamGemini:
			rendered, report, err = RenderGeminiRequest(result.Request, context)
		default:
			return nil, nil, fmt.Errorf("unsupported upstream protocol %q for interactions client", mapping.UpstreamProtocol)
		}
		if err != nil {
			return nil, nil, err
		}
		if err := h.checkDecodedRequestSize(rendered); err != nil {
			return nil, nil, err
		}
		report.Losses = append(report.Losses, result.Report.Losses...)
		report.Losses = append(report.Losses, queryReport.Losses...)
		h.logConversionReport(report, r, "request")
		return rendered, context, nil

	default:
		return nil, nil, fmt.Errorf("unknown client protocol %q", mapping.ClientProtocol)
	}
}

// continueFrom prepends the retained conversation a previous reply's id names.
// It reports whether one was found.
func (h *TranscodeHandler) continueFrom(previous string, result *DecodeResult, context *ExchangeContext) (bool, error) {
	if h.cfg.Continuity == nil {
		return false, nil
	}
	prior, depth, ok := resolveContinuityChain(h.cfg.Continuity, context.continuityMappingKey, previous)
	if !ok {
		return false, nil
	}
	merged := make([]CanonicalTurn, 0, len(prior)+len(result.Request.Turns))
	merged = append(merged, prior...)
	merged = append(merged, result.Request.Turns...)
	result.Request.Turns = merged
	// Record how much of the prefix is proxy-reconstructed, so the render's
	// request-side gates judge only the turns this request actually authored.
	result.Request.RetainedTurns = len(prior)
	context.RequestDepth = depth
	return true, continuityNote(&result.Report, depth, previous)
}

// sortedQueryNames returns the query parameter names in sorted order, so the
// per-parameter loss report and the unallowed-parameter rejection are
// deterministic regardless of map iteration order.
func sortedQueryNames(query url.Values) []string {
	names := make([]string, 0, len(query))
	for name := range query {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// mappedClientQuery selects the client parameters forwarded by this mapping
// and reports any approved drops. GenerateContent and Interactions have no
// mapping for client query controls; other targets forward allowed parameters.
// The configured upstream base query is independent and is always retained.
func (h *TranscodeHandler) mappedClientQuery(r *http.Request) (url.Values, ConversionReport, error) {
	var report ConversionReport
	clientQuery, err := upstreamClientQuery(r, h.cfg.Mapping.ClientProtocol)
	if err != nil {
		return nil, report, err
	}
	drop := h.cfg.Mapping.UpstreamProtocol == UpstreamGemini || h.cfg.Mapping.UpstreamProtocol == UpstreamInteractions
	for _, name := range sortedQueryNames(clientQuery) {
		if _, allowed := h.cfg.Mapping.AllowedClientQuery[name]; !allowed {
			return nil, report, fmt.Errorf(
				"%w %q is not allowed on transcoded routes",
				errClientQueryParameter,
				name,
			)
		}
		if drop {
			if err := report.Lose(
				h.cfg.Mapping.LossPolicy,
				FeatureGeminiClientQuery,
				"?"+name,
				"this allowed client query parameter has no target representation and is not forwarded to the "+string(h.cfg.Mapping.UpstreamProtocol)+" API",
			); err != nil {
				return nil, report, err
			}
		}
	}
	if drop {
		clientQuery = nil
	}
	return clientQuery, report, nil
}

// buildUpstreamRequest builds the outbound request: hop-by-hop sanitization,
// source auth stripping, target auth application, recomputed Content-Length,
// the outbound Accept rewritten to the negotiated stream mode, and the client
// context carried so downstream cancellation aborts upstream. The exchange
// context selects the URL shape (a Gemini upstream carries the model and
// operation in the path) and receives the dropped-client-query loss report.
func (h *TranscodeHandler) buildUpstreamRequest(
	r *http.Request,
	body []byte,
	context *ExchangeContext,
) (*http.Request, error) {
	clientQuery, _, err := h.mappedClientQuery(r)
	if err != nil {
		return nil, err
	}
	var targetURL *url.URL
	if h.cfg.Mapping.UpstreamProtocol == UpstreamGemini {
		// The Gemini GenerateContent API carries the model and operation in
		// the path; client query parameters were already validated and
		// recorded by mappedClientQuery in convertRequest.
		targetURL, err = BuildGeminiURL(h.cfg.Upstream, h.cfg.Mapping.UpstreamPath, context.UpstreamModel, context.StreamIntent)
		if err != nil {
			return nil, err
		}
	} else {
		targetURL, err = BuildMappedURL(
			h.cfg.Upstream,
			h.cfg.Mapping.UpstreamPath,
			clientQuery,
			h.cfg.Mapping.AllowedClientQuery,
		)
		if err != nil {
			return nil, err
		}
	}

	// The outbound request uses an explicit allowlist: NOTHING the client
	// sent is forwarded unless it is on the list.
	// Cookies, forwarding headers, range/conditional controls, idempotency
	// keys, source-provider controls, and unknown credential or extension
	// headers never reach the target provider; hop-by-hop and
	// transformed-representation metadata are structurally absent.
	headers := http.Header{}
	// The outbound Accept is rewritten to the representation actually
	// requested upstream: text/event-stream when the exchange streams,
	// otherwise application/json. The client's Accept describes its own
	// preferences, not the mode of the converted request, and must never
	// reach the target provider unnormalized.
	if context.StreamIntent {
		headers.Set("Accept", "text/event-stream")
	} else {
		headers.Set("Accept", "application/json")
	}
	headers.Set("Content-Type", "application/json")

	outReq, err := BuildConvertedRequest(r.Context(), r.Method, targetURL.String(), body, headers)
	if err != nil {
		return nil, err
	}

	// The inbound credential was extracted once, before conversion, so the
	// reasoning scope binding and the target request authenticate the same
	// bytes. ApplyTargetAuthentication strips and re-applies per policy.
	if err := ApplyTargetAuthentication(
		r.Context(),
		outReq,
		h.cfg.Mapping.UpstreamProtocol,
		h.cfg.Mapping.Auth,
		context.inboundCredential,
	); err != nil {
		return nil, err
	}
	// Authentication strips Anthropic-Beta before this point, so the merge
	// combines the exchange-required members with any a later stage set --
	// it never forwards the client's own betas, which the auth policy removed.
	mergeAnthropicBetas(outReq.Header, context.UpstreamAnthropicBetas)

	return outReq, nil
}

// pinReasoningCodec pins the fleet-wide keyring's current snapshot once per
// request, so request decoding, response conversion, and streaming seals all
// use one consistent key set even when a reload lands mid-request.
func (h *TranscodeHandler) pinReasoningCodec() *ReasoningCodec {
	mapping := h.cfg.Mapping
	if mapping.ReasoningKeyring != nil {
		if codec := mapping.ReasoningKeyring.Codec(mapping.ReasoningProviderKey); codec != nil {
			return codec
		}
	}
	return mapping.ReasoningCodec
}

// continuityMappingKey is the previous_response_id store key prefix for one
// caller: the provider mapping key plus the principal/account digest.
func (h *TranscodeHandler) continuityMappingKey(principal string) string {
	if h.cfg.Continuity == nil {
		return h.cfg.ContinuityKey
	}
	return h.cfg.ContinuityKey + "\x00" + h.cfg.Continuity.ScopeDigest(principal, h.accountDomain)
}

// resolveExchangeScope fills the single canonical scope every scoped store
// shares: the caller, the upstream account, and the target's compatibility.
func resolveExchangeScope(context *ExchangeContext, mapping Mapping, accountDomain, principal string, model ModelMapping) {
	context.ResolvedReasoningGroup = firstNonEmpty(model.ReasoningGroup, mapping.ReasoningGroup)
	context.ReasoningExchangeScope = ExchangeScopeFor(
		principal,
		accountDomain,
		mapping.UpstreamProtocol,
		context.UpstreamModel,
		context.ResolvedReasoningGroup,
	)
}

// mergeAnthropicBetas merges members into every existing Anthropic-Beta value,
// splitting on commas and deduplicating while preserving first occurrence. It
// runs after authentication stripped the client's header, so the members it
// preserves are those set by the exchange or a later stage.
func mergeAnthropicBetas(header http.Header, betas []string) {
	if len(betas) == 0 || header == nil {
		return
	}
	seen := make(map[string]bool)
	var merged []string
	add := func(raw string) {
		for _, member := range strings.Split(raw, ",") {
			member = strings.TrimSpace(member)
			if member == "" || seen[member] {
				continue
			}
			seen[member] = true
			merged = append(merged, member)
		}
	}
	for _, value := range header.Values("Anthropic-Beta") {
		add(value)
	}
	for _, beta := range betas {
		add(beta)
	}
	header.Del("Anthropic-Beta")
	if len(merged) > 0 {
		header.Set("Anthropic-Beta", strings.Join(merged, ","))
	}
}

// checkDecodedRequestSize rejects decoded requests that amplify beyond the
// decoded-request body limit (the decoded limit is separate
// from the accepted raw-body limit). The typed error renders as 413 in the
// client dialect, never the generic conversion 400.
func (h *TranscodeHandler) checkDecodedRequestSize(rendered []byte) error {
	limit := h.cfg.BodyLimits.DecodedRequestBytes
	if limit <= 0 {
		return nil
	}
	if int64(len(rendered)) > limit {
		return errDecodedRequestTooLarge
	}
	return nil
}

// inheritedTurns is the conversation a follow-up continues: this request's
// without the instructions that are scoped to it.
func inheritedTurns(result DecodeResult) []CanonicalTurn {
	turns, retained := result.Request.Turns, result.Request.RetainedTurns
	if result.InstructionTurns == 0 {
		return turns
	}
	return slices.Concat(turns[:retained], turns[retained+result.InstructionTurns:])
}
