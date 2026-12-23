package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseRule(t *testing.T) {
	cases := []struct {
		in      string
		want    Rule
		wantErr bool
	}{
		{in: "Registry.NPMjs.org", want: Rule{Host: "registry.npmjs.org"}},
		{in: "github.com:22", want: Rule{Host: "github.com", Ports: []int{22}}},
		{in: "*.anthropic.com", want: Rule{Host: "anthropic.com", Suffix: true}},
		{in: "forge.example.:3000", want: Rule{Host: "forge.example", Ports: []int{3000}}},
		{in: "", wantErr: true},
		{in: "10.0.0.1", wantErr: true},
		{in: "https://pypi.org", wantErr: true},
		{in: "a.b/c", wantErr: true},
		{in: "host:99999", wantErr: true},
		{in: "host:abc", wantErr: true},
		{in: "foo*.example.com", wantErr: true},
		{in: "nodots", wantErr: true},
		{in: "::1", wantErr: true},
	}
	for _, c := range cases {
		got, err := ParseRule(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseRule(%q) err = %v, wantErr %v", c.in, err, c.wantErr)
			continue
		}
		if err == nil && (got.Host != c.want.Host || got.Suffix != c.want.Suffix || fmt.Sprint(got.Ports) != fmt.Sprint(c.want.Ports)) {
			t.Errorf("ParseRule(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestRuleAllows(t *testing.T) {
	std, _ := ParseRule("pypi.org")
	suf, _ := ParseRule("*.anthropic.com")
	port, _ := ParseRule("git.example.com:2222")
	cases := []struct {
		r    Rule
		host string
		port int
		want bool
	}{
		{std, "pypi.org", 443, true},
		{std, "pypi.org", 80, true},
		{std, "pypi.org", 22, false},
		{std, "evilpypi.org", 443, false},
		{std, "files.pypi.org", 443, false},
		{suf, "api.anthropic.com", 443, true},
		{suf, "anthropic.com", 443, false},
		{suf, "xanthropic.com", 443, false},
		{port, "git.example.com", 2222, true},
		{port, "git.example.com", 443, false},
	}
	for _, c := range cases {
		if got := c.r.Allows(c.host, c.port); got != c.want {
			t.Errorf("%+v Allows(%s, %d) = %v", c.r, c.host, c.port, got)
		}
	}
}

func TestPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700::1111": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "100.127.255.255": false, "100.128.0.1": true,
		"fd7a:115c:a1e0::1": false, "fe80::1": false, "0.0.0.0": false, "224.0.0.1": false, "::ffff:10.0.0.1": false,
		// NAT64, 6to4 and IPv4-compatible: judged by the IPv4 address inside
		"64:ff9b::a9fe:a9fe": false, "64:ff9b::10.0.0.1": false, "64:ff9b::127.0.0.1": false, "64:ff9b::8.8.8.8": true,
		"2002:a00:1::1": false, "2002:7f00:1::": false, "2002:6440:1::": false, "2002:808:808::1": true,
		"::10.0.0.1": false, "::169.254.169.254": false, "::8.8.8.8": true, "::": false,
	} {
		if got := publicIP(net.ParseIP(ip)); got != want {
			t.Errorf("publicIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

// fixture: an https server standing in for example.com, a proxy whose dial goes to it.
type fixture struct {
	t      *testing.T
	target *httptest.Server
	proxy  *Proxy
	front  *httptest.Server
	port   int
	dialed []string
}

func newFixture(t *testing.T, rules ...string) *fixture {
	t.Helper()
	f := &fixture{t: t}
	f.target = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello from "+r.Host) }))
	t.Cleanup(f.target.Close)
	_, ps, _ := net.SplitHostPort(f.target.Listener.Addr().String())
	_, _ = fmt.Sscan(ps, &f.port)
	rs, err := Rules(rules)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rs {
		rs[i].Private = true // the test host resolves to a private address; Dial goes to the test server
	}
	f.proxy = &Proxy{Rules: rs, Resolve: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.5")}, nil },
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			f.dialed = append(f.dialed, addr)
			return (&net.Dialer{}).DialContext(ctx, network, f.target.Listener.Addr().String())
		}}
	f.front = httptest.NewServer(f.proxy)
	t.Cleanup(f.front.Close)
	return f
}

func (f *fixture) client(proxyURL string) *http.Client {
	pu, _ := url.Parse(proxyURL)
	pool := x509.NewCertPool()
	pool.AddCert(f.target.Certificate())
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool}}}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestConnectAllowedHostThroughTunnel(t *testing.T) {
	f := newFixture(t)
	f.proxy.Rules, _ = Rules([]string{fmt.Sprintf("example.com:%d", f.port)})
	f.proxy.Rules[0].Private = true
	c := f.client(f.front.URL)
	code, body := get(t, c, fmt.Sprintf("https://example.com:%d/x", f.port))
	if code != 200 || !strings.Contains(body, "hello from example.com") {
		t.Fatalf("allowed: %d %q", code, body)
	}
	if f.proxy.Allowed() != 1 || f.proxy.DeniedTotal() != 0 {
		t.Fatalf("allowed %d denied %d", f.proxy.Allowed(), f.proxy.DeniedTotal())
	}
}

func TestDeniedHostsAreCountedAndReportedOncePerHour(t *testing.T) {
	f := newFixture(t, "pypi.org")
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	f.proxy.Now = func() time.Time { return now }
	var reported []string
	f.proxy.OnDenied = func(h string) { reported = append(reported, h) }
	c := f.client(f.front.URL)
	for _, u := range []string{"https://evil.example.org/secret?token=abc", "https://evil.example.org/", "https://93.184.216.34/", "https://pypi.org:22/"} {
		if code, body := get(t, c, u); code == 200 {
			t.Fatalf("%s allowed: %s", u, body)
		}
	}
	d := f.proxy.Denied()
	if d["evil.example.org"] != 2 || d["93.184.216.34"] != 1 || d["pypi.org"] != 1 {
		t.Fatalf("denied = %v", d)
	}
	if len(reported) != 3 {
		t.Fatalf("one event per host per hour: %v", reported)
	}
	now = now.Add(61 * time.Minute)
	get(t, c, "https://evil.example.org/")
	if len(reported) != 4 {
		t.Fatalf("an hour later it is reported again: %v", reported)
	}
	if len(f.dialed) != 0 {
		t.Fatalf("a denied request dialled out: %v", f.dialed)
	}
	for _, h := range reported {
		if strings.Contains(h, "/") || strings.Contains(h, "token") {
			t.Fatalf("a report carries more than the host: %q", h)
		}
	}
	if top := f.proxy.Top(1); len(top) != 1 || top[0] != "evil.example.org x3" {
		t.Fatalf("top = %v", top)
	}
}

// An allowed name that resolves to a private address is refused unless its rule says private.
func TestPrivateResolutionRefused(t *testing.T) {
	f := newFixture(t, "good.example.com")
	f.proxy.Rules[0].Private = false
	c := f.client(f.front.URL)
	code, body := get(t, c, "https://good.example.com/")
	if code == 200 {
		t.Fatalf("a private address was reached: %s", body)
	}
	if len(f.dialed) != 0 {
		t.Fatalf("dialled %v", f.dialed)
	}
	f.proxy.Resolve = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("100.100.1.1")}, nil
	}
	if code, _ := get(t, c, "https://good.example.com/"); code == 200 || len(f.dialed) != 0 {
		t.Fatalf("metadata or tailnet address reached: %d %v", code, f.dialed)
	}
}

