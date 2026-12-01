package router_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/router"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// A suite routes by the body's model on whatever path its providers serve.
func TestCatalogSuite_RoutesEveryPathItsProvidersServe(t *testing.T) {
	var got string
	target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.URL.Path + " " + string(body)
	})
	routes := map[transcode.RouteKey]struct{}{
		{Method: http.MethodPost, Path: "/v1beta/interactions"}: {},
		{Method: http.MethodPost, Path: "/custom/ask"}:          {},
	}
	h := router.NewCatalogSuiteHandler(router.SuiteConfig{
		Name: "s", Strict: true,
		ModelRoutes: []router.ModelRoute{{Model: "m", Handler: target, SupportedRoutes: routes}},
	})
	for path, want := range map[string]int{"/v1beta/interactions": 200, "/custom/ask": 200, "/custom/other": 404} {
		got = ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"m"}`)))
		if rec.Code != want || (want == 200) != (got == path+` {"model":"m"}`) {
			t.Errorf("%s: status %d, target received %q", path, rec.Code, got)
		}
	}
}

// A non-strict suite forwards a model it does not know to its one provider on
// every path: which paths exist is the upstream's to say.
func TestCatalogSuite_FallbackForwardsUnmappedPaths(t *testing.T) {
	var got string
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.URL.Path + " " + string(body)
	})
	for _, strict := range []bool{false, true} {
		h := router.NewCatalogSuiteHandler(router.SuiteConfig{Name: "s", Strict: strict, Fallback: fallback})
		for _, path := range []string{"/v1/messages/count_tokens", "/v1/messages", "/v1/responses", "/custom"} {
			got = ""
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"x"}`)))
			if forwarded := got == path+` {"model":"x"}`; forwarded == strict || (rec.Code == http.StatusOK) == strict {
				t.Errorf("strict=%v %s: status %d, forwarded %q", strict, path, rec.Code, got)
			}
		}
	}
}
