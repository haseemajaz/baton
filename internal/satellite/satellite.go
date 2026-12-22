// Package satellite connects a Mac running baton (role satellite) to the
// server (role server). The Mac pushes batches from a SQLite outbox and polls
// for commands; the server stores what the Mac sends, hands out commands
// created by the owner's clicks on mac-homed items and proxies backlog writes for
// server-homed projects. A device token can never make work run on the server.
package satellite

import (
	"encoding/json"
	"errors"
	"time"

	"baton/internal/planlimits"
	"baton/internal/spending"
)

// Version is the batch and poll format version. Both sides refuse another
// major version.
const Version = 1

// CommandTTL is how long an action command (run, merge, send back, discard,
// move, dispatch) stays valid: the server never hands out an older one that the
// Mac has not been given (it acks it "expired"), and the Mac refuses an older one
// it is given late. The owner clicked something minutes ago; a Mac that was asleep
// over the weekend must not replay a merge on Monday.
const CommandTTL = 30 * time.Minute

// LateSafeTTL is the validity of the commands that are safe to apply late: adding
// a task (Ask, Telegram) and recording a decision's answer change nothing that
// the passing of time makes dangerous, and the person who filed them is told
// that the Mac adds them "when it is back".
const LateSafeTTL = 7 * 24 * time.Hour

// lateSafe are the command kinds that use LateSafeTTL.
var lateSafe = map[string]bool{CmdAdd: true, CmdAddHeld: true, CmdDecide: true, CmdComment: true}

// Batch item kinds.
const (
	KindUsage      = "usage"
	KindSession    = "session"
	KindBrainEvent = "brain_event"
	KindProject    = "project"
	KindItem       = "item"
	KindRun        = "run"
	KindGate       = "gate"
	KindSpend      = "spend"
	KindTotals     = "totals"
	// KindPlanLimit is a plan-limit reading of the Mac (planlimits.Reading);
	// a server that does not know it skips it.
	KindPlanLimit = "plan_limit"
	// KindWithdraw tells the server to forget a project it was sent before
	// (uploads switched off, untracked, removed or moved): WithdrawPayload.
	// A server that does not know it skips it.
	KindWithdraw = "withdraw"
	// KindDropped tells the server that the Mac's outbox hit its cap and dropped
	// items (DroppedPayload). It carries counts only, no project; a server that does
	// not know it skips it.
	KindDropped = "dropped"
	// KindSetup tells the server what is wrong with the Mac's own setup (SetupPayload): the names of
	// its upgrade findings, never their text, so nothing about the work profile leaves the Mac. A
	// server that does not know it skips it.
	KindSetup = "setup"
)

// SetupPayload lists the names of the Mac's current setup problems (empty = none).
type SetupPayload struct {
	Problems []string `json:"problems"`
}

// WithdrawPayload names a project the server must forget. The field is not
// project_id on purpose: the Mac sends it for projects that no longer exist
// or no longer upload, so the redaction scope of the project must not apply
// (it would drop the item). It carries only the id the server already has.
type WithdrawPayload struct {
	Withdraw string `json:"withdraw"`
	Reason   string `json:"reason,omitempty"`
	// Moved: the project moved to the server. The server drops only the
	// project, its items and gate results; the Mac's run history, sessions
	// and totals stay and show under the server's project.
	Moved bool `json:"moved,omitempty"`
}

var batchKinds = map[string]bool{
	KindUsage: true, KindSession: true, KindBrainEvent: true, KindProject: true, KindItem: true,
	KindRun: true, KindGate: true, KindSpend: true, KindTotals: true, KindPlanLimit: true, KindWithdraw: true, KindDropped: true, KindSetup: true,
}

