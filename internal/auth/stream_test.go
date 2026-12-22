package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestEventStreamEndsWithSession: an open /api/events stream is closed once
// its session is gone (logout-all, expiry), not left running.
func TestEventStreamEndsWithSession(t *testing.T) {
	for _, end := range []struct {
		name string
		kill func(s *stack)
	}{
		{"logout-all", func(s *stack) { _, _ = s.st.RevokeAll() }},
		{"absolute expiry", func(s *stack) { s.c.Advance(sessionAbsolute + time.Minute) }},
	} {
		t.Run(end.name, func(t *testing.T) {
			s := newStack(t)
			s.st.StreamRecheck = 20 * time.Millisecond
			sess := s.login(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := httptest.NewRequest("GET", "http://"+testHost+"/api/events", nil).WithContext(ctx)
			r.Host = testHost
			r.Header.Set("Accept", "text/event-stream")
			r.Header.Set(AccessHeader, s.userToken(t))
			r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sess})
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.h.ServeHTTP(httptest.NewRecorder(), r)
			}()
			select {
			case <-done:
				t.Fatal("stream ended while the session was live")
			case <-time.After(150 * time.Millisecond):
			}
			// The recheck does not count as activity: an open tab alone does
			// not keep the session from idling out.
			before := lastSeen(t, s)
			s.c.Advance(time.Minute)
			time.Sleep(100 * time.Millisecond)
			if after := lastSeen(t, s); after != before {
				t.Errorf("the stream check moved last_seen %d -> %d", before, after)
			}
			end.kill(s)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("stream outlived its session")
			}
		})
	}
}

func lastSeen(t *testing.T, s *stack) int64 {
	t.Helper()
	var v int64
	_ = s.st.DB.QueryRow(`SELECT COALESCE(MAX(last_seen), 0) FROM auth_sessions`).Scan(&v)
	return v
}
