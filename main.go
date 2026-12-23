// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

// Command ai-concurrency-shaper is a stealth reverse proxy with bounded
// concurrency for configured routes.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/joeycumines/ai-concurrency-shaper/internal/config"
	"github.com/joeycumines/ai-concurrency-shaper/internal/journal"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/proxy"
	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
	"github.com/joeycumines/ai-concurrency-shaper/internal/router"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
	"github.com/joeycumines/ai-concurrency-shaper/internal/tui"
	"golang.org/x/mod/module"
)

// version can be set with -ldflags "-X main.version=..." for builds that need
// to override the module version. Otherwise -version reports the version Go
// recorded in the binary, which is what `go install module@version` embeds.
var version string

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := moduleReleaseVersion(info.Main.Version); v != "dev" {
			return v
		}
	}
	return "dev"
}

func moduleReleaseVersion(v string) string {
	if v == "" || v == "(devel)" || isDirtyVersion(v) || isPseudoVersion(v) {
		return "dev"
	}
	return v
}

// isPseudoVersion applies Go's own module pseudo-version grammar to versions
// reported by build info. An approximation previously accepted date-stamped
// prerelease tags and other non-pseudo versions, hiding genuine releases.
func isPseudoVersion(v string) bool {
	return module.IsPseudoVersion(v)
}

// isDirtyVersion reports whether Go's build info marked the main module dirty.
// A tagged build with uncommitted changes embeds +dirty (or +incompatible.dirty
// for a +incompatible tag), which is not a release version.
func isDirtyVersion(v string) bool {
	_, after, ok := strings.Cut(v, "+")
	if !ok {
		return false
	}
	for part := range strings.SplitSeq(after, ".") {
		if part == "dirty" {
			return true
		}
	}
	return false
}

