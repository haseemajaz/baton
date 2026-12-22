package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/runlog"
	"baton/internal/satellite"
)

const logRun = "r-1700000000-0a1b2c"

func addRun(t *testing.T, s *Server, p projects.Project, id, item, branch, state, summary, worktree string, started time.Time) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, summary)
		VALUES (?, ?, ?, 'claude', 'sonnet', 's', ?, 'main', ?, ?, ?, ?)`, id, p.ID, item, branch, worktree, state, started.Unix(), summary); err != nil {
		t.Fatal(err)
	}
}

func localLog(t *testing.T, s *Server, id, body string) {
	t.Helper()
	s.Cfg.DataDir = t.TempDir()
	dir := filepath.Join(s.Cfg.DataDir, "runs", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, runlog.FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func getLog(t *testing.T, s *Server, query string) runLogJSON {
	t.Helper()
	rec := do(t, s.Handler(), "GET", "/api/runs/"+logRun+"/log"+query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
	}
	if rec.Body.Len() > 64<<10 {
		t.Fatalf("%s: a response of %d bytes", query, rec.Body.Len())
	}
	var v runLogJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRunLogFollows(t *testing.T) {
	s, p := newServer(t)
	addRun(t, s, p, logRun, "T-1", "baton/T-1", dispatch.StateRunning, "", "/wt", time.Now())
	if v := getLog(t, s, ""); !v.Missing || !v.Running || v.More || len(v.Lines) != 0 {
		t.Fatalf("no log yet = %+v", v)
	}
	token := strings.Repeat("aB3", 12)
	localLog(t, s, logRun, `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"export FORGEJO_TOKEN=`+token+`"}}]}}`+
		"\nthe stored value is plain-stored-value\n{\"type\":\"assi")
	s.LogSecrets = func() ([]string, error) { return []string{"plain-stored-value"}, nil }
	v := getLog(t, s, "")
	if len(v.Lines) != 2 || v.Lines[0].Kind != runlog.KindTool || v.Lines[0].Text != "Bash: export FORGEJO_TOKEN=***" ||
		v.Lines[1].Text != "the stored value is ***" || v.Next >= v.Size {
		t.Fatalf("first = %+v", v)
	}
	// Only a line still being written is left: no progress, so the page waits instead of asking at once.
	v = getLog(t, s, "?offset="+num(v.Next))
	if len(v.Lines) != 0 || v.More || !v.Running {
		t.Fatalf("waiting = %+v", v)
	}
	if _, err := s.DB.Exec(`UPDATE runs SET state = 'failed' WHERE id = ?`, logRun); err != nil {
		t.Fatal(err)
	}
	if v = getLog(t, s, "?offset="+num(v.Next)); len(v.Lines) != 1 || v.Running || v.More || v.Next != v.Size {
		t.Fatalf("ended = %+v", v)
	}
}

func num(n int64) string { return strconv.FormatInt(n, 10) }

func TestRunLogIsBoundedAndComplete(t *testing.T) {
	s, p := newServer(t)
	addRun(t, s, p, logRun, "T-1", "baton/T-1", dispatch.StateReview, "", "/wt", time.Now())
	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("<&>", 1000) + `"}]}}` + "\n"
	localLog(t, s, logRun, strings.Repeat(line, 150)) // over the tail's bound
	v := getLog(t, s, "")
	if !v.Earlier || !v.More {
		t.Fatalf("tail: earlier %v, more %v", v.Earlier, v.More)
	}
	for _, from := range []string{num(v.Next), "0"} {
		n, calls := 0, 0
		for off, more := from, true; more; calls++ {
			if calls > 100 {
				t.Fatal("never ends")
			}
			got := getLog(t, s, "?offset="+off)
			n, off, more = n+len(got.Lines), num(got.Next), got.More
			if !more && got.Next != got.Size {
				t.Fatalf("stopped at %d of %d", got.Next, got.Size)
			}
		}
		if from == "0" && n != 150 {
			t.Fatalf("%d lines from the start", n)
		}
	}
}

