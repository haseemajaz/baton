package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/checkrun"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// ---- shared result types ----

type noteOut struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

type itemOut struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Status   string    `json:"status"`
	Owner    string    `json:"owner,omitempty"`
	Size     string    `json:"size,omitempty"`
	Priority int       `json:"priority,omitempty"`
	Tags     []string  `json:"tags,omitempty"`
	Notes    []noteOut `json:"notes,omitempty"`
}

func toItem(it backlog.Item) itemOut {
	o := itemOut{ID: it.ID, Title: it.Title, Status: it.Status.Title(), Owner: it.Owner, Size: it.Size, Priority: it.Priority, Tags: it.Tags}
	for _, n := range it.Notes {
		o.Notes = append(o.Notes, noteOut{Key: n.Key, Text: n.Text})
	}
	return o
}

// line renders an item as one summary line in BACKLOG.md token style.
func (o itemOut) line() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] %s", o.ID, o.Status, o.Title)
	if o.Priority > 0 {
		fmt.Fprintf(&b, " p%d", o.Priority)
	}
	for _, t := range o.Tags {
		b.WriteString(" #" + t)
	}
	if o.Owner != "" {
		b.WriteString(" @" + o.Owner)
	}
	if o.Size != "" {
		b.WriteString(" size:" + o.Size)
	}
	for _, n := range o.Notes {
		fmt.Fprintf(&b, "\n  %s: %s", n.Key, n.Text)
	}
	return b.String()
}

type itemResult struct {
	Project string  `json:"project"`
	Item    itemOut `json:"item"`
}

// ---- backlog_list ----

type listArgs struct {
	Project string `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
	Status  string `json:"status,omitempty" jsonschema:"only items with this status: decision, ready, doing, review, blocked, done, or all; default: every status except done"`
}

type listResult struct {
	Project  string    `json:"project"`
	Items    []itemOut `json:"items"`
	Problems []string  `json:"problems,omitempty"`
}

func (s *server) backlogList(_ context.Context, in listArgs) (listResult, string, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return listResult{}, "", err
	}
	want, scope, err := statusFilter(in.Status)
	if err != nil {
		return listResult{}, "", err
	}
	st := backlog.OpenStore(p.Path)
	doc, err := st.Load()
	if err != nil {
		return listResult{}, "", fmt.Errorf("%s: read BACKLOG.md: %w", p.Name, err)
	}
	out := listResult{Project: p.Name, Items: []itemOut{}}
	for _, it := range doc.Items() {
		if want(it.Status) {
			out.Items = append(out.Items, toItem(*it))
		}
	}
	for _, pr := range doc.Problems() {
		out.Problems = append(out.Problems, fmt.Sprintf("BACKLOG.md:%d: %s", pr.Line, pr.Msg))
	}
	var b strings.Builder
	if _, statErr := os.Stat(st.Path()); errors.Is(statErr, os.ErrNotExist) {
		fmt.Fprintf(&b, "%s has no BACKLOG.md yet (backlog_add creates it).\n", p.Name)
	}
	fmt.Fprintf(&b, "%s: %d item(s), %s", p.Name, len(out.Items), scope)
	for _, it := range out.Items {
		b.WriteString("\n" + it.line())
	}
	for _, pr := range out.Problems {
		b.WriteString("\nproblem: " + pr)
	}
	return out, b.String(), nil
}

// statusFilter maps the status argument to a predicate and a description.
func statusFilter(w string) (func(backlog.Status) bool, string, error) {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "":
		return func(st backlog.Status) bool { return st != backlog.Done }, "all statuses except Done", nil
	case "all", "any":
		return func(backlog.Status) bool { return true }, "all statuses", nil
	}
	st, err := actions.StatusFromWord(w)
	if err != nil {
		return nil, "", fmt.Errorf("%w; or all, or omit status for everything except done", err)
	}
	return func(x backlog.Status) bool { return x == st }, "status " + st.Title(), nil
}

// ---- backlog_add ----

type addArgs struct {
	Project  string   `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
	Kind     string   `json:"kind,omitempty" jsonschema:"always task (the default); decisions go through decision_propose"`
	Title    string   `json:"title" jsonschema:"short imperative title, one line"`
	Priority int      `json:"priority,omitempty" jsonschema:"1 (highest) to 3; omit for none"`
	Tags     []string `json:"tags,omitempty" jsonschema:"tags without spaces, e.g. security or deps"`
	Owner    string   `json:"owner,omitempty" jsonschema:"agent, or owner (the human owner)"`
	Size     string   `json:"size,omitempty" jsonschema:"s (one small change), m (a few files with tests) or l (cross-module or risky)"`
	Body     string   `json:"body,omitempty" jsonschema:"optional detail lines stored under the item"`
}

