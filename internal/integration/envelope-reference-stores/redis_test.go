package integration

// A minimal RESP2 client for inspecting what actually lands in Redis.

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// respConn is one Redis connection.
type respConn struct {
	conn   net.Conn
	reader *bufio.Reader
}

// redisTLSConfig trusts the suite CA and presents the client certificate.
func redisTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	caPEM, err := os.ReadFile("/fixtures/ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("fixture CA is not a certificate")
	}
	certificate, err := tls.LoadX509KeyPair("/fixtures/client.pem", "/fixtures/client-key.pem")
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{certificate},
		ServerName:   "redis8",
		MinVersion:   tls.VersionTLS12,
	}
}

// dialRedis connects, optionally over TLS, and authenticates.
func dialRedis(t *testing.T, addr string, tlsConfig *tls.Config, user, password string) *respConn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	if tlsConfig != nil {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.Handshake(); err != nil {
			t.Fatalf("tls handshake %s: %v", addr, err)
		}
		conn = tlsConn
	}
	client := &respConn{conn: conn, reader: bufio.NewReader(conn)}
	t.Cleanup(func() { conn.Close() })
	if password != "" {
		if user != "" {
			client.command(t, "AUTH", user, password)
		} else {
			client.command(t, "AUTH", password)
		}
	}
	return client
}

// command sends one command and parses its reply.
func (c *respConn) command(t *testing.T, args ...string) any {
	t.Helper()
	if err := c.conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&out, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(c.conn, out.String()); err != nil {
		t.Fatalf("write command %v: %v", args, err)
	}
	reply, err := readRESPReply(c.reader)
	if err != nil {
		t.Fatalf("read reply for %v: %v", args, err)
	}
	return reply
}

// readRESPReply parses one RESP2/RESP3 reply.
func readRESPReply(reader *bufio.Reader) (any, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 {
		return nil, fmt.Errorf("malformed reply %q", line)
	}
	payload := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return payload, nil
	case '-':
		return nil, fmt.Errorf("redis error: %s", payload)
	case ':':
		return strconv.ParseInt(payload, 10, 64)
	case '_':
		return nil, nil
	case '$':
		length, err := strconv.Atoi(payload)
		if err != nil || length < 0 {
			return nil, nil
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		return string(buf[:length]), nil
	case '*':
		count, err := strconv.Atoi(payload)
		if err != nil || count < 0 {
			return nil, nil
		}
		values := make([]any, 0, count)
		for range count {
			value, err := readRESPReply(reader)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	default:
		return nil, fmt.Errorf("unsupported reply type %q", line[0])
	}
}

// shutdown stops the server; Redis closes the connection without a reply.
func (c *respConn) shutdown(t *testing.T) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c.conn, "*2\r\n$8\r\nSHUTDOWN\r\n$6\r\nNOSAVE\r\n")
	_, _ = readRESPReply(c.reader)
}

// scanKeys lists every key matching pattern.
func (c *respConn) scanKeys(t *testing.T, pattern string) []string {
	t.Helper()
	var keys []string
	cursor := "0"
	for {
		reply := c.command(t, "SCAN", cursor, "MATCH", pattern, "COUNT", "100")
		values, ok := reply.([]any)
		if !ok || len(values) != 2 {
			t.Fatalf("unexpected SCAN reply %v", reply)
		}
		cursor, _ = values[0].(string)
		entries, _ := values[1].([]any)
		for _, entry := range entries {
			if key, ok := entry.(string); ok {
				keys = append(keys, key)
			}
		}
		if cursor == "0" {
			return keys
		}
	}
}

// get returns one key's value.
func (c *respConn) get(t *testing.T, key string) (string, bool) {
	t.Helper()
	reply := c.command(t, "GET", key)
	value, ok := reply.(string)
	return value, ok
}

// set overwrites one key's value.
func (c *respConn) set(t *testing.T, key, value string) {
	t.Helper()
	c.command(t, "SET", key, value)
}

// redis8Conn connects to the TLS Redis 8 with the ACL user.
func redis8Conn(t *testing.T) *respConn {
	t.Helper()
	return dialRedis(t, "redis8:6379", redisTLSConfig(t), "acluser", "aclpass")
}
