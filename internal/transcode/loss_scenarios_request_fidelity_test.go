package transcode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

func lossScenariosRequestFidelity(t *testing.T) []lossScenario {
	return []lossScenario{
		{
			key:  FeatureDeveloperRole,
			perm: []Feature{FeatureDeveloperRole},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role:  CanonicalDeveloper,
						Parts: []CanonicalPart{CanonicalText{Text: "dev"}},
					}},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{})
				return report, err
			},
		},
		{
			key:  FeatureStructuredOutput,
			perm: []Feature{FeatureStructuredOutput},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role:  CanonicalUser,
						Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
					}},
					StructuredOutput: &CanonicalStructuredOutput{
						Name:   "s",
						Schema: json.RawMessage(`{"type":"object"}`),
					},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{})
				return report, err
			},
		},
		{
			key:  FeatureStructuredOutputStrictness,
			perm: []Feature{FeatureStructuredOutputStrictness},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role:  CanonicalUser,
						Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
					}},
					StructuredOutput: &CanonicalStructuredOutput{
						Name:   "response",
						Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"},"impossible":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
						Strict: true,
					},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{StructuredOutputs: true})
				return report, err
			},
		},
		{
			// A parallel-tools disable the target cannot express is a real loss
			// only when a tool call could actually happen: with no tools (or a
			// none choice) the client's setting is already satisfied and the
			// shape is a Note, which cannot satisfy this gated-loss scenario.
			key:  FeatureParallelToolCalls,
			perm: []Feature{FeatureParallelToolCalls},
			run: func(policy LossPolicy) (ConversionReport, error) {
				parallel := false
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role:  CanonicalUser,
						Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
					}},
					Tools: []CanonicalTool{{
						Name:       "f",
						JSONSchema: []byte(`{"type":"object"}`),
					}},
					ParallelTools: &parallel,
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{})
				return report, err
			},
		},
		{
			key:  FeatureStopSequences,
			perm: []Feature{FeatureStopSequences},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel:   "m",
					StopSequences: []string{"END"},
					Turns: []CanonicalTurn{{
						Role:  CanonicalUser,
						Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
					}},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderResponsesRequest(request, context)
				return report, err
			},
		},
		{
			key:  FeatureImageInput,
			perm: []Feature{FeatureImageInput},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role: CanonicalUser,
						Parts: []CanonicalPart{
							CanonicalText{Text: "see"},
							CanonicalImage{
								MediaType: "image/png",
								URL:       "https://example.test/x.png",
							},
						},
					}},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{})
				return report, err
			},
		},
		{
			key:  FeatureDocumentInput,
			perm: []Feature{FeatureDocumentInput},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role: CanonicalUser,
						Parts: []CanonicalPart{
							CanonicalText{Text: "see"},
							CanonicalDocument{
								MediaType: "application/pdf",
								URL:       "https://example.test/d.pdf",
							},
						},
					}},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(request, context, ChatCapabilities{})
				return report, err
			},
		},
		{
			key:  FeatureAuthenticatedThinking,
			perm: []Feature{FeatureAuthenticatedThinking},
			run: func(policy LossPolicy) (ConversionReport, error) {
				request := CanonicalRequest{
					ClientModel: "m",
					Turns: []CanonicalTurn{{
						Role:  CanonicalUser,
						Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
					}},
					Artifacts: SourceArtifacts{
						AnthropicThinkingBlocks: []json.RawMessage{json.RawMessage(`{"type":"thinking"}`)},
					},
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				var report ConversionReport
				err := RequirePortableArtifacts(request, policy, &report)
				return report, err
			},
		},
		{
			key:  FeatureReasoningPrincipalMismatch,
			perm: []Feature{FeatureReasoningPrincipalMismatch},
			run: func(policy LossPolicy) (ConversionReport, error) {
				scope := testEnvelopeScope()
				codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
				token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
				foreign := scope
				foreign.Principal = "user-b"
				context := testExchangeContext()
				context.LossPolicy = policy
				context.ReasoningCodec = codec
				context.ReasoningExchangeScope = foreign
				var report ConversionReport
				err := resolveReasoning(&CanonicalRequest{Turns: []CanonicalTurn{{
					Role:  CanonicalUser,
					Parts: []CanonicalPart{CanonicalReasoning{Token: token}},
				}}}, context, &report)
				return report, err
			},
		},
		{
			key:  FeatureUnsupportedEnvelopeVersion,
			perm: []Feature{FeatureUnsupportedEnvelopeVersion},
			run: func(policy LossPolicy) (ConversionReport, error) {
				scope := testEnvelopeScope()
				codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
				token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
				token = mutateEnvelope(t, token, func(raw []byte) { raw[len(EnvelopeFamily)] = 0x7f })
				context := testExchangeContext()
				context.LossPolicy = policy
				context.ReasoningCodec = codec
				context.ReasoningExchangeScope = scope
				var report ConversionReport
				err := resolveReasoning(&CanonicalRequest{Turns: []CanonicalTurn{{
					Role:  CanonicalUser,
					Parts: []CanonicalPart{CanonicalReasoning{Token: token}},
				}}}, context, &report)
				return report, err
			},
		},
		{
			key:  FeatureResponsesCompactionTrigger,
			perm: []Feature{FeatureResponsesCompactionTrigger},
			run: func(policy LossPolicy) (ConversionReport, error) {
				result, _, err := DecodeResponsesRequest(
					[]byte(`{"model":"m","input":[{"type":"compaction_trigger"}],"stream":false}`), policy)
				return result.Report, err
			},
		},
		{
			key:  FeatureResponsesConfigurationUpdate,
			perm: []Feature{FeatureResponsesConfigurationUpdate},
			run: func(policy LossPolicy) (ConversionReport, error) {
				result, _, err := DecodeResponsesRequest(
					[]byte(`{"model":"m","input":[{"type":"configuration_update","reasoning":{"effort":"high"}}],"stream":false}`), policy)
				return result.Report, err
			},
		},
		{
			key:  FeatureSubscriptionRequestControls,
			perm: []Feature{FeatureSubscriptionRequestControls},
			run: func(policy LossPolicy) (ConversionReport, error) {
				maxTokens := 16
				request := CanonicalRequest{
					Turns:           []CanonicalTurn{{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}}},
					MaxOutputTokens: &maxTokens,
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				context.subscriptionCredential = auth.ChatGPTCredential{AccessToken: "token"}
				_, report, err := RenderResponsesRequest(request, context)
				return report, err
			},
		},
		{
			key:  FeatureTopK,
			perm: []Feature{FeatureTopK},
			run: func(policy LossPolicy) (ConversionReport, error) {
				// top_k is carried by the Messages target, so the decoder stores
				// it and the CHAT renderer takes the loss: the decision belongs
				// to the target that cannot reproduce it.
				result, err := DecodeMessagesRequest([]byte(
					`{"model":"m","max_tokens":10,"top_k":5,"messages":[{"role":"user","content":"hi"}]}`,
				), policy)
				if err != nil {
					return result.Report, err
				}
				context := testExchangeContext()
				context.LossPolicy = policy
				_, report, err := RenderChatRequest(result.Request, context, ChatCapabilities{})
				return report, err
			},
		},
	}
}
