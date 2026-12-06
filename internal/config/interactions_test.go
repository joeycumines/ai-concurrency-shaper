package config

import (
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestInteractionsFlags(t *testing.T) {
	resolve := func(args ...string) (*Config, error) {
		cfg, err := Parse(append([]string{"-upstream", "https://api.example.com", "-name", "p"}, args...))
		if err == nil {
			err = cfg.ResolveAndValidate()
		}
		return cfg, err
	}
	cfg, err := resolve(
		"-model-table", "ia@p=ia-wire;via=interactions", "-model-table", "c@p=c-wire;via=chat",
		"-native-route", "interactions@/v1beta/interactions",
		"-transcode-route", "interactions@/v1beta/interactions=chat-completions@/v1/chat/completions",
		"-transcode-route", "responses@/v1/responses=interactions@/v1beta/interactions",
	)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers[0]
	if n := p.NativeRoutes(); len(n) != 1 || n[0].Protocol != transcode.NativeInteractions || n[0].ModelMap.Exact["ia"].Via != transcode.NativeInteractions {
		t.Errorf("native routes %+v", n)
	}
	if m := p.TranscodeMappings(); len(m) != 2 || m[0].ClientProtocol != transcode.ClientInteractions || m[1].UpstreamProtocol != transcode.UpstreamInteractions {
		t.Errorf("mappings %+v", m)
	}
	// Two targets on a route need a model that selects each.
	if _, err := resolve(
		"-model-table", "c@p=c-wire;via=chat", "-transcode-responses-chat",
		"-transcode-route", "responses@/v1/responses=interactions@/v1beta/interactions",
	); err == nil {
		t.Error("an interactions target no model can select was accepted")
	}
	if _, err := resolve("-transcode-route", "interactions@/v1beta/interactions=interactions@/v1beta/interactions"); err == nil {
		t.Error("a direction to itself was accepted as a conversion")
	}
}
