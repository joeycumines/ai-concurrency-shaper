package transcode

// Tests for the pure-stdlib RESP client against an in-process fake server:
// command round trips, TTL, compare-and-delete, the stale-pooled-socket retry,
// and outage surfacing.

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRedis is a minimal RESP2 server for the store's command set.
type fakeRedis struct {
	listener net.Listener

	mu            sync.Mutex
	data          map[string]fakeRedisValue
	authCommands  [][]string
	dropEvalReply bool
	evalCalls     int
	closeOn       int // close the connection before replying to this many more commands
	down          bool
	conns         map[net.Conn]struct{}
}

type fakeRedisValue struct {
	value   []byte
	expires time.Time
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRedis{listener: listener, data: map[string]fakeRedisValue{}, conns: map[net.Conn]struct{}{}}
	go f.serve()
	t.Cleanup(func() { listener.Close() })
	return f
}

func (f *fakeRedis) addr() string { return f.listener.Addr().String() }

func (f *fakeRedis) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handleConn(conn)
	}
}

func (f *fakeRedis) handleConn(conn net.Conn) {
	f.mu.Lock()
	f.conns[conn] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, conn)
		f.mu.Unlock()
		conn.Close()
	}()
	reader := bufio.NewReader(conn)
	for {
		reply, err := readRESP(reader)
		if err != nil {
			return
		}
		values, ok := reply.([]any)
		if !ok {
			return
		}
		args := make([]string, len(values))
		for i, value := range values {
			text, ok := value.(string)
			if !ok {
				return
			}
			args[i] = text
		}
		f.mu.Lock()
		if f.closeOn > 0 {
			f.closeOn--
			f.mu.Unlock()
			return
		}
		out, closeNow := f.handleLocked(args)
		if args[0] == "EVAL" && f.dropEvalReply {
			closeNow = true
			f.dropEvalReply = false
		}
		f.mu.Unlock()
		if closeNow {
			return
		}
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// handleLocked answers one command. The caller holds mu.
func (f *fakeRedis) handleLocked(args []string) ([]byte, bool) {
	if f.down {
		return nil, true
	}
	switch strings.ToUpper(args[0]) {
	case "PING":
		return []byte("+PONG\r\n"), false
	case "AUTH":
		f.authCommands = append(f.authCommands, append([]string(nil), args...))
		return []byte("+OK\r\n"), false
	case "SELECT":
		return []byte("+OK\r\n"), false
	case "SET":
		ttl := time.Duration(0)
		if len(args) >= 5 && strings.EqualFold(args[3], "PX") {
			millis, _ := strconv.Atoi(args[4])
			ttl = time.Duration(millis) * time.Millisecond
		}
		value := fakeRedisValue{value: []byte(args[2])}
		if ttl > 0 {
			value.expires = time.Now().Add(ttl)
		}
		f.data[args[1]] = value
		return []byte("+OK\r\n"), false
	case "GET":
		value, ok := f.data[args[1]]
		if !ok || (!value.expires.IsZero() && time.Now().After(value.expires)) {
			delete(f.data, args[1])
			return []byte("$-1\r\n"), false
		}
		return []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(value.value), value.value)), false
	case "EVAL":
		f.evalCalls++
		// EVAL script 1 key expected
		key, expected := args[3], args[4]
		value, ok := f.data[key]
		if ok && string(value.value) == expected {
			delete(f.data, key)
			return []byte(":1\r\n"), false
		}
		return []byte(":0\r\n"), false
	default:
		return []byte("-ERR unknown command\r\n"), false
	}
}

// set closes the next n connections before replying.
func (f *fakeRedis) closeConnections(n int) {
	f.mu.Lock()
	f.closeOn += n
	f.mu.Unlock()
}

// dropConnections closes every open connection, as a restart or an idle timeout
// does, and keeps accepting new ones.
func (f *fakeRedis) dropConnections() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for conn := range f.conns {
		conn.Close()
	}
}

// leak returns the raw stored value for assertions.
func (f *fakeRedis) leak(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.data[key]
	return value.value, ok
}

