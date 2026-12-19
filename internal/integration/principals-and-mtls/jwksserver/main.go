// Command jwks serves Dex's public keys over HTTPS with a certificate signed
// by the suite's private CA, so the shaper's JWT verifier exercises its
// https JWKS source and CA flag against a real identity provider.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"io"
	"log"
	"net/http"
	"time"
)

func main() {
	dexKeys := flag.String("dex-keys", "", "Dex JWKS URL to mirror")
	certFile := flag.String("cert", "", "TLS certificate (PEM)")
	keyFile := flag.String("key", "", "TLS private key (PEM)")
	flag.Parse()
	if *dexKeys == "" || *certFile == "" || *keyFile == "" {
		log.Fatal("jwks: -dex-keys, -cert, and -key are required")
	}
	certificate, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		log.Fatalf("jwks: load key pair: %v", err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		resp, err := client.Get(*dexKeys)
		if err != nil {
			http.Error(w, "dex unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	// The plaintext health endpoint lets the compose healthcheck run without
	// trusting the suite CA.
	health := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := client.Get(*dexKeys)
		if err != nil {
			http.Error(w, "dex unavailable", http.StatusServiceUnavailable)
			return
		}
		resp.Body.Close()
		w.WriteHeader(http.StatusOK)
	})}
	go func() {
		if err := health.ListenAndServe(); err != nil {
			log.Printf("jwks: health endpoint: %v", err)
		}
	}()
	server := &http.Server{
		Addr:    ":8443",
		Handler: mux,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{certificate},
		},
	}
	if err := server.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
		log.Fatalf("jwks: %v", err)
	}
	_ = server.Shutdown(context.Background())
}
