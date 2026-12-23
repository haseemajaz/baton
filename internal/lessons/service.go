// Package lessons reads every finished agent run once and proposes what a later run should know: short
// lessons for the vault and, from a solved problem, a skill for the kit (T-78). It only proposes: each
// proposal is a decision in baton's own backlog, and nothing reaches the vault or the kit until the
// owner approves it (retro.DecideHook applies exactly the text he saw).
package lessons

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/runlog"
	"baton/internal/settings"
)

const (
	// Window is how long after its end a run is still read (while the dispatcher was paused, or the
	// owner had enough open proposals).
	Window = 7 * 24 * time.Hour
	// MaxOpen is how many open lesson decisions stop the reading: more would only pile up unread.
	MaxOpen = 5

	maxLessons    = 2 // of one run
	maxLesson     = 300
	maxSkillWords = 350 // kit_test.go allows a learned skill 400 with its frontmatter
	maxDesc       = 200
	pastProposals = 40 // runs whose proposals the prompt lists
	defaultEvery  = 2 * time.Minute

	maxTries   = 3 // of one run, when the reader could not start or the platform failed it
	retryDelay = 15 * time.Minute
	// keySince is the setting that holds when the reading was first on (unix seconds).
	keySince = "lessons_since"
)

// Reader runs the tool-less agent (dispatch.Dispatcher.RunRoutine).
type Reader interface {
	RunRoutine(ctx context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error)
}

// Service reads finished runs.
type Service struct {
	Reader Reader
	// Retro files the proposals; its DB, Cfg, Vault and Now are used here too.
	Retro retro.Deps
	// Secrets returns the stored secrets, masked in what the model reads and refused in what it writes.
	// An error stops the reading.
	Secrets func() ([]string, error)
	Log     *slog.Logger
	// Every is the scan interval (0 = 2 min).
	Every time.Duration
}

func (s *Service) now() time.Time {
	if s.Retro.Now != nil {
		return s.Retro.Now()
	}
	return time.Now()
}

func (s *Service) warn(msg string, args ...any) {
	l := s.Log
	if l == nil {
		l = slog.Default()
	}
	l.Warn("lessons: "+msg, args...)
}

