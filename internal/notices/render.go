package notices

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Component is one thing with a license: a Go module, an npm package, a font or the Go standard library.
type Component struct {
	Name    string
	Version string
	License string // SPDX identifier(s)
	Files   []File
	// Note replaces the texts of a component whose license is printed elsewhere in the file.
	Note string
}

// Doc is everything THIRD_PARTY_NOTICES.md says.
type Doc struct {
	Go    []Component
	NPM   []Component
	Fonts []Component
	Std   Component
}

var fontImportRE = regexp.MustCompile(`import\s+"(@fontsource[^"/]*/[^"/]+)/[^"]*"`)

// fontFamilies names the family of a font package the UI embeds.
var fontFamilies = map[string]string{
	"@fontsource-variable/inter": "Inter (variable)",
	"@fontsource/jetbrains-mono": "JetBrains Mono (regular, 400)",
}

// EmbeddedFontPackages lists the @fontsource packages web/src imports (what the build embeds).
func EmbeddedFontPackages(webDir string) ([]string, error) {
	set := map[string]bool{}
	err := filepath.WalkDir(filepath.Join(webDir, "src"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.HasSuffix(p, ".ts") && !strings.HasSuffix(p, ".tsx") && !strings.HasSuffix(p, ".css")) {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range fontImportRE.FindAllStringSubmatch(string(b), -1) {
			set[m[1]] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// Collect reads the licenses of everything the binary and its UI contain. root is the repository,
// pkg the main package ("./cmd/baton"). The npm packages need web/node_modules (npm ci).
func Collect(root, pkg string) (Doc, error) {
	var d Doc
	mods, err := GoModules(root, pkg, ReleasePlatforms)
	if err != nil {
		return d, err
	}
	for _, m := range mods {
		files, err := ReadLicenseFiles(m.Dir)
		if err != nil {
			return d, err
		}
		if len(files) == 0 {
			return d, noLicense("Go module " + m.Path + " " + m.Version)
		}
		d.Go = append(d.Go, Component{Name: m.Path, Version: m.Version, License: licenseOrSee(files), Files: files})
	}
	// The standard library's license is the Go project's. A packaged Go (Homebrew's, distribution packages)
	// may leave LICENSE out of GOROOT, so the text is taken from golang.org/x/sys, which carries the
	// identical one, and the result does not depend on how the host installed Go.
	var std []File
	for _, m := range mods {
		if m.Path == "golang.org/x/sys" {
			if files, err := ReadLicenseFiles(m.Dir); err == nil {
				for _, f := range files {
					if strings.EqualFold(f.Name, "LICENSE") {
						std = append(std, f)
					}
				}
			}
		}
	}
	if len(std) == 0 {
		return d, noLicense("the Go standard library (golang.org/x/sys is expected as a dependency)")
	}
	d.Std = Component{Name: "Go standard library and runtime", License: licenseOrSee(std), Files: std}

	webDir := filepath.Join(root, "web")
	if _, err := os.Stat(filepath.Join(webDir, "node_modules")); err != nil {
		return d, fmt.Errorf("web/node_modules is missing: run `make ui` (npm ci) first")
	}
	fontPkgs, err := EmbeddedFontPackages(webDir)
	if err != nil {
		return d, err
	}
	isFont := map[string]bool{}
	for _, f := range fontPkgs {
		isFont[f] = true
	}
	pkgs, err := NPMProduction(webDir)
	if err != nil {
		return d, err
	}
	for _, p := range pkgs {
		files, err := ReadLicenseFiles(p.Dir)
		if err != nil {
			return d, fmt.Errorf("npm package %s: %w (is node_modules installed with npm ci?)", p.Name, err)
		}
		if len(files) == 0 {
			return d, noLicense("npm package " + p.Name + " " + p.Version)
		}
		lic := p.License
		if lic == "" {
			lic = licenseFromPackageJSON(p.Dir)
		}
		if lic == "" {
			lic = licenseOrSee(files)
		}
		c := Component{Name: p.Name, Version: p.Version, License: lic, Files: files}
		if isFont[p.Name] {
			d.Fonts = append(d.Fonts, c)
			c = Component{Name: p.Name, Version: p.Version, License: lic, Note: "an embedded font: the license text is under \"Embedded fonts\" below"}
		}
		d.NPM = append(d.NPM, c)
	}
	if len(d.Fonts) != len(fontPkgs) {
		return d, fmt.Errorf("the UI imports %d font packages but %d of them are production dependencies in package-lock.json", len(fontPkgs), len(d.Fonts))
	}
	return d, nil
}

func licenseOrSee(files []File) string {
	if l := Licenses(files); l != "" {
		return l
	}
	return "see text"
}

func licenseFromPackageJSON(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return ""
	}
	var pj struct {
		License any `json:"license"`
	}
	if json.Unmarshal(b, &pj) != nil {
		return ""
	}
	if s, ok := pj.License.(string); ok {
		return s
	}
	return ""
}

func fence(text string) string {
	n := 3
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimLeft(l, "`")
		if run := len(l) - len(t); run >= n {
			n = run + 1
		}
	}
	return strings.Repeat("`", n)
}

func writeTable(b *strings.Builder, cs []Component) {
	b.WriteString("| Component | Version | License |\n| --- | --- | --- |\n")
	for _, c := range cs {
		fmt.Fprintf(b, "| %s | %s | %s |\n", c.Name, c.Version, c.License)
	}
	b.WriteString("\n")
}

func writeTexts(b *strings.Builder, level string, cs []Component) {
	for _, c := range cs {
		title := c.Name
		if c.Version != "" {
			title += " " + c.Version
		}
		fmt.Fprintf(b, "%s %s (%s)\n\n", level, title, c.License)
		if c.Note != "" {
			fmt.Fprintf(b, "%s.\n\n", strings.ToUpper(c.Note[:1])+c.Note[1:])
			continue
		}
		for _, f := range c.Files {
			fmt.Fprintf(b, "%s\n\n", f.Name)
			fe := fence(f.Text)
			fmt.Fprintf(b, "%stext\n%s%s\n\n", fe, f.Text, fe)
		}
	}
}

// Render writes THIRD_PARTY_NOTICES.md. The output depends only on the components, so it is stable.
func Render(d Doc) string {
	var b strings.Builder
	b.WriteString("# Third-party notices\n\n")
	b.WriteString("Baton itself is licensed under the Apache License 2.0 (see `LICENSE` and `NOTICE`). A Baton release binary contains\n")
	b.WriteString("the Go modules, the Go standard library, the npm packages and the fonts listed here, each under its own license. The texts\n")
	b.WriteString("are reproduced below as the projects ship them.\n\n")
	b.WriteString("This file is generated by `make notices` (`release-tool notices`) from the Go module cache, `web/package-lock.json` and\n")
	b.WriteString("`web/node_modules`; CI fails when it is out of date. Do not edit it by hand.\n\n")
	fmt.Fprintf(&b, "## Summary\n\n### Go modules (%d)\n\n", len(d.Go))
	writeTable(&b, d.Go)
	b.WriteString("### Go standard library and runtime\n\n")
	writeTable(&b, []Component{d.Std})
	fmt.Fprintf(&b, "### npm packages in the web UI (production dependencies, %d)\n\n", len(d.NPM))
	writeTable(&b, d.NPM)
	b.WriteString("### Embedded fonts\n\n")
	b.WriteString("The web UI embeds these font files (woff2, and woff for JetBrains Mono, in the Latin, Latin Extended, Cyrillic,\n")
	b.WriteString("Greek and Vietnamese subsets); both families are licensed under the SIL Open Font License 1.1, which allows\n")
	b.WriteString("embedding and redistribution with the software.\n\n")
	b.WriteString("| Family | Package | Version | License |\n| --- | --- | --- | --- |\n")
	for _, f := range d.Fonts {
		fam := fontFamilies[f.Name]
		if fam == "" {
			fam = f.Name
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", fam, f.Name, f.Version, f.License)
	}
	b.WriteString("\n## Texts\n\n### Go modules\n\n")
	writeTexts(&b, "####", d.Go)
	b.WriteString("### Go standard library and runtime\n\n")
	writeTexts(&b, "####", []Component{d.Std})
	b.WriteString("### npm packages\n\n")
	writeTexts(&b, "####", d.NPM)
	b.WriteString("### Embedded fonts\n\n")
	writeTexts(&b, "####", d.Fonts)
	return strings.TrimRight(b.String(), "\n") + "\n"
}
