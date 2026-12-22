package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"baton/internal/config"
	"baton/internal/runlog"
)

type logOnlyRemote struct {
	Remote
	features []string
	featErr  error
}

func (l logOnlyRemote) RunLog(ctx context.Context, _ string, _ int64) (runlog.Chunk, error) {
	return runlog.Chunk{}, errors.Join(errors.New("refused"), ctx.Err())
}

func (l logOnlyRemote) Features(ctx context.Context) ([]string, error) {
	return l.features, errors.Join(l.featErr, ctx.Err())
}

// Only a runner that answered without the feature is an old one; the question does not use up the
// context of the call that failed.
func TestRunLogOldRunnerOrDown(t *testing.T) {
	var cfg config.Config
	cfg.Role = config.RoleServer
	cfg.Server.AgentHome = t.TempDir()
	run := Run{ID: "r-1700000000-0a1b2c", State: StateRunning, Worktree: filepath.Join(cfg.Server.AgentHome, "work", "r-1700000000-0a1b2c", "repo")}
	spent, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		remote logOnlyRemote
		old    bool
	}{
		"old":                    {logOnlyRemote{features: []string{"other"}}, true},
		"down":                   {logOnlyRemote{featErr: errors.New("connection refused")}, false},
		"current, a read failed": {logOnlyRemote{features: []string{FeatureRunLog}}, false},
	} {
		d := &Dispatcher{Cfg: cfg, Remote: tc.remote}
		if _, err := d.RunLog(spent, run, 0); err == nil || errors.Is(err, ErrNoRunLog) != tc.old {
			t.Errorf("%s: %v", name, err)
		}
	}
}
