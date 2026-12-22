// Package sbom writes a CycloneDX 1.5 software bill of materials for a release binary: the Go modules
// the binary was built from (read from the build information embedded in it, the data `go version -m`
// prints) and the npm packages bundled into its web UI (from package-lock.json). No dependency beyond
// the standard library.
package sbom

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"baton/internal/notices"
)

// Options of Generate.
type Options struct {
	Binary  string // release binary (any GOOS/GOARCH)
	Version string // the release tag
	Lock    string // web/package-lock.json
	Root    string // repository root: the module cache lookup for Go licenses; "" skips the licenses
	// Now is the timestamp; zero means SOURCE_DATE_EPOCH if set, else the current time.
	Now time.Time
}

type licenseChoice struct {
	License struct {
		ID   string `json:"id,omitempty"`
		Name string `json:"name,omitempty"`
	} `json:"license"`
}

type hash struct {
	Alg     string `json:"alg"`
	Content string `json:"content"`
}

type property struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type component struct {
	Type       string          `json:"type"`
	BOMRef     string          `json:"bom-ref"`
	Name       string          `json:"name"`
	Version    string          `json:"version,omitempty"`
	PURL       string          `json:"purl,omitempty"`
	Licenses   []licenseChoice `json:"licenses,omitempty"`
	Hashes     []hash          `json:"hashes,omitempty"`
	Properties []property      `json:"properties,omitempty"`
}

type dependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn"`
}

type bom struct {
	BOMFormat    string       `json:"bomFormat"`
	SpecVersion  string       `json:"specVersion"`
	SerialNumber string       `json:"serialNumber"`
	Version      int          `json:"version"`
	Metadata     metadata     `json:"metadata"`
	Components   []component  `json:"components"`
	Dependencies []dependency `json:"dependencies"`
}

type metadata struct {
	Timestamp string    `json:"timestamp"`
	Tools     tools     `json:"tools"`
	Component component `json:"component"`
}

type tools struct {
	Components []component `json:"components"`
}

func licenseOf(id string) []licenseChoice {
	if id == "" {
		return nil
	}
	var lc licenseChoice
	if strings.ContainsAny(id, " ()") {
		lc.License.Name = id // an SPDX expression is not an id
	} else {
		lc.License.ID = id
	}
	return []licenseChoice{lc}
}

func npmPURL(name, version string) string {
	return "pkg:npm/" + strings.Replace(name, "@", "%40", 1) + "@" + url.PathEscape(version)
}

func goPURL(path, version string) string {
	return "pkg:golang/" + path + "@" + url.PathEscape(version)
}

// Generate builds the SBOM of one release binary.
func Generate(o Options) ([]byte, error) {
	bi, err := buildinfo.ReadFile(o.Binary)
	if err != nil {
		return nil, fmt.Errorf("read build information of %s: %w", o.Binary, err)
	}
	settings := map[string]string{}
	for _, s := range bi.Settings {
		settings[s.Key] = s.Value
	}
	// The licenses of the Go modules come from the module cache, for the platform of the binary.
	goLicense := map[string]string{}
	if o.Root != "" {
		mods, err := notices.GoModules(o.Root, bi.Path, []notices.Platform{{OS: settings["GOOS"], Arch: settings["GOARCH"]}})
		if err == nil {
			for _, m := range mods {
				if files, err := notices.ReadLicenseFiles(m.Dir); err == nil {
					goLicense[m.Path+"@"+m.Version] = notices.Licenses(files)
				}
			}
		}
	}

	var comps []component
	var refs []string
	add := func(c component) {
		comps = append(comps, c)
		refs = append(refs, c.BOMRef)
	}
	for _, d := range bi.Deps {
		m := d
		if d.Replace != nil {
			m = d.Replace
		}
		c := component{Type: "library", BOMRef: goPURL(m.Path, m.Version), Name: m.Path, Version: m.Version, PURL: goPURL(m.Path, m.Version),
			Licenses: licenseOf(goLicense[d.Path+"@"+d.Version])}
		if m.Sum != "" {
			c.Properties = append(c.Properties, property{"go:module-sum", m.Sum})
		}
		add(c)
	}
	add(component{Type: "library", BOMRef: goPURL("std", bi.GoVersion), Name: "Go standard library", Version: bi.GoVersion,
		PURL: goPURL("std", bi.GoVersion), Licenses: licenseOf("BSD-3-Clause")})

	if o.Lock != "" {
		root := dirOf(o.Lock)
		pkgs, err := notices.NPMProduction(root)
		if err != nil {
			return nil, err
		}
		for _, p := range pkgs {
			c := component{Type: "library", BOMRef: npmPURL(p.Name, p.Version), Name: p.Name, Version: p.Version,
				PURL: npmPURL(p.Name, p.Version), Licenses: licenseOf(p.License)}
			if alg, content, ok := integrity(p.Integrity); ok {
				c.Hashes = []hash{{alg, content}}
			}
			c.Properties = append(c.Properties, property{"baton:bundled-in", "web UI"})
			add(c)
		}
	}
	sort.Slice(comps, func(i, j int) bool { return comps[i].BOMRef < comps[j].BOMRef })
	sort.Strings(refs)

	main := component{Type: "application", BOMRef: "baton", Name: "baton", Version: o.Version, Licenses: licenseOf("Apache-2.0"),
		Properties: []property{{"go:version", bi.GoVersion}, {"go:goos", settings["GOOS"]}, {"go:goarch", settings["GOARCH"]}, {"go:cgo", settings["CGO_ENABLED"]}}}
	ts := o.Now
	if ts.IsZero() {
		ts = time.Now()
		if e := os.Getenv("SOURCE_DATE_EPOCH"); e != "" {
			if n, err := strconv.ParseInt(e, 10, 64); err == nil {
				ts = time.Unix(n, 0)
			}
		}
	}
	doc := bom{
		BOMFormat: "CycloneDX", SpecVersion: "1.5", Version: 1,
		Metadata: metadata{
			Timestamp: ts.UTC().Format(time.RFC3339),
			Tools:     tools{Components: []component{{Type: "application", BOMRef: "release-tool", Name: "release-tool"}}},
			Component: main,
		},
		Components:   comps,
		Dependencies: []dependency{{Ref: "baton", DependsOn: refs}},
	}
	// A serial number that depends only on what is described: the same release gives the same number.
	body, err := json.Marshal(struct {
		V string
		C []component
	}{o.Version, comps})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	u := sum[:16]
	u[6] = u[6]&0x0f | 0x50 // version 5 style (name based)
	u[8] = u[8]&0x3f | 0x80
	doc.SerialNumber = fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func dirOf(file string) string {
	if i := strings.LastIndexAny(file, `/\`); i >= 0 {
		return file[:i]
	}
	return "."
}

// integrity turns an npm "sha512-<base64>" into a CycloneDX algorithm name and a hex digest.
func integrity(s string) (alg, hexSum string, ok bool) {
	name, b64, found := strings.Cut(s, "-")
	if !found {
		return "", "", false
	}
	a := map[string]string{"sha1": "SHA-1", "sha256": "SHA-256", "sha384": "SHA-384", "sha512": "SHA-512"}[name]
	raw, err := base64.StdEncoding.DecodeString(b64)
	if a == "" || err != nil {
		return "", "", false
	}
	return a, hex.EncodeToString(raw), true
}
