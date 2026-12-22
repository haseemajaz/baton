// Package runner is `baton runner`, the server role's agent runner. It runs
// as user baton-runner (baton-runner.service) and executes the runs `baton
// serve` sends over a unix socket as user baton-agent: clone the project
// read-only into the agent home, run Claude or Codex there with a clean
// environment, kill everything the run started, run the gate in the same
// sandbox and bundle the run branch for Baton to import. The runner owns
// its cgroup subtree, which agents can neither write nor leave. Only
// Baton's uid may connect (SO_PEERCRED), so an agent cannot ask its own
// runner for work.
//
// Wire format: one JSON request line per connection, one JSON response. A
// run's connection stays open while it runs; when Baton hangs up the run is
// killed.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"baton/internal/dispatch"
	"baton/internal/engines"
	"baton/internal/runlog"
	"baton/internal/safego"
)

// Operations.
const (
	OpRun     = "run"
	OpAlive   = "alive"
	OpCancel  = "cancel"
	OpRelease = "release"
	OpLog     = "log"
)

// maxRequest bounds one request line (prompt, baselines).
const maxRequest = 16 << 20

// Request is one request line.
type Request struct {
	Op    string                  `json:"op"`
	Run   *dispatch.RemoteRequest `json:"run,omitempty"`
	RunID string                  `json:"run_id,omitempty"`
	// Offset is where OpLog reads on in the run's log (runlog.Tail = its end).
	Offset int64 `json:"offset,omitempty"`
}

// Response answers a Request. OK false means the request was refused or
// failed before a run (Error says why); a run that started always answers
// OK with its outcome in Result.
type Response struct {
	OK     bool                   `json:"ok"`
	Error  string                 `json:"error,omitempty"`
	Result *dispatch.RemoteResult `json:"result,omitempty"`
	Runs   []string               `json:"runs,omitempty"`
	// Features answers OpAlive: what this runner can do (see Features); absent from older runners.
	Features []string `json:"features,omitempty"`
	// Log answers OpLog.
	Log *runlog.Chunk `json:"log,omitempty"`
}

