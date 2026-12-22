package engines

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"baton/internal/gitenv"
)

// ErrIdle wraps the error of a run the idle watchdog killed.
var ErrIdle = errors.New("no output")

// procOpts are the launch options beyond Claude's and Codex's defaults.
type procOpts struct {
	// stdin is the agent's input ("" = the prompt; ignored with pty).
	noPromptStdin bool
	// pty runs the agent with a pseudo-terminal as its stdin, stdout and
	// stderr (controlling terminal, own session).
	pty bool
	// idle kills the agent when it wrote nothing for that long (0 = never).
	idle time.Duration
	// hard bounds the run below the spec's timeout (0 = the spec's).
	hard time.Duration
}

// runAgent starts bin in the worktree in its own process group, with the
// prompt on stdin and stdout/stderr appended to LogDir/agent.log (stdout also
// to capture). On timeout or cancel the whole group is killed.
func runAgent(ctx context.Context, s RunSpec, bin string, args []string, capture io.Writer) error {
	return runProc(ctx, s, bin, args, capture, procOpts{})
}

func runProc(ctx context.Context, s RunSpec, bin string, args []string, capture io.Writer, o procOpts) error {
	timeout := s.Timeout
	if o.hard > 0 && (timeout <= 0 || o.hard < timeout) {
		timeout = o.hard
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := os.MkdirAll(s.LogDir, 0o700); err != nil {
		return fmt.Errorf("run log dir: %w", err)
	}
	logf, err := os.OpenFile(filepath.Join(s.LogDir, "agent.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("run log: %w", err)
	}
	defer func() { _ = logf.Close() }()
	// The log never holds the run's credentials (they are in s.Env only).
	logw := newScrubWriter(logf, ProfileSecrets(s.Env))
	if sw, ok := logw.(*scrubWriter); ok {
		defer sw.flush()
	}
	ctx, stopIdle := context.WithCancelCause(ctx)
	defer stopIdle(nil)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = s.Worktree
	cmd.Env = keepAgentTools(gitenv.Clean(AgentEnv(s.Env)), s)
	var out = logw
	if capture != nil {
		out = io.MultiWriter(logw, capture)
	}
	var wd *watchdog
	if o.idle > 0 {
		wd = newWatchdog(o.idle, func() { stopIdle(fmt.Errorf("%w for %s", ErrIdle, o.idle)) })
		defer wd.stop()
		out = io.MultiWriter(out, wd)
	}
	var tty *ptyPair
	if o.pty {
		if tty, err = openPTY(); err != nil {
			return fmt.Errorf("pseudo-terminal: %w", err)
		}
		defer tty.close()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty.slave, tty.slave, tty.slave
		// Its own session with the terminal as controlling tty; as a session
		// leader it also leads its process group (pgid = pid).
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	} else {
		if !o.noPromptStdin {
			cmd.Stdin = strings.NewReader(s.Prompt)
		}
		cmd.Stdout = out
		cmd.Stderr = logw
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	if s.Prepare != nil {
		s.Prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", bin, err)
	}
	var copied chan struct{}
	if tty != nil {
		_ = tty.slave.Close() // the child holds it; EOF/EIO once it is gone
		tty.slave = nil
		copied = make(chan struct{})
		master := tty.master
		go func() {
			defer close(copied)
			_, _ = io.Copy(out, master)
		}()
	}
	if s.OnStart != nil {
		s.OnStart(cmd.Process.Pid)
	}
	err = cmd.Wait()
	if copied != nil {
		// Read what the terminal still holds, then close the master so the
		// copier ends (a grandchild keeping the slave open cannot hold it)
		// and wait for it: nothing writes to out after this returns.
		select {
		case <-copied:
		case <-time.After(2 * time.Second):
		}
		_ = tty.master.Close() // closed again by the deferred close: harmless
		<-copied
	}
	if cause := context.Cause(ctx); errors.Is(cause, ErrIdle) {
		return fmt.Errorf("%s: %w", bin, cause)
	}
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("%s: %w", bin, cerr)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return &ExitError{Bin: bin, Code: ee.ExitCode()}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", bin, err)
	}
	return nil
}

// ExitError is an agent that exited non-zero.
type ExitError struct {
	Bin  string
	Code int
}

func (e *ExitError) Error() string { return fmt.Sprintf("%s exited with %d", e.Bin, e.Code) }

// exitWithMeaning adds the engine's meaning of an exit code to err.
func exitWithMeaning(engine string, err error) error {
	var ee *ExitError
	if errors.As(err, &ee) {
		if m := ExitMeaning(engine, ee.Code); m != "" && ee.Code != 0 && ee.Code != 1 {
			return fmt.Errorf("%w (%s)", err, m)
		}
	}
	return err
}

// watchdog calls fire once when no Write came for d.
type watchdog struct {
	mu   sync.Mutex
	t    *time.Timer
	d    time.Duration
	done bool
}

func newWatchdog(d time.Duration, fire func()) *watchdog {
	w := &watchdog{d: d}
	w.t = time.AfterFunc(d, func() {
		w.mu.Lock()
		done := w.done
		w.done = true
		w.mu.Unlock()
		if !done {
			fire()
		}
	})
	return w
}

func (w *watchdog) Write(b []byte) (int, error) {
	w.mu.Lock()
	if !w.done {
		w.t.Reset(w.d)
	}
	w.mu.Unlock()
	return len(b), nil
}

func (w *watchdog) stop() {
	w.mu.Lock()
	w.done = true
	w.t.Stop()
	w.mu.Unlock()
}
