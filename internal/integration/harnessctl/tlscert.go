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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// listFlag collects one repeatable string flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// runTLSCert writes a fresh CA and a server certificate for the given DNS and
// IP names. Suites that need ephemeral material (the subscription OAuth/TLS
// flow and the SSH harness) generate it at run time; the static CA and
// certificates under internal/integration/*/fixtures are test-only fixtures
// trusted by nothing but the suites that mount them.
func runTLSCert(args []string) error {
	fs := newFlagSet("tlscert")
	dir := fs.String("dir", "", "output directory (required)")
	var hosts, ips listFlag
	fs.Var(&hosts, "host", "DNS subject alternative name (repeatable)")
	fs.Var(&ips, "ip", "IP subject alternative name (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *dir == "" {
		return errors.New("-dir is required")
	}
	if len(hosts) == 0 && len(ips) == 0 {
		return errors.New("at least one -host or -ip is required")
	}
	now := time.Now()
	notAfter := now.AddDate(10, 0, 0)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "shaper integration CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              notAfter,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "shaper integration upstream"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverTemplate.DNSNames = append([]string(nil), hosts...)
	for _, raw := range ips {
		ip := net.ParseIP(raw)
		if ip == nil {
			return fmt.Errorf("-ip %q is not an IP address", raw)
		}
		serverTemplate.IPAddresses = append(serverTemplate.IPAddresses, ip)
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	for _, file := range []struct {
		name string
		mode os.FileMode
		kind string
		data []byte
	}{
		{"ca.pem", 0o644, "CERTIFICATE", caDER},
		{"server.pem", 0o644, "CERTIFICATE", serverDER},
		{"server.key", 0o600, "EC PRIVATE KEY", keyDER},
	} {
		path := filepath.Join(*dir, file.name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: file.kind, Bytes: file.data}), file.mode); err != nil {
			return err
		}
	}
	return nil
}
