/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package object

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// startTCPListener starts a TCP listener on the given address and returns it.
// The listener accepts connections in background and immediately closes them.
func startTCPListener(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("failed to listen on %s: %v", addr, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln
}

func getPort(t *testing.T, ln net.Listener) string {
	t.Helper()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestDialParallel_OnlyPrimaries(t *testing.T) {
	ln := startTCPListener(t, "127.0.0.1:0")
	defer ln.Close()
	port := getPort(t, ln)

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialParallel(context.Background(), dialer, "tcp",
		[]net.IP{net.ParseIP("127.0.0.1")}, nil, port)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	conn.Close()
}

func TestDialParallel_OnlyFallbacks(t *testing.T) {
	// Bug reproduced: empty primaries should not panic
	ln := startTCPListener(t, "127.0.0.1:0")
	defer ln.Close()
	port := getPort(t, ln)

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialParallel(context.Background(), dialer, "tcp",
		nil, []net.IP{net.ParseIP("127.0.0.1")}, port)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	conn.Close()
}

func TestDialParallel_PrimaryFailsFast_FallbackSucceeds(t *testing.T) {
	// Primary (IPv6 ::1) has no listener → fails fast (connection refused)
	// Fallback (127.0.0.1) has a listener → succeeds
	ln := startTCPListener(t, "127.0.0.1:0")
	defer ln.Close()
	port := getPort(t, ln)

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialParallel(context.Background(), dialer, "tcp",
		[]net.IP{net.ParseIP("::1")},       // primary - will fail (no listener on ::1:port)
		[]net.IP{net.ParseIP("127.0.0.1")}, // fallback - has listener
		port)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	conn.Close()
}

func TestDialParallel_BothFail(t *testing.T) {
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	_, err := dialParallel(context.Background(), dialer, "tcp",
		[]net.IP{net.ParseIP("::1")},
		[]net.IP{net.ParseIP("127.0.0.1")},
		"0")
	if err == nil {
		t.Fatal("expected error when both groups fail, got nil")
	}
}

func TestSplitIPsByVersion(t *testing.T) {
	ips := []net.IP{
		net.ParseIP("127.0.0.1"),
		net.ParseIP("::1"),
		net.ParseIP("10.0.0.1"),
		net.ParseIP("fe80::1"),
	}
	v6, v4 := splitIPsByVersion(ips)
	if len(v6) != 2 {
		t.Errorf("expected 2 IPv6, got %d", len(v6))
	}
	if len(v4) != 2 {
		t.Errorf("expected 2 IPv4, got %d", len(v4))
	}
}

// closeCountingConn counts Close calls on top of a net.Conn.
type closeCountingConn struct {
	net.Conn
	closes atomic.Int32
}

func (c *closeCountingConn) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

func TestLifetimeConnTransparentBeforeDeadline(t *testing.T) {
	client, server := net.Pipe()
	// Guard against hangs so a regression (e.g. a wrong deadline) fails the
	// test instead of blocking forever on the synchronous net.Pipe.
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	hardStop := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
	defer hardStop.Stop()
	defer client.Close()
	defer server.Close()
	fake := &closeCountingConn{Conn: client}
	lc := &lifetimeConn{Conn: fake, deadline: time.Now().Add(ConnMaxLifetime)}

	payload := []byte("ping")
	got := make(chan []byte, 1)
	go func() {
		buf := make([]byte, len(payload))
		n, err := server.Read(buf)
		if err != nil {
			got <- nil
			return
		}
		got <- buf[:n]
	}()
	if n, err := lc.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("write through lifetimeConn failed: n=%d err=%v", n, err)
	}
	select {
	case b := <-got:
		if !bytes.Equal(b, payload) {
			t.Fatalf("written bytes changed: got %q, expect %q", b, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for write to pass through")
	}

	reply := []byte("pong")
	go func() {
		_, _ = server.Write(reply)
	}()
	_ = lc.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, len(reply))
	n, err := lc.Read(buf)
	if err != nil {
		t.Fatalf("read through lifetimeConn failed: %v", err)
	}
	if !bytes.Equal(buf[:n], reply) {
		t.Fatalf("read bytes changed: got %q, expect %q", buf[:n], reply)
	}
	if c := fake.closes.Load(); c != 0 {
		t.Fatalf("Close called %d times before deadline, expect 0", c)
	}
}

func TestLifetimeConnReadAfterDeadlineClosesConn(t *testing.T) {
	client, server := net.Pipe()
	// Guard against hangs so a regression (e.g. expire() not closing) fails
	// the test ("Close called 0 times") instead of blocking forever.
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	hardStop := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
	defer hardStop.Stop()
	defer client.Close()
	defer server.Close()
	fake := &closeCountingConn{Conn: client}
	lc := &lifetimeConn{Conn: fake, deadline: time.Now().Add(-time.Second)}

	_, err := lc.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("expected error on Read after deadline, got nil")
	}
	if c := fake.closes.Load(); c != 1 {
		t.Fatalf("Close called %d times, expect exactly 1", c)
	}
}

func TestLifetimeConnWriteAfterDeadlineClosesConn(t *testing.T) {
	client, server := net.Pipe()
	// Guard against hangs so a regression (e.g. expire() not closing) fails
	// the test ("Close called 0 times") instead of blocking forever.
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	hardStop := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
	defer hardStop.Stop()
	defer client.Close()
	defer server.Close()
	fake := &closeCountingConn{Conn: client}
	lc := &lifetimeConn{Conn: fake, deadline: time.Now().Add(-time.Second)}

	_, err := lc.Write([]byte{0})
	if err == nil {
		t.Fatal("expected error on Write after deadline, got nil")
	}
	if c := fake.closes.Load(); c != 1 {
		t.Fatalf("Close called %d times, expect exactly 1", c)
	}
}

func TestLifetimeConnClosesUnderlyingConnExactlyOnce(t *testing.T) {
	client, server := net.Pipe()
	// Guard against hangs; after the deadline every Read/Write must return
	// immediately (closed pipe), so this is a safety net only.
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	hardStop := time.AfterFunc(5*time.Second, func() { _ = client.Close() })
	defer hardStop.Stop()
	defer client.Close()
	defer server.Close()
	fake := &closeCountingConn{Conn: client}
	lc := &lifetimeConn{Conn: fake, deadline: time.Now().Add(-time.Second)}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = lc.Read(make([]byte, 1))
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_, _ = lc.Write([]byte{0})
			}
		}()
	}
	wg.Wait()
	if c := fake.closes.Load(); c != 1 {
		t.Fatalf("Close called %d times, expect exactly 1", c)
	}
}

