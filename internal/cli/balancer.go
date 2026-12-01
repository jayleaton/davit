package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"davit/internal/buildinfo"
	"davit/internal/config"
	"davit/internal/domain"
)

// A box balancer (docs/box-balancer.md, davit.balancer.v1) picks the host
// of each `davit box` placement: client.json's balancerUrls (or
// $DAVIT_BALANCER_URL) are asked in order, the first that answers decides,
// and the CLI then dials the chosen host directly. When no balancer
// answers, client.json's fallbacks (then host) are tried, then this
// machine when localFallback is set. --host, --api-url, $DAVIT_HOST and
// $DAVIT_API_URL bypass all of it; without a balancer nothing changes.

// BalancerURLEnv is a comma-separated list of balancer URLs; it replaces
// client.json's balancerUrls.
var BalancerURLEnv = buildinfo.Env("BALANCER_URL")

// BalancerTokenEnv is a bearer token sent to the balancer.
var BalancerTokenEnv = buildinfo.Env("BALANCER_TOKEN")

// BalancerProtocol is the davit.balancer.v1 protocolVersion.
const BalancerProtocol = 1

// balancerTimeout bounds one balancer request; probeTimeout one host probe.
var (
	balancerTimeout = 5 * time.Second
	probeTimeout    = 15 * time.Second
)

// ExitLocalFallback: the box was sent to this machine, which has no daemon
// (and --local-exec was not given); the caller decides whether to run the
// command here without a VM.
const ExitLocalFallback = 9

// codeLocalFallback is that outcome's error code.
const codeLocalFallback domain.Code = "local_fallback"

// Box operations of davit.balancer.v1.
const (
	opRun         = "run"
	opUp          = "up"
	opDown        = "down"
	opSSH         = "ssh"
	opSyncPush    = "sync_push"
	opSyncPull    = "sync_pull"
	opRm          = "rm"
	opImageBuild  = "image_build"
	opImageUpdate = "image_update"
)

// Balancer decisions.
const (
	decisionRemote      = "remote"
	decisionLocal       = "local"
	decisionUnavailable = "unavailable"
)

type balancerRequest struct {
	ProtocolVersion int            `json:"protocolVersion"`
	Project         string         `json:"project"`
	Instance        string         `json:"instance,omitempty"`
	Worktree        *balancerTree  `json:"worktree,omitempty"`
	Operation       string         `json:"operation"`
	Needs           balancerNeeds  `json:"needs"`
	Client          balancerClient `json:"client"`
	ExcludeHosts    []string       `json:"excludeHosts"`
}

type balancerTree struct {
	ID     string `json:"id"`
	Branch string `json:"branch,omitempty"`
	Origin string `json:"origin,omitempty"`
}

type balancerNeeds struct {
	Arch         string `json:"arch,omitempty"`
	CPUs         int    `json:"cpus,omitempty"`
	MemoryBytes  int64  `json:"memoryBytes,omitempty"`
	DiskBytes    int64  `json:"diskBytes,omitempty"`
	RequireImage bool   `json:"requireImage"`
}

type balancerClient struct {
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	HasLocalDaemon bool   `json:"hasLocalDaemon"`
}

type balancerHost struct {
	ID              string `json:"id"`
	Target          string `json:"target"`
	Arch            string `json:"arch,omitempty"`
	Tier            int    `json:"tier"`
	Reason          string `json:"reason,omitempty"`
	HasProjectImage bool   `json:"hasProjectImage"`
	ExistingBox     bool   `json:"existingBox"`
	WaitRecommended bool   `json:"waitRecommended,omitempty"`
}

type balancerResponse struct {
	ProtocolVersion      int            `json:"protocolVersion"`
	Decision             string         `json:"decision"`
	Host                 *balancerHost  `json:"host"`
	Fallbacks            []balancerHost `json:"fallbacks"`
	LocalFallbackAllowed bool           `json:"localFallbackAllowed"`
	Warning              string         `json:"warning"`
	Reason               string         `json:"reason"`
	ReportUnreachableURL string         `json:"reportUnreachableUrl"`
}

