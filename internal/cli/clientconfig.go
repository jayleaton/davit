package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"davit/internal/buildinfo"
)

// The client config ($XDG_CONFIG_HOME/davit/client.json) holds this
// machine's defaults for the CLI as a client, so `davit box ...` works
// from any directory with no flags or environment: today the default host
// (a tailnet name, an http(s):// URL or ssh://USER@HOST; `davit connect`
// sets it up and checks it), and optionally a box balancer that picks the
// host of each `davit box` placement (balancer.go, docs/box-balancer.md).
// --host, --api-url, $DAVIT_HOST and $DAVIT_API_URL all take precedence.
// It is separate from the daemon's config.json on the same machine.

// clientConfig is client.json.
type clientConfig struct {
	Host string `json:"host,omitempty"`
	// BalancerURLs are davit.balancer.v1 endpoints, asked in order.
	BalancerURLs []string `json:"balancerUrls,omitempty"`
	// BalancerTokenEnv names the environment variable holding the
	// balancer's bearer token ($DAVIT_BALANCER_TOKEN takes precedence).
	BalancerTokenEnv string `json:"balancerTokenEnv,omitempty"`
	// Fallbacks are the hosts tried in order when no balancer answers
	// (then Host).
	Fallbacks []string `json:"fallbacks,omitempty"`
	// LocalFallback lets a box run on this machine when no balancer and no
	// fallback host can be reached.
	LocalFallback bool `json:"localFallback,omitempty"`
}

// clientConfigEdit are client-config's changes.
type clientConfigEdit struct {
	host, balancer, fallbacks string
	clear, clearBalancer      bool
	balancerSet, fallbacksSet bool
	localFallback             optBool
}

// listFlag is a comma-separated flag that knows whether it was given.
type listFlag struct {
	v   *string
	set *bool
}

func (f listFlag) String() string {
	if f.v == nil {
		return ""
	}
	return *f.v
}
func (f listFlag) Set(s string) error { *f.v, *f.set = s, true; return nil }

func clientConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, buildinfo.Name, "client.json"), nil
}

// loadClientConfig reads client.json; a missing file is the zero config.
func loadClientConfig() (clientConfig, string, error) {
	var c clientConfig
	p, err := clientConfigPath()
	if err != nil {
		return c, "", err
	}
	migrateClientConfig(p)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return c, p, nil
	}
	if err != nil {
		return c, p, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, p, usageErr("%s: %v", p, err)
	}
	return c, p, nil
}

func clientConfigFlags(fs *flag.FlagSet, o *opts) {
	e := &o.client
	fs.StringVar(&e.host, "set-host", "", "set the default host (USER@HOST or ssh://USER@HOST, a tailnet NAME, or an http(s):// URL); `davit connect` also checks it")
	fs.BoolVar(&e.clear, "clear", false, "remove the default host")
	fs.Var(listFlag{&e.balancer, &e.balancerSet}, "set-balancer", "box balancer URL[,URL2] (davit.balancer.v1, docs/box-balancer.md) asked in order for each box placement; $"+BalancerURLEnv+" overrides it")
	fs.BoolVar(&e.clearBalancer, "clear-balancer", false, "remove the box balancer URLs")
	fs.Var(listFlag{&e.fallbacks, &e.fallbacksSet}, "set-fallbacks", "HOST1,HOST2 tried in order when no box balancer answers (then the default host); empty clears")
	fs.Var(&e.localFallback, "local-fallback", "=true|false: when no balancer or fallback host answers, run boxes on this machine")
}

// runClientConfig shows or changes client.json.
func runClientConfig(ctx context.Context, s *session, o *opts, args []string) error {
	if len(args) > 0 {
		return usageErr("client-config takes no arguments")
	}
	c, p, err := loadClientConfig()
	if err != nil {
		return err
	}
	e := &o.client
	changed := false
	if e.host != "" || e.clear {
		host := e.host
		if host != "" {
			if host, err = savedHost(host); err != nil {
				return err
			}
		}
		c.Host, changed = host, true
	}
	if e.balancerSet && e.clearBalancer {
		return usageErr("--set-balancer and --clear-balancer conflict")
	}
	if e.balancerSet || e.clearBalancer {
		urls := splitList(e.balancer)
		if e.balancerSet && len(urls) == 0 {
			return usageErr("--set-balancer needs URL[,URL2] (--clear-balancer removes them)")
		}
		for _, u := range urls {
			if err := validateBalancerURL(u); err != nil {
				return usageErr("--set-balancer: %v", err)
			}
		}
		c.BalancerURLs, changed = urls, true
	}
	if e.fallbacksSet {
		var hosts []string
		for _, h := range splitList(e.fallbacks) {
			h, err := savedHost(h)
			if err != nil {
				return err
			}
			hosts = append(hosts, h)
		}
		c.Fallbacks, changed = hosts, true
	}
	if e.localFallback.set {
		c.LocalFallback, changed = e.localFallback.v, true
	}
	if changed {
		if err := saveClientConfig(c, p); err != nil {
			return err
		}
	}
	s.out.result("", map[string]any{"path": p, "host": c.Host, "balancerUrls": nonNil(c.BalancerURLs),
		"balancerTokenEnv": c.BalancerTokenEnv, "fallbacks": nonNil(c.Fallbacks), "localFallback": c.LocalFallback})
	if c.Host == "" {
		s.out.human("%s: no default host (the local daemon socket is used)", p)
	} else {
		s.out.human("%s: default host %s", p, c.Host)
	}
	if len(c.BalancerURLs) > 0 {
		s.out.human("box balancer: %s", strings.Join(c.BalancerURLs, ", "))
	}
	if len(c.Fallbacks) > 0 {
		s.out.human("fallback hosts: %s", strings.Join(c.Fallbacks, ", "))
	}
	if c.LocalFallback {
		s.out.human("local fallback: on (boxes run on this machine when no host answers)")
	}
	return nil
}

// savedHost checks a host as --host takes it; USER@HOST is saved as the
// ssh:// URL it means.
func savedHost(h string) (string, error) {
	u, err := hostURL(h)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(u, "ssh://") {
		return u, nil
	}
	return h, nil
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// saveClientConfig writes c to p (0600).
func saveClientConfig(c clientConfig, p string) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(p, append(b, '\n'), 0o600)
}

// migrateClientConfig moves the config dir of a CLI from before the
// slipway -> davit rename (a "slipway" dir beside p's, on every OS: the
// client config, the SSH key and certificates) into p's dir, entry by entry
// so nothing davit already wrote is replaced.
func migrateClientConfig(p string) {
	dir := filepath.Dir(p)
	old := filepath.Join(filepath.Dir(dir), "slipway")
	ents, err := os.ReadDir(old)
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return
	}
	for _, e := range ents {
		if _, err := os.Lstat(filepath.Join(dir, e.Name())); errors.Is(err, fs.ErrNotExist) {
			_ = os.Rename(filepath.Join(old, e.Name()), filepath.Join(dir, e.Name()))
		}
	}
	os.Remove(old) // only when nothing is left there
}
