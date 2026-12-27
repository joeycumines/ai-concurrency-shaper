package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// controlHTTPClient bounds every control-API and metrics call so a hung
// endpoint cannot block a command past its own timeout.
var controlHTTPClient = &http.Client{Timeout: 30 * time.Second}

// simBase resolves the simulator control URL: explicit flag, else the
// Compose service name.
func simBase(flagValue string) string {
	if flagValue != "" {
		return strings.TrimRight(flagValue, "/")
	}
	return "http://upstream:18081"
}

func simPost(base, path string) error {
	return simPostBody(base, path, nil)
}

func simPostBody(base, path string, body []byte) error {
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := controlHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reply, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("POST %s: status %d: %s", path, resp.StatusCode, string(reply))
	}
	return nil
}

func simGet(base, path string) ([]byte, int, error) {
	return simGetContext(context.Background(), base, path)
}

func simGetContext(ctx context.Context, base, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := controlHTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return body, resp.StatusCode, err
}

// simWaitHeld polls until the profile parks a stream.
func simWaitHeld(base, profile string, timeout time.Duration) error {
	if base == "" {
		base = simBase("")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, status, err := simGetContext(ctx, base, "/control/held?profile="+url.QueryEscape(profile))
		if err == nil && status == http.StatusOK {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("timed out after %s waiting for profile %q to hold a stream", timeout, profile)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runSim implements the `sim` subcommand.
func runSim(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing sim command (want reset, script, requests, events, release, wait-held, oauth)")
	}
	sub := args[0]
	fs := newFlagSet("sim")
	control := fs.String("control", "", "simulator control base URL")
	profile := fs.String("profile", "", "profile name")
	file := fs.String("file", "", "script file")
	timeout := fs.Duration("timeout", 30*time.Second, "wait timeout")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	base := simBase(*control)
	withProfile := func(path string) string {
		if *profile == "" {
			return path
		}
		return path + "?profile=" + url.QueryEscape(*profile)
	}
	switch sub {
	case "reset":
		return simPost(base, "/control/reset")
	case "script":
		if *file == "" {
			return fmt.Errorf("script requires -file")
		}
		data, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		resp, err := http.Post(base+withProfile("/control/script"), "application/json", bytes.NewReader(data))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return fmt.Errorf("script: status %d: %s", resp.StatusCode, string(body))
		}
		return nil
	case "requests", "events":
		body, status, err := simGet(base, withProfile("/control/"+sub))
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("%s: status %d", sub, status)
		}
		fmt.Println(string(body))
		return nil
	case "release":
		return simPost(base, withProfile("/control/release"))
	case "oauth":
		if *file == "" {
			return fmt.Errorf("oauth requires -file")
		}
		data, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		return simPostBody(base, withProfile("/control/oauth"), data)
	case "wait-held":
		return simWaitHeld(base, *profile, *timeout)
	default:
		return fmt.Errorf("unknown sim command %q (want reset, script, requests, events, release, wait-held, oauth)", sub)
	}
}
