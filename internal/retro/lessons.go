package retro

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"baton/internal/agents"
	"baton/internal/backlog"
)

// Lessons and skills learned from single runs (T-78, internal/lessons) are filed here as decisions
// with a Diff note, like the weekly retro's proposals, so the owner sees exactly what an approval
// writes and the approval is bound to that text (DiffSHA256).

// LessonTag marks the decisions that propose lessons or a skill learned from a run.
const LessonTag = "lesson"

// KindLessons is the applies.kind of lessons appended to LessonsNote in the vault.
const KindLessons = "lessons"

// SkillPrefix starts the name of every skill learned from a run (kit_test.go knows it).
const SkillPrefix = "learned-"

// Skill is a proposed kit skill. The caller has cleaned and bounded the texts.
type Skill struct {
	Name        string // SkillPrefix + words
	Description string // one line starting with "Use "
	Body        string // markdown
	Why         string // one line for the decision's context
}

// SkillPath is where a skill lives in the baton repo.
func SkillPath(name string) string { return "kit/skills/" + name + "/SKILL.md" }

func (s Skill) text() string {
	return "---\nname: " + s.Name + "\ndescription: " + s.Description + "\n---\n\n" + strings.TrimSpace(s.Body) + "\n"
}

// RunMark ends the sentence of a proposal's context that names the run it comes from, so an
// interrupted reader does not file it again.
func RunMark(runID string) string { return "(run " + runID + ")" }

// FileLessons files one decision that appends the lessons (one line each) to LessonsNote when it is
// approved. source names the run they come from ("alpha T-5"), runID is its id.
func FileLessons(d Deps, runID, source string, lessons []string) (Added, error) {
	var lines []string
	for _, l := range lessons {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, fmt.Sprintf("- %s: %s (%s)", d.now().Format(time.DateOnly), l, source))
		}
	}
	if len(lines) == 0 {
		return Added{}, errors.New("retro: no lessons to propose")
	}
	it := lessonItem("Add lessons from "+source+"?",
		fmt.Sprintf("%d lesson(s) from the run of %s %s. Approving appends the lines below to %s in the vault.", len(lines), source, RunMark(runID), LessonsNote),
		"(a) if they are true and will help a later run; else (b).")
	return fileDecision(d, it, addedText(LessonsNote, LessonsNote, lines))
}

// FileSkill files one decision that creates the skill in the kit when it is approved.
func FileSkill(d Deps, runID, source string, s Skill) (Added, error) {
	it := lessonItem("Add the skill "+s.Name+" from "+source+"?",
		fmt.Sprintf("%s Approving commits %s to the baton repo on this server. Claude Code and Codex use it only on the Mac, "+
			"once the commit is in the Mac's checkout of baton and ./install.sh has run there; agents on the server do not get it. "+
			"Learned from a run %s.", s.Why, SkillPath(s.Name), RunMark(runID)),
		"(a) if the problem will come back; read the whole skill first, agents will follow it.")
	it.Body = []string{"Metric: " + MetricGateFailRate, "Revert if: gates fail more often than before the skill."}
	return fileDecision(d, it, addedText("", SkillPath(s.Name), strings.Split(strings.TrimSuffix(s.text(), "\n"), "\n")))
}

func lessonItem(title, context, recommendation string) backlog.Item {
	return backlog.Item{
		Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: title, Tags: []string{LessonTag},
		Notes: []backlog.Note{
			{Key: backlog.KeyContext, Text: context},
			{Key: backlog.KeyOptions, Text: "(a) apply (b) reject"},
			{Key: backlog.KeyRecommendation, Text: recommendation},
		},
	}
}

// addedText is a unified diff that only adds lines (oldPath "" creates newPath).
func addedText(oldPath, newPath string, lines []string) string {
	if oldPath == "" {
		oldPath = "/dev/null"
	}
	return fmt.Sprintf("--- %s\n+++ %s\n@@ -0,0 +1,%d @@\n+%s\n", oldPath, newPath, len(lines), strings.Join(lines, "\n+"))
}

// lessonLines returns the lines of a lessons proposal: a diff whose only target is LessonsNote and
// that only adds lines. ok is false for any other diff.
func lessonLines(fps []FilePatch) (lines []string, ok bool) {
	if len(fps) != 1 || fps[0].Old != LessonsNote || fps[0].New != LessonsNote {
		return nil, false
	}
	for _, h := range fps[0].Hunks {
		if strings.HasPrefix(h, "@@") {
			continue
		}
		l, added := strings.CutPrefix(h, "+")
		if !added {
			return nil, false
		}
		lines = append(lines, l)
	}
	return lines, len(lines) > 0
}

// applyLessons appends approved lessons to the vault note and records the apply. There is no metric
// and so no follow-up: the row counts as reviewed.
func applyLessons(d Deps, itemID string, lines []string) ([]Applied, error) {
	if d.Vault.Root == "" {
		return nil, errors.New("retro: no vault is configured (vault_path), so the lessons have nowhere to go")
	}
	if err := ensureLessonsNote(d.Vault); err != nil {
		return nil, err
	}
	text := strings.Join(lines, "\n")
	// an earlier approval whose record failed has appended them already
	file, err := d.Vault.File(LessonsNote)
	if err != nil {
		return nil, err
	}
	note, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("retro: %w", err)
	}
	have := map[string]bool{}
	for _, l := range strings.Split(string(note), "\n") {
		have[strings.TrimSpace(l)] = true
	}
	missing := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return have[strings.TrimSpace(l)] })
	if len(missing) > 0 {
		if err := d.Vault.AppendSection(LessonsNote, "Lessons", strings.Join(missing, "\n")); err != nil {
			return nil, err
		}
	}
	now := d.now().Unix()
	res, err := d.DB.Exec(`INSERT INTO applies (item_ref, kind, target, post_hash, applied_at, reviewed_at) VALUES (?, ?, ?, ?, ?, ?)`,
		itemID, KindLessons, LessonsNote, hashBytes([]byte(text)), now, now)
	if err != nil {
		return nil, fmt.Errorf("retro: record apply: %w", err)
	}
	a := Applied{Target: LessonsNote, Kind: KindLessons}
	a.ID, _ = res.LastInsertId()
	_ = agents.RecordBrainEvent(d.DB, agents.BrainEvent{Tool: "baton", Op: "write", Target: LessonsNote, Origin: "baton"})
	recordEvent(d, "retro_apply", BatonProject(d).ID, fmt.Sprintf("%s applied (%d lessons)", itemID, len(lines)))
	return []Applied{a}, nil
}
