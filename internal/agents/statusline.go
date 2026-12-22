package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/planlimits"
)

// statusLineSub is the baton subcommand Claude Code runs as its status line.
const statusLineSub = "statusline"

// statusLineDepthEnv is set for the previous status line command.
const statusLineDepthEnv = "BATON_STATUSLINE_NESTED"

// savedStatusLine is the statusLine value baton replaced, kept in the data
// dir so uninstall can put it back exactly. Present is false when the
// settings file had no statusLine.
type savedStatusLine struct {
	Present bool            `json:"present"`
	Value   json.RawMessage `json:"value,omitempty"`
}

// StatusLinePrevPath is where InstallClaudeStatusLine keeps the previous value.
func StatusLinePrevPath(dataDir string) string {
	return filepath.Join(dataDir, "statusline-previous.json")
}

// InstallClaudeStatusLine points Claude Code's statusLine at `<bin>
// statusline` (which records the plan limits and then runs the previous
// status line). The previous value is saved byte for byte first; a
// statusLine that is already baton's is only updated to bin (the saved
// previous value stays). padding is kept so the line looks the same.
func InstallClaudeStatusLine(settingsPath, batonBin, backupDir, dataDir string) (bool, error) {
	return editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		cur := root.get("statusLine")
		want := obj("type", str("command"), "command", str(shellQuote(batonBin)+" "+statusLineSub))
		if cur != nil && cur.kind == '{' {
			if p := cur.get("padding"); p != nil {
				want.set("padding", p)
			}
		}
		if isBatonStatusLine(cur) {
			if bytes.Equal(renderCompact(cur), renderCompact(want)) {
				return false, nil
			}
			root.set("statusLine", want)
			return true, nil
		}
		saved := savedStatusLine{Present: cur != nil}
		if cur != nil {
			saved.Value = renderCompact(cur)
		}
		if err := writeSaved(dataDir, saved); err != nil {
			return false, err
		}
		root.set("statusLine", want)
		return true, nil
	})
}

// UninstallClaudeStatusLine restores the saved statusLine (or removes the
// key when there was none) while baton's is still set. A statusLine the owner
// changed since is left alone. The saved file is removed either way.
func UninstallClaudeStatusLine(settingsPath, backupDir, dataDir string) (bool, error) {
	saved, haveSaved, err := readSaved(dataDir)
	if err != nil {
		return false, err
	}
	changed, err := editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		i := root.index("statusLine")
		if i < 0 || !isBatonStatusLine(root.vals[i]) {
			return false, nil
		}
		if !haveSaved || !saved.Present {
			root.del(i)
			return true, nil
		}
		prev, err := parseJSON(saved.Value)
		if err != nil {
			return false, fmt.Errorf("%s: %w (nothing changed)", StatusLinePrevPath(dataDir), err)
		}
		root.vals[i] = prev
		return true, nil
	})
	if err != nil {
		return false, err
	}
	if err := os.Remove(StatusLinePrevPath(dataDir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return changed, fmt.Errorf("remove %s: %w", StatusLinePrevPath(dataDir), err)
	}
	return changed, nil
}

// ClaudeStatusLineInstalled reports whether the settings file's statusLine
// is baton's.
func ClaudeStatusLineInstalled(settingsPath string) (bool, error) {
	b, err := os.ReadFile(settingsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", settingsPath, err)
	}
	root, err := parseJSON(b)
	if err != nil {
		return false, fmt.Errorf("%s: %w", settingsPath, err)
	}
	return isBatonStatusLine(root.get("statusLine")), nil
}

// PreviousStatusLineCommand returns the command of the status line baton
// replaced ("" when there was none or it was not a command).
func PreviousStatusLineCommand(dataDir string) string {
	saved, ok, err := readSaved(dataDir)
	if err != nil || !ok || !saved.Present {
		return ""
	}
	var v struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	if json.Unmarshal(saved.Value, &v) != nil || v.Type != "command" {
		return ""
	}
	if prev, err := parseJSON(saved.Value); err != nil || isBatonStatusLine(prev) {
		return "" // never call ourselves
	}
	return v.Command
}