func (s *server) backlogAdd(_ context.Context, in addArgs) (itemResult, string, error) {
	if k := strings.ToLower(strings.TrimSpace(in.Kind)); k != "" && k != "task" {
		return itemResult{}, "", fmt.Errorf("kind %q not allowed: backlog_add only adds tasks; use decision_propose for a decision", in.Kind)
	}
	it, err := newTask(in, s.o.Config.Owner())
	if err != nil {
		return itemResult{}, "", err
	}
	p, err := s.writable(in.Project)
	if err != nil {
		return itemResult{}, "", err
	}
	added, err := actions.Add(s.deps(), p, it)
	if err != nil {
		return itemResult{}, "", fmt.Errorf("%s: %w", p.Name, err)
	}
	out := itemResult{Project: p.Name, Item: toItem(added)}
	return out, fmt.Sprintf("added to %s: %s", p.Name, out.Item.line()), nil
}

func newTask(in addArgs, handle string) (backlog.Item, error) {
	title := oneLine(in.Title)
	if title == "" {
		return backlog.Item{}, errors.New("title is empty: pass a short one-line title")
	}
	if in.Priority < 0 || in.Priority > 3 {
		return backlog.Item{}, fmt.Errorf("priority %d out of range: use 1, 2 or 3, or omit it", in.Priority)
	}
	owner, err := backlog.NormalizeOwner(in.Owner, handle)
	if err != nil {
		return backlog.Item{}, err
	}
	size := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(in.Size), "size:"))
	if size != "" && size != "s" && size != "m" && size != "l" {
		return backlog.Item{}, fmt.Errorf("size %q unknown: use s, m or l, or omit it", in.Size)
	}
	var tags []string
	for _, raw := range in.Tags {
		t := NormalizeTag(raw)
		if t == "" {
			continue
		}
		if !ValidTag(t) {
			return backlog.Item{}, fmt.Errorf("tag %q invalid: use letters, digits and . _ : - only, starting with a letter or digit", raw)
		}
		tags = append(tags, t)
	}
	var body []string
	for _, l := range strings.Split(strings.TrimSpace(in.Body), "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			body = append(body, l)
		}
	}
	return backlog.Item{Kind: backlog.KindTask, Status: backlog.Ready, Title: title, Priority: in.Priority,
		Tags: tags, Owner: owner, Size: size, Body: backlog.DefuseComments(body)}, nil
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// tagRe is what a tag may look like so it stays exactly one token on the
// item line of BACKLOG.md: a separator inside a tag (tab, NBSP, control
// characters) would let the rest of it parse as an owner or another tag.
var tagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// NormalizeTag trims surrounding space and a leading '#' and turns inner
// spaces into '-', as backlog_add does before validating.
func NormalizeTag(t string) string {
	return strings.ReplaceAll(strings.TrimPrefix(strings.TrimSpace(t), "#"), " ", "-")
}

// ValidTag reports whether a normalized tag is safe to write to BACKLOG.md.
func ValidTag(t string) bool { return tagRe.MatchString(t) }

func (s *server) deps() actions.Deps { return actions.Deps{DB: s.o.DB, Now: s.o.Now} }

// ---- backlog_update ----

