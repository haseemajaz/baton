package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"baton/internal/checkrun"
	"baton/internal/dispatch"
	"baton/internal/gate"
)

// Helper ops: the steps that touch what an agent wrote. The runner (user
// baton-runner) can neither read nor remove the files of the agent user, so
// it starts `baton runner helper <op> <dir>` as the agent user in the run's
// cgroup; without a helper (tests, other platforms) the same code runs in
// the runner's own process. What comes back is checked by the runner.
const (
	opSetup  = "setup"  // stdin: the Codex login ("" = none); makes home/ and tmp/
	opGate   = "gate"   // stdin: gateInput as JSON; stdout: []gate.Result as JSON
	opExport = "export" // stdout: a tar of the session logs and Codex's summary
	opClean  = "clean"  // removes everything in the run dir
	opProbe  = "probe"  // dir = the cgroup subtree: the start-up check of the agent user
	// opGateTool: stdin gateInput as JSON; writes the agent's own gate command (dispatch.GateTool,
	// T-70 b) and its inputs into the run dir.
	opGateTool = "gatetool"
	// opAgy (engines.go): Antigravity's settings file in the fresh HOME.
)

// Limits of what crosses between helper and runner.
const (
	maxCodexAuth = 64 << 10
	maxSummary   = 1 << 20
	maxGateIn    = 16 << 20
	maxGateOut   = 64 << 20
	// maxExport bounds what one run's export puts into logs/ (session logs,
	// summary and login together); a file that no longer fits is left out.
	maxExport    = 64 << 20
	maxHelperErr = 16 << 10
	// helperTimeout bounds the export and clean steps.
	helperTimeout = 5 * time.Minute
)

// exportSummary is the name in the export tar besides claude/... and
// codex/... (session logs).
const exportSummary = "summary.md"

// GateFunc runs the gate in a clone.
type GateFunc func(ctx context.Context, root string, in checkrun.Inputs, env []string) []gate.Result

type gateInput struct {
	Inputs checkrun.Inputs `json:"inputs"`
	Env    []string        `json:"env"`
}

// HelperMain is `baton runner helper <op> <dir>`; it returns the exit code.
// It runs as the agent user and can do nothing that user cannot.
func HelperMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		_, _ = fmt.Fprintln(stderr, "usage: baton runner helper setup|gate|gatetool|export|clean|probe|agy|claude DIR")
		return 2
	}
	if err := helperOp(context.Background(), args[0], args[1], stdin, stdout, nil); err != nil {
		_, _ = fmt.Fprintf(stderr, "baton runner helper %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

func helperOp(ctx context.Context, op, dir string, in io.Reader, out io.Writer, gateFn GateFunc) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return fmt.Errorf("bad dir %q", dir)
	}
	if op == opProbe {
		return probe(dir, out)
	}
	if !validRunID(filepath.Base(dir)) {
		return fmt.Errorf("%s is not a run dir", dir)
	}
	if in == nil {
		in = strings.NewReader("")
	}
	switch op {
	case opSetup:
		return setupRun(dir, in)
	case opGate:
		return gateRun(ctx, dir, in, out, gateFn)
	case opGateTool:
		return gateToolRun(dir, in)
	case opExport:
		return exportRun(dir, out)
	case opClean:
		return cleanRun(dir)
	case opAgy:
		return agyRun(dir)
	case opClaude:
		return claudeHome(dir)
	}
	return fmt.Errorf("unknown op %q", op)
}

// setupRun makes the run's HOME and temp dir (0700) and puts the Codex
// login it reads from in (none when empty) into HOME/.codex/auth.json.
func setupRun(dir string, in io.Reader) error {
	auth, err := io.ReadAll(io.LimitReader(in, maxCodexAuth+1))
	if err != nil {
		return err
	}
	if len(auth) > maxCodexAuth {
		return errors.New("codex login too large")
	}
	home := filepath.Join(dir, "home")
	for _, d := range []string{home, filepath.Join(dir, "tmp")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
	}
	if len(auth) == 0 {
		return nil
	}
	codex := filepath.Join(home, ".codex")
	if err := os.Mkdir(codex, 0o700); err != nil {
		return err
	}
	return writeNew(filepath.Join(codex, "auth.json"), auth, 0o600)
}