func main() {
	if err := run(); err != nil {
		// Write fatal errors straight to stderr. In TUI mode run() may have
		// redirected the global log writer into the on-screen buffer, so the
		// error must be emitted explicitly to remain visible to the operator.
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		// GNU convention: usage errors (unknown flag, malformed command line)
		// exit 2 so callers can distinguish "bad invocation" from "runtime
		// failure", matching the pre-sectioned binary where the flag package
		// itself exited 2 on unparseable arguments.
		if errors.Is(err, config.ErrUsage) {
			fmt.Fprintf(os.Stderr, "run with -h for usage\n")
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// buildProvider assembles one provider's proxy from its resolved configuration:
// the per-provider request journal, metrics collector and upstream transport, plus
// the proxy itself wired onto them.
//
// The journal backs the TUI's Network inspection panel. Its capacity scales inversely with the body limit so the
// default worst-case memory footprint stays roughly bounded (~512 MiB) regardless
// of how large -retry-max-body-mb is configured.
func buildProvider(p *config.Provider) (*proxy.Proxy, *metrics.Collector, *journal.Journal, error) {
	maxBody := int64(p.RetryMaxBodyMB) << 20
	journalCap := 512
	if maxBody > 0 {
		if c := int((512 << 20) / (maxBody * 2)); c < journalCap {
			if c < 1 {
				c = 1
			}
			journalCap = c
		}
	}
	j := journal.New(journalCap, maxBody)

	met := metrics.NewCollector()
	tlsCfg, err := p.UpstreamTLSConfig()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("proxy config: %w", err)
	}
	transport := &http.Transport{
		ForceAttemptHTTP2:   p.ChatGPTProfile != "",
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: p.MaxIdleConnsPerHost(),
		IdleConnTimeout:     120 * time.Second,
		DisableKeepAlives:   p.DisableKeepAlives,
		TLSClientConfig:     tlsCfg,
	}
	if d := p.RCDialer(); d != nil {
		// Dial upstream connections through the RemoteControl.NetConn stream.
		transport.DialContext = d.DialContext
		if d.RemoteTerminate() {
			// TLS is terminated at the RC server: the returned connection
			// already carries the decrypted stream, so the transport must not
			// perform its own TLS handshake over it.
			transport.DialTLSContext = d.DialContext
		}
	}

	opts := []proxy.Option{
		proxy.WithUpstream(p.UpstreamURL()),
		proxy.WithMatcher(p.Matcher()),
		proxy.WithLimiter(p.DefaultLimiter()),
		proxy.WithMetrics(met),
		proxy.WithQueueTimeout(p.QueueTimeout),
		proxy.WithQueueDepthLimit(p.QueueDepth),
		proxy.WithQueueComments(p.QueueComments),
		proxy.WithGlobalLimiter(p.GlobalLimiter()),
		proxy.WithRouteLimiters(p.RouteLimiters()),
		proxy.WithMaxRetries(p.RetryMax),
		proxy.WithMaxBodyBytes(maxBody),
		proxy.WithRetryWaitMin(p.RetryWaitMin),
		proxy.WithRetryWaitMax(p.RetryWaitMax),
		proxy.WithRetryMinDelay(p.RetryMinDelay),
		proxy.WithRetrySkipOn429(p.RetrySkipOn429),
		proxy.WithCancelCooldown(p.CancelCooldown),
		proxy.WithFailureHold(p.FailureHold),
		proxy.WithAdaptiveHeadroom(p.AdaptiveHeadroom),
		proxy.WithAdaptiveHeadroomWindow(p.AdaptiveHeadroomWindow),
		proxy.WithLimitAll(p.LimitAll),
		proxy.WithAuthPolicy(p.AuthPolicy()),
		proxy.WithPrincipalResolver(p.PrincipalResolver()),
		proxy.WithTransport(transport),
		proxy.WithJournal(j),
		proxy.WithBreaker(p.Breaker()),
	}
	for _, tm := range p.TranscodeMappings() {
		opts = append(opts, proxy.WithTranscodeMapping(tm))
	}
	for _, nr := range p.NativeRoutes() {
		opts = append(opts, proxy.WithNativeRoutes(nr))
	}
	opts = append(opts, proxy.WithOpencodePreset(p.OpencodePreset()))
	opts = append(opts, proxy.WithNativeAnthropicBetas(nativeAnthropicBetas(p)))
	if catalog, ok := p.ModelCatalog(); ok {
		opts = append(opts, proxy.WithModelCatalog(catalog))
	}

	prx, err := proxy.New(opts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("proxy config: %w", err)
	}
	return prx, met, j, nil
}

// nativeAnthropicBetas names the Anthropic-Beta members a natively served
// Messages exchange on this provider requires. Authentication strips the
// client's own beta header, so a configured thinking block_binding would be
// unusable on a native Messages route without re-stating its beta.
func nativeAnthropicBetas(p *config.Provider) []string {
	if p.TranscodeAnthropicBlockBinding == "" || p.TranscodeAnthropicBlockBinding == "off" {
		return nil
	}
	return []string{transcode.ThinkingBindingBeta}
}

// logProviderConfig prints the resolved startup configuration for one provider.
// For a single provider this reproduces the legacy startup log lines exactly.
func logProviderConfig(pr *config.Provider) {
	patterns := pr.Patterns()
	if len(pr.Limits) > 0 {
		var parts []string
		for _, pat := range patterns {
			parts = append(parts, pat.String())
		}
		log.Printf("limiting %d route(s) at concurrency %d: %s",
			len(patterns), pr.Concurrency, strings.Join(parts, ", "))
	} else {
		log.Printf("auto-detecting LLM endpoints (%d patterns) at concurrency %d",
			len(patterns), pr.Concurrency)
	}
	if pr.GlobalConcurrency > 0 {
		log.Printf("global concurrency limit: %d", pr.GlobalConcurrency)
	}
	if pr.RetryMax != 0 {
		if pr.RetryMax < 0 {
			log.Printf("retry: unlimited (backoff %s–%s)", pr.RetryWaitMin, pr.RetryWaitMax)
		} else {
			log.Printf("retry: max %d attempts (backoff %s–%s)", pr.RetryMax, pr.RetryWaitMin, pr.RetryWaitMax)
		}
	}
	if breaker := pr.Breaker(); breaker != nil {
		log.Printf("circuit breaker: threshold=%d window=%s open-timeout=%s penalty=%s max-penalty=%s",
			pr.CBThreshold, pr.CBWindow, pr.CBOpenTimeout, pr.CBPenalty, pr.CBMaxPenalty)
	}
	if pr.RetryMinDelay > 0 {
		log.Printf("retry min delay: %s", pr.RetryMinDelay)
	}
	if pr.RetrySkipOn429 {
		log.Printf("retry skip 429: enabled")
	}
	if pr.ReleaseCooldown > 0 {
		log.Printf("release cooldown: %s", pr.ReleaseCooldown)
	}
	if pr.CancelCooldown > 0 {
		log.Printf("cancel cooldown: %s", pr.CancelCooldown)
	}
	if pr.FailureHold > 0 {
		// Hyphen-bound on purpose: the Logs tab's actionable-line heuristic
		// toasts whole-word "failure". "failure-hold" is one identifier (like
		// open-timeout=10s), which the classifier ignores — a space-separated
		// "failure hold: 2s" reads like prose and raised a false toast on every
		// TUI start. Keep the summary hyphen-bound.
		log.Printf("failure-hold: %s", pr.FailureHold)
	}
	if pr.AdaptiveHeadroom {
		log.Printf("adaptive headroom: enabled (window %s)", pr.AdaptiveHeadroomWindow)
	}
	if policy := pr.AuthPolicy(); policy != nil {
		// Hyphen-bound "auth-source"/"auth-mode" tokens keep the Logs-tab
		// classifier from reading these as actionable prose (same discipline
		// as failure-hold above). Only references are logged - never values.
		source := pr.AuthSource
		if pr.ChatGPTProfile != "" {
			source = "chatgpt:" + pr.ChatGPTProfile
		}
		if source == "" {
			source = "none"
		}
		log.Printf("upstream auth: auth-mode=%s auth-source=%s", policy.Mode, source)
	}
	if d := pr.RCDialer(); d != nil {
		// Hyphen-bound tokens, references only (no secret values), matching the
		// failure-hold/auth discipline above.
		log.Printf("rc-dial: rc-server=%s terminate-tls=%v", pr.RCServer, d.RemoteTerminate())
	}
	if pr.UpstreamCA != "" || pr.UpstreamInsecure || pr.UpstreamServerName != "" {
		// References only: whether a trust hook is configured, never the
		// material. -upstream-insecure is a deliberate operator choice, so the
		// line states it plainly rather than warning.
		trust := "system-roots"
		if pr.UpstreamCA != "" {
			trust = "custom-ca"
		}
		log.Printf("upstream-tls: trust=%s insecure=%v server-name=%s",
			trust, pr.UpstreamInsecure, pr.UpstreamServerName)
	}
	if mappings := pr.TranscodeMappings(); len(mappings) > 0 {
		var parts []string
		for _, m := range mappings {
			parts = append(parts, fmt.Sprintf("%s@%s=%s@%s",
				m.ClientProtocol, m.ClientRoute.Path,
				m.UpstreamProtocol, m.UpstreamPath))
		}
		log.Printf("transcode: %d route(s): %s", len(mappings), strings.Join(parts, ", "))
	}
	if routes := pr.NativeRoutes(); len(routes) > 0 {
		var parts []string
		for _, n := range routes {
			parts = append(parts, fmt.Sprintf("%s@%s", n.Protocol, n.RouteKey.Path))
		}
		log.Printf("native: %d route(s): %s", len(routes), strings.Join(parts, ", "))
	}
	if preset := pr.OpencodePreset(); preset.Enabled {
		host := ""
		if u := pr.UpstreamURL(); u != nil {
			host = u.Hostname()
		}
		log.Printf("opencode preset: provider %q emits the first-party request shape to upstream host %q", pr.EffectiveName(), host)
		// When the same mount also terminates upstream TLS at the RC server,
		// the first-party shape spans the handshake too — or it stays the
		// engine default, stated honestly when no client-hello spec is set.
		if d := pr.RCDialer(); d != nil && d.RemoteTerminate() {
			// Trim to match ParseClientHello semantics: a whitespace-only value
			// parses to nil (engine default), so it must not report the pairing.
			if strings.TrimSpace(pr.RCTargetClientHello) != "" {
				log.Printf("opencode preset: provider %q pairs first-party headers with the rc-dial client-hello fingerprint", pr.EffectiveName())
			} else {
				log.Printf("note: opencode preset for provider %q keeps the engine-default tls fingerprint (no -rc-target-client-hello; full-fidelity opencode fingerprinting needs a sesame-endpoint custom tls provider)",
					pr.EffectiveName())
			}
		}
	}
}

func logCatalogSuiteConfig(suite config.CatalogSuiteConfig, modelCount int) {
	format := string(suite.Format)
	if format == "" {
		format = "auto"
	}
	log.Printf("catalog suite: %s at %q: format=%s models=%d", suite.Name, suite.Prefix, format, modelCount)
}

// warnNoUpstreamAuth emits one honest startup line when multiple providers
// are configured without any upstream authentication: requests are forwarded
// verbatim, so each client must supply the correct provider credential.
// The wording deliberately avoids standalone warn/error/fail/timeout words so
// the Logs tab's actionable-line heuristic never toasts on it.
func warnNoUpstreamAuth(cfg *config.Config) {
	total := len(cfg.Providers)
	if total <= 1 {
		return
	}
	if unprotected := cfg.UnprotectedProviderCount(); unprotected > 0 {
		log.Printf("note: %d of %d providers configured without upstream auth (requests forwarded verbatim)", unprotected, total)
	}
}

// drainResetSignals empties the buffered reset channel so a burst of "Reset
// Stats" confirmations collapses into the single fleet-wide reset that
// follows it. It never blocks: the channel is buffered (cap 1) and the
// model's sends are non-blocking, so at most a few signals can pend.
func drainResetSignals(resetCh <-chan struct{}) {
	for {
		select {
		case <-resetCh:
			continue
		default:
			return
		}
	}
}

func run() error {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		if errors.Is(err, config.ErrHelp) {
			// -h/-help at any scope: print the full sectioned usage to stdout
			// and exit 0, before any validation or logging setup.
			config.PrintUsage(os.Stdout)
			return nil
		}
		return err
	}

	if cfg.Server.Version {
		fmt.Println(buildVersion())
		return nil
	}
	loginCtx, stopLogin := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	loginHandled, loginErr := cfg.LoginChatGPT(loginCtx, os.Stdout)
	stopLogin()
	if loginHandled {
		return loginErr
	}

	// In TUI mode, capture output of the global stdlib logger and slog.Default()
	// into an on-screen bounded buffer instead of letting it degrade the terminal
	// dashboard. The buffer is created here — before ResolveAndValidate (whose
	// route-limiter construction emits group-conflict warnings) and before the
	// per-provider config summaries below — so even config warnings and startup
	// messages appear in the Logs tab. Direct
	// os.Stderr writes, standalone log.Logger/slog.Logger instances, and anything
	// emitted before this wiring are NOT captured. Fatal errors are written to
	// stderr explicitly by main() and are never swallowed by this redirect; once
	// the TUI exits the buffer is redirected back to stderr so shutdown logging
	// stays visible. Only TUI mode is affected; non-TUI runs keep normal stderr
	// logging.
	//
	// Order is load-bearing: slog.SetDefault rewires the standard logger
	// through its handler at INFO level, so installing log.SetOutput before it
	// would silently demote every stdlib line (including a config WARNING)
	// into structured level=INFO records that the Logs tab correctly
	// treats as non-actionable — suppressing their toast. Restoring the stdlib
	// writer afterwards keeps those lines in their timestamped identity, which
	// the actionable-keyword heuristics classify as intended.
	var logBuf *tui.LogBuffer
	if cfg.Server.TUI {
		logBuf = tui.NewLogBuffer(tui.LogBufferCapacity)
		slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, nil)))
		log.SetFlags(log.LstdFlags)
		log.SetOutput(logBuf)
	}

	if err := cfg.ResolveAndValidate(); err != nil {
		return err
	}
	// Releases the reference-store pools, principal resolvers, and keyring
	// state once the servers have stopped.
	defer cfg.Close()

	// Embedded RC server and RC dialer lifecycle: close the dialers and stop
	// the server after the HTTP servers shut down (runServerLifecycle below).
	var rcSrv *rcclient.Server
	defer func() {
		for _, pr := range cfg.Providers {
			if d := pr.RCDialer(); d != nil {
				_ = d.Close()
			}
		}
		if rcSrv != nil {
			rcSrv.StopAfter(5 * time.Second)
		}
	}()

	if rcCfg := cfg.Server.RCServerConfig(); rcCfg != nil {
		rcSrv, err = rcclient.NewServer(*rcCfg)
		if err != nil {
			return err
		}
		// Deliberately NOT "listening on <addr>": the e2e helper
		// parseListeningAddr splits on that exact phrase to find the proxy's
		// own bind address, and an embedded RC server that logged the same
		// shape would alias it. The hyphen-bound bind=/tls= form is
		// unambiguous for both the operator and the test parsers.
		log.Printf("rc-server: bind=%s tls=%v", rcSrv.Addr(), rcCfg.TLS)
	}

	if summary := cfg.ModelTableSummary(); summary != "" {
		log.Printf("%s", summary)
	}

	// Build a proxy for every provider and mount each at its prefix on the
	// shared dispatcher. With a single (legacy) bare-root provider this is a
	// transparent pass-through, so startup output is byte-identical to before.
	var (
		entries          []router.Provider
		mets             []*metrics.Collector
		js               []*journal.Journal
		proxiesByName    = make(map[string]*proxy.Proxy)
		routesByProvider = make(map[string]map[transcode.RouteKey]struct{})
		singleProxy      *proxy.Proxy
	)
	for _, pr := range cfg.Providers {
		p, met, j, err := buildProvider(pr)
		if err != nil {
			return err
		}
		mets = append(mets, met)
		js = append(js, j)
		entries = append(entries, router.Provider{Name: pr.Name, Prefix: pr.Prefix, Proxy: p})
		providerName := pr.EffectiveName()
		providerRoutes := make(map[transcode.RouteKey]struct{})
		for _, mapping := range pr.TranscodeMappings() {
			providerRoutes[mapping.ClientRoute] = struct{}{}
		}
		for _, native := range pr.NativeRoutes() {
			providerRoutes[native.RouteKey] = struct{}{}
		}
		proxiesByName[providerName] = p
		routesByProvider[providerName] = providerRoutes
		singleProxy = p
		logProviderConfig(pr)
	}
	warnNoUpstreamAuth(cfg)

	// Build catalog suites
	allModels := cfg.ModelTable()
	suiteLimits := cfg.Limits()
	suiteAdmission := router.NewCatalogSuiteAdmission(suiteLimits)
	for _, suite := range cfg.CatalogSuites() {
		var suiteModels []transcode.CatalogModel
		for _, m := range allModels {
			if suite.Provider != "" && m.Provider != suite.Provider {
				continue
			}
			if len(suite.Models) > 0 {
				matched := slices.Contains(suite.Models, m.Surrogate)
				if !matched {
					continue
				}
			}
			suiteModels = append(suiteModels, m)
		}

		catHandler, err := transcode.NewCatalogHandler(transcode.CatalogConfig{
			ProviderName:      suite.Name,
			Models:            suiteModels,
			ServesResponses:   true,
			ServesMessages:    true,
			ParallelToolCalls: true,
			StructuredOutputs: true,
			DefaultShape:      suite.Format,
			Limits:            suiteLimits,
		})
		if err != nil {
			return fmt.Errorf("catalog suite %q: %w", suite.Name, err)
		}

		var modelRoutes []router.ModelRoute
		for _, sm := range suiteModels {
			if targetProxy := proxiesByName[sm.Provider]; targetProxy != nil {
				modelRoutes = append(modelRoutes, router.ModelRoute{
					Model:           sm.Surrogate,
					Provider:        sm.Provider,
					Handler:         targetProxy,
					SupportedRoutes: routesByProvider[sm.Provider],
				})
			}
		}

		var fallbackHandler http.Handler
		if len(cfg.Providers) == 1 && singleProxy != nil {
			fallbackHandler = singleProxy
		}

		suiteHandler := router.NewCatalogSuiteHandler(router.SuiteConfig{
			Name:           suite.Name,
			Prefix:         suite.Prefix,
			CatalogHandler: catHandler,
			DefaultShape:   suite.Format,
			ModelRoutes:    modelRoutes,
			Fallback:       fallbackHandler,
			Limits:         suiteLimits,
			Admission:      suiteAdmission,
			Strict:         suite.Strict,
		})

		entries = append(entries, router.Provider{
			Name:   suite.Name,
			Prefix: suite.Prefix,
			Proxy:  suiteHandler,
		})
		logCatalogSuiteConfig(suite, len(suiteModels))
	}

	h, err := router.New(entries)
	if err != nil {
		return err
	}

	errCh := make(chan error, 2)

	// Bind the proxy listener FIRST: a bind failure returns immediately,
	// before any metrics server exists, so the metrics listener can never
	// leak on this path. If the metrics bind fails afterwards,
	// the deferred Close releases the proxy listener.
	ln, err := net.Listen("tcp", cfg.Server.Bind)
	if err != nil {
		return fmt.Errorf("bind %s: %w", cfg.Server.Bind, err)
	}
	defer ln.Close()
	inboundTLS, err := cfg.Server.InboundTLSConfig()
	if err != nil {
		return err
	}
	if inboundTLS != nil {
		ln = tls.NewListener(ln, inboundTLS)
		log.Printf(
			"inbound-tls: TLS enabled (client certificates required: %v)",
			inboundTLS.ClientAuth == tls.RequireAndVerifyClientCert,
		)
	}
	log.Printf("listening on %s", ln.Addr().String())

	// Opt-in Prometheus endpoint on a DEDICATED listener: it never shares the
	// proxy port, so a provider mounted at bare root keeps every path, and
	// scraping cannot be mistaken for proxied traffic. A bad -metrics-bind
	// fails after the proxy listener is bound; the deferred proxy Close
	// releases it.
	var metricsSrv *http.Server
	var metricsLn net.Listener
	if cfg.Server.MetricsBind != "" {
		metricsLn, err = net.Listen("tcp", cfg.Server.MetricsBind)
		if err != nil {
			return fmt.Errorf("-metrics-bind %s: %w", cfg.Server.MetricsBind, err)
		}
		defer metricsLn.Close()
		mux := http.NewServeMux()
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			snaps := make([]metrics.ProviderSnapshot, len(cfg.Providers))
			for i, pr := range cfg.Providers {
				snap := mets[i].Snapshot()
				if breaker := pr.Breaker(); breaker != nil {
					s := breaker.Stats()
					snap.CircuitBreaker = &metrics.CBStats{
						State:               s.State.String(),
						Failures:            s.Failures,
						ConsecutiveFailures: s.ConsecutiveFailures,
						TotalFailures:       s.TotalFailures,
						TotalSuccesses:      s.TotalSuccesses,
						CurrentPenalty:      s.CurrentPenalty,
						NextRetry:           s.NextRetry,
					}
				}
				snaps[i] = metrics.ProviderSnapshot{Name: pr.Name, Snapshot: snap}
			}
			// One grouped write: every metric family forms a single
			// contiguous block across all providers, as the text format's
			// grouping rule requires. A scrape that walked away cannot be
			// written to anyway, so the error is deliberately discarded.
			_ = metrics.WritePrometheusFleetWithServer(w, cfg.ServerCollector(), snaps)
		})
		metricsSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		log.Printf("metrics endpoint listening on %s/metrics", metricsLn.Addr().String())
	}

	srv := &http.Server{Handler: h}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Keyring reloads: SIGHUP where supported, plus the opt-in interval. The
	// goroutine is tied to the shutdown context, and reloads are serialized by
	// the coalescing mutex in Config.ReloadEnvelopeKeys.
	reloadSignals := envelopeReloadSignals()
	reloadCh := make(chan os.Signal, 1)
	if len(reloadSignals) > 0 {
		signal.Notify(reloadCh, reloadSignals...)
		defer signal.Stop(reloadCh)
	}
	if len(reloadSignals) > 0 || cfg.Server.TranscodeEnvelopeKeyReloadInterval > 0 {
		reloadDone := make(chan struct{})
		defer func() {
			stop()
			<-reloadDone
		}()
		go func() {
			defer close(reloadDone)
			var tick <-chan time.Time
			if interval := cfg.Server.TranscodeEnvelopeKeyReloadInterval; interval > 0 {
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				tick = ticker.C
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-reloadCh:
				case <-tick:
				}
				performed, err := cfg.ReloadEnvelopeKeys(ctx)
				switch {
				case !performed:
					log.Printf("transcode: envelope keyring reload already scheduled")
				case err != nil:
					log.Printf("transcode: envelope keyring reload: %v", err)
				default:
					log.Printf("transcode: envelope keyring reloaded")
				}
			}
		}()
	}

	var tuiProgram *tea.Program
	tuiDone := make(chan struct{})

	if cfg.Server.TUI {
		log.Println("TUI dashboard enabled")
		metas := make([]tui.ProviderMeta, len(cfg.Providers))
		for i, pr := range cfg.Providers {
			metas[i] = tui.ProviderMeta{
				Name:        pr.Name,
				Concurrency: pr.Concurrency,
				Journal:     js[i],
			}
		}
		updCh := make(chan tui.ProviderUpdate, 16)
		progCh := make(chan *tea.Program, 1)
		resetCh := make(chan struct{}, 1)
		go func() {
			tui.Run(updCh, metas, progCh, resetCh, logBuf)
			// The dashboard is gone and its poller with it: stream any further
			// logging (the shutdown sequence below) straight to stderr rather
			// than parking it in a buffer nobody drains.
			if logBuf != nil {
				logBuf.RedirectTo(os.Stderr)
			}
			close(tuiDone)
			stop() // trigger graceful shutdown when TUI exits
		}()
		tuiProgram = <-progCh
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			defer close(updCh) // unblocks the snapshot reader goroutine in tui.Run()
			for {
				select {
				case <-ctx.Done():
					return
				case <-resetCh:
					// "Reset Stats": drain any coalesced requests, then
					// zero every provider's cumulative counters (the
					// overlay promises "all cumulative counters", so the
					// reset is fleet-wide, not per-view).
					drainResetSignals(resetCh)
					for _, mc := range mets {
						mc.Reset()
					}
					cfg.ServerCollector().Reset()
				case <-ticker.C:
					// Snapshot every provider's collector and merge that
					// provider's breaker stats (as before) before sending.
					for i, pr := range cfg.Providers {
						snap := mets[i].Snapshot()
						if breaker := pr.Breaker(); breaker != nil {
							s := breaker.Stats()
							snap.CircuitBreaker = &metrics.CBStats{
								State:               s.State.String(),
								Failures:            s.Failures,
								ConsecutiveFailures: s.ConsecutiveFailures,
								TotalFailures:       s.TotalFailures,
								TotalSuccesses:      s.TotalSuccesses,
								CurrentPenalty:      s.CurrentPenalty,
								NextRetry:           s.NextRetry,
							}
						}
						update := tui.ProviderUpdate{Index: i, Snapshot: snap}
						if i == 0 {
							serverSnap := cfg.ServerCollector().Snapshot()
							update.Server = &serverSnap
						}
						select {
						case updCh <- update:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}()
	}

	// Ensure the TUI exits cleanly and the terminal is restored, even on
	// fatal error paths (e.g. bind address in use). Kill() restores the
	// terminal internally, so no separate restore call is needed.
	//
	// On the error path the TUI is still running and nothing has told it to
	// quit, so we proactively stop() the context and send Quit(). Quit() is
	// fire-and-forget because it blocks on bubbletea's unbuffered message
	// channel; a synchronous call could deadlock if the event loop is
	// wedged, making the Kill() fallback below unreachable.
	//
	// We wait for tuiDone before Kill() to serialize the two teardown paths:
	// p.Run() performs its own shutdown() on return, and Kill() calls it
	// again. Both are guarded by sync.Once, so the second is a no-op, but
	// ordering them avoids any concurrent-teardown race. The 3-second
	// timeout is a last resort for a genuinely stuck program.
	defer func() {
		if tuiProgram != nil {
			stop()
			go tuiProgram.Quit()
			select {
			case <-tuiDone:
			case <-time.After(3 * time.Second):
			}
			tuiProgram.Kill()
		}
	}()

	return runServerLifecycle(ctx, stop, errCh, metricsSrv, metricsLn, srv, ln)
}

// runServerLifecycle serves srv (and metricsSrv when both it and its listener
// are non-nil) until the signal context is canceled or either server fails,
// then gracefully shuts down every server and reports the outcome: nil for a
// signal-initiated shutdown, otherwise the failing server's error.
//
// The servers' listeners are already bound by the caller, and this function
// takes ownership of both ln and metricsLn: they are closed before it returns
// on either exit path, so a caller must not reuse them afterwards. That closure
// is synchronous rather than delegated to the Serve goroutines — see the
// comment in the shutdown closure for why the stdlib's Shutdown alone cannot
// guarantee it. Serve failures are reported non-blockingly so one failing
// server can never wedge the coordinator behind a full channel. stop cancels
// the signal context, releasing downstream context consumers (the TUI poller)
// on the fatal-error path; it is idempotent, so the signal path needs no
// explicit call. On a server failure the original error is preserved and
// returned; a shutdown that cannot complete within its grace is logged, never
// substituted for the server error.
func runServerLifecycle(
	ctx context.Context,
	stop func(),
	errCh chan error,
	metricsSrv *http.Server,
	metricsLn net.Listener,
	srv *http.Server,
	ln net.Listener,
) error {
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			reportErr(err)
		}
	}()
	if metricsSrv != nil && metricsLn != nil {
		go func() {
			if err := metricsSrv.Serve(metricsLn); err != nil && err != http.ErrServerClosed {
				reportErr(err)
			}
		}()
	}

	shutdown := func() {
		log.Println("shutting down...")
		var servers []*http.Server
		if metricsSrv != nil {
			servers = append(servers, metricsSrv)
		}
		servers = append(servers, srv)
		if err := shutdownServers(5*time.Second, servers...); err != nil {
			slog.Warn("graceful shutdown incomplete", "err", err)
		}
		// http.Server.Shutdown closes only the listeners the server has
		// tracked, and a listener is tracked inside Serve, not before it. A
		// server whose Serve goroutine has not reached trackListener yet is
		// therefore invisible to Shutdown, which would return with that
		// address still bound and the release deferred to the goroutine's own
		// deferred Close. The proxy's Serve can fail immediately (a listener
		// closed underneath it), driving this path before the metrics Serve
		// goroutine has been scheduled at all, so the window is real and
		// reachable. Close the listeners the caller handed in so that the
		// "listeners are released when this returns" contract holds
		// synchronously instead of eventually. Close is idempotent here: an
		// already-closed listener just reports net.ErrClosed, and Serve's own
		// deferred Close then repeats it harmlessly.
		for _, listener := range []net.Listener{metricsLn, ln} {
			if listener != nil {
				_ = listener.Close()
			}
		}
	}

	select {
	case <-ctx.Done():
		shutdown()
		return nil
	case err := <-errCh:
		stop()
		shutdown()
		return err
	}
}

// shutdownServers gracefully stops every server within the shared grace
// budget, each with its OWN full-length context and all Shutdown calls running
// concurrently: http.Server.Shutdown blocks until its connections drain or its
// context expires, so a sequential hand-down of one shared context would let a
// single stalled server (e.g. a slow /metrics scraper holding a connection)
// starve the others - stdlib answers an already-expired context after one
// idle-conn poll, abandoning active proxy connections instead of draining
// them. Concurrency keeps the wall-clock ceiling at max(individual) <= grace.
// The joined result reports which servers (if any) failed to drain cleanly.
func shutdownServers(grace time.Duration, servers ...*http.Server) error {
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		if srv == nil {
			continue
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			errs[i] = srv.Shutdown(ctx)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