// Run scans until ctx ends.
func (s *Service) Run(ctx context.Context) {
	every := s.Every
	if every <= 0 {
		every = defaultEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick reads the runs that ended since the last one. It needs the server role (the reader is a
// tool-less run in the sandbox), `[dispatch] lessons` and a baton repo to file the decisions in.
func (s *Service) Tick(ctx context.Context) {
	cfg, db := s.Retro.Cfg, s.Retro.DB
	if cfg.Role != config.RoleServer || !cfg.Dispatch.Lessons || cfg.BatonRepo == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(cfg.BatonRepo, "BACKLOG.md")); err != nil {
		return // no checkout of baton here: there is no backlog to propose in
	}
	since, err := s.since()
	if err != nil {
		s.warn("start time", "err", err)
		return
	}
	if oldest := s.now().Add(-Window); oldest.After(since) {
		since = oldest
	}
	runs, err := unread(db, since)
	if err != nil {
		s.warn("runs", "err", err)
		return
	}
	for _, id := range runs {
		if ctx.Err() != nil {
			return
		}
		if n, err := s.open(); err != nil || n >= MaxOpen {
			if err != nil {
				s.warn("backlog", "err", err)
			}
			return
		}
		r, err := dispatch.GetRunByID(db, id)
		if err != nil || dispatch.WasRetried(r) {
			continue
		}
		p, err := projects.Get(db, r.ProjectID)
		if err != nil || p.Track != projects.TrackTracked || !p.Git || cfg.Policy().Hidden(p.Profile, p.Name) {
			continue // a work project's runs are never read: a lesson would carry them into the vault and the kit
		}
		if retryAt(db, id).After(s.now()) {
			return // the oldest one first, so a failure that stays costs one run's tries, not every run's
		}
		if !s.read(ctx, p, r) {
			return
		}
	}
}

// since is the first time the reading was on: the runs that ended before it stay unread.
func (s *Service) since() (time.Time, error) {
	if n, err := strconv.ParseInt(settings.Get(s.Retro.DB, keySince, ""), 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	now := s.now()
	return now, settings.Set(s.Retro.DB, keySince, strconv.FormatInt(now.Unix(), 10))
}

// filedBefore reports whether baton's backlog already holds a proposal from the run.
func (s *Service) filedBefore(runID string) (bool, error) {
	doc, err := backlog.OpenStore(retro.BatonProject(s.Retro).Path).Load()
	if err != nil {
		return false, err
	}
	for _, it := range doc.Items() {
		if slices.Contains(it.Tags, retro.LessonTag) && slices.ContainsFunc(it.Notes, func(n backlog.Note) bool {
			return n.Key == backlog.KeyContext && strings.Contains(n.Text, retro.RunMark(runID))
		}) {
			return true, nil
		}
	}
	return false, nil
}

// open counts the lesson decisions that wait for the owner.
func (s *Service) open() (int, error) {
	doc, err := backlog.OpenStore(retro.BatonProject(s.Retro).Path).Load()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, it := range doc.Items() {
		if it.Kind == backlog.KindDecision && it.Status == backlog.NeedsDecision && slices.Contains(it.Tags, retro.LessonTag) {
			n++
		}
	}
	return n, nil
}

// read lets the model read one run and files what it proposes; false ends the tick.
func (s *Service) read(ctx context.Context, p projects.Project, r dispatch.Run) bool {
	db := s.Retro.DB
	var secrets []string
	if s.Secrets != nil {
		var err error
		if secrets, err = s.Secrets(); err != nil {
			s.warn("stored secrets cannot be read, so they could not be masked", "err", err)
			return false
		}
	}
	past, pastSkills, err := earlier(db, pastProposals)
	if err != nil {
		s.warn("earlier proposals", "err", err)
		return false
	}
	prompt, err := s.prompt(ctx, p, r, past, pastSkills, secrets)
	if err != nil {
		s.warn("prompt", "run", r.ID, "err", err)
		return true
	}
	filed, err := s.filedBefore(r.ID)
	if err != nil {
		s.warn("backlog", "err", err)
		return false
	}
	tries, err := claim(db, r.ID, s.now())
	if err != nil {
		s.warn("claim", "run", r.ID, "err", err)
		return false // unclaimed, it could be paid for again and again
	}
	rec := record{runID: r.ID, at: s.now(), outcome: outcomeWaiting}
	switch {
	case filed: // interrupted after the filing
		if err := finish(db, r.ID, OutcomeProposed); err != nil {
			s.warn("save", "run", r.ID, "err", err)
			return false
		}
		return true
	case tries > maxTries:
		rec.outcome, rec.detail = OutcomeFailed, "interrupted every time it was read"
		return s.keep(rec)
	}
	res, err := s.Reader.RunRoutine(ctx, dispatch.RoutineJob{ProjectID: p.ID, Name: "Lessons of " + r.ItemID,
		ItemID: dispatch.LessonsItemPrefix + r.ItemID, Size: "s", Prompt: prompt, NoTools: true, NoProfile: true})
	rec.readerRun = res.Run.ID
	// later counts the try and releases the run for another one, while it has tries left
	later := func(why string) {
		rec.detail, rec.retryAfter = why, s.now().Add(retryDelay)
		if tries >= maxTries {
			rec.outcome, rec.retryAfter = OutcomeFailed, time.Time{}
		}
		s.warn("a run was not read", "run", r.ID, "try", tries, "why", why)
	}
	switch {
	case errors.Is(err, dispatch.ErrBusy):
		rec.refund = 1
		return s.keep(rec) // another project may have a free slot
	case errors.Is(err, dispatch.ErrNotNow), ctx.Err() != nil, res.Run.Reason == dispatch.ReasonInterrupted:
		rec.refund = 1
		if err != nil {
			rec.detail = "waits: " + err.Error()
		}
		s.keep(rec)
		return false
	case err != nil && res.Run.ID == "": // nothing started: a restarting runner, say
		later(err.Error())
	case err != nil:
		rec.outcome, rec.detail = OutcomeFailed, err.Error()
	case res.Infra != "":
		later(res.Run.Reason)
	case res.Run.State != dispatch.StateDone:
		rec.outcome, rec.detail = OutcomeFailed, res.Run.Reason
	default:
		a, perr := parse(res.Text)
		if perr != nil {
			rec.outcome, rec.detail = OutcomeFailed, perr.Error()
			break
		}
		if !solved(r) {
			a.Skill = nil
		}
		ls, sk := s.clean(a, secrets, pastSkills)
		ls = slices.DeleteFunc(ls, func(l string) bool { return slices.Contains(past, l) })
		s.file(p, r, ls, sk, &rec)
	}
	if rec.outcome == OutcomeFailed {
		s.warn("a run was not read", "run", r.ID, "why", rec.detail)
	}
	return s.keep(rec) && rec.outcome != OutcomeFailed && rec.outcome != outcomeWaiting
}

// keep saves rec; false ends the tick.
func (s *Service) keep(rec record) bool {
	if err := save(s.Retro.DB, rec); err != nil {
		s.warn("save", "run", rec.runID, "err", err)
		return false
	}
	return true
}

// room reports whether one more proposal may wait for the owner.
func (s *Service) room(rec *record) bool {
	n, err := s.open()
	if err == nil && n < MaxOpen {
		return true
	}
	rec.detail = "not everything was proposed: too many open proposals"
	if err != nil {
		rec.detail = err.Error()
	}
	return false
}

// file turns the cleaned answer into decisions and notes them in rec.
func (s *Service) file(p projects.Project, r dispatch.Run, ls []string, sk *retro.Skill, rec *record) {
	source := backlog.CleanTitle(p.Name, 60) + " " + r.ItemID
	rec.outcome = OutcomeNothing
	if len(ls) > 0 && s.room(rec) {
		a, err := retro.FileLessons(s.Retro, r.ID, source, ls)
		if err != nil {
			rec.outcome, rec.detail = OutcomeFailed, err.Error()
			return
		}
		rec.outcome, rec.lessons, rec.lessonsRef = OutcomeProposed, ls, a.ID
		// noted at once: an interruption from here on must not lose what was filed
		filed := *rec
		filed.outcome = outcomeClaimed
		s.keep(filed)
	}
	if sk != nil && s.room(rec) {
		a, err := retro.FileSkill(s.Retro, r.ID, source, *sk)
		if err != nil {
			rec.detail = err.Error()
			s.warn("skill not proposed", "run", r.ID, "err", err)
			return
		}
		rec.outcome, rec.skill, rec.skillRef = OutcomeProposed, sk.Name, a.ID
	}
}

// solved reports whether the run ended with work that passed the gate: only a problem that was solved
// can teach a skill, and only such a run's diff has passed Baton's secret scan.
func solved(r dispatch.Run) bool {
	return r.GatedSHA != "" && (r.State == dispatch.StateReview || r.State == dispatch.StateMerged) && !dispatch.NoNewWork(r)
}

var skillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+){0,5}$`)

// clean keeps of an answer what may be shown to the owner: bounded plain text without a secret, a
// restricted term or a name that is taken. What does not fit is dropped, not repaired.
func (s *Service) clean(a answer, secrets, pastSkills []string) (ls []string, sk *retro.Skill) {
	pol := s.Retro.Cfg.Policy()
	bad := func(t string) bool { return pol.Mentions(t) || runlog.Redact(t, secrets) != t }
	line := func(t string) string { return strings.Join(strings.Fields(backlog.StripControl(t)), " ") }
	for _, l := range a.Lessons {
		if l = line(l); l == "" || utf8.RuneCountInString(l) > maxLesson || bad(l) || slices.Contains(ls, l) {
			continue
		}
		if ls = append(ls, l); len(ls) == maxLessons {
			break
		}
	}
	if a.Skill == nil {
		return ls, nil
	}
	name := strings.TrimPrefix(strings.TrimSpace(a.Skill.Name), retro.SkillPrefix)
	k := retro.Skill{Name: retro.SkillPrefix + name, Description: line(a.Skill.Description),
		Body: strings.TrimSpace(backlog.StripControl(a.Skill.Body)), Why: backlog.CleanTitle(a.Skill.Why, maxLesson)}
	words := len(strings.Fields(k.Body))
	_, statErr := os.Lstat(filepath.Join(s.Retro.Cfg.BatonRepo, "kit", "skills", k.Name))
	switch {
	case !skillName.MatchString(name) || len(name) > 50 || slices.Contains(pastSkills, k.Name) || !errors.Is(statErr, os.ErrNotExist),
		// the rules of kit_test.go: "Use ..." and nothing YAML would cut or read as another value
		!strings.HasPrefix(k.Description, "Use ") || strings.Contains(k.Description, " #") || strings.Contains(k.Description, ": "),
		strings.HasSuffix(k.Description, ":"),
		utf8.RuneCountInString(k.Description) > maxDesc,
		words == 0 || words > maxSkillWords || len(k.Body) > 10*maxSkillWords,
		bad(k.Name + "\n" + k.Description + "\n" + k.Body + "\n" + k.Why):
		return ls, nil
	}
	return ls, &k
}
