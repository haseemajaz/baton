package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func readREADME(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("README.md at the project root: %v", err)
	}
	return string(b)
}

func TestREADMEHasRequiredSections(t *testing.T) {
	doc := readREADME(t)
	for _, h := range []string{
		"# Baton",
		"## What it is",
		"## Requirements",
		"## Install",
		"## Run",
		"## Commands",
		"## Configuration",
		"## Development",
		"## Safety",
	} {
		if !strings.Contains(doc, "\n"+h+"\n") && !strings.HasPrefix(doc, h+"\n") {
			t.Errorf("README.md is missing the heading %q", h)
		}
	}
}

func TestREADMEDocumentsEveryCommand(t *testing.T) {
	doc := readREADME(t)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !strings.Contains(doc, "`baton "+n) {
			t.Errorf("README.md does not document the command `baton %s`", n)
		}
	}
}

func TestREADMEKeyFacts(t *testing.T) {
	doc := readREADME(t)
	for _, want := range []string{
		"127.0.0.1:7420",
		"make check",
		"make ui",
		"install.sh",
		"BACKLOG.md",
		"~/.config/baton/config.toml",
		"never pushes",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("README.md does not mention %q", want)
		}
	}
}
