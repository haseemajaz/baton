package egress

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// More refused names than the proxy remembers: hosts it knows are still reported, the rest at least as
// "(other hosts)", and after an hour new names are reported by name again. Memory stays bounded.
func TestRefusedHostsStayReportedPastTheLimit(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seen := map[string]int{}
	p := &Proxy{Now: func() time.Time { return now }, OnDenied: func(h string) { seen[h]++ }}
	deny := func(h string) { p.deny(httptest.NewRecorder(), h, "not allowed") }
	for i := range 3 * maxDeniedHosts {
		deny(fmt.Sprintf("h%d.example.com", i))
	}
	if len(seen) != maxDeniedHosts+1 || seen[otherHosts] != 1 || len(p.notes) > maxDeniedHosts+1 {
		t.Fatalf("%d names reported, other hosts %d times, %d remembered", len(seen), seen[otherHosts], len(p.notes))
	}
	now = now.Add(DeniedEventEvery)
	deny("h0.example.com")
	deny("new.example.com")
	deny("new.example.com")
	if seen["h0.example.com"] != 2 || seen["new.example.com"] != 1 || len(p.notes) != 2 {
		t.Fatalf("an hour later: known host %d times, new host %d times, %d remembered", seen["h0.example.com"], seen["new.example.com"], len(p.notes))
	}
}