func TestRunLogRefusals(t *testing.T) {
	s, p := newServer(t)
	addRun(t, s, p, logRun, "T-1", "baton/T-1", dispatch.StateRunning, "", "/wt", time.Now())
	localLog(t, s, logRun, "hello\n")
	for path, code := range map[string]int{
		"/api/runs/" + logRun + "/log":            http.StatusOK,
		"/api/runs/" + logRun + "/log?offset=-1":  http.StatusBadRequest,
		"/api/runs/" + logRun + "/log?offset=abc": http.StatusBadRequest,
		"/api/runs/nope/log":                      http.StatusBadRequest,
		"/api/runs/..%2F..%2Fetc/log":             http.StatusBadRequest,
		"/api/runs/r-1700000000-ffffff/log":       http.StatusNotFound,
	} {
		if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != code {
			t.Errorf("%s: %d, want %d (%s)", path, rec.Code, code, rec.Body)
		}
	}
	// A link in place of the log is not followed, and the answer names no path.
	log := filepath.Join(s.Cfg.DataDir, "runs", logRun, runlog.FileName)
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(p.Path, "BACKLOG.md"), log); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s.Handler(), "GET", "/api/runs/"+logRun+"/log", "")
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), s.Cfg.DataDir) || strings.Contains(rec.Body.String(), "Write tests") {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
}

type logRemote struct {
	fakeRemote
	features []string
	chunk    runlog.Chunk
	logErr   error
	featErr  error
	asked    []string
}

func (l *logRemote) Features(ctx context.Context) ([]string, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return l.features, l.featErr
}
func (l *logRemote) RunLog(_ context.Context, id string, _ int64) (runlog.Chunk, error) {
	l.asked = append(l.asked, id)
	return l.chunk, l.logErr
}

func TestRunLogServerRole(t *testing.T) {
	s, p := newServer(t)
	fixedNow(s, time.Now())
	serverRole(t, s)
	s.Cfg.Server.AgentHome = t.TempDir()
	addRun(t, s, p, logRun, "T-1", "baton/T-1", dispatch.StateRunning, "", filepath.Join(s.Cfg.Server.AgentHome, "work", logRun, "repo"), time.Now())
	rem := &logRemote{features: []string{dispatch.FeatureRunLog}, chunk: runlog.Chunk{Data: []byte("from the runner\n"), Next: 16, Size: 16}}
	s.Dispatcher = &dispatch.Dispatcher{DB: s.DB, Cfg: s.Cfg, Remote: rem}
	path := "/api/runs/" + logRun + "/log"

	// A device token, a service identity or no login: refused before anything is read.
	for name, id := range map[string]func(*http.Request) (string, bool){"none": nil, "not the owner": func(*http.Request) (string, bool) { return "", false }} {
		s.Identity = id
		if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != http.StatusForbidden || len(rem.asked) != 0 {
			t.Fatalf("%s: %d, runner asked %v", name, rec.Code, rem.asked)
		}
	}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	if v := getLog(t, s, ""); len(v.Lines) != 1 || v.Lines[0].Text != "from the runner" || rem.asked[0] != logRun {
		t.Fatalf("log = %+v, asked %v", v, rem.asked)
	}
	rem.logErr = errors.New("dial unix /run/secret-path: refused")
	if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "secret-path") {
		t.Fatalf("runner down: %d %s", rec.Code, rec.Body)
	}
	rem.features, rem.featErr = nil, errors.New("dial unix /run/secret-path: refused")
	if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("a runner that is down is not an old one: %d %s", rec.Code, rec.Body)
	}
	rem.featErr = nil
	if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("old runner: %d %s", rec.Code, rec.Body)
	}
	s.Dispatcher.Remote = &fakeRemote{}
	if rec := do(t, s.Handler(), "GET", path, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a remote without logs: %d %s", rec.Code, rec.Body)
	}
}

