package gitident

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
)

// isolate hides the developer's global and system git config.
func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// repo creates a git repo at dir (made if needed) with the given repo-local
// config.
func repo(t *testing.T, dir string, conf map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for k, v := range conf {
		if out, err := exec.Command("git", "-C", dir, "config", k, v).CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v %s", k, err, out)
		}
	}
	return dir
}

func TestResolve(t *testing.T) {
	def := config.GitCfg{Name: "Baton", Email: "baton@example.invalid"}
	rules := []config.GitNameRule{{Match: "labs", Name: "Labs Team"}, {Match: "labs_2026", Name: "Labs Team"}}
	ruled := config.GitCfg{Name: "Baton", Email: "baton@example.invalid", NameRules: rules}
	acme := config.GitCfg{Name: "Baton", Email: "baton@example.invalid", NameRules: []config.GitNameRule{{Match: "acme", Name: "Acme Team"}}}
	both := map[string]string{"user.name": "Alex", "user.email": "alex@example.invalid"}
	for _, tc := range []struct {
		name    string
		sub     string // repo directory below the temp dir
		conf    map[string]string
		cfg     config.GitCfg
		want    Identity
		wantErr bool
	}{
		{"repo identity wins over the default", "proj", both, def, Identity{"Alex", "alex@example.invalid"}, false},
		{"repo identity without a default", "proj", both, config.GitCfg{}, Identity{"Alex", "alex@example.invalid"}, false},
		{"unset repo uses the default", "proj", nil, def, Identity{"Baton", "baton@example.invalid"}, false},
		{"half a repo identity uses the default", "proj", map[string]string{"user.name": "Alex"}, def, Identity{"Baton", "baton@example.invalid"}, false},
		{"values are trimmed", "proj", nil, config.GitCfg{Name: " Baton ", Email: " b@x.invalid "}, Identity{"Baton", "b@x.invalid"}, false},
		{"a rule forces the name on a repo identity", "Labs/api", both, ruled, Identity{"Labs Team", "alex@example.invalid"}, false},
		{"without the rule the name stays", "Labs/api", both, def, Identity{"Alex", "alex@example.invalid"}, false},
		{"another rule, another name", "Acme/api", both, acme, Identity{"Acme Team", "alex@example.invalid"}, false},
		{"another rule leaves other repos alone", "Labs/api", both, acme, Identity{"Alex", "alex@example.invalid"}, false},
		{"a rule forces the name on the default", "Labs/api", nil, ruled, Identity{"Labs Team", "baton@example.invalid"}, false},
		{"a rule forces the name on a server clone", "labs@api", both, ruled, Identity{"Labs Team", "alex@example.invalid"}, false},
		{"a rule still needs an email", "Labs/api", nil, config.GitCfg{NameRules: rules}, Identity{}, true},
		{"nothing anywhere is an error", "proj", nil, config.GitCfg{}, Identity{}, true},
		{"default without an email is an error", "proj", nil, config.GitCfg{Name: "Baton"}, Identity{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			dir := repo(t, filepath.Join(t.TempDir(), tc.sub), tc.conf)
			got, err := Resolve(context.Background(), tc.cfg, dir)
			if tc.wantErr {
				if !errors.Is(err, ErrNoIdentity) {
					t.Fatalf("err = %v, want ErrNoIdentity", err)
				}
				for _, key := range []string{"user.name", "user.email", "[git] name and email"} {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("error %q does not name %q", err, key)
					}
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestResolveReadError(t *testing.T) {
	isolate(t)
	_, err := Resolve(context.Background(), config.GitCfg{Name: "B", Email: "b@x.invalid"}, filepath.Join(t.TempDir(), "missing"))
	if err == nil || errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v, want a read error", err)
	}
}

func TestResolveWith(t *testing.T) {
	get := func(vals map[string]string) func(context.Context, string, string) (string, error) {
		return func(_ context.Context, _, key string) (string, error) { return vals[key], nil }
	}
	got, err := ResolveWith(context.Background(), config.GitCfg{}, "/x/proj", get(map[string]string{"user.name": "A", "user.email": "a@x.invalid"}))
	if err != nil || got != (Identity{"A", "a@x.invalid"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	failing := func(context.Context, string, string) (string, error) { return "", errors.New("boom") }
	if _, err := ResolveWith(context.Background(), config.GitCfg{Name: "B", Email: "b@x.invalid"}, "/x/proj", failing); err == nil || errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v", err)
	}
}

func TestArgs(t *testing.T) {
	got := strings.Join(Identity{"A B", "a@x.invalid"}.Args(), "|")
	if got != "-c|user.name=A B|-c|user.email=a@x.invalid" {
		t.Fatalf("args = %q", got)
	}
}

func TestMatches(t *testing.T) {
	for p, want := range map[string]bool{
		// Mac layout.
		"/Users/m/code/private/Labs":                   true,
		"/Users/m/code/private/Labs/LabsDashboard":     true,
		"/Users/m/code/private/Labs/api":               true,
		"/Users/m/code/private/Labs_2026/labs_landing": true,
		"/Users/m/code/private/labs_2026/x":            true,
		"/Users/m/code/private/Labs-licensing":         true,
		// Server clones (owner@name).
		"/srv/baton/repos/labs@labs-landing": true,
		"/srv/baton/repos/labs@api":          true,
		"/srv/baton/repos/Labs@api":          true,
		"/srv/baton/repos/Labs-licensing":    true,
		"/srv/baton/repos/labs-landing":      true,
		"/srv/baton/repos/home@labs_tools":   true,
		"/srv/baton/repos/labs":              true,
		// Not Labs.
		"/srv/baton/repos/home@agents":        false,
		"/Users/m/code/private/opsctl":        false,
		"/Users/m/code/private/baton":         false,
		"/srv/x/LabsArchive-notes":            false,
		"/srv/x/Labs2":                        false,
		"/srv/baton/repos/baton@labsish":      false,
		"/Users/m/code/private/notlabs/x":     false,
		"/srv/baton/repos/labs-owner@x/other": false,
		"":                                    false,
		"/":                                   false,
	} {
		if got := Matches("labs", p) || Matches("labs_2026", p); got != want {
			t.Errorf("Matches(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestMatchesOtherNames(t *testing.T) {
	for _, tc := range []struct {
		match, path string
		want        bool
	}{
		{"acme", "/code/Acme/api", true},
		{"ACME", "/srv/baton/repos/acme@api", true},
		{"acme", "/srv/baton/repos/acme-site", true},
		{"acme", "/srv/x/AcmeArchive", false},
		{"acme", "/code/other/api", false},
		{"", "/code/other/api", false},
	} {
		if got := Matches(tc.match, tc.path); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.match, tc.path, got, tc.want)
		}
	}
}

// Without [[git.name_rule]] entries Baton's own commits keep the repo's identity, or [git] name and
// email when the repo has none; no built-in rule renames anybody.
func TestResolveWithoutNameRulesKeepsTheConfiguredIdentity(t *testing.T) {
	get := func(vals map[string]string) func(context.Context, string, string) (string, error) {
		return func(_ context.Context, _, key string) (string, error) { return vals[key], nil }
	}
	cfg := config.GitCfg{Name: "Baton Bot", Email: "bot@example.com"}
	for _, dir := range []string{"/srv/baton/repos/owner/labs", "/Users/x/Labs/app", "/x/labs_2026_claude"} {
		id, err := ResolveWith(context.Background(), cfg, dir, get(nil))
		if err != nil || id.Name != "Baton Bot" || id.Email != "bot@example.com" {
			t.Errorf("%s: %+v, %v", dir, id, err)
		}
		id, err = ResolveWith(context.Background(), cfg, dir, get(map[string]string{"user.name": "Repo Dev", "user.email": "dev@example.com"}))
		if err != nil || id.Name != "Repo Dev" || id.Email != "dev@example.com" {
			t.Errorf("%s with a repo identity: %+v, %v", dir, id, err)
		}
	}
}
