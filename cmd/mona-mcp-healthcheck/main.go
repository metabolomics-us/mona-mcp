// Command mona-mcp-healthcheck probes the server's liveness.
//
// WHY THIS IS A SEPARATE BINARY
// ----------------------------
// The container's HEALTHCHECK must not depend on a second distro binary:
// `wget` and `curl` are absent from the alpine runtime stage by default, and
// adding either ties the probe's fate to that package's architecture. On
// 2026-12-08 an arm64 image ran on the amd64 whiteale head and reported
// `unhealthy` for 615 consecutive probes with "exec /usr/bin/wget: exec
// format error" while /healthz was in fact answering 200 — the healthcheck was
// the broken part, not the service. Building the probe with the same Go
// toolchain and GOARCH as the server makes that class of failure impossible.
//
// WHY IT DOES NOT CALL /healthz
// ----------------------------
// /healthz reports upstream health: it queries mona.fiehnlab.ucdavis.edu for
// the total spectrum count and answers 503 "degraded" when that fails. That is
// the right shape for a status endpoint a human reads, and the wrong shape for
// a Docker HEALTHCHECK, which decides whether to restart the container.
//
// Coupling the two means a slow or unavailable MoNA API restarts mona-mcp
// forever, which cannot fix the upstream and destroys the portal probe in the
// process. Measured on 2026-12-09 the upstream count query took 2.99s against a
// 2s probe timeout, so a perfectly healthy mona-mcp was being marked unhealthy.
//
// So this probe asks the only question a restart can answer: is THIS process
// serving HTTP? It hits /livez, which writes a fixed body and touches no
// network, and treats any HTTP response as proof the process is alive. A
// connection failure is the only fatal answer.
//
// It must NOT use /healthz. That handler calls the MoNA upstream with a 30s
// client timeout before writing a single byte, so when the upstream is merely
// SLOW there is no response to accept — Docker kills the probe at its 3s
// timeout and counts the failure. Ignoring the status code only helps when the
// upstream fails fast. /livez has no such dependency.
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := "127.0.0.1:" + port

	// A short timeout: liveness is a local loopback check, and a probe that
	// waits long enough to outlive the container's start_period is worse than
	// no probe at all.
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		},
	}

	// /livez is the liveness route: it writes a fixed body and makes no
	// upstream call, so reaching it at all proves this process is listening.
	resp, err := client.Get("http://" + addr + "/livez")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %s is not serving: %v\n", addr, err)
		os.Exit(1)
	}
	defer resp.Body.Close()

	// Deliberately NOT checking resp.StatusCode. A 503 here means the MoNA
	// upstream is unhappy, which restarting this container cannot change;
	// treating it as a failure would cause an endless restart loop.
	fmt.Printf("healthcheck: %s is serving (HTTP %d)\n", addr, resp.StatusCode)
}
