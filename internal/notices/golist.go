package notices

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// GoModule is a Go module linked into a binary.
type GoModule struct {
	Path    string
	Version string
	Dir     string // in the module cache
}

// Platform is a GOOS/GOARCH pair.
type Platform struct{ OS, Arch string }

// ReleasePlatforms are the platforms the release builds.
var ReleasePlatforms = []Platform{{"darwin", "amd64"}, {"darwin", "arm64"}, {"linux", "amd64"}, {"linux", "arm64"}}

// GoModules lists the modules (not the main one) that the packages under pkg depend on for any of the
// platforms: what ends up in a release binary. root is the main module's folder; the module cache
// must hold the sources (go mod download, or any earlier build).
func GoModules(root, pkg string, platforms []Platform) ([]GoModule, error) {
	byPath := map[string]GoModule{}
	for _, p := range platforms {
		cmd := exec.Command("go", "list", "-deps", "-f", `{{if and .Module (not .Module.Main)}}{{.Module.Path}}{{"\t"}}{{.Module.Version}}{{"\t"}}{{.Module.Dir}}{{end}}`, pkg)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+p.OS, "GOARCH="+p.Arch, "CGO_ENABLED=0", "GOFLAGS=-mod=readonly")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go list for %s/%s: %w: %s", p.OS, p.Arch, err, strings.TrimSpace(stderr.String()))
		}
		sc := bufio.NewScanner(bytes.NewReader(out))
		for sc.Scan() {
			f := strings.Split(sc.Text(), "\t")
			if len(f) != 3 || f[0] == "" {
				continue
			}
			if f[2] == "" {
				return nil, fmt.Errorf("module %s %s is not in the module cache: run go mod download", f[0], f[1])
			}
			byPath[f[0]] = GoModule{Path: f[0], Version: f[1], Dir: f[2]}
		}
	}
	mods := make([]GoModule, 0, len(byPath))
	for _, m := range byPath {
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Path < mods[j].Path })
	return mods, nil
}
