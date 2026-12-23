package retro

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/projects"
)

// Apply kinds stored in applies.kind.
const (
	KindRepo    = "repo"    // committed in the baton repo
	KindFile    = "file"    // existing file outside the repo, backed up first
	KindCreated = "created" // new file outside the repo
)

// FollowupDays is when an applied proposal is checked.
const FollowupDays = 14

// CoAuthor is the trailer of baton's own commits.
const CoAuthor = "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"

// Errors of Apply and Revert.
var (
	ErrChangedSince   = errors.New("retro: file changed since it was applied; restore by hand")
	ErrAlreadyApplied = errors.New("retro: proposal already applied")
	ErrNoDiff         = errors.New("retro: item has no Diff note")
	ErrReverted       = errors.New("retro: already reverted")
	ErrDiffChanged    = errors.New("retro: the diff file changed since it was shown; reload and review it again")
	ErrUnseen         = errors.New("retro: a learned lesson or skill is approved where its text is shown: open Baton in the browser and approve it there")
	ErrApplyBusy      = errors.New("retro: another apply or revert is running; try again when it finishes")
)

// Applied is one target written by Apply.
type Applied struct {
	ID         int64
	Target     string
	Kind       string
	BackupPath string
	CommitSHA  string
}

// BeforeDecide returns the actions.Deps.BeforeDecide hook that applies an
// approved retro proposal before the decision is written, so a failed apply
// leaves the decision open. See DecideHook.
func BeforeDecide(d Deps) func(projects.Project, backlog.Item, string) error {
	return DecideHook(d, "")
}

// DecideHook is BeforeDecide bound to the diff the owner saw: a non-empty
// diffSHA256 (the hex SHA-256 the API served with the decision) makes the
// apply refuse with ErrDiffChanged unless the diff file still has that hash.
// It acts only for baton's own repo, only on items with a Diff note, and only
// when the answer starts with "(a)" or is "apply"/"approve" (any case). An
// item that is already applied (an earlier decide failed after the apply) is
// not applied again and does not block the decision.
func DecideHook(d Deps, diffSHA256 string) func(projects.Project, backlog.Item, string) error {
	return func(p projects.Project, it backlog.Item, answer string) error {
		if d.Cfg.BatonRepo == "" || !samePath(p.Path, d.Cfg.BatonRepo) || note(it, backlog.KeyDiff) == "" {
			return nil
		}
		a := strings.ToLower(strings.TrimSpace(answer))
		if !strings.HasPrefix(a, "(a)") && a != "apply" && a != "approve" {
			return nil
		}
		// a learned text is followed by agents: it is approved only where it was shown
		if strings.TrimSpace(diffSHA256) == "" && slices.Contains(it.Tags, LessonTag) {
			return ErrUnseen
		}
		_, err := ApplyWith(context.Background(), d, it.ID, ApplyOptions{DiffSHA256: diffSHA256})
		if errors.Is(err, ErrAlreadyApplied) {
			return nil
		}
		return err
	}
}

// ApplyOptions tune ApplyWith.
type ApplyOptions struct {
	// DiffSHA256, when set, must equal the SHA-256 (hex) of the diff file.
	DiffSHA256 string
}

// HashDiff returns the hex SHA-256 the API serves as diff_sha256.
func HashDiff(b []byte) string { return hashBytes(b) }

// Apply applies the diff of baton backlog item id. Targets in the baton repo
// are changed with `git apply` (or replaced, see resolve) and committed as
// "retro: apply <ID> <title>"; targets outside are backed up to
// DataDir/backups and replaced atomically. Every target is checked before
// anything is written. It records one applies row per target with the metric
// baseline and adds the "Check effect of <ID>" follow-up, Blocked for
// FollowupDays. It does not answer the decision. Repo targets are only
// written on the configured RetroBranch, and only one Apply or Revert runs
// at a time (flock in DataDir/locks). A lessons proposal (see FileLessons) is
// appended to the vault note instead and gets no follow-up.
func Apply(ctx context.Context, d Deps, id string) ([]Applied, error) {
	return ApplyWith(ctx, d, id, ApplyOptions{})
}

