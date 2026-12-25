package transcode

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pure-stdlib RESP client and reference store for Redis/Valkey. No third-party
// dependency: the wire protocol is small enough to speak directly.

// redisProtoError is a server error reply ("-ERR ...").
type redisProtoError string

func (e redisProtoError) Error() string {
	// Redis errors are remote text and may echo an authentication argument.
	code, _, _ := strings.Cut(string(e), " ")
	switch code {
	case "ERR", "NOAUTH", "WRONGPASS", "NOPERM", "BUSY", "LOADING", "READONLY", "OOM", "MOVED", "ASK":
		return "redis: " + code
	default:
		return "redis: server rejected command"
	}
}

// RedisReferenceConfig configures one Redis-backed reference store.
type RedisReferenceConfig struct {
	// Addr is host:port from the redis:// or rediss:// URL.
	Addr string
	// DB is the selected database (the URL path), 0 when absent.
	DB int
	// TLS enables rediss://.
	TLS *tls.Config
	// User and Password authenticate the connection; User may be empty for
	// the single-argument AUTH form.
	User     string
	Password string
	// Timeout bounds one operation (default 2s).
	Timeout time.Duration
	// OnDialError, when set, observes dial outcomes for diagnostics.
	OnDialError func(error)
}

// DefaultReferenceStoreTimeout bounds one Redis operation.
const DefaultReferenceStoreTimeout = 2 * time.Second

// redisIdlePool bounds idle connections kept for reuse.
const redisIdlePool = 16

// redisIdleTimeout bounds how long an idle connection stays reusable: a server
// or a middlebox may drop a quiet connection, and the drop shows only when a
// command on it fails.
const redisIdleTimeout = 30 * time.Second

// redisIdleConn is one pooled connection and when it was last used.
type redisIdleConn struct {
	conn  net.Conn
	since time.Time
}

// RedisReferenceStore is the pooled Redis-backed ReasoningReferenceStore.
type RedisReferenceStore struct {
	cfg RedisReferenceConfig

	mu     sync.Mutex
	idle   []redisIdleConn // least recently used first
	open   int
	closed bool
	now    func() time.Time
}

// compareAndDeleteScript atomically deletes a key only when its value matches.
// It works on Redis 2.6+, Redis 6.0, Redis 8, and Valkey.
const compareAndDeleteScript = `if redis.call('GET',KEYS[1])==ARGV[1] then return redis.call('DEL',KEYS[1]) else return 0 end`

// NewRedisReferenceStore validates the connection with PING and returns the
// store. A failed validation closes whatever it opened.
func NewRedisReferenceStore(ctx context.Context, cfg RedisReferenceConfig) (*RedisReferenceStore, error) {
	if cfg.Addr == "" {
		return nil, errors.New("redis reference store: missing address")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultReferenceStoreTimeout
	}
	store := &RedisReferenceStore{cfg: cfg, now: time.Now}
	reply, err := store.do(ctx, "PING")
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("redis reference store: %w", err)
	}
	if text, _ := reply.(string); text != "PONG" {
		_ = store.Close()
		return nil, errors.New("redis reference store: unexpected PING reply")
	}
	return store, nil
}

// dial opens one authenticated connection.
func (s *RedisReferenceStore) dial(ctx context.Context) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: s.cfg.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		s.reportDialError(err)
		return nil, err
	}
	if s.cfg.TLS != nil {
		tlsConn := tls.Client(conn, s.cfg.TLS)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			s.reportDialError(err)
			return nil, err
		}
		conn = tlsConn
	}
	reader := bufio.NewReader(conn)
	if s.cfg.Password != "" {
		args := []string{"AUTH", s.cfg.Password}
		if s.cfg.User != "" {
			args = []string{"AUTH", s.cfg.User, s.cfg.Password}
		}
		if _, _, err := redisRoundTrip(ctx, conn, reader, args...); err != nil {
			conn.Close()
			s.reportDialError(err)
			return nil, fmt.Errorf("AUTH: %w", err)
		}
	}
	if s.cfg.DB != 0 {
		if _, _, err := redisRoundTrip(ctx, conn, reader, "SELECT", strconv.Itoa(s.cfg.DB)); err != nil {
			conn.Close()
			s.reportDialError(err)
			return nil, fmt.Errorf("SELECT %d: %w", s.cfg.DB, err)
		}
	}
	return conn, nil
}

