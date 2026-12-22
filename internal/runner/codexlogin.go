package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The Codex login (ChatGPT) and how the runner keeps it fresh.
//
// Codex (0.145) refreshes a ChatGPT login itself when the access token's
// JWT exp is at most 5 minutes away, or, for an access token without exp,
// when last_refresh is more than 8 days old; refresh tokens are single-use.
// A run never refreshes: it gets a copy without the refresh token, and the
// runner never reads a login back from a run. Before a Codex run whose
// access token would expire before the run can end, the runner refreshes
// the stored login itself, as baton-runner, outside any run: `codex
// app-server` with a private CODEX_HOME holding a copy, asked for
// account/read with refreshToken (no thread, no agent, no repository).
const (
	// codexRefreshInterval is Codex's TOKEN_REFRESH_INTERVAL (days) for an
	// access token without exp.
	codexRefreshInterval = 8 * 24 * time.Hour
	// codexMinMargin is the least time an access token must stay valid when
	// a run starts; a run's timeout plus codexRunSlack counts when longer.
	codexMinMargin = time.Hour
	codexRunSlack  = 30 * time.Minute
	// refreshRun is the run id of the refresh's own cgroup.
	refreshRun = "r-0-1"
)

// codexRefreshTimeout bounds one refresh, however Codex behaves (a var
// for tests).
var codexRefreshTimeout = 2 * time.Minute

// Kinds of Codex login.
const (
	codexAPIKey  = "api key"
	codexChatGPT = "chatgpt"
)

// codexLogin is what the runner reads of a Codex login (auth.json).
type codexLogin struct {
	APIKey      *string `json:"OPENAI_API_KEY"`
	LastRefresh string  `json:"last_refresh"`
	Tokens      *struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

// parseCodexLogin parses b as a Codex login: a JSON object of at most
// 64 KiB with an OPENAI_API_KEY string (kind api key) or a "tokens" object
// holding a refresh_token (kind chatgpt).
func parseCodexLogin(b []byte) (codexLogin, string, error) {
	var l codexLogin
	if len(b) > maxCodexAuth {
		return l, "", errors.New("larger than 64 KiB")
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return l, "", fmt.Errorf("not a JSON object: %w", err)
	}
	switch {
	case l.APIKey != nil && *l.APIKey != "":
		return l, codexAPIKey, nil
	case l.Tokens != nil && l.Tokens.RefreshToken != "":
		return l, codexChatGPT, nil
	}
	return l, "", errors.New("neither tokens.refresh_token nor OPENAI_API_KEY")
}

// codexLoginForRun returns the login a Codex run gets: the stored login,
// first refreshed by the runner when its access token would expire before
// the run can end, with the refresh token emptied, so an agent can neither
// rotate the stored login's refresh token nor keep a lasting credential.
// A login whose access token has expired and could not be refreshed fails
// the run with what to do.
func (s *Server) codexLoginForRun(ctx context.Context, runTimeout time.Duration) ([]byte, error) {
	if err := s.lockAuth(ctx); err != nil {
		return nil, fmt.Errorf("codex login: %w", err)
	}
	defer s.unlockAuth()
	stored, err := readCodexAuth(s.CodexAuth)
	if err != nil {
		return nil, err
	}
	login, kind, err := parseCodexLogin(stored)
	if err != nil {
		return nil, fmt.Errorf("codex login %s is not a Codex login (%w); log in for the runner (deploy/README.md, step 7)", s.CodexAuth, err)
	}
	margin := max(codexMinMargin, runTimeout+codexRunSlack)
	now := time.Now()
	if kind == codexChatGPT && needsRefresh(login, now, margin) {
		refreshed, after, rerr := s.refreshCodexLogin(ctx, stored, login)
		switch {
		case rerr == nil:
			stored = refreshed
			if exp, ok := jwtExpiry(after.Tokens.AccessToken); ok && !exp.After(now.Add(margin)) {
				s.log().Warn("runner: the refreshed codex access token may expire during the run", "valid_until", exp)
			}
		case accessExpired(login, now):
			return nil, fmt.Errorf("the Codex login's access token has expired and the runner could not refresh it (%v); "+
				"if this persists, log in again for the runner (deploy/README.md, step 7)", rerr)
		default:
			s.log().Warn("runner: could not refresh the codex login; the run uses the current access token", "err", rerr)
		}
	}
	return runCopy(stored)
}

// lockAuth takes the login lock, or gives up when ctx ends first (a run
// cancelled while another refreshes does not wait for it).
func (s *Server) lockAuth(ctx context.Context) error {
	s.mu.Lock()
	if s.authSem == nil {
		s.authSem = make(chan struct{}, 1)
	}
	sem := s.authSem
	s.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) unlockAuth() { <-s.authSem }

// needsRefresh reports whether a ChatGPT login must be refreshed before a
// run that may last margin: its access token expires within margin, or,
// without exp, it was last refreshed longer ago than Codex allows.
func needsRefresh(l codexLogin, now time.Time, margin time.Duration) bool {
	if l.Tokens == nil {
		return false
	}
	if exp, ok := jwtExpiry(l.Tokens.AccessToken); ok {
		return !exp.After(now.Add(margin))
	}
	last, err := time.Parse(time.RFC3339Nano, l.LastRefresh)
	if err != nil {
		return false // Codex does not refresh such a login either
	}
	return last.Before(now.Add(-codexRefreshInterval))
}

// accessExpired reports whether the access token's exp has passed.
func accessExpired(l codexLogin, now time.Time) bool {
	if l.Tokens == nil {
		return false
	}
	exp, ok := jwtExpiry(l.Tokens.AccessToken)
	return ok && !exp.After(now)
}

// jwtExpiry returns the exp claim of a JWT, decoded WITHOUT checking the
// signature: only for the runner's own stored login, to decide when to
// refresh it. Nothing may rely on it for anything else.
func jwtExpiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	var c struct {
		Exp *int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &c) != nil || c.Exp == nil {
		return time.Time{}, false
	}
	return time.Unix(*c.Exp, 0), true
}

