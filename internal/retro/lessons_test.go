package retro

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
)

func (f *fixture) answer(id, answer, sha string) error {
	f.t.Helper()
	_, err := actions.Decide(actions.Deps{DB: f.d.DB, BeforeDecide: DecideHook(f.d, sha), Now: f.d.Now}, BatonProject(f.d), id, answer)
	return err
}

func (f *fixture) lessonsNote() string {
	b, err := os.ReadFile(filepath.Join(f.d.Vault.Root, filepath.FromSlash(LessonsNote)))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func TestLessonsAreWrittenOnlyWhenApproved(t *testing.T) {
	f := newFixture(t)
	a, err := FileLessons(f.d, "r-5", "alpha T-5", []string{"Run the migration test first.", "- a dash stays text"})
	if err != nil {
		t.Fatal(err)
	}
	it := f.loadBacklog().Find(a.ID)
	if it == nil || it.Kind != backlog.KindDecision || it.Status != backlog.NeedsDecision || len(it.Tags) != 1 || it.Tags[0] != LessonTag {
		t.Fatalf("item = %+v", it)
	}
	if got := f.lessonsNote(); got != "" {
		t.Fatalf("the vault was written before the approval: %q", got)
	}
	shown := readFile(t, a.DiffPath)
	if err := f.answer(a.ID, "(a) apply", HashDiff([]byte(shown+"x"))); !errors.Is(err, ErrDiffChanged) {
		t.Fatalf("a text the owner did not see was applied: %v", err)
	}
	if err := f.answer(a.ID, "(a) apply", HashDiff([]byte(shown))); err != nil {
		t.Fatal(err)
	}
	note := f.lessonsNote()
	for _, want := range []string{"## Lessons", "- 2026-12-20: Run the migration test first. (alpha T-5)\n", "- 2026-12-20: - a dash stays text (alpha T-5)\n"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	doc := f.loadBacklog()
	if got := doc.Find(a.ID).Status; got != backlog.Done {
		t.Errorf("decision is %v", got)
	}
	for _, it := range doc.Items() {
		if strings.HasPrefix(it.Title, "Check effect of") {
			t.Errorf("lessons have no metric to follow up: %s", it.Title)
		}
	}
	// applied once: a second apply neither writes again nor blocks
	if _, err := Apply(context.Background(), f.d, a.ID); !errors.Is(err, ErrAlreadyApplied) || f.lessonsNote() != note {
		t.Errorf("second apply: %v", err)
	}
	later := f.d
	later.Now = func() time.Time { return testNow.AddDate(0, 0, FollowupDays+1) }
	if fs, err := Followups(context.Background(), later); err != nil || len(fs) != 0 {
		t.Errorf("followups = %v %v", fs, err)
	}
	var id int64
	if err := f.d.DB.QueryRow(`SELECT id FROM applies WHERE item_ref = ? AND kind = ?`, a.ID, KindLessons).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := Revert(context.Background(), f.d, id); err == nil || !strings.Contains(err.Error(), LessonsNote) {
		t.Errorf("revert must say to edit the note: %v", err)
	}
}

func TestLessonsRejectedOrVaultMissing(t *testing.T) {
	f := newFixture(t)
	a, err := FileLessons(f.d, "r-5", "alpha T-5", []string{"One."})
	if err != nil {
		t.Fatal(err)
	}
	noVault := f.d
	noVault.Vault.Root = ""
	if _, err := Apply(context.Background(), noVault, a.ID); err == nil {
		t.Error("an approval without a vault must fail, so the decision stays open")
	}
	if err := f.answer(a.ID, "(b) reject", ""); err != nil {
		t.Fatal(err)
	}
	if f.lessonsNote() != "" {
		t.Error("a rejected lesson was written")
	}
	if _, err := FileLessons(f.d, "r-5", "alpha T-5", nil); err == nil {
		t.Error("no lessons, no decision")
	}
}

func TestSkillIsCommittedToTheKitWhenApproved(t *testing.T) {
	f := newFixture(t)
	s := Skill{Name: "learned-sqlite-locks", Description: "Use when a test hangs on the state database.", Body: "# SQLite locks\n\n1. Close the rows.\n\n--- not a header\n", Why: "The run hung twice."}
	a, err := FileSkill(f.d, "r-5", "alpha T-5", s)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.repo, "kit", "skills", s.Name, "SKILL.md")
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the skill exists before the approval: %v", err)
	}
	run(t, f.repo, "commit", "-q", "-am", "backlog")
	card := f.loadBacklog().Find(a.ID)
	if text := card.Notes[0].Text; !strings.Contains(text, "./install.sh") || !strings.Contains(text, "agents on the server do not get it") {
		t.Errorf("the card must say where the skill takes effect: %s", text)
	}
	if err := f.answer(a.ID, "(a) apply", ""); !errors.Is(err, ErrUnseen) {
		t.Fatalf("a text that was not shown was approved: %v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused approval wrote the skill: %v", err)
	}
	if err := f.answer(a.ID, "(a) apply", HashDiff([]byte(readFile(t, a.DiffPath)))); err != nil {
		t.Fatal(err)
	}
	want := "---\nname: learned-sqlite-locks\ndescription: Use when a test hangs on the state database.\n---\n\n# SQLite locks\n\n1. Close the rows.\n\n--- not a header\n"
	if got := readFile(t, p); got != want {
		t.Errorf("skill = %q", got)
	}
	if log := run(t, f.repo, "log", "-1", "--format=%s"); !strings.Contains(log, "retro: apply "+a.ID) {
		t.Errorf("commit = %q", log)
	}
}

// An approval whose record failed leaves the decision open; approving again must not append twice.
func TestLessonsAreAppendedOnce(t *testing.T) {
	f := newFixture(t)
	a, err := FileLessons(f.d, "r-5", "alpha T-5", []string{"Run the migration test first."})
	if err != nil {
		t.Fatal(err)
	}
	sha := HashDiff([]byte(readFile(t, a.DiffPath)))
	if _, err := f.d.DB.Exec(`CREATE TRIGGER no BEFORE INSERT ON applies BEGIN SELECT RAISE(ABORT, 'disk'); END`); err != nil {
		t.Fatal(err)
	}
	if err := f.answer(a.ID, "(a) apply", sha); err == nil {
		t.Fatal("the failed record went unnoticed")
	}
	if _, err := f.d.DB.Exec(`DROP TRIGGER no`); err != nil {
		t.Fatal(err)
	}
	if err := f.answer(a.ID, "(a) apply", sha); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.lessonsNote(), "Run the migration test first."); n != 1 {
		t.Errorf("appended %d times", n)
	}
}
