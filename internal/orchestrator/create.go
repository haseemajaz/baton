package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/events"
	"baton/internal/gitsync"
	"baton/internal/projects"
)

// gitignore is the standard ignore list every new repo starts with.
const gitignore = `.env
.env.*
!.env.example
node_modules/
.venv/
__pycache__/
dist/
build/
*.log
*.sqlite
*.db
.DS_Store
`

// applyCreate makes the proposed project: repo, first commit with README.md,
// AGENTS.md, CLAUDE.md and BACKLOG.md (the tasks), push, registration, then the
// brain note. The note is best-effort: when the vault cannot be written the
// project stays and the result says why the note was skipped.
func (s *Service) applyCreate(ctx context.Context, prop Proposal, c Choice, who string) (Result, error) {
	if prop.NewProject == nil {
		return Result{}, fmt.Errorf("%w: this proposal files tasks; use File", ErrInvalid)
	}
	if s.Projects == nil {
		return Result{}, fmt.Errorf("%w: creating projects is not set up on this server", ErrUnavailable)
	}
	name := prop.NewProject.Name
	telegram := c.Held
	if telegram {
		// From Telegram only with the switch on, within the daily cap, and never anything that names
		// a restricted term; the answers say nothing about why beyond "not available".
		if err := s.telegramCreateAllowed(prop); err != nil {
			return Result{}, err
		}
	}
	if strings.TrimSpace(c.Name) != "" {
		n, ok := NormalizeName(c.Name)
		if !ok {
			return Result{}, fmt.Errorf("%w: a project name is 2 to 40 characters of a-z, 0-9 and -", ErrInvalid)
		}
		name = n
	}
	if s.Cfg.Policy().Reserved(name) {
		return Result{}, fmt.Errorf("%w: that project name is reserved", ErrInvalid)
	}
	if cat, err := s.Catalogue(); err != nil {
		return Result{}, err
	} else if _, taken := cat.ByName(name); taken {
		return Result{}, fmt.Errorf("%w: a project named %s already exists", ErrInvalid, name)
	}
	tasks, err := editedTasks(prop, c)
	if err != nil {
		return Result{}, err
	}
	src := "Baton Ask"
	if telegram {
		src = "Telegram"
		for i := range tasks {
			tasks[i] = withRisk(tasks[i], c.risk)
		}
	}
	// With the autostart switch on a Telegram project's agents are allowed and its first tasks are
	// not held (risk-tagged ones still are); otherwise it starts held like any new project.
	auto := telegram && s.TelegramAutostart()
	date := s.now().Format(time.DateOnly)
	noteRel := notePathFor(name)
	backlogMD, err := s.firstBacklog(tasks, telegram, auto)
	if err != nil {
		return Result{}, err
	}
	created, err := s.Projects.CreateProject(ctx, gitsync.NewProject{
		Name:    name,
		Message: "Create " + name + " from " + src,
		Files: []gitsync.File{
			{Path: "README.md", Content: []byte(fmt.Sprintf("# %s\n\n%s\n\nCreated from %s on %s.\n", name, prop.NewProject.Summary, src, date))},
			{Path: "AGENTS.md", Content: []byte(agentsMD(name, noteRel))},
			{Path: "CLAUDE.md", Content: []byte("@AGENTS.md\n")},
			{Path: "BACKLOG.md", Content: backlogMD},
			{Path: ".gitignore", Content: []byte(gitignore)},
		},
	})
	if err != nil {
		return Result{}, mapCreateError(err)
	}
	res := Result{
		Message:  fmt.Sprintf("Created project %s (repo %s) with %d task(s).", name, created.Repo, len(tasks)),
		Created:  &Created{ProjectID: created.ProjectID, Name: name, Repo: created.Repo, Path: created.Dir},
		Warnings: created.Warnings,
	}
	for _, t := range tasks {
		res.Items = append(res.Items, ItemRef{ProjectID: created.ProjectID, Project: name, Title: t.Title})
	}
	if err := s.writeNote(created.ProjectID, name, noteRel, prop, created.Repo, src); err != nil {
		res.Created.NoteSkipped = err.Error()
		res.Warnings = append(res.Warnings, "Brain note skipped: "+err.Error())
	} else {
		res.Created.Note = noteRel
	}
	if telegram {
		s.finishTelegramCreate(&res, created.ProjectID, name, created.Repo, who, auto)
		return res, nil
	}
	res.Warnings = append(res.Warnings, "Agents are held on this project: allow them on its Projects page when you want tasks to run on their own.")
	_ = events.Record(s.DB, "backlog", created.ProjectID, fmt.Sprintf("Ask: created project %s (repo %s) by %s", name, created.Repo, who))
	return res, nil
}

