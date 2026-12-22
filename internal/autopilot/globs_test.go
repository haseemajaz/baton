package autopilot

import (
	"slices"
	"testing"
)

func TestMatchGlob(t *testing.T) {
	tests := []struct {
		pattern, path string
		want          bool
	}{
		// directories (trailing slash): at any depth, never the file of the same name
		{".github/", ".github/workflows/ci.yml", true},
		{".github/", "sub/.github/x.yml", true},
		{".github/", ".github", false},
		{"migrations/", "internal/state/migrations/00001.sql", true},
		{"migrations/", "migrations.go", false},
		{".forgejo/", ".forgejo/workflows/a.yml", true},
		// no slash: any one segment
		{"deploy*", "deploy.sh", true},
		{"deploy*", "scripts/deploy-prod.sh", true},
		{"deploy*", "deploy/x.sh", true},
		{"deploy*", "undeploy.sh", false},
		{"Dockerfile*", "Dockerfile", true},
		{"Dockerfile*", "build/Dockerfile.prod", true},
		{"*.env*", ".env", true},
		{"*.env*", "config/app.env.local", true},
		{"*.env*", "env.go", false},
		{"*.pem", "certs/server.PEM", true},
		{"Makefile", "Makefile", true},
		{"Makefile", "sub/Makefile", true},
		{"AGENTS.md", "AGENTS.md", true},
		{"AGENTS.md", "docs/AGENTS.md", true},
		// with a slash: the whole path, ** across segments
		{"docs/*.md", "docs/a.md", true},
		{"docs/*.md", "docs/sub/a.md", false},
		{"docs/**", "docs/sub/a.md", true},
		{"**/secrets/*", "a/b/secrets/x", true},
		{"**/secrets/*", "secrets/x", true},
		{"src/**/gen.go", "src/a/b/gen.go", true},
		{"src/**/gen.go", "src/gen.go", true},
		{"src/**/gen.go", "lib/gen.go", false},
		// case-insensitive; empty never matches
		{"dockerfile*", "DOCKERFILE", true},
		{"", "x", false},
		{"x", "", false},
		{"/", "x", false},
	}
	for _, tt := range tests {
		if got := MatchGlob(tt.pattern, tt.path); got != tt.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
		}
	}
}

func TestDefaultDenyGlobsCoverTheRiskyFiles(t *testing.T) {
	denied := []string{".forgejo/workflows/ci.yml", ".github/workflows/x.yml", "deploy.sh", "scripts/deploy/up.sh", "Dockerfile",
		"docker-compose.yml", ".env", "prod.env", "server.pem", "tls.key", "id_rsa", "internal/state/migrations/00024_x.sql",
		"Makefile", "AGENTS.md", "CLAUDE.md", ".claude/settings.json", ".pre-commit-config.yaml", ".gitleaks.toml", "sub/.forgejo/a.yml",
		// the production audit's list
		"BACKLOG.md", "docs/backlog-archive.md", "sub/BACKLOG.md", ".githooks/pre-commit", "hooks/pre-push", ".husky/pre-commit",
		"go.mod", "go.sum", "package-lock.json", "web/package-lock.json", "uv.lock", "requirements.txt", "requirements-dev.txt",
		"Cargo.lock", "yarn.lock", "pnpm-lock.yaml", "db/migrations/1.sql"}
	for _, p := range denied {
		if got := DeniedPaths(DefaultDenyGlobs, []string{p}); len(got) != 1 {
			t.Errorf("default globs let %s through", p)
		}
	}
	allowed := []string{"main.go", "internal/web/api.go", "web/src/App.tsx", "README.md", "docs/guide.md", "docs/other.md", "internal/dispatch/dispatch_test.go"}
	if got := DeniedPaths(DefaultDenyGlobs, allowed); len(got) != 0 {
		t.Errorf("default globs deny ordinary files: %v", got)
	}
}

func TestDeniedPathsKeepsOrderAndMatchesEitherSide(t *testing.T) {
	got := DeniedPaths([]string{"*.key", "secret/"}, []string{"a.go", "b.key", "secret/c.txt", "d.go"})
	if !slices.Equal(got, []string{"b.key", "secret/c.txt"}) {
		t.Fatalf("denied = %v", got)
	}
}

func TestIsTestFile(t *testing.T) {
	yes := []string{"a_test.go", "internal/x/y_test.go", "web/src/App.test.tsx", "web/tests/a.spec.ts", "tests/test_x.py", "pkg/x_test.py",
		"test/helper.go", "src/__tests__/a.js", "e2e/login.ts", "internal/x/testdata/a.json", "A_TEST.GO"}
	no := []string{"a.go", "internal/testing.go", "contest.go", "web/src/latest.ts", "docs/spec.md", "src/inspect.py"}
	for _, p := range yes {
		if !IsTestFile(p) {
			t.Errorf("%s is a test file", p)
		}
	}
	for _, p := range no {
		if IsTestFile(p) {
			t.Errorf("%s is no test file", p)
		}
	}
}