// Server is the runner.
type Server struct {
	// execHook replaces execute in tests (to make it panic).
	sweepHook func() // runs first in each clean-up sweep in tests (to make it panic)
	execHook  func(ctx context.Context, req dispatch.RemoteRequest, rc *RunCgroup) dispatch.RemoteResult
	// Socket is the unix socket path (mode 0660).
	Socket string
	// BatonUID is the only peer uid accepted.
	BatonUID int
	// BatonGID is the group Baton reads logs/ and out/ through (group
	// baton); checked at start with an agent user.
	BatonGID uint32
	// Home is the agent home: work/, logs/, out/ and the agents' own
	// .claude and .codex.
	Home string
	// ReposDir holds Baton's project repos; a run's repo must be below it.
	ReposDir string
	// ClaudeBin and CodexBin are the agent binaries ("" = claude, codex on Path).
	ClaudeBin, CodexBin string
	// GitConfig is the global git config of the runner's own git calls
	// (root's, not agent-writable; "" = none). Its directory is their HOME.
	GitConfig string
	// CodexAuth is the stored Codex login (the runner's own file). Each
	// Codex run gets a copy without its refresh token; the runner refreshes
	// it itself (codexLoginForRun) and never reads one back ("" = none).
	CodexAuth string
	// EngineBins overrides engine binaries (engine id -> path; [engines]).
	EngineBins map[string]string
	// Agy is how Antigravity runs (pseudo-terminal, idle and hard limits).
	Agy engines.AntigravityRunner
	// Retain is how long the logs and bundles of finished runs stay in
	// logs/ and out/ ([retention] agent_file_days); 0 keeps them.
	Retain time.Duration
	// Path is PATH for agents and the gate ("" = the runner's own PATH).
	Path string
	// Gate runs the gate in the clone when there is no Helper (tests); nil =
	// checkrun.RunInputs, full mode.
	Gate GateFunc
	// Agent is the user every process of a run runs as (required on the
	// VM; nil = the runner's own user, tests and other platforms).
	Agent *AgentUser
	// Helper is the argv of `baton runner helper` (required with Agent):
	// it touches the agent user's files as that user. nil = in process.
	Helper []string
	// Cgroups is the delegated cgroup subtree every run gets its own cgroup
	// in (required on the VM; nil = none, tests and other platforms).
	Cgroups *Cgroups
	Log     *slog.Logger

	mu   sync.Mutex
	runs map[string]context.CancelFunc
	// cleaning are the ids claimed for work that is no run (claim).
	cleaning map[string]bool
	// sweeping and sweepAgain: one cleanRunDirs at a time, run again when
	// asked meanwhile; cleanRetry is when a leftover dir is tried again.
	sweeping, sweepAgain bool
	cleanRetry           map[string]cleanRetry
	// authSem (capacity 1, made on first use) serialises reading,
	// refreshing and replacing the stored Codex login; waiting for it
	// respects the run's context (lockAuth).
	authSem chan struct{}
	wg      sync.WaitGroup
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Listen creates the socket (a stale socket file is replaced, anything else
// at the path is refused) with mode 0660.
func (s *Server) Listen() (*net.UnixListener, error) {
	if fi, err := os.Lstat(s.Socket); err == nil {
		if fi.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("runner: %s exists and is not a socket", s.Socket)
		}
		if err := os.Remove(s.Socket); err != nil {
			return nil, fmt.Errorf("runner: %w", err)
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.Socket, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chmod(s.Socket, 0o660); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("runner: %w", err)
	}
	return ln, nil
}

// Serve accepts connections until ctx ends, then cancels the running runs
// and waits for them.
func (s *Server) Serve(ctx context.Context, ln *net.UnixListener) error {
	s.mu.Lock()
	if s.runs == nil {
		s.runs = map[string]context.CancelFunc{}
	}
	s.mu.Unlock()
	if s.Cgroups != nil {
		if err := s.Cgroups.Setup(); err != nil {
			return err
		}
		s.sweep()
	}
	if s.Agent != nil {
		if err := s.selfCheck(ctx); err != nil {
			return err
		}
	}
	// Run dirs an earlier runner left (stopped mid-run, or a cleanup that
	// failed) go in the background; runs start meanwhile.
	s.cleanRunDirsAsync(ctx)
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	var err error
	for {
		var c *net.UnixConn
		c, err = ln.AcceptUnix()
		if err != nil {
			break
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			safego.Do("runner connection", func() { s.handle(ctx, c) })
		}()
	}
	s.wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (s *Server) handle(ctx context.Context, c *net.UnixConn) {
	defer func() { _ = c.Close() }()
	reply := func(r Response) {
		_ = c.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_ = json.NewEncoder(c).Encode(r)
	}
	uid, err := peerUID(c)
	if err != nil || uid != s.BatonUID {
		s.log().Warn("runner: connection refused", "peer_uid", uid, "err", err)
		reply(Response{Error: "peer not allowed"})
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(io.LimitReader(c, maxRequest))
	line, err := br.ReadBytes('\n')
	if err != nil {
		reply(Response{Error: "bad request: " + err.Error()})
		return
	}
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		reply(Response{Error: "bad request: " + err.Error()})
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	switch req.Op {
	case OpAlive:
		reply(Response{OK: true, Runs: s.alive(), Features: liveFeatures()})
	case OpCancel:
		if !validRunID(req.RunID) {
			reply(Response{Error: "bad run id"})
			return
		}
		s.mu.Lock()
		cancel, ok := s.runs[req.RunID]
		s.mu.Unlock()
		if ok {
			cancel()
		}
		reply(Response{OK: true})
	case OpRelease:
		if err := s.release(req.RunID); err != nil {
			reply(Response{Error: err.Error()})
			return
		}
		reply(Response{OK: true})
	case OpLog:
		// Read-only and bounded: the id names the run's directory below logs/, never a path.
		c, err := runlog.Read(filepath.Join(s.Home, "logs"), req.RunID, req.Offset, s.busy(req.RunID))
		if err != nil {
			reply(Response{Error: err.Error()})
			return
		}
		reply(Response{OK: true, Log: &c})
	case OpRun:
		if req.Run == nil {
			reply(Response{Error: "bad request: no run"})
			return
		}
		if err := s.validate(*req.Run); err != nil {
			reply(Response{Error: err.Error()})
			return
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		rc, err := s.register(req.Run.RunID, cancel)
		if err != nil {
			reply(Response{Error: err.Error()})
			return
		}
		// Baton hanging up (restart, cancel) ends the run.
		go safego.Do("runner hangup watcher", func() {
			_, _ = br.ReadByte()
			cancel()
		}, func(any) { cancel() })
		s.log().Info("runner: run started", "run", req.Run.RunID, "project", req.Run.Project, "tool", req.Run.Tool)
		res := s.executeRun(runCtx, *req.Run, rc)
		s.log().Info("runner: run ended", "run", req.Run.RunID, "error", res.Error, "bundle", res.Bundle != "")
		reply(Response{OK: true, Result: &res})
		s.cleanRunDirsAsync(ctx)
	default:
		reply(Response{Error: fmt.Sprintf("unknown op %q", req.Op)})
	}
}

// executeRun runs one run and always cleans up after it: the run's cgroup (and every process
// in it) is ended, the run is unregistered and stray processes are swept, even when execute
// panics. A panic is not swallowed here: it goes on to the connection's safego.Do, which
// reports it and closes the connection (Baton sees the hang-up as a failed run). Each step is
// its own defer, so one failing step cannot skip the next.
func (s *Server) executeRun(ctx context.Context, req dispatch.RemoteRequest, rc *RunCgroup) dispatch.RemoteResult {
	defer s.sweep()
	defer s.unregister(req.RunID)
	defer s.endCgroup(rc)
	run := s.execute
	if s.execHook != nil {
		run = s.execHook
	}
	res := run(ctx, req, rc)
	s.noteOOM(rc, &res) // reads memory.events: before the cgroup goes
	return res
}

// noteOOM says in a failed run's error when the kernel's OOM killer ended
// its processes, and logs it for a run that went on.
func (s *Server) noteOOM(rc *RunCgroup, res *dispatch.RemoteResult) {
	n := rc.OOMKills()
	if n == 0 {
		return
	}
	limit := s.Cgroups.MemoryMax >> 20
	s.log().Warn("runner: a run hit its memory limit", "limit_mb", limit, "oom_kills", n)
	if res.Error != "" {
		res.Error += fmt.Sprintf(" (the run hit its memory limit of %d MB: %d process(es) killed by the kernel)", limit, n)
	}
}

// probeRun is the run id of the start-up probe's cgroup.
const probeRun = "r-0-0"

// selfCheck runs the helper's probe as the agent user in a cgroup of its
// own and refuses to serve unless that user has exactly its own uid and
// gid, no supplementary group, no capability and no_new_privs set, and
// cannot write the runner's cgroups; and unless work/, logs/ and out/ are
// shared as bootstrap.sh makes them.
func (s *Server) selfCheck(ctx context.Context) error {
	if s.Cgroups == nil || len(s.Helper) == 0 {
		return errors.New("runner: an agent user needs the cgroup subtree and the helper")
	}
	if err := s.checkHomeDirs(); err != nil {
		return err
	}
	s.mu.Lock()
	rc, err := s.Cgroups.Create(probeRun)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	defer s.endCgroup(rc)
	var out bytes.Buffer
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.agentStep(pctx, s.runPrep(rc), opProbe, s.Cgroups.Root, nil, &capWriter{w: &out, max: 4096}); err != nil {
		return fmt.Errorf("runner: self-check as %s failed: %w", s.Agent.Name, err)
	}
	var got probeResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		return fmt.Errorf("runner: self-check: %w", err)
	}
	if err := checkProbe(got, *s.Agent); err != nil {
		return fmt.Errorf("runner: self-check: %w", err)
	}
	s.log().Info("runner: self-check passed", "agent", s.Agent.Name, "uid", got.UID)
	return nil
}

// checkHomeDirs checks the dirs of the agent home as bootstrap.sh makes
// them, all the runner's own and setgid: work/ (group of the agent user,
// which fills the run dirs the runner makes there), logs/ and out/ (group
// baton, 2750: only Baton reads logs and bundles).
func (s *Server) checkHomeDirs() error {
	for _, d := range []struct {
		name string
		gid  uint32
		perm os.FileMode
	}{
		{"work", s.Agent.GID, 0},
		{"logs", s.BatonGID, 0o750},
		{"out", s.BatonGID, 0o750},
	} {
		if err := checkSharedDir(filepath.Join(s.Home, d.name), d.gid, d.perm); err != nil {
			return fmt.Errorf("runner: %w (deploy/bootstrap.sh makes it)", err)
		}
	}
	return nil
}

// checkProbe compares what the probe saw with the agent user.
func checkProbe(got probeResult, a AgentUser) error {
	if got.UID != int(a.UID) || got.GID != int(a.GID) {
		return fmt.Errorf("the probe ran as uid %d gid %d, want %s (%d, %d)", got.UID, got.GID, a.Name, a.UID, a.GID)
	}
	if len(got.Groups) > 1 || (len(got.Groups) == 1 && got.Groups[0] != int(a.GID)) {
		return fmt.Errorf("the probe has supplementary groups %v", got.Groups)
	}
	return nil
}

func (s *Server) alive() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.runs))
	for id := range s.runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// register records a run and makes its cgroup (under the lock, so a sweep
// never takes a new run's cgroup for a stray one).
func (s *Server) register(id string, cancel context.CancelFunc) (*RunCgroup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[id]; ok || s.cleaning[id] {
		return nil, fmt.Errorf("run %s is already running", id)
	}
	var rc *RunCgroup
	if s.Cgroups != nil {
		var err error
		if rc, err = s.Cgroups.Create(id); err != nil {
			return nil, err
		}
	}
	s.runs[id] = cancel
	return rc, nil
}

// endCgroup kills what is left in a run's cgroup and removes it.
func (s *Server) endCgroup(rc *RunCgroup) {
	if rc == nil {
		return
	}
	_ = rc.Close()
	_ = s.Cgroups.Kill(rc.Dir)
	if err := s.Cgroups.Remove(rc.Dir); err != nil {
		s.log().Warn("runner: run cgroup", "err", err) // the next sweep tries again
	}
}

// sweep kills processes an agent moved out of its run's cgroup (Cgroups.Sweep).
func (s *Server) sweep() {
	if s.Cgroups == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	active := make(map[string]bool, len(s.runs)+len(s.cleaning))
	for id := range s.runs {
		active[id] = true
	}
	for id := range s.cleaning {
		active[id] = true
	}
	s.Cgroups.Sweep(active)
}

// Backoff of a leftover run dir that could not be removed: 1 min after the
// first failure, doubling up to 1 h.
const (
	cleanBackoffBase = time.Minute
	cleanBackoffMax  = time.Hour
)

// cleanRetry is when a leftover run dir is tried again.
type cleanRetry struct {
	fails int
	next  time.Time
}

// cleanRunDirsAsync runs cleanRunDirs in the background, at start and after
// every run, so a stuck dir never delays an answer. One sweep at a time; a
// request while one runs makes it run once more.
func (s *Server) cleanRunDirsAsync(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sweeping {
		s.sweepAgain = true
		return
	}
	s.sweeping = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			// A panic in a sweep must not leave "sweeping" set: no sweep would ever run again.
			safego.Do("runner sweep", func() {
				if s.sweepHook != nil {
					s.sweepHook()
				}
				s.cleanRunDirs(ctx)
				s.pruneOldFiles(ctx, time.Now())
			})
			s.mu.Lock()
			again := s.sweepAgain && ctx.Err() == nil
			s.sweepAgain = false
			if !again {
				s.sweeping = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
		}
	}()
}

// cleanRunDirs removes the dirs in work/ that no run owns: left by a run
// whose cleanup failed or by a runner that stopped mid-run (they hold a
// clone and maybe a copy of the Codex login). What is in a dir is the agent
// user's, so the helper removes it as that user in a cgroup of the dir's
// run id, then the runner removes the dir (removeRunDir logs what stays).
// A dir that stays is tried again after a backoff (cleanBackoffBase,
// doubling up to cleanBackoffMax), so a stuck dir does not cost a helper
// timeout after every run. Anything in work/ that is not a run dir is
// logged and left alone.
func (s *Server) cleanRunDirs(ctx context.Context) {
	work := filepath.Join(s.Home, "work")
	ents, err := os.ReadDir(work)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.log().Warn("runner: list run dirs", "dir", work, "err", err)
		}
		return
	}
	s.pruneRetries(ents)
	for _, e := range ents {
		if ctx.Err() != nil {
			return
		}
		if !s.dueForCleanup(e.Name(), time.Now()) {
			continue
		}
		dir := filepath.Join(work, e.Name())
		if !validRunID(e.Name()) || !e.IsDir() {
			s.log().Warn("runner: not a run dir, left alone", "path", dir)
			continue
		}
		rc, ok, err := s.claim(e.Name())
		if err != nil {
			s.log().Error("runner: run dir left behind", "dir", dir, "err", err)
			continue
		}
		if !ok {
			continue // a run owns it
		}
		s.log().Warn("runner: removing a run dir left behind", "dir", dir)
		err = s.removeRunDir(ctx, s.runPrep(rc), dir)
		s.unclaim(e.Name(), rc)
		s.noteCleanup(e.Name(), err, time.Now())
	}
}