func TestWebGrantAllowsPublicHostsOnlyForThatRun(t *testing.T) {
	f := newFixture(t, "pypi.org")
	f.proxy.Resolve = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.34")}, nil }
	addr := strings.TrimPrefix(f.front.URL, "http://")
	plain, rel0 := f.proxy.Grant(addr, false)
	defer rel0()
	if strings.Contains(plain, "@") {
		t.Fatalf("a plain run gets no credentials: %s", plain)
	}
	web, release := f.proxy.Grant(addr, true)
	if !strings.Contains(web, "run:") {
		t.Fatalf("web grant url = %s", web)
	}
	c := f.client(web)
	if code, body := get(t, c, "https://docs.example.com/"); code != 200 {
		t.Fatalf("web run: %d %s", code, body)
	}
	// the plain run, and a wrong token, are refused
	if code, _ := get(t, f.client(plain), "https://docs.example.com/"); code == 200 {
		t.Fatal("the plain run reached an unlisted host")
	}
	bad := strings.Replace(web, "run:", "run:x", 1)
	if code, body := get(t, f.client(bad), "https://docs.example.com/"); code == 200 || !strings.Contains(body, "407") && !strings.Contains(body, "Proxy Authentication") {
		t.Fatalf("a wrong token: %d %s", code, body)
	}
	// web access never reaches a private address, nor a port outside 80 and 443
	f.proxy.Resolve = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.5")}, nil }
	if code, _ := get(t, c, "https://internal.example.com/"); code == 200 {
		t.Fatal("web access reached a private address")
	}
	if code, _ := get(t, c, "https://docs.example.com:8443/"); code == 200 {
		t.Fatal("web access reached port 8443")
	}
	release()
	f.proxy.Resolve = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.34")}, nil }
	if code, _ := get(t, f.client(web), "https://docs.example.com/"); code == 200 {
		t.Fatal("a released grant still works")
	}
}

