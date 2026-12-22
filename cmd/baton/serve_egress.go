package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/egress"
	"baton/internal/engines"
	"baton/internal/events"
)

func init() {
	register("egress", "the agents' network allowlist (server role): baton egress list | check [--proxy URL] [host...]", cmdEgress)
}

// egressRules is the proxy's allowlist: [egress] allow (else the built-in list), the endpoints of
// the engine profiles, and the Forgejo host (its URL's port and git over ssh) only when allow_forgejo
// is on. sshURL is the Forgejo connector's ssh_url ("" = not set).
func egressRules(cfg config.Config, sshURL string) ([]egress.Rule, error) {
	entries := cfg.Egress.Allow
	if len(entries) == 0 {
		entries = egress.DefaultAllow
	}
	rules, err := egress.Rules(entries)
	if err != nil {
		return nil, err
	}
	for _, p := range engines.Profiles() {
		if r, ok := egress.HostRule(p.BaseURL, false); ok {
			rules = append(rules, r)
		}
	}
	if cfg.Egress.ForgejoAllowed() {
		if r, ok := egress.HostRule(cfg.Server.ForgejoURL, true); ok {
			r.Ports = append(r.Ports, forgejoSSHPorts(r.Host, sshURL)...)
			rules = append(rules, r)
		}
	}
	return rules, nil
}

// forgejoSSHPorts are the ports agents may reach on the Forgejo host for git over ssh: the one of
// ssh_url; the two Forgejo usually has while ssh_url is not set; none when ssh_url names another host
// or cannot be read.
func forgejoSSHPorts(host, sshURL string) []int {
	if sshURL == "" {
		return []int{22, 2222}
	}
	if !strings.Contains(sshURL, "://") { // user@host:path
		h, _, ok := strings.Cut(sshURL, ":")
		if _, after, found := strings.Cut(h, "@"); found {
			h = after
		}
		if ok && strings.EqualFold(h, host) {
			return []int{22}
		}
		return nil
	}
	u, err := url.Parse(sshURL)
	if err != nil || u.Scheme != "ssh" || !strings.EqualFold(u.Hostname(), host) {
		return nil
	}
	if u.Port() == "" {
		return []int{22}
	}
	if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 && p < 65536 {
		return []int{p}
	}
	return nil
}

// forgejoSSHURL reads the Forgejo connector's ssh_url.
func forgejoSSHURL(e *env) (string, error) {
	st, err := (&connectors.Registry{DB: e.db, Defaults: connectors.DefaultsFromConfig(e.cfg)}).Get("forgejo")
	return st.Config["ssh_url"], err
}

// wireEgress starts the allowlisting proxy (server role, [egress] on) and gives the dispatcher
// its grants. The proxy listens on loopback only; the runner's unit lets agents connect to nothing
// else (deploy/systemd/baton-runner.service). A failure to listen stops serve: with the unit in
// place no agent could reach anything without it.
func (s *serve) wireEgress(ctx context.Context, e *env, log *slog.Logger, deps serveDeps) error {
	cfg := e.cfg
	if deps.Runner != nil {
		return nil // tests run agents in process: no runner to give a proxy to
	}
	if !cfg.EgressOn() {
		if cfg.Role == config.RoleServer {
			log.Warn("egress control is OFF ([egress] enabled = false): agents are not limited to the allowlist; lift the unit's IPAddressDeny too (deploy/egress-switch.sh)")
		}
		return nil
	}
	sshURL, err := forgejoSSHURL(e)
	if err != nil {
		return fmt.Errorf("egress: %w", err)
	}
	rules, err := egressRules(cfg, sshURL)
	if err != nil {
		return fmt.Errorf("egress: %w", err)
	}
	addr := cfg.Egress.ListenAddr()
	p := &egress.Proxy{Rules: rules, Log: log, OnDenied: func(host string) {
		_ = events.Record(e.db, egress.EventKind, "", egress.DeniedText(host))
	}}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("egress proxy: %w", err)
	}
	addr = ln.Addr().String() // the real port when the config says :0 (tests)
	srv := p.Server(addr)
	s.d.Egress, s.d.EgressAddr = p, addr
	s.web.EgressStats = func() map[string]any {
		return map[string]any{"enabled": true, "allowed": p.Allowed(), "denied": p.DeniedTotal(), "top_denied": p.Top(5)}
	}
	s.loops = append(s.loops, func(ctx context.Context) {
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("egress proxy stopped", "err", err)
			}
		}()
		<-ctx.Done()
	})
	s.closers = append(s.closers, srv.Shutdown)
	log.Info("egress proxy listening", "addr", addr, "rules", len(rules))
	return nil
}

