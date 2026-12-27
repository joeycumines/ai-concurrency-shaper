// Command jwks serves Dex's public keys over HTTPS with a certificate signed
// by the suite's private CA, so the shaper's JWT verifier exercises its
// https JWKS source and CA flag against a real identity provider. It also
// publishes a suite-owned signing key so the driver can mint tokens with
// controlled headers and claims.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"log"
	"net/http"
	"os"
	"time"
)

const suiteKeyID = "suite-jwks"

// suiteJWK derives the public EC JWK of the suite's signing key.
func suiteJWK(keyPath string) (map[string]any, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errInvalidPEM
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	if key.Curve.Params().BitSize != 256 {
		return nil, errUnsupportedCurve
	}
	size := (key.Curve.Params().BitSize + 7) / 8
	return map[string]any{
		"kty": "EC",
		"crv": "P-256",
		"kid": suiteKeyID,
		"alg": "ES256",
		"use": "sig",
		"x":   base64.RawURLEncoding.EncodeToString(key.X.FillBytes(make([]byte, size))),
		"y":   base64.RawURLEncoding.EncodeToString(key.Y.FillBytes(make([]byte, size))),
	}, nil
}

type constantError string

func (e constantError) Error() string { return string(e) }

const (
	errInvalidPEM       = constantError("jwks: the signing key is not PEM")
	errUnsupportedCurve = constantError("jwks: the signing key is not P-256")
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
	suite, err := suiteJWK(*keyFile)
	if err != nil {
		log.Fatalf("jwks: load suite signing key: %v", err)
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
		if resp.StatusCode != http.StatusOK {
			http.Error(w, "dex keys unavailable", resp.StatusCode)
			return
		}
		var document struct {
			Keys []json.RawMessage `json:"keys"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&document); err != nil {
			http.Error(w, "dex keys malformed", http.StatusBadGateway)
			return
		}
		suiteRaw, err := json.Marshal(suite)
		if err != nil {
			http.Error(w, "suite key malformed", http.StatusInternalServerError)
			return
		}
		document.Keys = append(document.Keys, suiteRaw)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(document)
	})
	// The plaintext health endpoint lets the compose healthcheck run without
	// trusting the suite CA. It is healthy only when Dex answers 200.
	health := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := client.Get(*dexKeys)
		if err != nil {
			http.Error(w, "dex unavailable", http.StatusServiceUnavailable)
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			http.Error(w, "dex keys unavailable", http.StatusServiceUnavailable)
			return
		}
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
