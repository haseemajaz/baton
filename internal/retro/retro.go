// Package retro runs baton's weekly retrospective (spec section 5.7): it
// computes deterministic metrics, asks a model for at most three kit
// improvements, files them as D- decisions in baton's own BACKLOG.md, and
// applies an approved proposal (with backup, commit, follow-up and revert).
package retro

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Deps are the collaborators of the retro. Every external effect goes
// through them so tests can use fakes.
type Deps struct {
	DB    *state.DB
	Cfg   config.Config
	Vault brain.Vault // zero Root = no brain writes
	// Agent runs a model once and returns its final text.
	Agent func(ctx context.Context, model, prompt string) (string, error)
	// Git runs git in dir and returns its combined output.
	Git    func(ctx context.Context, dir string, args ...string) (string, error)
	Now    func() time.Time
	Prices usage.Prices
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Deps) git(ctx context.Context, dir string, args ...string) (string, error) {
	if d.Git == nil {
		return DefaultGit(ctx, dir, args...)
	}
	return d.Git(ctx, dir, args...)
}

func (d Deps) actions() actions.Deps { return actions.Deps{DB: d.DB, Now: d.Now} }

// LessonsNote is the brain note that collects retro lessons.
const LessonsNote = "06_Knowledge/Agent_Coding_Lessons.md"

// Options select what Run does.
type Options struct {
	DryRun  bool // compute and ask the agent, write nothing
	NoAgent bool // metrics and report only
}

// Added is a proposal filed as a decision.
type Added struct {
	ID, Title, DiffPath string
}

// Report is the outcome of Run.
type Report struct {
	Date     string
	Metrics  Metrics
	Top      []usage.SessionCost
	Added    []Added
	Skipped  []string // proposals dropped, with the reason
	Lessons  []string
	Path     string // written report file ("" for a dry run)
	Markdown string
	BrainErr error // the brain write failed; everything else was written
}

// BatonProject is baton's own repo as a project (the registered one when
// known, else a synthetic entry with the registry's ID scheme).
func BatonProject(d Deps) projects.Project { return batonProject(d.DB, d.Cfg.BatonRepo) }

func batonProject(db *state.DB, repo string) projects.Project {
	repo = filepath.Clean(repo)
	if db != nil {
		if p, ok := projects.ForPath(db, repo); ok && samePath(p.Path, repo) {
			return p
		}
	}
	return projects.Project{ID: projects.ID(repo), Path: repo, Name: filepath.Base(repo)}
}

// Run is the weekly retrospective: metrics, agent proposals filed as D-
// items with their diff in DataDir/proposals, the report in DataDir/retro and
// lessons in the brain.
func Run(ctx context.Context, d Deps, o Options) (Report, error) {
	now := d.now()
	r := Report{Date: now.Format(time.DateOnly)}
	m, err := Compute(d.DB, d.Prices, now, d.Cfg.BatonRepo)
	if err != nil {
		return r, err
	}
	r.Metrics = m
	if r.Top, err = usage.TopSessionsWith(d.DB, now.AddDate(0, 0, -7), 5, d.Prices); err != nil {
		return r, err
	}
	nameSessions(d.DB, r.Top)
	if !o.NoAgent {
		kit, err := LoadKit(d.Cfg)
		if err != nil {
			return r, err
		}
		out, _, err := RunAgent(ctx, d, BuildPrompt(m, r.Top, kit))
		if err != nil {
			return r, err
		}
		r.Lessons = out.Lessons
		var keep []Proposal
		for _, p := range out.Proposals {
			if reason := validate(d.Cfg, p); reason != "" {
				r.Skipped = append(r.Skipped, fmt.Sprintf("%s: %s", p.Title, reason))
				continue
			}
			keep = append(keep, p)
			if p.Lesson != "" {
				r.Lessons = append(r.Lessons, p.Lesson)
			}
		}
		if !o.DryRun {
			for _, p := range keep {
				a, err := fileProposal(d, p)
				if err != nil {
					return r, err
				}
				r.Added = append(r.Added, a)
			}
		} else {
			for _, p := range keep {
				r.Added = append(r.Added, Added{Title: p.Title})
			}
		}
	}
	r.Markdown = renderReport(r)
	if o.DryRun {
		return r, nil
	}
	r.Path = filepath.Join(d.Cfg.DataDir, "retro", r.Date+".md")
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o700); err != nil {
		return r, fmt.Errorf("retro dir: %w", err)
	}
	if err := writeAtomic(r.Path, []byte(r.Markdown), 0o600); err != nil {
		return r, err
	}
	r.BrainErr = writeBrain(d, r)
	return r, nil
}

