package orchestrator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"

	"baton/internal/restrict"
)

// ErrBadOutput means the model's answer is not a valid proposal. The chat then
// shows "could not understand" and no card.
var ErrBadOutput = errors.New("orchestrator: the model's answer is not a valid proposal")

var fenceRE = regexp.MustCompile("(?s)```(?:json)?[ \t]*\r?\n(.*?)\r?\n?```")

// outputKeys are the only keys the model may send; reply, tasks and start are
// required.
var outputKeys = []string{"reply", "project_id", "new_project", "tasks", "start", "confidence", "alternatives", "lookup", "investigate"}

type rawTask struct {
	Title         string `json:"title"`
	Size          string `json:"size"`
	Body          string `json:"body"`
	AfterPrevious bool   `json:"after_previous"`
}

type rawLookup struct {
	Kind  string `json:"kind"`
	Query string `json:"query"`
}

type rawInvestigate struct {
	ProjectID string `json:"project_id"`
	Question  string `json:"question"`
}

type rawNew struct {
	Name        string `json:"name"`
	Summary     string `json:"summary"`
	BrainFolder string `json:"brain_folder"`
}

// Kinds of invalid output. Only the kind (never the model's text) is logged.
const (
	KindNoJSON         = "no_json"
	KindSyntax         = "syntax"
	KindSchema         = "schema"
	KindUnknownProject = "unknown_project"
	KindBadName        = "bad_name"
	KindReservedName   = "reserved_name"
	KindInconsistent   = "inconsistent"
	// KindExists is a new_project that names a project that exists already (set by the caller that
	// knows every project, not by ParseOutput).
	KindExists = "exists"
)

// OutputError is ErrBadOutput with the kind of the fault and the project name or id the model used
// when that is what was wrong (Ref: model text, for the retry note and the lookup, never for a log).
type OutputError struct {
	Kind, Ref, Msg string
}

func (e *OutputError) Error() string { return ErrBadOutput.Error() + ": " + e.Msg }

// Is makes errors.Is(err, ErrBadOutput) hold.
func (e *OutputError) Is(target error) bool { return target == ErrBadOutput }

var (
	quotedRE  = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	charRE    = regexp.MustCompile(`'[^']*'`)
	reasonCut = 120
)

// Reason is the fault in words for a log line: the message with every quoted value and character
// removed, because those are the model's text (which may repeat the owner's).
func (e *OutputError) Reason() string {
	r := quotedRE.ReplaceAllString(e.Msg, `"…"`)
	r = charRE.ReplaceAllString(r, "'?'")
	return clip(oneLine(r), reasonCut)
}

// Hint is what the retry tells the model was wrong, in a few words.
func (e *OutputError) Hint() string {
	ref := clip(oneLine(e.Ref), 40)
	switch e.Kind {
	case KindNoJSON:
		return "the answer was not a single JSON object; answer with the JSON object only, no prose, no code fence"
	case KindSyntax:
		return "the answer was not valid JSON for the schema (malformed, or a field of the wrong type); answer with the JSON object only"
	case KindUnknownProject:
		return fmt.Sprintf("the project %q is not in the catalogue; project_id and alternatives must be ids copied from the catalogue. If no listed project fits, use project_id null, tasks [] and say so in reply", ref)
	case KindBadName:
		return "new_project.name must be 2 to 40 characters of a-z, 0-9 and -"
	case KindReservedName:
		return "that new_project name is reserved; choose another, or use an existing project"
	case KindExists:
		return fmt.Sprintf("a project named %q already exists; use its project_id from the catalogue instead of new_project", ref)
	case KindInconsistent:
		return "project_id, new_project and tasks do not fit together: tasks need exactly one of project_id or new_project; with no project use tasks []; a new project needs at least one task"
	}
	return "a field is missing, unknown, empty or out of range: " + clip(oneLine(e.Msg), 80)
}

func bad(format string, a ...any) error {
	return &OutputError{Kind: KindSchema, Msg: fmt.Sprintf(format, a...)}
}

func badKind(kind, ref, format string, a ...any) error {
	return &OutputError{Kind: kind, Ref: ref, Msg: fmt.Sprintf(format, a...)}
}

