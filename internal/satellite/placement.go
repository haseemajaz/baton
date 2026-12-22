package satellite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/projects"
)

// Placement commands (T-37): the owner changes where a Mac project lives from the
// server's UI. The Mac runs headless, so each change is a command the Mac
// applies with the same code as its own endpoints (SetUpload, Mover). Only
// The owner's browser session on the server queues them, never a device token.

// Placement command kinds (server -> Mac).
const (
	// CmdUpload switches a work project's metadata uploads (PlacementPayload.On).
	// From the server only "off" does anything: copying is turned on on the Mac.
	CmdUpload = "upload"
	// CmdHomePreview asks the Mac for the preview of a home move; the Mac
	// answers with ResultPreview + a PreviewReport as the command's result.
	CmdHomePreview = "home_preview"
	// CmdHomeMove moves a private project's home to the server. It carries the
	// digest of the preview the owner saw; the Mac re-runs the preview and refuses
	// when it differs. Its result is ResultMoved + a MoveOutcome.
	CmdHomeMove = "home_move"
)

// Result prefixes of the two kinds that report more than a sentence.
const (
	ResultPreview = "preview: "
	ResultMoved   = "moved: "
)

// PlacementKinds are the command kinds of this file.
var PlacementKinds = map[string]bool{CmdUpload: true, CmdHomePreview: true, CmdHomeMove: true}

func init() {
	for k := range PlacementKinds {
		commandKinds[k] = true
	}
}

// PlacementTTL is how long a placement command stays valid. It is short on
// purpose: the owner watches the answer in the browser, and a move or a switch
// must not run hours later when the Mac comes back.
const PlacementTTL = 10 * time.Minute

// MoveTimeout bounds a home move (push and clone).
const MoveTimeout = 30 * time.Minute

// maxResult is the largest result the server stores for a preview or a move
// (Server.handleAck keeps everything else at 2000 bytes).
const maxResult = 60 << 10

// resultLimit is how much of an ack's result the server keeps, by the kind of
// the command it answers: a preview or a move report is structured and kept
// whole, anything else is a sentence.
func resultLimit(kind string) int {
	if kind == CmdHomePreview || kind == CmdHomeMove {
		return maxResult
	}
	return 2000
}

// phaseMargin is the slack after the Mac's own limits before the server
// calls a command lost (clock skew, the ack's trip).
const phaseMargin = 3 * time.Minute

// RunDeadline is the latest a Mac that took the command can still answer,
// measured from its creation with the Mac's own limits: the Mac refuses a
// placement command older than PlacementTTL, so one that is applied at all
// starts by Created + PlacementTTL; a preview then takes at most 2 minutes
// (inside the margin), a move at most MoveTimeout. Commands wait behind each
// other on the Mac (a bulk of previews, a long move first), so the time since
// the poll handed one over says nothing about when the Mac gets to it.
func RunDeadline(kind string, created time.Time) time.Time {
	d := created.Add(PlacementTTL + phaseMargin)
	if kind == CmdHomeMove {
		d = d.Add(MoveTimeout)
	}
	return d
}

// PlacementPhase classifies a placement command that has no answer yet:
// Running when the poll handed it to the Mac and the Mac can still be at it
// (before RunDeadline), expired when it was never handed over within
// PlacementTTL (the Mac was away) or was handed over and is past RunDeadline.
func PlacementPhase(c CommandState, now time.Time) (running, expired bool) {
	if c.State != CommandQueued || !PlacementKinds[c.Kind] {
		return false, false
	}
	if c.Handed.IsZero() {
		return false, now.Sub(c.Created) > PlacementTTL
	}
	if now.After(RunDeadline(c.Kind, c.Created)) {
		return false, true
	}
	return true, false
}

// ttlOf is the validity of a command of kind.
func ttlOf(kind string) time.Duration {
	switch {
	case PlacementKinds[kind]:
		return PlacementTTL
	case lateSafe[kind]:
		return LateSafeTTL
	}
	return CommandTTL
}

