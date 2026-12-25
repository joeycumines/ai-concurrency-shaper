// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY, without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package config

import (
	"flag"
	"io"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// flagMeta records where a flag is legal and whether it is a boolean, for the
// token walker: it needs to know both to recognize -name=value forms and to
// decide whether a flag consumes the next argument.
type flagMeta struct {
	scope  Scope
	isBool bool
	// isHelp marks the -h/-help pair so Parse can short-circuit a help
	// request before any validation runs.
	isHelp bool
	// dual marks a flag that is legal at server and provider scope. The
	// canonical scope is where a legacy (flat) invocation binds it; sectioned
	// invocations may also use it in the other scope.
	dual bool
}

// registrar owns a flag.FlagSet plus the shared metadata map. Every flag
// registration writes its metadata in the same call that registers it, so the
// walker's view of "what flags exist and how they parse" can never diverge
// from the per-section FlagSets.
type registrar struct {
	fs    *flag.FlagSet
	meta  map[string]flagMeta
	scope Scope
}

func (r *registrar) stringVar(p *string, name, value, usage string) {
	r.fs.StringVar(p, name, value, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

func (r *registrar) boolVar(p *bool, name string, value bool, usage string) {
	r.fs.BoolVar(p, name, value, usage)
	r.meta[name] = flagMeta{scope: r.scope, isBool: true}
}

func (r *registrar) intVar(p *int, name string, value int, usage string) {
	r.fs.IntVar(p, name, value, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

func (r *registrar) int64Var(p *int64, name string, value int64, usage string) {
	r.fs.Int64Var(p, name, value, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

func (r *registrar) durationVar(p *time.Duration, name string, value time.Duration, usage string) {
	r.fs.DurationVar(p, name, value, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

// optionalDurationVar registers a duration flag that keeps "unset" distinct
// from every explicit value, zero included. value is the documented default;
// whoever reads the setting applies it.
func (r *registrar) optionalDurationVar(p *optionalDuration, name string, value time.Duration, usage string) {
	r.fs.Var(&optionalDurationFlag{setting: p, fallback: value}, name, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

// optionalDuration is a duration setting that remembers whether it was set.
type optionalDuration struct {
	value time.Duration
	set   bool
}

// or returns the set value, or fallback when unset.
func (d optionalDuration) or(fallback time.Duration) time.Duration {
	if d.set {
		return d.value
	}
	return fallback
}

// optionalDurationFlag implements flag.Value for optionalDuration.
type optionalDurationFlag struct {
	setting  *optionalDuration
	fallback time.Duration
}

func (f *optionalDurationFlag) String() string {
	if f == nil || f.setting == nil {
		return ""
	}
	return f.setting.or(f.fallback).String()
}

func (f *optionalDurationFlag) Set(raw string) error {
	value, err := time.ParseDuration(raw)
	if err != nil {
		return err
	}
	*f.setting = optionalDuration{value: value, set: true}
	return nil
}

// stringListVar registers a repeatable string flag (flag.Var), the same shape as
// the legacy -limit handling in main.go.
func (r *registrar) stringListVar(p *[]string, name string, usage string) {
	r.fs.Var(&stringList{slice: p}, name, usage)
	r.meta[name] = flagMeta{scope: r.scope}
}

// stringList implements flag.Value for repeatable string flags.
type stringList struct{ slice *[]string }

func (s *stringList) String() string {
	if s == nil || s.slice == nil {
		return ""
	}
	return strings.Join(*s.slice, ", ")
}

func (s *stringList) Set(v string) error {
	*s.slice = append(*s.slice, v)
	return nil
}

// Provider flag defaults. They live here as named constants rather than
// inline literals so each default reads as a single named value at its
// registration site and cannot drift between flag sets.
const (
	defaultBind                   = ":8080"
	defaultConcurrency            = 4
	defaultQueueTimeout           = 30 * time.Second
	defaultRetryMax               = -1
	defaultRetryMaxBodyMB         = 5
	defaultRetryWaitMin           = 500 * time.Millisecond
	defaultRetryWaitMax           = 30 * time.Second
	defaultRetryMinDelay          = 1 * time.Second
	defaultRetrySkipOn429         = true
	defaultReleaseCooldown        = 200 * time.Millisecond
	defaultCancelCooldown         = 200 * time.Millisecond
	defaultFailureHold            = 2 * time.Second
	defaultAdaptiveHeadroom       = false
	defaultAdaptiveHeadroomWin    = 30 * time.Second
	defaultDisableKeepAlives      = false
	defaultCBEnabled              = true
	defaultCBThreshold            = 5
	defaultCBWindow               = 30 * time.Second
	defaultCBOpenTimeout          = 10 * time.Second
	defaultCBMaxOpen              = 120 * time.Second
	defaultCBPenalty              = 2 * time.Second
	defaultCBMaxPenalty           = 60 * time.Second
	defaultAnthropicVersionValue  = auth.DefaultAnthropicVersion
	defaultAuthSourceTimeout      = 60 * time.Second
	defaultTranscodeMaxRequestMB  = 10
	defaultTranscodeMaxResponseMB = 10
	defaultPrincipalJWKSRefresh   = 15 * time.Minute
	defaultPrincipalClockSkew     = 30 * time.Second
)

// transcodeEnvelopeKeyUsage documents the dual-scope envelope key flag. The
// same text is registered at server and provider scope so usage never drifts.
const transcodeEnvelopeKeyUsage = "repeatable reasoning-envelope key source (env:VAR | file:PATH | init-file:PATH | exec:[JSON argv] | none): carries opaque upstream reasoning through clients in authenticated, encrypted envelopes; the first seals, every one verifies; init-file creates one key atomically (hard link when available, else a locked rename); none disables; default: a server-scoped ephemeral process key (server scope, overridable per provider)"

// principalFlagUsages is the single usage text per principal flag, shared by
// the server and provider registrations.
var principalFlagUsages = map[string]string{
	"transcode-principal-mode":          "caller identity before admission: auto | jwt | trusted-header | mtls (auto derives from the inbound credential or the shared route principal)",
	"transcode-principal-jwks":          "JWKS source for jwt mode: file:PATH | env:VAR | exec:[\"/abs/cmd\",\"arg\"] | https://...",
	"transcode-principal-jwks-ca":       "CA bundle for an https JWKS source: file:PATH | base64:VALUE (default: system roots)",
	"transcode-principal-jwks-refresh":  "how often an https JWKS source is refreshed",
	"transcode-principal-jwt-header":    "header carrying the JWT (default Authorization, which requires a Bearer scheme)",
	"transcode-principal-issuer":        "exact required JWT issuer (iss)",
	"transcode-principal-audience":      "required JWT audience; repeatable, matching aud as a string or array element",
	"transcode-principal-claim":         "JWT claim carrying the principal (default sub)",
	"transcode-principal-grant-claim":   "JWT claim folded into the principal so grant revocation cannot reuse replay authority; repeatable (e.g. tid, scp, roles)",
	"transcode-principal-typ":           "optional required JWT typ, with an application/ prefix accepted",
	"transcode-principal-clock-skew":    "allowed clock skew for exp/nbf; 0 allows none",
	"transcode-principal-header":        "trusted-header mode: header carrying the principal (deleted before admission)",
	"transcode-principal-trusted-proxy": "trusted-header mode: peer CIDR allowed to set the principal header; repeatable",
	"transcode-principal-mtls-source":   "mtls mode identity source: spiffe | san-uri | san-dns | san-email | cn | fingerprint (default spiffe)",
}

// registerPrincipalFlags registers the principal flags for the current scope.
// The server registration marks every name dual so a --provider section can
// override it; the provider registration skips a name the section's FlagSet
// already owns (the legacy flat invocation binds to the server scope).
func (r *registrar) registerPrincipalFlags(settings *principalSettings, server bool) {
	register := func(name string, fn func()) {
		if !server && r.fs.Lookup(name) != nil {
			return
		}
		fn()
		if server {
			meta := r.meta[name]
			meta.dual = true
			r.meta[name] = meta
		}
	}
	register("transcode-principal-mode", func() {
		r.stringVar(&settings.Mode, "transcode-principal-mode", "", principalFlagUsages["transcode-principal-mode"])
	})
	register("transcode-principal-jwks", func() {
		r.stringVar(&settings.JWKS, "transcode-principal-jwks", "", principalFlagUsages["transcode-principal-jwks"])
	})
	register("transcode-principal-jwks-ca", func() {
		r.stringVar(&settings.JWKSCA, "transcode-principal-jwks-ca", "", principalFlagUsages["transcode-principal-jwks-ca"])
	})
	register("transcode-principal-jwks-refresh", func() {
		r.optionalDurationVar(&settings.JWKSRefresh, "transcode-principal-jwks-refresh", defaultPrincipalJWKSRefresh, principalFlagUsages["transcode-principal-jwks-refresh"])
	})
	register("transcode-principal-jwt-header", func() {
		r.stringVar(&settings.JWTHeader, "transcode-principal-jwt-header", "", principalFlagUsages["transcode-principal-jwt-header"])
	})
	register("transcode-principal-issuer", func() {
		r.stringVar(&settings.Issuer, "transcode-principal-issuer", "", principalFlagUsages["transcode-principal-issuer"])
	})
	register("transcode-principal-audience", func() {
		r.stringListVar(&settings.Audiences, "transcode-principal-audience", principalFlagUsages["transcode-principal-audience"])
	})
	register("transcode-principal-claim", func() {
		r.stringVar(&settings.Claim, "transcode-principal-claim", "", principalFlagUsages["transcode-principal-claim"])
	})
	register("transcode-principal-grant-claim", func() {
		r.stringListVar(&settings.GrantClaims, "transcode-principal-grant-claim", principalFlagUsages["transcode-principal-grant-claim"])
	})
	register("transcode-principal-typ", func() {
		r.stringVar(&settings.Typ, "transcode-principal-typ", "", principalFlagUsages["transcode-principal-typ"])
	})
	register("transcode-principal-clock-skew", func() {
		r.optionalDurationVar(&settings.ClockSkew, "transcode-principal-clock-skew", defaultPrincipalClockSkew, principalFlagUsages["transcode-principal-clock-skew"])
	})
	register("transcode-principal-header", func() {
		r.stringVar(&settings.Header, "transcode-principal-header", "", principalFlagUsages["transcode-principal-header"])
	})
	register("transcode-principal-trusted-proxy", func() {
		r.stringListVar(&settings.TrustedProxies, "transcode-principal-trusted-proxy", principalFlagUsages["transcode-principal-trusted-proxy"])
	})
	register("transcode-principal-mtls-source", func() {
		r.stringVar(&settings.MTLSSource, "transcode-principal-mtls-source", "", principalFlagUsages["transcode-principal-mtls-source"])
	})
}

// envelopeFlagUsages is the single usage text per envelope-tuning flag.
var envelopeFlagUsages = map[string]string{
	"transcode-envelope-pad":                  "pad reasoning envelopes to a length-class bucket (authenticated Padme padding; hides exact artifact sizes)",
	"transcode-envelope-max-age":              "maximum accepted envelope age (default 0 = unlimited); older envelopes are lost as expired",
	"transcode-envelope-max-artifact-bytes":   "maximum decoded payload of one sealed artifact (default 1048576)",
	"transcode-envelope-max-request-bytes":    "maximum envelope work per request in byte-equivalents: decoded tokens, fetched store records, per-open overhead, and prefix digests (default 8388608)",
	"transcode-envelope-bind-prefix":          "bind each envelope to the visible history preceding it (rejects replay against altered history)",
	"transcode-envelope-mode":                 "envelope transport: inline | reference | hybrid (reference/hybrid require -transcode-envelope-store)",
	"transcode-envelope-spill-bytes":          "hybrid mode: spill an envelope to the reference store when its encoded inline size exceeds this many bytes (default 8192)",
	"transcode-envelope-reference-single-use": "delete a reference record after its first authorized open (suits single-hop workflows, not full-history replay)",
	"transcode-envelope-store":                "reference store: memory | redis://host:port[/db] | rediss://host:port[/db] (empty disables storing)",
	"transcode-envelope-store-auth":           "reference store credential source: env:VAR | file:PATH | exec:[\"/abs/cmd\",...]",
	"transcode-envelope-store-user":           "reference store ACL user (AUTH <user> <pass>); empty sends the single-argument AUTH",
	"transcode-envelope-store-ca":             "reference store TLS CA (rediss://): file:PATH | base64:VALUE",
	"transcode-envelope-store-cert":           "reference store TLS client certificate (rediss://): file:PATH | base64:VALUE",
	"transcode-envelope-store-key":            "reference store TLS client key (rediss://): file:PATH | base64:VALUE",
	"transcode-envelope-store-capacity":       "memory reference store: max retained records (default 4096)",
	"transcode-envelope-store-max-bytes":      "memory reference store: max retained bytes (default 67108864)",
	"transcode-envelope-store-ttl":            "reference record TTL (default 2h)",
	"transcode-envelope-store-timeout":        "per-operation reference store timeout (default 2s)",
}

// registerEnvelopeFlags registers the envelope-tuning flags for the current
// scope, with the same dual/server-then-provider shape as the principal flags.
func (r *registrar) registerEnvelopeFlags(settings *envelopeSettings, server bool) {
	register := func(name string, fn func()) {
		if !server && r.fs.Lookup(name) != nil {
			return
		}
		fn()
		if server {
			// Keep isBool: the section walker must not consume the next
			// lexeme as a bool flag's value.
			meta := r.meta[name]
			meta.dual = true
			r.meta[name] = meta
		}
	}
	register("transcode-envelope-pad", func() {
		r.boolVar(&settings.Pad, "transcode-envelope-pad", false, envelopeFlagUsages["transcode-envelope-pad"])
	})
	register("transcode-envelope-max-age", func() {
		r.durationVar(&settings.MaxAge, "transcode-envelope-max-age", 0, envelopeFlagUsages["transcode-envelope-max-age"])
	})
	register("transcode-envelope-max-artifact-bytes", func() {
		r.intVar(&settings.MaxArtifactBytes, "transcode-envelope-max-artifact-bytes", 0, envelopeFlagUsages["transcode-envelope-max-artifact-bytes"])
	})
	register("transcode-envelope-max-request-bytes", func() {
		r.intVar(&settings.MaxRequestBytes, "transcode-envelope-max-request-bytes", 0, envelopeFlagUsages["transcode-envelope-max-request-bytes"])
	})
	register("transcode-envelope-bind-prefix", func() {
		r.boolVar(&settings.BindPrefix, "transcode-envelope-bind-prefix", false, envelopeFlagUsages["transcode-envelope-bind-prefix"])
	})
	register("transcode-envelope-mode", func() {
		r.stringVar(&settings.Mode, "transcode-envelope-mode", "", envelopeFlagUsages["transcode-envelope-mode"])
	})
	register("transcode-envelope-spill-bytes", func() {
		r.intVar(&settings.SpillBytes, "transcode-envelope-spill-bytes", 0, envelopeFlagUsages["transcode-envelope-spill-bytes"])
	})
	register("transcode-envelope-reference-single-use", func() {
		r.boolVar(&settings.SingleUse, "transcode-envelope-reference-single-use", false, envelopeFlagUsages["transcode-envelope-reference-single-use"])
	})
	register("transcode-envelope-store", func() {
		r.stringVar(&settings.Store, "transcode-envelope-store", "", envelopeFlagUsages["transcode-envelope-store"])
	})
	register("transcode-envelope-store-auth", func() {
		r.stringVar(&settings.StoreAuth, "transcode-envelope-store-auth", "", envelopeFlagUsages["transcode-envelope-store-auth"])
	})
	register("transcode-envelope-store-user", func() {
		r.stringVar(&settings.StoreUser, "transcode-envelope-store-user", "", envelopeFlagUsages["transcode-envelope-store-user"])
	})
	register("transcode-envelope-store-ca", func() {
		r.stringVar(&settings.StoreCA, "transcode-envelope-store-ca", "", envelopeFlagUsages["transcode-envelope-store-ca"])
	})
	register("transcode-envelope-store-cert", func() {
		r.stringVar(&settings.StoreCert, "transcode-envelope-store-cert", "", envelopeFlagUsages["transcode-envelope-store-cert"])
	})
	register("transcode-envelope-store-key", func() {
		r.stringVar(&settings.StoreKey, "transcode-envelope-store-key", "", envelopeFlagUsages["transcode-envelope-store-key"])
	})
	register("transcode-envelope-store-capacity", func() {
		r.intVar(&settings.StoreCapacity, "transcode-envelope-store-capacity", 0, envelopeFlagUsages["transcode-envelope-store-capacity"])
	})
	register("transcode-envelope-store-max-bytes", func() {
		r.int64Var(&settings.StoreMaxBytes, "transcode-envelope-store-max-bytes", 0, envelopeFlagUsages["transcode-envelope-store-max-bytes"])
	})
	register("transcode-envelope-store-ttl", func() {
		r.durationVar(&settings.StoreTTL, "transcode-envelope-store-ttl", 0, envelopeFlagUsages["transcode-envelope-store-ttl"])
	})
	register("transcode-envelope-store-timeout", func() {
		r.durationVar(&settings.StoreTimeout, "transcode-envelope-store-timeout", 0, envelopeFlagUsages["transcode-envelope-store-timeout"])
	})
}

// registerServerFlags registers the server/global-section flags (legacy
// -bind/-tui/-version) bounded to s.
func registerServerFlags(r *registrar, s *Server) {
	r.scope = scopeServer
	r.stringVar(&s.Bind, "bind", defaultBind, "listen address")
	r.boolVar(&s.BindTLS, "bind-tls", false, "serve inbound HTTPS on -bind (requires -bind-cert and -bind-key)")
	r.stringVar(&s.BindCert, "bind-cert", "", "inbound TLS certificate: file:PATH | base64:VALUE")
	r.stringVar(&s.BindKey, "bind-key", "", "inbound TLS private key: file:PATH | base64:VALUE")
	r.stringVar(&s.BindClientCA, "bind-client-ca", "", "CA bundle verifying inbound client certificates (enables mTLS): file:PATH | base64:VALUE")
	r.boolVar(&s.TUI, "tui", false, "enable terminal dashboard")
	r.boolVar(&s.Version, "version", false, "print version and exit")
	r.stringVar(&s.MetricsBind, "metrics-bind", "", "dedicated listen address for the Prometheus /metrics endpoint (empty = disabled; server scope)")
	r.stringListVar(&s.ModelTable, "model-table", "global model table entry: surrogate@provider=wire[;facts] (repeatable; server scope)")
	r.stringListVar(&s.CatalogSuites, "catalog-suite", "repeatable catalog suite mount: [name@]prefix[=models][;options] (repeatable; server scope)")
	r.stringListVar(&s.TranscodeEnvelopeKeys, "transcode-envelope-key", transcodeEnvelopeKeyUsage)
	r.registerPrincipalFlags(&s.Principal, true)
	r.registerEnvelopeFlags(&s.Envelope, true)
	r.durationVar(&s.TranscodeEnvelopeKeyExecTimeout, "transcode-envelope-key-exec-timeout", 0, "timeout for an exec: -transcode-envelope-key helper (default 30s)")
	r.durationVar(&s.TranscodeEnvelopeKeyReloadInterval, "transcode-envelope-key-reload-interval", 0, "reload the envelope keyring at this interval (0 disables; on Unix, SIGHUP also reloads file:, init-file: and exec: keys unless -tui is set)")
	r.meta["transcode-envelope-key"] = flagMeta{scope: scopeServer, dual: true}

	// Embedded RC server (server scope).
	r.stringVar(&s.RCBind, "rc-server-bind", "", "listen address for the embedded RemoteControl.NetConn gRPC server (empty = disabled)")
	r.boolVar(&s.RCTLS, "rc-server-tls", false, "enable TLS on the embedded RC server listener")
	r.stringVar(&s.RCCA, "rc-server-ca", "", "CA for client certificate verification on the embedded RC server, enforcing mTLS (file:PATH or base64:DATA)")
	r.stringVar(&s.RCCert, "rc-server-cert", "", "server certificate for the embedded RC server (file:PATH or base64:DATA; requires -rc-server-tls and -rc-server-key)")
	r.stringVar(&s.RCKey, "rc-server-key", "", "server private key for the embedded RC server (file:PATH or base64:DATA; requires -rc-server-tls and -rc-server-cert)")

	registerHelp(r, &s.Help)
}

// registerHelp registers -h and -help at the registrar's current scope. Both
// spellings bind the same target so either form prints usage and exits 0.
//
// At provider scope the target is the provider's own Help field, so a
// --provider section can request help exactly like the server section can.
func registerHelp(r *registrar, p *bool) {
	// Legacy mode registers the server and provider scopes into ONE FlagSet;
	// the second registration of -h/-help must reuse the first target instead
	// of panicking with "flag redefined". The server binding wins there,
	// which is fine: both print the same usage.
	if r.fs.Lookup("h") != nil {
		return
	}
	r.boolVar(p, "h", false, "print usage and exit")
	r.boolVar(p, "help", false, "print usage and exit")
	r.meta["h"] = flagMeta{scope: r.scope, isBool: true, isHelp: true}
	r.meta["help"] = flagMeta{scope: r.scope, isBool: true, isHelp: true}
}

// registerProviderFlags registers every provider-scoped flag (all upstream-behavior
// tuning plus -upstream/-prefix/-name) bounded to p. In legacy mode these
// same flags are server-scope and bind to the single implicit provider.
func registerProviderFlags(r *registrar, p *Provider) {
	r.scope = scopeProvider

	r.stringVar(&p.Upstream, "upstream", "", "upstream base URL (required)")
	r.stringVar(&p.Prefix, "prefix", "", "provider mount prefix, stripped before forwarding (required for multiple providers)")
	r.stringVar(&p.Name, "name", "", "provider display name (default: derived from upstream host)")
	registerHelp(r, &p.Help)

	// Route limiting.
	r.stringListVar(&p.Limits, "limit", "route pattern to limit, matched by trailing path segments (repeatable)")
	r.intVar(&p.Concurrency, "concurrency", defaultConcurrency, "max concurrent limited requests")
	r.intVar(&p.GlobalConcurrency, "global-concurrency", 0, "global concurrency limit (0 = disabled)")
	r.boolVar(&p.LimitAll, "limit-all", false, "limit all requests, not just matching routes")
	r.durationVar(&p.QueueTimeout, "queue-timeout", defaultQueueTimeout, "max time a request waits in the queue (0 = wait indefinitely)")
	r.intVar(&p.QueueDepth, "queue-depth", 0, "max requests waiting for a slot at once (0 = unbounded; exceeding fails fast with 429 + Retry-After)")
	r.durationVar(&p.QueueComments, "queue-comments", 0, "SSE queue-comment interval for streaming requests (0 = disabled; e.g. 15s commits the stream early and emits ': queue-wait' comments while queued)")

	// Retry.
	r.intVar(&p.RetryMax, "retry", defaultRetryMax, "max retries for limited requests (negative = unlimited)")
	r.int64Var(&p.RetryMaxBodyMB, "retry-max-body-mb", defaultRetryMaxBodyMB, "max request body size retained for retry/anatomy, in MiB")
	r.durationVar(&p.RetryWaitMin, "retry-wait-min", defaultRetryWaitMin, "minimum retry backoff")
	r.durationVar(&p.RetryWaitMax, "retry-wait-max", defaultRetryWaitMax, "maximum retry backoff")
	r.durationVar(&p.RetryMinDelay, "retry-min-delay", defaultRetryMinDelay, "minimum delay before retrying (0 = use backoff only)")
	r.boolVar(&p.RetrySkipOn429, "retry-skip-429", defaultRetrySkipOn429, "skip retrying 429 responses to prevent concurrency amplification")

	// Concurrency protection.
	r.durationVar(&p.ReleaseCooldown, "release-cooldown", defaultReleaseCooldown, "delay after slot release before re-admission; caps throughput at limit/cooldown req/s (0 = immediate)")
	r.durationVar(&p.CancelCooldown, "cancel-cooldown", defaultCancelCooldown, "hold slot once an upstream attempt started, after a client cancel or an upstream connection the proxy had to abandon (0 = immediate)")
	r.durationVar(&p.FailureHold, "failure-hold", defaultFailureHold, "hold slot after upstream failure when the circuit breaker is disabled; an enabled breaker holds by its phantom penalty instead (0 = disabled)")

	// Adaptive headroom.
	r.boolVar(&p.AdaptiveHeadroom, "adaptive-headroom", defaultAdaptiveHeadroom, "reduce effective concurrency by one slot after a 429, restoring after a quiet window")
	r.durationVar(&p.AdaptiveHeadroomWindow, "adaptive-headroom-window", defaultAdaptiveHeadroomWin, "duration to hold the one-slot 429 headroom")

	// Transport tuning.
	r.boolVar(&p.DisableKeepAlives, "upstream-disable-keep-alives", defaultDisableKeepAlives, "disable HTTP keep-alives to upstream")

	// Upstream TLS trust: the handshake the proxy performs itself (direct
	// dialing, or the RC tunnel without -rc-terminate-tls). Rejected under
	// -rc-terminate-tls, where only the -rc-target-* options apply, and on
	// plaintext http upstreams, where the transport never handshakes.
	r.stringVar(&p.UpstreamCA, "upstream-ca", "", "CA for verifying the upstream certificate on the proxy's own TLS handshake (file:PATH or base64:DATA; rejected with -rc-terminate-tls and on plaintext http upstreams)")
	r.boolVar(&p.UpstreamInsecure, "upstream-insecure", false, "skip upstream TLS certificate verification on the proxy's own handshake (rejected with -rc-terminate-tls and on plaintext http upstreams)")
	r.stringVar(&p.UpstreamServerName, "upstream-server-name", "", "TLS SNI override for the proxy's own upstream handshake (rejected with -rc-terminate-tls and on plaintext http upstreams)")

	// Upstream authentication.
	r.stringVar(&p.AuthMode, "auth-mode", "", "upstream auth mode: auto | none | bearer | x-api-key | api-key | goog-api-key | header:NAME (default: auto-derived from the upstream host when -auth-source is set)")
	r.stringVar(&p.AuthSource, "auth-source", "", `upstream credential source: env:VAR | file:PATH | exec:["/abs/cmd","arg",...] | none (empty disables upstream auth entirely; requests are forwarded verbatim)`)
	r.stringVar(&p.ChatGPTProfile, "chatgpt-profile", "", "subscription authentication and inference profile: codex | codex-fedramp | siwc")
	r.stringVar(&p.ChatGPTCredentialFile, "chatgpt-credentials", "", "explicit subscription credential JSON file")
	r.boolVar(&p.ChatGPTSharedCodex, "chatgpt-shared-codex", false, "coordinate access to an explicitly configured Codex auth.json")
	r.stringVar(&p.ChatGPTIssuer, "chatgpt-issuer", "", "explicit HTTPS OAuth issuer override")
	r.stringVar(&p.ChatGPTClientID, "chatgpt-client-id", "", "Codex OAuth client ID override")
	r.stringVar(&p.ChatGPTHostIDFile, "chatgpt-host-id-file", "", "explicit stable SIWC host identity file")
	r.stringVar(&p.ChatGPTAccountID, "chatgpt-account-id", "", "required subscription account identity, when set")
	r.stringVar(&p.ChatGPTUserID, "chatgpt-user-id", "", "required subscription user identity, when set")
	r.stringVar(&p.ChatGPTOAuthCA, "chatgpt-oauth-ca", "", "OAuth issuer CA material (file:PATH or base64:DATA)")
	r.stringVar(&p.ChatGPTLogin, "chatgpt-login", "", "perform subscription login then exit: pkce | device")
	r.stringVar(&p.ChatGPTCallback, "chatgpt-callback", "", "explicit PKCE loopback callback address (default selected by profile)")
	r.stringVar(&p.ChatGPTTransport, "chatgpt-transport", "", "subscription inference transport: sse (default) | websocket (Codex v2, with SSE fallback)")
	r.stringVar(&p.ChatGPTGatewayHeader, "chatgpt-gateway-inference-header", "", "inbound header carrying the caller's inference credential from an enterprise gateway; replaces the stored credential and is stripped before forwarding")
	r.boolVar(&p.ChatGPTResponsesLite, "chatgpt-responses-lite", false, "shape converted requests for the ChatGPT Responses-Lite surface (tools and base instructions inside input, serial tool calls)")
	r.stringVar(&p.ChatGPTCatalogClientVersion, "chatgpt-catalog-client-version", "", "fetch the Codex model catalog as this client version at startup and apply its per-model capabilities (requires -chatgpt-profile)")
	r.durationVar(&p.AuthSourceTTL, "auth-source-ttl", 0, "how long an exec: credential is used before the command is run again (required with exec:; e.g. 50m)")
	r.durationVar(&p.AuthSourceTimeout, "auth-source-timeout", defaultAuthSourceTimeout, "max run time of the exec: credential command before it is killed (exec: only)")
	r.stringVar(&p.AuthHeader, "auth-header", "", "custom upstream auth header name (required by -auth-mode header:<NAME>)")
	r.stringVar(&p.AnthropicVersion, "anthropic-version", defaultAnthropicVersionValue, "anthropic-version header value applied when the auth mode resolves to x-api-key")

	// Transcoding (provider scope).
	r.stringListVar(&p.TranscodeRoutes, "transcode-route", "repeatable route mapping: clientProtocol@clientPath=upstreamProtocol@upstreamPath")
	r.boolVar(&p.TranscodeResponsesChat, "transcode-responses-chat", false, "preset: map POST /v1/responses to upstream /v1/chat/completions")
	r.boolVar(&p.TranscodeResponsesMessages, "transcode-responses-messages", false, "preset: map POST /v1/responses to upstream /v1/messages")
	r.boolVar(&p.TranscodeMessagesChat, "transcode-messages-chat", false, "preset: map POST /v1/messages to upstream /v1/chat/completions")
	r.boolVar(&p.TranscodeMessagesResponses, "transcode-messages-responses", false, "preset: map POST /v1/messages to upstream /v1/responses")
	r.boolVar(&p.TranscodeGeminiChat, "transcode-gemini-chat", false, "preset: map POST /v1beta/models/{model}:generateContent to upstream /v1/chat/completions")
	r.boolVar(&p.TranscodeGeminiResponses, "transcode-gemini-responses", false, "preset: map POST /v1beta/models/{model}:generateContent to upstream /v1/responses")
	r.boolVar(&p.TranscodeGeminiMessages, "transcode-gemini-messages", false, "preset: map POST /v1beta/models/{model}:generateContent to upstream /v1/messages")
	r.boolVar(&p.TranscodeResponsesGemini, "transcode-responses-gemini", false, "preset: map POST /v1/responses to upstream gemini /v1beta")
	r.boolVar(&p.TranscodeMessagesGemini, "transcode-messages-gemini", false, "preset: map POST /v1/messages to upstream gemini /v1beta")
	r.stringListVar(&p.NativeRouteFlags, "native-route", "repeatable natively served route: protocol@path with protocol responses|messages|chat|gemini|interactions (model identifier rewritten, body otherwise forwarded verbatim; gemini paths take the form <prefix>/models/{model}:generateContent)")
	r.boolVar(&p.NativeTruncateEnums, "native-truncate-enums", false, "safely truncate oversized tool-schema enums (both size arms tripped) on native routes to the longest prefix satisfying the size rule; loss policy and whole-schema safety gate every rewrite (off by default)")
	r.boolVar(&p.NativeNormalizeAgentContext, "native-normalize-agent-context", false, "on native Responses routes, rewrite a named function_call_output with no call_id (Codex untrusted agent context) into a user message carrying <external_NAME>...</external_NAME> markup, preserving every other byte (off by default)")
	r.boolVar(&p.Opencode, "opencode", false, "emit the first-party opencode request shape upstream (User-Agent, session affinity, client attribution)")
	r.stringVar(&p.OpencodeUserAgent, "opencode-user-agent", transcode.DefaultOpencodeUserAgent, "User-Agent the -opencode preset asserts upstream (the impersonation value)")
	r.stringVar(&p.OpencodeClient, "opencode-client", transcode.DefaultOpencodeClient, "x-opencode-client the -opencode preset asserts upstream")
	r.boolVar(&p.TranscodeStrictDefaults, "transcode-strict-defaults", false, "disable default loss approvals, capabilities, and query forwarding")
	r.stringListVar(&p.TranscodeAllowLosses, "transcode-allow-loss", "approved non-portable feature or !name to deny (repeatable)")
	r.stringListVar(&p.TranscodeChatCapabilities, "transcode-chat-capability", "enable chat upstream capability or !name to deny (repeatable)")
	r.stringListVar(&p.TranscodeAllowClientQuery, "transcode-allow-client-query", "forward client query parameter or !name to deny (repeatable)")
	r.stringListVar(&p.TranscodeConsumeClientQuery, "transcode-consume-client-query", "consume (drop with an observable loss) an allowed client query parameter instead of forwarding it (repeatable)")
	r.stringListVar(&p.TranscodeModelMap, "transcode-model", "map client model to upstream model: client=upstream (repeatable)")
	r.stringListVar(&p.TranscodeProfiles, "transcode-profile", "map profile name to upstream model and reasoning tier: name=model:tier (repeatable; tier optional, omit for model-only mapping)")
	r.int64Var(&p.TranscodeMaxRequestMB, "transcode-max-request-mb", defaultTranscodeMaxRequestMB, "max request body size retained for transcoding, in MiB")
	r.int64Var(&p.TranscodeMaxResponseMB, "transcode-max-response-mb", defaultTranscodeMaxResponseMB, "max response body size retained for transcoding, in MiB")
	r.stringVar(&p.TranscodeFlowLogDir, "transcode-flowlog-dir", "", "existing directory that receives one JSON record per transcoded exchange, capturing the full flow (client request, converted upstream request, upstream response, downstream response) unredacted; empty disables the recorder")
	r.boolVar(&p.TranscodeContinuity, "transcode-continuity", false, "opt-in per-conversation continuity store: retain the canonical conversation behind each emitted Responses id so a follow-up previous_response_id reconstructs against a stateless chat upstream (off by default; a miss degrades to the existing observable loss)")
	r.intVar(&p.TranscodeContinuityCap, "transcode-continuity-capacity", 0, "max retained conversation chains for the continuity store (0 = default 1024; negative rejected)")
	r.durationVar(&p.TranscodeContinuityTTL, "transcode-continuity-ttl", 0, "max age of a retained conversation chain (0 = default 30m; negative rejected)")
	r.intVar(&p.TranscodeSignatureCap, "transcode-gemini-signature-capacity", 0, "max retained Gemini function-call thought signatures (0 = default 4096; negative rejected)")
	r.durationVar(&p.TranscodeSignatureTTL, "transcode-gemini-signature-ttl", 0, "max age of a retained Gemini thought signature (0 = default 1h; negative rejected)")
	r.int64Var(&p.TranscodeSignatureMaxBytes, "transcode-gemini-signature-max-bytes", 0, "max total bytes of retained Gemini thought signatures (0 = default 67108864; negative rejected)")
	r.intVar(&p.TranscodeSignatureMaxEntry, "transcode-gemini-signature-max-entry-bytes", 0, "max bytes of one retained Gemini thought signature (0 = default 262144; negative rejected)")
	r.stringVar(&p.TranscodeAuth, "transcode-auth", "", "upstream auth mode for transcode: auto | none | bearer | x-api-key | api-key | goog-api-key | header (unset inherits the provider auth policy)")
	r.stringVar(&p.TranscodeAuthSource, "transcode-auth-source", "", "upstream auth secret source for transcode: inbound | env:VAR | file:PATH | provider")
	r.stringVar(&p.TranscodeAuthHeader, "transcode-auth-header", "", "custom upstream auth header name for transcode")
	r.stringVar(&p.TranscodeAnthropicVersion, "transcode-anthropic-version", defaultAnthropicVersionValue, "anthropic-version header value for transcode x-api-key")
	// The envelope key is server scope with a provider override. In a legacy
	// flat invocation the server registration already owns the name in the
	// shared FlagSet, so the value binds to the Server and every provider
	// inherits it; sectioned provider sections bind their own.
	if r.fs.Lookup("transcode-envelope-key") == nil {
		r.stringListVar(&p.TranscodeEnvelopeKeys, "transcode-envelope-key", transcodeEnvelopeKeyUsage)
		r.meta["transcode-envelope-key"] = flagMeta{scope: scopeServer, dual: true}
	}
	r.registerPrincipalFlags(&p.Principal, false)
	r.registerEnvelopeFlags(&p.Envelope, false)
	r.stringVar(&p.TranscodeEnvelopeAccountDomain, "transcode-envelope-account-domain", "", "explicit account-domain override for reasoning envelopes; empty derives it from the upstream target and the credential source (path-scoped tenants such as Vertex projects never collide)")
	r.stringVar(&p.TranscodeReasoningGroup, "transcode-reasoning-group", "", "target-compatibility group shared by models known to run on the same backend (1-128 chars [A-Za-z0-9._-]); empty means the exact upstream protocol and model")
	r.durationVar(&p.TranscodeAnthropicPing, "transcode-anthropic-ping-interval", 0, "emit Anthropic SSE ping keepalives at this interval on converted Messages streams, between message_start and the terminal event (0 disables)")
	r.stringVar(&p.TranscodeGeminiSignaturePlaceholder, "transcode-gemini-signature-placeholder", "", "thought-signature placeholder for a Gemini call with no stored signature: skip_thought_signature_validator (default) | context_engineering_is_the_way_to_go | raw:<literal> | base64:<value>")
	r.stringVar(&p.TranscodeChatReasoningReplay, "transcode-chat-reasoning-replay", "", "replay provider reasoning to a chat upstream: off (default) | reasoning_content | reasoning | reasoning_details | google_extra_content")
	r.boolVar(&p.TranscodeGeminiAutoContinue, "transcode-gemini-auto-continue", false, "follow a Gemini/Interactions upstream's continuation hops automatically, merging the hops into one client response")
	r.intVar(&p.TranscodeGeminiMaxContinuations, "transcode-gemini-max-continuations", 8, "maximum continuation hops per exchange (with -transcode-gemini-auto-continue; 0 selects default 8)")
	r.stringVar(&p.TranscodeAnthropicBlockBinding, "transcode-anthropic-thinking-block-binding", "", "Anthropic thinking block_binding prefix-mismatch behavior for a Messages upstream: off | error | drop_block (default off); the thinking-binding beta is merged into any existing Anthropic-Beta header")
	r.stringVar(&p.TranscodeAnthropicThinkingCascade, "transcode-anthropic-thinking-cascade", "", "Anthropic thinking-run gap policy for a Messages upstream: prune-prefix (default) | drop-all | none")
	r.stringVar(&p.TranscodeResponsesReasoningIDPolicy, "transcode-responses-reasoning-id-policy", "", "replayed Responses reasoning id policy: preserve (default) | omit (keeps encrypted_content)")
	r.boolVar(&p.TranscodeResponsesIncludeEncryptedReasoning, "transcode-responses-include-encrypted-reasoning", true, "add include:[\"reasoning.encrypted_content\"] to a Responses request")

	// Upstream transport and Sesame endpoint options.
	r.stringVar(&p.Transport, "transport", "", "upstream transport mode: direct | sesame (default: direct unless an RC dial target, -rc-server or -sesame-endpoint, is configured)")
	r.stringVar(&p.SesameEndpoint, "sesame-endpoint", "", "sesame endpoint to dial through via RemoteControl (host[:port] or http(s)://host[:port]; a bracketed IPv6 host is accepted)")
	r.stringVar(&p.SesameTokenEnv, "sesame-token-env", "", "environment variable name providing the sesame endpoint bearer token (requires a TLS sesame channel)")
	r.stringVar(&p.SesameCACert, "sesame-ca-cert", "", "CA certificate for sesame endpoint mTLS verification (file:PATH, base64:DATA, or a bare path)")
	r.stringVar(&p.SesameClientCert, "sesame-client-cert", "", "client certificate for sesame endpoint mTLS (file:PATH, base64:DATA, or a bare path)")
	r.stringVar(&p.SesameClientKey, "sesame-client-key", "", "client private key for sesame endpoint mTLS (file:PATH, base64:DATA, or a bare path)")
	r.stringVar(&p.SesameServerName, "sesame-server-name", "", "TLS SNI override for sesame endpoint channel")

	// RemoteControl.NetConn dial target.
	r.stringVar(&p.RCServer, "rc-server", "", "RemoteControl.NetConn gRPC server address (host:port) this provider's upstream connections dial through (empty = direct dialing)")
	r.boolVar(&p.RCChannelTLS, "rc-channel-tls", false, "enable TLS on the gRPC channel to the RC server")
	r.stringVar(&p.RCChannelCert, "rc-channel-cert", "", "client certificate for mTLS on the gRPC channel to the RC server (file:PATH or base64:DATA; requires -rc-channel-tls and -rc-channel-key)")
	r.stringVar(&p.RCChannelKey, "rc-channel-key", "", "client private key for mTLS on the gRPC channel to the RC server (file:PATH or base64:DATA; requires -rc-channel-tls and -rc-channel-cert)")
	r.stringVar(&p.RCChannelCA, "rc-channel-ca", "", "CA for verifying the RC server certificate on the gRPC channel (file:PATH or base64:DATA; requires -rc-channel-tls)")
	r.stringVar(&p.RCChannelServerName, "rc-channel-server-name", "", "TLS SNI override for the gRPC channel to the RC server (requires -rc-channel-tls)")
	r.boolVar(&p.RCChannelInsecure, "rc-channel-insecure", false, "skip TLS certificate verification on the gRPC channel to the RC server (requires -rc-channel-tls)")
	r.durationVar(&p.RCDialTimeout, "rc-dial-timeout", 0, "timeout for the remote dial through the RC server (0 = no timeout)")
	r.boolVar(&p.RCTerminateTLS, "rc-terminate-tls", false, "terminate upstream TLS at the RC server instead of inside the proxy (enables the -rc-target-* options; rejected on a plaintext http upstream, which has no handshake to terminate)")
	r.stringVar(&p.RCTargetServerName, "rc-target-server-name", "", "TLS SNI for the upstream handshake terminated at the RC server (requires -rc-terminate-tls)")
	r.stringListVar(&p.RCTargetALPN, "rc-target-alpn", "ALPN protocol offered during the upstream TLS handshake terminated at the RC server (repeatable; requires -rc-terminate-tls; only http/1.1 is accepted because the terminated connection carries HTTP/1.1 only)")
	r.stringVar(&p.RCTargetMinVersion, "rc-target-min-version", "", "minimum upstream TLS version: 1.0, 1.1, 1.2, or 1.3 (requires -rc-terminate-tls)")
	r.stringVar(&p.RCTargetMaxVersion, "rc-target-max-version", "", "maximum upstream TLS version: 1.0, 1.1, 1.2, or 1.3 (requires -rc-terminate-tls)")
	r.stringVar(&p.RCTargetClientHello, "rc-target-client-hello", "", "decomposed wire-level ClientHelloSpec for the upstream handshake as protojson (file:PATH, base64:DATA, or inline JSON; requires -rc-terminate-tls; empty = engine default; an ALPN extension must be a well-formed list offering only http/1.1; the server fails closed on any dimension it cannot honour exactly)")
	r.boolVar(&p.RCTargetInsecure, "rc-target-insecure", false, "skip upstream TLS certificate verification for the handshake terminated at the RC server (requires -rc-terminate-tls)")
	r.stringVar(&p.RCTargetCA, "rc-target-ca", "", "CA for verifying the upstream certificate during the handshake terminated at the RC server (file:PATH or base64:DATA; requires -rc-terminate-tls)")
	r.stringVar(&p.RCTargetCert, "rc-target-cert", "", "client certificate for upstream mTLS terminated at the RC server (file:PATH or base64:DATA; requires -rc-terminate-tls and -rc-target-key)")
	r.stringVar(&p.RCTargetKey, "rc-target-key", "", "client private key for upstream mTLS terminated at the RC server (file:PATH or base64:DATA; requires -rc-terminate-tls and -rc-target-cert)")
	r.stringListVar(&p.RCProxyHop, "rc-proxy-hop", "egress proxy hop ahead of the upstream dial: http-connect|socks5@host:port[;user=U][;pass=P][;header=H] (repeatable)")
	r.boolVar(&p.RCFlowControl, "rc-flow-control", false, "advertise flow-control support on the RC stream (switches to the in-stream control path)")
	r.boolVar(&p.RCOpportunisticTLS, "rc-opportunistic-tls", false, "advertise opportunistic TLS upgrade support on the RC stream")
	r.intVar(&p.RCWindowSize, "rc-window-size", 0, "flow-control window size for the RC stream (0 = server default; requires -rc-flow-control)")

	// Circuit breaker.
	r.boolVar(&p.CBEnabled, "circuit-breaker", defaultCBEnabled, "enable the circuit breaker")
	r.intVar(&p.CBThreshold, "cb-threshold", defaultCBThreshold, "failures within window to trip circuit breaker")
	r.durationVar(&p.CBWindow, "cb-window", defaultCBWindow, "circuit breaker failure counting window")
	r.durationVar(&p.CBOpenTimeout, "cb-open-timeout", defaultCBOpenTimeout, "time before circuit breaker probes (half-open)")
	r.durationVar(&p.CBMaxOpen, "cb-max-open-timeout", defaultCBMaxOpen, "max circuit breaker open timeout after backoff")
	r.durationVar(&p.CBPenalty, "cb-penalty", defaultCBPenalty, "base phantom concurrency hold time")
	r.durationVar(&p.CBMaxPenalty, "cb-max-penalty", defaultCBMaxPenalty, "max phantom concurrency hold time")
}

// newFlagSet returns a FlagSet configured for our controlled error reporting:
// parsing failures are returned as errors, never written to stderr.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// flagMetadata returns the name → metadata map for every known flag.
// It is built once by registering against throwaway targets; the walker uses it
// to recognize flags and classify booleans.
//
// The provider scope registers first so that the server registration of
// -h/-help wins the shared map slot: help is legal at EVERY scope, and a
// server-scope entry keeps the sectioned parser's mixed-mode check from
// rejecting a bare -h at server scope.
func flagMetadata() map[string]flagMeta {
	meta := make(map[string]flagMeta)
	registerProviderFlags(&registrar{fs: newFlagSet("meta"), meta: meta}, &Provider{})
	registerServerFlags(&registrar{fs: newFlagSet("meta"), meta: meta}, &Server{})
	return meta
}
