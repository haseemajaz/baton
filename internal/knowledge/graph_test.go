package knowledge

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/brain"
)

func TestParseLinks(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"plain", "see [[Baton]] now", []string{"Baton"}},
		{"alias", "[[Baton|the orchestrator]]", []string{"Baton"}},
		{"heading", "[[Baton#Status]]", []string{"Baton"}},
		{"heading and alias", "[[02_Projects/Baton/Baton#Status|status]]", []string{"02_Projects/Baton/Baton"}},
		{"block reference", "[[Baton#^abc123]]", []string{"Baton"}},
		{"embed", "![[Diagram]]", []string{"Diagram"}},
		{"escaped pipe in a table", "| [[Baton\\|b]] | x |", []string{"Baton"}},
		{"same note heading", "[[#Status]] and [[ ]] and [[]]", nil},
		{"spaces trimmed", "[[  Go testing  ]]", []string{"Go testing"}},
		{"repeated once, order kept", "[[B]] [[A]] [[B|again]]", []string{"B", "A"}},
		{"two on a line", "[[A]]-[[B]]", []string{"A", "B"}},
		{"inline code ignored", "`[[Code]]` but [[Real]]", []string{"Real"}},
		{"backtick fence ignored", "[[A]]\n```go\n[[InFence]]\n```\n[[B]]", []string{"A", "B"}},
		{"tilde fence ignored", "~~~\n[[InFence]]\n~~~\n[[After]]", []string{"After"}},
		{"unclosed fence swallows the rest", "[[A]]\n```\n[[B]]", []string{"A"}},
		{"mismatched fence mark stays open", "```\n~~~\n[[X]]\n```\n[[Y]]", []string{"Y"}},
		{"markdown link is not a wikilink", "[text](Baton.md) [x]", nil},
		{"nested brackets rejected", "[[a[b]]]", nil},
		{"link spanning lines rejected", "[[a\nb]]", nil},
		{"no links", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseLinks(tc.body); !slices.Equal(got, tc.want) {
				t.Fatalf("ParseLinks(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	r := newResolver([]string{
		"01_Context/Alex.md",
		"02_Projects/Baton/Baton.md",
		"02_Projects/Baton/Baton_History.md",
		"02_Projects/Yonder/Overview.md",
		"02_Projects/Labs/Overview.md",
		"02_Projects/Labs/Go testing.md",
		"06_Knowledge/Go testing.md",
		"06_Knowledge/Digests/Go testing.md",
		"Inbox note.md",
	})
	cases := []struct {
		name, from, target, want string
	}{
		{"bare name", "01_Context/Alex.md", "Baton", "02_Projects/Baton/Baton.md"},
		{"case-insensitive", "01_Context/Alex.md", "baton", "02_Projects/Baton/Baton.md"},
		{"md suffix", "01_Context/Alex.md", "Baton.md", "02_Projects/Baton/Baton.md"},
		{"name with spaces", "01_Context/Alex.md", "Inbox note", "Inbox note.md"},
		{"folder and name", "01_Context/Alex.md", "Baton/Baton_History", "02_Projects/Baton/Baton_History.md"},
		{"full path", "01_Context/Alex.md", "02_Projects/Baton/Baton", "02_Projects/Baton/Baton.md"},
		{"vault-rooted", "02_Projects/Baton/Baton.md", "/01_Context/Alex", "01_Context/Alex.md"},
		{"rooted needs the full path", "02_Projects/Baton/Baton.md", "/Alex", ""},
		{"missing target", "01_Context/Alex.md", "Nothing here", ""},
		{"partial folder is not a suffix", "01_Context/Alex.md", "Projects/Baton/Baton", ""},
		{"ambiguous: same folder wins", "02_Projects/Labs/Overview.md", "Overview", "02_Projects/Labs/Overview.md"},
		{"ambiguous: nearest folder", "02_Projects/Yonder/Overview.md", "Go testing", "02_Projects/Labs/Go testing.md"},
		{"ambiguous: shared prefix beats depth", "06_Knowledge/Other.md", "Go testing", "06_Knowledge/Go testing.md"},
		{"ambiguous with no neighbour: shortest then first", "Inbox note.md", "Go testing", "06_Knowledge/Go testing.md"},
		{"ambiguous: a folder qualifier makes it unique", "Inbox note.md", "Digests/Go testing", "06_Knowledge/Digests/Go testing.md"},
		{"ambiguous: full path wins", "02_Projects/Labs/Overview.md", "02_Projects/Yonder/Overview", "02_Projects/Yonder/Overview.md"},
		{"relative to the note", "02_Projects/Baton/Baton.md", "./Baton_History", "02_Projects/Baton/Baton_History.md"},
		{"relative parent", "02_Projects/Baton/Baton.md", "../Yonder/Overview", "02_Projects/Yonder/Overview.md"},
		{"relative missing", "02_Projects/Baton/Baton.md", "./Overview", ""},
		{"relative escapes the vault", "02_Projects/Baton/Baton.md", "../../../etc/passwd", ""},
		{"empty", "01_Context/Alex.md", "", ""},
		{"dot", "01_Context/Alex.md", ".", ""},
		{"backslashes", "01_Context/Alex.md", `Baton\Baton`, "02_Projects/Baton/Baton.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Resolve(tc.from, tc.target); got != tc.want {
				t.Fatalf("Resolve(%q, %q) = %q, want %q", tc.from, tc.target, got, tc.want)
			}
		})
	}
}

