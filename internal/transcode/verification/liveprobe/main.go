// Command liveprobe runs budgeted, free-tier-only probes of real transcode
// request/response pipelines against genuine endpoints and records redacted
// observation fixtures.
//
//	liveprobe -credentials <auth.json> [-endpoint name] [-probe name] [-budget N] [-allow-copilot N] [-out dir]
//
// Never invoked by tests or CI. All configuration comes from CLI flags.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type options struct {
	credentials  string
	endpoint     string
	probe        string
	budget       int
	allowCopilot int
	gateway      string
	outDir       string
	timeout      time.Duration
	list         bool
	dryRun       bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, overrides map[endpointClass]string) int {
	var o options
	flags := flag.NewFlagSet("liveprobe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.credentials, "credentials", "", "path to opencode auth.json (keys are read, never logged or written)")
	flags.StringVar(&o.endpoint, "endpoint", "", "filter by endpoint class substring")
	flags.StringVar(&o.probe, "probe", "", "filter by probe name substring")
	flags.IntVar(&o.budget, "budget", 5, "maximum number of outbound HTTP requests")
	flags.IntVar(&o.allowCopilot, "allow-copilot", 0, "explicit request cap for scarce GitHub Copilot quota")
	flags.StringVar(&o.gateway, "gateway", "http://127.0.0.1:11239/nvidia", "loopback URL prefix of the operator gateway for nvidia-chat")
	flags.StringVar(&o.outDir, "out", "", "directory to write redacted observation JSON fixtures")
	flags.DurationVar(&o.timeout, "timeout", 60*time.Second, "per-request HTTP timeout")
	flags.BoolVar(&o.list, "list", false, "list configured probes without making network calls")
	flags.BoolVar(&o.dryRun, "dry-run", false, "render probes and check safety guards without making network calls")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "liveprobe: unexpected positional arguments")
		return 2
	}

	selected := filterProbes(builtInProbes(), o.endpoint, o.probe)
	if len(selected) == 0 {
		fmt.Fprintln(stderr, "liveprobe: no probes matched filters")
		return 2
	}
	if o.list {
		for _, p := range selected {
			fmt.Fprintf(stdout, "%-48s %-22s %-20s %s\n", p.name, p.endpoint, p.direction, p.model)
		}
		return 0
	}

	g, err := newGuard(o.budget, o.allowCopilot, o.gateway)
	if err != nil {
		fmt.Fprintf(stderr, "liveprobe: %v\n", err)
		return 2
	}
	g.baseOverrides = overrides

	creds, err := loadCredentials(o.credentials)
	if err != nil {
		fmt.Fprintf(stderr, "liveprobe: %v\n", err)
		return 2
	}

	if o.dryRun {
		for _, p := range selected {
			if err := g.validateTarget(p.endpoint, p.model); err != nil {
				fmt.Fprintf(stderr, "dry-run skip %s: %v\n", p.name, err)
				continue
			}
			body, losses, err := p.buildBody(p.model)
			if err != nil {
				fmt.Fprintf(stderr, "dry-run render failed %s: %v\n", p.name, err)
				return 1
			}
			fmt.Fprintf(stdout, "dry-run ok %s (%s, %d bytes, %d losses)\n", p.name, p.endpoint, len(body), len(losses))
		}
		return 0
	}

	if o.outDir != "" {
		if err := os.MkdirAll(o.outDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "liveprobe: mkdir %s: %v\n", o.outDir, err)
			return 2
		}
	}

	client := &http.Client{Timeout: o.timeout}
	hadFailure := false
	for _, p := range selected {
		if err := g.validateTarget(p.endpoint, p.model); err != nil {
			fmt.Fprintf(stderr, "skip %s: %v\n", p.name, err)
			continue
		}
		body, losses, err := p.buildBody(p.model)
		if err != nil {
			fmt.Fprintf(stderr, "render %s: %v\n", p.name, scrub(err.Error(), creds.secrets, 256))
			hadFailure = true
			continue
		}
		status, respBody, err := sendRequest(ctx, client, g, p.endpoint, p.model, body, creds)
		if err != nil {
			fmt.Fprintf(stderr, "request %s: %v\n", p.name, scrub(err.Error(), creds.secrets, 256))
			hadFailure = true
			continue
		}
		var decodeErr error
		if status >= 200 && status < 300 && p.decodeResp != nil {
			decodeErr = p.decodeResp(respBody)
		}
		obs := buildObservation(time.Now(), p, status, respBody, losses, decodeErr, creds.secrets)
		encoded, err := json.MarshalIndent(obs, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "marshal %s: %v\n", p.name, err)
			hadFailure = true
			continue
		}
		encoded = append(encoded, '\n')
		if o.outDir != "" {
			dest := filepath.Join(o.outDir, p.name+".json")
			if err := os.WriteFile(dest, encoded, 0o644); err != nil {
				fmt.Fprintf(stderr, "write %s: %v\n", dest, err)
				hadFailure = true
				continue
			}
			fmt.Fprintf(stdout, "%s -> status=%d accepted=%v wrote=%s\n", p.name, obs.HTTPStatus, obs.Accepted, dest)
		} else {
			stdout.Write(encoded)
		}
	}
	if hadFailure {
		return 1
	}
	return 0
}

func filterProbes(all []probeSpec, epFilter, probeFilter string) []probeSpec {
	var out []probeSpec
	for _, p := range all {
		if epFilter != "" && !strings.Contains(string(p.endpoint), epFilter) {
			continue
		}
		if probeFilter != "" && !strings.Contains(p.name, probeFilter) {
			continue
		}
		out = append(out, p)
	}
	return out
}