type updateArgs struct {
	Project  string `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
	ID       string `json:"id" jsonschema:"item id, e.g. T-12"`
	Status   string `json:"status,omitempty" jsonschema:"new status: ready, doing, review, blocked or done"`
	NoteKey  string `json:"note_key,omitempty" jsonschema:"note to set: Evidence (required for done), Blocked (required for blocked), Branch or Context"`
	NoteText string `json:"note_text,omitempty" jsonschema:"note text, one line; e.g. for Evidence the check_run result and commit"`
}

func (s *server) backlogUpdate(_ context.Context, in updateArgs) (itemResult, string, error) {
	id := strings.ToUpper(strings.TrimSpace(in.ID))
	if in.Status == "" && in.NoteKey == "" {
		return itemResult{}, "", errors.New("nothing to change: pass status, or note_key with note_text, or both")
	}
	key, err := noteKey(in.NoteKey, in.NoteText)
	if err != nil {
		return itemResult{}, "", err
	}
	if strings.HasPrefix(id, "D-") && (in.Status != "" || key == backlog.KeyDecision) {
		return itemResult{}, "", fmt.Errorf("%s is a decision: %w", id, actions.ErrAgentCannotDecide)
	}
	if key == backlog.KeyDecision {
		return itemResult{}, "", fmt.Errorf("the Decision note records the owner's answer: %w", actions.ErrAgentCannotDecide)
	}
	if key == backlog.KeyDiff {
		return itemResult{}, "", errors.New("the Diff note is set only by baton's retro (an approved Diff is applied); describe the change in a task or decision_propose instead")
	}
	p, err := s.writable(in.Project)
	if err != nil {
		return itemResult{}, "", err
	}
	cur, err := find(p, id)
	if err != nil {
		return itemResult{}, "", err
	}
	if cur.Kind == backlog.KindDecision && in.Status != "" {
		return itemResult{}, "", fmt.Errorf("%s is a decision: %w", id, actions.ErrAgentCannotDecide)
	}
	text := oneLine(in.NoteText)
	var it backlog.Item
	if in.Status != "" {
		to, err := actions.StatusFromWord(in.Status)
		if err != nil {
			return itemResult{}, "", err
		}
		if err := requireNote(cur, to, key); err != nil {
			return itemResult{}, "", err
		}
		note := ""
		if key != "" {
			note = key + ": " + text
		}
		if it, err = actions.Move(s.deps(), p, id, to, note, true); err != nil {
			return itemResult{}, "", fmt.Errorf("%s: %w", p.Name, err)
		}
	} else if it, err = s.setNote(p, id, key, text); err != nil {
		return itemResult{}, "", err
	}
	out := itemResult{Project: p.Name, Item: toItem(it)}
	return out, fmt.Sprintf("updated in %s: %s", p.Name, out.Item.line()), nil
}

// noteKey validates the note pair and returns the canonical key ("" = none).
func noteKey(k, text string) (string, error) {
	k = strings.TrimSpace(k)
	if k == "" {
		if strings.TrimSpace(text) != "" {
			return "", errors.New("note_text given without note_key: pass note_key, e.g. Evidence")
		}
		return "", nil
	}
	for _, known := range backlog.NoteKeys {
		if strings.EqualFold(k, known) {
			if oneLine(text) == "" {
				return "", fmt.Errorf("note_key %s needs a non-empty note_text", known)
			}
			return known, nil
		}
	}
	return "", fmt.Errorf("unknown note_key %q: use one of %s", k, strings.Join(backlog.NoteKeys, ", "))
}

// requireNote enforces the kit rules: Done needs Evidence, Blocked needs a
// Blocked note, and tasks never enter Needs decision.
func requireNote(cur backlog.Item, to backlog.Status, key string) error {
	has := func(k string) bool {
		if key == k {
			return true
		}
		for _, n := range cur.Notes {
			if n.Key == k {
				return true
			}
		}
		return false
	}
	switch to {
	case backlog.NeedsDecision:
		return fmt.Errorf("%s is a task and cannot move to Needs decision: use decision_propose for a question to the owner", cur.ID)
	case backlog.Done:
		if !has(backlog.KeyEvidence) {
			return fmt.Errorf("moving %s to done needs evidence: pass note_key Evidence and note_text with what proves it (e.g. check_run full passed, commit abc123)", cur.ID)
		}
	case backlog.Blocked:
		if !has(backlog.KeyBlocked) {
			return fmt.Errorf("moving %s to blocked needs a reason: pass note_key Blocked and note_text naming what unblocks it", cur.ID)
		}
	}
	return nil
}

func find(p projects.Project, id string) (backlog.Item, error) {
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return backlog.Item{}, fmt.Errorf("%s: read BACKLOG.md: %w", p.Name, err)
	}
	it := doc.Find(id)
	if it == nil {
		return backlog.Item{}, fmt.Errorf("%s: no item %s; call backlog_list (status all) to see the ids", p.Name, id)
	}
	return *it, nil
}

func (s *server) setNote(p projects.Project, id, key, text string) (backlog.Item, error) {
	var it backlog.Item
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		if err := doc.SetNote(id, key, text); err != nil {
			return err
		}
		it = *doc.Find(id)
		return nil
	})
	if err != nil {
		return it, fmt.Errorf("%s: %w", p.Name, err)
	}
	_ = events.Record(s.o.DB, "item_note", p.ID, fmt.Sprintf("%s %s: %s", id, key, text))
	return it, nil
}

// ---- decision_propose ----

type proposeArgs struct {
	Project        string   `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
	Title          string   `json:"title" jsonschema:"the question for the owner, one line"`
	Context        string   `json:"context" jsonschema:"facts the owner needs to decide, one or two sentences"`
	Options        []string `json:"options" jsonschema:"at least two options without letters; they are lettered (a), (b), ... in order"`
	Recommendation string   `json:"recommendation" jsonschema:"your recommended option by letter and the reason"`
	Priority       int      `json:"priority,omitempty" jsonschema:"1 (highest) to 3; omit for none"`
}

