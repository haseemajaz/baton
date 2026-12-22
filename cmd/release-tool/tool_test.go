package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func call(args ...string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = run(args, &o, &e)
	return code, o.String(), e.String()
}

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDispatch(t *testing.T) {
	tests := []struct {
		args   []string
		code   int
		outHas string
		errHas string
	}{
		{nil, 0, "usage: release-tool", ""},
		{[]string{"help"}, 0, "denyscan", ""},
		{[]string{"nope"}, 2, "", "unknown command"},
		{[]string{"denyscan"}, 2, "", "usage"},
		{[]string{"denyscan", "-denylist", "/nonexistent", t.TempDir()}, 2, "", "no such file"},
		{[]string{"sbom"}, 2, "", "usage"},
	}
	for _, tc := range tests {
		code, out, errOut := call(tc.args...)
		if code != tc.code || !strings.Contains(out, tc.outHas) || !strings.Contains(errOut, tc.errHas) {
			t.Errorf("%v: code %d out %q err %q", tc.args, code, out, errOut)
		}
	}
}

func TestDenyscanPlainEnvAndRedact(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	write(t, tree, "a.md", "clean\nsecretword here\n")
	write(t, tree, "b/ok.txt", "nothing\n")
	write(t, tree, "c.md", "an allowedword here\n")
	deny := write(t, dir, "deny.txt", "secretword\nallowed\n")

	code, out, _ := call("denyscan", "-denylist", deny, tree)
	if code != 1 || !strings.Contains(out, "a.md:2: secretword") || strings.Contains(out, "ok.txt") {
		t.Errorf("plain: code %d\n%s", code, out)
	}
	t.Setenv("TEST_DENYLIST", "secretword\nallowed\n")
	t.Setenv("TEST_ALLOWLIST", "allowed | path:c.md | the reason text\n")
	code, out, _ = call("denyscan", "-env", "TEST_DENYLIST", "-allow-env", "TEST_ALLOWLIST", tree)
	if code != 1 || !strings.Contains(out, "a.md:2") || strings.Contains(out, "c.md:") && !strings.Contains(out, "allowed:") {
		t.Errorf("env: code %d\n%s", code, out)
	}
	// -redact: the same finding, but nothing of the lists in the output (a public CI log).
	code, out, e := call("denyscan", "-redact", "-env", "TEST_DENYLIST", "-allow-env", "TEST_ALLOWLIST", tree)
	if code != 1 || !strings.Contains(out, "a.md:2: #") || !strings.Contains(out, "1 hits") {
		t.Errorf("redact: code %d\n%s", code, out)
	}
	for _, leak := range []string{"secretword", "allowedword", "the reason text", "c.md:"} {
		if strings.Contains(out+e, leak) {
			t.Errorf("redacted output leaks %q:\n%s%s", leak, out, e)
		}
	}
	// A clean tree passes; an empty denylist is refused (it would pass everything).
	clean := filepath.Join(dir, "clean")
	write(t, clean, "x.md", "fine\n")
	if code, _, _ := call("denyscan", "-denylist", deny, clean); code != 0 {
		t.Error("clean tree failed")
	}
	if code, _, e := call("denyscan", clean); code != 2 || !strings.Contains(e, "denylist is empty") {
		t.Errorf("empty denylist: %d %s", code, e)
	}
	// A secret that is not set is refused with a message that does not guess; the hashed list flags are gone.
	if code, _, _ := call("denyscan", "-hashed", deny, clean); code != 2 {
		t.Error("-hashed still exists")
	}
	if code, _, _ := call("denylist-hash"); code != 2 {
		t.Error("denylist-hash still exists")
	}
}

func TestProjectTermsCommand(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(filepath.Join(root, "My_App"), 0o755); err != nil {
		t.Fatal(err)
	}
	reg := write(t, dir, "reg.json", `[{"Name":"grp/Tool-X"}]`)
	skip := write(t, dir, "skip.txt", "my_app # a word\n")
	code, out, e := call("project-terms", "-registry", reg, "-dir", root, "-dir", filepath.Join(dir, "missing"), "-skip", skip)
	if code != 0 || out != "grp\ntool_x\n" {
		t.Errorf("code %d out %q err %q", code, out, e)
	}
}
