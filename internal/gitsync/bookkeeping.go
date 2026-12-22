package gitsync

import (
	"baton/internal/safego"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

// DefaultQuiet is how long the Bookkeeper waits after the last backlog write
// of a project before it commits and pushes.
const DefaultQuiet = 2 * time.Minute

// Bookkeeper batches backlog writes of server-homed projects into
// "backlog: <summary>" commits: every write calls Touch, and after Quiet
// without another Touch (or on Flush) it commits BACKLOG.md and the archive
// and pushes main. A push against a moved Forgejo runs Sync, which rebases
// the commit. Use it by pointer; Close stops it.
type Bookkeeper struct {
	Syncer *Syncer
	Quiet  time.Duration // 0 = DefaultQuiet
	// OnError reports a failed background flush; nil = a "sync_error" event.
	OnError func(p projects.Project, err error)

	mu      sync.Mutex
	timers  map[string]*pendingFlush // project ID -> pending flush
	closed  bool
	flushMu sync.Mutex // one commit at a time
	wg      sync.WaitGroup
}

type pendingFlush struct {
	t *time.Timer
	p projects.Project
}

// Touch schedules a flush of p after Quiet, replacing a pending one.
func (b *Bookkeeper) Touch(p projects.Project) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.timers == nil {
		b.timers = map[string]*pendingFlush{}
	}
	if old := b.timers[p.ID]; old != nil && old.t.Stop() {
		b.wg.Done() // its func will never run
	}
	quiet := b.Quiet
	if quiet <= 0 {
		quiet = DefaultQuiet
	}
	pf := &pendingFlush{p: p}
	b.wg.Add(1)
	pf.t = time.AfterFunc(quiet, func() {
		defer b.wg.Done()
		b.mu.Lock()
		current := b.timers[p.ID] == pf
		if current {
			delete(b.timers, p.ID)
		}
		b.mu.Unlock()
		if !current {
			return
		}
		safego.Do("bookkeeping flush", func() {
			if err := b.Flush(context.Background(), p); err != nil {
				b.report(p, err)
			}
		})
	})
	b.timers[p.ID] = pf
}

// Pending reports whether a flush of the project is scheduled.
func (b *Bookkeeper) Pending(projectID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.timers[projectID] != nil
}

func (b *Bookkeeper) report(p projects.Project, err error) {
	if b.OnError != nil {
		b.OnError(p, err)
		return
	}
	_ = events.Record(b.Syncer.DB, "sync_error", p.ID, fmt.Sprintf("%s: backlog commit: %s", p.Name, cut(err.Error(), 300)))
}

// Flush commits p's uncommitted bookkeeping files now (cancelling a pending
// flush) and pushes main. Nothing to commit is not an error.
func (b *Bookkeeper) Flush(ctx context.Context, p projects.Project) error {
	b.mu.Lock()
	if pf := b.timers[p.ID]; pf != nil && pf.t.Stop() {
		delete(b.timers, p.ID)
		b.wg.Done()
	}
	b.mu.Unlock()

	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	committed, err := b.commit(ctx, p)
	if err != nil || !committed {
		return err
	}
	err = b.Syncer.PushMain(ctx, p)
	if errors.Is(err, ErrMoved) {
		_, err = b.Syncer.Sync(ctx, p)
	}
	return err
}

// commit commits the dirty bookkeeping files under the BACKLOG.md lock. It
// refuses while HEAD is not the base branch (a detached HEAD in an
// interrupted rebase, an agent branch): Sync recovers the tree first.
func (b *Bookkeeper) commit(ctx context.Context, p projects.Project) (bool, error) {
	s := b.Syncer
	_, release, err := backlog.OpenStore(p.Path).Hold()
	if err != nil {
		return false, err
	}
	defer release()
	removeStaleTemps(p.Path)
	files, _, err := s.dirty(ctx, p.Path)
	if err != nil || len(files) == 0 {
		return false, err
	}
	if _, err := s.mainBranch(ctx, p); err != nil {
		return false, err
	}
	if s.rebasing(ctx, p.Path) || s.gitPathExists(ctx, p.Path, "MERGE_HEAD") || s.gitPathExists(ctx, p.Path, "REVERT_HEAD") {
		return false, fmt.Errorf("gitsync: %s has a rebase or merge in progress; the sync loop recovers it first", p.Name)
	}
	old, _ := s.git(ctx, p.Path, "show", "HEAD:BACKLOG.md") // missing at HEAD: everything is new
	cur, err := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("gitsync: read backlog: %w", err)
	}
	if err := s.commitBookkeeping(ctx, p.Path, files, "backlog: "+summarize([]byte(old+"\n"), cur)); err != nil {
		return false, err
	}
	return true, nil
}

// TouchDirty schedules a flush of each project with uncommitted
// bookkeeping files (serve start: edits written before a crash or stop
// that were never committed).
func (b *Bookkeeper) TouchDirty(ctx context.Context, list []projects.Project) error {
	var errs []error
	for _, p := range list {
		files, _, err := b.Syncer.dirty(ctx, p.Path)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
			continue
		}
		if len(files) > 0 {
			b.Touch(p)
		}
	}
	return errors.Join(errs...)
}

// Close cancels pending flushes, flushes those projects now and waits for
// running flushes. Touch is a no-op afterwards.
func (b *Bookkeeper) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	var pending []projects.Project
	for id, pf := range b.timers {
		if pf.t.Stop() {
			b.wg.Done()
			pending = append(pending, pf.p)
		}
		delete(b.timers, id)
	}
	b.mu.Unlock()
	var errs []error
	for _, p := range pending {
		errs = append(errs, b.Flush(ctx, p))
	}
	b.wg.Wait()
	return errors.Join(errs...)
}