// boxRouter places `davit box` commands when a balancer is configured.
type boxRouter struct {
	urls      []string
	fallbacks []string // client.json fallbacks, then host
	local     bool     // client.json localFallback
	token     string
	localExec bool // --local-exec
}

// newBoxRouter is the router for client.json c, nil when no balancer is
// configured (today's single-host behaviour).
func newBoxRouter(c clientConfig) *boxRouter {
	urls := c.BalancerURLs
	if v := splitList(os.Getenv(BalancerURLEnv)); len(v) > 0 {
		urls = v
	}
	if len(urls) == 0 {
		return nil
	}
	r := &boxRouter{urls: urls, local: c.LocalFallback, token: strings.TrimSpace(os.Getenv(BalancerTokenEnv))}
	if r.token == "" && c.BalancerTokenEnv != "" {
		r.token = strings.TrimSpace(os.Getenv(c.BalancerTokenEnv))
	}
	r.fallbacks = append(r.fallbacks, c.Fallbacks...)
	if c.Host != "" && !containsString(r.fallbacks, c.Host) {
		r.fallbacks = append(r.fallbacks, c.Host)
	}
	return r
}

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func containsString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// localSocket is this machine's daemon socket (a var for tests).
var localSocket = config.DefaultSocket

// localDaemon reports whether this machine's daemon answers on its socket.
func localDaemon() bool {
	c, err := net.DialTimeout("unix", localSocket(), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// routeBox points s.cl at the host that serves op on ref (a placement),
// when a balancer is configured. It returns a non-nil error to stop the
// command, including the local-fallback outcomes.
func (s *session) routeBox(ctx context.Context, o *opts, op string, ref boxRef) error {
	r := s.router
	if r == nil {
		return nil
	}
	s.router = nil // once per invocation
	hasLocal := localDaemon()
	req := balancerRequest{ProtocolVersion: BalancerProtocol, Project: ref.project, Instance: ref.instance, Operation: op,
		Needs:        balancerNeeds{CPUs: o.cpus, MemoryBytes: o.memory.v, DiskBytes: o.disk.v, RequireImage: op == opImageUpdate},
		Client:       balancerClient{OS: runtime.GOOS, Arch: runtime.GOARCH, HasLocalDaemon: hasLocal},
		ExcludeHosts: []string{}, Worktree: worktreeInfo()}
	req.Client.Hostname, _ = os.Hostname()
	if op == opImageBuild || op == opImageUpdate {
		req.Instance = ""
	}

	// Two rounds at most: the second excludes the hosts the first could not dial.
	var lastErr error
	for round := 0; round < 2; round++ {
		resp, from, err := r.pick(ctx, req)
		if err != nil {
			var bad *balancerRefused
			if errors.As(err, &bad) {
				return bad.err
			}
			s.out.diag("warning: no box balancer answered (%v); trying the configured fallback hosts", err)
			return s.routeStatic(ctx, o, r, op, hasLocal)
		}
		switch resp.Decision {
		case decisionUnavailable:
			code := domain.CodeUnavailable
			if resp.Reason == "capacity" {
				code = domain.CodeResourceExhausted
			}
			msg := resp.Warning
			if msg == "" {
				msg = "no eligible host"
			}
			e := clientErr(code, "box balancer: %s", msg)
			e.Details = map[string]any{"decision": decisionUnavailable, "operation": op}
			return e
		case decisionLocal:
			if resp.Warning != "" {
				s.out.diag("box balancer: %s", resp.Warning)
			}
			return s.routeLocal(o, op, hasLocal, "the box balancer sent this box to this machine")
		case decisionRemote:
		default:
			return clientErr(domain.CodeUnavailable, "box balancer %s: unknown decision %q", from, resp.Decision)
		}
		if resp.Warning != "" {
			s.out.diag("box balancer: %s", resp.Warning)
		}
		hosts := append([]balancerHost{*resp.Host}, resp.Fallbacks...)
		for _, h := range hosts {
			target, err := validateTarget(h.Target, false)
			if err != nil {
				s.out.diag("warning: box balancer host %s skipped: %v", h.ID, err)
				continue
			}
			cl, err := s.probeHost(ctx, target)
			if err == nil {
				s.cl = cl
				if h.WaitRecommended {
					s.out.diag("box balancer: %s is busy; this command may wait for capacity there", h.ID)
				}
				return nil
			}
			if !dialFailure(err) {
				return err
			}
			lastErr = err
			s.out.diag("warning: cannot reach box host %s (%v); trying the next one", h.ID, err)
			req.ExcludeHosts = append(req.ExcludeHosts, h.ID)
			r.reportUnreachable(ctx, from, resp.ReportUnreachableURL, h, err)
		}
	}
	e := clientErr(domain.CodeUnavailable, "no host the box balancer offered could be reached: %v", lastErr)
	e.Details = map[string]any{"decision": decisionRemote, "operation": op, "excludeHosts": req.ExcludeHosts}
	return e
}

// routeStatic is the path when no balancer answered: client.json's
// fallbacks (then host), then this machine when localFallback is set.
func (s *session) routeStatic(ctx context.Context, o *opts, r *boxRouter, op string, hasLocal bool) error {
	var errs []string
	for _, h := range r.fallbacks {
		target, err := hostURL(h)
		if err != nil {
			errs = append(errs, h+": "+err.Error())
			continue
		}
		cl, err := s.probeHost(ctx, target)
		if err == nil {
			s.cl = cl
			return nil
		}
		if !dialFailure(err) {
			return err
		}
		s.out.diag("warning: cannot reach fallback host %s (%v)", h, err)
		errs = append(errs, h+": "+err.Error())
	}
	if r.local {
		return s.routeLocal(o, op, hasLocal, "no box balancer or fallback host could be reached (localFallback)")
	}
	msg := "no box balancer answered and no fallback host could be reached"
	if len(errs) == 0 {
		msg = "no box balancer answered and client.json has no fallbacks or host"
	} else {
		msg += ": " + strings.Join(errs, "; ")
	}
	return clientErr(domain.CodeUnavailable, "%s (`%s client-config --local-fallback=true` allows this machine)", msg, buildinfo.Name)
}

// routeLocal runs the box on this machine's daemon, or, without one,
// returns the local_fallback outcome (box run --local-exec runs the command
// here instead).
func (s *session) routeLocal(o *opts, op string, hasLocal bool, why string) error {
	if hasLocal {
		cl, err := newClient("unix://"+localSocket(), s.out.requestID)
		if err != nil {
			return err
		}
		s.out.diag("%s: using the local daemon", why)
		s.cl = cl
		return nil
	}
	if o.box.localExec && op == opRun {
		return s.localExec(o, why)
	}
	e := clientErr(codeLocalFallback, "%s, and this machine runs no %s daemon: run the command here yourself, or pass --local-exec to "+
		"`box run` to have %s run it here (without VM isolation)", why, buildinfo.Name, buildinfo.Name)
	e.Details = map[string]any{"decision": decisionLocal, "operation": op}
	return e
}

// localExec runs box run's command on this machine, in this directory,
// without a VM (--cwd names a directory in the box, so it is not used).
func (s *session) localExec(o *opts, why string) error {
	argv := o.exec.argv
	if len(argv) == 0 {
		return usageErr("box run needs a command after --: %s box run PROJECT[/INSTANCE] -- COMMAND...", buildinfo.Name)
	}
	s.out.diag("warning: %s; --local-exec runs the command here, without VM isolation", why)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), o.exec.env...)
	if o.exec.stdin {
		cmd.Stdin = s.io.Stdin
	}
	if s.g.json {
		cmd.Stdout = &jsonStream{p: s.out, typ: "stdout"}
		cmd.Stderr = &jsonStream{p: s.out, typ: "stderr"}
	} else {
		cmd.Stdout, cmd.Stderr = s.io.Stdout, s.io.Stderr
	}
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return clientErr(domain.CodeInvalidArgument, "--local-exec: %v", err)
		}
		code = ee.ExitCode()
		if code < 0 {
			code = ExitGeneral
		}
	}
	s.out.result("", map[string]any{"exitCode": code, "decision": decisionLocal, "localExec": true})
	if code != 0 {
		return &exitStatus{code: code}
	}
	return nil
}

