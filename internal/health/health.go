// Package health checks that the server's own parts run (systemd units, disk, backups,
// the local /healthz) and turns the result into alert changes. A problem is reported
// when it appears and cleared when it is gone, never again in between, so a timer
// that runs every few minutes does not repeat itself.
package health

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/alerts"
)

// Alert names used by the checks. `baton alert --unit X` (systemd OnFailure=) raises
// UnitKey(X) too, so a later healthy check of that unit clears it.
const (
	KeyHealthz   = "healthz"
	KeyBackupAge = "backup-age"
	// KeyDrillAge: the weekly restore drill (deploy/restore-drill.sh) has not passed for too long.
	KeyDrillAge = "restore-drill-age"
	// KeyVault: the brain vault folder (vault_path) is not on this host.
	KeyVault = "brain-vault"
)

// UnitKey is the alert name of a unit problem.
func UnitKey(unit string) string { return "unit:" + unit }

// DiskKey is the alert name of a full filesystem.
func DiskKey(path string) string { return "disk:" + path }

// Settings are what the checks look at.
type Settings struct {
	// ActiveUnits must be running (active, or starting). The first is Baton itself:
	// while it is down its /healthz is not asked.
	ActiveUnits []string
	// FailedUnits (oneshot jobs, and units others keep running) must not be in the failed state.
	FailedUnits []string
	// DiskPaths are checked in order; a path on a filesystem that an earlier one is on is skipped.
	DiskPaths   []string
	DiskPercent int
	// BackupMaxAge turns the backup age check on (> 0).
	BackupMaxAge time.Duration
	// DrillMaxAge turns the restore drill age check on (> 0): the stamp the passing drill
	// leaves must not be older. No stamp means the drill timer is not installed: not checked.
	DrillMaxAge time.Duration
	// RestartBurst: a unit whose automatic restarts grew by this many since the previous
	// run is in a (slow) crash loop (0 = off). The previous counts are Check's prev argument.
	RestartBurst int
	// Vault is the vault folder that must exist ("" = not checked).
	Vault string
	// Deep are the limits of the checks inside Baton (the runner, dispatcher, Telegram
	// poller, overdue runs, Forgejo sync); they run only while Baton's unit is up.
	Deep Deep
}

// UnitState is what systemd says about a unit.
type UnitState struct {
	Load   string // "loaded", "not-found", ...
	Active string // "active", "inactive", "failed", "activating", ...
	Sub    string // "running", "auto-restart", "dead", ... ("" when unknown)
	// Restarts is NRestarts: how often systemd restarted the unit by its Restart= policy
	// since it was last started by hand; -1 when systemd does not tell (an old version).
	Restarts int
}

// restarting reports a unit that systemd is restarting after a failure: it shows as
// "activating" with the sub-state auto-restart, never as failed while the start limit
// is not reached, so a crash loop must be told apart here.
func (u UnitState) restarting() bool {
	return u.Active == "activating" && strings.HasPrefix(u.Sub, "auto-restart")
}