// A Mac's run says where its log is; a run the server may not show looks like one that does not exist.
func TestRunLogOfASatellite(t *testing.T) {
	e := newMacEnv(t)
	put := func(kind string, v any) {
		b, _ := json.Marshal(v)
		storeSat(t, e.s.DB, e.device, satellite.BatchItem{Kind: kind, Payload: b}, e.now)
	}
	put(satellite.KindRun, satellite.RunPayload{ProjectID: "shop-1", ItemID: "T-2", RunID: "r-1700000000-aaaaaa", State: "review", Started: e.now.Unix()})
	put(satellite.KindProject, satellite.ProjectPayload{ProjectID: "hidden-1", Name: "hidden", Profile: "yonder", Home: "mac", Work: true})
	put(satellite.KindRun, satellite.RunPayload{ProjectID: "hidden-1", ItemID: "T-9", RunID: "r-1700000000-bbbbbb", State: "review", Summary: "hidden work", Started: e.now.Unix()})
	rec := do(t, e.s.Handler(), "GET", "/api/runs/r-1700000000-aaaaaa/log", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "is on Mac") {
		t.Fatalf("mac run: %d %s", rec.Code, rec.Body)
	}
	hidden := do(t, e.s.Handler(), "GET", "/api/runs/r-1700000000-bbbbbb/log", "")
	absent := do(t, e.s.Handler(), "GET", "/api/runs/r-1700000000-cccccc/log", "")
	if hidden.Code != http.StatusNotFound || hidden.Body.String() != absent.Body.String() {
		t.Fatalf("hidden run: %d %s", hidden.Code, hidden.Body)
	}
	// The search covers what the Mac reported, titles included, under the board's project id; never the hidden run.
	for q, want := range map[string]int{"export": 2, "add export": 2, "shop": 2, "hidden": 0, "csv": 1} {
		runs := list(t, getJSON(t, e.s.Handler(), "/api/runs?q="+url.QueryEscape(q))["runs"])
		if len(runs) != want {
			t.Errorf("q=%q: %d runs, want %d", q, len(runs), want)
		}
		for _, r := range runs {
			if obj(r)["board_project"] != e.pid || obj(r)["title"] != "Add export" {
				t.Errorf("q=%q: %v", q, r)
			}
		}
	}
}

