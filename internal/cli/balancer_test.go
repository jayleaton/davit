package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"davit/api"
	"davit/internal/domain"
)

func TestValidateTarget(t *testing.T) {
	for _, ok := range []string{
		"ssh://davit@amd-ubuntu.example.ts.net", "ssh://u@h:2222/run/davit.sock", "ssh://u@h?jump=bastion",
		"ssh://u@[fd7a:115c::1]", "https://box.example.com:8443/", "http://box",
	} {
		if _, err := validateTarget(ok, false); err != nil {
			t.Errorf("validateTarget(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "-oProxyCommand=x", "ssh://-oProxyCommand=x", "ssh://-u@h", "ssh://u@h?key=/etc/shadow", "ssh://u@h?KEY=x",
		"ssh://u@h?jump=-oProxyCommand", "ssh://u@h;rm", "ssh://u@h$(x)", "ssh://u@h`x`", "ssh://u @h", "ssh://u@h\n",
		"ssh://u@h|x", "ssh://u@h%20x", "ftp://h", "file:///etc/passwd", "unix:///run/davit.sock", "h", "ssh:h",
		"https://u:pw@h", "ssh://u@h?jump=a&key=b",
	} {
		if got, err := validateTarget(bad, false); err == nil {
			t.Errorf("validateTarget(%q) = %q, want an error", bad, got)
		}
	}
	if _, err := validateTarget("unix:///run/davit.sock", true); err != nil {
		t.Errorf("unix:// for the local daemon: %v", err)
	}
}

// boxHosts is a daemon (serve) holding box demo/one, reachable over HTTP
// as a remote host would be, with the endpoint environment cleared so
// client.json decides.
func boxHosts(t *testing.T) (hostURL string) {
	serve(t)
	sock := strings.TrimPrefix(os.Getenv("DAVIT_API_URL"), "unix://")
	cl, err := newClient("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	no := false
	if _, err := cl.mutate(ctx, "POST", "/vms", api.CreateVMRequest{Name: "demo--one", AutoStop: &no,
		Labels: map[string]string{domain.LabelBox: "demo", labelBoxInstance: "one", labelBoxGeneration: "0"}}, newIdempotencyKey()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var vm api.VM
		if err := cl.get(ctx, vmPath("demo--one"), nil, &vm); err == nil && vm.State == domain.StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("box demo/one did not come up")
		}
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: "local"}) },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}},
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("DAVIT_API_URL", "")
	t.Setenv("DAVIT_HOST", "")
	t.Setenv(BalancerURLEnv, "")
	t.Setenv(BalancerTokenEnv, "")
	noLocal := filepath.Join(t.TempDir(), "none.sock")
	old := localSocket
	localSocket = func() string { return noLocal }
	t.Cleanup(func() { localSocket = old })
	return srv.URL
}

// deadHost is an http:// URL nothing listens on.
func deadHost(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := "http://" + ln.Addr().String()
	ln.Close()
	return u
}

func writeClientConfig(t *testing.T, c clientConfig) {
	t.Helper()
	p, err := clientConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveClientConfig(c, p); err != nil {
		t.Fatal(err)
	}
}

// fakeBalancer answers every pick with answer(req) and records requests,
// unreachable reports and the Authorization header.
type fakeBalancer struct {
	mu      sync.Mutex
	picks   []balancerRequest
	reports []map[string]any
	auth    []string
	srv     *httptest.Server
	answer  func(balancerRequest) (int, any)
}

func newFakeBalancer(t *testing.T, answer func(balancerRequest) (int, any)) *fakeBalancer {
	b := &fakeBalancer{answer: answer}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pick", func(w http.ResponseWriter, r *http.Request) {
		var req balancerRequest
		if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.picks = append(b.picks, req)
		b.auth = append(b.auth, r.Header.Get("Authorization"))
		b.mu.Unlock()
		b.mu.Lock()
		answer := b.answer
		b.mu.Unlock()
		code, body := answer(req)
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("POST /unreachable", func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		b.mu.Lock()
		b.reports = append(b.reports, m)
		b.mu.Unlock()
	})
	b.srv = httptest.NewServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

func (b *fakeBalancer) url() string { return b.srv.URL + "/pick" }

func (b *fakeBalancer) setAnswer(f func(balancerRequest) (int, any)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answer = f
}

// seen returns the picks, reports and Authorization headers so far.
func (b *fakeBalancer) seen() ([]balancerRequest, []map[string]any, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]balancerRequest(nil), b.picks...), append([]map[string]any(nil), b.reports...), append([]string(nil), b.auth...)
}

