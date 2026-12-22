package satellite

import (
	"context"
	"testing"
	"time"

	"baton/internal/settings"
	"baton/internal/spending"
)

// The server shares its month zone; the Mac then reports its month in it.
// A Mac whose report has no month (an older build) is flagged.
func TestMonthZoneAndMissingMonth(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Dispatch.TimeZone = "Europe/Berlin" // 23:30 UTC on 31 December is January there
	mac := newDB(t)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC) }
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := settings.Get(mac, spending.KeyZoneServer, ""); got != "Europe/Berlin" {
		t.Fatalf("zone from server %q", got)
	}
	if sp := ownSpend(mac, c.now(), spending.Location(mac, c.Cfg), nil); sp.Month != "2027-01" {
		t.Fatalf("Mac month %q", sp.Month)
	}
	if m, err := MonthMissing(e.db); err != nil || len(m) != 0 {
		t.Fatalf("missing = %v, %v", m, err)
	}
	if _, err := e.db.Exec(`UPDATE remote_spend SET month = '' WHERE device = ?`, e.device); err != nil {
		t.Fatal(err)
	}
	if m, err := MonthMissing(e.db); err != nil || len(m) != 1 || m[0] != "mac" {
		t.Fatalf("missing = %v, %v", m, err)
	}
}