// ttlWords names ttlOf(kind) in the refusal of an expired command.
func ttlWords(kind string) string {
	switch {
	case PlacementKinds[kind]:
		return "10 minutes"
	case lateSafe[kind]:
		return "7 days"
	}
	return "30 minutes"
}

// PlacementPayload is the payload of the placement kinds. The Mac accepts no
// other field: a name, path or repo from the server is never used (the
// project is the command's key).
type PlacementPayload struct {
	// Item stays empty; it exists so QueueCommand's per-item dedup sees "".
	Item string `json:"item"`
	// On is the upload switch (CmdUpload).
	On *bool `json:"on,omitempty"`
	// Preview is the digest of the preview the owner confirmed (CmdHomeMove).
	Preview string `json:"preview,omitempty"`
	// Create makes a new repo even when the project's remote names one to
	// adopt (CmdHomePreview and CmdHomeMove, as the local endpoint's flag).
	Create bool `json:"create,omitempty"`
}

var digestRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidDigest reports whether s has the shape of a PreviewDigest.
func ValidDigest(s string) bool { return digestRe.MatchString(s) }

// PreviewReport is a move preview as the UI shows it: the Mac's own endpoint
// and the server's answer to a home_preview command use the same shape.
type PreviewReport struct {
	Project string `json:"project"`
	// Path is the Mac's own endpoint only: it never goes over a command result.
	Path   string `json:"path,omitempty"`
	Remote string `json:"remote"`
	// Adopt: the move homes the project on an existing Forgejo repo (Target)
	// instead of creating one; CanCreate offers the new repo as the other
	// choice. Target is "<owner>/<repo>" of what the move uses ("" = unknown
	// before the server was asked).
	Adopt     bool     `json:"adopt"`
	Target    string   `json:"target"`
	AdoptFrom string   `json:"adopt_from"`
	CanCreate bool     `json:"can_create"`
	Branches  []string `json:"branches"`
	Skipped   []string `json:"skipped"`
	Refusals  []string `json:"refusals"`
	CanMove   bool     `json:"can_move"`
	Command   string   `json:"command"`
	// Digest identifies what this preview showed; the move must send it back,
	// so it pushes only what the owner saw (a changed preview is refused).
	Digest string `json:"digest"`
}

// MoveOutcome is the result of a home_move that took effect.
type MoveOutcome struct {
	Key       string   `json:"key"`
	ProjectID string   `json:"server_project_id"`
	Message   string   `json:"message"`
	Warnings  []string `json:"warnings"`
}

// HomeCommand is the CLI command that does a project's home move.
func HomeCommand(name string) string { return "baton home move " + name }