// TestBoxWithoutBalancer: with no balancer configured a box command goes
// to client.json's host exactly as before, and an explicit --host bypasses
// a configured balancer entirely.
func TestBoxWithoutBalancer(t *testing.T) {
	host := boxHosts(t)
	writeClientConfig(t, clientConfig{Host: host})
	if r := runCLI(t, false, "box", "down", "demo/one"); r.code != 0 || r.data["action"] != "stopped" {
		t.Fatalf("box down via the default host: exit %d %+v", r.code, r.last.Error)
	}

	b := newFakeBalancer(t, func(balancerRequest) (int, any) {
		return http.StatusOK, balancerResponse{ProtocolVersion: 1, Decision: decisionUnavailable, Warning: "must not be asked"}
	})
	writeClientConfig(t, clientConfig{Host: deadHost(t), BalancerURLs: []string{b.url()}})
	if r := runCLI(t, false, "--host", host, "box", "up", "demo/one"); r.code != 0 {
		t.Fatalf("box up --host: exit %d %+v", r.code, r.last.Error)
	}
	t.Setenv("DAVIT_HOST", host)
	if r := runCLI(t, false, "box", "down", "demo/one"); r.code != 0 {
		t.Fatalf("box down with $DAVIT_HOST: exit %d %+v", r.code, r.last.Error)
	}
	if picks, _, _ := b.seen(); len(picks) != 0 {
		t.Fatalf("an explicit host asked the balancer: %+v", picks)
	}
}

// TestBoxBalancerE2E: the first balancer URL fails (5xx), the second picks
// a host that cannot be dialed, which is reported, and the command runs on
// the response's fallback host; the request carries the placement.
func TestBoxBalancerE2E(t *testing.T) {
	host := boxHosts(t)
	dead := deadHost(t)
	broken := newFakeBalancer(t, func(balancerRequest) (int, any) { return http.StatusBadGateway, map[string]string{} })
	var b *fakeBalancer
	b = newFakeBalancer(t, func(req balancerRequest) (int, any) {
		return http.StatusOK, balancerResponse{ProtocolVersion: 1, Decision: decisionRemote,
			Host:                 &balancerHost{ID: "tier0", Target: dead, Reason: "worktree_affinity"},
			Fallbacks:            []balancerHost{{ID: "evil", Target: "ssh://u@h?key=/etc/shadow"}, {ID: "tier1", Target: host, Tier: 1}},
			ReportUnreachableURL: b.srv.URL + "/unreachable"}
	})
	writeClientConfig(t, clientConfig{BalancerURLs: []string{broken.url(), b.url()}, BalancerTokenEnv: "TEST_BALANCER_SECRET"})
	t.Setenv("TEST_BALANCER_SECRET", "s3cret")

	r := runCLI(t, false, "box", "down", "demo/one")
	if r.code != 0 || r.data["action"] != "stopped" {
		t.Fatalf("box down through the balancer: exit %d %+v", r.code, r.last.Error)
	}
	brokenPicks, _, _ := broken.seen()
	picks, reports, auth := b.seen()
	if len(brokenPicks) != 1 || len(picks) != 1 {
		t.Fatalf("picks: broken %d, balancer %d", len(brokenPicks), len(picks))
	}
	req := picks[0]
	if req.ProtocolVersion != 1 || req.Operation != opDown || req.Project != "demo" || req.Instance != "one" ||
		req.Client.Hostname == "" || req.ExcludeHosts == nil || auth[0] != "Bearer s3cret" {
		t.Fatalf("pick request %+v auth %q", req, auth[0])
	}
	if len(reports) != 1 || reports[0]["hostId"] != "tier0" || reports[0]["error"] == "" {
		t.Fatalf("unreachable reports: %+v", reports)
	}

	// $DAVIT_BALANCER_URL replaces client.json's list; sync --pull is the
	// strict-affinity sync.
	t.Setenv(BalancerURLEnv, " "+b.url()+" ,")
	if r := runCLI(t, false, "box", "up", "demo/one"); r.code != 0 {
		t.Fatalf("box up: exit %d %+v", r.code, r.last.Error)
	}
	brokenPicks, _, _ = broken.seen()
	picks, _, _ = b.seen()
	if len(brokenPicks) != 1 || picks[len(picks)-1].Operation != opUp {
		t.Fatalf("env balancer: broken asked %d times, last op %q", len(brokenPicks), picks[len(picks)-1].Operation)
	}
}

// TestBoxBalancerOutage: when no balancer answers, client.json's fallbacks
// are tried, then the local fallback (exit 9 without a local daemon).
func TestBoxBalancerOutage(t *testing.T) {
	host := boxHosts(t)
	down := deadHost(t) + "/pick"
	writeClientConfig(t, clientConfig{BalancerURLs: []string{down}, Fallbacks: []string{deadHost(t), host}})
	if r := runCLI(t, false, "box", "down", "demo/one"); r.code != 0 {
		t.Fatalf("box down via the fallback hosts: exit %d %+v", r.code, r.last.Error)
	}
	writeClientConfig(t, clientConfig{BalancerURLs: []string{down}, Fallbacks: []string{deadHost(t)}})
	if r := runCLI(t, false, "box", "up", "demo/one"); r.code != ExitTransport {
		t.Fatalf("no host and no local fallback: exit %d %+v", r.code, r.last.Error)
	}
	writeClientConfig(t, clientConfig{BalancerURLs: []string{down}, LocalFallback: true})
	if r := runCLI(t, false, "box", "up", "demo/one"); r.code != ExitLocalFallback || r.last.Error.Code != codeLocalFallback {
		t.Fatalf("local fallback without a daemon: exit %d %+v", r.code, r.last.Error)
	}
}

