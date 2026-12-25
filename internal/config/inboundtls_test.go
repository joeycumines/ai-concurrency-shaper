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

package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testCertificatePair writes a self-signed certificate and its key into dir,
// returning file: material for both.
func testCertificatePair(t *testing.T, dir, name string) (certMaterial, keyMaterial string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{name},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, name+".pem")
	keyPath := filepath.Join(dir, name+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return "file:" + certPath, "file:" + keyPath
}

func TestInboundTLSConfig(t *testing.T) {
	dir := t.TempDir()
	certMaterial, keyMaterial := testCertificatePair(t, dir, "server")

	t.Run("material requires bind tls", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mut  func(*Server)
			want string
		}{
			{"cert", func(s *Server) { s.BindCert = certMaterial }, "-bind-cert requires -bind-tls"},
			{"key", func(s *Server) { s.BindKey = keyMaterial }, "-bind-key requires -bind-tls"},
			{"client ca", func(s *Server) { s.BindClientCA = certMaterial }, "-bind-client-ca requires -bind-tls"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var s Server
				tc.mut(&s)
				if err := s.validateInboundTLS(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
			})
		}
	})

	t.Run("bind tls requires cert and key", func(t *testing.T) {
		var s Server
		s.BindTLS = true
		if err := s.validateInboundTLS(); err == nil || !strings.Contains(err.Error(), "-bind-cert and -bind-key") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("resolved config", func(t *testing.T) {
		var s Server
		s.BindTLS = true
		s.BindCert = certMaterial
		s.BindKey = keyMaterial
		if err := s.validateInboundTLS(); err != nil {
			t.Fatalf("validate: %v", err)
		}
		resolved, err := s.InboundTLSConfig()
		if err != nil || resolved == nil {
			t.Fatalf("InboundTLSConfig = %v, %v", resolved, err)
		}
		if resolved.MinVersion != tls.VersionTLS12 || len(resolved.Certificates) != 1 {
			t.Fatalf("resolved = %+v", resolved)
		}
		if resolved.ClientAuth != tls.NoClientCert {
			t.Fatalf("ClientAuth = %v without a client CA", resolved.ClientAuth)
		}
	})

	t.Run("client ca enforces mtls", func(t *testing.T) {
		var s Server
		s.BindTLS = true
		s.BindCert = certMaterial
		s.BindKey = keyMaterial
		s.BindClientCA = certMaterial
		if err := s.validateInboundTLS(); err != nil {
			t.Fatalf("validate: %v", err)
		}
		resolved, err := s.InboundTLSConfig()
		if err != nil || resolved == nil {
			t.Fatalf("InboundTLSConfig = %v, %v", resolved, err)
		}
		if resolved.ClientAuth != tls.RequireAndVerifyClientCert || resolved.ClientCAs == nil {
			t.Fatalf("resolved = ClientAuth %v, ClientCAs %v", resolved.ClientAuth, resolved.ClientCAs)
		}
	})

	t.Run("mismatched key", func(t *testing.T) {
		_, otherKey := testCertificatePair(t, t.TempDir(), "other")
		var s Server
		s.BindTLS = true
		s.BindCert = certMaterial
		s.BindKey = otherKey
		if err := s.validateInboundTLS(); err == nil || !strings.Contains(err.Error(), "-bind-cert/-bind-key") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("invalid client ca", func(t *testing.T) {
		var s Server
		s.BindTLS = true
		s.BindCert = certMaterial
		s.BindKey = keyMaterial
		s.BindClientCA = "base64:" + base64.StdEncoding.EncodeToString([]byte("not a certificate"))
		if err := s.validateInboundTLS(); err == nil || !strings.Contains(err.Error(), "no certificate authority found") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("unresolved config", func(t *testing.T) {
		var s Server
		s.BindTLS = true
		if _, err := s.InboundTLSConfig(); err == nil || !strings.Contains(err.Error(), "not been resolved") {
			t.Fatalf("error = %v", err)
		}
	})
}
