package planlimits

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestParseStatusLine(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tests := []struct {
		name string
		in   string
		ok   bool
		want []Window
	}{
		{"both windows", `{"model":{"id":"x"},"rate_limits":{"five_hour":{"used_percentage":23.5,"resets_at":1800003600},"seven_day":{"used_percentage":41.2,"resets_at":1800300000}}}`, true,
			[]Window{{WindowFiveHour, 23.5, 300, 1800003600}, {WindowWeekly, 41.2, 10080, 1800300000}}},
		{"weekly absent", `{"rate_limits":{"five_hour":{"used_percentage":91,"resets_at":1800003600}}}`, true,
			[]Window{{WindowFiveHour, 91, 300, 1800003600}}},
		{"five hour absent", `{"rate_limits":{"seven_day":{"used_percentage":5,"resets_at":"1800300000"}}}`, true,
			[]Window{{WindowWeekly, 5, 10080, 1800300000}}},
		{"rfc3339 reset", `{"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":"2027-01-15T08:00:00Z"}}}`, true,
			[]Window{{WindowFiveHour, 1, 300, time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC).Unix()}}},
		{"no rate limits (API key)", `{"model":{"id":"x"},"cost":{"total_cost_usd":1}}`, false, nil},
		{"empty rate limits", `{"rate_limits":{}}`, false, nil},
		{"window without percentage", `{"rate_limits":{"five_hour":{"resets_at":1}}}`, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, ok, err := ParseStatusLine([]byte(tt.in), now)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tt.ok {
				t.Fatalf("ok = %v", ok)
			}
			if !ok {
				return
			}
			if r.Tool != ToolClaude || r.Via != ViaStatusLine || r.At != now.Unix() || !reflect.DeepEqual(r.Windows, tt.want) {
				t.Fatalf("got %+v", r)
			}
		})
	}
	if _, _, err := ParseStatusLine([]byte("not json"), now); err == nil {
		t.Fatal("bad JSON accepted")
	}
}

func TestParseCodex(t *testing.T) {
	ts := time.Unix(1_797_600_000, 0)
	tests := []struct {
		name string
		in   string
		ok   bool
		id   string
		want []Window
	}{
		{"current format", `{"limit_id":"codex","primary":{"used_percent":14.0,"window_minutes":300,"resets_at":1797624962},"secondary":{"used_percent":16.0,"window_minutes":10080,"resets_at":1798000000},"credits":{"has_credits":false}}`,
			true, "codex", []Window{{WindowFiveHour, 14, 300, 1797624962}, {WindowWeekly, 16, 10080, 1798000000}}},
		{"older resets_in_seconds", `{"primary":{"used_percent":50,"window_minutes":300,"resets_in_seconds":600}}`,
			true, "", []Window{{WindowFiveHour, 50, 300, 1797600600}}},
		{"secondary only", `{"secondary":{"used_percent":95,"window_minutes":10080,"resets_at":1798000000}}`,
			true, "", []Window{{WindowWeekly, 95, 10080, 1798000000}}},
		{"odd window", `{"primary":{"used_percent":1,"window_minutes":120,"resets_at":5}}`, true, "", []Window{{"2h", 1, 120, 5}}},
		{"null", `null`, false, "", nil},
		{"no windows", `{"limit_id":"codex","credits":{}}`, false, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, ok := ParseCodex(json.RawMessage(tt.in), ts)
			if ok != tt.ok {
				t.Fatalf("ok = %v", ok)
			}
			if ok && (r.Tool != ToolCodex || r.LimitID != tt.id || r.At != ts.Unix() || !reflect.DeepEqual(r.Windows, tt.want)) {
				t.Fatalf("got %+v", r)
			}
		})
	}
}

func TestRecordKeepsNewestAndWaits(t *testing.T) {
	db := openDB(t)
	now := time.Unix(1_800_000_000, 0)
	reset := now.Add(time.Hour).Unix()
	newer := Reading{Tool: ToolClaude, Via: ViaStatusLine, At: now.Unix(), Windows: []Window{{WindowFiveHour, 92, 300, reset}}}
	older := Reading{Tool: ToolClaude, Via: ViaStatusLine, At: now.Unix() - 60, Windows: []Window{{WindowFiveHour, 10, 300, reset}}}
	if err := Record(db, newer, now); err != nil {
		t.Fatal(err)
	}
	if err := Record(db, older, now); err != nil {
		t.Fatal(err)
	}
	all, err := List(db)
	if err != nil || len(all) != 1 || all[0].Windows[0].UsedPct != 92 {
		t.Fatalf("list = %+v, %v", all, err)
	}
	// A Mac reading of Codex below the threshold, and one of the weekly window over it.
	mac := Reading{Tool: ToolCodex, Source: "d-00000001", LimitID: "codex", Via: ViaCodexLog, At: now.Unix(),
		Windows: []Window{{WindowFiveHour, 50, 300, reset}, {WindowWeekly, 90, 10080, now.Add(48 * time.Hour).Unix()}}}
	if err := Record(db, mac, now); err != nil {
		t.Fatal(err)
	}
	waits, err := Waits(db, now)
	if err != nil || len(waits) != 2 {
		t.Fatalf("waits = %+v, %v", waits, err)
	}
	if w := waits[0]; w.Tool != ToolClaude || w.Window != WindowFiveHour || !w.Until.Equal(time.Unix(reset, 0)) {
		t.Fatalf("claude wait = %+v", w)
	}
	if w := waits[1]; w.Tool != ToolCodex || w.Window != WindowWeekly || w.Source != "d-00000001" {
		t.Fatalf("codex wait = %+v", w)
	}
	// After the reset nothing blocks.
	if _, ok := Blocked(db, ToolClaude, time.Unix(reset, 0)); ok {
		t.Fatal("still blocked at the reset")
	}
	if w, ok := Blocked(db, ToolClaude, now); !ok || w.Text() == "" {
		t.Fatal("claude not blocked")
	}
	local, err := Local(db)
	if err != nil || len(local) != 1 || local[0].Tool != ToolClaude {
		t.Fatalf("local = %+v, %v", local, err)
	}
	if err := Record(db, Reading{Tool: "gemini", At: 1}, now); err == nil {
		t.Fatal("unknown tool stored")
	}
}