// TestBoxBalancerDecisions: local (the local daemon, else exit 9, or
// --local-exec), unavailable (7, or 8 for capacity) and a refused request
// (4xx: no next URL).
func TestBoxBalancerDecisions(t *testing.T) {
	boxHosts(t)
	reply := func(a balancerResponse) func(balancerRequest) (int, any) {
		return func(balancerRequest) (int, any) { return http.StatusOK, a }
	}
	local := balancerResponse{ProtocolVersion: 1, Decision: decisionLocal, LocalFallbackAllowed: true, Warning: "every tier is full"}
	b := newFakeBalancer(t, reply(local))
	next := newFakeBalancer(t, reply(local))
	writeClientConfig(t, clientConfig{BalancerURLs: []string{b.url(), next.url()}})

	r := runCLI(t, false, "box", "run", "demo/one", "--", "true")
	if r.code != ExitLocalFallback || r.last.Error.Code != codeLocalFallback || !strings.Contains(r.last.Error.Message, "--local-exec") {
		t.Fatalf("decision local without a daemon: exit %d %+v", r.code, r.last.Error)
	}
	out, _, code := runHuman("box", "run", "--local-exec", "demo/one", "--", "sh", "-c", "echo here; exit 3")
	if code != 3 || out != "here\n" {
		t.Fatalf("--local-exec: exit %d %q", code, out)
	}
	if picks, _, _ := b.seen(); picks[0].Client.HasLocalDaemon || picks[0].Operation != opRun {
		t.Fatalf("pick: %+v", picks[0])
	}

	// With a local daemon the box runs there.
	sock := filepath.Join(shortSockDir(t), "local.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":"not_found","message":"local daemon was asked"}}`))
	}))
	localSocket = func() string { return sock } // boxHosts restores it
	if r := runCLI(t, false, "box", "down", "demo/one"); r.code != ExitNotFound || !strings.Contains(r.last.Error.Message, "no box demo--one") {
		t.Fatalf("decision local with a daemon: exit %d %+v", r.code, r.last.Error)
	}
	if picks, _, _ := b.seen(); !picks[len(picks)-1].Client.HasLocalDaemon {
		t.Fatal("hasLocalDaemon not reported")
	}

	unavailable := balancerResponse{ProtocolVersion: 1, Decision: decisionUnavailable, Warning: "owning host amd-ubuntu is offline"}
	b.setAnswer(reply(unavailable))
	if r := runCLI(t, false, "box", "ssh", "demo/one"); r.code != ExitTransport || !strings.Contains(r.last.Error.Message, "amd-ubuntu is offline") {
		t.Fatalf("unavailable: exit %d %+v", r.code, r.last.Error)
	}
	unavailable.Reason = "capacity"
	b.setAnswer(reply(unavailable))
	if r := runCLI(t, false, "box", "up", "demo/one"); r.code != ExitExhaustion {
		t.Fatalf("unavailable for capacity: exit %d %+v", r.code, r.last.Error)
	}
	b.setAnswer(func(balancerRequest) (int, any) { return http.StatusUnauthorized, map[string]string{"error": "token"} })
	if r := runCLI(t, false, "box", "up", "demo/one"); r.code != ExitAuthn {
		t.Fatalf("401: exit %d %+v", r.code, r.last.Error)
	}
	if picks, _, _ := next.seen(); len(picks) != 0 {
		t.Fatalf("the next balancer was asked after an answer: %d", len(picks))
	}
}

func TestClientConfigBalancerFlags(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	r := runCLI(t, false, "client-config", "--set-balancer", "https://a.example/pick, https://b.example/pick",
		"--set-fallbacks", "u@h1,https://h2", "--local-fallback")
	if r.code != 0 {
		t.Fatalf("exit %d %+v", r.code, r.last.Error)
	}
	c, _, err := loadClientConfig()
	if err != nil || len(c.BalancerURLs) != 2 || c.BalancerURLs[1] != "https://b.example/pick" ||
		strings.Join(c.Fallbacks, " ") != "ssh://u@h1 https://h2" || !c.LocalFallback {
		t.Fatalf("saved %+v, %v", c, err)
	}
	if r := runCLI(t, false, "client-config", "--clear-balancer", "--set-fallbacks", "", "--local-fallback=false"); r.code != 0 ||
		len(r.data["balancerUrls"].([]any)) != 0 || len(r.data["fallbacks"].([]any)) != 0 || r.data["localFallback"] != false {
		t.Fatalf("clear: exit %d %+v", r.code, r.data)
	}
	for _, bad := range [][]string{{"--set-balancer", "ssh://h"}, {"--set-balancer", ""}, {"--set-fallbacks", "a b"},
		{"--set-balancer", "https://a", "--clear-balancer"}, {"--local-fallback=maybe"}} {
		if r := runCLI(t, false, append([]string{"client-config"}, bad...)...); r.code != ExitUsage {
			t.Errorf("%v: exit %d", bad, r.code)
		}
	}
}
