package engines

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// LoginFile is an interactive login an engine keeps in a file below HOME
// on the Mac, where the engine uses its own file. On the VM only the Codex
// login exists (the runner's, see internal/runner): a Google login is not
// handed to runs there, since a run could keep or replace a refresh token;
// Gemini runs with its API key instead. Antigravity is not here: it keeps
// its login in the OS keyring.
type LoginFile struct {
	// Name is the connector name.
	Name   string
	Engine string
	// HomePath is the file below HOME, slash-separated.
	HomePath string
}

// Logins are the file logins Baton handles. Paths: Codex as before; Gemini
// CLI's cached Login with Google is ~/.gemini/oauth_creds.json (gemini-cli
// packages/core/src/config/storage.ts, OAUTH_FILE).
var Logins = []LoginFile{
	{Name: "codex", Engine: Codex, HomePath: ".codex/auth.json"},
	{Name: "google-login", Engine: Gemini, HomePath: ".gemini/oauth_creds.json"},
}

// LoginOf returns the file login of a connector name.
func LoginOf(name string) (LoginFile, bool) {
	for _, l := range Logins {
		if l.Name == name {
			return l, true
		}
	}
	return LoginFile{}, false
}

// LoginFor returns the file login an engine's run uses ("" engine = none).
func LoginFor(engine string) (LoginFile, bool) {
	for _, l := range Logins {
		if l.Engine == engine {
			return l, true
		}
	}
	return LoginFile{}, false
}

// AgySettingsPath is Antigravity CLI's settings file below HOME; the runner
// writes {"modelProvider":"gemini"} there for the API key mode
// (antigravity.google/docs/cli/install).
const AgySettingsPath = ".gemini/antigravity-cli/settings.json"

// Creds answers which credentials and logins are present (never their
// values).
type Creds interface {
	// Has reports a stored credential (gemini-api-key, ...).
	Has(credential string) bool
	// Login reports an interactive login (codex, google-login, antigravity).
	Login(name string) bool
}

// Ready reports whether a run of engine/profile/model has what it needs:
// "" when it has, else why not. ownLogin is true where an engine may use a
// login of its own (Mac); in the server role the Claude token, the runner's
// logins and API keys are needed.
func Ready(engine, profile, model string, c Creds, ownLogin bool) string {
	if !Known(engine) {
		return "unknown engine " + engine
	}
	if profile != "" {
		p, ok := GetProfile(profile)
		if !ok || p.Engine != engine {
			return fmt.Sprintf("profile %s does not run on %s", profile, engine)
		}
		if cred := CredentialOf(p.Connector); !c.Has(cred) {
			return "no " + cred + " (baton connector set " + p.Connector + ")"
		}
		return ""
	}
	switch engine {
	case Claude:
		if ownLogin || c.Has(CredentialOf("claude")) {
			return ""
		}
		return "no claude-token (baton connector set claude)"
	case Codex:
		if ownLogin || c.Login("codex") {
			return ""
		}
		return "no Codex login for the runner"
	case Gemini:
		if c.Has(CredentialOf("gemini")) || (ownLogin && c.Login("google-login")) {
			return ""
		}
		if !ownLogin {
			return "no gemini-api-key (on the VM Gemini runs with its API key)"
		}
		return "no gemini-api-key and no Google login"
	case Antigravity:
		if ownLogin {
			if c.Login("antigravity") {
				return ""
			}
			return "not logged in (agy login)"
		}
		if c.Has(CredentialOf("gemini")) {
			return ""
		}
		return "no gemini-api-key (the VM runs Antigravity in its Gemini API key mode)"
	case OpenCode:
		needs, err := Needs(engine, "", model, c.Has, ownLogin)
		if err != nil {
			return err.Error()
		}
		for _, n := range needs {
			if n.Credential != "" && !c.Has(n.Credential) {
				return "no " + n.Credential + " (baton connector set " + connectorOf(n.Credential) + ")"
			}
		}
	}
	return ""
}

// Probe is an engine's installation as found on this machine.
type Probe struct {
	Installed bool   `json:"installed"`
	Path      string `json:"path"`
	Version   string `json:"version"`
	Error     string `json:"error,omitempty"`
}

// Exec runs a command and returns its combined output.
type Exec func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// bareExec runs a command with only PATH and a throwaway HOME and working
// directory: a probed binary sees none of Baton's variables (no key, no
// CREDENTIALS_DIRECTORY) and no config of Baton's user.
func bareExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "baton-probe-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "NO_COLOR=1"}
	return cmd.CombinedOutput()
}

// ProbeEngine finds an engine's binary (lookPath nil = exec.LookPath) and
// asks its version (run nil = bareExec), bounded to 15 s. It never starts
// an agent and never hands it a credential.
func ProbeEngine(ctx context.Context, in Info, bin string, lookPath func(string) (string, error), run Exec) Probe {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if run == nil {
		run = bareExec
	}
	if bin == "" {
		bin = in.Bin
	}
	path, err := lookPath(bin)
	if err != nil {
		return Probe{Error: bin + " not found on PATH"}
	}
	p := Probe{Installed: true, Path: path}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := run(ctx, path, in.VersionArgs...)
	if err != nil {
		p.Error = "version probe failed: " + firstLine(string(out), err)
		return p
	}
	p.Version = firstLine(string(out), nil)
	return p
}

// AgyLoggedIn asks `agy login --status` (exit 0 = signed in), bounded to
// 15 s; it sends nothing anywhere Antigravity would not.
func AgyLoggedIn(ctx context.Context, bin string, run Exec) bool {
	if run == nil {
		run = defaultExec
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err := run(ctx, binOr(bin, "agy"), "login", "--status")
	return err == nil
}

func firstLine(s string, err error) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" && err != nil {
		s = err.Error()
	}
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