// gateRun runs the full gate in dir/repo with the inputs and environment
// read from in, and writes the results as JSON. The gate's own git calls
// (file listing) and checks run here, as the agent user.
func gateRun(ctx context.Context, dir string, in io.Reader, out io.Writer, gateFn GateFunc) error {
	var gi gateInput
	if err := json.NewDecoder(io.LimitReader(in, maxGateIn)).Decode(&gi); err != nil {
		return fmt.Errorf("gate input: %w", err)
	}
	if gateFn == nil {
		gateFn = func(ctx context.Context, root string, in checkrun.Inputs, env []string) []gate.Result {
			return checkrun.RunInputs(ctx, root, gate.ModeFull, in, env)
		}
	}
	return json.NewEncoder(out).Encode(gateFn(ctx, filepath.Join(dir, "repo"), gi.Inputs, gi.Env))
}

// gateToolRun writes the agent's gate command into the run dir: a script that runs this binary
// (the helper is baton itself) as `baton check --inputs`, which opens no database or credential.
func gateToolRun(dir string, in io.Reader) error {
	var gi gateInput
	if err := json.NewDecoder(io.LimitReader(in, maxGateIn)).Decode(&gi); err != nil {
		return fmt.Errorf("gate input: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	_, err = dispatch.WriteGateTool(dir, exe, gi.Inputs)
	return err
}

// exportRun writes a tar of what the runner keeps from a run: Codex's last
// message (dir/summary.md) and the session logs below HOME/.claude/projects
// and HOME/.codex/sessions as claude/... and codex/.... Never the run's
// Codex login. Only regular files, opened without following a link and
// without blocking; a file over its limit is left out.
func exportRun(dir string, out io.Writer) error {
	tw := tar.NewWriter(out)
	home := filepath.Join(dir, "home")
	budget := int64(maxExport)
	add := func(name, p string, limit int64) error {
		f, err := openRegular(p)
		if err != nil {
			return nil // missing, a link, a FIFO: not exported
		}
		defer func() { _ = f.Close() }()
		fi, err := f.Stat()
		if err != nil || fi.Size() > limit || fi.Size() > budget {
			return nil
		}
		budget -= fi.Size()
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = io.CopyN(tw, f, fi.Size())
		return err
	}
	if err := add(exportSummary, filepath.Join(dir, "summary.md"), maxSummary); err != nil {
		return err
	}
	for _, tree := range []struct{ prefix, root string }{
		{"claude", filepath.Join(home, ".claude", "projects")},
		{"codex", filepath.Join(home, ".codex", "sessions")},
	} {
		if fi, err := os.Lstat(tree.root); err != nil || !fi.IsDir() {
			continue
		}
		err := filepath.WalkDir(tree.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(tree.root, p)
			if err != nil {
				return nil
			}
			return add(tree.prefix+"/"+filepath.ToSlash(rel), p, maxExport)
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// cleanRun removes everything in a run dir; the dir itself is the runner's
// (removed by the runner).
func cleanRun(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		if err := removeTree(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// probeResult is what the probe reports about the user it ran as.
type probeResult struct {
	UID    int   `json:"uid"`
	GID    int   `json:"gid"`
	Groups []int `json:"groups"`
}

// selfStatus is this process's status file; a test names another one.
var selfStatus = "/proc/self/status"

// probe checks, as the agent user, that it holds no capability, runs with
// no_new_privs, and can neither write the cgroup files of the runner's
// subtree (freeze, kill, migrate, subtree control) nor make a cgroup in it;
// it reports its ids.
func probe(cgroupRoot string, out io.Writer) error {
	status, err := os.ReadFile(selfStatus)
	if err != nil && runtime.GOOS == "linux" {
		return fmt.Errorf("read /proc/self/status: %w", err)
	}
	if err == nil {
		if err := checkAgentStatus(status); err != nil {
			return err
		}
	}
	leaf := filepath.Join(cgroupRoot, runnerLeaf)
	for _, f := range []string{
		filepath.Join(cgroupRoot, "cgroup.procs"), filepath.Join(cgroupRoot, "cgroup.subtree_control"), filepath.Join(cgroupRoot, "cgroup.threads"),
		filepath.Join(leaf, "cgroup.procs"), filepath.Join(leaf, "cgroup.freeze"), filepath.Join(leaf, "cgroup.kill"),
	} {
		if _, err := os.Lstat(f); err != nil {
			continue // not on this kernel
		}
		if w, err := os.OpenFile(f, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
			return fmt.Errorf("the agent user can write %s", f)
		}
	}
	mk := filepath.Join(cgroupRoot, fmt.Sprintf("probe-%d", os.Getpid()))
	if err := os.Mkdir(mk, 0o755); err == nil {
		_ = os.Remove(mk)
		return fmt.Errorf("the agent user can make cgroups in %s", cgroupRoot)
	}
	groups, err := os.Getgroups()
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(probeResult{UID: os.Getuid(), GID: os.Getgid(), Groups: groups})
}

// checkAgentStatus checks a /proc/<pid>/status of an agent process: every
// capability set empty and no_new_privs set (NoNewPrivs: 1), so no program
// it executes can gain a privilege (setuid bits, file capabilities).
func checkAgentStatus(status []byte) error {
	nnp := false
	for _, l := range strings.Split(string(status), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch {
		case k == "NoNewPrivs":
			nnp = v == "1"
		case slices.Contains([]string{"CapInh", "CapPrm", "CapEff", "CapAmb"}, k) && strings.Trim(v, "0") != "":
			return fmt.Errorf("the agent user holds capabilities (%s %s)", k, v)
		}
	}
	if !nnp {
		return errors.New("the agent user runs without no_new_privs (NoNewPrivs is not 1; NoNewPrivileges=yes in baton-runner.service)")
	}
	return nil
}

// openRegular opens p for reading without following a link or blocking on
// a FIFO, and only when it is a regular file.
func openRegular(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", p)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// writeNew creates p (never through a link or over an existing file).
func writeNew(p string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// agentStep runs one helper op for the run as the agent user in the run's
// cgroup (prep), or in this process without a helper. Its stderr goes into
// the error.
func (s *Server) agentStep(ctx context.Context, prep func(*exec.Cmd), op, dir string, in io.Reader, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if len(s.Helper) == 0 {
		return helperOp(ctx, op, dir, in, out, s.Gate)
	}
	cmd := exec.CommandContext(ctx, s.Helper[0], append(slices.Clone(s.Helper[1:]), op, dir)...)
	cmd.Dir = "/"
	cmd.Env = s.gitEnv()
	cmd.Stdin, cmd.Stdout = in, out
	stderr := &capWriter{max: maxHelperErr, w: &bytes.Buffer{}, quiet: true}
	cmd.Stderr = stderr
	cmd.WaitDelay = 10 * time.Second
	prep(cmd)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("helper %s: %w: %s", op, err, strings.TrimSpace(stderr.w.(*bytes.Buffer).String()))
	}
	return nil
}

// capWriter writes at most max bytes to w; past that it fails (quiet:
// drops the rest).
type capWriter struct {
	w     io.Writer
	max   int64
	n     int64
	quiet bool
}

var errTooLarge = errors.New("output over its size limit")

func (c *capWriter) Write(b []byte) (int, error) {
	if c.n+int64(len(b)) > c.max {
		if c.quiet {
			rest := c.max - c.n
			if rest > 0 {
				_, _ = c.w.Write(b[:rest])
				c.n = c.max
			}
			return len(b), nil
		}
		return 0, errTooLarge
	}
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// exported is what the runner kept of a run's export.
type exported struct {
	summary []byte
}

// importExport reads an export tar into logs (claude/..., codex/... as new
// files 0640 below the runner's own log dir) and keeps the summary in
// memory. Names that leave their tree, other entry types
// and sizes over the limits are refused.
func importExport(r io.Reader, logs string) (exported, error) {
	var x exported
	tr := tar.NewReader(r)
	total := int64(0)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return x, nil
		}
		if err != nil {
			return x, err
		}
		total += h.Size
		if h.Typeflag != tar.TypeReg || h.Size < 0 || total > maxExport {
			return x, fmt.Errorf("export: refused entry %q", h.Name)
		}
		switch name := h.Name; {
		case name == exportSummary:
			x.summary, err = readAtMost(tr, h.Size, maxSummary)
		case logName(name):
			err = writeLog(logs, name, tr, h.Size)
		default:
			err = fmt.Errorf("export: refused entry %q", name)
		}
		if err != nil {
			return x, err
		}
	}
}

// logName reports whether name is a clean relative path below claude/ or
// codex/.
func logName(name string) bool {
	top, rest, ok := strings.Cut(name, "/")
	if !ok || (top != "claude" && top != "codex") || rest == "" || path.Clean(name) != name {
		return false
	}
	for _, c := range strings.Split(rest, "/") {
		if c == "" || c == "." || c == ".." {
			return false
		}
	}
	return true
}

func readAtMost(r io.Reader, size, limit int64) ([]byte, error) {
	if size > limit {
		return nil, errTooLarge
	}
	return io.ReadAll(io.LimitReader(r, size))
}

// writeLog writes one session log below logs (the runner's own directory,
// nothing an agent can plant a link in).
func writeLog(logs, name string, r io.Reader, size int64) error {
	p := filepath.Join(logs, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(f, r, size); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
