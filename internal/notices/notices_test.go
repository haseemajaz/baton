package notices

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := []struct{ name, text, want string }{
		{"mit", "The MIT License (MIT)\n\nPermission is hereby granted, free of charge, to any person", "MIT"},
		{"mit wrapped", "Permission is hereby granted,\nfree of  charge, to any person", "MIT"},
		{"apache", "Apache License\nVersion 2.0, January 2004", "Apache-2.0"},
		{"bsd3", "Redistribution and use in source and binary forms, with or without\nNeither the name of the copyright holder", "BSD-3-Clause"},
		{"bsd2", "Redistribution and use in source and binary forms, with or without", "BSD-2-Clause"},
		{"isc", "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee", "ISC"},
		{"ofl", "SIL OPEN FONT LICENSE Version 1.1 - 26 February 2007", "OFL-1.1"},
		{"mpl", "Mozilla Public License Version 2.0", "MPL-2.0"},
		{"unknown", "All rights reserved.", ""},
	}
	for _, tc := range tests {
		if got := Classify(tc.text); got != tc.want {
			t.Errorf("%s: Classify = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLicenses(t *testing.T) {
	mit := File{"LICENSE", "Permission is hereby granted, free of charge"}
	bsd := File{"LICENSE-GO", "Redistribution and use in source and binary forms Neither the name"}
	notice := File{"NOTICE", "Permission is hereby granted, free of charge (ignored: a notice names no license)"}
	tests := []struct {
		files []File
		want  string
	}{
		{[]File{mit}, "MIT"},
		{[]File{mit, bsd}, "BSD-3-Clause AND MIT"},
		{[]File{mit, mit}, "MIT"},
		{[]File{notice}, ""},
		{nil, ""},
	}
	for _, tc := range tests {
		if got := Licenses(tc.files); got != tc.want {
			t.Errorf("Licenses(%v) = %q, want %q", tc.files, got, tc.want)
		}
	}
}

func TestReadLicenseFiles(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"LICENSE": "a  \r\nb\r\n\r\n", "NOTICE.txt": "n", "COPYING.md": "c", "README.md": "no", "licence": "l",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "LICENSES"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLicenseFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range got {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "COPYING.md,LICENSE,NOTICE.txt,licence" {
		t.Errorf("files %v", names)
	}
	for _, f := range got {
		if f.Name == "LICENSE" && f.Text != "a\nb\n" {
			t.Errorf("text %q not normalised", f.Text)
		}
	}
}

func TestNPMProduction(t *testing.T) {
	dir := t.TempDir()
	lock := `{"lockfileVersion":3,"packages":{
	  "":{"name":"app"},
	  "node_modules/react":{"version":"19.0.0","integrity":"sha512-aaa","license":"MIT"},
	  "node_modules/@scope/font":{"version":"1.2.3","license":"OFL-1.1"},
	  "node_modules/vite":{"version":"8.0.0","dev":true},
	  "node_modules/fsevents":{"version":"2.0.0","dev":true,"optional":true},
	  "node_modules/x/node_modules/nested":{"version":"0.1.0"},
	  "node_modules/devopt":{"version":"1.0.0","devOptional":true}
	}}`
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := NPMProduction(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, p.Name+"@"+p.Version)
	}
	if want := "@scope/font@1.2.3,nested@0.1.0,react@19.0.0"; strings.Join(names, ",") != want {
		t.Errorf("packages %v, want %s", names, want)
	}
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(`{"lockfileVersion":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NPMProduction(dir); err == nil {
		t.Error("lockfileVersion 1: want an error")
	}
}

func TestEmbeddedFontPackages(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "import \"@fontsource-variable/inter/index.css\";\nimport \"@fontsource/jetbrains-mono/400.css\";\nimport \"react\";\n"
	if err := os.WriteFile(filepath.Join(src, "main.tsx"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := EmbeddedFontPackages(dir)
	if err != nil || strings.Join(got, ",") != "@fontsource-variable/inter,@fontsource/jetbrains-mono" {
		t.Errorf("fonts %v, %v", got, err)
	}
}

func TestRenderIsStableAndFencesTexts(t *testing.T) {
	d := Doc{
		Go:    []Component{{Name: "example.com/m", Version: "v1.0.0", License: "MIT", Files: []File{{"LICENSE", "before\n```\ninside\n"}}}},
		NPM:   []Component{{Name: "font", Version: "1", License: "OFL-1.1", Note: "an embedded font: see below"}},
		Fonts: []Component{{Name: "font", Version: "1", License: "OFL-1.1", Files: []File{{"LICENSE", "OFL text\n"}}}},
		Std:   Component{Name: "Go standard library and runtime", License: "BSD-3-Clause", Files: []File{{"LICENSE", "bsd\n"}}},
	}
	a, b := Render(d), Render(d)
	if a != b {
		t.Fatal("Render is not deterministic")
	}
	for _, want := range []string{"#### example.com/m v1.0.0 (MIT)", "````text\nbefore\n```\ninside", "An embedded font: see below.", "| font | 1 | OFL-1.1 |"} {
		if !strings.Contains(a, want) {
			t.Errorf("output lacks %q", want)
		}
	}
}