// vaultFixture writes files (path -> content) under a new vault dir and returns it.
func vaultFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func nodePaths(g *Graph) []string {
	out := make([]string, len(g.Nodes))
	for i, n := range g.Nodes {
		out[i] = n.Path
	}
	return out
}

func edgeSet(g *Graph) []string {
	var out []string
	for _, e := range g.Edges {
		out = append(out, g.Nodes[e[0]].Title+">"+g.Nodes[e[1]].Title)
	}
	slices.Sort(out)
	return out
}

func TestGraphBuild(t *testing.T) {
	root := vaultFixture(t, map[string]string{
		"02_Projects/Baton/Baton.md":                               "---\ntitle: x\n---\n# Baton\n## Status\nok\nSee [[Alex]], [[Go testing|tests]], [[Alex#Prefs]] and [[Missing]] and [[Baton]].\n",
		"01_Context/Alex.md":                                       "Works on [[02_Projects/Baton/Baton]]. `[[Hidden]]`\n",
		"06_Knowledge/Go testing.md":                               "```\n[[Alex]]\n```\nnothing\n",
		"Root note.md":                                             "[[Archived chat]] [[Baton]]\n",
		"09_Archive/Chats/Archived chat.md":                        "[[Alex]]\n",
		"09_Archive/Chats/Archived chat 2.md":                      "conflict copy of the archived chat\n",
		"01_Context/Alex 2.md":                                     "iCloud conflict copy [[Baton]]\n",
		"01_Context/Alex.sync-conflict-20261219-101010-ABCDEFG.md": "[[Baton]]\n",
		".obsidian/workspace.md":                                   "[[Baton]]\n",
		"_brain/state/x.md":                                        "[[Baton]]\n",
		"01_Context/notes.txt":                                     "[[Baton]]\n",
		"06_Knowledge/.hidden.md":                                  "[[Baton]]\n",
	})
	c := NewGraphCache(root)

	g, err := c.Graph(false)
	if err != nil {
		t.Fatal(err)
	}
	wantNodes := []string{"01_Context/Alex.md", "02_Projects/Baton/Baton.md", "06_Knowledge/Go testing.md", "Root note.md"}
	if got := nodePaths(g); !slices.Equal(got, wantNodes) {
		t.Fatalf("nodes = %q, want %q", got, wantNodes)
	}
	wantEdges := []string{"Alex>Baton", "Baton>Alex", "Baton>Go testing", "Root note>Baton"}
	if got := edgeSet(g); !slices.Equal(got, wantEdges) {
		t.Fatalf("edges = %q, want %q", got, wantEdges)
	}
	counts := map[string][2]int{}
	for _, n := range g.Nodes {
		counts[n.Title] = [2]int{n.In, n.Out}
	}
	want := map[string][2]int{"Baton": {2, 2}, "Alex": {1, 1}, "Go testing": {1, 0}, "Root note": {0, 1}}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("%s in/out = %v, want %v", k, counts[k], v)
		}
	}
	if g.Total != 4 || g.Capped {
		t.Fatalf("total=%d capped=%v", g.Total, g.Capped)
	}
	byPath := map[string]GraphNode{}
	for _, n := range g.Nodes {
		byPath[n.Path] = n
	}
	if n := byPath["Root note.md"]; n.Folder != "" || n.Title != "Root note" || n.Updated.IsZero() {
		t.Fatalf("root note = %+v", n)
	}
	if n := byPath["02_Projects/Baton/Baton.md"]; n.Folder != "02_Projects" || n.Title != "Baton" {
		t.Fatalf("baton = %+v", n)
	}

	// With the archive the archived chat joins and its link to the owner counts; "Root note" now resolves it.
	ga, err := c.Graph(true)
	if err != nil {
		t.Fatal(err)
	}
	if got := nodePaths(ga); !slices.Contains(got, "09_Archive/Chats/Archived chat.md") || len(got) != 5 {
		t.Fatalf("archive nodes = %q (the conflict copy must stay out)", got)
	}
	if got := edgeSet(ga); !slices.Contains(got, "Archived chat>Alex") || !slices.Contains(got, "Root note>Archived chat") {
		t.Fatalf("archive edges = %q", got)
	}
	// ...and the default graph is unchanged by that.
	if g2, _ := c.Graph(false); g2.Total != 4 {
		t.Fatalf("default graph changed: %d", g2.Total)
	}
}