// jsonStream emits command output as --json stdout/stderr events.
type jsonStream struct {
	p   *printer
	typ string
}

func (w *jsonStream) Write(b []byte) (int, error) {
	chunk := map[string]string{"processId": "local"}
	if utf8.Valid(b) {
		chunk["text"] = string(b)
	} else {
		chunk["base64"] = base64.StdEncoding.EncodeToString(b)
	}
	w.p.emit(w.typ, "", 0, chunk, nil)
	return len(b), nil
}

// probeHost opens a client to target and checks the daemon answers, before
// the command changes anything there.
func (s *session) probeHost(ctx context.Context, target string) (*client, error) {
	cl, err := newClient(target, s.out.requestID)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if err := cl.get(pctx, "/capabilities", nil, nil); err != nil {
		return nil, err
	}
	return cl, nil
}

// dialFailure: the host could not be reached at all (nothing happened there).
func dialFailure(err error) bool {
	var ce *cliError
	return errors.As(err, &ce) && (ce.Code == domain.CodeUnavailable || ce.Code == domain.CodeTimeout)
}

// balancerRefused is a 4xx answer: a configuration problem, not an outage,
// so the next balancer is not tried.
type balancerRefused struct{ err error }

func (e *balancerRefused) Error() string { return e.err.Error() }

