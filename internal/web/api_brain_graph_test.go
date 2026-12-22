package web

import (
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const keysGraph = "nodes edges folders total_nodes capped limit not_downloaded archive built"
const keysGraphNode = "path title folder links_out links_in project_id project_name updated"

func writeNote(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBrainGraph(t *testing.T) {
	s, p := newServer(t)
	root := s.Vault.Root
	// newServer wrote 02_Projects/Alpha.md (the project's brain note).
	writeNote(t, root, "02_Projects/Alpha.md", "# Alpha\n\n## Status\nRunning. See [[Alex]] and [[Nowhere]].\n")
	writeNote(t, root, "01_Context/Alex.md", "About [[Alpha|the project]], [[06_Knowledge/Go#Tests]].\n")
	writeNote(t, root, "06_Knowledge/Go.md", "secret body text that must never leave the server\n")
	writeNote(t, root, "09_Archive/Chats/Chat.md", "talked about [[Alpha]]\n")

	h := s.Handler()
	m := getJSON(t, h, "/api/brain/graph")
	wantKeys(t, "graph", m, keysGraph)
	if m["capped"] != false || m["archive"] != false || m["total_nodes"] != 3.0 || m["limit"] != 1500.0 {
		t.Fatalf("header = %v", m)
	}
	nodes := list(t, m["nodes"])
	if len(nodes) != 3 {
		t.Fatalf("nodes = %v", nodes)
	}
	byPath := map[string]map[string]any{}
	idx := map[string]int{}
	for i, n := range nodes {
		wantKeys(t, "node", n, keysGraphNode)
		byPath[obj(n)["path"].(string)] = obj(n)
		idx[obj(n)["path"].(string)] = i
	}
	alpha := byPath["02_Projects/Alpha.md"]
	if alpha["title"] != "Alpha" || alpha["folder"] != "02_Projects" || alpha["project_id"] != p.ID || alpha["project_name"] != "alpha" ||
		alpha["links_out"] != 1.0 || alpha["links_in"] != 1.0 || alpha["updated"] == "" {
		t.Fatalf("alpha = %v", alpha)
	}
	if alex := byPath["01_Context/Alex.md"]; alex["project_id"] != nil || alex["links_out"] != 2.0 || alex["links_in"] != 1.0 {
		t.Fatalf("alex = %v", alex)
	}
	want := map[[2]int]bool{
		{idx["02_Projects/Alpha.md"], idx["01_Context/Alex.md"]}: true,
		{idx["01_Context/Alex.md"], idx["02_Projects/Alpha.md"]}: true,
		{idx["01_Context/Alex.md"], idx["06_Knowledge/Go.md"]}:   true,
	}
	edges := list(t, m["edges"])
	if len(edges) != len(want) {
		t.Fatalf("edges = %v", edges)
	}
	for _, e := range edges {
		pair := list(t, e)
		if !want[[2]int{int(pair[0].(float64)), int(pair[1].(float64))}] {
			t.Fatalf("unexpected edge %v", e)
		}
	}
	folders := list(t, m["folders"])
	if len(folders) != 3 || obj(folders[0])["name"] != "01_Context" || obj(folders[0])["notes"] != 1.0 {
		t.Fatalf("folders = %v", folders)
	}
	if rec := do(t, h, "GET", "/api/brain/graph", ""); containsAny(rec.Body.String(), "secret body text", "Running.") {
		t.Fatalf("a note body leaked into the graph: %s", rec.Body)
	}

	// The archive only with the toggle.
	ma := getJSON(t, h, "/api/brain/graph?archive=1")
	if ma["archive"] != true || ma["total_nodes"] != 4.0 || len(list(t, ma["edges"])) != 4 {
		t.Fatalf("archive graph = %v", ma)
	}
	if mb := getJSON(t, h, "/api/brain/graph?archive=0"); mb["total_nodes"] != 3.0 {
		t.Fatalf("archive=0 = %v", mb)
	}
}

func TestBrainGraphEmptyVault(t *testing.T) {
	s, _ := newServer(t)
	if err := os.Remove(filepath.Join(s.Vault.Root, "02_Projects", "Alpha.md")); err != nil {
		t.Fatal(err)
	}
	m := getJSON(t, s.Handler(), "/api/brain/graph")
	if len(list(t, m["nodes"])) != 0 || len(list(t, m["edges"])) != 0 || len(list(t, m["folders"])) != 0 || m["total_nodes"] != 0.0 {
		t.Fatalf("empty vault = %v", m)
	}
}

func TestBrainGraphCap(t *testing.T) {
	s, p := newServer(t)
	for i := 0; i < maxGraphNodes+20; i++ {
		writeNote(t, s.Vault.Root, fmt.Sprintf("06_Knowledge/n%04d.md", i), "[[hub]]\n")
	}
	writeNote(t, s.Vault.Root, "06_Knowledge/hub.md", "")
	m := getJSON(t, s.Handler(), "/api/brain/graph")
	nodes := list(t, m["nodes"])
	if m["capped"] != true || len(nodes) != maxGraphNodes || m["total_nodes"] != float64(maxGraphNodes+22) {
		t.Fatalf("capped=%v nodes=%d total=%v", m["capped"], len(nodes), m["total_nodes"])
	}
	var hub, proj bool
	for _, n := range nodes {
		switch obj(n)["path"] {
		case "06_Knowledge/hub.md":
			hub = true
			if obj(n)["links_in"] != float64(maxGraphNodes-2) {
				t.Fatalf("hub in-count must cover what is returned: %v", obj(n)["links_in"])
			}
		case "02_Projects/Alpha.md":
			proj = obj(n)["project_id"] == p.ID
		}
	}
	if !hub || !proj {
		t.Fatalf("hub=%v project note=%v: the most linked and the project notes survive the cap", hub, proj)
	}
	for _, e := range list(t, m["edges"]) {
		for _, v := range list(t, e) {
			if v.(float64) >= float64(len(nodes)) {
				t.Fatalf("edge %v out of range", e)
			}
		}
	}
}

func TestBrainNote(t *testing.T) {
	s, _ := newServer(t)
	root := s.Vault.Root
	writeNote(t, root, "06_Knowledge/No status.md", "---\ntags: [a]\n---\nFirst line of the body.\n")
	writeNote(t, root, "09_Archive/Chats/Chat.md", "archived talk\n")
	writeNote(t, root, "../outside.md", "outside the vault\n")
	h := s.Handler()

	get := func(path string, archive bool) *httptest.ResponseRecorder {
		q := "/api/brain/note?path=" + url.QueryEscape(path)
		if archive {
			q += "&archive=1"
		}
		return do(t, h, "GET", q, "")
	}
	m := getJSON(t, h, "/api/brain/note?path="+url.QueryEscape("02_Projects/Alpha.md"))
	wantKeys(t, "note", m, "path title excerpt from_status")
	if m["title"] != "Alpha" || m["excerpt"] != "Running." || m["from_status"] != true || m["path"] != "02_Projects/Alpha.md" {
		t.Fatalf("alpha = %v", m)
	}
	m = getJSON(t, h, "/api/brain/note?path="+url.QueryEscape("06_Knowledge/No status.md"))
	if m["excerpt"] != "First line of the body." || m["from_status"] != false {
		t.Fatalf("no status = %v", m)
	}
	for _, tc := range []struct {
		name, path string
		archive    bool
		want       int
	}{
		{"unknown note", "06_Knowledge/nope.md", false, http.StatusNotFound},
		{"archive without the toggle", "09_Archive/Chats/Chat.md", false, http.StatusNotFound},
		{"archive with the toggle", "09_Archive/Chats/Chat.md", true, http.StatusOK},
		{"traversal", "../outside.md", false, http.StatusNotFound},
		{"absolute path", filepath.Join(root, "02_Projects", "Alpha.md"), false, http.StatusNotFound},
		{"not markdown", "x.txt", false, http.StatusNotFound},
		{"no path", "", false, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := get(tc.path, tc.archive); rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

// Both endpoints sit behind the server's auth wrapper like every other /api route.
func TestBrainGraphGuarded(t *testing.T) {
	s, _ := newServer(t)
	s.Wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Session") != "ok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h := s.Handler()
	for _, path := range []string{"/api/brain/graph", "/api/brain/graph?archive=1", "/api/brain/note?path=02_Projects%2FAlpha.md"} {
		if rec := do(t, h, "GET", path, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a session: %d", path, rec.Code)
		}
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestBrainGraphNotDownloaded(t *testing.T) {
	s, _ := newServer(t)
	writeNote(t, s.Vault.Root, "06_Knowledge/evicted.md", "[[Alpha]]\n")
	s.graphCache().NotDownloaded = func(fi fs.FileInfo) bool { return fi.Name() == "evicted.md" }
	m := getJSON(t, s.Handler(), "/api/brain/graph")
	if m["not_downloaded"] != 1.0 || m["total_nodes"] != 1.0 || len(list(t, m["nodes"])) != 1 {
		t.Fatalf("graph = %v", m)
	}
	if rec := do(t, s.Handler(), "GET", "/api/brain/note?path="+url.QueryEscape("06_Knowledge/evicted.md"), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("evicted note: %d", rec.Code)
	}
}

// A symlink in the vault, to a file or a folder outside it, is neither listed nor readable.
func TestBrainGraphSymlinksOutsideTheVault(t *testing.T) {
	s, _ := newServer(t)
	outside := t.TempDir()
	writeNote(t, outside, "secret.md", "## Status\ntop secret\n")
	writeNote(t, outside, "dir/nested.md", "nested secret\n")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(s.Vault.Root, "linked.md")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(s.Vault.Root, "linkeddir")); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, q := range []string{"/api/brain/graph", "/api/brain/graph?archive=1"} {
		rec := do(t, h, "GET", q, "")
		if rec.Code != 200 || containsAny(rec.Body.String(), "linked", "nested", "secret") {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
	}
	for _, p := range []string{"linked.md", "linkeddir/nested.md", filepath.Join(outside, "secret.md")} {
		rec := do(t, h, "GET", "/api/brain/note?path="+url.QueryEscape(p), "")
		if rec.Code != http.StatusNotFound || containsAny(rec.Body.String(), "secret") {
			t.Fatalf("note %q: %d %s", p, rec.Code, rec.Body)
		}
	}
}

// A local install that never named a vault has none: the brain views answer with an explanation and
// log nothing. A vault the owner named in config.toml that is missing is still a warning.
func TestBrainViewsWithoutVault(t *testing.T) {
	s, _ := newServer(t)
	s.Vault.Root = filepath.Join(t.TempDir(), "no-such-vault")
	var logs strings.Builder
	s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h := s.Handler()

	rec := do(t, h, "GET", "/api/brain/graph", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "vault_path") {
		t.Fatalf("graph: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, "GET", "/api/brain", ""); rec.Code != http.StatusOK {
		t.Fatalf("brain: %d %s", rec.Code, rec.Body.String())
	}
	if logs.Len() != 0 {
		t.Errorf("a missing vault was logged as a warning: %s", logs.String())
	}
}

func TestBrainViewsWithANamedButMissingVaultStillWarn(t *testing.T) {
	for name, mutate := range map[string]func(*Server){
		"vault_path set": func(s *Server) { s.Cfg.VaultPathSet = true },
		"server role":    func(s *Server) { s.Cfg.Role = "server" },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t)
			s.Vault.Root = filepath.Join(t.TempDir(), "no-such-vault")
			mutate(s)
			var logs strings.Builder
			s.Log = slog.New(slog.NewTextHandler(&logs, nil))
			h := s.Handler()
			rec := do(t, h, "GET", "/api/brain/graph", "")
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "could not be read") {
				t.Fatalf("graph: %d %s", rec.Code, rec.Body.String())
			}
			_ = do(t, h, "GET", "/api/brain", "")
			if !strings.Contains(logs.String(), "brain graph") || !strings.Contains(logs.String(), "brain health") {
				t.Errorf("a missing named vault was not logged: %q", logs.String())
			}
		})
	}
}
