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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
)

// validateInboundTLS refuses an incoherent inbound TLS configuration before
// any socket binds: material without -bind-tls is almost certainly a mistake,
// and -bind-tls without a certificate and key cannot handshake.
func (s *Server) validateInboundTLS() error {
	s.inboundTLS = nil
	if !s.BindTLS {
		switch {
		case s.BindCert != "":
			return errors.New("-bind-cert requires -bind-tls")
		case s.BindKey != "":
			return errors.New("-bind-key requires -bind-tls")
		case s.BindClientCA != "":
			return errors.New("-bind-client-ca requires -bind-tls")
		}
		return nil
	}
	if s.BindCert == "" || s.BindKey == "" {
		return errors.New("-bind-tls requires both -bind-cert and -bind-key")
	}
	config, err := s.buildInboundTLSConfig()
	if err != nil {
		return err
	}
	s.inboundTLS = config
	return nil
}

// InboundTLSConfig builds the server-scope inbound TLS configuration, or nil
// when -bind-tls is off. A configured client CA enforces verified client
// certificates (mTLS).
func (s *Server) InboundTLSConfig() (*tls.Config, error) {
	if !s.BindTLS {
		return nil, nil
	}
	if s.inboundTLS == nil {
		return nil, errors.New("inbound TLS has not been resolved")
	}
	return s.inboundTLS.Clone(), nil
}

func (s *Server) buildInboundTLSConfig() (*tls.Config, error) {
	certPEM, err := rcclient.DecodeMaterial(s.BindCert)
	if err != nil {
		return nil, fmt.Errorf("-bind-cert: %w", err)
	}
	keyPEM, err := rcclient.DecodeMaterial(s.BindKey)
	if err != nil {
		return nil, fmt.Errorf("-bind-key: %w", err)
	}
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("-bind-cert/-bind-key: %w", err)
	}
	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
	}
	if s.BindClientCA != "" {
		caPEM, err := rcclient.DecodeMaterial(s.BindClientCA)
		if err != nil {
			return nil, fmt.Errorf("-bind-client-ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("-bind-client-ca: no certificate authority found")
		}
		tlsConfig.ClientCAs = pool
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return tlsConfig, nil
}
