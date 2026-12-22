package dispatch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"baton/internal/runlog"
	"baton/internal/state"
)

// FeatureRunLog is the runner feature "answers a bounded read of a run's agent.log by run id"
// (runner.OpLog, T-84).
const FeatureRunLog = "run-log"

// LogRemote is a Remote that can read a run's log (feature FeatureRunLog). While a run is running
// its log belongs to the runner alone: Baton's user cannot open it.
type LogRemote interface {
	RunLog(ctx context.Context, runID string, offset int64) (runlog.Chunk, error)
}

// ErrNoRunLog is a runner that cannot read logs (one from before FeatureRunLog).
var ErrNoRunLog = errors.New("this agent runner cannot show logs yet: it needs the version Baton runs")

// RunLog reads a piece of a run's log from offset (runlog.Tail: its end), through the runner for a
// run it executed, else from Baton's own run directory.
func (d *Dispatcher) RunLog(ctx context.Context, r Run, offset int64) (runlog.Chunk, error) {
	if !AgentPath(d.Cfg, r.Worktree) {
		return runlog.Read(filepath.Join(d.Cfg.DataDir, "runs"), r.ID, offset, r.State == StateRunning)
	}
	lr, ok := d.Remote.(LogRemote)
	if !ok {
		return runlog.Chunk{}, ErrNoRunLog
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c, err := lr.RunLog(ctx, r.ID, offset)
	if err != nil && d.runnerLacks(ctx, FeatureRunLog) {
		return runlog.Chunk{}, fmt.Errorf("%w (%w)", ErrNoRunLog, err)
	}
	return c, err
}

// runnerLacks reports that the runner answered and does not list feature. One that does not answer
// is down, not old. ctx may be spent on the call that failed, so the question gets its own time.
func (d *Dispatcher) runnerLacks(ctx context.Context, feature string) bool {
	fr, ok := d.Remote.(FeatureRemote)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	feats, err := fr.Features(ctx)
	return err == nil && !slices.Contains(feats, feature)
}

// GetRunByID returns the run with this id, or ErrNoRun.
func GetRunByID(db *state.DB, id string) (Run, error) {
	rs, err := listRuns(db, "WHERE id = ?", id)
	if err == nil && len(rs) == 0 {
		err = fmt.Errorf("%w: %s", ErrNoRun, id)
	}
	if err != nil {
		return Run{}, err
	}
	return rs[0], nil
}

// RunPage returns at most n runs started since then, newest first, that come after the run last
// (nil = from the newest). Every row is read before it returns: the state database has one
// connection, and a query while rows are open would wait for ever.
func RunPage(db *state.DB, since time.Time, last *Run, n int) ([]Run, error) {
	where, args := `started >= ?`, []any{since.Unix()}
	if last != nil {
		where += ` AND (started < ? OR (started = ? AND id < ?))`
		args = append(args, last.Started.Unix(), last.Started.Unix(), last.ID)
	}
	rows, err := db.Query(`SELECT `+runCols+` FROM runs WHERE `+where+` ORDER BY started DESC, id DESC LIMIT ?`, append(args, n)...)
	if err != nil {
		return nil, fmt.Errorf("runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("runs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