func (s *server) decisionPropose(_ context.Context, in proposeArgs) (itemResult, string, error) {
	it, err := newDecision(in)
	if err != nil {
		return itemResult{}, "", err
	}
	p, err := s.writable(in.Project)
	if err != nil {
		return itemResult{}, "", err
	}
	added, err := actions.Add(s.deps(), p, it)
	if err != nil {
		return itemResult{}, "", fmt.Errorf("%s: %w", p.Name, err)
	}
	out := itemResult{Project: p.Name, Item: toItem(added)}
	return out, fmt.Sprintf("proposed in %s: %s\nThe owner answers it in the baton UI or with `baton decide`; continue with other work.",
		p.Name, out.Item.line()), nil
}

func newDecision(in proposeArgs) (backlog.Item, error) {
	title, ctx, rec := oneLine(in.Title), oneLine(in.Context), oneLine(in.Recommendation)
	switch {
	case title == "":
		return backlog.Item{}, errors.New("title is empty: pass the question for the owner")
	case ctx == "":
		return backlog.Item{}, errors.New("context is empty: give the facts the owner needs to decide")
	case rec == "":
		return backlog.Item{}, errors.New("recommendation is empty: say which option you recommend and why")
	case in.Priority < 0 || in.Priority > 3:
		return backlog.Item{}, fmt.Errorf("priority %d out of range: use 1, 2 or 3, or omit it", in.Priority)
	}
	var opts []string
	for _, o := range in.Options {
		if o = stripLetter(oneLine(o)); o != "" {
			opts = append(opts, fmt.Sprintf("(%c) %s", 'a'+len(opts), o))
		}
	}
	if len(opts) < 2 {
		return backlog.Item{}, errors.New("options need at least two non-empty entries")
	}
	if len(opts) > 26 {
		return backlog.Item{}, errors.New("too many options: keep it to a handful")
	}
	return backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: title, Priority: in.Priority,
		Notes: []backlog.Note{
			{Key: backlog.KeyContext, Text: ctx},
			{Key: backlog.KeyOptions, Text: strings.Join(opts, "; ")},
			{Key: backlog.KeyRecommendation, Text: rec},
		}}, nil
}