// NewPreviewReport renders a preview for the UI.
func NewPreviewReport(pv Preview) PreviewReport {
	out := PreviewReport{Project: pv.Project.Name, Path: pv.Project.Path, Remote: pv.Remote,
		Branches: nonNil(pv.Branches), Skipped: nonNil(pv.Skipped), Refusals: nonNil(pv.Refusals),
		CanMove: len(pv.Refusals) == 0, Command: HomeCommand(pv.Project.Name) + " --yes", Digest: PreviewDigest(pv)}
	if pv.Owner != "" {
		out.Target = pv.Owner + "/" + pv.Repo
	}
	if pv.Adopt != nil {
		out.Adopt, out.CanCreate = true, true
		out.Target, out.AdoptFrom = pv.Adopt.Owner+"/"+pv.Adopt.Name, pv.Adopt.Remote
	}
	return out
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// PreviewDigest hashes what a preview shows (remote, target, branches, skipped, refusals).
func PreviewDigest(pv Preview) string {
	target := "create:" + pv.Owner + "/" + pv.Repo
	if pv.Adopt != nil {
		target = "adopt:" + pv.Adopt.Owner + "/" + pv.Adopt.Name
	}
	h := sha256.New()
	for _, part := range [][]string{{pv.Project.ID, pv.Remote, target}, pv.Branches, pv.Skipped, pv.Refusals} {
		for _, s := range part {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// MoveOptions turns the create flag into the Mover's option.
func MoveOptions(create bool) []MoveOption {
	if create {
		return []MoveOption{ForceCreate()}
	}
	return nil
}

// TryLock claims the one home move this process runs at a time: the Mac's own
// endpoint and the server's commands share it.
// project is the project being moved (see Moving).
func (m *Mover) TryLock(project string) bool {
	if !m.mu.TryLock() {
		return false
	}
	m.movingMu.Lock()
	m.moving = project
	m.movingMu.Unlock()
	return true
}

// Unlock releases TryLock.
func (m *Mover) Unlock() {
	m.movingMu.Lock()
	m.moving = ""
	m.movingMu.Unlock()
	m.mu.Unlock()
}

// moveHeld reports whether any move holds the lock.
func (m *Mover) moveHeld() bool {
	m.movingMu.Lock()
	defer m.movingMu.Unlock()
	return m.moving != ""
}

// Moving reports whether a home move of project is running (TryLock held).
func (m *Mover) Moving(project string) bool {
	m.movingMu.Lock()
	defer m.movingMu.Unlock()
	return project != "" && m.moving == project
}

// applyPlacement applies a placement command for p, which decide has
// already checked: the project exists here, is not homed on the server and the
// key is not a pseudonym. It returns the result text the Mac acks.
func (c *Client) applyPlacement(ctx context.Context, cmd Command, p projects.Project, h ProjectHome) string {
	var pl PlacementPayload
	dec := json.NewDecoder(bytes.NewReader(cmd.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pl); err != nil {
		return "refused: malformed " + cmd.Kind + " payload"
	}
	if pl.Item != "" {
		return "refused: " + cmd.Kind + " names no item"
	}
	switch cmd.Kind {
	case CmdUpload:
		return c.applyUpload(p, h, pl)
	case CmdHomePreview, CmdHomeMove:
		return c.applyMove(ctx, cmd.Kind, p, pl)
	}
	return fmt.Sprintf("refused: unknown command %q", cmd.Kind)
}

// applyUpload switches a work project's uploads. The server only ever turns
// them off: turning copying on happens on the Mac (the server knows a project
// whose uploads are off by a pseudonym only, which a command never addresses),
// so "on" is accepted for a project that already uploads (nothing changes) and
// refused otherwise. decide has already answered a work project whose
// uploads are off, so here they are on.
func (c *Client) applyUpload(p projects.Project, h ProjectHome, pl PlacementPayload) string {
	switch {
	case pl.On == nil || pl.Preview != "" || pl.Create:
		return `refused: upload command needs {"on": true|false}`
	case !c.Cfg.IsWork(p.Profile):
		return "refused: " + p.Name + " is not a work project: uploads apply to work projects only"
	case *pl.On && h.Upload:
		return "ok: " + p.Name + ": uploads are already on"
	case *pl.On:
		return "refused: " + p.Name + ": copying is switched on on the Mac only"
	}
	if err := SetUpload(c.DB, c.Cfg, p, false); err != nil {
		return "error: " + err.Error()
	}
	msg := p.Name + ": uploads off, only totals leave this Mac"
	_ = events.Record(c.DB, "home", p.ID, msg+" (from the server)")
	c.Notify() // the totals go up under the pseudonym now
	return "ok: " + msg
}

// applyMove runs the preview or the move of a private project.
func (c *Client) applyMove(ctx context.Context, kind string, p projects.Project, pl PlacementPayload) string {
	switch {
	case c.Cfg.IsWork(p.Profile):
		return "refused: work projects stay on the Mac"
	case c.Mover == nil:
		return "refused: this Mac cannot move projects from here; run " + HomeCommand(p.Name) + " on it"
	case pl.On != nil:
		return "refused: " + kind + " takes no upload switch"
	}
	if kind == CmdHomePreview {
		if pl.Preview != "" {
			return "refused: a preview takes no digest"
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		pv, err := c.Mover.Preview(ctx, p, MoveOptions(pl.Create)...)
		if err != nil {
			return "error: " + scrubText(err.Error(), p)
		}
		rep := NewPreviewReport(pv)
		// The Mac's paths and credentials stay on the Mac, also inside a refusal that names the
		// checkout or a remote URL (the digest was taken before).
		rep.Path, rep.Remote = "", stripUserinfo(rep.Remote)
		for i, r := range rep.Refusals {
			rep.Refusals[i] = scrubText(r, p)
		}
		b, err := json.Marshal(rep)
		if err != nil || len(b) > maxResult-len(ResultPreview) {
			return "refused: the preview is too large to report (" + fmt.Sprint(len(pv.Branches)) + " branches); move it on the Mac with " + HomeCommand(p.Name)
		}
		return ResultPreview + string(b)
	}
	// CmdHomeMove
	if !digestRe.MatchString(pl.Preview) {
		return "refused: a home move needs the digest of the preview the owner confirmed"
	}
	if !c.Mover.TryLock(p.ID) {
		return "refused: a home move is already running on this Mac; try again when it has finished"
	}
	defer c.Mover.Unlock()
	ctx, cancel := context.WithTimeout(ctx, MoveTimeout)
	defer cancel()
	// One preview: Move checks its own against the digest the owner confirmed and moves nothing on a mismatch.
	_, res, err := c.Mover.Move(ctx, p, append(MoveOptions(pl.Create), ExpectDigest(pl.Preview))...)
	if err != nil {
		_ = events.Record(c.DB, "home", p.ID, fmt.Sprintf("home move of %s from the server failed: %s", p.Name, clipLine(scrubText(err.Error(), p), 300)))
		switch {
		case errors.Is(err, ErrPreviewChanged):
			return "refused: the project changed since the preview; preview it again and confirm again"
		case errors.Is(err, ErrMoveRefused):
			return "refused: " + clipLine(scrubText(err.Error(), p), 1500)
		}
		return "error: " + clipLine(scrubText(err.Error(), p), 1500)
	}
	key := res.Key
	if key == "" { // the clone answer names it; the home row has it too
		if h, err := GetHome(c.DB, p.ID); err == nil {
			key = h.ForgejoRepo
		}
	}
	out := MoveOutcome{Key: key, ProjectID: res.ProjectID, Warnings: []string{},
		Message: fmt.Sprintf("%s is now homed on the server as %s; its backlog is written there", p.Name, key)}
	_ = events.Record(c.DB, "home", p.ID, fmt.Sprintf("%s moved to the server as %s (from the server)", p.Name, key))
	for i, w := range res.Warnings {
		if i == 20 {
			break
		}
		_ = events.Record(c.DB, "home", p.ID, fmt.Sprintf("%s moved to the server as %s: %s", p.Name, key, clipLine(w, 700)))
		out.Warnings = append(out.Warnings, clipLine(w, 700))
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "ok: " + out.Message
	}
	return ResultMoved + string(b)
}

var urlUserinfoRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/@\s]*@`)

// Sanitize is what the server does with a report it received: a Mac's path
// never shows (the Mac does not send it, this is the second lock) and URLs lose credentials.
func (r *PreviewReport) Sanitize() {
	r.Path, r.Remote = "", stripUserinfo(r.Remote)
	for i, x := range r.Refusals {
		r.Refusals[i] = stripUserinfo(x)
	}
}

// stripUserinfo removes the user (and password) of every scheme URL in s.
func stripUserinfo(s string) string { return urlUserinfoRe.ReplaceAllString(s, "$1") }

// scrubText makes a text safe to send to the server: the project's directory
// (as written and with symlinks resolved) becomes its name, the home directory
// becomes ~, and URLs lose their credentials.
func scrubText(s string, p projects.Project) string {
	var dirs []string
	if p.Path != "" {
		dirs = append(dirs, p.Path)
		if r, err := filepath.EvalSymlinks(p.Path); err == nil && r != p.Path {
			dirs = append(dirs, r)
		}
	}
	for _, d := range dirs {
		s = strings.ReplaceAll(s, d, p.Name)
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" && h != "/" {
		s = strings.ReplaceAll(s, h, "~")
		if r, err := filepath.EvalSymlinks(h); err == nil && r != h {
			s = strings.ReplaceAll(s, r, "~")
		}
	}
	return stripUserinfo(s)
}

func clipLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n]
	}
	return s
}
