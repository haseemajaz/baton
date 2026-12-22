package autopilot

import (
	"path"
	"strings"
)

// DefaultDenyGlobs are the paths whose change always needs the owner: the backlog and the rules the
// agent works under, CI, deploy and hook files, secrets, migrations, dependency manifests and lock
// files. They always apply: a project adds patterns of its own (Project.DenyGlobs) but cannot remove
// these, and the UI offers no way to.
var DefaultDenyGlobs = []string{
	// the backlog and the rules the agent works under
	"BACKLOG.md", "docs/backlog-archive.md", "AGENTS*.md", "CLAUDE*.md", "GEMINI.md", ".claude/", ".codex/", ".gemini/", ".cursor*",
	".aider*", ".windsurf*", ".continue/", ".clinerules*", ".mcp.json", ".baton.toml",
	// CI, deploy and hooks
	".forgejo/", ".github/", ".gitea/", ".gitlab-ci.yml", ".woodpecker*", "Jenkinsfile", "azure-pipelines.yml", "deploy*", ".githooks/",
	"hooks/", ".husky/", ".pre-commit-config.yaml", ".gitleaks*", ".gitmodules", ".gitattributes", "CODEOWNERS",
	// build and check configuration: what the gate runs is decided here
	"Makefile", "GNUmakefile", "*.mk", "justfile", "Taskfile*", "Rakefile", "Procfile", "Dockerfile*", "docker-compose*", "compose*.yml", "compose*.yaml",
	"package.json", "pyproject.toml", "setup.cfg", "setup.py", "pytest.ini", "tox.ini", "noxfile.py", "conftest.py", ".golangci*",
	"eslint.config.*", ".eslintrc*", "vitest.config.*", "vitest.workspace.*", "jest.config.*", "playwright.config.*", "vite.config.*",
	"tsconfig*", ".npmrc", ".yarnrc*", "pip.conf", "bunfig.toml", "go.work", "go.work.sum", "Cargo.toml", "build.gradle*", "pom.xml",
	"Gemfile*", "composer.json", "Pipfile*",
	// secrets and keys
	"*.env*", "*.pem", "*.key", "id_rsa*",
	// migrations, dependency pins and lock files
	"migrations/", "go.mod", "go.sum", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "bun.lockb", "uv.lock",
	"requirements*.txt", "requirements*.in", "constraints*.txt", "*.lock",
}

// IsTestFile reports whether the path is a test file or test fixture of the usual layouts (Go,
// TypeScript, Python): deleting or renaming one is a way to make a failing check pass.
func IsTestFile(p string) bool {
	l := strings.ToLower(strings.Trim(p, "/"))
	segs := strings.Split(l, "/")
	base := segs[len(segs)-1]
	for _, s := range segs[:len(segs)-1] {
		switch s {
		case "test", "tests", "__tests__", "e2e", "testdata", "spec":
			return true
		}
	}
	switch {
	case strings.HasSuffix(base, "_test.go"), strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"), strings.HasSuffix(base, "_test.py"):
		return true
	}
	for _, ext := range []string{".ts", ".tsx", ".js", ".jsx", ".mjs"} {
		if strings.HasSuffix(base, ".test"+ext) || strings.HasSuffix(base, ".spec"+ext) {
			return true
		}
	}
	return false
}

// MatchGlob reports whether the repository-relative path matches pattern, ignoring case:
//   - "dir/" (ends in a slash): the directory at any depth, so ".github/" matches "a/.github/x.yml";
//   - a pattern with another slash: the whole path, "*" within a segment and "**" across segments;
//   - a pattern without a slash: any one segment of the path ("deploy*" matches "deploy/x.sh" and
//     "scripts/deploy.sh").
func MatchGlob(pattern, p string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	p = strings.ToLower(strings.Trim(p, "/"))
	if pattern == "" || p == "" {
		return false
	}
	segs := strings.Split(p, "/")
	if dir, ok := strings.CutSuffix(pattern, "/"); ok {
		if dir == "" {
			return false
		}
		for _, s := range segs[:len(segs)-1] { // a directory: every segment but the file name
			if segMatch(dir, s) {
				return true
			}
		}
		return false
	}
	if !strings.Contains(pattern, "/") {
		for _, s := range segs {
			if segMatch(pattern, s) {
				return true
			}
		}
		return false
	}
	return pathMatch(strings.Split(strings.TrimPrefix(pattern, "/"), "/"), segs)
}

func segMatch(pattern, seg string) bool {
	ok, err := path.Match(pattern, seg)
	return err == nil && ok
}

// pathMatch matches pattern segments against path segments; "**" stands for zero or more segments.
func pathMatch(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			if len(rest) == 0 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if pathMatch(rest, segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 || !segMatch(pat[0], segs[0]) {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// DeniedPaths returns the paths that match any glob, in the order given.
func DeniedPaths(globs, paths []string) []string {
	var out []string
	for _, p := range paths {
		for _, g := range globs {
			if MatchGlob(g, p) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}