func TestPlainHTTPForwardIsFiltered(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "plain "+r.Host+" auth="+r.Header.Get("Proxy-Authorization"))
	}))
	defer up.Close()
	_, ps, _ := net.SplitHostPort(up.Listener.Addr().String())
	var port int
	_, _ = fmt.Sscan(ps, &port)
	rs, _ := Rules([]string{fmt.Sprintf("mirror.example.com:%d", port)})
	rs[0].Private = true
	p := &Proxy{Rules: rs, Resolve: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.5")}, nil },
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
		}}
	front := httptest.NewServer(p)
	defer front.Close()
	pu, _ := url.Parse(front.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	code, body := get(t, c, fmt.Sprintf("http://mirror.example.com:%d/pkg", port))
	if code != 200 || !strings.Contains(body, "plain mirror.example.com") || strings.Contains(body, "auth=B") {
		t.Fatalf("forward: %d %q", code, body)
	}
	if code, _ := get(t, c, "http://other.example.com/"); code != http.StatusForbidden {
		t.Fatalf("unlisted plain host: %d", code)
	}
	// not a proxy request
	resp, err := http.Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("direct request: %d", resp.StatusCode)
	}
}

func TestHostRuleAndProxyEnv(t *testing.T) {
	r, ok := HostRule("https://forge.example.com:3443/x", true, 22)
	if !ok || r.Host != "forge.example.com" || fmt.Sprint(r.Ports) != "[3443 22]" || !r.Private {
		t.Fatalf("%+v %v", r, ok)
	}
	if _, ok := HostRule("http://10.0.0.1:3000", true); ok {
		t.Fatal("an address is not a host rule")
	}
	if r, _ := HostRule("http://forge.example.com", false); fmt.Sprint(r.Ports) != "[80]" {
		t.Fatalf("%+v", r)
	}
	env := strings.Join(ProxyEnv("http://127.0.0.1:7422"), " ")
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:7422", "http_proxy=", "NO_PROXY=localhost,127.0.0.1,::1"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s: %s", want, env)
		}
	}
	for raw, ok := range map[string]bool{
		"http://127.0.0.1:7422": true, "http://run:abc@127.0.0.1:7422": true, "http://[::1]:7422": true,
		"http://10.0.0.1:7422": false, "https://127.0.0.1:7422": false, "http://example.com:7422": false,
		"http://127.0.0.1": false, "http://127.0.0.1:7422/x": false, "": false,
	} {
		if err := ValidProxyURL(raw); (err == nil) != ok {
			t.Errorf("ValidProxyURL(%q) = %v", raw, err)
		}
	}
}

func TestDefaultAllowParses(t *testing.T) {
	rs, err := Rules(DefaultAllow)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "proxy.golang.org", "sum.golang.org", "github.com", "codeload.github.com", "objects.githubusercontent.com", "vuln.go.dev", "nodejs.org", "api.anthropic.com"} {
		ok := false
		for _, r := range rs {
			ok = ok || r.Allows(want, 443)
		}
		if !ok {
			t.Errorf("the default allowlist lacks %s", want)
		}
	}
	// Anyone can upload there, so an agent could send data out (T-106 fetches modules another way).
	for _, r := range rs {
		if r.Allows("storage.googleapis.com", 443) {
			t.Error("the default allowlist has storage.googleapis.com")
		}
	}
}

// T-64: a rule with Private reaches a private network or the tailnet, never loopback or link-local.
func TestDialablePrivate(t *testing.T) {
	for ip, want := range map[string]bool{
		"10.0.0.5": true, "100.64.0.1": true, "fd7a:115c:a1e0::1": true, "8.8.8.8": true, "64:ff9b::10.0.0.1": true,
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "::": false, "169.254.169.254": false, "fe80::1": false, "224.0.0.1": false,
		"::ffff:127.0.0.1": false, "64:ff9b::7f00:1": false, "2002:a9fe:a9fe::": false, "::127.0.0.1": false,
	} {
		if got := dialable(net.ParseIP(ip), true); got != want {
			t.Errorf("dialable(%s, private) = %v, want %v", ip, got, want)
		}
	}
	p := &Proxy{Resolve: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil },
		Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("dialled loopback")
			return nil, io.EOF
		}}
	if _, err := p.dialChecked(context.Background(), "git.example.com", 443, true); err == nil {
		t.Fatal("a private rule reached loopback")
	}
}
