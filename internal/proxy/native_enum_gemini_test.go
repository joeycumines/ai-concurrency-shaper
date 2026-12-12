package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// The Gemini endpoint admits both ProtoJSON field spellings on native
// routes. The enum option must apply to either spelling on both operations,
// and a denied rewrite must stop before contacting the upstream.
func TestProxyNativeGeminiEnumFieldNames(t *testing.T) {
	schema := nativeEnumSchema(300)
	for _, operation := range []string{"generateContent", "streamGenerateContent"} {
		for _, declarationsKey := range []string{"functionDeclarations", "function_declarations"} {
			for _, parametersKey := range []string{"parametersJsonSchema", "parameters_json_schema"} {
				for _, policy := range []struct {
					name     string
					enabled  bool
					approved bool
				}{
					{name: "off"},
					{name: "denied", enabled: true},
					{name: "approved", enabled: true, approved: true},
				} {
					t.Run(operation+"/"+declarationsKey+"/"+parametersKey+"/"+policy.name, func(t *testing.T) {
						up := &nativeUpstream{response: `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`}
						if operation == "streamGenerateContent" {
							up.sse = "data: " + up.response + "\n\n"
						}
						nr := NativeRoute{
							RouteKey:      geminiNativeRouteKey(t),
							Protocol:      transcode.NativeGemini,
							ModelMap:      nativeGeminiModelMap(),
							TruncateEnums: policy.enabled,
							LossPolicy:    transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{}},
						}
						if policy.approved {
							nr.LossPolicy.Allowed[transcode.FeatureToolSchemaEnumSize] = struct{}{}
						}
						p, _ := newNativeProxy(t, up, nr)
						body := fmt.Sprintf("{\n  \"contents\" : [{\"role\":\"user\",\"parts\":[{\"text\":\"choose <&>\"}]}],\n  \"tools\" : [{%q : [{\"name\":\"pick\",\"description\":\"Choose a value.\",%q : %s}]}]\n}", declarationsKey, parametersKey, schema)
						requestPath := "/v1beta/models/fake-gemini:" + operation
						if operation == "streamGenerateContent" {
							requestPath += "?alt=sse"
						}
						rec := postNative(t, p, requestPath, body)
						if policy.enabled && !policy.approved {
							if rec.Code != http.StatusBadRequest {
								t.Fatalf("status = %d, want local 400: %s", rec.Code, rec.Body.String())
							}
							path := fmt.Sprintf("tools[].%s[].%s.enum", declarationsKey, parametersKey)
							if !strings.Contains(rec.Body.String(), string(transcode.FeatureToolSchemaEnumSize)) || !strings.Contains(rec.Body.String(), path) {
								t.Fatalf("refusal must name feature and field path: %s", rec.Body.String())
							}
							if path, _, _ := up.got(); path != "" {
								t.Fatalf("refused request reached upstream at %s", path)
							}
							return
						}
						if rec.Code != http.StatusOK {
							t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
						}
						wantBody := body
						if policy.enabled {
							wantBody = strings.Replace(body, schema, nativeEnumSchema(250), 1)
						}
						if up.gotBody() != wantBody {
							t.Fatal("upstream request differs beyond the approved schema span")
						}
						if path, _, _ := up.got(); path != "/v1beta/models/wire-gemini:"+operation {
							t.Fatalf("upstream path = %s, want rewritten model with operation preserved", path)
						}
						wantResponse := up.response
						if operation == "streamGenerateContent" {
							wantResponse = up.sse
						}
						if rec.Body.String() != wantResponse {
							t.Fatalf("native response changed: %s", rec.Body.String())
						}
					})
				}
			}
		}
	}
}

func TestProxyNativeGeminiEnumAliasesRejectDuplicateKeys(t *testing.T) {
	for _, tools := range []string{
		`[{"function_declarations":[],"function_declarations":[]}]`,
		`[{"function_declarations":[{"name":"pick","parameters_json_schema":{},"parameters_json_schema":{}}]}]`,
	} {
		up := &nativeUpstream{response: `{}`}
		nr := NativeRoute{
			RouteKey:      geminiNativeRouteKey(t),
			Protocol:      transcode.NativeGemini,
			ModelMap:      nativeGeminiModelMap(),
			TruncateEnums: true,
			LossPolicy:    transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{transcode.FeatureToolSchemaEnumSize: {}}},
		}
		p, _ := newNativeProxy(t, up, nr)
		rec := postNative(t, p, "/v1beta/models/fake-gemini:generateContent",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":`+tools+`}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "duplicate JSON key") {
			t.Fatalf("status = %d, body = %s, want duplicate-key refusal", rec.Code, rec.Body.String())
		}
		if path, _, _ := up.got(); path != "" {
			t.Fatalf("duplicate-key request reached upstream at %s", path)
		}
	}
}