// Command kinds (server -> Mac): the existing UI actions only.
const (
	CmdDecide   = "decide"
	CmdMove     = "move"
	CmdRun      = "run"
	CmdMerge    = "merge"
	CmdSendBack = "send_back"
	CmdDiscard  = "discard"
	// CmdDispatch pauses or resumes the Mac's dispatcher (payload Action
	// "pause" or "resume"); its project key is "<device>/". A Mac that does
	// not know it answers "refused".
	CmdDispatch = "dispatch"
	// CmdAdd adds a Ready @agent task to a project (Ask files into Mac
	// projects this way; payload Title, Size, Body, Context). The Mac assigns the id.
	// A Mac that does not know it answers "refused".
	CmdAdd = "add"
	// CmdAddHeld is CmdAdd for a task filed from Telegram: the Mac adds it tagged #held (and,
	// when the payload says so, #security or #prod), so its dispatcher never starts it on its own.
	// It is a kind of its own so that a Mac running an older Baton answers "refused: unknown
	// command" instead of adding the task as a plain, startable one (fail closed). Telegram never
	// queues CmdAdd.
	CmdAddHeld = "add_held"
	// CmdComment adds the owner's comment to an item (payload Item, Note = the text, At = when it was
	// written). A Mac that does not know it answers "refused".
	CmdComment = "comment"
)

var commandKinds = map[string]bool{
	CmdDecide: true, CmdMove: true, CmdRun: true, CmdMerge: true, CmdSendBack: true, CmdDiscard: true, CmdDispatch: true, CmdAdd: true, CmdAddHeld: true, CmdComment: true,
}

// Homes of a project.
const (
	HomeLocal  = "local"  // homed on this machine (the default row value)
	HomeServer = "server" // homed on the server, its backlog written there
)

// ServerDevice is the remote_spend row the Mac keeps for the server's spend.
const ServerDevice = "server"

// ErrUnreachable is returned when the server cannot be reached (network
// error, timeout or a 5xx from the server or Cloudflare).
var ErrUnreachable = errors.New("server unreachable, try again")

// Spend is one side's dispatcher spend for a day (YYYY-MM-DD, local time).
// Reserved is the caps of its runs still running: money they may yet spend.
// Month (YYYY-MM) and MonthUSD are its spend this month, for the monthly
// budget; a peer that does not send them counts as 0 for the month.
type Spend struct {
	Day       string  `json:"day"`
	USD       float64 `json:"usd"`
	CodexRuns int     `json:"codex_runs"`
	Reserved  float64 `json:"reserved,omitempty"`
	Month     string  `json:"month,omitempty"`
	MonthUSD  float64 `json:"month_usd,omitempty"`
}

