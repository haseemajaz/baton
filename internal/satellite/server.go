package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/gitsync"
	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/spending"
	"baton/internal/state"
)

// RepoEnsurer is what the server needs from git sync to take a project
// home: create (or find) the Forgejo repo, then clone and register it.
// Task 9 adapts gitsync.Forgejo and gitsync.Syncer to it.
type RepoEnsurer interface {
	// EnsureRepo creates the repo <forgejo_owner>/<name> if needed
	// (idempotent) and returns the URL the Mac pushes to and the server
	// clones from.
	EnsureRepo(name string) (cloneURL string, err error)
	// AdoptRepo returns the URL of the existing repo owner/name and Forgejo's
	// own spelling of its name; it creates nothing and refuses a missing or
	// archived repo and one the bot cannot push to. The caller passes
	// allow-listed owners only.
	AdoptRepo(owner, name string) (cloneURL, canonicalName string, err error)
	// CloneProject clones cloneURL into the server's repos dir, registers
	// and tracks the project of owner/name, and returns its project id.
	CloneProject(ctx context.Context, owner, name, cloneURL string) (projectID string, err error)
}

// BaseBrancher is an optional capability of a RepoEnsurer: the default branch
// of an existing repo, which becomes the base branch of its adopted project.
type BaseBrancher interface {
	DefaultBranch(ctx context.Context, owner, name string) (string, error)
}

// BaseCloner is an optional capability of a RepoEnsurer: clone with the base
// branch the move announced (carried in home_moves) instead of asking Forgejo again.
type BaseCloner interface {
	CloneProjectBase(ctx context.Context, owner, name, cloneURL, base string) (projectID string, err error)
}

// BacklogFunc runs one backlog tool (list, add, update, propose) on a
// server project with the MCP tools' validation; mcpserver.HandleBacklog.
type BacklogFunc func(ctx context.Context, op, projectID string, args json.RawMessage) (result json.RawMessage, summary string, err error)

// Server is the server side of the satellite protocol. Its routes under
// /api/sat/ need a device token; /api/devices is a browser route.
type Server struct {
	DB  *state.DB
	Cfg config.Config
	Now func() time.Time
	// Own is the server's own dispatcher spend; nil = dispatch.SpentToday.
	Own func(now time.Time) (usd float64, codexRuns int)
	// Ingest stores one new batch item (any kind but spend) inside the
	// batch's transaction; it runs once per (device, seq). nil = drop.
	Ingest func(tx *sql.Tx, device string, it BatchItem) error
	// Backlog serves the MCP proxy; nil answers 501.
	Backlog BacklogFunc
	// Repos serves home move; nil answers 501.
	Repos RepoEnsurer
	// ForgejoHosts are the host names of the server's Forgejo (web and SSH),
	// sent to the Mac so it can recognise its remotes; nil = none.
	ForgejoHosts func() []string
	Logger       *slog.Logger
	// Identity names the owner for browser writes (pairing codes, revoke) and
	// their audit events: his verified Access email. nil or !ok refuses.
	Identity func(r *http.Request) (who string, ok bool)
	// Passkey reports that the request's browser session signed in with a
	// passkey. Pairing codes and revokes need it (a pairing code is a device
	// credential for 10 minutes); nil refuses them: fail closed.
	Passkey func(r *http.Request) bool
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (s *Server) ownSpend() Spend {
	return ownSpend(s.DB, s.now(), spending.Location(s.DB, s.Cfg), s.Own)
}

// shared is what every answer to a satellite carries: the effective
// spending limits and the server's own plan-limit readings.
func (s *Server) shared() Shared {
	lim, _ := spending.Effective(s.DB, s.Cfg)
	out := Shared{Limits: &lim, Zone: spending.ZoneName(s.Cfg)}
	local, err := planlimits.Local(s.DB)
	if err != nil {
		s.log().Warn("satellite: plan limits unreadable", "error", err)
	}
	out.PlanLimits = local
	return out
}

// Routes registers the satellite and device routes (web.Server.Routes).
func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/sat/batch", s.sat(s.handleBatch))
	mux.HandleFunc("GET /api/sat/commands", s.sat(s.handleCommands))
	mux.HandleFunc("POST /api/sat/commands/{id}/ack", s.sat(s.handleAck))
	mux.HandleFunc("POST /api/sat/backlog/{op}", s.sat(s.handleBacklog))
	mux.HandleFunc("GET /api/sat/home/info", s.sat(s.handleHomeInfo))
	mux.HandleFunc("POST /api/sat/home/move", s.sat(s.handleHomeMove))
	mux.HandleFunc("POST /api/sat/home/clone", s.sat(s.handleHomeClone))
	// No device token yet: the pairing code is the credential (Cloudflare
	// Access still demands the service token on /api/sat/*).
	mux.HandleFunc("POST /api/sat/pair", s.handleSatPair)
	mux.HandleFunc("GET /api/devices", s.handleDevices)
	mux.HandleFunc("POST /api/devices/pair", s.handlePairCode)
	mux.HandleFunc("POST /api/devices/{id}/revoke", s.handleRevoke)
}

