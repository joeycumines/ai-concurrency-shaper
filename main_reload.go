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

package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/config"
)

// startEnvelopeReloads re-reads the envelope key sources on the opt-in interval
// and, where supported, on SIGHUP, until ctx ends. The returned function waits
// for the reload goroutine, if any.
//
// SIGHUP is also how a closing terminal ends its foreground process, and
// catching it removes that default. It is therefore caught only when it has
// keys to reload and no dashboard owns the terminal; otherwise a closed
// terminal would leave the proxy running unattended with its port bound.
func startEnvelopeReloads(ctx context.Context, cfg *config.Config) (wait func()) {
	var signals []os.Signal
	if !cfg.Server.TUI && cfg.HasReloadableEnvelopeKeys() {
		signals = envelopeReloadSignals()
	}
	interval := cfg.Server.TranscodeEnvelopeKeyReloadInterval
	if len(signals) == 0 && interval <= 0 {
		return func() {}
	}
	// One slot coalesces the signals that arrive during a reload into a single
	// follow-up.
	signaled := make(chan os.Signal, 1)
	if len(signals) > 0 {
		signal.Notify(signaled, signals...)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer signal.Stop(signaled)
		var tick <-chan time.Time
		if interval > 0 {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			tick = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-signaled:
			case <-tick:
			}
			err := cfg.ReloadEnvelopeKeys(ctx)
			switch {
			case ctx.Err() != nil:
				// Shutdown interrupted the reload: its outcome is moot.
				return
			case err != nil:
				log.Printf("transcode: envelope keyring reload failed: %v", err)
			default:
				log.Printf("transcode: envelope keyring reloaded")
			}
		}
	}()
	return func() { <-done }
}
