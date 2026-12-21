package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func neverAnswers(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				io.Copy(io.Discard, c)
				c.Close()
			}(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func realEngine(t *testing.T, ini string, opts Options) *Engine {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.ini")
	if err := os.WriteFile(path, []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}
	e := New(path, opts)
	t.Cleanup(e.Close)
	return e
}

func hangingINI(port int) string {
	return fmt.Sprintf("[ck-hang]\ntype = clickhouse\nhost = 127.0.0.1\nport = %d\nuser = reader\npassword = stub-password-1\n\n"+
		"[db-hang]\ntype = mysql\nhost = 127.0.0.1\nport = %d\nuser = reader\npassword = stub-password-1\n", port, port)
}

func TestTheRealDriversReturnInsideTheBudgetWhenNobodyAnswers(t *testing.T) {
	opts := fastOptions()
	opts.DialTimeout = 1500 * time.Millisecond
	e := realEngine(t, hangingINI(neverAnswers(t)), opts)
	for _, conn := range []string{"ck-hang", "db-hang"} {
		start := time.Now()
		_, err := e.Query(context.Background(), conn, "SELECT 1", 300*time.Millisecond)
		elapsed := time.Since(start)
		var fail *Error
		if !errors.As(err, &fail) {
			t.Fatalf("%s: got %v, want an *Error", conn, err)
		}
		if fail.Kind != KindTimeout || fail.Stage != StageConnect {
			t.Fatalf("%s: kind = %s, stage = %s", conn, fail.Kind, fail.Stage)
		}
		if fail.Message != "no answer within 0.3 s while connecting" {
			t.Fatalf("%s: message = %q", conn, fail.Message)
		}
		if elapsed < 300*time.Millisecond || elapsed > 1200*time.Millisecond {
			t.Fatalf("%s returned after %s, want about 300 ms", conn, elapsed)
		}
		if strings.Contains(fail.Hint, "db-tunnel") {
			t.Fatalf("%s: a direct address must not point at a tunnel: %q", conn, fail.Hint)
		}
	}
}

func TestADialTimeoutShorterThanTheBudgetIsAlsoATimeout(t *testing.T) {
	opts := fastOptions()
	opts.DialTimeout = 150 * time.Millisecond
	e := realEngine(t, hangingINI(neverAnswers(t)), opts)
	for _, conn := range []string{"ck-hang", "db-hang"} {
		start := time.Now()
		_, err := e.Query(context.Background(), conn, "SELECT 1", 1500*time.Millisecond)
		elapsed := time.Since(start)
		var fail *Error
		if !errors.As(err, &fail) || fail.Kind != KindTimeout {
			t.Fatalf("%s: got %v, want a timeout", conn, err)
		}
		if elapsed > 900*time.Millisecond {
			t.Fatalf("%s returned after %s; the dial timeout did not bound the handshake", conn, elapsed)
		}
	}
}

func TestARefusedTunnelPortIsATransportErrorNamingTheTunnelCommand(t *testing.T) {
	port := freePort(t)
	ini := fmt.Sprintf("[ck-refused]\ntype = clickhouse\npersistent_port = %d\nuser = reader\npassword = stub-password-1\n\n"+
		"[db-refused]\ntype = mysql\npersistent_port = %d\nuser = reader\npassword = stub-password-1\n", port, port)
	e := realEngine(t, ini, fastOptions())
	for _, conn := range []string{"ck-refused", "db-refused"} {
		start := time.Now()
		_, err := e.Query(context.Background(), conn, "SELECT 1", 0)
		elapsed := time.Since(start)
		var fail *Error
		if !errors.As(err, &fail) {
			t.Fatalf("%s: got %v, want an *Error", conn, err)
		}
		if fail.Kind != KindTransport {
			t.Fatalf("%s: kind = %s, message = %q", conn, fail.Kind, fail.Message)
		}
		if fail.Message != fmt.Sprintf("nothing answers at 127.0.0.1:%d", port) {
			t.Fatalf("%s: message = %q, address = %q", conn, fail.Message, fail.Address)
		}
		if !strings.Contains(fail.Hint, "tunnel is down") || !strings.Contains(fail.Hint, "db-tunnel up "+conn) || strings.Contains(fail.Hint, "is up") {
			t.Fatalf("%s: hint = %q", conn, fail.Hint)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("%s returned after %s", conn, elapsed)
		}
	}
}

// A tunnel whose far end never speaks: the local port answers, so the hint must
// say the tunnel is up and the database slow, not send the agent to db-tunnel.
func TestATunnelThatIsUpButSlowSaysSo(t *testing.T) {
	port := neverAnswers(t)
	ini := fmt.Sprintf("[ck-slow]\ntype = clickhouse\npersistent_port = %d\nuser = reader\npassword = stub-password-1\n\n"+
		"[db-slow]\ntype = mysql\npersistent_port = %d\nuser = reader\npassword = stub-password-1\n", port, port)
	opts := fastOptions()
	opts.DialTimeout = 1500 * time.Millisecond
	e := realEngine(t, ini, opts)
	for _, conn := range []string{"ck-slow", "db-slow"} {
		_, err := e.Query(context.Background(), conn, "SELECT 1", 300*time.Millisecond)
		var fail *Error
		if !errors.As(err, &fail) || fail.Kind != KindTimeout || fail.Stage != StageConnect {
			t.Fatalf("%s: got %v, want a timeout while connecting", conn, err)
		}
		if !strings.Contains(fail.Hint, "tunnel is up") || !strings.Contains(fail.Hint, "slow") || strings.Contains(fail.Hint, "db-tunnel up") {
			t.Fatalf("%s: hint = %q", conn, fail.Hint)
		}
	}
}

// The health check's one statement is SELECT 1: when it runs out of time, the
// hint must advise a retry, not a narrower statement.
func TestAPingThatRunsOutOfTimeAdvisesARetry(t *testing.T) {
	e, s, _ := newStubEngine(t, stubINI, fastOptions())
	s.mu.Lock()
	s.hang = true
	s.mu.Unlock()
	_, err := e.Ping(context.Background(), "ck-one", 300*time.Millisecond)
	var fail *Error
	if !errors.As(err, &fail) || fail.Kind != KindTimeout || fail.Stage != StageStatement {
		t.Fatalf("got %v, want a statement timeout", err)
	}
	if !strings.Contains(fail.Hint, "Retry") || !strings.Contains(fail.Hint, "timeout_s") || strings.Contains(fail.Hint, "Narrow") {
		t.Fatalf("hint = %q", fail.Hint)
	}
}