// runCopy is the login a run gets: the stored one with tokens.refresh_token
// emptied (every other field kept). An API key login has no refresh token
// and goes as it is.
func runCopy(stored []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stored, &top); err != nil {
		return nil, fmt.Errorf("codex login: %w", err)
	}
	raw, ok := top["tokens"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return stored, nil
	}
	var tokens map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return nil, fmt.Errorf("codex login tokens: %w", err)
	}
	tokens["refresh_token"] = json.RawMessage(`""`)
	b, err := json.Marshal(tokens)
	if err != nil {
		return nil, err
	}
	top["tokens"] = b
	return json.Marshal(top)
}

// refreshCodexLogin refreshes the stored ChatGPT login (stored and its
// parse before, read by the caller under the login lock) with Codex
// itself: `codex app-server` as the runner's user, in a cgroup and process
// group of its own, with HOME and CODEX_HOME a private temp dir next to the
// stored login holding a copy, asked for account/read with refreshToken.
// It runs to its own timeout even when the run is cancelled (refresh
// tokens are single-use: new ones Codex wrote must not be lost), and the
// private copy is read back once Codex is gone, whatever its answer was.
// A ChatGPT login of the same account with a new access token or
// last_refresh replaces the stored login atomically.
func (s *Server) refreshCodexLogin(ctx context.Context, stored []byte, before codexLogin) ([]byte, codexLogin, error) {
	fail := func(err error) ([]byte, codexLogin, error) { return nil, codexLogin{}, err }
	dir, err := os.MkdirTemp(filepath.Dir(s.CodexAuth), ".codex-refresh-")
	if err != nil {
		return fail(fmt.Errorf("codex refresh: %w", err))
	}
	defer func() { _ = removeTree(dir) }()
	if err := writeNew(filepath.Join(dir, "config.toml"), []byte("cli_auth_credentials_store = \"file\"\n"), 0o600); err != nil {
		return fail(fmt.Errorf("codex refresh: %w", err))
	}
	auth := filepath.Join(dir, "auth.json")
	if err := writeNew(auth, stored, 0o600); err != nil {
		return fail(fmt.Errorf("codex refresh: %w", err))
	}
	rc, ok, err := s.claim(refreshRun)
	if err != nil {
		return fail(fmt.Errorf("codex refresh: %w", err))
	}
	if !ok {
		return fail(errors.New("codex refresh: another refresh is running"))
	}
	defer s.unclaim(refreshRun, rc)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancel()
	rerr := s.runCodexRefresh(rctx, dir, rc)
	got, after, cerr := refreshedLogin(auth, before)
	if cerr != nil {
		if rerr != nil {
			cerr = fmt.Errorf("%w (%w)", cerr, rerr)
		}
		return fail(cerr)
	}
	if err := replaceFile(s.CodexAuth, got, 0o600); err != nil {
		return fail(fmt.Errorf("codex refresh: store: %w", err))
	}
	if rerr != nil {
		s.log().Warn("runner: codex app-server failed, but had refreshed the login; it is stored", "err", rerr)
	}
	s.log().Info("runner: refreshed the codex login")
	return got, after, nil
}