func writeSaved(dataDir string, s savedStatusLine) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("data dir: %w", err)
	}
	path := StatusLinePrevPath(dataDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("save previous status line: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("save previous status line: %w", err)
	}
	return nil
}

func readSaved(dataDir string) (savedStatusLine, bool, error) {
	var s savedStatusLine
	b, err := os.ReadFile(StatusLinePrevPath(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return s, false, nil
	}
	if err != nil {
		return s, false, fmt.Errorf("read previous status line: %w", err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, false, fmt.Errorf("%s: %w", StatusLinePrevPath(dataDir), err)
	}
	return s, true, nil
}

// isBatonStatusLine reports whether v is {"type":"command","command":"<.../baton> statusline"}.
func isBatonStatusLine(v *jval) bool {
	if v == nil || v.kind != '{' || v.get("type").str() != "command" {
		return false
	}
	prog, rest, ok := splitCommand(v.get("command").str())
	return ok && filepath.Base(prog) == "baton" && strings.TrimSpace(rest) == statusLineSub
}

// splitCommand splits a shell command into its (possibly single-quoted)
// program and the rest.
func splitCommand(cmd string) (prog, rest string, ok bool) {
	if strings.HasPrefix(cmd, "'") {
		end := strings.Index(cmd[1:], "'")
		if end < 0 {
			return "", "", false
		}
		return cmd[1 : end+1], cmd[end+2:], true
	}
	prog, rest, _ = strings.Cut(cmd, " ")
	return prog, rest, prog != ""
}

// StatusLine is one `baton statusline` call.
type StatusLine struct {
	DataDir string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Now     func() time.Time
	// ReadTimeout bounds reading stdin; CmdTimeout the previous command.
	ReadTimeout, CmdTimeout time.Duration
}

// Run records the plan limits of the input (never failing the status line
// over it) and prints the previous status line's output unchanged, or a
// short default line. It returns the exit code.
func (s StatusLine) Run(ctx context.Context) int {
	in := readBounded(s.Stdin, 1<<20, s.ReadTimeout)
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	r, ok, _ := planlimits.ParseStatusLine(in, now)
	if ok {
		_ = planlimits.WriteStatusFile(s.DataDir, r) // best effort: the line itself must still show
	}
	// statusLineDepthEnv guards against a previous command that ends up
	// calling `baton statusline` again.
	if prev := PreviousStatusLineCommand(s.DataDir); prev != "" && os.Getenv(statusLineDepthEnv) == "" {
		return s.runPrevious(ctx, prev, in)
	}
	_, _ = fmt.Fprintln(s.Stdout, defaultLine(in, r, ok))
	return 0
}

func (s StatusLine) runPrevious(ctx context.Context, command string, in []byte) int {
	timeout := s.CmdTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Stdin = bytes.NewReader(in)
	cmd.Env = append(os.Environ(), statusLineDepthEnv+"=1")
	cmd.Stdout, cmd.Stderr = s.Stdout, s.Stderr
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	default:
		_, _ = fmt.Fprintf(s.Stderr, "baton statusline: previous status line: %v\n", err)
		return 1
	}
}

// readBounded reads up to limit bytes from r, giving up after timeout
// (Claude Code closes stdin; a terminal never does).
func readBounded(r io.Reader, limit int64, timeout time.Duration) []byte {
	if r == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(r, limit))
		done <- b
	}()
	select {
	case b := <-done:
		return b
	case <-time.After(timeout):
		return nil
	}
}

// defaultLine is "<model> · 5h 23% · weekly 41%" (parts that are known).
func defaultLine(in []byte, r planlimits.Reading, ok bool) string {
	var v struct {
		Model struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	}
	_ = json.Unmarshal(in, &v) // a malformed input only loses the model name
	parts := []string{}
	if v.Model.DisplayName != "" {
		parts = append(parts, v.Model.DisplayName)
	}
	if ok {
		for _, w := range r.Windows {
			name := w.Name
			switch name {
			case planlimits.WindowFiveHour:
				name = "5h"
			case planlimits.WindowWeekly:
				name = "weekly"
			}
			parts = append(parts, fmt.Sprintf("%s %.0f%%", name, w.UsedPct))
		}
	}
	if len(parts) == 0 {
		return "baton"
	}
	return strings.Join(parts, " · ")
}
