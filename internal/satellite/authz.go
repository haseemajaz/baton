package satellite

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/mcpserver"
	"baton/internal/projects"
)

// ErrRefused marks a proxy write a device token may not make. Only the owner's
// browser session can make work run on the server.
var ErrRefused = errors.New("refused for a satellite")

// protectedTags are the tags whose items stay manual-only.
var protectedTags = []string{"prod", "security"}

// serverProject resolves a project key (Forgejo owner/name) to a project
// homed on the server; anything else is refused.
func (s *Server) serverProject(key string) (projects.Project, error) {
	var pid string
	err := s.DB.QueryRow(`SELECT project_id FROM project_home WHERE forgejo_repo = ? AND home = ? AND forgejo_repo != ''`,
		key, HomeServer).Scan(&pid)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: project %q is not homed on the server", ErrRefused, key)
	}
	p, err := projects.Get(s.DB, pid)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: project %q is not registered on the server", ErrRefused, key)
	}
	return p, nil
}

// proxyArgs are the fields of the backlog tools the refusals look at. Owner
// is read even for update, which has no owner field, so a crafted body is
// refused instead of ignored.
type proxyArgs struct {
	Title  string   `json:"title"`
	Owner  string   `json:"owner"`
	Tags   []string `json:"tags"`
	ID     string   `json:"id"`
	Status string   `json:"status"`
}

// authorize applies the satellite refusals before anything is written:
// no owner agent, no @agent or #prod/#security token in a title, no
// #prod/#security tag, no write to a #prod/#security item, and no move to
// Ready of an @agent item.
func authorize(op string, p projects.Project, raw json.RawMessage) error {
	if op == "list" {
		return nil
	}
	var a proxyArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return fmt.Errorf("%w: arguments are not a JSON object", ErrRefused)
		}
	}
	if isAgent(a.Owner) {
		return fmt.Errorf("%w: setting owner agent makes work run; only the owner can do that in the browser", ErrRefused)
	}
	if hasProtected(a.Tags) {
		return fmt.Errorf("%w: #prod and #security items are created by the owner only", ErrRefused)
	}
	for _, t := range a.Tags {
		if n := mcpserver.NormalizeTag(t); n != "" && !mcpserver.ValidTag(n) {
			return fmt.Errorf("%w: tag %q is not a plain tag", ErrRefused, t)
		}
	}
	if w := runToken(a.Title); w != "" {
		return fmt.Errorf("%w: the title token %s would make the item run or protected", ErrRefused, w)
	}
	switch op {
	case "add":
		return judge(candidateAdd(a), true)
	case "propose":
		return judge(backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: oneLine(a.Title)}, true)
	case "update":
		return authorizeUpdate(p, a)
	}
	return nil
}

func authorizeUpdate(p projects.Project, a proxyArgs) error {
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return fmt.Errorf("%s: read BACKLOG.md: %w", p.Name, err)
	}
	it := doc.Find(strings.ToUpper(strings.TrimSpace(a.ID)))
	if it == nil {
		return nil // the tool reports the unknown id
	}
	if hasProtected(it.Tags) {
		return fmt.Errorf("%w: %s is a #prod/#security item; only the owner changes it", ErrRefused, it.ID)
	}
	toReady := false
	if a.Status != "" {
		if to, err := actions.StatusFromWord(a.Status); err == nil && to == backlog.Ready {
			toReady = true
			if isAgent(it.Owner) {
				return fmt.Errorf("%w: moving the @agent item %s to Ready would start a run; only the owner can do that", ErrRefused, it.ID)
			}
		}
	}
	if !toReady {
		return nil
	}
	cand := *it
	cand.Status = backlog.Ready
	return judge(cand, false)
}

// candidateAdd is the item backlog_add would write for a, normalized the way
// the tool normalizes it, so judge sees what the file will say.
func candidateAdd(a proxyArgs) backlog.Item {
	var tags []string
	for _, t := range a.Tags {
		if n := mcpserver.NormalizeTag(t); n != "" {
			tags = append(tags, n)
		}
	}
	owner := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(a.Owner), "@"))
	return backlog.Item{Kind: backlog.KindTask, Status: backlog.Ready, Title: oneLine(a.Title), Tags: tags, Owner: owner}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// judge renders the candidate item into a BACKLOG.md, parses it back and
// refuses on what the parser reads, not on what the request said: the
// raw-input checks cannot see a separator BACKLOG.md splits on but the
// request did not (a tab inside a tag, say). A new item is refused when it
// reads back as owner agent, with a #prod/#security tag, or as more than
// one item; an existing item moved to Ready is refused when it
// reads back as owner agent.
func judge(cand backlog.Item, isNew bool) error {
	d := backlog.New()
	added := d.Add(cand)
	back, _ := backlog.Parse(d.Bytes())
	got := back.Find(added.ID)
	if got == nil || len(back.Items()) != 1 {
		return fmt.Errorf("%w: the item would not read back from BACKLOG.md as written", ErrRefused)
	}
	if isAgent(got.Owner) && (isNew || got.Status == backlog.Ready) {
		return fmt.Errorf("%w: the item would read back as owner agent and could start a run", ErrRefused)
	}
	if hasProtected(got.Tags) {
		return fmt.Errorf("%w: the item would read back with a #prod/#security tag", ErrRefused)
	}
	return nil
}

func isAgent(owner string) bool {
	return strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(owner), "@"), "agent")
}

func hasProtected(tags []string) bool {
	return slices.ContainsFunc(tags, func(t string) bool {
		return slices.Contains(protectedTags, strings.ToLower(strings.TrimPrefix(strings.TrimSpace(t), "#")))
	})
}

// runToken returns a title word BACKLOG.md would parse as owner agent or a
// protected tag, "" if none.
func runToken(title string) string {
	for _, w := range strings.Fields(title) {
		lw := strings.ToLower(w)
		if lw == "@agent" || (strings.HasPrefix(lw, "#") && hasProtected([]string{lw})) {
			return w
		}
	}
	return ""
}