func TestGraphCap(t *testing.T) {
	files := map[string]string{}
	// hub is linked by everything; p is a pinned leaf; c0..c5 chain among themselves
	files["hub.md"] = ""
	files["p.md"] = ""
	for i := 0; i < 6; i++ {
		files[fmt.Sprintf("c%d.md", i)] = fmt.Sprintf("[[hub]] [[c%d]]\n", (i+1)%6)
	}
	files["lonely.md"] = ""
	c := NewGraphCache(vaultFixture(t, files))
	g, err := c.Graph(false)
	if err != nil {
		t.Fatal(err)
	}
	if g.Total != 9 || g.Capped || g.Cap(0, nil) != g || g.Cap(9, nil) != g || g.Cap(100, nil) != g {
		t.Fatalf("an uncapped graph is returned as is: total=%d", g.Total)
	}

	small := g.Cap(3, func(p string) bool { return p == "p.md" })
	if !small.Capped || small.Total != 9 || len(small.Nodes) != 3 {
		t.Fatalf("capped = %+v", small)
	}
	// pinned first, then most linked: hub (6 in), then a chain member (2 out+in)
	paths := nodePaths(small)
	if !slices.Contains(paths, "p.md") || !slices.Contains(paths, "hub.md") || slices.Contains(paths, "lonely.md") {
		t.Fatalf("kept = %q", paths)
	}
	// counts and edges only cover what is kept
	for _, e := range small.Edges {
		if e[0] >= len(small.Nodes) || e[1] >= len(small.Nodes) {
			t.Fatalf("edge %v outside %d nodes", e, len(small.Nodes))
		}
	}
	in, out := 0, 0
	for _, n := range small.Nodes {
		in += n.In
		out += n.Out
	}
	if in != len(small.Edges) || out != len(small.Edges) {
		t.Fatalf("counts in=%d out=%d for %d edges", in, out, len(small.Edges))
	}
	// the full graph is untouched
	if len(g.Nodes) != 9 || g.Capped || len(g.Edges) != 12 {
		t.Fatalf("Cap changed its receiver: %d nodes, %d edges", len(g.Nodes), len(g.Edges))
	}
	if g.Cap(3, nil).Capped != true {
		t.Fatal("cap without pin")
	}
}