// dueForCleanup reports whether the leftover dir of id may be tried now.
func (s *Server) dueForCleanup(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.cleanRetry[id]
	return !ok || !now.Before(r.next)
}

// noteCleanup records how removing the leftover dir of id went.
func (s *Server) noteCleanup(id string, err error, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.cleanRetry, id)
		return
	}
	if s.cleanRetry == nil {
		s.cleanRetry = map[string]cleanRetry{}
	}
	r := s.cleanRetry[id]
	r.fails++
	wait := cleanBackoffMax
	if r.fails <= 6 { // 1, 2, 4, 8, 16, 32 min, then the cap
		wait = min(cleanBackoffBase<<(r.fails-1), cleanBackoffMax)
	}
	r.next = now.Add(wait)
	s.cleanRetry[id] = r
}

// pruneRetries forgets the backoff of dirs that are gone.
func (s *Server) pruneRetries(ents []os.DirEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.cleanRetry {
		if !slices.ContainsFunc(ents, func(e os.DirEntry) bool { return e.Name() == id }) {
			delete(s.cleanRetry, id)
		}
	}
}

// claim reserves run id for work that is no run (a leftover run dir's
// removal, the Codex login refresh) and makes its cgroup, unless a run or
// another claim holds the id (ok false). Under the lock, so a run never
// starts with that id meanwhile and a sweep keeps the cgroup.
func (s *Server) claim(id string) (rc *RunCgroup, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.runs[id]; running || s.cleaning[id] {
		return nil, false, nil
	}
	if s.Cgroups != nil {
		if rc, err = s.Cgroups.Create(id); err != nil {
			return nil, false, err
		}
	}
	if s.cleaning == nil {
		s.cleaning = map[string]bool{}
	}
	s.cleaning[id] = true
	return rc, true, nil
}

