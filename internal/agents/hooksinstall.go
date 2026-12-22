package agents

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HookEvents are the Claude Code hook events baton installs, in order.
var HookEvents = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "Notification", "PostToolUse", "Stop", "SessionEnd"}

// HooksStatus lists which baton hooks are present in a settings file.
type HooksStatus struct {
	Installed []string
	Missing   []string
}

// InstallClaudeHooks adds one hook group per HookEvents entry to the Claude
// Code settings file, {"type":"command","command":"<bin> hook <Event>","timeout":5},
// replacing earlier baton groups (recognised by the command) and leaving every
// other hook untouched. The file is re-read, backed up to backupDir before a
// change, and replaced atomically through its resolved path (symlinks and
// mode kept). Key order and formatting are preserved, so uninstall restores
// the original bytes. changed is false when everything was already in place.
func InstallClaudeHooks(settingsPath, batonBin, backupDir string) (changed bool, err error) {
	return editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		hooks, err := root.objField("hooks")
		if err != nil {
			return false, err
		}
		changed := false
		for _, ev := range HookEvents {
			arr, err := hooks.arrField(ev)
			if err != nil {
				return false, err
			}
			want := hookGroupValue(shellQuote(batonBin) + " hook " + ev)
			var ours []int
			for i, g := range arr.vals {
				if isBatonGroup(g) {
					ours = append(ours, i)
				}
			}
			if len(ours) == 1 && bytes.Equal(renderCompact(arr.vals[ours[0]]), renderCompact(want)) {
				continue
			}
			arr.removeIf(isBatonGroup)
			arr.vals = append(arr.vals, want)
			changed = true
		}
		return changed, nil
	})
}

// UninstallClaudeHooks removes every baton hook group from the settings file.
// Event keys and the hooks object left empty by the removal are deleted.
func UninstallClaudeHooks(settingsPath, backupDir string) (bool, error) {
	return editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		hooks := root.get("hooks")
		if hooks == nil || hooks.kind != '{' {
			return false, nil
		}
		changed := false
		for i := 0; i < len(hooks.keys); i++ {
			arr := hooks.vals[i]
			if arr.kind != '[' || !arr.removeIf(isBatonGroup) {
				continue
			}
			changed = true
			if len(arr.vals) == 0 {
				hooks.del(i)
				i--
			}
		}
		if changed && len(hooks.keys) == 0 {
			root.del(root.index("hooks"))
		}
		return changed, nil
	})
}

// ClaudeHooksStatus reports which HookEvents have a baton hook. A missing
// file means none are installed.
func ClaudeHooksStatus(settingsPath string) (HooksStatus, error) {
	var st HooksStatus
	b, err := os.ReadFile(settingsPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return st, fmt.Errorf("read %s: %w", settingsPath, err)
	}
	var hooks *jval
	if err == nil {
		root, err := parseJSON(b)
		if err != nil {
			return st, fmt.Errorf("%s: %w", settingsPath, err)
		}
		hooks = root.get("hooks")
	}
	for _, ev := range HookEvents {
		found := false
		if hooks != nil {
			if arr := hooks.get(ev); arr != nil && arr.kind == '[' {
				for _, g := range arr.vals {
					found = found || isBatonGroup(g)
				}
			}
		}
		if found {
			st.Installed = append(st.Installed, ev)
		} else {
			st.Missing = append(st.Missing, ev)
		}
	}
	return st, nil
}

func hookGroupValue(command string) *jval {
	return obj("hooks", arrOf(obj("type", str("command"), "command", str(command), "timeout", &jval{raw: []byte("5")})))
}

// isBatonGroup reports whether every hook of group g runs `<.../baton> hook ...`.
func isBatonGroup(g *jval) bool {
	if g == nil || g.kind != '{' {
		return false
	}
	hs := g.get("hooks")
	if hs == nil || hs.kind != '[' || len(hs.vals) == 0 {
		return false
	}
	for _, h := range hs.vals {
		if h.kind != '{' || !isBatonCommand(h.get("command").str()) {
			return false
		}
	}
	return true
}

func isBatonCommand(cmd string) bool {
	var prog, rest string
	if strings.HasPrefix(cmd, "'") {
		end := strings.Index(cmd[1:], "'")
		if end < 0 {
			return false
		}
		prog, rest = cmd[1:end+1], cmd[end+2:]
	} else {
		prog, rest, _ = strings.Cut(cmd, " ")
		rest = " " + rest
	}
	return filepath.Base(prog) == "baton" && strings.HasPrefix(rest, " hook ")
}

func shellQuote(s string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%,=", r)
	}
	safe := s != "" && strings.IndexFunc(s, func(r rune) bool { return !plain(r) }) < 0
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// editSettings applies mutate to the settings file at path (through
// symlinks) and writes it atomically when mutate reports a change. It
// retries when the file changed between read and replace.
func editSettings(path, backupDir string, mutate func(root *jval) (bool, error)) (bool, error) {
	real := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		real = r
	}
	for attempt := 0; ; attempt++ {
		orig, err := os.ReadFile(real)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
		mode := fs.FileMode(0o600)
		root := &jval{kind: '{'}
		if exists {
			fi, err := os.Stat(real)
			if err != nil {
				return false, fmt.Errorf("stat %s: %w", path, err)
			}
			mode = fi.Mode().Perm()
			if root, err = parseJSON(orig); err != nil {
				return false, fmt.Errorf("%s: %w (nothing changed)", path, err)
			}
			if root.kind != '{' {
				return false, fmt.Errorf("%s: not a JSON object (nothing changed)", path)
			}
		}
		changed, err := mutate(root)
		if err != nil || !changed {
			return false, err
		}
		tmpl := orig
		if !exists {
			tmpl = []byte("{\n  \"x\": 1\n}\n")
		}
		out := renderJSON(root, tmpl)
		if exists {
			if err := backup(orig, backupDir, filepath.Base(path)); err != nil {
				return false, err
			}
		}
		ok, err := replaceIfUnchanged(real, orig, exists, out, mode)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
		if attempt >= 2 {
			return false, fmt.Errorf("%s keeps changing; try again", path)
		}
	}
}

func backup(b []byte, dir, name string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("backup dir: %w", err)
	}
	p := filepath.Join(dir, time.Now().Format("20060102-150405.000000000")+"-"+name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	return nil
}

// replaceIfUnchanged writes out to a temp file next to real and renames it
// over real, unless real no longer holds orig (then it returns false).
func replaceIfUnchanged(real string, orig []byte, existed bool, out []byte, mode fs.FileMode) (bool, error) {
	dir := filepath.Dir(real)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("settings dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return false, fmt.Errorf("temp file: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	_, werr := tmp.Write(out)
	if werr == nil {
		werr = tmp.Chmod(mode)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return false, fmt.Errorf("write %s: %w", name, werr)
	}
	now, err := os.ReadFile(real)
	switch {
	case existed && (err != nil || !bytes.Equal(now, orig)):
		return false, nil
	case !existed && err == nil:
		return false, nil
	}
	if err := os.Rename(name, real); err != nil {
		return false, fmt.Errorf("replace %s: %w", real, err)
	}
	return true, nil
}