// letterRe matches a leading option letter the agent may have added:
// "(a) ", "a) " or "a. ".
var letterRe = regexp.MustCompile(`^(?:\([a-zA-Z]\)|[a-zA-Z][).])\s+`)

func stripLetter(o string) string { return strings.TrimSpace(letterRe.ReplaceAllString(o, "")) }

// ---- check_run ----

type checkArgs struct {
	Project string `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
	Full    bool   `json:"full,omitempty" jsonschema:"check the whole project instead of the staged files; required before moving an item to done"`
}

type checkItem struct {
	Check      string `json:"check"`
	Dir        string `json:"dir,omitempty"`
	Status     string `json:"status" jsonschema:"ok, warn, FAIL or skip"`
	Blocking   bool   `json:"blocking"`
	Missing    string `json:"missing,omitempty"`
	Output     string `json:"output,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

type checkResult struct {
	Project string      `json:"project"`
	Mode    string      `json:"mode"`
	Passed  bool        `json:"passed"`
	Results []checkItem `json:"results"`
}

func (s *server) checkRun(ctx context.Context, in checkArgs) (checkResult, string, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return checkResult{}, "", err
	}
	mode := gate.ModeFast
	if in.Full {
		mode = gate.ModeFull
	}
	results, _, err := checkrun.Run(ctx, s.o.DB, s.o.Config, p.Path, mode)
	if err != nil {
		return checkResult{}, "", fmt.Errorf("%s: gate could not start: %w", p.Name, err)
	}
	if s.o.OnMissing != nil && p.Track != projects.TrackIgnored {
		for _, tool := range checkrun.Missing(results) {
			s.o.OnMissing(s.o.DB, p, tool)
		}
	}
	out := checkResult{Project: p.Name, Mode: mode, Passed: gate.ExitCode(results) == 0, Results: []checkItem{}}
	for _, r := range results {
		c := checkItem{Check: r.Check, Dir: r.Dir, Status: r.Status(), Blocking: r.Blocking, Missing: r.Missing, DurationMS: r.Dur.Milliseconds()}
		if c.Status != "ok" {
			c.Output = r.Output
		}
		out.Results = append(out.Results, c)
	}
	var b strings.Builder
	verdict := "passed"
	if !out.Passed {
		verdict = "FAILED (fix the FAIL checks, then run check_run again)"
	}
	fmt.Fprintf(&b, "%s: %s check %s\n%s%s", p.Name, mode, verdict, gate.Format(results), gate.Details(results))
	if mode == gate.ModeFast {
		if staged, _ := gate.StagedFiles(p.Path); len(staged) == 0 {
			b.WriteString("note: no staged files, so the fast set checked little; pass full: true to check the whole project\n")
		}
	}
	return out, strings.TrimRight(b.String(), "\n"), nil
}

// ---- cost_summary ----

type costArgs struct {
	SinceDays int    `json:"since_days,omitempty" jsonschema:"window in days ending now; default 7"`
	By        string `json:"by,omitempty" jsonschema:"group by project (default), model, tool or day"`
}

type costRow struct {
	Key        string  `json:"key"`
	USD        float64 `json:"usd"`
	Input      int64   `json:"input_tokens"`
	Output     int64   `json:"output_tokens"`
	CacheWrite int64   `json:"cache_write_tokens"`
	CacheRead  int64   `json:"cache_read_tokens"`
	Unpriced   int64   `json:"unpriced_tokens,omitempty"`
	Sessions   int     `json:"sessions"`
}

type costResult struct {
	Since    string    `json:"since"`
	By       string    `json:"by"`
	TotalUSD float64   `json:"total_usd"`
	Rows     []costRow `json:"rows"`
}