// pick asks each balancer URL in turn; unreachable, 5xx or malformed
// answers move to the next. It returns the answer and the URL that gave it.
func (r *boxRouter) pick(ctx context.Context, req balancerRequest) (*balancerResponse, string, error) {
	body, _ := json.Marshal(req)
	var errs []string
	for _, u := range r.urls {
		resp, err := r.pickOne(ctx, u, body)
		if err == nil {
			return resp, u, nil
		}
		var bad *balancerRefused
		if errors.As(err, &bad) {
			return nil, u, err
		}
		errs = append(errs, err.Error())
	}
	return nil, "", errors.New(strings.Join(errs, "; "))
}

func (r *boxRouter) pickOne(ctx context.Context, u string, body []byte) (*balancerResponse, error) {
	if err := validateBalancerURL(u); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, balancerTimeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", u, err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	if r.token != "" {
		hreq.Header.Set("Authorization", "Bearer "+r.token)
	}
	hresp, err := balancerHTTP().Do(hreq)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", u, err)
	}
	defer hresp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(hresp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", u, err)
	}
	if hresp.StatusCode/100 == 4 {
		code := domain.CodeInvalidArgument
		switch hresp.StatusCode {
		case http.StatusUnauthorized:
			code = domain.CodeUnauthenticated
		case http.StatusForbidden:
			code = domain.CodePermissionDenied
		}
		return nil, &balancerRefused{clientErr(code, "box balancer %s refused the request: HTTP %d %s", u, hresp.StatusCode,
			strings.TrimSpace(string(data[:min(len(data), 200)])))}
	}
	if hresp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", u, hresp.StatusCode)
	}
	var resp balancerResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("%s: invalid response: %v", u, err)
	}
	if resp.ProtocolVersion != BalancerProtocol {
		return nil, fmt.Errorf("%s: protocolVersion %d, want %d", u, resp.ProtocolVersion, BalancerProtocol)
	}
	if resp.Decision == decisionRemote && (resp.Host == nil || resp.Host.Target == "") {
		return nil, fmt.Errorf("%s: decision remote without a host", u)
	}
	return &resp, nil
}

// balancerHTTP is the HTTP client for balancer requests: system roots plus
// $DAVIT_CA_FILE, as for a remote API.
func balancerHTTP() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if conf, err := remoteTLS(""); err == nil {
		tr.TLSClientConfig = conf
	}
	return &http.Client{Transport: tr}
}

