package orchestrator

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"baton/internal/actions"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/gitsync"
	"baton/internal/state"
)

// Agent runs one model call: the prompt goes on stdin, maxUSD bounds its cost.
type Agent func(ctx context.Context, model, prompt string, maxUSD float64) (AgentResult, error)

// AgentResult is the model's text and what the call cost.
type AgentResult struct {
	Text string
	USD  float64
}

// Queuer queues a command for a satellite (satellite.Server.QueueCommand).
type Queuer interface {
	QueueCommand(device, projectKey, kind string, payload any) (id string, reused bool, err error)
}

// Creator makes a new project: Forgejo repo, first commit, push, registration
// (gitsync.Repos).
type Creator interface {
	CreateProject(ctx context.Context, req gitsync.NewProject) (gitsync.CreatedProject, error)
}

// Runner starts a Ready item now (Dispatcher.RunNow bound to the serve
// lifetime) and returns the run's id.
type Runner func(ctx context.Context, projectID, itemID string) (runID string, err error)

// Service is the orchestrator's collaborators. Nothing in it takes a lock the
// dispatcher takes: a message is handled in the caller's goroutine with its own
// timeouts, and Apply calls Runner exactly like the Board's "Run now" does.
type Service struct {
	DB    *state.DB
	Cfg   config.Config
	Vault brain.Vault
	// Agent runs the model; nil = ClaudeAgent(nil).
	Agent Agent
	Now   func() time.Time
	// Actions are the backlog actions' collaborators (event recording).
	Actions actions.Deps
	// Run starts the first task for "File and run"; nil refuses to start.
	Run Runner
	// Sat queues commands for Mac-homed projects; nil refuses them.
	Sat Queuer
	// Projects creates new projects; nil turns "new project" off.
	Projects Creator
	Log      *slog.Logger
	// Investigate runs a read-only investigation (T-67, dispatch.Dispatcher.RunRoutine); nil turns
	// investigations off. Notify sends an investigation's answer to Telegram (nil = not sent; it is
	// stored in the thread either way). Lifetime is the serve context the runs go on in (nil =
	// context.Background()).
	Investigate Investigator
	Notify      func(ctx context.Context, text string) error
	Lifetime    context.Context
	// CanRemind reports that some channel can deliver a reminder; nil = yes.
	CanRemind func() bool

	invOnce   sync.Once
	invSem    chan struct{}
	invWG     sync.WaitGroup
	invLive   sync.Map // item ids of the investigations this process waits for
	invClaims sync.Map // ids of investigation cards whose start is being decided

	idxMu sync.Mutex
	idx   *noteIndex
	// readme caches each repo's README title (aliases.go).
	readmeMu sync.Mutex
	readme   map[string]readmeEntry
	// applyMu serializes Apply (and nothing else): it covers one card's filing from its state check to
	// its state change, so a double click or two tabs cannot file a card twice. It is never held
	// while a model call runs or by anything the dispatcher waits for; Run (RunNow) is called under
	// it, which takes the dispatcher's lock only briefly like the Board's button does.
	applyMu sync.Mutex

	// capMu guards inflight, the model calls' reserved cost: a call is allowed only while what was
	// spent today plus what the running calls may still spend is under the daily cap, and at most
	// maxModelCalls run at once, so the cap holds under concurrent messages.
	capMu    sync.Mutex
	inflight float64
	// SlotWait overrides the wait for a model slot (tests); 0 = SlotWait.
	SlotWaitFor time.Duration
	slotOnce    sync.Once
	slots       chan struct{}
}

// maxModelCalls is how many model calls run at the same time; others wait for a slot.
const maxModelCalls = 2

// SlotWait is how long a message waits for a model slot before it falls back to the rules. With the
// model call's own 60 s bound (AgentTimeout) a request stays under Cloudflare's 100 s limit.
const SlotWait = 25 * time.Second

func (s *Service) slotChan() chan struct{} {
	s.slotOnce.Do(func() { s.slots = make(chan struct{}, maxModelCalls) })
	return s.slots
}

// acquireModel takes a model slot; ok is false when none came free in slotWait. release gives the
// slot back and drops the reservation made by reserve.
func (s *Service) acquireModel() (release func(), ok bool) {
	wait := SlotWait
	if s.SlotWaitFor > 0 {
		wait = s.SlotWaitFor
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case s.slotChan() <- struct{}{}:
		return func() { <-s.slots }, true
	case <-t.C:
		return func() {}, false
	}
}

// reserve books one call's per-message cost against the daily cap. ok is false when the cap is
// already reached by what was spent plus what the running calls reserved. release returns the
// reservation; call it after the call's cost has been stored.
func (s *Service) reserve() (release func(), ok bool, err error) {
	s.capMu.Lock()
	defer s.capMu.Unlock()
	spent, err := s.SpentToday()
	if err != nil {
		return func() {}, false, err
	}
	oc := s.Cfg.Orchestrator
	if spent+s.inflight >= oc.DailyUSD {
		return func() {}, false, nil
	}
	s.inflight += oc.PerMessageUSD
	return func() {
		s.capMu.Lock()
		s.inflight -= oc.PerMessageUSD
		s.capMu.Unlock()
	}, true, nil
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// ItemRef names a task an Apply filed.
type ItemRef struct {
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	ID        string `json:"id,omitempty"` // "" for a Mac task (the Mac assigns the id)
	Title     string `json:"title"`
	// Command is the satellite command that adds the task (Mac projects).
	Command string `json:"command,omitempty"`
}

// Created describes a project Apply made.
type Created struct {
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	// Note is the brain note ("" when skipped); NoteSkipped says why.
	Note        string `json:"note,omitempty"`
	NoteSkipped string `json:"note_skipped,omitempty"`
}

// Result is what acting on a proposal did, shown on the card.
type Result struct {
	Message  string    `json:"message"`
	Items    []ItemRef `json:"items,omitempty"`
	RunID    string    `json:"run_id,omitempty"`
	Created  *Created  `json:"created,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
	// Start (a filing from Telegram) says what happens to the tasks: one of the Start* outcomes.
	Start string `json:"start,omitempty"`
	// Where names the satellite a Mac filing was queued for.
	Where string `json:"where,omitempty"`
}