func (s *server) costSummary(_ context.Context, in costArgs) (costResult, string, error) {
	days := in.SinceDays
	if days == 0 {
		days = 7
	}
	if days < 0 || days > 3660 {
		return costResult{}, "", fmt.Errorf("since_days %d out of range: use 1 to 3660, or omit it for 7", in.SinceDays)
	}
	by := strings.ToLower(strings.TrimSpace(in.By))
	if by == "" {
		by = "project"
	}
	prices, err := s.o.Prices()
	if err != nil {
		return costResult{}, "", fmt.Errorf("price table: %w (fix ~/.config/baton/prices.toml)", err)
	}
	since := s.o.Now().AddDate(0, 0, -days)
	rows, err := usage.SummarizeWith(s.o.DB, since, by, prices)
	if err != nil {
		return costResult{}, "", err
	}
	names := s.projectNames()
	out := costResult{Since: since.Format("2006-01-02"), By: by, Rows: []costRow{}}
	for _, r := range rows {
		key := r.Key
		if by == "project" {
			key = names(key)
		}
		out.TotalUSD += r.USD
		out.Rows = append(out.Rows, costRow{Key: key, USD: round2(r.USD), Input: r.Input, Output: r.Output,
			CacheWrite: r.CacheWrite, CacheRead: r.CacheRead, Unpriced: r.Unpriced, Sessions: r.Sessions})
	}
	out.TotalUSD = round2(out.TotalUSD)
	var b strings.Builder
	fmt.Fprintf(&b, "API-equivalent cost since %s by %s (not a bill): $%.2f total", out.Since, by, out.TotalUSD)
	for _, r := range out.Rows {
		fmt.Fprintf(&b, "\n  %-32s $%8.2f  %d session(s)", r.Key, r.USD, r.Sessions)
		if r.Unpriced > 0 {
			fmt.Fprintf(&b, "  +%d unpriced tokens", r.Unpriced)
		}
	}
	return out, b.String(), nil
}

func round2(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

func (s *server) projectNames() func(string) string {
	list, _ := projects.List(s.o.DB, projects.Filter{})
	m := map[string]string{}
	for _, p := range list {
		m[p.ID] = p.Name
	}
	return func(id string) string {
		if n, ok := m[id]; ok {
			return n
		}
		if id == "" {
			return usage.Unassigned
		}
		return id
	}
}

// ---- project_info ----

type infoArgs struct {
	Project string `json:"project,omitempty" jsonschema:"project name or id; default: the project containing the working directory"`
}

type gateRun struct {
	At     string   `json:"at"`
	Mode   string   `json:"mode"`
	Passed bool     `json:"passed"`
	Failed []string `json:"failed,omitempty"`
}

type infoResult struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Root          string          `json:"root"`
	Profile       string          `json:"profile" jsonschema:"standards profile of the project root (for example work or private)"`
	Track         string          `json:"track" jsonschema:"new, tracked or ignored"`
	Git           bool            `json:"git"`
	Types         []string        `json:"types" jsonschema:"detected project types: go, python, ts, powershell, shell"`
	BrainNote     string          `json:"brain_note,omitempty" jsonschema:"vault-relative path of the project's brain note; read it with brain_read"`
	GatePolicy    map[string]bool `json:"gate_policy" jsonschema:"per-check blocking overrides; gitleaks and tls always block"`
	HookInstalled bool            `json:"hook_installed"`
	HasBacklog    bool            `json:"has_backlog"`
	OpenDecisions int             `json:"open_decisions"`
	Counts        map[string]int  `json:"counts" jsonschema:"backlog items per status"`
	LastGate      *gateRun        `json:"last_gate,omitempty"`
}