func TestGraphCache(t *testing.T) {
	root := vaultFixture(t, map[string]string{"a.md": "[[b]]\n", "b.md": ""})
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	c := &GraphCache{Root: root, Now: func() time.Time { return now }}

	g1, err := c.Graph(false)
	if err != nil || len(g1.Edges) != 1 {
		t.Fatalf("first: %v %+v", err, g1)
	}
	// A new note inside the recheck interval is not seen yet: same graph, no scan.
	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("c.md", "[[a]]\n")
	if g, _ := c.Graph(false); g != g1 {
		t.Fatal("rescanned inside the interval")
	}
	// After it, the change shows up.
	now = now.Add(GraphRecheck)
	g2, err := c.Graph(false)
	if err != nil || g2 == g1 || g2.Total != 3 || len(g2.Edges) != 2 {
		t.Fatalf("after interval: %v total=%d", err, g2.Total)
	}
	// Nothing changed: the same graph comes back (not rebuilt), and the next scan is a minute away.
	now = now.Add(GraphRecheck)
	if g3, _ := c.Graph(false); g3 != g2 {
		t.Fatal("rebuilt although nothing changed")
	}
	// An unchanged note (same size and mtime) is not read again: swap its text for another of the
	// same length and restore the mtime; the old links stay.
	fi, _ := os.Stat(filepath.Join(root, "c.md"))
	write("c.md", "[[b]]\n")
	if err := os.Chtimes(filepath.Join(root, "c.md"), fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	write("d.md", "") // forces a rebuild
	now = now.Add(GraphRecheck)
	g4, _ := c.Graph(false)
	if g4.Total != 4 || !slices.Contains(edgeSet(g4), "c>a") || slices.Contains(edgeSet(g4), "c>b") {
		t.Fatalf("parse cache not used: %q", edgeSet(g4))
	}
	// A real edit (new mtime) is read.
	write("c.md", "[[b]]\n")
	if err := os.Chtimes(filepath.Join(root, "c.md"), fi.ModTime().Add(time.Hour), fi.ModTime().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(GraphRecheck)
	g5, _ := c.Graph(false)
	if !slices.Contains(edgeSet(g5), "c>b") {
		t.Fatalf("edit not picked up: %q", edgeSet(g5))
	}
	// A deleted note disappears.
	if err := os.Remove(filepath.Join(root, "d.md")); err != nil {
		t.Fatal(err)
	}
	now = now.Add(GraphRecheck)
	if g6, _ := c.Graph(false); g6.Total != 3 {
		t.Fatalf("delete: %d", g6.Total)
	}
}

func TestGraphMissingVault(t *testing.T) {
	c := NewGraphCache(filepath.Join(t.TempDir(), "nope"))
	if _, err := c.Graph(false); err == nil {
		t.Fatal("a missing vault must be an error")
	}
}

func TestGraphIsReadOnly(t *testing.T) {
	root := vaultFixture(t, map[string]string{"a.md": "[[b]]\n", "b.md": "", "09_Archive/x.md": "[[a]]\n"})
	before := snapshot(t, root)
	c := NewGraphCache(root)
	for _, archive := range []bool{false, true} {
		if _, err := c.Graph(archive); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := c.Excerpt(brain.Vault{Root: root}, "a.md", false); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, root); !slices.Equal(before, after) {
		t.Fatalf("vault changed:\n%q\n%q", before, after)
	}
}

func snapshot(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d %d", p, fi.Size(), fi.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGraphExcerpt(t *testing.T) {
	long := strings.Repeat("word ", 200)
	root := vaultFixture(t, map[string]string{
		"02_Projects/Baton.md":     "---\nupdated: 2026-12-19\n---\n# Baton\nintro\n## Status\nRunning well.\n## Other\nnope\n",
		"02_Projects/NoStatus.md":  "---\ntags: [x]\n---\nJust a body.\n",
		"02_Projects/Long.md":      "## Status\n" + long + "\n",
		"09_Archive/Chats/Chat.md": "archived talk\n",
		"outside.txt":              "secret",
	})
	vault := brain.Vault{Root: root}
	c := NewGraphCache(root)
	cases := []struct {
		name, path string
		archive    bool
		title      string
		text       string
		status     bool
		err        error
	}{
		{"status section", "02_Projects/Baton.md", false, "Baton", "Running well.", true, nil},
		{"body when no status", "02_Projects/NoStatus.md", false, "NoStatus", "Just a body.", false, nil},
		{"archive needs the toggle", "09_Archive/Chats/Chat.md", false, "", "", false, ErrNoNote},
		{"archive with the toggle", "09_Archive/Chats/Chat.md", true, "Chat", "archived talk", false, nil},
		{"not a note", "outside.txt", false, "", "", false, ErrNoNote},
		{"traversal", "../x.md", false, "", "", false, ErrNoNote},
		{"unknown", "02_Projects/Nope.md", false, "", "", false, ErrNoNote},
		{"empty", "", false, "", "", false, ErrNoNote},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			title, text, fromStatus, err := c.Excerpt(vault, tc.path, tc.archive)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if title != tc.title || text != tc.text || fromStatus != tc.status {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", title, text, fromStatus, tc.title, tc.text, tc.status)
			}
		})
	}
	_, text, _, err := c.Excerpt(vault, "02_Projects/Long.md", false)
	if err != nil || len([]rune(text)) > ExcerptRunes+1 || len([]rune(text)) < ExcerptRunes-5 || !strings.HasSuffix(text, "…") {
		t.Fatalf("long excerpt: %v len=%d", err, len([]rune(text)))
	}
}

