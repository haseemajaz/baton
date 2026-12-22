package sbom

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIntegrity(t *testing.T) {
	tests := []struct {
		in, alg, hex string
		ok           bool
	}{
		{"sha512-AQID", "SHA-512", "010203", true},
		{"sha256-AQID", "SHA-256", "010203", true},
		{"md5-AQID", "", "", false},
		{"sha512-!!!", "", "", false},
		{"nodash", "", "", false},
	}
	for _, tc := range tests {
		alg, h, ok := integrity(tc.in)
		if alg != tc.alg || h != tc.hex || ok != tc.ok {
			t.Errorf("integrity(%q) = %q %q %v", tc.in, alg, h, ok)
		}
	}
}

func TestPURLs(t *testing.T) {
	if got := npmPURL("@scope/pkg", "1.0.0"); got != "pkg:npm/%40scope/pkg@1.0.0" {
		t.Errorf("npm purl %q", got)
	}
	if got := goPURL("github.com/a/b", "v1.2.3+incompatible"); got != "pkg:golang/github.com/a/b@v1.2.3+incompatible" {
		t.Errorf("go purl %q", got)
	}
	if lc := licenseOf("MIT AND BSD-3-Clause"); lc[0].License.Name == "" || lc[0].License.ID != "" {
		t.Errorf("an expression is a name, not an id: %+v", lc)
	}
	if lc := licenseOf(""); lc != nil {
		t.Errorf("no license: %+v", lc)
	}
}

// Generate describes a real binary built from this module: it names the main module's dependencies
// and the web UI's packages, deterministically.
func TestGenerateDescribesABinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "web", "node_modules")); err != nil {
		t.Skip("web/node_modules not installed (make ui)")
	}
	bin := filepath.Join(t.TempDir(), "baton")
	cmd := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/release-tool")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	opt := Options{Binary: bin, Version: "v9.9.9", Lock: filepath.Join(root, "web", "package-lock.json"), Root: root, Now: time.Unix(0, 0)}
	a, err := Generate(opt)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate(opt)
	if err != nil || string(a) != string(b) {
		t.Fatalf("not deterministic: %v", err)
	}
	var doc struct {
		BOMFormat, SpecVersion, SerialNumber string
		Metadata                             struct {
			Component struct{ Name, Version string }
		}
		Components   []struct{ Name, PURL string }
		Dependencies []struct {
			Ref       string
			DependsOn []string
		}
	}
	if err := json.Unmarshal(a, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.BOMFormat != "CycloneDX" || doc.SpecVersion != "1.5" || !strings.HasPrefix(doc.SerialNumber, "urn:uuid:") ||
		doc.Metadata.Component.Name != "baton" || doc.Metadata.Component.Version != "v9.9.9" {
		t.Errorf("header %+v", doc)
	}
	purls := map[string]bool{}
	for _, c := range doc.Components {
		purls[strings.SplitN(c.PURL, "@", 2)[0]] = true
	}
	for _, want := range []string{"pkg:golang/github.com/BurntSushi/toml", "pkg:npm/react", "pkg:golang/std"} {
		if !purls[want] {
			t.Errorf("components lack %s", want)
		}
	}
	if len(doc.Dependencies) != 1 || len(doc.Dependencies[0].DependsOn) != len(doc.Components) {
		t.Errorf("dependencies %+v", doc.Dependencies)
	}
}
