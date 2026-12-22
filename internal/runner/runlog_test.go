package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/dispatch"
	"baton/internal/runlog"
)

// Baton reads a running run's log through the runner, by run id only: until the run ends the file
// belongs to the runner alone (0600).
func TestRunLogOverTheSocket(t *testing.T) {
	h := newHarness(t, os.Getuid(), `#!/bin/sh
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"Reading."}]}}'
echo $$ > "@OUT@/child.pid"
sleep 300
`)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if f, err := h.cl.Features(ctx); err != nil || !slices.Contains(f, dispatch.FeatureRunLog) {
		t.Fatalf("features = %v, %v", f, err)
	}
	const id = "r-1797584400-10c10c"
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = h.cl.Run(ctx, h.request(id))
	}()
	childPID(t, h.out)
	var c runlog.Chunk
	for range 100 {
		var err error
		if c, err = h.cl.RunLog(ctx, id, runlog.Tail); err != nil {
			t.Fatal(err)
		}
		if len(c.Data) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(c.Data), "Reading.") || c.Next != c.Size {
		t.Fatalf("chunk = %+v", c)
	}
	if again, err := h.cl.RunLog(ctx, id, c.Next); err != nil || len(again.Data) != 0 || again.Next != c.Next {
		t.Fatalf("nothing new: %+v %v", again, err)
	}
	for _, bad := range []string{"", "../" + id, "/etc/passwd", id + "/../" + id} {
		if _, err := h.cl.RunLog(ctx, bad, 0); err == nil {
			t.Errorf("run id %q was accepted", bad)
		}
	}
	// A link where a log would be is refused.
	const link = "r-1797584400-1111aa"
	dir := filepath.Join(h.home, "logs", link)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(h.repo, "README.md"), filepath.Join(dir, runlog.FileName)); err != nil {
		t.Fatal(err)
	}
	if c, err := h.cl.RunLog(ctx, link, 0); err == nil {
		t.Errorf("a linked log was read: %q", c.Data)
	}
	stop()
	<-ended
}

func TestRunLogRefusesAnotherUser(t *testing.T) {
	h := newHarness(t, os.Getuid()+4242, agentCommit)
	if _, err := h.cl.RunLog(context.Background(), "r-1-aaaaaa", 0); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v", err)
	}
}
