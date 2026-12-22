package denyscan

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Šedivý", "sedivy"},
		{"s\u030Cedivy", "sedivy"}, // decomposed
		{"Řeřicha", "rericha"},
		{"Foo-Bar  baz", "foo_bar_baz"},
		{"__a.b/c__", "a_b_c"},
		{"AB_CD_X509", "ab_cd_x509"},
		{"Straße", "strasse"},
		{"", ""},
		{"---", ""},
		{"ŠŤASTNÝ KŮŇ", "stastny_kun"},
	}
	for _, tc := range tests {
		if got := Normalize(tc.in); got != tc.want {
			t.Errorf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func mustTerms(t *testing.T, s string) *Denylist {
	t.Helper()
	d, err := ParseTerms(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func scanText(d *Denylist, a *Allowlist, path, text string) (hits, allowed []Hit) {
	ScanText(d, a, path, 1, text, func(h Hit) {
		if h.Reason != "" {
			allowed = append(allowed, h)
		} else {
			hits = append(hits, h)
		}
	})
	return
}

func TestFind(t *testing.T) {
	d := mustTerms(t, "sedivy\nyonder\nfoo bar\nqrx # a host\n")
	tests := []struct {
		name, text string
		want       []string
	}{
		{"plain", "by Pat Šedivý", []string{"sedivy"}},
		{"case and accents", "SEDIVY", []string{"sedivy"}},
		{"inside a word", "the macYonderThing", []string{"yonder"}},
		{"separators", "Foo-Bar and foo.bar", []string{"foo_bar", "foo_bar"}},
		{"glued words do not join", "foobar", nil},
		{"two terms", "yonder on qrx", []string{"qrx", "yonder"}},
		{"nothing", "a perfectly generic line", nil},
		{"too short window", "no", nil},
		{"mail", "someone@sedivy.eu", []string{"sedivy"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits, _ := scanText(d, nil, "f.txt", tc.text)
			var got []string
			for _, h := range hits {
				got = append(got, h.Term)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("hits %v, want %v", got, tc.want)
			}
			sort.Strings(got)
			want := append([]string(nil), tc.want...)
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("hits %v, want %v", got, want)
			}
		})
	}
}

func TestParseTermsErrors(t *testing.T) {
	for _, bad := range []string{"ab", "---", "x"} {
		if _, err := ParseTerms(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseTerms(%q): want an error", bad)
		}
	}
}

// A list that is a CI secret must not come back through an error message or a report.
func TestParseErrorsDoNotQuoteTerms(t *testing.T) {
	_, err := ParseTerms(strings.NewReader("no\nfine-term\n"))
	if err == nil || strings.Contains(err.Error(), "no\"") || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("error = %v", err)
	}
	_, err = ParseAllowlist(strings.NewReader("secretword | word:othername | because"))
	if err == nil || strings.Contains(err.Error(), "othername") || strings.Contains(err.Error(), "secretword") {
		t.Errorf("allowlist error quotes a word: %v", err)
	}
}

func TestRedactedScanNamesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("ok\nthe secretword here\nsee /Users"+"/jane/code\nsecretword again\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.md"), []byte("my embertoken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := mustTerms(t, "secretword\nember\n")
	a, err := ParseAllowlist(strings.NewReader("ember | word:embertoken | reviewed"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := ScanDir(dir, d, a, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 3 || len(res.Allowed) != 1 {
		t.Fatalf("hits %v allowed %v", res.Hits, res.Allowed)
	}
	ids := map[string]bool{}
	for _, h := range append(append([]Hit(nil), res.Hits...), res.Allowed...) {
		s := h.String()
		for _, leak := range []string{"secretword", "jane", "embertoken", "reviewed"} {
			if strings.Contains(s, leak) {
				t.Errorf("redacted hit %q leaks %q", s, leak)
			}
		}
		if h.Line == 0 || h.Path == "" {
			t.Errorf("hit without a place: %+v", h)
		}
		ids[h.Term] = true
	}
	// Two hits of the same term carry the same short id, so a log can be matched against the list.
	if res.Hits[0].Term != res.Hits[1].Term && res.Hits[0].Line == 2 && res.Hits[1].Line == 4 {
		t.Errorf("one term, two ids: %v", res.Hits)
	}
	if !strings.HasPrefix(res.Hits[0].Term, "#") {
		t.Errorf("term %q is not a hash id", res.Hits[0].Term)
	}
}

func TestAllowlist(t *testing.T) {
	d := mustTerms(t, "ember\ncourier\n")
	a, err := ParseAllowlist(strings.NewReader(`
# comment
ember | word:Emberline | a chart component
courier | path:web/package-lock.json | npm packages with that name
`))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, text string
		hits, allowed    int
	}{
		{"word allowed", "x.tsx", "import { Emberline } from './s'", 0, 1},
		{"another word with the term", "x.tsx", "the emberly thing", 1, 0},
		{"path allowed", "web/package-lock.json", `"courier-parser": "^0.25"`, 0, 1},
		{"path not allowed elsewhere", "docs/a.md", "ask courier", 1, 0},
		{"two forms in one line", "x.tsx", "Emberline and ember", 1, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits, allowed := scanText(d, a, tc.path, tc.text)
			if nh, na := len(hits), len(allowed); nh != tc.hits || na != tc.allowed {
				t.Errorf("hits %v allowed %v, want %d and %d", hits, allowed, tc.hits, tc.allowed)
			}
		})
	}
}

func TestParseAllowlistErrors(t *testing.T) {
	for _, bad := range []string{
		"ember | word:emberline",      // no reason
		"ember | emberline | reason",  // no scope kind
		"ember | word:other | reason", // word lacks the term
		"ab | word:abc | reason",      // term too short
		"ember | path: | reason",      // empty glob
		"ember | word:emberline |   ", // blank reason
	} {
		if _, err := ParseAllowlist(strings.NewReader(bad)); err == nil {
			t.Errorf("ParseAllowlist(%q): want an error", bad)
		}
	}
}

func TestGlob(t *testing.T) {
	tests := []struct {
		glob, path string
		want       bool
	}{
		{"a/*.md", "a/x.md", true},
		{"a/*.md", "a/b/x.md", false},
		{"a/**", "a/b/c.md", true},
		{"**/x.md", "a/b/x.md", true},
		{"LICENSE", "LICENSE", true},
		{"LICENSE", "docs/LICENSE", false},
		{"a?.md", "ab.md", true},
		{"a.md", "axmd", false},
	}
	for _, tc := range tests {
		re, err := globRegexp(tc.glob)
		if err != nil || re.MatchString(tc.path) != tc.want {
			t.Errorf("glob %q on %q: got %v, want %v (%v)", tc.glob, tc.path, !tc.want, tc.want, err)
		}
	}
}

func TestPersonalPaths(t *testing.T) {
	d := mustTerms(t, "sedivy\n")
	tests := []struct {
		text string
		want int
	}{
		{"/Users" + "/jane/code", 1},
		{"/Users/x/code and /Users/m/y", 0},
		{"/Users/<you>/code", 0},
		{"~/Users", 0},
		{`strings.Contains(p, "/Users/")`, 0},
		{"/Users/you/.config and /Users/Someone/z", 0},
		{"/Users" + "/jane/a and /Users" + "/bob2/b", 2},
	}
	for _, tc := range tests {
		hits, _ := scanText(d, nil, "f", tc.text)
		if len(hits) != tc.want {
			t.Errorf("%q: %d hits (%v), want %d", tc.text, len(hits), hits, tc.want)
		}
	}
}

func TestIntegrityHashesAreSkipped(t *testing.T) {
	// A random npm integrity string would hit a short term by chance.
	d := mustTerms(t, "qrx\n")
	hits, _ := scanText(d, nil, "package-lock.json", `"integrity": "sha512-AbcQRXdefghijklmnopqrstuv0123456789+/ABCDEFG==",`)
	if len(hits) != 0 {
		t.Errorf("integrity hash hit: %v", hits)
	}
	hits, _ = scanText(d, nil, "a.md", "the qrx box")
	if len(hits) != 1 {
		t.Errorf("plain text must still hit: %v", hits)
	}
}

func TestScanDir(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "clean\nand a Šedivý line\n")
	write("docs/yonder_notes.md", "clean body\n")
	write("img/pic.png", "\x00\x01 sedivy inside a binary")
	write(".git/config", "sedivy in git is not scanned")
	write("web/node_modules/x/index.js", "sedivy")
	write("LICENSE", "Copyright Pat Šedivý\n")
	write("big.txt", strings.Repeat("a", 200000)+" yonder\n")
	d := mustTerms(t, "sedivy\nyonder\n")
	a, err := ParseAllowlist(strings.NewReader("sedivy | path:LICENSE | the copyright holder"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := ScanDir(root, d, a, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range res.Hits {
		got = append(got, h.String())
	}
	want := []string{"README.md:2: sedivy", "big.txt:1: yonder", "docs/yonder_notes.md: yonder"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("hits %q, want %q", got, want)
	}
	if len(res.Allowed) != 1 || res.Allowed[0].Path != "LICENSE" || !strings.Contains(res.Allowed[0].String(), "copyright holder") {
		t.Errorf("allowed %v", res.Allowed)
	}
	if res.Binary != 1 {
		t.Errorf("binary files = %d, want 1", res.Binary)
	}
}

func TestProjectTerms(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"Alpha_Tool", "alpha_tool-backup-2026-12-09-original", "docs", "baton-tools", "ab", "Beta.baseline-2026-11-09", "Data_Backups", ".hidden"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	skip, err := ParseSkipList(strings.NewReader("docs\nbaton* # the product\n"))
	if err != nil {
		t.Fatal(err)
	}
	reg := []byte(`[{"Name":"Group_X/App-One","Path":"/p"},{"Name":"baton","Path":"/q"},{"Name":"Alpha_Tool"}]`)
	got, err := ProjectTerms(reg, []string{dir}, skip)
	if err != nil {
		t.Fatal(err)
	}
	want := "alpha_tool,app_one,beta,data_backups,group_x"
	if strings.Join(got, ",") != want {
		t.Errorf("terms %v, want %s", got, want)
	}
	if _, err := ProjectTerms([]byte("{"), nil, nil); err == nil {
		t.Error("bad registry JSON: want an error")
	}
}