func (s *server) projectInfo(_ context.Context, in infoArgs) (infoResult, string, error) {
	p, err := s.project(in.Project)
	if err != nil {
		return infoResult{}, "", err
	}
	out := infoResult{ID: p.ID, Name: p.Name, Root: p.Path, Profile: p.Profile, Track: trackWord(p.Track), Git: p.Git,
		Types: gate.Detect(p.Path), BrainNote: p.BrainNote, Counts: map[string]int{}}
	if out.Types == nil {
		out.Types = []string{}
	}
	if out.GatePolicy, err = checkrun.LoadPolicy(s.o.DB, p.ID); err != nil {
		return infoResult{}, "", err
	}
	if p.Git {
		out.HookInstalled = gate.HookInstalled(p.Path)
	}
	st := backlog.OpenStore(p.Path)
	if _, err := os.Stat(st.Path()); err == nil {
		out.HasBacklog = true
		doc, err := st.Load()
		if err != nil {
			return infoResult{}, "", fmt.Errorf("%s: read BACKLOG.md: %w", p.Name, err)
		}
		for _, it := range doc.Items() {
			out.Counts[it.Status.Title()]++
			if it.Kind == backlog.KindDecision && it.Status == backlog.NeedsDecision {
				out.OpenDecisions++
			}
		}
	}
	if out.LastGate, err = lastGate(s.o.DB, p.ID); err != nil {
		return infoResult{}, "", err
	}
	return out, infoSummary(out), nil
}

func lastGate(db *state.DB, projectID string) (*gateRun, error) {
	var ts int64
	var mode string
	err := db.QueryRow(`SELECT ts, mode FROM gate_runs WHERE project_id = ? ORDER BY ts DESC, id DESC LIMIT 1`, projectID).Scan(&ts, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("last gate run: %w", err)
	}
	rows, err := db.Query(`SELECT check_name FROM gate_runs WHERE project_id = ? AND ts = ? AND mode = ? AND ok = 0 AND skipped = 0 AND blocking = 1 ORDER BY id`, projectID, ts, mode)
	if err != nil {
		return nil, fmt.Errorf("last gate run: %w", err)
	}
	defer func() { _ = rows.Close() }()
	g := &gateRun{At: time.Unix(ts, 0).Format(time.RFC3339), Mode: mode}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		g.Failed = append(g.Failed, c)
	}
	g.Passed = len(g.Failed) == 0
	return g, rows.Err()
}

func infoSummary(o infoResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s, profile %s, %s) at %s", o.Name, o.ID, o.Profile, o.Track, o.Root)
	types := "none detected"
	if len(o.Types) > 0 {
		types = strings.Join(o.Types, ", ")
	}
	fmt.Fprintf(&b, "\ntypes: %s", types)
	if o.BrainNote != "" {
		fmt.Fprintf(&b, "\nbrain note: %s (read it with brain_read before non-trivial work)", o.BrainNote)
	} else {
		b.WriteString("\nbrain note: none linked (brain_search the project name)")
	}
	if o.HasBacklog {
		plural := "s"
		if o.OpenDecisions == 1 {
			plural = ""
		}
		fmt.Fprintf(&b, "\nbacklog: %d open decision%s", o.OpenDecisions, plural)
		for _, st := range backlog.AllStatuses {
			if n := o.Counts[st.Title()]; n > 0 {
				fmt.Fprintf(&b, ", %s %d", st.Title(), n)
			}
		}
	} else {
		b.WriteString("\nbacklog: no BACKLOG.md")
	}
	hook := "not installed"
	if o.HookInstalled {
		hook = "installed"
	}
	fmt.Fprintf(&b, "\npre-commit hook: %s", hook)
	if len(o.GatePolicy) > 0 {
		var ps []string
		for _, c := range sortedKeys(o.GatePolicy) {
			ps = append(ps, fmt.Sprintf("%s=%s", c, map[bool]string{true: "blocking", false: "warn"}[o.GatePolicy[c]]))
		}
		fmt.Fprintf(&b, "\ngate policy: %s (gitleaks, tls always block)", strings.Join(ps, ", "))
	}
	if g := o.LastGate; g != nil {
		v := "passed"
		if !g.Passed {
			v = "failed: " + strings.Join(g.Failed, ", ")
		}
		fmt.Fprintf(&b, "\nlast gate: %s %s %s", g.At, g.Mode, v)
	} else {
		b.WriteString("\nlast gate: never run")
	}
	return b.String()
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
