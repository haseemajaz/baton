package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkedAllIgnoresDotfiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, n := range []string{"backlog", ".DS_Store"} {
		if err := os.WriteFile(filepath.Join(src, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(src, "backlog"), filepath.Join(dst, "backlog")); err != nil {
		t.Fatal(err)
	}
	ok, detail := linkedAll(src, dst)()
	if !ok || detail != "1 linked" {
		t.Fatalf("linkedAll = %v %q, want ok \"1 linked\"", ok, detail)
	}
	if err := os.Remove(filepath.Join(dst, "backlog")); err != nil {
		t.Fatal(err)
	}
	if ok, detail = linkedAll(src, dst)(); ok || detail != "missing: backlog" {
		t.Fatalf("linkedAll without link = %v %q, want missing: backlog", ok, detail)
	}
}