func TestStatusFileRoundTrip(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	if err := ImportStatusFile(db, dir, time.Unix(1000, 0)); err != nil { // no file yet
		t.Fatal(err)
	}
	r := Reading{Tool: ToolClaude, Via: ViaStatusLine, At: 100, Windows: []Window{{WindowWeekly, 81, 10080, 999}}}
	if err := WriteStatusFile(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := ImportStatusFile(db, dir, time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	all, err := List(db)
	if err != nil || len(all) != 1 || all[0].Source != "" || all[0].Windows[0].UsedPct != 81 {
		t.Fatalf("imported = %+v, %v", all, err)
	}
}

// A forged or broken reading cannot hold a tool back for long: readings from
// the future are refused, reset times are cut to the window's length after
// the reading (8 days at most), and the owner can clear a reading.
func TestRecordBoundsAndDelete(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tests := []struct {
		name      string
		r         Reading
		wantErr   bool
		wantReset int64
	}{
		{"from the future", Reading{Tool: ToolClaude, Via: ViaStatusLine, At: now.Add(10 * time.Minute).Unix(),
			Windows: []Window{{WindowFiveHour, 95, 300, now.Add(time.Hour).Unix()}}}, true, 0},
		{"small clock drift", Reading{Tool: ToolClaude, Via: ViaStatusLine, At: now.Add(2 * time.Minute).Unix(),
			Windows: []Window{{WindowFiveHour, 95, 300, now.Add(time.Hour).Unix()}}}, false, now.Add(time.Hour).Unix()},
		{"reset beyond the window", Reading{Tool: ToolCodex, Via: ViaCodexLog, At: now.Unix(),
			Windows: []Window{{WindowFiveHour, 95, 300, now.Add(400 * 24 * time.Hour).Unix()}}}, false, now.Add(310 * time.Minute).Unix()},
		{"no window length: 8 days", Reading{Tool: ToolCodex, LimitID: "x", Via: ViaCodexLog, At: now.Unix(),
			Windows: []Window{{"other", 95, 0, now.Add(30 * 24 * time.Hour).Unix()}}}, false, now.Add(MaxResetAhead).Unix()},
		{"window over two weeks", Reading{Tool: ToolCodex, LimitID: "y", Via: ViaCodexLog, At: now.Unix(),
			Windows: []Window{{"other", 95, 60 * 24 * 60, now.Add(time.Hour).Unix()}}}, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openDB(t)
			err := Record(db, tt.r, now)
			if tt.wantErr {
				if !errors.Is(err, ErrImplausible) {
					t.Fatalf("err = %v, want ErrImplausible", err)
				}
				if all, _ := List(db); len(all) != 0 {
					t.Fatalf("stored %+v", all)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			all, _ := List(db)
			if len(all) != 1 || all[0].Windows[0].ResetsAt != tt.wantReset {
				t.Fatalf("stored %+v, want reset %d", all, tt.wantReset)
			}
		})
	}
	// A row stored before the bound existed holds nothing back.
	db := openDB(t)
	if _, err := db.Exec(`INSERT INTO plan_limits (tool, source, limit_id, ts, via, windows) VALUES ('claude', 'd-00000001', '', ?, 'statusline', ?)`,
		now.Unix(), fmt.Sprintf(`[{"name":"five_hour","used_pct":99,"window_min":300,"resets_at":%d}]`, now.Add(90*24*time.Hour).Unix())); err != nil {
		t.Fatal(err)
	}
	if _, ok := Blocked(db, ToolClaude, now); ok {
		t.Fatal("blocked by an implausible stored reset")
	}
	if ok, err := Delete(db, ToolClaude, "d-00000001", ""); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, _ := Delete(db, ToolClaude, "d-00000001", ""); ok {
		t.Fatal("deleted twice")
	}
}

func TestUnixTimeBounds(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		ok   bool
	}{
		{`1800000000`, 1_800_000_000, true},
		{`"1800000000"`, 1_800_000_000, true},
		{`1800000000123`, 1_800_000_000, true}, // milliseconds
		{`1e300`, 0, false},
		{`-5`, 0, false},
		{`"9223372036854775807000"`, 0, false},
	}
	for _, tt := range tests {
		var u unixTime
		err := u.UnmarshalJSON([]byte(tt.in))
		if (err == nil) != tt.ok || (tt.ok && int64(u) != tt.want) {
			t.Errorf("%s = %d, %v", tt.in, u, err)
		}
	}
	// A status line with an absurd resets_at is no reading at all.
	if _, ok, _ := ParseStatusLine([]byte(`{"rate_limits":{"five_hour":{"used_percentage":99,"resets_at":1e300}}}`), time.Unix(1_800_000_000, 0)); ok {
		t.Fatal("absurd resets_at accepted")
	}
}
