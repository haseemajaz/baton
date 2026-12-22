package routines

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/projects"
)

// planTask is one task of a plan answer.
type planTask struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Size  string `json:"size"`
	// NeedsOwner: the agent says the task needs a path or a size the autopilot never merges on its own.
	NeedsOwner bool `json:"needs_owner"`
}

// Limits on a filed task's text.
const (
	maxTaskTitle = 100
	maxBodyLines = 8
	maxBodyRunes = 1200
)

// parsePlan reads the agent's answer: the last fenced json block, else the last top-level object
// that has a "tasks" key. The agent's prose around it is the plan's note.
func parsePlan(text string) (tasks []planTask, note string, err error) {
	raw, note := lastJSON(text)
	if raw == "" {
		return nil, note, errors.New("the answer has no json block with tasks")
	}
	var ans struct {
		Tasks *[]planTask `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(raw), &ans); err != nil || ans.Tasks == nil {
		return nil, note, errors.New("the json block is not {\"tasks\": [...]}")
	}
	return *ans.Tasks, note, nil
}

// lastJSON returns the body of the last ```json fence (or ``` fence holding an object) and the text
// without it.
func lastJSON(text string) (raw, rest string) {
	const fence = "```"
	end := strings.LastIndex(text, fence)
	if end > 0 {
		if start := strings.LastIndex(text[:end], fence); start >= 0 {
			body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text[start+len(fence):end]), "json"))
			if strings.HasPrefix(body, "{") {
				return body, strings.TrimSpace(text[:start])
			}
		}
	}
	// No fence: a message that is the object itself, or whose last line starts it.
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
		return t, ""
	}
	if i := strings.LastIndex(text, "\n{"); i >= 0 {
		if body := strings.TrimSpace(text[i+1:]); json.Valid([]byte(body)) {
			return body, strings.TrimSpace(text[:i])
		}
	}
	return "", strings.TrimSpace(text)
}

func normTitle(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		letter := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r > 127
		return !letter
	}), " "))
}

// filePlan files the agent's tasks in the project through actions.Add, the Board's path. The agent
// never writes the backlog: every title and body is cleaned like Ask's (backlog.CleanTitle,
// QuoteBody), at most b.want tasks are taken, a title already open (or already filed in this batch)
// is dropped. filed is one "T-12 Title" per line; note is the agent's own words.
func (s *Service) filePlan(r Routine, p projects.Project, b planBrief, answer string) (filed, note string, err error) {
	tasks, note, err := parsePlan(answer)
	if err != nil {
		return "", note, err
	}
	have := map[string]bool{}
	for _, t := range b.titles {
		have[normTitle(t)] = true
	}
	day := s.now().In(s.loc()).Format("2006-01-02")
	var lines []string
	for _, t := range tasks {
		if len(lines) >= b.want {
			break
		}
		// The untruncated title is what counts as taken: a long title cut to 100 must not dodge the check.
		if have[normTitle(t.Title)] {
			continue
		}
		title := backlog.CleanTitle(t.Title, maxTaskTitle)
		if title == "" || have[normTitle(title)] {
			continue
		}
		size := strings.ToLower(strings.TrimSpace(t.Size))
		if size != "s" && size != "m" && size != "l" {
			size = defaultSize
		}
		if sizeRank(size) > sizeRank(r.MaxSize) {
			size = r.MaxSize // the agent may not propose more than the routine allows
		}
		why := needsOwner(t, b.limits.globs)
		autostart := r.Autostart && why == ""
		ctxNote := contextNote(r, day, autostart)
		it := backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready, Owner: "agent", Size: size,
			Tags: []string{TagRoutine}}
		if why != "" {
			// never started or auto-merged without the owner: held whatever the routine's autostart says
			it.Tags = append(it.Tags, backlog.TagNeedsOwner)
			ctxNote += "; needs the owner: " + oneLine(why, 200)
		}
		if !autostart {
			it.Tags = append(it.Tags, backlog.TagHeld)
		}
		it.Notes = []backlog.Note{{Key: backlog.KeyContext, Text: ctxNote}}
		it.Body = backlog.QuoteBody(strings.Split(t.Body, "\n"), maxBodyLines, maxBodyRunes)
		added, err := actions.Add(s.Actions, p, it)
		if err != nil {
			return strings.Join(lines, "\n"), note, fmt.Errorf("filing %q: %w", title, err)
		}
		have[normTitle(title)] = true
		have[normTitle(t.Title)] = true
		lines = append(lines, added.ID+" "+added.Title)
	}
	return strings.Join(lines, "\n"), note, nil
}

// contextNote says where a filed task came from.
func contextNote(r Routine, day string, autostart bool) string {
	name := backlog.CleanTitle(r.Name, MaxNameRunes)
	if autostart {
		return fmt.Sprintf("from routine %q, %s", name, day)
	}
	return fmt.Sprintf("from routine %q, %s; held: press Run in the browser", name, day)
}
