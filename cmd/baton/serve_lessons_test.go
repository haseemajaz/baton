package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/settings"
)

// lessonAgent answers a tool-less run with a lesson.
type lessonAgent struct{ specs chan dispatch.RunSpec }

func (a lessonAgent) Run(_ context.Context, s dispatch.RunSpec) dispatch.RunResult {
	a.specs <- s
	return dispatch.RunResult{USD: 0.05, Summary: `{"lessons":["Close the rows before the next query."],"skill":null}`}
}

// The server reads a finished run through the dispatcher's own tool-less path, files the lesson as a
// decision, and the owner's answer writes it to the vault (T-78).
func TestServeProposesLessonsAfterARun(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	repo, baton := filepath.Join(root, "alpha"), filepath.Join(root, "baton")
	for _, dir := range []string{repo, baton, filepath.Join(root, "vault")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{repo, baton} {
		if err := os.WriteFile(filepath.Join(dir, "BACKLOG.md"), []byte("# Backlog\n\n## Needs decision\n\n## In review\n- [ ] T-1 Fix the hang @agent size:s\n\n## Done\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=Test", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.DataDir, cfg.VaultPath, cfg.BrainLockDir, cfg.BatonRepo, cfg.Roots = filepath.Join(root, "data"), filepath.Join(root, "vault"), filepath.Join(root, "locks"), baton, nil
	cfg.Git = config.GitCfg{Name: "Baton Test", Email: "baton@example.invalid"}
	cfg.Dispatch.MinFreeDiskPercent, cfg.Dispatch.MinMemAvailableMB = 0, 0
	cfg.Server = config.ServerCfg{PublicHost: e2eHost, AccessTeam: e2eTeam + ".cloudflareaccess.com", AccessAud: e2eAud,
		AllowedEmail: e2eEmail, ReposDir: filepath.Join(root, "repos"), WorktreesDir: filepath.Join(root, "worktrees"),
		ForgejoURL: "https://git.example.invalid", ForgejoOwner: "baton", CredentialsDir: filepath.Join(root, "creds")}
	e := openTestEnv(t, cfg)
	p := projects.Project{ID: projects.ID(repo), Path: repo, Name: "alpha", Profile: "private", Git: true, Track: projects.TrackTracked}
	if _, err := projects.Sync(e.db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(e.db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, reason, started, ended)
		VALUES ('r-1', ?, 'T-1', 'claude', 'm', 's', 'b', 'main', '', 'failed', 'gates failed', ?, ?)`, p.ID, time.Now().Add(-time.Hour).Unix(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	// the reading has been on since before the run ended
	if err := settings.Set(e.db, "lessons_since", "0"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := lessonAgent{specs: make(chan dispatch.RunSpec, 10)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sv, err := buildServe(ctx, e, log, 7420, serveDeps{Creds: credentials.NewMemory(), Notify: &sentLog{}, LessonsEvery: 100 * time.Millisecond,
		Runner: func(string) dispatch.Runner { return agent }})
	if err != nil {
		t.Fatal(err)
	}
	sv.start(ctx)
	var id string
	for end := time.Now().Add(30 * time.Second); id == "" && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		doc, err := backlog.OpenStore(baton).Load()
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range doc.Items() {
			if it.Kind == backlog.KindDecision && it.Status == backlog.NeedsDecision {
				id = it.ID
			}
		}
	}
	cancel()
	sv.close(log)
	if id == "" {
		t.Fatal("no lesson was proposed")
	}
	if s := <-agent.specs; !s.NoTools || !strings.Contains(s.Prompt, "gates failed") {
		t.Errorf("the reader must be a run without tools that sees how the run ended: %+v", s)
	}
	note := filepath.Join(cfg.VaultPath, filepath.FromSlash(retro.LessonsNote))
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatalf("the vault was written before the owner's answer: %v", err)
	}
	// `baton decide` shows no diff, so it cannot approve a learned text
	if _, err := actions.Decide(e.deps(), retro.BatonProject(e.retroDeps()), id, "(a) apply"); !errors.Is(err, retro.ErrUnseen) {
		t.Fatalf("approved without the shown text: %v", err)
	}
	diff, err := os.ReadFile(filepath.Join(cfg.DataDir, "proposals", id+".diff"))
	if err != nil {
		t.Fatal(err)
	}
	shown := e.deps()
	shown.BeforeDecide = retro.DecideHook(e.retroDeps(), retro.HashDiff(diff))
	if _, err := actions.Decide(shown, retro.BatonProject(e.retroDeps()), id, "(a) apply"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(note); !strings.Contains(string(b), "Close the rows before the next query. (alpha T-1)") {
		t.Errorf("note = %s", b)
	}
}