// reportDialError publishes a dial failure when an observer is configured.
func (s *RedisReferenceStore) reportDialError(err error) {
	if s.cfg.OnDialError != nil {
		s.cfg.OnDialError(err)
	}
}

// acquire takes the most recently used pooled connection or dials a fresh one.
// When fresh is set, or when even that connection sat idle too long, the whole
// pool is dropped first: what made one idle connection stale (a server restart,
// an idle timeout) made the others stale too.
func (s *RedisReferenceStore) acquire(ctx context.Context, fresh bool) (net.Conn, bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, errors.New("redis reference store is closed")
	}
	if n := len(s.idle); !fresh && n > 0 && s.now().Sub(s.idle[n-1].since) < redisIdleTimeout {
		conn := s.idle[n-1].conn
		s.idle = s.idle[:n-1]
		s.mu.Unlock()
		return conn, true, nil
	}
	dropped := s.idle
	s.idle = nil
	s.open += 1 - len(dropped)
	s.mu.Unlock()
	for _, idle := range dropped {
		idle.conn.Close()
	}
	conn, err := s.dial(ctx)
	if err != nil {
		s.mu.Lock()
		s.open--
		s.mu.Unlock()
		return nil, false, err
	}
	return conn, false, nil
}

// release returns a healthy connection to the pool or closes it.
func (s *RedisReferenceStore) release(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.idle) >= redisIdlePool {
		conn.Close()
		s.open--
		return
	}
	s.idle = append(s.idle, redisIdleConn{conn: conn, since: s.now()})
}

// discard closes a broken connection.
func (s *RedisReferenceStore) discard(conn net.Conn) {
	conn.Close()
	s.mu.Lock()
	s.open--
	s.mu.Unlock()
}

// do runs one command, retrying once on a fresh connection when a POOLED one
// fails before any reply byte arrived: the server closed it while idle.
func (s *RedisReferenceStore) do(ctx context.Context, args ...string) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	for fresh := false; ; fresh = true {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, pooled, err := s.acquire(ctx, fresh)
		if err != nil {
			return nil, err
		}
		reply, beforeReply, err := redisRoundTrip(ctx, conn, bufio.NewReader(conn), args...)
		if err == nil {
			s.release(conn)
			return reply, nil
		}
		s.discard(conn)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// EVAL may have deleted a record before the connection failed; a
		// second call cannot distinguish this from an unauthorized miss.
		if !pooled || !beforeReply || args[0] == "EVAL" {
			return nil, err
		}
	}
}

// Put stores one value with a PX expiry.
func (s *RedisReferenceStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = DefaultReferenceStoreTTL
	}
	millis := max(ttl.Milliseconds(),
		// Redis refuses a zero PX expiry.
		1)
	_, err := s.do(ctx, "SET", key, string(value), "PX", strconv.FormatInt(millis, 10))
	return err
}

// Get returns one value, or a clean miss.
func (s *RedisReferenceStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	reply, err := s.do(ctx, "GET", key)
	if err != nil {
		return nil, false, err
	}
	switch value := reply.(type) {
	case nil:
		return nil, false, nil
	case string:
		return []byte(value), true, nil
	default:
		return nil, false, fmt.Errorf("redis: unexpected GET reply %T", reply)
	}
}

// CompareAndDelete runs the atomic compare-and-delete script.
func (s *RedisReferenceStore) CompareAndDelete(ctx context.Context, key string, expected []byte) (bool, error) {
	reply, err := s.do(ctx, "EVAL", compareAndDeleteScript, "1", key, string(expected))
	if err != nil {
		return false, err
	}
	deleted, ok := reply.(int64)
	if !ok {
		return false, fmt.Errorf("redis: unexpected EVAL reply %T", reply)
	}
	return deleted == 1, nil
}