// unclaim ends a claim: kills what is left in its cgroup and frees the id.
func (s *Server) unclaim(id string, rc *RunCgroup) {
	s.endCgroup(rc)
	s.mu.Lock()
	delete(s.cleaning, id)
	s.mu.Unlock()
}

func (s *Server) unregister(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, id)
}

// Client talks to the runner; it implements dispatch.Remote.
type Client struct {
	Socket string
}

var (
	_ dispatch.Remote    = (*Client)(nil)
	_ dispatch.LogRemote = (*Client)(nil)
)

func (c *Client) call(ctx context.Context, req Request) (Response, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return Response{}, fmt.Errorf("runner %s: %w", c.Socket, err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// A refused peer gets its answer before the runner reads the request,
	// so a failed write still reads the reply.
	werr := json.NewEncoder(conn).Encode(req)
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		if werr != nil {
			err = werr
		}
		return Response{}, errors.Join(ctx.Err(), fmt.Errorf("runner: %w", err))
	}
	if !resp.OK {
		return resp, fmt.Errorf("runner: %s", resp.Error)
	}
	return resp, nil
}

// Run implements dispatch.Remote; cancelling ctx kills the run.
func (c *Client) Run(ctx context.Context, req dispatch.RemoteRequest) (dispatch.RemoteResult, error) {
	resp, err := c.call(ctx, Request{Op: OpRun, Run: &req})
	if err != nil {
		return dispatch.RemoteResult{}, err
	}
	if resp.Result == nil {
		return dispatch.RemoteResult{}, errors.New("runner: no result")
	}
	return *resp.Result, nil
}