// reportUnreachable tells the balancer that answered (best effort) that a
// host it chose could not be dialed. The bearer goes only to the balancer's
// own origin.
func (r *boxRouter) reportUnreachable(ctx context.Context, from, report string, h balancerHost, cause error) {
	if report == "" || validateBalancerURL(report) != nil {
		return
	}
	body, _ := json.Marshal(map[string]any{"protocolVersion": BalancerProtocol, "hostId": h.ID, "target": h.Target, "error": cause.Error()})
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, report, bytes.NewReader(body))
	if err != nil {
		return
	}
	hreq.Header.Set("Content-Type", "application/json")
	if r.token != "" && sameOrigin(from, report) {
		hreq.Header.Set("Authorization", "Bearer "+r.token)
	}
	if resp, err := balancerHTTP().Do(hreq); err == nil {
		resp.Body.Close()
	}
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && strings.EqualFold(ua.Host, ub.Host)
}

// validateBalancerURL accepts an absolute http(s) URL.
func validateBalancerURL(u string) error {
	p, err := url.Parse(u)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("balancer URL %q: want an http(s):// URL", u)
	}
	return nil
}

// targetUnsafe are the characters a host target never holds: shell
// metacharacters, quoting, escapes and percent-encoding (which could hide
// any of them).
const targetUnsafe = ";&|$`'\"<>(){}\\*!~^#%"

// validateTarget checks a host target a balancer returned before the CLI
// dials it: ssh://, https:// or http:// (unix:// only when allowUnix), no
// option-like leading '-' anywhere ssh would read one, no whitespace,
// control or shell metacharacters, and no key= query parameter (a balancer
// must never choose which local file ssh reads as an identity).
func validateTarget(t string, allowUnix bool) (string, error) {
	bad := func(why string) (string, error) {
		return "", fmt.Errorf("target %q rejected: %s", t, why)
	}
	if t == "" {
		return bad("empty")
	}
	if strings.HasPrefix(t, "-") {
		return bad("starts with '-'")
	}
	for _, r := range t {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r > unicode.MaxASCII {
			return bad("whitespace, control or non-ASCII characters")
		}
		if strings.ContainsRune(targetUnsafe, r) {
			return bad(fmt.Sprintf("character %q", r))
		}
	}
	u, err := url.Parse(t)
	if err != nil {
		return bad(err.Error())
	}
	switch u.Scheme {
	case "ssh", "http", "https":
	case "unix":
		if !allowUnix {
			return bad("unix:// is only for this machine's daemon")
		}
		return t, nil
	default:
		return bad("want ssh://, https:// or http://")
	}
	if u.Host == "" || u.Opaque != "" {
		return bad("no host")
	}
	if strings.HasPrefix(u.Hostname(), "-") || strings.HasPrefix(u.User.Username(), "-") {
		return bad("host or user starts with '-'")
	}
	if _, has := u.User.Password(); has {
		return bad("credentials in the URL")
	}
	for k, vs := range u.Query() {
		if strings.EqualFold(k, "key") {
			return bad("key= query parameter")
		}
		for _, v := range vs {
			if strings.HasPrefix(v, "-") {
				return bad("query value starts with '-'")
			}
		}
	}
	if u.Scheme == "ssh" {
		return t, nil
	}
	return strings.TrimSuffix(t, "/"), nil
}

var originRE = regexp.MustCompile(`([^/:@]+)/([^/:]+?)(\.git)?/?$`)

// worktreeInfo identifies this worktree without sending its path: a hash
// of (hostname, worktree root), its branch and the origin's OWNER/REPO.
func worktreeInfo() *balancerTree {
	root := repoRoot()
	if root == "" {
		return nil
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte(host + "\x00" + root))
	t := &balancerTree{ID: "sha256:" + hex.EncodeToString(sum[:]), Branch: gitOut("symbolic-ref", "-q", "--short", "HEAD")}
	if m := originRE.FindStringSubmatch(gitOut("remote", "get-url", "origin")); m != nil {
		t.Origin = m[1] + "/" + m[2]
	}
	return t
}
