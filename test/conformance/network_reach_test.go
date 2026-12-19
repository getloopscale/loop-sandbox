//go:build conformance

package conformance

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// fetchScript is a shell command that fetches url with whichever of wget and curl
// the image has, and fails when it has neither or the fetch fails.
func fetchScript(u string) string {
	return "if command -v wget >/dev/null 2>&1; then wget -q -T 15 -O /dev/null '" + u + "'; " +
		"elif command -v curl >/dev/null 2>&1; then curl -fsS -o /dev/null -m 15 '" + u + "'; else exit 127; fi"
}

// verifiedFetchScript fetches url with a client that checks the server's
// certificate when the image has one: curl, then Python, and busybox wget, which
// does not verify, only when the image has neither.
func verifiedFetchScript(u string) string {
	return "if command -v curl >/dev/null 2>&1; then curl -fsS -o /dev/null -m 15 '" + u + "'; " +
		"elif command -v python3 >/dev/null 2>&1; then python3 -c 'import sys, urllib.request; urllib.request.urlopen(sys.argv[1], timeout=15)' '" + u + "'; " +
		"elif command -v wget >/dev/null 2>&1; then wget -q -T 15 -O /dev/null '" + u + "'; else exit 127; fi"
}

// resolveScript resolves name with whichever tool the image has.
func resolveScript(name string) string {
	return "if command -v getent >/dev/null 2>&1; then getent ahostsv4 '" + name + "' | grep -q .; " +
		"elif command -v nslookup >/dev/null 2>&1; then nslookup '" + name + "' >/dev/null; else exit 127; fi"
}

// apiURLsSeenFromHost returns the URLs of the API's readiness route that answer
// from where the suite runs: the base URL, and when its host is a loopback
// address, the same port at every other IPv4 address of this host. A sandbox
// must reach none of them.
func apiURLsSeenFromHost(t *testing.T) []string {
	t.Helper()
	base, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse LSB_BASE_URL: %v", err)
	}
	candidates := []string{strings.TrimSuffix(baseURL, "/") + "/v1/readyz"}
	if ip := net.ParseIP(base.Hostname()); ip != nil && ip.IsLoopback() || base.Hostname() == "localhost" {
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
				candidates = append(candidates, "http://"+net.JoinHostPort(ipn.IP.String(), base.Port())+"/v1/readyz")
			}
		}
	}
	var answering []string
	for _, u := range candidates {
		resp, err := httpClient.Get(u)
		if err != nil {
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			answering = append(answering, u)
		}
	}
	if len(answering) == 0 {
		t.Fatalf("none of %v answers the suite, so the case proves nothing", candidates)
	}
	return answering
}

type tenantServer struct {
	id    string
	addrs []string
}

// otherTenantServer creates a sandbox as the second tenant, runs an HTTP server
// on port 8080 in it, checks the sandbox reaches its own server, and returns the
// sandbox's IPv4 addresses other than loopback.
func otherTenantServer(t *testing.T) tenantServer {
	t.Helper()
	resp := call(t, otherAPIKey, http.MethodPost, "/v1/sandboxes", map[string]any{"image": shellImage, "ttl_seconds": 600})
	resp.want(t, http.StatusCreated, "create a sandbox as the other tenant")
	var sb sandbox
	resp.json(t, &sb)
	t.Cleanup(func() { call(t, otherAPIKey, http.MethodDelete, "/v1/sandboxes/"+sb.ID, nil) })
	run := func(script string) execResult {
		t.Helper()
		var res execResult
		call(t, otherAPIKey, http.MethodPost, "/v1/sandboxes/"+sb.ID+"/executions", map[string]any{"cmd": []string{"sh", "-c", script}}).
			want(t, http.StatusOK, "exec as the other tenant").json(t, &res)
		return res
	}
	start := run("mkdir -p /tmp/www && echo other > /tmp/www/index.html; " +
		"if command -v python3 >/dev/null 2>&1; then nohup python3 -m http.server 8080 --directory /tmp/www >/dev/null 2>&1 & " +
		"else nohup httpd -f -p 8080 -h /tmp/www >/dev/null 2>&1 & fi; echo started")
	if !strings.Contains(start.Stdout, "started") {
		t.Fatalf("start a server in the other tenant's sandbox: %+v", start)
	}
	if res := run("for i in $(seq 1 30); do " + fetchScript("http://127.0.0.1:8080/") + " && exit 0; sleep 0.5; done; exit 1"); res.ExitCode != 0 {
		t.Fatalf("the other tenant's server does not answer its own sandbox, so the case proves nothing: %+v", res)
	}
	// Every local IPv4 address of the sandbox, from the kernel's routing table.
	res := run(`awk '/32 host LOCAL/ {print prev} {prev=$2}' /proc/net/fib_trie | sort -u`)
	var addrs []string
	for _, ip := range strings.Fields(res.Stdout) {
		if !strings.HasPrefix(ip, "127.") {
			addrs = append(addrs, ip)
		}
	}
	if len(addrs) == 0 {
		t.Fatalf("the other tenant's sandbox has no address but loopback: %+v", res)
	}
	return tenantServer{id: sb.ID, addrs: addrs}
}