func TestRunHistorySearch(t *testing.T) {
	s, p := newServer(t) // T-1 "Write tests" is on the board
	now := time.Now()
	add := func(id, item, branch, summary string, ago time.Duration) {
		addRun(t, s, p, id, item, branch, dispatch.StateMerged, summary, "/wt", now.Add(-ago))
	}
	add("r-1-aa", "T-1", "baton/T-1", "Covered the parser", time.Hour)
	add("r-2-bb", "T-20", "baton/T-20-rate-limits", "Uses 100% of the_budget", 2*time.Hour)
	add("r-3-cc", "T-21", "baton/T-21", `Quote ' and \ and 1000 of theXbudget`, 3*time.Hour)
	add("r-5-ee", "T-22", "baton/T-22", "Čeština v nabídce", 4*time.Hour)
	add("r-4-dd", "T-1", "baton/T-1", "An old run", 40*24*time.Hour)
	for _, tc := range []struct {
		q     string
		extra string
		want  []string
	}{
		{"", "", []string{"r-1-aa", "r-2-bb", "r-3-cc", "r-5-ee"}},
		{"čeština", "", []string{"r-5-ee"}},
		{"ČEŠTINA NABÍDCE", "", []string{"r-5-ee"}},
		{"parser", "", []string{"r-1-aa"}},
		{"PARSER covered", "", []string{"r-1-aa"}},
		{"parser limits", "", nil},
		{"write tests", "", []string{"r-1-aa"}}, // the item's title
		{"write tests", "&since=60d", []string{"r-1-aa", "r-4-dd"}},
		{"t-2", "", []string{"r-2-bb", "r-3-cc", "r-5-ee"}},
		{"rate-limits", "", []string{"r-2-bb"}},
		{"alpha", "", []string{"r-1-aa", "r-2-bb", "r-3-cc", "r-5-ee"}}, // the project's name
		{"alpha", "&limit=2", []string{"r-1-aa", "r-2-bb"}},
		{"100%", "", []string{"r-2-bb"}},
		{"%", "", []string{"r-2-bb"}},
		{"the_budget", "", []string{"r-2-bb"}},
		{`\`, "", []string{"r-3-cc"}},
		{`'`, "", []string{"r-3-cc"}},
		{`') OR 1=1 --`, "", nil},
	} {
		t.Run(tc.q+tc.extra, func(t *testing.T) {
			var got []string
			for _, r := range list(t, getJSON(t, s.Handler(), "/api/runs?q="+url.QueryEscape(tc.q)+tc.extra)["runs"]) {
				got = append(got, obj(r)["id"].(string))
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	for _, q := range []string{strings.Repeat("a", 201), "a b c d e f g h i"} {
		if rec := do(t, s.Handler(), "GET", "/api/runs?q="+url.QueryEscape(q), ""); rec.Code != http.StatusBadRequest {
			t.Errorf("q of %d bytes: %d", len(q), rec.Code)
		}
	}
}

func TestConnectorSecrets(t *testing.T) {
	creds := credentials.NewMemory()
	name, err := connectors.SecretFor("telegram")
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.Set(name, "stored-value"); err != nil {
		t.Fatal(err)
	}
	if got, err := ConnectorSecrets(creds)(); err != nil || len(got) != 1 || got[0] != "stored-value" {
		t.Fatalf("got %d values, %v", len(got), err)
	}
	if got, err := ConnectorSecrets(brokenStore{creds})(); err == nil {
		t.Fatalf("an unreadable secret gave %d values and no error", len(got))
	}
}

type brokenStore struct{ credentials.Store }

func (brokenStore) Get(string) (string, error) {
	return "", errors.New("permission denied: /etc/secret-path")
}

// Without the stored secrets nothing can be masked, so nothing is shown.
func TestRunLogRefusedWithoutItsSecrets(t *testing.T) {
	s, p := newServer(t)
	addRun(t, s, p, logRun, "T-1", "baton/T-1", dispatch.StateRunning, "", "/wt", time.Now())
	localLog(t, s, logRun, "hello\n")
	s.LogSecrets = ConnectorSecrets(brokenStore{credentials.NewMemory()})
	rec := do(t, s.Handler(), "GET", "/api/runs/"+logRun+"/log", "")
	if body := rec.Body.String(); rec.Code != http.StatusServiceUnavailable || strings.Contains(body, "hello") || strings.Contains(body, "secret-path") {
		t.Fatalf("%d %s", rec.Code, body)
	}
}

// The search reads runs in pages; a match on a later page is found, and none is given twice.
func TestRunHistorySearchPages(t *testing.T) {
	s, p := newServer(t)
	now := time.Now()
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2*runSearchPage + 3 {
		sum := "filler"
		if i%runSearchPage == 0 {
			sum = "Příliš ďábelské ódy"
		}
		// Many runs in the same second: the page boundary falls between them.
		if _, err := tx.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, summary)
			VALUES (?, ?, 'T-1', 'claude', 'sonnet', 's', 'b', 'main', '/wt', 'failed', ?, ?)`, "r-9-"+strconv.FormatInt(int64(0x10000+i), 16), p.ID, now.Unix()-int64(i/700), sum); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range list(t, getJSON(t, s.Handler(), "/api/runs?q="+url.QueryEscape("ĎÁBELSKÉ ÓDY"))["runs"]) {
		seen[obj(r)["id"].(string)] = true
	}
	if len(seen) != 3 {
		t.Fatalf("found %d of 3", len(seen))
	}
}