func TestNewDialerEnablesTCPKeepAlive(t *testing.T) {
	d := newDialer()
	if d.KeepAlive != 15*time.Second {
		t.Fatalf("KeepAlive = %v, expect 15s", d.KeepAlive)
	}
	if d.Timeout != 10*time.Second {
		t.Fatalf("Timeout = %v, expect 10s", d.Timeout)
	}
}

func TestDialContextWrapsEveryConnWithLifetime(t *testing.T) {
	ln := startTCPListener(t, "127.0.0.1:0")
	defer ln.Close()
	port := getPort(t, ln)

	cases := []struct {
		name    string
		address string
	}{
		{"ip-literal", net.JoinHostPort("127.0.0.1", port)},
		{"hostname", net.JoinHostPort("localhost", port)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn, err := dialContext(context.Background(), "tcp", c.address)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			after := time.Now()
			defer conn.Close()
			lc, ok := conn.(*lifetimeConn)
			if !ok {
				t.Fatalf("expected *lifetimeConn, got %T", conn)
			}
			remaining := lc.deadline.Sub(after)
			if remaining <= 0 || remaining > ConnMaxLifetime {
				t.Fatalf("remaining lifetime %v out of (0, %v]", remaining, ConnMaxLifetime)
			}
			if remaining < ConnMaxLifetime-time.Second {
				t.Fatalf("remaining lifetime %v more than 1s below ConnMaxLifetime %v: deadline does not match now+ConnMaxLifetime", remaining, ConnMaxLifetime)
			}
		})
	}
}

func TestDialContextDialErrorPassesThrough(t *testing.T) {
	cases := []struct {
		name    string
		address string
	}{
		{"no-port", "127.0.0.1"},
		{"port-zero", "127.0.0.1:0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn, err := dialContext(context.Background(), "tcp", c.address)
			if err == nil {
				if conn != nil {
					conn.Close()
				}
				t.Fatal("expected dial error, got nil")
			}
			if conn != nil {
				conn.Close()
				t.Fatal("expected nil conn on dial error, got non-nil")
			}
		})
	}
}

func TestClientRequestSurvivesExpiredIdleConn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cases := []string{http.MethodGet, http.MethodHead, http.MethodDelete}
	for _, method := range cases {
		t.Run(method, func(t *testing.T) {
			var dialCount atomic.Int32
			transport := &http.Transport{
				DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					conn, err := newDialer().DialContext(ctx, network, address)
					if err != nil {
						return nil, err
					}
					dialCount.Add(1)
					return &lifetimeConn{Conn: conn, deadline: time.Now().Add(2 * time.Second)}, nil
				},
			}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}

			req, err := http.NewRequest(method, srv.URL+"/", nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("first %s failed: %v", method, err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("first %s status = %d, expect 200", method, resp.StatusCode)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if d := dialCount.Load(); d != 1 {
				t.Fatalf("dial count after first request = %d, expect 1", d)
			}

			time.Sleep(2500 * time.Millisecond)

			req2, err := http.NewRequest(method, srv.URL+"/", nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			resp2, err := client.Do(req2)
			if err != nil {
				t.Fatalf("second %s failed: %v", method, err)
			}
			if resp2.StatusCode != http.StatusOK {
				t.Fatalf("second %s status = %d, expect 200", method, resp2.StatusCode)
			}
			_, _ = io.Copy(io.Discard, resp2.Body)
			_ = resp2.Body.Close()
			if d := dialCount.Load(); d != 2 {
				t.Fatalf("dial count after expired idle conn = %d, expect exactly 2", d)
			}
		})
	}
}