func mapCreateError(err error) error {
	switch {
	case errors.Is(err, gitsync.ErrBadName):
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	case errors.Is(err, gitsync.ErrRepoExists), errors.Is(err, gitsync.ErrDirExists):
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return err
}

// firstBacklog renders the new project's BACKLOG.md: the proposed tasks, Ready,
// with the same bodies the Board's add would file.
func (s *Service) firstBacklog(tasks []Task, telegram, auto bool) ([]byte, error) {
	doc := backlog.New()
	prev := ""
	for _, t := range tasks {
		release := telegram && auto && len(t.RiskTags) == 0
		it := backlog.Item{Kind: backlog.KindTask, Title: t.Title, Status: backlog.Ready, Owner: "agent", Size: t.Size,
			Notes: []backlog.Note{{Key: backlog.KeyContext, Text: s.noteFor(telegram, release)}}}
		if telegram {
			if !release {
				it.Tags = append(it.Tags, backlog.TagHeld)
			}
			it.Tags = append(it.Tags, t.RiskTags...)
		}
		if t.AfterPrevious && prev != "" {
			it.Body = append(it.Body, "After "+prev)
		}
		it.Body = append(it.Body, bodyLines(t.Body)...)
		prev = doc.Add(it).ID
	}
	b := doc.Bytes()
	if _, problems := backlog.Parse(b); len(problems) > 0 {
		return nil, fmt.Errorf("orchestrator: the proposed backlog does not parse: %s", problems[0].Msg)
	}
	return b, nil
}

func agentsMD(name, noteRel string) string {
	return fmt.Sprintf(`# %s

Private project. Engineering standards: skill `+"`standards-core`"+`, the language skill and `+"`standards-<profile>`"+` where one exists.
Backlog: `+"`BACKLOG.md`"+`. Brain note: `+"`%s`"+`.
`, name, noteRel)
}

// notePathFor is the project's brain note: 02_Projects/<Name>/<Name>.md, with
// Name the project name in CamelCase ("garage-door" -> "GarageDoor").
func notePathFor(name string) string {
	var b strings.Builder
	for _, part := range strings.Split(name, "-") {
		if part == "" {
			continue
		}
		r := []rune(part)
		r[0] = unicode.ToUpper(r[0])
		b.WriteString(string(r))
	}
	return path.Join("02_Projects", b.String(), b.String()+".md")
}

// writeNote creates the project's brain note stub with the vault's own write
// rules (flock, atomic replace, no write beside a conflict copy) and links it
// as the project's note.
func (s *Service) writeNote(projectID, name, rel string, prop Proposal, repo, src string) error {
	if s.Vault.Root == "" {
		return errors.New("no vault is configured on this server")
	}
	var links strings.Builder
	for _, src := range prop.Sources {
		links.WriteString("- [[" + strings.TrimSuffix(src, ".md") + "]]\n")
	}
	if f := prop.NewProject.BrainFolder; f != "" {
		links.WriteString("- Related area: `" + f + "`\n")
	}
	body := "## Status\n\nNew, created from " + src + " on " + s.now().Format(time.DateOnly) + ".\n\n" +
		"## Summary\n\n" + prop.NewProject.Summary + "\n\n" +
		"## Where\n\nRepo `" + repo + "` on the Baton Forgejo; clone on the VM. Backlog in `BACKLOG.md`.\n"
	if links.Len() > 0 {
		body += "\n## Grounded in\n\n" + links.String()
	}
	if err := s.Vault.Create(rel, name, []string{"project", name}, body); err != nil {
		switch {
		case errors.Is(err, brain.ErrExists):
			return fmt.Errorf("a note already exists at %s", rel)
		case errors.Is(err, brain.ErrConflictCopy):
			return errors.New("the vault has a conflict copy of that note; resolve it in Obsidian first")
		}
		return err
	}
	return projects.SetBrainNote(s.DB, projectID, rel)
}
