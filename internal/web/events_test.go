package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/events"
)

// sseFrame is one dispatched server-sent event.
type sseFrame struct {
	id    int64
	event string
	data  string
}

// openSSE connects to /api/events, optionally resuming after lastID, and
// returns a channel of frames (comments are dropped).
func openSSE(t *testing.T, s *Server, lastID string) <-chan sseFrame {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/events", nil)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	rd := bufio.NewReader(resp.Body)
	if line, err := rd.ReadString('\n'); err != nil || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("first line %q, %v", line, err)
	}
	out := make(chan sseFrame, 16)
	go func() {
		defer close(out)
		var f sseFrame
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case line == "":
				if f.event != "" || f.data != "" {
					out <- f
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "id: "):
				f.id, _ = strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64)
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return out
}

func nextFrame(t *testing.T, ch <-chan sseFrame, within time.Duration) sseFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("stream closed")
		}
		return f
	case <-time.After(within):
		t.Fatal("no SSE event")
	}
	return sseFrame{}
}

// insertForeign writes an event the way another process (baton mcp, the CLI,
// the pre-commit hook) would: straight into the table, no in-process publish.
func insertForeign(t *testing.T, s *Server, kind, pid, text string) int64 {
	t.Helper()
	res, err := s.DB.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, ?, ?, ?)`, time.Now().Unix(), kind, pid, text)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestSSEStreamsEventsFromOtherProcesses(t *testing.T) {
	s, p := newServer(t)
	frames := openSSE(t, s, "")
	id := insertForeign(t, s, "gate", p.ID, "fast check failed")
	f := nextFrame(t, frames, 3*time.Second)
	if f.id != id || f.event != "gate_fail" || !strings.Contains(f.data, `"text":"fast check failed"`) || !strings.Contains(f.data, `"project":"alpha"`) {
		t.Fatalf("got %+v, want id %d gate_fail", f, id)
	}
}

func TestSSEResumesFromLastEventID(t *testing.T) {
	s, p := newServer(t)
	first := insertForeign(t, s, "gate", p.ID, "fast check passed")
	second := insertForeign(t, s, "item_moved", p.ID, "T-1 Write tests -> Done")
	frames := openSSE(t, s, strconv.FormatInt(first, 10))
	f := nextFrame(t, frames, 3*time.Second)
	if f.id != second || f.event != "item_moved" {
		t.Fatalf("got %+v, want id %d item_moved", f, second)
	}
}

func TestSSEDeliversEachEventOnce(t *testing.T) {
	s, p := newServer(t)
	frames := openSSE(t, s, "")
	if err := events.Record(s.DB, "gate", p.ID, "fast check passed"); err != nil { // in-process fast path
		t.Fatal(err)
	}
	a := nextFrame(t, frames, 3*time.Second)
	// Let at least one poll run after the fast-path delivery.
	time.Sleep(ssePoll + 200*time.Millisecond)
	b := insertForeign(t, s, "retro", p.ID, "weekly retro")
	got := nextFrame(t, frames, 3*time.Second)
	if a.event != "gate_pass" || got.id != b || got.event != "retro" {
		t.Fatalf("frames %+v then %+v, want gate_pass then retro id %d (no repeat)", a, got, b)
	}
}

func TestSSEStopsOnClientDisconnect(t *testing.T) {
	s, _ := newServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:7420/api/events", nil)
	req.Host = "127.0.0.1:7420"
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler still running after client disconnect")
	}
	if !strings.HasPrefix(rec.Body.String(), ": connected") {
		t.Errorf("body %q", rec.Body.String())
	}
}
