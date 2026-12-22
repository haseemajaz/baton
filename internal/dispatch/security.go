package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"baton/internal/gate"
)

// Baton's security gate (T-69, review round 2). The gate in the agent's clone runs the project's
// tests and linters; the agent controls that clone, so that gate is no security control. The secret
// and TLS scans run here, on a repository Baton controls, at the exact commit Baton takes:
//   - server role: Baton's own repository after ImportBundle, at the imported commit; the runner's
//     gate counts only when it gated that commit;
//   - local role: a bare copy of the run branch (CloneForScan) at the commit the gate resolved, and
//     the branch must still be there after the gate.
// The commit is stored as the run's gated_sha: only it may be merged (the autopilot checks it).

// branchHead is the run branch's commit in Baton's repository.
func branchHead(ctx context.Context, r live) (string, error) {
	tip, err := Git(ctx, r.env, r.root, "rev-parse", "--verify", "refs/heads/"+r.Branch+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("the run branch is unreadable: %s", oneLine(err.Error(), 200))
	}
	return strings.TrimSpace(tip), nil
}

// recordGated stores the commit a run's gate passed on.
func (d *Dispatcher) recordGated(runID, sha string) error {
	if sha == "" {
		return errors.New("the gate passed without naming the commit it judged: it does not count")
	}
	if _, err := d.DB.Exec(`UPDATE runs SET gated_sha = ? WHERE id = ?`, sha, runID); err != nil {
		return fmt.Errorf("the gated commit could not be recorded: %w", err)
	}
	return nil
}

// verdict is the pass/fail and report of a list of results.
func verdict(rs []gate.Result) (bool, string) {
	return gate.ExitCode(rs) == 0, strings.TrimSpace(gate.Format(rs) + gate.Details(rs))
}

// failedCheck is a blocking result for something that kept a gate from judging the run.
func failedCheck(name, why string) gate.Result {
	return gate.Result{Check: name, Blocking: true, Output: why}
}

// remoteSecurity checks the runner's gate against the commit Baton imported and runs Baton's scans
// on that commit in Baton's own repository.
func (d *Dispatcher) remoteSecurity(ctx context.Context, r live) (tip string, rs []gate.Result) {
	tip, err := branchHead(ctx, r)
	if err != nil {
		return "", []gate.Result{failedCheck(gate.ScanHistory, err.Error())}
	}
	if g := r.remote.gate; g != nil && g.Tip != tip {
		rs = append(rs, failedCheck("gate", fmt.Sprintf("the runner gated commit %q, Baton imported %s: its gate does not count", g.Tip, tip)))
	}
	ctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	return tip, append(rs, gate.SecurityScan(ctx, r.root, r.gateBase, tip)...)
}

// localGate runs the gate of an in-process run: the project's checks in the worktree, the security
// scans on Baton's bare copy of the run branch, both at the commit resolved first; the branch must
// still be at that commit when they are done. The Check seam (tests) replaces only the project
// checks: the security scans always run, so a gated commit (runs.gated_sha) is only ever one that
// SecurityScan passed.
func (d *Dispatcher) localGate(ctx context.Context, r live) (passed bool, report string, results []gate.Result, tip string) {
	tip, err := branchHead(ctx, r)
	if err != nil {
		return false, err.Error(), nil, ""
	}
	tmp, err := os.MkdirTemp("", "baton-scan-")
	if err != nil {
		return false, "security scan: " + err.Error(), nil, ""
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	copyDir := filepath.Join(tmp, "repo.git")
	var sec []gate.Result
	if err := gate.CloneForScan(ctx, r.root, r.Branch, tip, copyDir); err != nil {
		sec = []gate.Result{failedCheck(gate.ScanHistory, err.Error())}
	}
	var projOK bool
	var projReport string
	if d.Check != nil {
		projOK, projReport = d.Check(ctx, r.Worktree)
	} else {
		if results, err = d.worktreeGate(ctx, r, tip); err != nil {
			return false, err.Error(), nil, tip
		}
		projOK, projReport = verdict(results)
	}
	if sec == nil {
		sec = gate.SecurityScan(ctx, copyDir, r.gateBase, tip)
	}
	if now, err := branchHead(ctx, r); err != nil || now != tip {
		sec = append(sec, failedCheck("gate", fmt.Sprintf("the run branch moved during the gate (gated %s, now %q)", tip, now)))
	}
	secOK, secReport := verdict(sec)
	results = append(results, sec...)
	switch {
	case d.Check == nil:
		passed, report = verdict(results)
	case secOK:
		passed, report = projOK, projReport
	default:
		passed, report = false, strings.TrimSpace(projReport+"\n"+secReport)
	}
	return passed, report, results, tip
}