// Alive implements dispatch.Remote.
func (c *Client) Alive(ctx context.Context) ([]string, error) {
	resp, err := c.call(ctx, Request{Op: OpAlive})
	return slices.Clone(resp.Runs), err
}

// Features implements dispatch.FeatureRemote: what the runner says it can do. A runner from before
// the list answers none.
func (c *Client) Features(ctx context.Context) ([]string, error) {
	resp, err := c.call(ctx, Request{Op: OpAlive})
	return slices.Clone(resp.Features), err
}

// Cancel implements dispatch.Remote.
func (c *Client) Cancel(ctx context.Context, runID string) error {
	_, err := c.call(ctx, Request{Op: OpCancel, RunID: runID})
	return err
}

// Release implements dispatch.Remote.
func (c *Client) Release(ctx context.Context, runID string) error {
	_, err := c.call(ctx, Request{Op: OpRelease, RunID: runID})
	return err
}

// RunLog implements dispatch.LogRemote.
func (c *Client) RunLog(ctx context.Context, runID string, offset int64) (runlog.Chunk, error) {
	resp, err := c.call(ctx, Request{Op: OpLog, RunID: runID, Offset: offset})
	if err != nil {
		return runlog.Chunk{}, err
	}
	if resp.Log == nil {
		return runlog.Chunk{}, errors.New("runner: no log in the answer")
	}
	return *resp.Log, nil
}