// strictJSON decodes raw into v and refuses unknown fields and trailing data.
func strictJSON(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// ParseOutput validates the model's answer against the schema
//
//	{reply, project_id|null, new_project|null, tasks[<=3]{title,size,body,after_previous}, start, confidence 0..1, alternatives[]}
//
// and the catalogue: a project id (also an alternative) must be an entry. Text
// fields are cleaned (control characters, backlog tokens, dependency phrases);
// sizes must be s, m or l. When fixed is set the owner named the project: the
// model's choice is replaced by it and a new project is refused. The Baton-side
// fields (Project, Mac, Fixed, Source) are filled here.
func ParseOutput(text string, cat *Catalogue, fixed *Entry, pol restrict.Policy) (Proposal, error) {
	raw := strings.TrimSpace(text)
	if m := fenceRE.FindStringSubmatch(raw); m != nil {
		raw = strings.TrimSpace(m[1])
	}
	if !strings.HasPrefix(raw, "{") {
		return Proposal{}, badKind(KindNoJSON, "", "no JSON object")
	}
	var top map[string]json.RawMessage
	if err := strictJSON(json.RawMessage(raw), &top); err != nil {
		return Proposal{}, badKind(KindSyntax, "", "%v", err)
	}
	for k := range top {
		if !slices.Contains(outputKeys, k) {
			return Proposal{}, bad("unknown field %q", k)
		}
	}
	for _, k := range []string{"reply", "tasks", "start"} {
		if _, ok := top[k]; !ok {
			return Proposal{}, bad("missing field %q", k)
		}
	}
	var p Proposal
	var reply string
	if err := strictJSON(top["reply"], &reply); err != nil {
		return Proposal{}, bad("reply: %v", err)
	}
	if p.Reply = cleanText(reply, MaxReply); p.Reply == "" {
		return Proposal{}, bad("reply is empty")
	}
	if err := strictJSON(top["start"], &p.Start); err != nil {
		return Proposal{}, bad("start: %v", err)
	}
	var tasks []rawTask
	if err := strictJSON(top["tasks"], &tasks); err != nil {
		return Proposal{}, bad("tasks: %v", err)
	}
	if len(tasks) > MaxTasks {
		return Proposal{}, bad("%d tasks, at most %d", len(tasks), MaxTasks)
	}
	for i, t := range tasks {
		task := Task{Title: cleanTitle(t.Title), Size: strings.ToLower(strings.TrimSpace(t.Size)),
			Body: strings.Join(cleanBody(t.Body), "\n"), AfterPrevious: t.AfterPrevious && i > 0}
		if task.Title == "" {
			return Proposal{}, bad("task %d has no title", i+1)
		}
		if !slices.Contains(Sizes, task.Size) {
			return Proposal{}, bad("task %d size %q: want s, m or l", i+1, t.Size)
		}
		p.Tasks = append(p.Tasks, task)
	}
	if p.Tasks == nil {
		p.Tasks = []Task{}
	}
	p.Confidence = 0.5
	if v, ok := top["confidence"]; ok && string(v) != "null" {
		if err := strictJSON(v, &p.Confidence); err != nil || math.IsNaN(p.Confidence) || p.Confidence < 0 || p.Confidence > 1 {
			return Proposal{}, bad("confidence: want a number from 0 to 1")
		}
	}
	if v, ok := top["lookup"]; ok && string(v) != "null" {
		var lk rawLookup
		if err := strictJSON(v, &lk); err != nil {
			return Proposal{}, bad("lookup: %v", err)
		}
		kind := strings.ToLower(strings.TrimSpace(lk.Kind))
		if !validLookupKind(kind) {
			return Proposal{}, bad("lookup kind %q: want one of %s", lk.Kind, strings.Join(LookupKinds, ", "))
		}
		query := clip(oneLine(stripControl(lk.Query)), MaxLookupQuery)
		if query == "" && kind != LookupRuns {
			return Proposal{}, bad("lookup query is empty")
		}
		p.Lookup = &Lookup{Kind: kind, Query: query}
	}
	var projectID *string
	if v, ok := top["project_id"]; ok {
		if err := strictJSON(v, &projectID); err != nil {
			return Proposal{}, bad("project_id: %v", err)
		}
	}
	var np *rawNew
	if v, ok := top["new_project"]; ok {
		if err := strictJSON(v, &np); err != nil {
			return Proposal{}, bad("new_project: %v", err)
		}
	}
	var alts []string
	if v, ok := top["alternatives"]; ok && string(v) != "null" {
		if err := strictJSON(v, &alts); err != nil {
			return Proposal{}, bad("alternatives: %v", err)
		}
	}
	if len(alts) > MaxAlternatives {
		return Proposal{}, bad("%d alternatives, at most %d", len(alts), MaxAlternatives)
	}
	for _, id := range alts {
		if _, ok := cat.Get(id); !ok {
			// A project the channel does not offer (or that does not exist) is no candidate: dropped
			// quietly, so a guess at a name can neither fail the answer nor tell it apart.
			continue
		}
		if id != deref(projectID) && !slices.Contains(p.Alternatives, id) {
			p.Alternatives = append(p.Alternatives, id)
		}
	}

	switch {
	case fixed != nil:
		p.ProjectID, p.Fixed = fixed.ID, true
		p.Alternatives = nil
	case projectID != nil && np != nil:
		return Proposal{}, badKind(KindInconsistent, "", "both project_id and new_project are set")
	case projectID != nil:
		if _, ok := cat.Get(*projectID); !ok {
			return Proposal{}, badKind(KindUnknownProject, *projectID, "project_id %q is not a known project", *projectID)
		}
		p.ProjectID = *projectID
	case np != nil:
		name, ok := NormalizeName(np.Name)
		if !ok {
			return Proposal{}, badKind(KindBadName, np.Name, "new_project name %q: want 2 to 40 characters of a-z, 0-9 and -", np.Name)
		}
		if pol.Reserved(name) {
			return Proposal{}, badKind(KindReservedName, np.Name, "new_project name %q is reserved", np.Name)
		}
		p.NewProject = &NewProject{Name: name, Summary: plainLine(np.Summary, MaxSummary), BrainFolder: cleanFolder(np.BrainFolder)}
		if p.NewProject.Summary == "" {
			return Proposal{}, bad("new_project has no summary")
		}
		p.Alternatives = nil
	}
	if v, ok := top["investigate"]; ok && string(v) != "null" {
		var ri rawInvestigate
		if err := strictJSON(v, &ri); err != nil {
			return Proposal{}, bad("investigate: %v", err)
		}
		pid := strings.TrimSpace(ri.ProjectID)
		if fixed != nil {
			pid = fixed.ID
		}
		e, ok := cat.Get(pid)
		if !ok {
			return Proposal{}, badKind(KindUnknownProject, ri.ProjectID, "investigate project_id %q is not a known project", ri.ProjectID)
		}
		q := cleanText(ri.Question, MaxQuestion)
		if q == "" {
			return Proposal{}, bad("investigate question is empty")
		}
		if len(p.Tasks) > 0 || p.NewProject != nil {
			return Proposal{}, badKind(KindInconsistent, "", "investigate goes with no tasks and no new_project")
		}
		p.Investigate = &Investigation{ProjectID: e.ID, Question: q, Project: e.Name, Mac: e.Mac}
		p.Start = false
	}
	if p.ProjectID == "" && p.NewProject == nil && len(p.Tasks) > 0 {
		return Proposal{}, badKind(KindInconsistent, "", "tasks without a project")
	}
	if len(p.Tasks) == 0 {
		if p.NewProject != nil {
			return Proposal{}, badKind(KindInconsistent, "", "a new project needs at least one task")
		}
		p.Start = false
	}
	if p.NewProject != nil {
		p.Start = false // the new project's tasks go into its first BACKLOG.md; run them from the Board
	}
	if e, ok := cat.Get(p.ProjectID); ok {
		p.Project, p.Mac, p.Where = e.Name, e.Mac, e.Where
	}
	p.Source = SourceModel
	return p, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// NormalizeName lowercases a project name and turns spaces and underscores
// into hyphens, then checks NameRE. Names that need more than that are refused.
func NormalizeName(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer(" ", "-", "_", "-").Replace(s)
	if strings.Contains(s, "--") || !NameRE.MatchString(s) {
		return "", false
	}
	return s, true
}

// plainLine is model text as one line that cannot open a Markdown heading, quote or list in the
// README or brain note it is copied into.
func plainLine(s string, max int) string {
	return strings.TrimLeft(oneLine(cleanText(s, max)), "#>*-+`|=_~ ")
}

// cleanFolder keeps a vault folder the model named when it is a plain relative
// path outside the archive and the brain's state; otherwise "".
func cleanFolder(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 80 || strings.ContainsAny(s, "\x00\\") || strings.HasPrefix(s, "/") {
		return ""
	}
	c := path.Clean(s)
	for _, seg := range strings.Split(c, "/") {
		if seg == ".." || seg == "." || strings.HasPrefix(seg, ".") || seg == "09_Archive" || seg == "_brain" {
			return ""
		}
	}
	return oneLine(c)
}
