package usage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// codexRepeatFixture mimics a real rollout: Codex re-emits token_count (for
// example on rate-limit updates) with an unchanged total_token_usage and the
// previous last_token_usage, and some events carry only the total.
const codexRepeatFixture = `{"timestamp":"2026-12-11T09:00:00Z","ordinal":0,"type":"session_meta","payload":{"id":"cx-r","cwd":"/x"}}
{"timestamp":"2026-12-11T09:00:01Z","ordinal":1,"type":"turn_context","payload":{"model":"gpt-5.6-sol"}}
{"timestamp":"2026-12-11T09:00:02Z","ordinal":2,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":0,"output_tokens":10},"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":0,"output_tokens":10}}}}
{"timestamp":"2026-12-11T09:00:03Z","ordinal":3,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":0,"output_tokens":10},"last_token_usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":0,"output_tokens":10}},"rate_limits":{"primary":{"used_percent":3}}}}
{"timestamp":"2026-12-11T09:00:04Z","ordinal":4,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":190,"cache_write_input_tokens":0,"output_tokens":30}}}}
{"timestamp":"2026-12-11T09:00:05Z","ordinal":5,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":190,"cache_write_input_tokens":0,"output_tokens":30}}}}
{"timestamp":"2026-12-11T09:00:06Z","ordinal":6,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":350,"cached_input_tokens":200,"cache_write_input_tokens":0,"output_tokens":35},"last_token_usage":{"input_tokens":50,"cached_input_tokens":10,"cache_write_input_tokens":0,"output_tokens":5}}}}
{"timestamp":"2026-12-11T09:00:07Z","ordinal":7,"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":7,"cached_input_tokens":2,"cache_write_input_tokens":0,"output_tokens":1}}}}
`

func TestParseCodexSkipsRepeatedTotals(t *testing.T) {
	got, err := ParseCodex(strings.NewReader(codexRepeatFixture))
	if err != nil {
		t.Fatal(err)
	}
	type tok struct {
		key                    string
		input, output, cacheRd int64
	}
	want := []tok{
		{"cx-r:2", 60, 10, 40},  // first event
		{"cx-r:4", 50, 20, 150}, // no last: derived total - prevTotal (200-150 / 20 / 150)
		{"cx-r:6", 40, 5, 10},   // has last
		{"cx-r:7", 5, 1, 2},     // no total at all: last is trusted
	}
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := tok{got[i].MsgKey, got[i].Input, got[i].Output, got[i].CacheRead}
		if g != w {
			t.Errorf("[%d] got %+v want %+v", i, g, w)
		}
	}
}

func TestIngestCodexDropsStoredRepeats(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "2026", "12", "11", "rollout-r.jsonl.zst")
	writeFile(t, path, compress(t, []byte(codexRepeatFixture)))
	// Rows an older parser stored for the repeated events.
	for _, k := range []string{"cx-r:3", "cx-r:5"} {
		if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, ts, input) VALUES ('codex','cx-r',?,0,999)`, k); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Ingest(context.Background(), db, Sources{CodexDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db); got[0] != 4 || got[1] != 60+50+40+5 {
		t.Errorf("rows/input = %d/%d, want 4/155", got[0], got[1])
	}
}
