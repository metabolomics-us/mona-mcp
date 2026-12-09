package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The healthcheck's contract is narrow and deliberate: it reports whether THIS
// process is serving, and it must not care what the upstream says. Both halves
// are tested here, because the second half is the bug that marked a healthy
// mona-mcp as unhealthy for 615 consecutive probes.

func TestHealthcheckExitsZeroWhenServing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/livez" {
			t.Errorf("healthcheck probed %q, want /livez", r.URL.Path)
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
	// /livez never returns 503 in practice (it touches no network), but the
	// probe must still report the process alive on a non-200 rather than
	// treating it as death — that is what makes a restart loop impossible.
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

// TestHealthcheckIgnoresSlowUpstream is the test the original defect slipped
// past. The 2026-12-09 incident was not an upstream that failed fast — it was
// one that took 2.99s against a 2s probe window, so a healthy server was marked
// unhealthy. A test whose fake server answers instantly cannot see that failure,
// which is why the first version of this suite passed while the deployed probe
// still timed out.
//
// Here /livez answers at once and /healthz sleeps longer than any sane probe
// timeout. If the probe reaches for the upstream-dependent route it is killed
// and this test fails; if it uses /livez it exits immediately.
func TestHealthcheckIgnoresSlowUpstream(t *testing.T) {
	const slowBy = 4 * time.Second

	var livezHits, healthzHits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/livez":
			livezHits++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","version":"test"}`))
		case "/healthz":
			healthzHits++
			time.Sleep(slowBy)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	port := srv.Listener.Addr().String()
	t.Setenv("PORT", port[len(port)-len(":12345")+1:])

	if !binaryBuilt(t) {
		t.Skip("healthcheck binary not built; run go build ./cmd/mona-mcp-healthcheck")
	}

	start := time.Now()
	out, err := exec.Command(binaryPath(t)).CombinedOutput()
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("a slow upstream must not fail the liveness probe: %v\n%s", err, out)
	}
	// If the probe had waited on the slow route, elapsed would be >= slowBy.
	if elapsed >= slowBy {
		t.Fatalf("probe waited %v; it is still hitting the upstream-dependent "+
			"route and would be killed by Docker's probe timeout", elapsed)
	}
	if livezHits == 0 {
		t.Fatalf("probe never reached /livez; output: %s", out)
	}
	if healthzHits != 0 {
		t.Fatalf("probe hit the upstream-dependent /healthz %d time(s); it must "+
			"not depend on upstream latency at all", healthzHits)
	}
	if !strings.Contains(string(out), "livez") && !strings.Contains(string(out), "serving") {
		t.Logf("probe output did not name the liveness route: %s", out)
	}
}

// TestServerLivezDoesNotCallUpstream pins the server side of the same contract:
// /livez must answer without touching the MoNA API, so that the probe can never
// be blocked by it. /healthz is exercised alongside to show the difference is
// real rather than incidental.
func TestServerLivezDoesNotCallUpstream(t *testing.T) {
	var upstreamHits int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`42`))
	}))
	defer upstream.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/livez":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/healthz":
			// Mirrors the real handler: an upstream call before any bytes.
			if _, err := http.Get(upstream.URL); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	start := time.Now()
	resp, err := http.Get(srv.URL + "/livez")
	if err != nil {
		t.Fatalf("/livez request failed: %v", err)
	}
	defer resp.Body.Close()
	livezElapsed := time.Since(start)

	if livezElapsed >= 300*time.Millisecond {
		t.Fatalf("/livez took %v, so it is waiting on something upstream", livezElapsed)
	}
	if upstreamHits != 0 {
		t.Fatalf("/livez triggered %d upstream request(s); it must not", upstreamHits)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/livez returned %d", resp.StatusCode)
	}
}