// Stats reports the pooled connection counts. Entry counts live server-side
// and are never estimated here.
func (s *RedisReferenceStore) Stats() ReferenceStoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ReferenceStoreStats{IdleConns: len(s.idle), OpenConns: s.open}
}

// Close closes every pooled connection.
func (s *RedisReferenceStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, idle := range s.idle {
		idle.conn.Close()
	}
	s.open -= len(s.idle)
	s.idle = nil
	return nil
}

// redisRoundTrip writes one command and reads its reply.
func redisRoundTrip(ctx context.Context, conn net.Conn, reader *bufio.Reader, args ...string) (reply any, beforeReply bool, err error) {
	limit, _ := ctx.Deadline()
	if err := conn.SetDeadline(limit); err != nil {
		return nil, true, err
	}
	// Cancellation must interrupt a blocked read/write even before the
	// timeout expires. Join the callback before the caller can pool this
	// connection and let another command set its deadline.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		close(done)
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	var command strings.Builder
	fmt.Fprintf(&command, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&command, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(conn, command.String()); err != nil {
		return nil, true, err
	}
	if _, err := reader.Peek(1); err != nil {
		return nil, true, err
	}
	reply, err = readRESP(reader)
	return reply, false, err
}

// Bounds on server-supplied reply shapes: a compromised or corrupt store
// must not be able to exhaust memory or the stack through the parser.
const (
	maxRESPBulkBytes = 64 << 20
	maxRESPArrayLen  = 1024
	maxRESPDepth     = 8
)

// readRESP parses one RESP2/RESP3 reply.
func readRESP(reader *bufio.Reader) (any, error) {
	budget, items := maxRESPBulkBytes, maxRESPArrayLen*2
	return readRESPDepth(reader, 0, &budget, &items)
}

// readRESPDepth parses one reply at the given nesting depth.
func readRESPDepth(reader *bufio.Reader, depth int, budget, items *int) (any, error) {
	(*items)--
	if *items < 0 {
		return nil, errors.New("redis: reply exceeds item budget")
	}
	if depth > maxRESPDepth {
		return nil, errors.New("redis: reply nested too deeply")
	}
	lineBytes, err := reader.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	*budget -= len(lineBytes)
	if *budget < 0 {
		return nil, errors.New("redis: reply exceeds byte budget")
	}
	line := string(lineBytes)
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return nil, errors.New("redis: malformed reply line")
	}
	payload := line[1 : len(line)-2]
	switch line[0] {
	case '+':
		return payload, nil
	case '-':
		return nil, redisProtoError(payload)
	case ':':
		return strconv.ParseInt(payload, 10, 64)
	case '_':
		if payload != "" {
			return nil, errors.New("redis: malformed null")
		}
		return nil, nil
	case '$':
		length, err := strconv.Atoi(payload)
		if err != nil {
			return nil, errors.New("redis: malformed bulk length")
		}
		if length == -1 {
			return nil, nil
		}
		if length < 0 {
			return nil, errors.New("redis: malformed bulk length")
		}
		if length > maxRESPBulkBytes || length+2 > *budget {
			return nil, errors.New("redis: bulk reply too large")
		}
		*budget -= length + 2
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		if buf[length] != '\r' || buf[length+1] != '\n' {
			return nil, errors.New("redis: bulk string missing its terminator")
		}
		return string(buf[:length]), nil
	case '*':
		count, err := strconv.Atoi(payload)
		if err != nil {
			return nil, errors.New("redis: malformed array length")
		}
		if count == -1 {
			return nil, nil
		}
		if count < 0 {
			return nil, errors.New("redis: malformed array length")
		}
		if count > maxRESPArrayLen {
			return nil, errors.New("redis: array reply too long")
		}
		values := make([]any, 0, count)
		for range count {
			value, err := readRESPDepth(reader, depth+1, budget, items)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	default:
		return nil, fmt.Errorf("redis: unsupported reply type %q", line[0])
	}
}
