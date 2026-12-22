package web

import (
	"testing"
	"time"

	"baton/internal/alerts"
)

// An open problem shows up in GET /api/system until it is cleared; a healthy system
// has no "alerts" key at all (the shape the contract tests pin).
func TestSystemShowsOpenAlerts(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	h := s.Handler()
	if _, ok := getJSON(t, h, "/api/system")["alerts"]; ok {
		t.Fatal("a healthy system must not carry alerts")
	}
	svc := alerts.Service{DB: s.DB}
	if err := svc.Report("disk:/srv", "disk /srv is 91% full (limit 85%)"); err != nil {
		t.Fatal(err)
	}
	got := list(t, getJSON(t, h, "/api/system")["alerts"])
	if len(got) != 1 {
		t.Fatalf("alerts = %v", got)
	}
	a := obj(got[0])
	if a["name"] != "disk:/srv" || a["message"] != "disk /srv is 91% full (limit 85%)" || a["since"] == "" {
		t.Fatalf("alert = %v", a)
	}
	if _, err := svc.Resolve("disk:/srv", "recovered"); err != nil {
		t.Fatal(err)
	}
	if _, ok := getJSON(t, h, "/api/system")["alerts"]; ok {
		t.Fatal("a cleared alert must disappear")
	}
}