type deviceHandler func(w http.ResponseWriter, r *http.Request, d Device)

// sat requires a valid, unrevoked device token.
func (s *Server) sat(h deviceHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, err := s.authenticate(r.Header.Get("Authorization"))
		switch {
		case errors.Is(err, errBadToken):
			writeErr(w, http.StatusUnauthorized, errors.New("device token missing, unknown or revoked"))
			return
		case err != nil:
			s.log().Error("satellite auth", "error", err)
			writeErr(w, http.StatusInternalServerError, errors.New("device check failed"))
			return
		}
		h(w, r, d)
	}
}

// badRequest marks an error the client caused (400).
type badRequest struct{ error }

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request, d Device) {
	var b Batch
	if err := readJSON(r, &b, 8<<20); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if b.V != Version {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("batch version %d not supported (want %d)", b.V, Version))
		return
	}
	if b.Device != d.ID {
		writeErr(w, http.StatusForbidden, fmt.Errorf("batch device %q does not match the token", b.Device))
		return
	}
	res, err := s.applyBatch(d, b)
	var br badRequest
	switch {
	case errors.As(err, &br):
		writeErr(w, http.StatusBadRequest, err)
		return
	case err != nil:
		s.log().Error("satellite batch", "device", d.ID, "seq", b.Seq, "error", err)
		writeErr(w, http.StatusInternalServerError, errors.New("batch not stored, retry"))
		return
	}
	writeJSON(w, res)
}

