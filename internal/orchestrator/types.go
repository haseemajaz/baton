package orchestrator

import (
	"errors"
	"regexp"
)

// Limits of a proposal. They bound what the model can make Baton render, store
// or write; the prompt asks for the same.
const (
	MaxTasks        = 3
	MaxTitle        = 120
	MaxTaskBody     = 600
	MaxBodyLines    = 8
	MaxReply        = 800
	MaxSummary      = 400
	MaxAlternatives = 3
	MaxMessage      = 4000
	MaxNameLen      = 40
)

// Sizes a task may carry (backlog size tokens).
var Sizes = []string{"s", "m", "l"}

// NameRE is a valid new project (repo) name.
var NameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)

// Message states.
const (
	StateNone      = ""
	StateProposed  = "proposed"
	StateFiled     = "filed"
	StateStarted   = "started"
	StateDismissed = "dismissed"
	// StateApplying is the claim Apply makes before it files: a card is acted on at most once. A card
	// left in it (the server stopped mid-way) is not retried; the Board shows what was filed.
	StateApplying = "applying"
)

// Proposal sources.
const (
	SourceModel = "model"
	SourceRules = "rules"
)

// Errors the HTTP layer maps to status codes.
var (
	ErrNotFound    = errors.New("orchestrator: no such message")
	ErrNotProposed = errors.New("orchestrator: this proposal was already acted on or has no proposal")
	ErrInvalid     = errors.New("orchestrator: invalid request")
	ErrUnavailable = errors.New("orchestrator: not available here")
)

// Task is one backlog task of a proposal.
type Task struct {
	Title string `json:"title"`
	Size  string `json:"size"`
	Body  string `json:"body"`
	// AfterPrevious: the task waits for the one before it ("After T-N").
	AfterPrevious bool `json:"after_previous,omitempty"`
	// RiskTags (set by Baton when it files from Telegram, never by the model, never stored): the
	// risk tags ("security", "prod") the conversation, the message or the task names. The task is
	// filed with them as real tags and is never started on its own.
	RiskTags []string `json:"-"`
}

// NewProject is the proposal to create a project.
type NewProject struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	// BrainFolder is the vault folder the project's knowledge belongs to
	// ("" = none). It is shown and noted in the brain note stub; the note is
	// always created under 02_Projects/.
	BrainFolder string `json:"brain_folder,omitempty"`
}

// Proposal is the validated answer of the model (or of the rules fallback) as
// stored and shown. The fields Baton adds itself are marked.
type Proposal struct {
	Reply      string      `json:"reply"`
	ProjectID  string      `json:"project_id,omitempty"`
	NewProject *NewProject `json:"new_project,omitempty"`
	Tasks      []Task      `json:"tasks"`
	Start      bool        `json:"start"`
	Confidence float64     `json:"confidence"`
	// Alternatives are other projects it might belong to.
	Alternatives []string `json:"alternatives,omitempty"`

	// Added by Baton, never by the model:
	Project string   `json:"project,omitempty"` // display name of ProjectID
	Fixed   bool     `json:"fixed,omitempty"`   // the owner named the project (prefix or picker)
	Mac     bool     `json:"mac,omitempty"`     // ProjectID is homed on a satellite
	Where   string   `json:"where,omitempty"`   // the satellite's name when Mac
	Sources []string `json:"sources,omitempty"` // vault notes the proposal was grounded in
	Source  string   `json:"source"`            // SourceModel or SourceRules
	Note    string   `json:"note,omitempty"`    // why this is the rules fallback
	// Investigate is a read-only investigation run the model proposes (T-67).
	Investigate *Investigation `json:"investigate,omitempty"`
	// Lookup is what the model asked Baton to look up before answering (never stored: Baton runs it
	// and asks again, see Service.decide).
	Lookup *Lookup `json:"-"`
}

// ProjectOption is a project the owner can name on the card's picker.
type ProjectOption struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Where string `json:"where,omitempty"` // "VM" or the satellite's name
	Mac   bool   `json:"mac,omitempty"`
}
