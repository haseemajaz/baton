package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWebLintTooling guards the UI's eslint setup: the quality gate runs
// node_modules/.bin/eslint in web/ and skips it when eslint is not declared.
func TestWebLintTooling(t *testing.T) {
	webDir := filepath.Join("..", "..", "web")
	b, err := os.ReadFile(filepath.Join(webDir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Scripts         map[string]string `json:"scripts"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		t.Fatal(err)
	}
	for _, dep := range []string{"eslint", "@eslint/js", "typescript-eslint", "eslint-plugin-react-hooks", "globals"} {
		t.Run("devDependency "+dep, func(t *testing.T) {
			if pkg.DevDependencies[dep] == "" {
				t.Errorf("web/package.json devDependencies lacks %s", dep)
			}
		})
	}
	tests := []struct {
		name string
		ok   bool
	}{
		{"lint script", pkg.Scripts["lint"] == "eslint ."},
		// typescript@7 has no JS API; typescript-eslint imports "typescript", so that name
		// must be the TS 6 API package while TS 7 (alias) provides tsc.
		{"typescript aliased to the TS 6 API", strings.HasPrefix(pkg.DevDependencies["typescript"], "npm:@typescript/typescript6@")},
		{"tsc from TypeScript 7", strings.HasPrefix(pkg.DevDependencies["@typescript/native"], "npm:typescript@^7")},
		{"eslint.config.js", fileExists(filepath.Join(webDir, "eslint.config.js"))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ok {
				t.Errorf("missing %s in web/", tc.name)
			}
		})
	}
}

// TestWebTypecheckTooling guards the tsc check of the quality gate: it runs
// node_modules/.bin/tsc in web/ and skips it when that binary is missing, so
// the lockfile must install tsc from the TypeScript 7 alias and the typecheck
// script must call it.
func TestWebTypecheckTooling(t *testing.T) {
	webDir := filepath.Join("..", "..", "web")
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	var lock struct {
		Packages map[string]struct {
			Version string            `json:"version"`
			Bin     map[string]string `json:"bin"`
		} `json:"packages"`
	}
	for name, v := range map[string]any{"package.json": &pkg, "package-lock.json": &lock} {
		b, err := os.ReadFile(filepath.Join(webDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	native := lock.Packages["node_modules/@typescript/native"]
	tests := []struct {
		name string
		ok   bool
	}{
		{"typecheck script runs tsc", pkg.Scripts["typecheck"] == "tsc --noEmit"},
		{"build typechecks first", strings.HasPrefix(pkg.Scripts["build"], "tsc --noEmit && ")},
		{"lockfile installs @typescript/native", strings.HasPrefix(native.Version, "7.")},
		{"@typescript/native provides the tsc binary", native.Bin["tsc"] != ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ok {
				t.Errorf("web/ tooling: %s fails", tc.name)
			}
		})
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
