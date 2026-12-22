package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// T-69 final review, major 1: Merge in the browser lands only the commit the gate passed on.
func TestBrowserMergeIsPinnedToTheGatedCommit(t *testing.T) {
	f := newQueueFixture(t)
	if f.run.GatedSHA == "" {
		t.Fatal("no gated commit recorded")
	}
	wt := f.run.Worktree
	if err := os.WriteFile(filepath.Join(wt, "late.go"), []byte("package thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-q", "-m", "after the gate")
	rec := do(t, f.h, "POST", "/api/reviews/"+f.p.ID+"/T-1/merge", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "moved") || itemStatus(t, f.p, "T-1") != backlog.InReview {
		t.Fatalf("merge after a late commit: %d %s", rec.Code, rec.Body)
	}
}

// A run gated before T-69 shows its tip as ungated; Merge needs the owner's confirmation of that commit.
func TestBrowserMergeOfAnUngatedRun(t *testing.T) {
	f := newQueueFixture(t)
	if _, err := f.s.DB.Exec(`UPDATE runs SET gated_sha = '' WHERE id = ?`, f.run.ID); err != nil {
		t.Fatal(err)
	}
	tip := f.tipF()
	rec := do(t, f.h, "GET", "/api/reviews/"+f.p.ID+"/T-1", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ungated_tip":"`+tip+`"`) {
		t.Fatalf("review detail: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, f.h, "POST", "/api/reviews/"+f.p.ID+"/T-1/merge", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "gated before T-69") {
		t.Fatalf("unconfirmed: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, f.h, "POST", "/api/reviews/"+f.p.ID+"/T-1/merge", `{"ungated":"`+tip+`"}`)
	if rec.Code != 200 || itemStatus(t, f.p, "T-1") != backlog.Done {
		t.Fatalf("confirmed: %d %s", rec.Code, rec.Body)
	}
}
