package notices

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// NPMPackage is an npm package that ships in the production bundle.
type NPMPackage struct {
	Name      string
	Version   string
	Dir       string
	Integrity string
	License   string // the SPDX expression the lock file records ("" if none)
}

type lockFile struct {
	LockfileVersion int                  `json:"lockfileVersion"`
	Packages        map[string]lockEntry `json:"packages"`
}

type lockEntry struct {
	Version     string `json:"version"`
	Resolved    string `json:"resolved"`
	Integrity   string `json:"integrity"`
	License     string `json:"license"`
	Dev         bool   `json:"dev"`
	DevOptional bool   `json:"devOptional"`
	Link        bool   `json:"link"`
}

// NPMProduction lists the packages of webDir's package-lock.json that are not development-only,
// sorted by name. Their folders are under webDir/node_modules (npm ci has run).
func NPMProduction(webDir string) ([]NPMPackage, error) {
	b, err := os.ReadFile(filepath.Join(webDir, "package-lock.json"))
	if err != nil {
		return nil, err
	}
	var lock lockFile
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, fmt.Errorf("package-lock.json: %w", err)
	}
	if lock.LockfileVersion < 2 {
		return nil, fmt.Errorf("package-lock.json: lockfileVersion %d: want 2 or 3", lock.LockfileVersion)
	}
	var out []NPMPackage
	for key, e := range lock.Packages {
		if key == "" || e.Dev || e.DevOptional || e.Link {
			continue
		}
		i := strings.LastIndex(key, "node_modules/")
		if i < 0 {
			continue
		}
		out = append(out, NPMPackage{
			Name: key[i+len("node_modules/"):], Version: e.Version, Dir: filepath.Join(webDir, filepath.FromSlash(key)),
			Integrity: e.Integrity, License: e.License,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}