// applyBatch stores the batch in one transaction. Each item is applied once
// per (device, epoch, seq); a replayed item counts as a duplicate.
func (s *Server) applyBatch(d Device, b Batch) (BatchResponse, error) {
	res := BatchResponse{V: Version, Features: serverFeatures}
	var last int64
	for _, it := range b.Items { // validate everything before anything is applied
		if it.Seq <= last {
			return res, badRequest{fmt.Errorf("item seq %d: seqs must be positive and increasing", it.Seq)}
		}
		last = it.Seq
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, it := range b.Items {
		r, err := tx.Exec(`INSERT OR IGNORE INTO sat_seen (device, epoch, seq) VALUES (?, ?, ?)`, d.ID, b.Epoch, it.Seq)
		if err != nil {
			return res, err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			res.Duplicates++
			continue
		}
		if !batchKinds[it.Kind] {
			res.Skipped++
			continue
		}
		it.Epoch = b.Epoch
		if err := s.applyItem(tx, d, it); err != nil {
			return res, err
		}
		res.Applied++
	}
	if b.Spend != nil {
		if err := storeSpend(tx, d.ID, *b.Spend, s.now()); err != nil {
			return res, err
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Spend = s.ownSpend()
	res.Shared = s.shared()
	return res, nil
}

func (s *Server) applyItem(tx *sql.Tx, d Device, it BatchItem) error {
	switch it.Kind {
	case KindSpend:
		var sp Spend
		if err := json.Unmarshal(it.Payload, &sp); err != nil {
			return badRequest{fmt.Errorf("item %d: spend: %w", it.Seq, err)}
		}
		return storeSpend(tx, d.ID, sp, s.now())
	case KindProject:
		var p ProjectPayload
		if err := json.Unmarshal(it.Payload, &p); err != nil || p.ProjectID == "" {
			return badRequest{fmt.Errorf("item %d: project payload needs project_id", it.Seq)}
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, '')`,
			d.ID+"/"+p.ProjectID, d.ID, p.ProjectID); err != nil {
			return err
		}
	}
	if s.Ingest != nil {
		return s.Ingest(tx, d.ID, it)
	}
	return nil
}

// expireCommands acks the device's commands that were never handed over within
// their validity (the Mac was away): they are not applied late, whatever the
// kind. A command already handed over is the Mac's to finish or refuse.
func (s *Server) expireCommands(device string) {
	now := s.now()
	rows, err := s.DB.Query(`SELECT id, kind, created FROM sat_commands
		WHERE device = ? AND COALESCE(acked, 0) = 0 AND handed IS NULL AND created < ?`, device, now.Add(-PlacementTTL).Unix())
	if err != nil {
		s.log().Warn("satellite: expiring old commands", "error", err)
		return
	}
	type old struct{ id, kind string }
	var due []old
	for rows.Next() {
		var o old
		var created int64
		if err := rows.Scan(&o.id, &o.kind, &created); err == nil && now.Sub(time.Unix(created, 0)) > ttlOf(o.kind) {
			due = append(due, o)
		}
	}
	_ = rows.Close()
	for _, o := range due {
		if _, err := s.DB.Exec(`UPDATE sat_commands SET acked = ?, result = ? WHERE id = ? AND device = ? AND COALESCE(acked, 0) = 0 AND handed IS NULL`,
			now.Unix(), "expired: not applied (the Mac did not fetch it within "+ttlWords(o.kind)+")", o.id, device); err != nil {
			s.log().Warn("satellite: expiring a command", "command", o.id, "error", err)
		}
	}
}

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request, d Device) {
	after := r.URL.Query().Get("after")
	s.expireCommands(d.ID)
	rows, err := s.DB.Query(`SELECT id, project_key, kind, payload, created FROM sat_commands
		WHERE device = ? AND COALESCE(acked, 0) = 0 AND id > ? ORDER BY id LIMIT 500`, d.ID, after)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("commands unavailable"))
		return
	}
	defer func() { _ = rows.Close() }()
	out := PollResponse{V: Version, Commands: []Command{}, Homes: []Home{}}
	for rows.Next() {
		var c Command
		var payload string
		if err := rows.Scan(&c.ID, &c.ProjectKey, &c.Kind, &payload, &c.Created); err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("commands unavailable"))
			return
		}
		c.Payload = json.RawMessage(payload)
		out.Commands = append(out.Commands, c)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("commands unavailable"))
		return
	}
	_ = rows.Close() // the single connection is needed for the hand-over below
	for _, c := range out.Commands {
		// Record the first hand-over: a command the Mac holds is running there, not waiting (see HandedState).
		if _, err := s.DB.Exec(`UPDATE sat_commands SET handed = ? WHERE id = ? AND device = ? AND handed IS NULL`, s.now().Unix(), c.ID, d.ID); err != nil {
			s.log().Warn("satellite: hand-over not recorded", "command", c.ID, "error", err)
		}
	}
	if out.Homes, err = s.homes(d.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("homes unavailable"))
		return
	}
	out.Spend = s.ownSpend()
	out.Shared = s.shared()
	writeJSON(w, out)
}

// homes lists the device's projects that are server-homed now.
func (s *Server) homes(device string) ([]Home, error) {
	rows, err := s.DB.Query(`SELECT pk.key, pk.local_id, ph.clone_url FROM project_keys pk
		JOIN project_home ph ON ph.project_id = pk.project_id
		WHERE pk.device = ? AND pk.project_id != '' AND ph.home = ? ORDER BY pk.key`, device, HomeServer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Home{}
	for rows.Next() {
		h := Home{Home: HomeServer}
		if err := rows.Scan(&h.Key, &h.LocalID, &h.CloneURL); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request, d Device) {
	id := r.PathValue("id")
	var a AckRequest
	if err := readJSON(r, &a, 2*maxResult); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var kind string
	if err := s.DB.QueryRow(`SELECT kind FROM sat_commands WHERE id = ? AND device = ?`, id, d.ID).Scan(&kind); err != nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("no command %s for this device", id))
		return
	}
	res, err := s.DB.Exec(`UPDATE sat_commands SET acked = ?, result = ? WHERE id = ? AND device = ? AND COALESCE(acked, 0) = 0`,
		s.now().Unix(), truncate(a.Result, resultLimit(kind)), id, d.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("ack not stored, retry"))
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := s.DB.QueryRow(`SELECT 1 FROM sat_commands WHERE id = ? AND device = ?`, id, d.ID).Scan(&one); err != nil {
			writeErr(w, http.StatusNotFound, fmt.Errorf("no command %s for this device", id))
			return
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// CreateCommand queues an action the owner clicked on the server for a
// mac-homed project of device. Projects whose uploads are off (pseudonymous
// keys) are answered on the Mac only.
func (s *Server) CreateCommand(device, projectKey, kind string, payload any) (string, error) {
	if !commandKinds[kind] {
		return "", fmt.Errorf("command kind %q: want decide, move, run, merge, send_back, discard, dispatch, add, upload, home_preview or home_move", kind)
	}
	var revoked int64
	if err := s.DB.QueryRow(`SELECT revoked FROM devices WHERE id = ?`, device).Scan(&revoked); err != nil {
		return "", fmt.Errorf("command for %s: %w", device, ErrUnknownDevice)
	}
	if revoked > 0 {
		return "", fmt.Errorf("command for %s: device revoked", device)
	}
	if kind == CmdDispatch {
		// Device-wide: pause or resume the Mac's dispatcher.
		if projectKey != device+"/" {
			return "", fmt.Errorf("command: dispatch commands use the key %s/", device)
		}
	} else {
		var owner string
		if err := s.DB.QueryRow(`SELECT device FROM project_keys WHERE key = ?`, projectKey).Scan(&owner); err != nil || owner != device {
			return "", fmt.Errorf("command: project %s is not a project of %s", projectKey, device)
		}
		if isPseudonym(s.Cfg.WorkProfile(), strings.TrimPrefix(projectKey, device+"/")) {
			return "", fmt.Errorf("command: %s has uploads off; answer it on the Mac", projectKey)
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("command payload: %w", err)
	}
	now := s.now()
	id := fmt.Sprintf("c-%016x-%s", commandStamp(now), randHex(4))
	if _, err := s.DB.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created, acked, result) VALUES (?, ?, ?, ?, ?, ?, 0, '')`,
		id, device, projectKey, kind, string(b), now.Unix()); err != nil {
		return "", fmt.Errorf("command: %w", err)
	}
	return id, nil
}

var backlogOps = map[string]bool{"list": true, "add": true, "update": true, "propose": true}

func (s *Server) handleBacklog(w http.ResponseWriter, r *http.Request, d Device) {
	op := r.PathValue("op")
	if !backlogOps[op] {
		writeErr(w, http.StatusNotFound, fmt.Errorf("backlog op %q: want list, add, update or propose", op))
		return
	}
	var req BacklogRequest
	if err := readJSON(r, &req, 256<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.serverProject(req.Project)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if err := authorize(op, p, req.Args); err != nil {
		s.log().Warn("satellite backlog refused", "device", d.ID, "op", op, "project", req.Project, "reason", err.Error())
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if s.Backlog == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("backlog proxy not available on this server"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	res, summary, err := s.Backlog(ctx, op, p.ID, req.Args)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, BacklogResponse{Result: res, Summary: summary})
}

var (
	repoNameRe = config.RepoNameRe
	localIDRe  = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

func (s *Server) handleHomeMove(w http.ResponseWriter, r *http.Request, d Device) {
	if s.Repos == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("home move needs Forgejo on the server"))
		return
	}
	var req HomeMoveRequest
	if err := readJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !repoNameRe.MatchString(req.Name) || strings.HasSuffix(req.Name, ".git") || !localIDRe.MatchString(req.LocalID) {
		writeErr(w, http.StatusBadRequest, errors.New("home move: name must be a plain repo name and local_id a project id"))
		return
	}
	owner, adopt, ok := s.homeOwner(req.Owner)
	if !ok {
		s.log().Warn("home move refused: owner not allowed", "device", d.ID, "owner", truncate(req.Owner, 60))
		writeErr(w, http.StatusBadRequest, fmt.Errorf("home move: owner %q is not an organisation Baton adopts repos from", truncate(req.Owner, 60)))
		return
	}
	key := owner + "/" + req.Name
	// Forgejo treats home/X and home/x as one repo: compare without case.
	var bound string
	err := s.DB.QueryRow(`SELECT project_id FROM project_keys WHERE key = ? COLLATE NOCASE`, key).Scan(&bound)
	if err == nil && bound != "" {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is already on the server", key))
		return
	}
	// A repo adopted on the server itself (baton home adopt) has a project_home row but no device key.
	var homed int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM project_home WHERE forgejo_repo = ? COLLATE NOCASE AND home = ?`, key, HomeServer).Scan(&homed); err == nil && homed > 0 {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is already on the server", key))
		return
	}
	url, canon, err := s.homeURL(owner, req.Name, adopt)
	if err != nil {
		s.log().Error("home move: repo", "repo", key, "adopt", adopt, "error", err)
		if adopt {
			// The adopt checks are the user's to fix in Forgejo: say which one failed.
			writeErr(w, http.StatusUnprocessableEntity, fmt.Errorf("cannot adopt %s: %s", key, strings.TrimPrefix(err.Error(), "forgejo: ")))
			return
		}
		writeErr(w, http.StatusBadGateway, fmt.Errorf("forgejo: could not create %s", key))
		return
	}
	if canon != "" { // Forgejo's own spelling is the key
		key = owner + "/" + canon
	}
	if err := s.DB.QueryRow(`SELECT project_id FROM project_keys WHERE key = ? COLLATE NOCASE`, key).Scan(&bound); err == nil && bound != "" {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is already on the server", key))
		return
	}
	// The base branch is looked up before anything is recorded: a failed lookup leaves no pending
	// move behind (it would block the repo until it expired).
	base := gitsync.DefaultBase
	if bb, ok := s.Repos.(BaseBrancher); ok && adopt {
		if base, err = bb.DefaultBranch(r.Context(), owner, strings.TrimPrefix(key, owner+"/")); err != nil {
			s.log().Error("home move: default branch", "repo", key, "error", err)
			writeErr(w, http.StatusUnprocessableEntity, fmt.Errorf("cannot adopt %s: %s", key, strings.TrimPrefix(err.Error(), "forgejo: ")))
			return
		}
	}
	// A pending move of this repo (any spelling) from the same device, or one older than the TTL,
	// is replaced; a fresh one from another device is not: its Mac is still mid-move.
	now := s.now()
	if pm, found, err := gitsync.PendingMoveOf(s.DB, key, now); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("home move not recorded"))
		return
	} else if found && pm.Cloning {
		writeErr(w, http.StatusConflict, fmt.Errorf("the server is cloning %s for a home move right now; try again in a few minutes", key))
		return
	} else if found && pm.Device != d.ID && !pm.Stale {
		writeErr(w, http.StatusConflict, fmt.Errorf("a home move of %s from another device is pending (started %s ago); wait for it to finish or expire after %s, or cancel it on the server (`baton home cancel %s`)",
			key, now.Sub(pm.Created).Round(time.Minute), gitsync.PendingMoveTTL, pm.Key))
		return
	}
	// One transaction, conditional on the move not being cloned: a clone that started after the check
	// above still wins.
	if err := gitsync.RecordMove(s.DB, key, d.ID, req.LocalID, base, now); err != nil {
		if errors.Is(err, gitsync.ErrMoveCloning) {
			writeErr(w, http.StatusConflict, fmt.Errorf("the server is cloning %s for a home move right now; try again in a few minutes", key))
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("home move not recorded"))
		return
	}
	writeJSON(w, HomeMoveResponse{Key: key, CloneURL: url, BaseBranch: base})
}

func (s *Server) handleHomeClone(w http.ResponseWriter, r *http.Request, d Device) {
	if s.Repos == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("home move needs Forgejo on the server"))
		return
	}
	var req HomeCloneRequest
	if err := readJSON(r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	owner, name, adopt, ok := s.homeRepoKey(req.Key)
	if !ok {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("home clone: key must be %s/<repo name> or <adopted org>/<repo name>", s.Cfg.Server.ForgejoOwner))
		return
	}
	var keyDevice, bound string
	err := s.DB.QueryRow(`SELECT device, project_id FROM project_keys WHERE key = ? COLLATE NOCASE`, req.Key).Scan(&keyDevice, &bound)
	if err == nil && bound != "" && keyDevice == d.ID {
		// A repeated clone call (the first answer may have been lost): the
		// warnings are worth repeating.
		writeJSON(w, HomeCloneResponse{Key: req.Key, ProjectID: bound, Warnings: s.protectionWarnings(r.Context(), bound, owner, name)})
		return
	}
	var mover, base string
	if err := s.DB.QueryRow(`SELECT device, base_branch FROM home_moves WHERE key = ?`, req.Key).Scan(&mover, &base); err != nil || mover != d.ID {
		writeErr(w, http.StatusNotFound, fmt.Errorf("no home move of %s from this device", req.Key))
		return
	}
	url, _, err := s.homeURL(owner, name, adopt)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("forgejo: %s unavailable", req.Key))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gitsync.MoveCloneTimeout)
	defer cancel()
	// The move is marked as being cloned before anything is registered: it cannot be cancelled meanwhile
	// (a cancel mid-clone would leave a half-homed project).
	if ok, err := gitsync.MarkCloning(s.DB, req.Key, d.ID, true, s.now()); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("home move not recorded"))
		return
	} else if !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("no home move of %s from this device", req.Key))
		return
	}
	unmark := func() { _, _ = gitsync.MarkCloning(s.DB, req.Key, d.ID, false, s.now()) }
	// What project_home held before this clone: the undo below only takes back what this request created.
	before := s.homeRows()
	// The clone uses the base branch the move announced to the Mac, not a fresh lookup.
	var pid string
	if bc, ok := s.Repos.(BaseCloner); ok {
		pid, err = bc.CloneProjectBase(ctx, owner, name, url, base)
	} else {
		pid, err = s.Repos.CloneProject(ctx, owner, name, url)
	}
	if err != nil {
		unmark()
		s.log().Error("home move: clone", "repo", req.Key, "error", err)
		writeErr(w, http.StatusBadGateway, fmt.Errorf("server could not clone %s", req.Key))
		return
	}
	if err := s.bindHome(req.Key, pid, d.ID); err != nil {
		unmark()
		switch {
		case errors.Is(err, errMoveGone):
			// The pending move vanished while the server cloned (it is cancelled by other means than the
			// guarded path): the project must not stay half-homed, with no device key and every retry refused.
			s.undoHomeRegistration(pid, before)
			s.log().Warn("home move: the pending move is gone; registration undone", "repo", req.Key, "project", pid)
			writeErr(w, http.StatusConflict, fmt.Errorf("the pending move of %s was removed while the server cloned it; nothing is homed, run the move again", req.Key))
		case errors.Is(err, errHomedElsewhere):
			s.log().Warn("home move: refused rebind", "repo", req.Key, "project", pid, "error", err)
			writeErr(w, http.StatusConflict, err)
		default:
			writeErr(w, http.StatusInternalServerError, errors.New("home move not recorded"))
		}
		return
	}
	writeJSON(w, HomeCloneResponse{Key: req.Key, ProjectID: pid, Warnings: s.protectionWarnings(r.Context(), pid, owner, name)})
}

// homeOwner resolves the owner of a move request: "" or the create owner
// create a repo there; an owner of forgejo_adopt_owners (any case) adopts an
// existing one and is returned in the configured spelling. Anything else is
// refused: a request never names an arbitrary owner.
func (s *Server) homeOwner(req string) (owner string, adopt, ok bool) {
	if req == "" || strings.EqualFold(req, s.Cfg.Server.ForgejoOwner) {
		return s.Cfg.Server.ForgejoOwner, false, true
	}
	for _, o := range s.Cfg.Server.ForgejoAdoptOwners {
		if strings.EqualFold(req, o) {
			return o, true, true
		}
	}
	return "", false, false
}

// homeURL returns the SSH URL the Mac pushes to: a created repo of the
// create owner, or an existing one of an adopt owner (nothing is created).
// canon is Forgejo's own spelling of the name ("" = as requested).
func (s *Server) homeURL(owner, name string, adopt bool) (url, canon string, err error) {
	if adopt {
		return s.Repos.AdoptRepo(owner, name)
	}
	url, err = s.Repos.EnsureRepo(name)
	return url, "", err
}

// homeRepoKey splits a home move key <owner>/<name>; the owner must be the
// create owner or an adopt owner (exact spelling, as the key was issued) and
// the name a plain repo name.
func (s *Server) homeRepoKey(key string) (owner, name string, adopt, ok bool) {
	o, n, found := strings.Cut(key, "/")
	if !found || !repoNameRe.MatchString(n) || strings.HasSuffix(n, ".git") {
		return "", "", false, false
	}
	owner, adopt, ok = s.homeOwner(o)
	if !ok || owner != o {
		return "", "", false, false
	}
	return owner, n, adopt, true
}

func (s *Server) handleHomeInfo(w http.ResponseWriter, _ *http.Request, _ Device) {
	hosts := []string{}
	if s.ForgejoHosts != nil {
		hosts = append(hosts, s.ForgejoHosts()...)
	}
	adopt := append([]string{}, s.Cfg.Server.ForgejoAdoptOwners...)
	writeJSON(w, HomeInfo{Hosts: hosts, Owner: s.Cfg.Server.ForgejoOwner, AdoptOwners: adopt})
}

var (
	errHomedElsewhere = errors.New("project is already homed on the server under another key")
	// errMoveGone: the pending move to bind was removed meanwhile.
	errMoveGone = errors.New("the pending move is gone")
)

// homeRows is the set of projects that have a project_home row (taken before a clone registers one).
func (s *Server) homeRows() map[string]bool {
	rows, err := s.DB.Query(`SELECT project_id FROM project_home`)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// undoHomeRegistration takes a project the clone registered back out of the server when its move could not
// be bound, so the move can run again. It acts only on a project_home row this request created (before
// is what existed earlier; an unknown "before" undoes nothing) and on a project nobody has bound to a device
// key. The project stays held and becomes untracked: no longer synced, dispatched or counted as the repo's
// home, and it never runs agents even if something releases a hold.
func (s *Server) undoHomeRegistration(projectID string, before map[string]bool) {
	if before == nil || before[projectID] {
		s.log().Warn("home move: not undoing a registration this request did not create", "project", projectID)
		return
	}
	if _, err := s.DB.Exec(`UPDATE project_home SET home = 'local', forgejo_repo = NULL, clone_url = '', dispatch_hold = 1
		WHERE project_id = ? AND home = 'server' AND project_id NOT IN (SELECT project_id FROM project_keys WHERE project_id != '')`, projectID); err != nil {
		s.log().Error("home move: undo registration", "project", projectID, "error", err)
		return
	}
	if err := projects.SetTrack(s.DB, projectID, projects.TrackNew); err != nil {
		s.log().Error("home move: untrack after undo", "project", projectID, "error", err)
	}
}

// bindHome binds the pending move of key from device to projectID, unless
// that project is already server-homed under a different key.
func (s *Server) bindHome(key, projectID, device string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var cur string
	err = tx.QueryRow(`SELECT COALESCE(forgejo_repo, '') FROM project_home WHERE project_id = ? AND home = ?`, projectID, HomeServer).Scan(&cur)
	switch {
	case err == nil && cur != "" && !strings.EqualFold(cur, key):
		return fmt.Errorf("%w: %s is homed as %s", errHomedElsewhere, projectID, cur)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	var localID string
	if err := tx.QueryRow(`SELECT local_id FROM home_moves WHERE key = ? AND device = ?`, key, device).Scan(&localID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", errMoveGone, key)
		}
		return fmt.Errorf("pending move of %s: %w", key, err)
	}
	if _, err := tx.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET device = excluded.device, local_id = excluded.local_id, project_id = excluded.project_id`,
		key, device, localID, projectID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM home_moves WHERE key = ?`, key); err != nil {
		return err
	}
	if err := setHome(tx, projectID, HomeServer, key); err != nil {
		return err
	}
	return tx.Commit()
}

type deviceJSON struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Created  string  `json:"created"`
	LastSeen *string `json:"last_seen"`
	Revoked  bool    `json:"revoked"`
	// Online: seen within OnlineWindow (it pushes and polls every 15 s).
	Online bool `json:"online"`
}

func (s *Server) handleDevices(w http.ResponseWriter, _ *http.Request) {
	list, err := s.Devices()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("devices unavailable"))
		return
	}
	out := []deviceJSON{}
	for _, d := range list {
		j := deviceJSON{ID: d.ID, Name: d.Name, Created: d.Created.Format(time.RFC3339), Revoked: d.Revoked}
		if d.LastSeen != nil {
			j.Online = !d.Revoked && DeviceOnline(*d.LastSeen, s.now(), OnlineWindow)
			v := d.LastSeen.Format(time.RFC3339)
			j.LastSeen = &v
		}
		out = append(out, j)
	}
	writeJSON(w, map[string]any{"devices": out})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	who, ok := s.writer(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	err := s.Revoke(id)
	switch {
	case errors.Is(err, ErrUnknownDevice):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, errors.New("revoke failed"))
	default:
		s.audit(fmt.Sprintf("device %s (%s) revoked by %s", id, s.deviceName(id), who))
		writeJSON(w, map[string]bool{"ok": true})
	}
}

func readJSON(r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

var (
	stampMu   sync.Mutex
	lastStamp int64
)

// commandStamp is now in nanoseconds, strictly increasing within this
// process: the Mac applies commands in id order, so two commands queued
// for one click (a retry's move, then its run) must sort as queued.
func commandStamp(now time.Time) int64 {
	stampMu.Lock()
	defer stampMu.Unlock()
	n := now.UnixNano()
	if n <= lastStamp {
		n = lastStamp + 1
	}
	lastStamp = n
	return n
}