// refreshedLogin reads the private copy after a refresh: it must be a
// ChatGPT login of the same account as before with a new access token or
// last_refresh.
func refreshedLogin(auth string, before codexLogin) ([]byte, codexLogin, error) {
	got, err := readCodexAuth(auth)
	if err != nil {
		return nil, codexLogin{}, fmt.Errorf("codex refresh: %w", err)
	}
	after, kind, err := parseCodexLogin(got)
	switch {
	case err != nil:
		return nil, codexLogin{}, fmt.Errorf("codex refresh: %w", err)
	case kind != codexChatGPT:
		return nil, codexLogin{}, errors.New("codex refresh: the login is no longer a ChatGPT login")
	case after.Tokens.AccountID != before.Tokens.AccountID:
		return nil, codexLogin{}, errors.New("codex refresh: the login names another account")
	case after.Tokens.AccessToken == before.Tokens.AccessToken && after.LastRefresh == before.LastRefresh:
		return nil, codexLogin{}, errors.New("codex refresh: Codex did not refresh the login (refused, or OpenAI unreachable)")
	}
	return got, after, nil
}

// codexRefreshRequests are the JSONL requests to `codex app-server`.
const codexRefreshRequests = `{"method":"initialize","id":0,"params":{"clientInfo":{"name":"baton-runner","version":"1"}}}
{"method":"initialized"}
{"method":"account/read","id":1,"params":{"refreshToken":true}}
`

// runCodexRefresh runs `codex app-server` in dir until its answer to
// account/read, then closes stdin, which ends the server. ctx bounds all of
// it: Codex may be a shim (npm's node wrapper) whose child keeps stdout
// open, so cancelling kills the process group and the refresh cgroup,
// stdin is closed, and every read of stdout has ctx's deadline. Whatever
// is left when it returns is killed.
func (s *Server) runCodexRefresh(ctx context.Context, dir string, rc *RunCgroup) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return errors.New("codex refresh: no deadline")
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("codex refresh: %w", err)
	}
	defer func() { _ = stdinW.Close() }()
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		return fmt.Errorf("codex refresh: %w", err)
	}
	defer func() { _ = stdoutR.Close() }()
	cmd := exec.CommandContext(ctx, binOr(s.CodexBin, "codex"), "app-server")
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + s.path(), "HOME=" + dir, "CODEX_HOME=" + dir}, localeEnv()...)
	cmd.Stdin, cmd.Stdout = stdinR, stdoutW
	stderr := &capWriter{max: maxHelperErr, w: &bytes.Buffer{}, quiet: true}
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	rc.Prepare(cmd) // as baton-runner (no agent credential), in its own cgroup
	killAll := func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if rc != nil && s.Cgroups != nil {
			return s.Cgroups.Kill(rc.Dir)
		}
		return nil
	}
	cmd.Cancel = killAll
	err = cmd.Start()
	_ = stdinR.Close()
	_ = stdoutW.Close()
	if err != nil {
		return fmt.Errorf("codex refresh: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = stdinW.Close() })
	defer stop()
	_ = stdoutR.SetReadDeadline(deadline)
	_, werr := io.WriteString(stdinW, codexRefreshRequests)
	rerr := awaitResponse(stdoutR, "1")
	_ = stdinW.Close()
	_, _ = io.Copy(io.Discard, stdoutR) // until Codex ends or the deadline
	waitErr := cmd.Wait()
	_ = killAll()
	if err := errors.Join(werr, rerr); err != nil {
		return fmt.Errorf("codex refresh: %w: %s", err, oneLine(stderr.w.(*bytes.Buffer).String()))
	}
	if waitErr != nil {
		s.log().Warn("runner: codex app-server after the refresh", "err", waitErr)
	}
	return nil
}

// awaitResponse reads JSONL from r until the response with id; an error
// response (to it or to initialize) fails.
func awaitResponse(r io.Reader, id string) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var m struct {
			ID    json.RawMessage `json:"id"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || len(m.ID) == 0 {
			continue // a notification or noise
		}
		if m.Error != nil {
			return fmt.Errorf("codex app-server: %s", m.Error.Message)
		}
		if string(m.ID) == id {
			return nil
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("codex app-server ended without an answer")
}

// localeEnv is the runner's locale variables.
func localeEnv() []string {
	var env []string
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}
