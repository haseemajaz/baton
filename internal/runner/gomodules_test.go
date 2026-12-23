package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/dispatch"
)

// T-106: a run reads Go modules from Baton's cache once there is one.
func TestRunEnvUsesTheModuleCache(t *testing.T) {
	base := t.TempDir()
	s := &Server{Home: filepath.Join(base, "agent"), ReposDir: filepath.Join(base, "repos")}
	proxy := func() string {
		for _, kv := range s.runEnv(s.paths("r-1-ab"), dispatch.RemoteRequest{}) {
			if v, ok := strings.CutPrefix(kv, "GOPROXY="); ok {
				return v
			}
		}
		return ""
	}
	if got := proxy(); got != "" {
		t.Fatalf("GOPROXY = %q without a cache", got)
	}
	if err := os.Mkdir(filepath.Join(base, "gomod"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got, want := proxy(), "https://proxy.golang.org|file://"+filepath.Join(base, "gomod", "cache", "download")+",direct"; got != want {
		t.Fatalf("GOPROXY = %q, want %q", got, want)
	}
}
