// Package egress is the allowlisting HTTP proxy that is the only way out of the network for the
// agents of the server role (T-56). The runner's unit denies every address but loopback
// (IPAddressDeny=any, IPAddressAllow=localhost); an agent reaches the model APIs, package
// registries and the Forgejo host only through this proxy, which checks the host name on every
// CONNECT and plain request, resolves it itself, refuses private, loopback and link-local
// addresses (unless the rule says so) and dials the address it checked. Nothing here talks to a
// vendor; it is a byte pipe with a host filter.
package egress

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// DefaultAllow is the built-in allowlist: the engines' APIs, the package registries and the hosts
// Go modules and release downloads come from. The config's [egress] allow replaces it.
var DefaultAllow = []string{
	// Claude Code (API, OAuth refresh, status), Codex, Gemini
	"*.anthropic.com", "api.openai.com", "auth.openai.com", "chatgpt.com", "*.chatgpt.com", "generativelanguage.googleapis.com",
	// npm, pip and uv
	"registry.npmjs.org", "pypi.org", "files.pythonhosted.org",
	// Go modules and checksums, and the hosts they and release downloads are served from
	"proxy.golang.org", "sum.golang.org", "github.com", "codeload.github.com", "objects.githubusercontent.com",
	// govulncheck's database and Node.js downloads (decision D-12)
	"vuln.go.dev", "nodejs.org",
}

// Rule allows one host (or every subdomain of a suffix) on some ports.
type Rule struct {
	// Host is the lower-case name; with Suffix it is the part after "*.".
	Host   string
	Suffix bool
	// Ports are the allowed ports (nil = 80 and 443).
	Ports []int
	// Private lets the rule reach a private network or tailnet address (only the Forgejo host's), never
	// loopback or link-local.
	Private bool
}

// ParseRule reads "host", "host:port" or "*.suffix" ("*.suffix:port" too).
func ParseRule(s string) (Rule, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || strings.ContainsAny(s, " \t/@?#") {
		return Rule{}, fmt.Errorf("egress rule %q: want host, host:port or *.suffix", s)
	}
	var r Rule
	host := s
	if h, p, err := net.SplitHostPort(s); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Rule{}, fmt.Errorf("egress rule %q: bad port", s)
		}
		host, r.Ports = h, []int{n}
	} else if strings.Count(s, ":") > 0 {
		return Rule{}, fmt.Errorf("egress rule %q: want host, host:port or *.suffix", s)
	}
	if rest, ok := strings.CutPrefix(host, "*."); ok {
		host, r.Suffix = rest, true
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.Contains(host, "*") || !strings.Contains(host, ".") && !r.Suffix && host != "localhost" {
		return Rule{}, fmt.Errorf("egress rule %q: not a host name", s)
	}
	if net.ParseIP(host) != nil {
		return Rule{}, fmt.Errorf("egress rule %q: allow host names, not addresses", s)
	}
	r.Host = host
	return r, nil
}

// Allows reports whether the rule covers host:port.
func (r Rule) Allows(host string, port int) bool {
	if !r.portOK(port) {
		return false
	}
	if r.Suffix {
		return strings.HasSuffix(host, "."+r.Host)
	}
	return host == r.Host
}

func (r Rule) portOK(port int) bool {
	if len(r.Ports) == 0 {
		return port == 443 || port == 80
	}
	for _, p := range r.Ports {
		if p == port {
			return true
		}
	}
	return false
}

// Rules parses a list of entries.
func Rules(entries []string) ([]Rule, error) {
	out := make([]Rule, 0, len(entries))
	for _, e := range entries {
		r, err := ParseRule(e)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// HostRule is the rule for a service URL (an engine endpoint, the Forgejo server): its host on the
// URL's port (default 443 or 80) and, with extra, those ports too. private lets it reach a private
// address.
func HostRule(rawURL string, private bool, extra ...int) (Rule, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return Rule{}, false
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return Rule{}, false
		}
		port = n
	}
	return Rule{Host: strings.ToLower(u.Hostname()), Ports: append([]int{port}, extra...), Private: private}, true
}

var (
	nat64Net  = mustCIDR("64:ff9b::/96")
	sixTo4Net = mustCIDR("2002::/16")
	v4Compat  = mustCIDR("::/96")
	cgnatNet  = mustCIDR("100.64.0.0/10") // the tailnet too
)

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// judged is the address the checks look at: the IPv4 address an IPv6 one stands for (IPv4-mapped,
// NAT64, 6to4, IPv4-compatible), since that is where a translator or tunnel sends the traffic; else ip.
func judged(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	switch {
	case len(ip) != net.IPv6len:
		return ip
	case nat64Net.Contains(ip), v4Compat.Contains(ip):
		return ip[12:16]
	case sixTo4Net.Contains(ip):
		return ip[2:6]
	}
	return ip
}

// publicIP reports whether ip is an ordinary internet address: not loopback, private, link-local,
// carrier-grade NAT, unspecified, multicast or the cloud metadata range.
func publicIP(ip net.IP) bool {
	ip = judged(ip)
	switch {
	case ip.IsLoopback(), ip.IsPrivate(), ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(), ip.IsMulticast(), ip.IsUnspecified(), ip.IsInterfaceLocalMulticast():
		return false
	case cgnatNet.Contains(ip):
		return false
	}
	if v4 := ip.To4(); v4 != nil && (v4[0] == 0 || v4[0] >= 240) {
		return false
	}
	return true
}

// dialable reports whether the proxy may connect to ip: a public address or, for a rule with Private,
// one of a private network or the tailnet. Never loopback, link-local (the metadata service) or
// another special address, whatever the rule says.
func dialable(ip net.IP, private bool) bool {
	if publicIP(ip) {
		return true
	}
	ip = judged(ip)
	return private && (ip.IsPrivate() || cgnatNet.Contains(ip))
}
