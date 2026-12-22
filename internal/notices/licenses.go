// Package notices collects the licenses of what a Baton binary contains: the Go modules linked into
// it, the npm packages bundled into its web UI and the embedded fonts, and renders THIRD_PARTY_NOTICES.md.
// It reads the module cache and node_modules; it needs no tool beyond the go command.
package notices

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// File is one license or notice file of a component.
type File struct {
	Name string
	Text string
}

// licenseFile reports whether a file name is a license, notice or copying file.
func licenseFile(name string) bool {
	n := strings.ToLower(name)
	for _, p := range []string{"license", "licence", "copying", "notice", "unlicense"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// ReadLicenseFiles returns the license and notice files at the top of dir, sorted by name.
func ReadLicenseFiles(dir string) ([]File, error) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range es {
		if e.IsDir() || !licenseFile(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, File{Name: e.Name(), Text: normalizeText(string(b))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// normalizeText makes a license text stable to render: Unix line ends, no trailing blanks, one final newline.
func normalizeText(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

// Classify names the license of a text (an SPDX identifier) by its wording; "" when it is not one it knows.
func Classify(text string) string {
	t := strings.ToLower(strings.Join(strings.Fields(text), " "))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if !strings.Contains(t, s) {
				return false
			}
		}
		return true
	}
	switch {
	case has("apache license", "version 2.0"):
		return "Apache-2.0"
	case has("mozilla public license", "2.0"):
		return "MPL-2.0"
	case has("sil open font license") && has("version 1.1"):
		return "OFL-1.1"
	case has("permission is hereby granted, free of charge"):
		return "MIT"
	case has("permission to use, copy, modify, and/or distribute this software for any purpose with or without fee"),
		has("isc license"):
		return "ISC"
	case has("redistribution and use in source and binary forms") && has("neither the name"):
		return "BSD-3-Clause"
	case has("redistribution and use in source and binary forms"):
		return "BSD-2-Clause"
	case has("this is free and unencumbered software released into the public domain"):
		return "Unlicense"
	}
	return ""
}

// Licenses is the identifier of a component's license files: the common one, "A AND B" for several,
// "" when no file was recognised.
func Licenses(files []File) string {
	seen := map[string]bool{}
	var ids []string
	for _, f := range files {
		if strings.HasPrefix(strings.ToLower(f.Name), "notice") {
			continue
		}
		id := Classify(f.Text)
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, " AND ")
}

// ErrNoLicense says a component ships no license file.
var ErrNoLicense = errors.New("no license file")

func noLicense(what string) error { return fmt.Errorf("%s: %w", what, ErrNoLicense) }
