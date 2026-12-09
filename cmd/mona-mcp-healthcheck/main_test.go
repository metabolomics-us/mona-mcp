package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The healthcheck's contract is narrow and deliberate: it reports whether THIS
// process is serving, and it must not care what the upstream says. Both halves
// are tested here, because the second half is the bug that marked a healthy
// mona-mcp as unhealthy for 615 consecutive probes.

func TestHealthcheckExitsZeroWhenServing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("healthcheck probed %q, want /healthz", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	// The binary dials 127.0.0.1:$PORT, so point PORT at the test server's port.
	port := srv.Listener.Addr().String()
	t.Setenv("PORT", port[len(port)-len(":12345")+1:])

	if !binaryBuilt(t) {
		t.Skip("healthcheck binary not built; run go build ./cmd/mona-mcp-healthcheck")
	}

	cmd := exec.Command(binaryPath(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("healthcheck should exit 0 when the server is serving: %v\n%s", err, out)
	}
}

func TestHealthcheckAcceptsUpstreamDegradedAsAlive(t *testing.T) {
	// A 503 from /healthz means the MoNA upstream is unhappy. Restarting
	// mona-mcp cannot fix that, so the probe must still report the process
	// alive — otherwise Docker restarts it in a loop and takes the portal
	// probe down with it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"degraded","error":"upstream timeout"}`))
	}))
	defer srv.Close()

	port := srv.Listener.Addr().String()
	t.Setenv("PORT", port[len(port)-len(":12345")+1:])

	if !binaryBuilt(t) {
		t.Skip("healthcheck binary not built; run go build ./cmd/mona-mcp-healthcheck")
	}

	cmd := exec.Command(binaryPath(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a degraded upstream must still count as alive: %v\n%s", err, out)
	}
}

func TestHealthcheckExitsNonZeroWhenNotServing(t *testing.T) {
	// Nothing is listening on this port, so the probe must fail. This is the
	// only answer that should trigger a restart.
	//
	// Port 1 is reserved and nothing binds it in a test environment.
	t.Setenv("PORT", "1")

	if !binaryBuilt(t) {
		t.Skip("healthcheck binary not built; run go build ./cmd/mona-mcp-healthcheck")
	}

	cmd := exec.Command(binaryPath(t))
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("healthcheck must exit non-zero when nothing is serving\n%s", out)
	}
}

func TestHealthcheckDefaultsToPort8080(t *testing.T) {
	// With PORT unset the binary must fall back to 8080, matching the
	// Dockerfile's ENV PORT=8080 and the server's own default. Nothing listens
	// on 8080 here, so the expected outcome is a non-zero exit that mentions
	// the default port — proving the fallback ran.
	os.Unsetenv("PORT")

	if !binaryBuilt(t) {
		t.Skip("healthcheck binary not built; run go build ./cmd/mona-mcp-healthcheck")
	}

	cmd := exec.Command(binaryPath(t))
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Skip("something is already serving on 8080; cannot assert the default")
	}
	if !contains(string(out), "8080") {
		t.Fatalf("expected the output to name the default port 8080, got:\n%s", out)
	}
}

// --- helpers ----------------------------------------------------------------

func binaryPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mona-mcp-healthcheck")
	cmd := exec.Command("go", "build", "-o", p, "./")
	cmd.Dir = "."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building healthcheck: %v\n%s", err, out)
	}
	return p
}

func binaryBuilt(t *testing.T) bool {
	t.Helper()
	_, err := exec.LookPath("go")
	return err == nil
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