func validate(cfg config.Config, p Proposal) string {
	if !IsMetric(p.Metric) {
		return fmt.Sprintf("metric %q is not one of %s", p.Metric, strings.Join(MetricNames, ", "))
	}
	fps, err := ParseDiff(p.Diff)
	if err != nil {
		return err.Error()
	}
	for _, fp := range fps {
		if _, err := resolve(cfg, fp); err != nil {
			return err.Error()
		}
	}
	return ""
}

// fileProposal adds the D- item of a weekly proposal.
func fileProposal(d Deps, p Proposal) (Added, error) {
	return fileDecision(d, backlog.Item{
		Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: p.Title, Tags: []string{"retro"},
		Notes: []backlog.Note{
			{Key: backlog.KeyContext, Text: p.Observation},
			{Key: backlog.KeyOptions, Text: "(a) apply (b) reject"},
			{Key: backlog.KeyRecommendation, Text: "(a) if the expected effect is worth it: " + p.ExpectedEffect},
		},
		Body: []string{"Metric: " + p.Metric, "Revert if: " + p.RevertIf},
	}, p.Diff)
}

// fileDecision adds the D- item to baton's backlog and writes its diff under the ID it got.
func fileDecision(d Deps, it backlog.Item, diff string) (Added, error) {
	bp := BatonProject(d)
	var added backlog.Item
	var diffPath string
	err := backlog.OpenStore(bp.Path).Update(func(doc *backlog.Document) error {
		n := doc.NextNum(backlog.KindDecision)
		rel := fmt.Sprintf("proposals/D-%d.diff", n)
		it.Notes = append(it.Notes, backlog.Note{Key: backlog.KeyDiff, Text: rel})
		added = *doc.Add(it)
		if added.ID != fmt.Sprintf("D-%d", n) {
			return fmt.Errorf("retro: expected D-%d, got %s", n, added.ID)
		}
		diffPath = filepath.Join(d.Cfg.DataDir, rel)
		if err := os.MkdirAll(filepath.Dir(diffPath), 0o700); err != nil {
			return fmt.Errorf("proposals dir: %w", err)
		}
		return writeAtomic(diffPath, []byte(diff), 0o600)
	})
	if err != nil {
		return Added{}, err
	}
	recordEvent(d, "item_added", bp.ID, added.ID+" "+added.Title)
	return Added{ID: added.ID, Title: added.Title, DiffPath: diffPath}, nil
}

func writeBrain(d Deps, r Report) error {
	if d.Vault.Root == "" {
		return nil
	}
	var errs []error
	if len(r.Lessons) > 0 {
		if err := ensureLessonsNote(d.Vault); err != nil {
			errs = append(errs, err)
		} else {
			var b strings.Builder
			for _, l := range r.Lessons {
				fmt.Fprintf(&b, "- %s: %s\n", r.Date, strings.Join(strings.Fields(l), " "))
			}
			if err := d.Vault.AppendSection(LessonsNote, "Lessons", b.String()); err != nil {
				errs = append(errs, err)
			}
		}
	}
	ids := make([]string, 0, len(r.Added))
	for _, a := range r.Added {
		ids = append(ids, a.ID)
	}
	summary := fmt.Sprintf("retro %s: %d proposals", r.Date, len(r.Added))
	if len(ids) > 0 {
		summary += " (" + strings.Join(ids, ", ") + ")"
	}
	summary += fmt.Sprintf(", %d lessons", len(r.Lessons))
	var links []string
	if len(r.Lessons) > 0 {
		links = append(links, strings.TrimSuffix(LessonsNote, ".md"))
	}
	if err := d.Vault.Log(summary, links...); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func ensureLessonsNote(v brain.Vault) error {
	if _, err := os.Stat(filepath.Join(v.Root, filepath.FromSlash(LessonsNote))); err == nil {
		return nil
	}
	body := "Lessons from baton's weekly retro and from single agent runs: what made agent coding cheaper or better, with numbers.\n\n## Lessons"
	err := v.Create(LessonsNote, "Agent Coding Lessons", []string{"baton", "agents"}, body)
	if errors.Is(err, brain.ErrExists) {
		return nil
	}
	return err
}

// nameSessions replaces project ids with project names for the report and the prompt.
func nameSessions(db *state.DB, top []usage.SessionCost) {
	list, err := projects.List(db, projects.Filter{})
	if err != nil {
		return
	}
	names := make(map[string]string, len(list))
	for _, p := range list {
		names[p.ID] = p.Name
	}
	for i := range top {
		if n, ok := names[top[i].Project]; ok {
			top[i].Project = n
		}
	}
}