// cmdEgress lists the allowlist in force and checks that each host answers through the proxy: the
// verification step of a deploy (read-only; it changes nothing).
func cmdEgress(args []string, out io.Writer) int {
	if len(args) == 0 || (args[0] != "list" && args[0] != "check") {
		fmt.Fprintln(os.Stderr, "usage: baton egress list | check [--proxy URL] [host...]")
		return 2
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return fail(err)
	}
	sshURL := ""
	if cfg.Egress.ForgejoAllowed() { // only then the rules need the database
		e, err := openEnvNoMigrate()
		if err != nil {
			return fail(err)
		}
		sshURL, err = forgejoSSHURL(e)
		e.close()
		if err != nil {
			return fail(err)
		}
	}
	rules, err := egressRules(cfg, sshURL)
	if err != nil {
		return fail(err)
	}
	addr := cfg.Egress.ListenAddr()
	if args[0] == "list" {
		state := "on"
		if !cfg.EgressOn() {
			state = "off (role " + cfg.Role + ", or [egress] enabled = false)"
		}
		fmt.Fprintf(out, "egress control: %s; proxy %s\n", state, addr)
		for _, r := range rules {
			fmt.Fprintln(out, " ", describeRule(r))
		}
		return 0
	}
	fs := flag.NewFlagSet("egress check", flag.ContinueOnError)
	proxy := fs.String("proxy", "http://"+addr, "proxy URL to test")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if err := egress.ValidProxyURL(*proxy); err != nil {
		return fail(err)
	}
	hosts := fs.Args()
	if len(hosts) == 0 {
		for _, r := range rules {
			if !r.Suffix && !r.Private && (len(r.Ports) == 0 || slices.Contains(r.Ports, 443)) {
				hosts = append(hosts, r.Host)
			}
		}
		hosts = append(hosts, "api.anthropic.com")
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
	}
	pu, _ := url.Parse(*proxy)
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	bad := 0
	for _, h := range hosts {
		resp, err := client.Head("https://" + h + "/")
		if err != nil {
			fmt.Fprintf(out, "FAIL %s: %v\n", h, err)
			bad++
			continue
		}
		_ = resp.Body.Close()
		fmt.Fprintf(out, "ok   %s (HTTP %d)\n", h, resp.StatusCode)
	}
	// a host that is not on the list must be refused
	if resp, err := client.Head("https://example.org/"); err == nil {
		_ = resp.Body.Close()
		fmt.Fprintf(out, "FAIL example.org was reachable through the proxy (HTTP %d): the allowlist is not enforced\n", resp.StatusCode)
		bad++
	} else {
		fmt.Fprintln(out, "ok   example.org is refused")
	}
	if bad > 0 {
		return 1
	}
	return 0
}

func describeRule(r egress.Rule) string {
	h := r.Host
	if r.Suffix {
		h = "*." + h
	}
	ports := "80,443"
	if len(r.Ports) > 0 {
		ps := make([]string, len(r.Ports))
		for i, p := range r.Ports {
			ps[i] = fmt.Sprint(p)
		}
		ports = strings.Join(ps, ",")
	}
	if r.Private {
		return h + " ports " + ports + " (may be a private address)"
	}
	return h + " ports " + ports
}
