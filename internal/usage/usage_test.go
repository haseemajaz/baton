package usage

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"baton/internal/state"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixtureLines(t *testing.T, name string) [][]byte {
	return bytes.SplitAfter(bytes.TrimRight(fixture(t, name), "\n"), []byte("\n"))
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func compress(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func resolveTest(cwd string) string {
	switch {
	case cwd == "/work/work/alpha" || strings.HasPrefix(cwd, "/work/work/alpha/"):
		return "alpha"
	case strings.HasPrefix(cwd, "/work/personal/beta"):
		return "beta"
	}
	return ""
}

// setupSources lays out the fixtures like the real folders: Claude transcript
// plus a nested subagent file, and a zstd Codex rollout.
func setupSources(t *testing.T) Sources {
	t.Helper()
	root := t.TempDir()
	src := Sources{ClaudeDir: filepath.Join(root, "claude"), CodexDir: filepath.Join(root, "codex")}
	writeFile(t, filepath.Join(src.ClaudeDir, "-work-work-alpha", "s-claude-1.jsonl"), fixture(t, "claude.jsonl"))
	sub := `{"type":"assistant","sessionId":"s-claude-1","cwd":"/work/work/alpha","timestamp":"2026-12-10T10:02:00.000Z","uuid":"u-sub","message":{"id":"msg_SUB","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}` + "\n"
	writeFile(t, filepath.Join(src.ClaudeDir, "-work-work-alpha", "s-claude-1", "subagents", "agent-1.jsonl"), []byte(sub))
	writeFile(t, filepath.Join(src.CodexDir, "2026", "12", "11", "rollout-x.jsonl.zst"), compress(t, fixture(t, "codex.jsonl")))
	return src
}

func totals(t *testing.T, db *state.DB) [6]int64 {
	t.Helper()
	var r [6]int64
	err := db.QueryRow(`SELECT count(*), coalesce(sum(input),0), coalesce(sum(output),0), coalesce(sum(cache_write5m),0),
		coalesce(sum(cache_write1h),0), coalesce(sum(cache_read),0) FROM usage`).Scan(&r[0], &r[1], &r[2], &r[3], &r[4], &r[5])
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseClaudeLine(t *testing.T) {
	lines := fixtureLines(t, "claude.jsonl")
	tests := []struct {
		name string
		line []byte
		ok   bool
		want Record
	}{
		{name: "user", line: lines[0]},
		{name: "assistant with usage", line: lines[2], ok: true, want: Record{
			Tool: ToolClaude, Session: "s-claude-1", MsgKey: "msg_A", CWD: "/work/work/alpha", Model: "claude-opus-5-5",
			TS: time.Date(2026, 12, 10, 10, 0, 6, 0, time.UTC), Input: 2, Output: 277, CacheWrite1h: 31518, CacheRead: 19668,
		}},
		{name: "synthetic", line: lines[3]},
		{name: "no cache_creation split falls back to 5m (API default TTL)", line: lines[4], ok: true, want: Record{
			Tool: ToolClaude, Session: "s-claude-1", MsgKey: "msg_B", CWD: "/work/work/alpha/sub",
			Model: "claude-sonnet-4-5-20250929", TS: time.Date(2026, 12, 10, 10, 1, 0, 0, time.UTC),
			Input: 100, Output: 50, CacheWrite5m: 2000, CacheRead: 5000,
		}},
		{name: "summary", line: lines[5]},
		{name: "unknown type", line: lines[6]},
		{name: "truncated", line: lines[2][:len(lines[2])/2]},
		{name: "5m split", ok: true, line: []byte(`{"type":"assistant","sessionId":"s","uuid":"u-9","timestamp":"2026-12-10T10:00:00Z","message":{"model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":2,"cache_creation_input_tokens":30,"cache_read_input_tokens":4,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20}}}}`),
			want: Record{Tool: ToolClaude, Session: "s", MsgKey: "u-9", Model: "claude-opus-5-5", TS: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC),
				Input: 1, Output: 2, CacheWrite5m: 10, CacheWrite1h: 20, CacheRead: 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseClaudeLine(tt.line)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if ok && !got.TS.Equal(tt.want.TS) {
				t.Errorf("ts = %v, want %v", got.TS, tt.want.TS)
			}
			got.TS, tt.want.TS = time.Time{}, time.Time{}
			if ok && got != tt.want {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestParseCodexZstd(t *testing.T) {
	raw := fixture(t, "codex.jsonl")
	dir := t.TempDir()
	zpath := filepath.Join(dir, "rollout-a.jsonl.zst")
	writeFile(t, zpath, compress(t, raw))
	want := []Record{
		{Tool: ToolCodex, Session: "cx-1", MsgKey: "cx-1:4", CWD: "/work/personal/beta", Model: "gpt-5.6-sol",
			TS: time.Date(2026, 12, 11, 9, 0, 4, 0, time.UTC), Input: 25733 - 6400, Output: 190, CacheRead: 6400},
		{Tool: ToolCodex, Session: "cx-1", MsgKey: "cx-1:6", CWD: "/work/personal/beta", Model: "gpt-5.6-sol",
			TS: time.Date(2026, 12, 11, 9, 0, 6, 0, time.UTC), Input: 36675 - 35200, Output: 56, CacheRead: 35200},
	}
	check := func(t *testing.T, got []Record) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %d records, want %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if !got[i].TS.Equal(want[i].TS) {
				t.Errorf("[%d] ts %v", i, got[i].TS)
			}
			g, w := got[i], want[i]
			g.TS, w.TS = time.Time{}, time.Time{}
			if g != w {
				t.Errorf("[%d] got %+v\nwant %+v", i, g, w)
			}
		}
	}
	t.Run("zstd file", func(t *testing.T) {
		p, err := parseCodexFile(zpath)
		if err != nil {
			t.Fatal(err)
		}
		check(t, p.recs)
	})
	t.Run("plain reader", func(t *testing.T) {
		got, err := ParseCodex(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		check(t, got)
	})
	t.Run("truncated zstd keeps parsed records", func(t *testing.T) {
		z := compress(t, raw)
		tpath := filepath.Join(dir, "rollout-t.jsonl.zst")
		writeFile(t, tpath, z[:len(z)-8])
		tp, _ := parseCodexFile(tpath)
		got := tp.recs
		if len(got) > len(want) {
			t.Fatalf("too many records: %d", len(got))
		}
	})
	t.Run("missing session_meta uses file name", func(t *testing.T) {
		p := filepath.Join(dir, "rollout-nometa.jsonl")
		writeFile(t, p, bytes.Join(fixtureLines(t, "codex.jsonl")[1:], nil))
		pp, err := parseCodexFile(p)
		got := pp.recs
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Session != "rollout-nometa" || got[0].MsgKey != "rollout-nometa:4" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("token_count before turn_context gets later model", func(t *testing.T) {
		in := `{"timestamp":"2026-12-11T09:00:00Z","ordinal":0,"type":"session_meta","payload":{"id":"cx-2","cwd":"/x"}}
{"timestamp":"2026-12-11T09:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":5,"cached_input_tokens":1,"output_tokens":1}}}}
{"timestamp":"2026-12-11T09:00:02Z","ordinal":2,"type":"turn_context","payload":{"model":"gpt-5.6-sol"}}
`
		got, err := ParseCodex(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Model != "gpt-5.6-sol" || got[0].MsgKey != "cx-2:2" || got[0].Input != 4 {
			t.Fatalf("got %+v", got) // no ordinal: line number (2) is the key
		}
	})
}

func TestIngestIdempotent(t *testing.T) {
	db := openDB(t)
	src := setupSources(t)
	ctx := context.Background()
	st1, err := Ingest(ctx, db, src, resolveTest)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Files != 3 {
		t.Errorf("files = %d, want 3", st1.Files)
	}
	if len(st1.NewSessions) != 2 {
		t.Errorf("new sessions = %+v, want 2", st1.NewSessions)
	}
	first := totals(t, db)
	if first[0] != 5 { // msg_A, msg_B, msg_SUB, cx-1:4, cx-1:6
		t.Fatalf("rows = %d, want 5", first[0])
	}
	st2, err := Ingest(ctx, db, src, resolveTest)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Files != 0 || st2.Records != 0 || len(st2.NewSessions) != 0 {
		t.Errorf("second ingest = %+v, want nothing new", st2)
	}
	// Force full re-reads: forget file state and touch the Codex file.
	if _, err := db.Exec(`DELETE FROM usage_files`); err != nil {
		t.Fatal(err)
	}
	if _, err := Ingest(ctx, db, src, resolveTest); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db); got != first {
		t.Errorf("after re-ingest totals = %v, want %v", got, first)
	}
	var started, ended int64
	if err := db.QueryRow(`SELECT started, ended FROM sessions WHERE tool='claude' AND session='s-claude-1'`).Scan(&started, &ended); err != nil {
		t.Fatal(err)
	}
	if started != time.Date(2026, 12, 10, 10, 0, 5, 0, time.UTC).Unix() || ended != time.Date(2026, 12, 10, 10, 2, 0, 0, time.UTC).Unix() {
		t.Errorf("session span = %d..%d", started, ended)
	}
}

func TestDedupeStreamedMessage(t *testing.T) {
	db := openDB(t)
	src := setupSources(t)
	if _, err := Ingest(context.Background(), db, src, resolveTest); err != nil {
		t.Fatal(err)
	}
	var n, out int64
	if err := db.QueryRow(`SELECT count(*), sum(output) FROM usage WHERE tool='claude' AND msg_key='msg_A'`).Scan(&n, &out); err != nil {
		t.Fatal(err)
	}
	if n != 1 || out != 277 {
		t.Errorf("msg_A rows = %d output = %d, want 1 row with the final 277", n, out)
	}
}

func TestTruncatedLineSkipped(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	src := Sources{ClaudeDir: dir}
	lines := fixtureLines(t, "claude.jsonl")
	path := filepath.Join(dir, "p", "s.jsonl")
	partial := lines[4][:40]
	writeFile(t, path, append(append([]byte{}, lines[2]...), partial...))
	ctx := context.Background()
	if _, err := Ingest(ctx, db, src, resolveTest); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db)[0]; got != 1 {
		t.Fatalf("rows after partial = %d, want 1", got)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(lines[4][40:]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	st, err := Ingest(ctx, db, src, resolveTest)
	if err != nil {
		t.Fatal(err)
	}
	got := totals(t, db)
	if got[0] != 2 || st.Records != 1 {
		t.Fatalf("after completion rows = %d (stats %+v), want 2 rows, 1 new", got[0], st)
	}
	if got[1] != 102 {
		t.Errorf("input sum = %d, want 102", got[1])
	}
}

func TestShrunkFileRestarts(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "p", "s.jsonl")
	writeFile(t, path, fixture(t, "claude.jsonl"))
	ctx := context.Background()
	if _, err := Ingest(ctx, db, Sources{ClaudeDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, fixtureLines(t, "claude.jsonl")[4])
	if _, err := Ingest(ctx, db, Sources{ClaudeDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db)[0]; got != 2 {
		t.Errorf("rows = %d, want 2", got)
	}
}

func TestHugeLine(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	big := strings.Repeat("x", 3<<20)
	line := `{"type":"assistant","sessionId":"s","cwd":"/a","timestamp":"2026-12-10T10:00:00Z","uuid":"u","message":{"id":"m-big","model":"claude-opus-5-5","content":[{"type":"text","text":"` + big + `"}],"usage":{"input_tokens":7,"output_tokens":1}}}` + "\n"
	writeFile(t, filepath.Join(dir, "p", "s.jsonl"), []byte(line+string(fixtureLines(t, "claude.jsonl")[4])))
	if _, err := Ingest(context.Background(), db, Sources{ClaudeDir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db); got[0] != 2 || got[1] != 107 {
		t.Errorf("totals = %v, want 2 rows, input 107", got)
	}
}

func TestMissingSourcesAreFine(t *testing.T) {
	db := openDB(t)
	st, err := Ingest(context.Background(), db, Sources{ClaudeDir: filepath.Join(t.TempDir(), "nope")}, nil)
	if err != nil || st.Files != 0 {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestUnassignedProject(t *testing.T) {
	db := openDB(t)
	src := setupSources(t)
	resolveAlphaOnly := func(cwd string) string {
		if strings.HasPrefix(cwd, "/work/work/alpha") {
			return "alpha"
		}
		return ""
	}
	if _, err := Ingest(context.Background(), db, src, resolveAlphaOnly); err != nil {
		t.Fatal(err)
	}
	rows, err := SummarizeWith(db, epoch, "project", SeedPrices())
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]Row{}
	for _, r := range rows {
		keys[r.Key] = r
	}
	un, ok := keys[Unassigned]
	if !ok || len(rows) != 2 {
		t.Fatalf("rows = %+v, want alpha and %s", rows, Unassigned)
	}
	if un.Sessions != 1 || un.Unpriced != (19333+190+6400)+(1475+56+35200) || un.USD != 0 {
		t.Errorf("unassigned = %+v", un)
	}
	var proj string
	if err := db.QueryRow(`SELECT project_id FROM sessions WHERE tool='codex'`).Scan(&proj); err != nil || proj != "" {
		t.Errorf("codex session project = %q (%v)", proj, err)
	}
}

func TestCostKnownAndUnknown(t *testing.T) {
	p := SeedPrices()
	tests := []struct {
		name  string
		r     Record
		usd   float64
		known bool
	}{
		{"opus 5.5 all kinds", Record{Model: "claude-opus-5-5", Input: 1e6, Output: 1e6, CacheWrite5m: 1e6, CacheWrite1h: 1e6, CacheRead: 1e6}, 4 + 20 + 5 + 8 + 0.2, true},
		{"longest prefix beats opus-5", Record{Model: "claude-opus-5-5-20261201", Input: 1e6}, 4, true},
		{"opus 5", Record{Model: "claude-opus-5", CacheRead: 1e6}, 0.5, true},
		{"dated sonnet 4", Record{Model: "claude-sonnet-4-5-20250929", Output: 2e6}, 30, true},
		{"haiku 5.5 derived write", Record{Model: "claude-haiku-5-5", CacheWrite1h: 1e6, CacheWrite5m: 1e6}, 0.2 + 0.125, true},
		{"fable", Record{Model: "claude-fable-5-2", Input: 1e6, CacheRead: 1e6}, 8.2, true},
		{"codex unknown", Record{Model: "gpt-5.6-sol", Input: 1e6}, 0, false},
		{"no entry", Record{Model: "mystery-1", Input: 1e6}, 0, false},
		{"empty model", Record{Input: 1e6}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usd, known := Cost(tt.r, p)
			if known != tt.known || math.Abs(usd-tt.usd) > 1e-9 {
				t.Errorf("Cost = %v, %v; want %v, %v", usd, known, tt.usd, tt.known)
			}
		})
	}
}

func TestLoadPrices(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "prices.toml")
	seeded, err := LoadPrices(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("seed not written: %v", err)
	}
	again, err := LoadPrices(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(seeded) {
		t.Fatalf("reload has %d entries, want %d", len(again), len(seeded))
	}
	for k, v := range seeded {
		if again[k] != v {
			t.Errorf("%s: reload %+v, seed %+v", k, again[k], v)
		}
	}
	custom := filepath.Join(dir, "custom.toml")
	writeFile(t, custom, []byte("[models.\"gpt-5\"]\nin = 1.0\nout = 8.0\n\n[models.\"claude-x\"]\nin = 2.0\nknown = false\n"))
	p, err := LoadPrices(custom)
	if err != nil {
		t.Fatal(err)
	}
	if got := p["gpt-5"]; got != (Price{In: 1, Out: 8, Write5m: 1.25, Write1h: 2, Read: 0.1, Known: true}) {
		t.Errorf("gpt-5 = %+v", got)
	}
	if p["claude-x"].Known {
		t.Error("explicit known=false ignored")
	}
	writeFile(t, custom, []byte("[models\nbroken"))
	if _, err := LoadPrices(custom); err == nil {
		t.Error("broken toml: want error")
	}
}

func TestSummarizeByProject(t *testing.T) {
	db := openDB(t)
	if _, err := Ingest(context.Background(), db, setupSources(t), resolveTest); err != nil {
		t.Fatal(err)
	}
	rows, err := SummarizeWith(db, epoch, "project", SeedPrices())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Key != "alpha" || rows[1].Key != "beta" {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	// msg_A opus-5-5 (1h write) + msg_B sonnet-4 (5m write, no split) + msg_SUB haiku-4-5
	wantUSD := (2*4+277*20+31518*8+19668*0.2)/1e6 + (100*3+50*15+2000*3.75+5000*0.3)/1e6 + (10*1+20*5)/1e6
	if math.Abs(a.USD-wantUSD) > 1e-9 || a.Input != 112 || a.Output != 347 || a.CacheWrite != 33518 ||
		a.CacheRead != 24668 || a.Sessions != 1 || a.Unpriced != 0 {
		t.Errorf("alpha = %+v, want USD %v", a, wantUSD)
	}
	if b := rows[1]; b.USD != 0 || b.Unpriced == 0 || b.Input != 19333+1475 {
		t.Errorf("beta = %+v", b)
	}
	for _, by := range []string{"model", "tool", "day"} {
		rs, err := SummarizeWith(db, epoch, by, SeedPrices())
		if err != nil || len(rs) == 0 {
			t.Errorf("by %s: %v %v", by, rs, err)
		}
	}
	if _, err := SummarizeWith(db, epoch, "nope", SeedPrices()); err == nil {
		t.Error("unknown grouping: want error")
	}
	future, err := SummarizeWith(db, time.Now().Add(24*time.Hour*365*10), "project", SeedPrices())
	if err != nil || len(future) != 0 {
		t.Errorf("since filter: %v %v", future, err)
	}
}

func TestTopSessions(t *testing.T) {
	db := openDB(t)
	if _, err := Ingest(context.Background(), db, setupSources(t), resolveTest); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir()) // public variant seeds prices under HOME
	top, err := TopSessions(db, epoch, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 2 {
		t.Fatalf("top = %+v", top)
	}
	c := top[0]
	if c.Tool != ToolClaude || c.Project != "alpha" || c.Turns != 3 || c.Model == "" ||
		c.MaxContext != 2+31518+19668 || c.AvgContext != (51188+7100+10)/3 || c.USD <= 0 {
		t.Errorf("claude session = %+v", c)
	}
	if x := top[1]; x.Tool != ToolCodex || x.USD != 0 || x.Turns != 2 || x.MaxContext != 36675 {
		t.Errorf("codex session = %+v", x)
	}
	one, err := TopSessions(db, epoch, 1)
	if err != nil || len(one) != 1 {
		t.Errorf("limit: %v %v", one, err)
	}
	if _, err := Summarize(db, epoch, "tool"); err != nil {
		t.Errorf("Summarize: %v", err)
	}
}

func TestIngestActiveCodexZstd(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "2026", "12", "11", "rollout-live.jsonl.zst")
	z := compress(t, fixture(t, "codex.jsonl"))
	writeFile(t, path, z[:len(z)-8]) // session still being written
	ctx := context.Background()
	if _, err := Ingest(ctx, db, Sources{CodexDir: dir}, nil); err != nil {
		t.Fatalf("truncated stream should not fail ingest: %v", err)
	}
	writeFile(t, path, z)
	st, err := Ingest(ctx, db, Sources{CodexDir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := totals(t, db)[0]; got != 2 || st.Files != 1 {
		t.Errorf("rows = %d files = %d, want 2 rows from 1 re-read file", got, st.Files)
	}
}

func TestTopSessionsMajorityProject(t *testing.T) {
	db := openDB(t)
	ts := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).Unix()
	for i, proj := range []string{"alpha", "alpha", "beta"} {
		if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude','s1',?,?,?,?,10)`,
			fmt.Sprint("m", i), proj, "claude-opus-5-5", ts); err != nil {
			t.Fatal(err)
		}
	}
	top, err := TopSessionsWith(db, epoch, 5, SeedPrices())
	if err != nil || len(top) != 1 {
		t.Fatalf("top = %+v, %v", top, err)
	}
	if top[0].Project != "alpha" || top[0].Turns != 3 || top[0].Model != "claude-opus-5-5" {
		t.Errorf("got %+v, want majority project alpha", top[0])
	}
}

func TestSessionUSD(t *testing.T) {
	db := openDB(t)
	for i, r := range []struct {
		tool, session, model string
		in, out              int64
	}{
		{"claude", "s1", "claude-opus-5-5", 1_000_000, 0}, // $4
		{"claude", "s1", "claude-opus-5-5", 0, 100_000},   // $2
		{"claude", "s1", "mystery-model", 1_000_000, 0},   // row, no price
		{"claude", "s2", "claude-opus-5-5", 1_000_000, 0}, // other session
		{"codex", "s1", "gpt-5", 1_000_000, 0},            // other tool
	} {
		if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, model, ts, input, output) VALUES (?,?,?,?,0,?,?)`,
			r.tool, r.session, fmt.Sprint("m", i), r.model, r.in, r.out); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		tool, session string
		usd           float64
		rows          int
	}{
		{"claude", "s1", 6, 3},
		{"claude", "s2", 4, 1},
		{"codex", "s1", 0, 1},
		{"claude", "none", 0, 0},
	}
	for _, tc := range tests {
		usd, rows, err := SessionUSD(db, tc.tool, tc.session, SeedPrices())
		if err != nil || rows != tc.rows || math.Abs(usd-tc.usd) > 1e-9 {
			t.Errorf("SessionUSD(%s, %s) = %v, %d, %v; want %v, %d", tc.tool, tc.session, usd, rows, err, tc.usd, tc.rows)
		}
	}
}
