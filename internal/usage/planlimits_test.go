package usage

import (
	"context"
	"path/filepath"
	"testing"

	"baton/internal/planlimits"
)

// The latest rate_limits of a rollout become this machine's Codex reading,
// also from a token_count without usage and a repeated one.
func TestIngestRecordsCodexPlanLimits(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	body := `{"timestamp":"2026-12-11T09:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"id":"cx-9","cwd":"/w"}}
{"timestamp":"2026-12-11T09:00:01.000Z","ordinal":1,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":10,"output_tokens":1},"last_token_usage":{"input_tokens":10,"output_tokens":1}},"rate_limits":{"limit_id":"codex","primary":{"used_percent":14.0,"window_minutes":300,"resets_at":1797624962}}}}
{"timestamp":"2026-12-11T09:00:02.000Z","ordinal":2,"type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"limit_id":"codex","primary":{"used_percent":20.0,"window_minutes":300,"resets_at":1797624962},"secondary":{"used_percent":16.0,"window_minutes":10080,"resets_at":1798000000}}}}
`
	writeLog(t, filepath.Join(dir, "2026", "12", "11", "rollout-2026-12-11T09-00-00-cx-9.jsonl"), body)
	if _, err := Ingest(context.Background(), db, Sources{CodexDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := planlimits.List(db)
	if err != nil || len(got) != 1 {
		t.Fatalf("readings = %+v, %v", got, err)
	}
	r := got[0]
	if r.Tool != planlimits.ToolCodex || r.Source != "" || r.LimitID != "codex" || len(r.Windows) != 2 ||
		r.Windows[0].UsedPct != 20 || r.Windows[1].Name != planlimits.WindowWeekly {
		t.Fatalf("reading = %+v", r)
	}
}
