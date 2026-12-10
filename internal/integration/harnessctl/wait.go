package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"
)

// repeatable collects a repeatable string flag.
type repeatable []string

func (r *repeatable) String() string { return fmt.Sprint([]string(*r)) }
func (r *repeatable) Set(v string) error {
	*r = append(*r, v)
	return nil
}

// poll calls check every 250ms until it succeeds or the deadline passes.
func poll(timeout time.Duration, check func() error) error {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if err := check(); err == nil {
			return nil
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			return last
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// runWait waits for every declared dependency to become ready.
func runWait(args []string) error {
	fs := newFlagSet("wait")
	var metrics, httpURLs, sshTargets repeatable
	timeout := fs.Duration("timeout", 60*time.Second, "overall wait timeout")
	fs.Var(&metrics, "metrics", "metrics URL expected to answer 200 (repeatable)")
	fs.Var(&httpURLs, "http", "HTTP URL expected to answer 200 (repeatable)")
	fs.Var(&sshTargets, "ssh", "agent container SSH service expected to accept the key (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, target := range append(append([]string{}, metrics...), httpURLs...) {
		target := target
		if err := poll(*timeout, func() error {
			resp, err := client.Get(target)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("GET %s: status %d", target, resp.StatusCode)
			}
			return nil
		}); err != nil {
			writeJSON(os.Stdout, map[string]any{"ok": false, "url": target, "error": err.Error()})
			return err
		}
	}
	for _, service := range sshTargets {
		service := service
		if err := poll(*timeout, func() error {
			_, _, err := sshRun(service, "true", 10*time.Second)
			return err
		}); err != nil {
			writeJSON(os.Stdout, map[string]any{"ok": false, "ssh": service, "error": err.Error()})
			return err
		}
	}
	writeJSON(os.Stdout, map[string]any{"ok": true})
	return nil
}

// writeJSON prints one JSON document.
func writeJSON(file *os.File, v any) {
	enc := json.NewEncoder(file)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
