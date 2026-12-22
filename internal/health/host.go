package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Host returns the Deps that read the real machine. port is Baton's local port,
// backupDir the directory backups are written to ("" = no backup check).
func Host(port int, backupDir string) Deps {
	return Deps{
		Unit:         systemdUnit,
		Disk:         diskUsage,
		Healthz:      func(ctx context.Context) error { return localHealthz(ctx, http.DefaultClient, port) },
		NewestBackup: func() (time.Time, bool, error) { return newestBackup(backupDir) },
		LastDrill:    func() (time.Time, bool, error) { return lastDrill(backupDir) },
		Now:          time.Now,
		Stat:         func(p string) error { _, err := os.Stat(p); return err },
		Sleep:        SleepCtx,
	}
}

var unitName = regexp.MustCompile(`^[A-Za-z0-9:_.@-]+$`)

// systemdUnit reads a unit's state with `systemctl show`, which any user may run
// (it only asks systemd's bus).
func systemdUnit(ctx context.Context, name string) (UnitState, error) {
	if !unitName.MatchString(name) {
		return UnitState{}, fmt.Errorf("bad unit name %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--no-pager", "-p", "LoadState", "-p", "ActiveState", "-p", "SubState", "-p", "NRestarts", name).Output()
	if err != nil {
		return UnitState{}, fmt.Errorf("systemctl show: %w", err)
	}
	return parseUnitState(string(out))
}

// parseUnitState reads `systemctl show -p LoadState -p ActiveState -p SubState -p NRestarts` output.
func parseUnitState(out string) (UnitState, error) {
	st := UnitState{Restarts: -1}
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		switch {
		case !ok:
		case k == "LoadState":
			st.Load = v
		case k == "ActiveState":
			st.Active = v
		case k == "SubState":
			st.Sub = v
		case k == "NRestarts":
			if n, err := strconv.Atoi(v); err == nil {
				st.Restarts = n
			}
		}
	}
	if st.Load == "" || st.Active == "" {
		return UnitState{}, errors.New("systemctl show gave no LoadState or ActiveState")
	}
	return st, nil
}

// diskUsage is the share of the filesystem of path that is used, as df shows it
// (used / (used + available to unprivileged users)), and the device id.
func diskUsage(path string) (float64, uint64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, 0, err
	}
	dev := uint64(st.Dev) //nolint:unconvert // int32 on macOS, uint64 on Linux
	total := float64(fs.Blocks) - float64(fs.Bfree) + float64(fs.Bavail)
	if total <= 0 {
		return 0, dev, nil
	}
	used := float64(fs.Blocks) - float64(fs.Bfree)
	return used / total * 100, dev, nil
}

// localHealthz asks Baton on loopback (the Access check is in front of the tunnel,
// not of this address).
func localHealthz(ctx context.Context, hc *http.Client, port int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return errors.New("no answer")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

var backupName = regexp.MustCompile(`^baton-(\d{8}-\d{6})\.age$`)

// newestBackup finds the newest baton-<UTC time>.age in dir by its name (the file's
// mtime is the checkout time in a git clone). No dir or no file means backups are not
// in use here: found is false.
func newestBackup(dir string) (time.Time, bool, error) {
	if dir == "" {
		return time.Time{}, false, nil
	}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	var newest time.Time
	for _, e := range ents {
		m := backupName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		t, err := time.ParseInLocation("20060102-150405", m[1], time.UTC)
		if err == nil && t.After(newest) {
			newest = t
		}
	}
	return newest, !newest.IsZero(), nil
}

// DrillStamp is the file deploy/restore-drill.sh touches in the backup directory when a drill
// passes; its mtime is the time of the last pass.
const DrillStamp = ".restore-drill-ok"

// lastDrill reads the drill stamp. No dir or no stamp: the drill is not set up, found is false.
func lastDrill(dir string) (time.Time, bool, error) {
	if dir == "" {
		return time.Time{}, false, nil
	}
	st, err := os.Stat(filepath.Join(dir, DrillStamp))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return st.ModTime(), true, nil
}