// Deps are the host facts the checks read; tests replace them.
type Deps struct {
	Unit func(ctx context.Context, name string) (UnitState, error)
	// Disk returns the used share (0-100) and an id of the filesystem.
	Disk func(path string) (percent float64, fsID uint64, err error)
	// Healthz returns nil when the local /healthz answers ok.
	Healthz func(ctx context.Context) error
	// NewestBackup returns the time of the newest backup; found is false when
	// there is none (or backups are not set up on this host).
	NewestBackup func() (t time.Time, found bool, err error)
	// LastDrill returns when the restore drill last passed; found is false without a stamp.
	LastDrill func() (t time.Time, found bool, err error)
	Now       func() time.Time
	// Stat returns nil when path exists; nil = the vault check is skipped.
	Stat func(path string) error
	// Deep are the facts the deep checks read; zero value = those checks are skipped.
	Deep DeepDeps
	// Sleep waits d between healthz attempts and returns early with ctx's error when ctx
	// is done; nil means SleepCtx. Tests replace it so they do not wait.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Baton may have been restarted seconds before the check (a deploy): a failed /healthz is
// asked again healthzRetries more times, healthzWait apart, before it counts as a problem:
// 15 s of waiting, up to 35 s when every attempt runs into its own 5 s timeout, inside
// baton-health.service's TimeoutStartSec.
const (
	healthzRetries = 3
	healthzWait    = 5 * time.Second
)

// SleepCtx waits d, or until ctx is done (then it returns ctx's error).
func SleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// healthz asks /healthz, and again after a failure up to healthzRetries times; it
// stops early on success or when ctx is done. The error returned is the last one seen.
func healthz(ctx context.Context, d Deps) error {
	sleep := d.Sleep
	if sleep == nil {
		sleep = SleepCtx
	}
	err := d.Healthz(ctx)
	for i := 0; err != nil && i < healthzRetries; i++ {
		if sleep(ctx, healthzWait) != nil {
			return err
		}
		err = d.Healthz(ctx)
	}
	return err
}

// Finding is one problem.
type Finding struct{ Key, Message string }

// Result is what one run saw: every key it examined (so it may clear them) and the problems.
type Result struct {
	Checked  []string
	Problems []Finding
	// Restarts is the restart state after this run, to be passed as prev next time.
	Restarts map[string]RestartState
}

// RestartState is what one unit's restart tracking keeps between runs.
type RestartState struct {
	Count int // NRestarts at the last run
	// Alerting: the crash-loop problem is open. It stays open until Quiet runs in a row
	// without growth, so a loop that restarts every other run does not flap.
	Alerting bool
	Quiet    int
}

// quietRuns is how many consecutive runs without growth close a crash-loop problem.
const quietRuns = 2

// RestartKey is the alert name of a unit's crash-loop problem (apart from UnitKey, so
// "is down" and "keeps restarting" are cleared independently).
func RestartKey(unit string) string { return "unit:" + unit + ":restarts" }

// Check runs every check. A check that cannot run is itself a problem of its key.
// prev holds the restart state of the previous run (nil on the first): a unit that
// restarts every few minutes but is "active" whenever it is looked at is only seen
// through the growth of its restart count. A count that went down (a manual start
// resets it) is no growth.
func Check(ctx context.Context, set Settings, d Deps, prev map[string]RestartState) Result {
	r := Result{Restarts: map[string]RestartState{}}
	problem := func(key, msg string) { r.Problems = append(r.Problems, Finding{key, msg}) }
	growth := func(u string, st UnitState, err error) {
		key := RestartKey(u)
		switch {
		case err != nil || st.Restarts < 0:
			// Not readable this time: keep the previous state, so an open crash-loop
			// alert neither clears nor loses its count, and the next run compares again.
			if old, ok := prev[u]; ok {
				r.Restarts[u] = old
			}
			return
		case set.RestartBurst <= 0 || st.Load == "not-found":
			// Nothing to watch (check off, unit gone): examined, so Plan clears an open alert.
			r.Checked = append(r.Checked, key)
			return
		}
		r.Checked = append(r.Checked, key)
		old, known := prev[u]
		cur := RestartState{Count: st.Restarts, Alerting: old.Alerting, Quiet: old.Quiet}
		if n := st.Restarts - old.Count; known && n >= set.RestartBurst {
			cur.Alerting, cur.Quiet = true, 0
			problem(key, fmt.Sprintf("%s restarted %d times since the last check", Display(u), n))
		} else if cur.Alerting {
			if cur.Quiet++; cur.Quiet >= quietRuns {
				cur.Alerting, cur.Quiet = false, 0 // closed: Plan clears the alert
			} else {
				problem(key, fmt.Sprintf("%s restarted lately; waiting for %d quiet runs", Display(u), quietRuns))
			}
		}
		r.Restarts[u] = cur
	}

	baton := ""
	if len(set.ActiveUnits) > 0 {
		baton = set.ActiveUnits[0]
	}
	batonUp := true
	for _, u := range set.ActiveUnits {
		r.Checked = append(r.Checked, UnitKey(u))
		st, err := d.Unit(ctx, u)
		switch {
		case err != nil:
			problem(UnitKey(u), fmt.Sprintf("%s: cannot read its state (%v)", Display(u), err))
			if u == baton {
				batonUp = false
			}
		case st.Load == "not-found":
			// Not installed on this host: nothing to watch.
		case st.restarting():
			problem(UnitKey(u), fmt.Sprintf("%s keeps restarting after failures", Display(u)))
			if u == baton {
				batonUp = false
			}
		case st.Active == "active" || st.Active == "activating" || st.Active == "reloading":
		default:
			problem(UnitKey(u), fmt.Sprintf("%s is %s", Display(u), st.Active))
			if u == baton {
				batonUp = false
			}
		}
		growth(u, st, err)
	}
	for _, u := range set.FailedUnits {
		r.Checked = append(r.Checked, UnitKey(u))
		st, err := d.Unit(ctx, u)
		switch {
		case err != nil:
			problem(UnitKey(u), fmt.Sprintf("%s: cannot read its state (%v)", Display(u), err))
		case st.Load != "not-found" && st.restarting():
			problem(UnitKey(u), fmt.Sprintf("%s keeps restarting after failures", Display(u)))
		case st.Load != "not-found" && st.Active == "failed":
			problem(UnitKey(u), fmt.Sprintf("%s failed (journalctl -u %s)", Display(u), strings.TrimSuffix(u, ".service")))
		}
		growth(u, st, err)
	}

	seen := map[uint64]bool{}
	for _, p := range set.DiskPaths {
		r.Checked = append(r.Checked, DiskKey(p))
		pct, id, err := d.Disk(p)
		if err != nil {
			problem(DiskKey(p), fmt.Sprintf("disk %s: cannot be read (%v)", p, err))
			continue
		}
		if seen[id] {
			continue // the same filesystem as an earlier path
		}
		seen[id] = true
		if pct > float64(set.DiskPercent) {
			problem(DiskKey(p), fmt.Sprintf("disk %s is %.0f%% full (limit %d%%)", p, pct, set.DiskPercent))
		}
	}

	if set.BackupMaxAge > 0 {
		r.Checked = append(r.Checked, KeyBackupAge)
		t, found, err := d.NewestBackup()
		switch {
		case err != nil:
			problem(KeyBackupAge, fmt.Sprintf("backups cannot be read (%v)", err))
		case found:
			if age := d.Now().Sub(t); age > set.BackupMaxAge {
				problem(KeyBackupAge, fmt.Sprintf("newest backup is %d hours old (limit %d)", int(age.Hours()), int(set.BackupMaxAge.Hours())))
			}
		}
	}

	if set.DrillMaxAge > 0 && d.LastDrill != nil {
		r.Checked = append(r.Checked, KeyDrillAge)
		t, found, err := d.LastDrill()
		switch {
		case err != nil:
			problem(KeyDrillAge, fmt.Sprintf("the restore drill stamp cannot be read (%v)", err))
		case found:
			if age := d.Now().Sub(t); age > set.DrillMaxAge {
				problem(KeyDrillAge, fmt.Sprintf("the restore drill last passed %d days ago (limit %d): check baton-restore-drill.timer", int(age.Hours()/24), int(set.DrillMaxAge.Hours()/24)))
			}
		}
	}

	if set.Vault != "" && d.Stat != nil {
		r.Checked = append(r.Checked, KeyVault)
		if err := d.Stat(set.Vault); errors.Is(err, fs.ErrNotExist) {
			problem(KeyVault, "the brain vault folder (vault_path) is missing on this host: agents and Baton cannot read or write the brain")
		}
	}

	// Baton's own answer, only when its unit runs: a stopped unit is already a problem,
	// and an unasked check must not clear a healthz alert as "recovered".
	if batonUp {
		r.Checked = append(r.Checked, KeyHealthz)
		if err := healthz(ctx, d); err != nil {
			problem(KeyHealthz, fmt.Sprintf("baton does not answer its local health check (%v)", err))
		}
		deep(ctx, set.Deep, d.Deep, d.Now(), &r)
	}
	return r
}

// Plan compares what the run saw with the alerts that are current. A problem that
// is not current is to be raised; a current alert whose key this run examined and
// found healthy is to be cleared. Alerts of other keys (raised by hand, or by a
// check this run did not make) are left alone. A problem that is already current
// is neither raised again nor cleared.
func Plan(active []alerts.Alert, r Result) (raise []Finding, clear []alerts.Alert) {
	cur := make(map[string]bool, len(active))
	for _, a := range active {
		cur[a.Name] = true
	}
	bad := make(map[string]bool, len(r.Problems))
	for _, p := range r.Problems {
		bad[p.Key] = true
		if !cur[p.Key] {
			raise = append(raise, p)
		}
	}
	checked := make(map[string]bool, len(r.Checked))
	for _, k := range r.Checked {
		checked[k] = true
	}
	for _, a := range active {
		if checked[a.Name] && !bad[a.Name] {
			clear = append(clear, a)
		}
	}
	sort.Slice(raise, func(i, j int) bool { return raise[i].Key < raise[j].Key })
	return raise, clear
}

// Apply records the plan: raise each new problem, clear each recovered one. Every
// recording is attempted; the errors are joined.
func Apply(svc alerts.Service, active []alerts.Alert, r Result) (raised, cleared int, err error) {
	raise, clear := Plan(active, r)
	var errs []error
	for _, f := range raise {
		if e := svc.Report(f.Key, f.Message); e != nil {
			errs = append(errs, e)
			continue
		}
		raised++
	}
	for _, a := range clear {
		ok, e := svc.Resolve(a.Name, "recovered: "+a.Message)
		if e != nil {
			errs = append(errs, e)
		}
		if ok {
			cleared++
		}
	}
	err = errors.Join(errs...)
	return raised, cleared, err
}

// unitSuffix matches the type suffix of a unit name.
var unitSuffix = regexp.MustCompile(`\.(service|socket|timer)$`)

// Display is a unit name as it reads in a message: no dots, which Telegram would turn
// into links (and Baton's formatter defangs), so "baton-runner.socket" is "baton-runner socket".
func Display(unit string) string {
	m := unitSuffix.FindStringSubmatch(unit)
	if m == nil {
		return unit
	}
	base := strings.TrimSuffix(unit, m[0])
	if m[1] == "service" {
		return base
	}
	return base + " " + m[1]
}