// ApplyWith is Apply with options.
func ApplyWith(ctx context.Context, d Deps, id string, o ApplyOptions) ([]Applied, error) {
	unlock, err := lockApply(d.Cfg.DataDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	bp := BatonProject(d)
	doc, err := backlog.OpenStore(bp.Path).Load()
	if err != nil {
		return nil, err
	}
	itp := doc.Find(id)
	if itp == nil {
		return nil, fmt.Errorf("retro: no item %s in %s", id, bp.Path)
	}
	it := *itp
	dn := note(it, backlog.KeyDiff)
	if dn == "" {
		return nil, ErrNoDiff
	}
	var n int
	if err := d.DB.QueryRow(`SELECT count(*) FROM applies WHERE item_ref = ? AND reverted_at = 0`, it.ID).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, fmt.Errorf("%w: %s", ErrAlreadyApplied, it.ID)
	}
	dp, err := DiffPath(d.Cfg, dn)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(dp)
	if err != nil {
		return nil, fmt.Errorf("retro: read diff: %w", err)
	}
	if o.DiffSHA256 != "" && !strings.EqualFold(hashBytes(raw), strings.TrimSpace(o.DiffSHA256)) {
		return nil, ErrDiffChanged
	}
	fps, err := ParseDiff(string(raw))
	if err != nil {
		return nil, err
	}
	if lines, ok := lessonLines(fps); ok {
		return applyLessons(d, it.ID, lines)
	}
	now := d.now()
	plan, err := prepare(ctx, d, fps)
	if err != nil {
		return nil, err
	}
	for _, p := range plan {
		if p.InRepo {
			if err := checkBranch(ctx, d); err != nil {
				return nil, err
			}
			break
		}
	}
	metric := metricOf(it)
	var baseline float64
	if metric != "" {
		m, err := Compute(d.DB, d.Prices, now, d.Cfg.BatonRepo)
		if err != nil {
			return nil, err
		}
		baseline, _ = m.Value(metric)
	}
	var done []Applied
	record := func(a Applied, hash string) error {
		res, err := d.DB.Exec(`INSERT INTO applies (item_ref, kind, target, backup_path, post_hash, commit_sha, metric, baseline, applied_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, it.ID, a.Kind, a.Target, a.BackupPath, hash, a.CommitSHA, metric, baseline, now.Unix())
		if err != nil {
			return fmt.Errorf("retro: record apply: %w", err)
		}
		a.ID, _ = res.LastInsertId()
		done = append(done, a)
		return nil
	}
	if err := applyRepo(ctx, d, it, plan, record); err != nil {
		return done, err
	}
	for _, p := range plan {
		if p.InRepo {
			continue
		}
		a, hash, err := applyOutside(d, p, now)
		if err != nil {
			return done, err
		}
		if err := record(a, hash); err != nil {
			return done, err
		}
	}
	recordEvent(d, "retro_apply", bp.ID, fmt.Sprintf("%s applied (%d files)", it.ID, len(done)))
	due := now.AddDate(0, 0, FollowupDays).Format(time.DateOnly)
	body := fmt.Sprintf("Run `baton followups` after %s: compares the metric with the baseline at apply time.", due)
	if metric != "" {
		body = fmt.Sprintf("Metric: %s, baseline %.4g. ", metric, baseline) + body
	}
	_, err = actions.Add(d.actions(), bp, backlog.Item{
		Kind: backlog.KindTask, Status: backlog.Blocked, Title: "Check effect of " + it.ID, Tags: []string{"retro"},
		Size: "s", Notes: []backlog.Note{{Key: backlog.KeyBlocked, Text: "until " + due}}, Body: []string{body},
	})
	return done, err
}

// planned is a resolved target with its new content (outside targets).
type planned struct {
	target
	content []byte
	mode    fs.FileMode
}

func prepare(ctx context.Context, d Deps, fps []FilePatch) ([]planned, error) {
	var out []planned
	seen := map[string]bool{}
	for _, fp := range fps {
		t, err := resolve(d.Cfg, fp)
		if err != nil {
			return nil, err
		}
		if seen[realish(t.Path)] {
			return nil, fmt.Errorf("retro: %s appears twice in the diff", t.Path)
		}
		seen[realish(t.Path)] = true
		p := planned{target: t, mode: 0o644}
		st, statErr := os.Stat(t.Path)
		switch {
		case t.Mode == modeCreate && statErr == nil:
			return nil, fmt.Errorf("retro: %s already exists", t.Path)
		case t.Mode != modeCreate && statErr != nil:
			return nil, fmt.Errorf("retro: target: %w", statErr)
		case statErr == nil:
			p.mode = st.Mode().Perm()
		}
		switch {
		case t.Mode == modeReplace:
			if p.content, err = patchCopy(ctx, d, t); err != nil {
				return nil, err
			}
			want, err := os.ReadFile(t.Source)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(p.content, want) {
				return nil, fmt.Errorf("retro: the hunks for %s do not produce %s; regenerate the diff", t.Path, fp.New)
			}
			if t.InRepo {
				if err := gitApply(ctx, d, d.Cfg.BatonRepo, repoRel(d, t.Path), fp, "--check"); err != nil {
					return nil, err
				}
			}
		case t.InRepo:
			if err := gitApply(ctx, d, d.Cfg.BatonRepo, repoRel(d, t.Path), fp, "--check"); err != nil {
				return nil, err
			}
		default:
			if p.content, err = patchCopy(ctx, d, t); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func repoRel(d Deps, p string) string {
	rel, err := filepath.Rel(realish(d.Cfg.BatonRepo), realish(p))
	if err != nil {
		rel, _ = filepath.Rel(d.Cfg.BatonRepo, p)
	}
	return filepath.ToSlash(rel)
}

// gitApply writes the file patch with headers for name and runs git apply in
// dir with the extra flags (--check, -R).
func gitApply(ctx context.Context, d Deps, dir, name string, fp FilePatch, flags ...string) error {
	f, err := os.CreateTemp("", "baton-retro-*.diff")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(fp.patchText(name)); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	args := append([]string{"apply"}, flags...)
	if _, err := d.git(ctx, dir, append(args, f.Name())...); err != nil {
		return fmt.Errorf("retro: %s does not apply: %w", name, err)
	}
	return nil
}

// patchCopy applies the patch to a copy of the target in a scratch git repo
// and returns the result.
func patchCopy(ctx context.Context, d Deps, t target) ([]byte, error) {
	tmp, err := os.MkdirTemp("", "baton-retro-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if _, err := d.git(ctx, tmp, "init", "-q"); err != nil {
		return nil, err
	}
	name := filepath.Base(t.Path)
	if t.Mode != modeCreate {
		b, err := os.ReadFile(t.Path)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(tmp, name), b, 0o600); err != nil {
			return nil, err
		}
	}
	if err := gitApply(ctx, d, tmp, name, t.FilePatch); err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(tmp, name))
}

func applyRepo(ctx context.Context, d Deps, it backlog.Item, plan []planned, record func(Applied, string) error) error {
	var paths []string
	for _, p := range plan {
		if p.InRepo {
			paths = append(paths, repoRel(d, p.Path))
		}
	}
	if len(paths) == 0 {
		return nil
	}
	repo := d.Cfg.BatonRepo
	id, err := gitident.Resolve(ctx, d.Cfg.Git, repo)
	if err != nil {
		return fmt.Errorf("retro: %w", err)
	}
	st, err := d.git(ctx, repo, append([]string{"status", "--porcelain", "--"}, paths...)...)
	if err != nil {
		return err
	}
	if dirty(st) {
		return fmt.Errorf("retro: uncommitted changes in %s; commit or stash them first", strings.Join(paths, ", "))
	}
	// Repo targets are written only by git apply; on any failure the
	// patches already applied are reversed, so the (clean) paths stay clean.
	var applied []planned
	rollback := func(cause error) error {
		_, _ = d.git(ctx, repo, append([]string{"reset", "-q", "--"}, paths...)...)
		var errs []error
		for i := len(applied) - 1; i >= 0; i-- {
			if err := gitApply(ctx, d, repo, repoRel(d, applied[i].Path), applied[i].FilePatch, "-R"); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("retro: %w; rollback failed, check %s by hand: %w", cause, strings.Join(paths, ", "), errors.Join(errs...))
		}
		return fmt.Errorf("retro: %w; changes rolled back", cause)
	}
	for _, p := range plan {
		if !p.InRepo {
			continue
		}
		if err := gitApply(ctx, d, repo, repoRel(d, p.Path), p.FilePatch); err != nil {
			return rollback(err)
		}
		applied = append(applied, p)
	}
	if _, err := d.git(ctx, repo, append([]string{"add", "--"}, paths...)...); err != nil {
		return rollback(err)
	}
	msg := fmt.Sprintf("retro: apply %s %s", it.ID, it.Title)
	if _, err := d.git(ctx, repo, append(append(id.Args(), "commit", "-q", "-m", msg, "-m", CoAuthor, "--"), paths...)...); err != nil {
		return rollback(fmt.Errorf("commit failed: %w", err))
	}
	sha, err := d.git(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	sha = strings.TrimSpace(sha)
	for _, p := range plan {
		if !p.InRepo {
			continue
		}
		h, err := fileHash(p.Path)
		if err != nil {
			return err
		}
		if err := record(Applied{Target: p.Path, Kind: KindRepo, CommitSHA: sha}, h); err != nil {
			return err
		}
	}
	return nil
}

// dirty reports whether the output of `git status --porcelain` names a change. d.git returns stderr too,
// and git warns there about a directory that does not exist yet (a new skill's), which is no change.
func dirty(status string) bool {
	for _, l := range strings.Split(status, "\n") {
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "warning: ") {
			return true
		}
	}
	return false
}

func applyOutside(d Deps, p planned, now time.Time) (Applied, string, error) {
	a := Applied{Target: p.Path, Kind: KindCreated}
	if p.Mode != modeCreate {
		a.Kind = KindFile
		old, err := os.ReadFile(p.Path)
		if err != nil {
			return a, "", err
		}
		dir := filepath.Join(d.Cfg.DataDir, "backups")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return a, "", err
		}
		base := filepath.Base(p.Path)
		a.BackupPath = filepath.Join(dir, fmt.Sprintf("%d-%s", now.Unix(), base))
		for i := 2; exists(a.BackupPath); i++ {
			a.BackupPath = filepath.Join(dir, fmt.Sprintf("%d-%d-%s", now.Unix(), i, base))
		}
		if err := writeAtomic(a.BackupPath, old, 0o600); err != nil {
			return a, "", err
		}
	}
	if err := writeAtomic(p.Path, p.content, p.mode); err != nil {
		return a, "", err
	}
	return a, hashBytes(p.content), nil
}

// Revert undoes one apply. It refuses with ErrChangedSince when the target no
// longer has the content Apply wrote. Repo applies are undone with `git
// revert` of their commit (every target of that commit is checked and marked);
// file applies restore the backup; created files are deleted.
func Revert(ctx context.Context, d Deps, applyID int64) error {
	unlock, err := lockApply(d.Cfg.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	var item, kind, tgt, backup, hash, sha string
	var reverted int64
	err = d.DB.QueryRow(`SELECT item_ref, kind, target, backup_path, post_hash, commit_sha, reverted_at FROM applies WHERE id = ?`,
		applyID).Scan(&item, &kind, &tgt, &backup, &hash, &sha, &reverted)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("retro: no apply %d", applyID)
	}
	if err != nil {
		return err
	}
	if reverted != 0 {
		return fmt.Errorf("%w: apply %d", ErrReverted, applyID)
	}
	ids := []int64{applyID}
	switch kind {
	case KindRepo:
		rows, err := d.DB.Query(`SELECT id, target, post_hash FROM applies WHERE commit_sha = ? AND reverted_at = 0`, sha)
		if err != nil {
			return err
		}
		ids = nil
		type row struct {
			id     int64
			t, sum string
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.t, &r.sum); err != nil {
				_ = rows.Close()
				return err
			}
			all = append(all, r)
		}
		_ = rows.Close()
		for _, r := range all {
			if err := unchanged(r.t, r.sum); err != nil {
				return err
			}
			ids = append(ids, r.id)
		}
		id, err := gitident.Resolve(ctx, d.Cfg.Git, d.Cfg.BatonRepo)
		if err != nil {
			return fmt.Errorf("retro: %w", err)
		}
		if _, err := d.git(ctx, d.Cfg.BatonRepo, append(id.Args(), "revert", "--no-edit", sha)...); err != nil {
			return err
		}
	case KindFile:
		if err := unchanged(tgt, hash); err != nil {
			return err
		}
		b, err := os.ReadFile(backup)
		if err != nil {
			return fmt.Errorf("retro: backup: %w", err)
		}
		mode := fs.FileMode(0o644)
		if st, err := os.Stat(tgt); err == nil {
			mode = st.Mode().Perm()
		}
		if err := writeAtomic(tgt, b, mode); err != nil {
			return err
		}
	case KindCreated:
		if err := unchanged(tgt, hash); err != nil {
			return err
		}
		if err := os.Remove(tgt); err != nil {
			return err
		}
	case KindLessons:
		return fmt.Errorf("retro: lessons are not reverted by baton; delete the lines from %s in the vault", tgt)
	default:
		return fmt.Errorf("retro: unknown apply kind %q", kind)
	}
	now := d.now().Unix()
	for _, id := range ids {
		if _, err := d.DB.Exec(`UPDATE applies SET reverted_at = ? WHERE id = ?`, now, id); err != nil {
			return err
		}
	}
	recordEvent(d, "retro_revert", BatonProject(d).ID, fmt.Sprintf("%s reverted (%s)", item, filepath.Base(tgt)))
	return nil
}

func unchanged(path, want string) error {
	h, err := fileHash(path)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrChangedSince, path, err)
	}
	if h != want {
		return fmt.Errorf("%w: %s", ErrChangedSince, path)
	}
	return nil
}

