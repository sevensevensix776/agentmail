package main

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

// 10. cmdServe with an explicit -listen binds exactly that address.
// With the correct `if len(addrs) == 0` guard, an explicit -listen list is used
// verbatim, so the chosen port comes up. With the bug (`!=`), an explicit list is
// ignored and only the default address is bound, so this port never gets a
// listener and the dial below times out.
func TestServeUsesExplicitListenAddr(t *testing.T) {
	t.Setenv("AGENTMAIL_DB", filepath.Join(t.TempDir(), "am.db"))
	t.Setenv("AGENTMAIL_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENTMAIL_STATE_DIR", t.TempDir())

	// Grab a free port that is NOT the default 8792.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free port: %v", err)
	}
	addr := probe.Addr().String()
	probe.Close()

	// cmdServe blocks on its signal context; run it in the background.
	go func() { _ = cmdServe([]string{"-listen", addr}) }()

	// With the real code the explicit port is bound, so this dial succeeds.
	// With the bug the explicit list is ignored, so nothing binds addr and this
	// times out.
	deadline := time.Now().Add(3 * time.Second)
	connected := false
	for time.Now().Before(deadline) {
		if conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			conn.Close()
			connected = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !connected {
		t.Fatalf("cmdServe did not listen on the explicit -listen addr %s", addr)
	}
}