// A parse cache per scope: building the other scope must not make this one read its notes again.
func TestGraphParseCachePerScope(t *testing.T) {
	files := map[string]string{"a.md": "[[b]]\n", "b.md": "", "c.md": ""}
	for i := 0; i < 150; i++ { // many more archive notes than notes: a shared cache would be trimmed
		files[fmt.Sprintf("09_Archive/chat%03d.md", i)] = "[[a]]\n"
	}
	root := vaultFixture(t, files)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	c := &GraphCache{Root: root, Now: func() time.Time { return now }}
	if _, err := c.Graph(true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Graph(false); err != nil {
		t.Fatal(err)
	}
	// Swap a.md's text for another of the same length and restore its mtime: only a note that is
	// read again shows the change.
	abs := filepath.Join(root, "a.md")
	fi, _ := os.Stat(abs)
	if err := os.WriteFile(abs, []byte("[[c]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(abs, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	// Force a rebuild of the archive scope (a new note) after the default scope was built.
	if err := os.WriteFile(filepath.Join(root, "09_Archive", "new.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(GraphRecheck)
	g, err := c.Graph(true)
	if err != nil {
		t.Fatal(err)
	}
	if g.Total != 154+0 || !slices.Contains(edgeSet(g), "a>b") || slices.Contains(edgeSet(g), "a>c") {
		t.Fatalf("archive scope re-read an unchanged note (total %d): %q", g.Total, edgeSet(g)[:3])
	}
}

func TestGraphNotDownloaded(t *testing.T) {
	root := vaultFixture(t, map[string]string{
		"a.md":                  "[[evicted]] [[b]]\n",
		"b.md":                  "",
		"evicted.md":            "[[a]]\n",
		"09_Archive/gone.md":    "[[a]]\n",
		"09_Archive/present.md": "[[a]]\n",
	})
	evicted := map[string]bool{"evicted.md": true, "gone.md": true}
	c := &GraphCache{Root: root, NotDownloaded: func(fi fs.FileInfo) bool { return evicted[fi.Name()] }}
	g, err := c.Graph(false)
	if err != nil {
		t.Fatal(err)
	}
	if got := nodePaths(g); !slices.Equal(got, []string{"a.md", "b.md"}) || g.NotDownloaded != 1 || g.Total != 2 {
		t.Fatalf("nodes = %q notDownloaded = %d", got, g.NotDownloaded)
	}
	if got := edgeSet(g); !slices.Equal(got, []string{"a>b"}) {
		t.Fatalf("edges = %q (a link to a note that is not here is not an edge)", got)
	}
	ga, err := c.Graph(true)
	if err != nil {
		t.Fatal(err)
	}
	if ga.NotDownloaded != 2 || ga.Total != 3 {
		t.Fatalf("archive: total=%d notDownloaded=%d", ga.Total, ga.NotDownloaded)
	}
	// the count survives capping
	if capped := ga.Cap(1, nil); capped.NotDownloaded != 2 {
		t.Fatalf("capped lost the count: %d", capped.NotDownloaded)
	}
	// A note evicted after the graph was built is not opened for its excerpt.
	vault := brain.Vault{Root: root}
	if _, _, _, err := c.Excerpt(vault, "b.md", false); err != nil {
		t.Fatal(err)
	}
	evicted["b.md"] = true
	if _, _, _, err := c.Excerpt(vault, "b.md", false); !errors.Is(err, ErrNoNote) {
		t.Fatalf("excerpt of an evicted note: %v", err)
	}
}

func TestDatalessDefault(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x.md")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(f)
	if Dataless(fi) {
		t.Fatal("an ordinary file is not dataless")
	}
}

// Symlinks are never followed: a linked file or folder outside the vault is neither part of the
// graph nor readable through the excerpt.
func TestGraphIgnoresSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "vault")
	outside := filepath.Join(base, "outside")
	for rel, body := range map[string]string{
		"vault/a.md":            "[[b]]\n",
		"vault/b.md":            "",
		"outside/secret.md":     "top secret [[a]]\n",
		"outside/dir/nested.md": "also secret [[a]]\n",
	} {
		abs := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(root, "linked.md")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "linkeddir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.md", filepath.Join(root, "alias.md")); err != nil { // even one inside the vault
		t.Fatal(err)
	}
	c := NewGraphCache(root)
	for _, archive := range []bool{false, true} {
		g, err := c.Graph(archive)
		if err != nil {
			t.Fatal(err)
		}
		if got := nodePaths(g); !slices.Equal(got, []string{"a.md", "b.md"}) {
			t.Fatalf("archive=%v nodes = %q", archive, got)
		}
		if got := edgeSet(g); !slices.Equal(got, []string{"a>b"}) {
			t.Fatalf("edges = %q", got)
		}
		for _, rel := range []string{"linked.md", "linkeddir/nested.md", "alias.md", "../outside/secret.md"} {
			if _, text, _, err := c.Excerpt(brain.Vault{Root: root}, rel, archive); !errors.Is(err, ErrNoNote) || text != "" {
				t.Fatalf("Excerpt(%q) = %q, %v", rel, text, err)
			}
		}
	}
}

// A slow build of the archive scope must not block the default scope or note clicks there.
func TestGraphScopesDoNotBlockEachOther(t *testing.T) {
	root := vaultFixture(t, map[string]string{"a.md": "[[b]]\n", "b.md": "# B\n", "09_Archive/slow.md": "x\n"})
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	c := &GraphCache{Root: root, NotDownloaded: func(fi fs.FileInfo) bool {
		if fi.Name() == "slow.md" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return false
	}}
	done := make(chan error, 1)
	go func() { _, err := c.Graph(true); done <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the archive build never started")
	}
	finished := make(chan error, 1)
	go func() {
		g, err := c.Graph(false)
		if err == nil && g.Total != 2 {
			err = fmt.Errorf("total %d", g.Total)
		}
		if err == nil {
			_, _, _, err = c.Excerpt(brain.Vault{Root: root}, "b.md", false)
		}
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the default scope waited for the archive build")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Many readers on both scopes while the vault changes: for -race.
func TestGraphConcurrent(t *testing.T) {
	root := vaultFixture(t, map[string]string{"a.md": "[[b]]\n", "b.md": "# B\n## Status\nok\n", "09_Archive/x.md": "[[a]]\n"})
	var tick atomic.Int64
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	c := &GraphCache{Root: root, Recheck: time.Nanosecond, Now: func() time.Time { return base.Add(time.Duration(tick.Add(1)) * time.Second) }}
	vault := brain.Vault{Root: root}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				archive := (i+w)%2 == 0
				g, err := c.Graph(archive)
				if err != nil {
					t.Error(err)
					return
				}
				if g.Index("b.md") < 0 {
					t.Error("b.md missing")
					return
				}
				if _, _, _, err := c.Excerpt(vault, "b.md", archive); err != nil {
					t.Error(err)
					return
				}
				_ = g.Cap(2, nil)
			}
		}()
	}
	for i := 0; i < 60; i++ { // the vault changes under them
		rel := fmt.Sprintf("n%02d.md", i%10)
		if err := os.WriteFile(filepath.Join(root, rel), []byte("[[a]]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			_ = os.Remove(filepath.Join(root, fmt.Sprintf("n%02d.md", (i+5)%10)))
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
}