// Followup is the outcome of one follow-up check.
type Followup struct {
	ItemID         string
	Metric         string
	Baseline, Now  float64
	Worse          bool
	RevertDecision string // new D- item when Worse
	ClosedFollowup string // T- item moved to Done
	ApplyIDs       []int64
}

// Followups checks applies older than FollowupDays that were neither reviewed
// nor reverted, per item: if the metric got worse by more than 10% (all
// metrics are lower-is-better; from a zero baseline any increase is worse) a
// "Revert <ID>?" decision is added; the "Check effect of <ID>" task is moved
// to Done with the numbers either way, and the applies are marked reviewed.
func Followups(_ context.Context, d Deps) ([]Followup, error) {
	now := d.now()
	rows, err := d.DB.Query(`SELECT id, item_ref, metric, baseline FROM applies
		WHERE reviewed_at = 0 AND reverted_at = 0 AND applied_at <= ? ORDER BY id`, now.AddDate(0, 0, -FollowupDays).Unix())
	if err != nil {
		return nil, err
	}
	byItem := map[string]*Followup{}
	var order []string
	for rows.Next() {
		var id int64
		var item, metric string
		var base float64
		if err := rows.Scan(&id, &item, &metric, &base); err != nil {
			_ = rows.Close()
			return nil, err
		}
		f := byItem[item]
		if f == nil {
			f = &Followup{ItemID: item, Metric: metric, Baseline: base}
			byItem[item] = f
			order = append(order, item)
		}
		f.ApplyIDs = append(f.ApplyIDs, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(order) == 0 {
		return nil, nil
	}
	m, err := Compute(d.DB, d.Prices, now, d.Cfg.BatonRepo)
	if err != nil {
		return nil, err
	}
	bp := BatonProject(d)
	ad := d.actions()
	var out []Followup
	for _, item := range order {
		f := byItem[item]
		evidence := "no metric recorded"
		if v, ok := m.Value(f.Metric); ok {
			f.Now = v
			f.Worse = (f.Baseline > 0 && v > f.Baseline*1.1) || (f.Baseline == 0 && v > 0)
			evidence = fmt.Sprintf("%s %.4g -> %.4g", f.Metric, f.Baseline, v)
		}
		if f.Worse {
			ids := make([]string, len(f.ApplyIDs))
			for i, id := range f.ApplyIDs {
				ids[i] = fmt.Sprint(id)
			}
			added, err := actions.Add(ad, bp, backlog.Item{
				Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: "Revert " + item + "?", Tags: []string{"retro"},
				Notes: []backlog.Note{
					{Key: backlog.KeyContext, Text: fmt.Sprintf("%s got worse since %s was applied: %s (more than 10%%).", f.Metric, item, evidence)},
					{Key: backlog.KeyOptions, Text: fmt.Sprintf("(a) revert with `baton revert %s`; (b) keep it", strings.Join(ids, "`, `baton revert "))},
					{Key: backlog.KeyRecommendation, Text: "(a) unless another change explains the numbers."},
				},
			})
			if err != nil {
				return out, err
			}
			f.RevertDecision = added.ID
			evidence += ", worse: " + added.ID
		}
		if t := openFollowup(bp, item); t != "" {
			if _, err := actions.Move(ad, bp, t, backlog.Done, "Evidence: "+evidence, false); err != nil {
				return out, err
			}
			f.ClosedFollowup = t
		}
		for _, id := range f.ApplyIDs {
			if _, err := d.DB.Exec(`UPDATE applies SET reviewed_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
				return out, err
			}
		}
		out = append(out, *f)
	}
	return out, nil
}

func openFollowup(bp projects.Project, item string) string {
	doc, err := backlog.OpenStore(bp.Path).Load()
	if err != nil {
		return ""
	}
	for _, it := range doc.Items() {
		if it.Status != backlog.Done && it.Title == "Check effect of "+item {
			return it.ID
		}
	}
	return ""
}

func recordEvent(d Deps, kind, projectID, text string) {
	if d.DB != nil {
		_ = events.Record(d.DB, kind, projectID, text)
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func fileHash(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return hashBytes(b), nil
}

func hashBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// writeAtomic writes b to a temp file in p's directory and renames it over p.
// A symlink at p is followed, so the link stays.
func writeAtomic(p string, b []byte, mode fs.FileMode) error {
	if st, err := os.Lstat(p); err == nil && st.Mode()&fs.ModeSymlink != 0 {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
	}
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".baton-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := os.Rename(name, p); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	ok = true
	return nil
}

// checkBranch refuses repo applies unless the baton repo has
// Cfg.RetroBranch (default main) checked out.
func checkBranch(ctx context.Context, d Deps) error {
	want := d.Cfg.RetroBranch
	if want == "" {
		want = "main"
	}
	out, err := d.git(ctx, d.Cfg.BatonRepo, "symbolic-ref", "--short", "-q", "HEAD")
	cur := strings.TrimSpace(out)
	if err != nil || cur == "" {
		return fmt.Errorf("retro: the baton repo has no branch checked out (detached HEAD); check out %s or set retro_branch in the config", want)
	}
	if cur != want {
		return fmt.Errorf("retro: the baton repo is on branch %s but retro commits only land on %s; check out %s or set retro_branch in the config", cur, want, want)
	}
	return nil
}

// lockApply takes DataDir/locks/retro-apply.lock without waiting, so the CLI
// and the UI cannot both pass the not-yet-applied check.
func lockApply(dataDir string) (func(), error) {
	dir := filepath.Join(dataDir, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("retro: lock dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "retro-apply.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("retro: lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrApplyBusy
		}
		return nil, fmt.Errorf("retro: lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
