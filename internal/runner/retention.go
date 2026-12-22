package runner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// bundleName matches a run's bundle in out/ (and the temp file of one being written).
var bundleName = regexp.MustCompile(`^(r-[0-9]+-[0-9a-f]+)\.bundle(\.tmp)?$`)

// pruneOldFiles removes the logs (logs/<run>) and bundles (out/<run>.bundle) of runs
// that ended more than Retain ago. They belong to the runner's own user (Baton only
// reads them, through the group), so this is the one place that can remove them.
// Nothing of a run that is running or being cleaned up is touched, and an entry
// that is not named like a run's, or is a link, is left alone. Retain <= 0 keeps
// everything. It stops between entries when ctx ends (the runner waits for it on
// shutdown). It returns how many entries it removed; failures are logged.
func (s *Server) pruneOldFiles(ctx context.Context, now time.Time) int {
	if s.Retain <= 0 {
		return 0
	}
	cutoff := now.Add(-s.Retain)
	removed := 0
	for _, dir := range []string{"logs", "out"} {
		base := filepath.Join(s.Home, dir)
		ents, err := os.ReadDir(base)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.log().Warn("runner: list for retention", "dir", base, "err", err)
			}
			continue
		}
		for _, e := range ents {
			if ctx.Err() != nil {
				return removed
			}
			id, ok := retentionID(dir, e)
			if !ok || s.busy(id) {
				continue
			}
			p := filepath.Join(base, e.Name())
			fi, err := os.Lstat(p)
			if err != nil || fi.ModTime().After(cutoff) {
				continue
			}
			if e.IsDir() {
				err = removeTree(p)
			} else {
				err = os.Remove(p)
			}
			if err != nil {
				s.log().Warn("runner: retention could not remove", "path", p, "err", err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		s.log().Info("runner: removed old run files", "count", removed, "older_than", s.Retain.String())
	}
	return removed
}

// retentionID returns the run id of a directory entry of logs/ (a run's dir) or out/
// (its bundle), and false for anything else.
func retentionID(dir string, e fs.DirEntry) (string, bool) {
	if dir == "logs" {
		return e.Name(), e.IsDir() && validRunID(e.Name())
	}
	m := bundleName.FindStringSubmatch(e.Name())
	if m == nil || !e.Type().IsRegular() {
		return "", false
	}
	return m[1], true
}

// busy reports whether a run owns id right now (running, or being cleaned).
func (s *Server) busy(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, running := s.runs[id]
	return running || s.cleaning[id]
}