// BatchItem is one outbox row. Seq is the Mac's outbox sequence number; the
// server applies each (device, seq) once.
type BatchItem struct {
	Seq     int64           `json:"seq"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	// Epoch is the batch's epoch, set by the server for Ingest; never on
	// the wire.
	Epoch string `json:"-"`
}

// Batch is the body of POST /api/sat/batch. Seq is the first item's seq (0
// for a heartbeat without items, which only exchanges spend). Epoch names
// the Mac database the seqs come from (a random id kept in it): after a
// database reset the seqs start again at 1 under a new epoch, so the
// server deduplicates per (device, epoch, seq).
type Batch struct {
	V      int         `json:"v"`
	Device string      `json:"device"`
	Epoch  string      `json:"epoch,omitempty"`
	Seq    int64       `json:"seq"`
	Items  []BatchItem `json:"items"`
	Spend  *Spend      `json:"spend,omitempty"`
}

// BatchResponse answers a batch: how many items were applied or already
// seen, the server's own spend for the pool, and what this server supports
// beyond Version (an older server sends no features).
type BatchResponse struct {
	V          int      `json:"v"`
	Applied    int      `json:"applied"`
	Duplicates int      `json:"duplicates"`
	Skipped    int      `json:"skipped"`
	Spend      Spend    `json:"spend"`
	Features   []string `json:"features,omitempty"`
	Shared
}

// Shared is what the server hands every satellite with each answer, so the
// Mac's dispatcher obeys the same pool: the effective spending limits and
// the server's own plan-limit readings (its Codex runs). Both are optional;
// a Mac that does not know them ignores them.
type Shared struct {
	Limits     *spending.Limits     `json:"limits,omitempty"`
	PlanLimits []planlimits.Reading `json:"plan_limits,omitempty"`
	// Zone is the IANA zone the server counts budget months in; the Mac
	// uses it for its own month spend so both sides agree.
	Zone string `json:"zone,omitempty"`
}

// FeatureBackfill: the server stores replayed history once (brain events
// deduplicated by the satellite's id) and keeps run metadata and day
// totals; `baton satellite backfill` refuses a server without it.
const FeatureBackfill = "backfill-v1"

// serverFeatures are the features this build's server announces.
var serverFeatures = []string{FeatureBackfill}

// HasFeature reports whether a server announced feature f.
func HasFeature(features []string, f string) bool {
	for _, x := range features {
		if x == f {
			return true
		}
	}
	return false
}

// Command is an action the owner clicked on the server for a mac-homed item.
type Command struct {
	ID         string          `json:"id"`
	ProjectKey string          `json:"project_key"`
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	Created    int64           `json:"created"` // Unix seconds
}

// Expired reports whether c is older than its kind's validity at now
// (CommandTTL; PlacementTTL for the placement kinds).
func (c Command) Expired(now time.Time) bool {
	return now.Sub(time.Unix(c.Created, 0)) > ttlOf(c.Kind)
}

// Home is the server's confirmation of a project the Mac moved.
type Home struct {
	Key     string `json:"key"`
	LocalID string `json:"local_id"`
	Home    string `json:"home"`
	// CloneURL is the SSH URL of the server clone's forgejo remote ("" =
	// unknown). When the key changed (`baton home rekey`) the Mac re-points
	// its own forgejo remote to it.
	CloneURL string `json:"clone_url,omitempty"`
}

// PollResponse is the body of GET /api/sat/commands.
type PollResponse struct {
	V        int       `json:"v"`
	Commands []Command `json:"commands"`
	Homes    []Home    `json:"homes"`
	Spend    Spend     `json:"spend"`
	Shared
}

// AckRequest is the body of POST /api/sat/commands/{id}/ack.
type AckRequest struct {
	Result string `json:"result"`
}

// BacklogRequest is the body of POST /api/sat/backlog/{op}: the project's
// server key (Forgejo owner/name) and the MCP tool's arguments.
type BacklogRequest struct {
	Project string          `json:"project"`
	Args    json.RawMessage `json:"args"`
}

// BacklogResponse is the tool's structured result and its text summary.
type BacklogResponse struct {
	Result  json.RawMessage `json:"result"`
	Summary string          `json:"summary"`
}

// HomeMoveRequest asks the server to ensure a Forgejo repo for a project.
type HomeMoveRequest struct {
	Name    string `json:"name"`
	LocalID string `json:"local_id"`
	// Owner names the Forgejo org of an existing repo to adopt. Empty or the
	// server's forgejo_owner = create Owner/Name; any other value must be in
	// the server's forgejo_adopt_owners, or the move is refused (400).
	Owner string `json:"owner,omitempty"`
}

// HomeInfo is the answer of GET /api/sat/home/info: what the Mac needs to
// tell an existing Forgejo repo from a foreign remote, so it can propose
// adopting it instead of creating a duplicate.
type HomeInfo struct {
	// Hosts are the host names of the server's Forgejo (web and SSH).
	Hosts []string `json:"hosts"`
	// Owner is where a create-move puts the repo (server.forgejo_owner).
	Owner string `json:"owner"`
	// AdoptOwners are the orgs whose existing repos may be adopted.
	AdoptOwners []string `json:"adopt_owners"`
}

// HomeMoveResponse names the repo the Mac pushes to.
type HomeMoveResponse struct {
	Key      string `json:"key"`
	CloneURL string `json:"clone_url"`
	// BaseBranch is the branch the server works on for this repo: its default
	// branch for an adopted repo, "main" for one it creates. "" (an older
	// server) means main. The Mac checks that it has the branch before it
	// pushes anything.
	BaseBranch string `json:"base_branch,omitempty"`
}

// HomeCloneRequest asks the server to clone a pushed repo.
type HomeCloneRequest struct {
	Key string `json:"key"`
}

// HomeCloneResponse returns the server's project id and any warnings about
// the new repo that need the owner's hand (for example: main is not protected).
type HomeCloneResponse struct {
	Key       string   `json:"key"`
	ProjectID string   `json:"project_id"`
	Warnings  []string `json:"warnings,omitempty"`
}

// day formats t as the pool's day key.
func day(t time.Time) string { return t.Format("2006-01-02") }