// TestRedisReferenceStoreRoundTrip proves Put/Get/CompareAndDelete and TTL
// against the fake server.
func TestRedisReferenceStoreRoundTrip(t *testing.T) {
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr(), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Put(ctx, "k1", []byte("value"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.Get(ctx, "k1"); err != nil || !ok || string(got) != "value" {
		t.Fatalf("get = %q, %v, %v", got, ok, err)
	}
	if deleted, err := store.CompareAndDelete(ctx, "k1", []byte("other")); err != nil || deleted {
		t.Fatalf("wrong-value delete = %v, %v", deleted, err)
	}
	if deleted, err := store.CompareAndDelete(ctx, "k1", []byte("value")); err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if _, ok, _ := store.Get(ctx, "k1"); ok {
		t.Fatal("the entry survived")
	}
	// A short TTL expires server-side.
	if err := store.Put(ctx, "k2", []byte("v"), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, ok, _ := store.Get(ctx, "k2"); ok {
		t.Fatal("the expired entry was served")
	}
}

// TestRedisReferenceStoreStaleSocketRetry proves one retry on a fresh dial when
// a pooled connection was closed by the server.
func TestRedisReferenceStoreStaleSocketRetry(t *testing.T) {
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr(), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Put(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	// The server drops the pooled connection before the next reply.
	fake.closeConnections(1)
	if err := store.Put(ctx, "k", []byte("v2"), time.Minute); err != nil {
		t.Fatalf("the stale pooled socket was not retried: %v", err)
	}
	if value, _ := fake.leak("k"); string(value) != "v2" {
		t.Fatalf("stored = %q, want v2", value)
	}
}

// TestRedisReferenceStoreRecoversFromStalePool proves that when the server
// drops every pooled connection, the first command after it succeeds: the retry
// dials rather than drawing another dead connection from the pool.
func TestRedisReferenceStoreRecoversFromStalePool(t *testing.T) {
	const pooled = 4
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr(), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	// Hold every reply until all the commands are in flight, so each one needs
	// its own connection.
	fake.mu.Lock()
	results := make(chan error, pooled)
	for range pooled {
		go func() { results <- store.Put(ctx, "k", []byte("v"), time.Minute) }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for store.Stats().OpenConns < pooled && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	fake.mu.Unlock()
	for range pooled {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if stats := store.Stats(); stats.IdleConns != pooled {
		t.Fatalf("stats = %+v, want %d idle connections", stats, pooled)
	}

	fake.dropConnections()
	if err := store.Put(ctx, "k", []byte("v2"), time.Minute); err != nil {
		t.Fatalf("a healthy server behind a stale pool failed: %v", err)
	}
	if stats := store.Stats(); stats.IdleConns != 1 || stats.OpenConns != 1 {
		t.Fatalf("stats = %+v, want only the fresh connection", stats)
	}
}

// TestRedisReferenceStoreRetiresIdleConnections proves a connection idle past
// the bound is replaced before use. The compare-and-delete is the command that
// needs it: a failure there is ambiguous, so it is never retried.
func TestRedisReferenceStoreRetiresIdleConnections(t *testing.T) {
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr(), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Put(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	fake.dropConnections()
	store.now = func() time.Time { return time.Now().Add(redisIdleTimeout) }
	if deleted, err := store.CompareAndDelete(ctx, "k", []byte("v")); err != nil || !deleted {
		t.Fatalf("delete after a long idle period = %v, %v", deleted, err)
	}
	if stats := store.Stats(); stats.IdleConns != 1 || stats.OpenConns != 1 {
		t.Fatalf("stats = %+v, want only the replacement connection", stats)
	}
}

// TestRedisReferenceStoreOutage proves a dead server surfaces as an error, not
// a silent miss.
func TestRedisReferenceStoreOutage(t *testing.T) {
	fake := newFakeRedis(t)
	addr := fake.addr()
	fake.listener.Close()
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: addr, Timeout: 200 * time.Millisecond})
	if err == nil {
		store.Close()
		t.Fatal("a store over a dead server was accepted")
	}
}

// TestRedisReferenceStoreTamperedValue proves a wrong stored value fails the
// compare-and-delete and leaves the entry.
func TestRedisReferenceStoreTamperedValue(t *testing.T) {
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Put(ctx, "k", []byte("original"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.CompareAndDelete(ctx, "k", []byte("tampered")); err != nil || deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if value, ok := fake.leak("k"); !ok || string(value) != "original" {
		t.Fatalf("entry = %q, %v; want it untouched", value, ok)
	}
}

// TestRedisReferenceStoreAuthForms proves the single-argument and user forms
// both authenticate with the documented wire shape.
func TestRedisReferenceStoreAuthForms(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  RedisReferenceConfig
		want []string
	}{
		"single argument":   {RedisReferenceConfig{Password: "secret"}, []string{"AUTH", "secret"}},
		"user and password": {RedisReferenceConfig{User: "acl-user", Password: "secret"}, []string{"AUTH", "acl-user", "secret"}},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeRedis(t)
			tc.cfg.Addr = fake.addr()
			store, err := NewRedisReferenceStore(context.Background(), tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			fake.mu.Lock()
			sent := fake.authCommands
			fake.mu.Unlock()
			if len(sent) != 1 || !slices.Equal(sent[0], tc.want) {
				t.Fatalf("AUTH commands = %v, want [%v]", sent, tc.want)
			}
		})
	}
}

func TestRedisReferenceStoreDoesNotRepeatAmbiguousDelete(t *testing.T) {
	fake := newFakeRedis(t)
	store, err := NewRedisReferenceStore(context.Background(), RedisReferenceConfig{Addr: fake.addr(), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.Put(ctx, "k", []byte("value"), time.Minute); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.dropEvalReply = true
	fake.mu.Unlock()
	if deleted, err := store.CompareAndDelete(ctx, "k", []byte("value")); err == nil || deleted {
		t.Fatalf("ambiguous delete=%v, %v; want an error", deleted, err)
	}
	fake.mu.Lock()
	calls := fake.evalCalls
	fake.mu.Unlock()
	if calls != 1 {
		t.Fatalf("ambiguous delete was attempted %d times", calls)
	}
	if _, found, err := store.Get(ctx, "k"); err != nil || found {
		t.Fatalf("record survived applied delete: %v, %v", found, err)
	}
}

func TestRedisReferenceStoreBoundsTLSHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	store, err := NewRedisReferenceStore(ctx, RedisReferenceConfig{Addr: listener.Addr().String(), TLS: &tls.Config{ServerName: "localhost", MinVersion: tls.VersionTLS12}, Timeout: 100 * time.Millisecond})
	if store != nil {
		store.Close()
	}
	select {
	case conn := <-accepted:
		conn.Close()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("stalled TLS handshake result %v after %v", err, time.Since(start))
	}
}
