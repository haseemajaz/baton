package brain

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// realNotes is an invented 02_Projects listing, shaped like a real vault (folder per project, History notes next to them).
var realNotes = []string{
	"02_Projects/Gateway/APIGateway_System.md",
	"02_Projects/Baton/Baton.md",
	"02_Projects/Conductor/Conductor.md",
	"02_Projects/Studio/Studio_App.md",
	"02_Projects/Home/Garden_Shed.md",
	"02_Projects/Acme/Cert_Mapping.md",
	"02_Projects/Acme/Cert_Mapping_History.md",
	"02_Projects/Acme/Stock_Manager.md",
	"02_Projects/Acme/Stock_Manager_History.md",
	"02_Projects/Acme/Cert_Renewal.md",
	"02_Projects/Acme/Order_Tracker.md",
	"02_Projects/Acme/Order_Tracker_History.md",
	"02_Projects/Acme/DeviceMonitor.md",
	"02_Projects/Acme/Acme_App_Internal_EMM.md",
	"02_Projects/Acme/Acme_Overview.md",
	"02_Projects/Acme/Audit_Log_Viewer.md",
	"02_Projects/Acme/Remote_Duplicates_Cleanup.md",
	"02_Projects/Acme/EMM_Duplicates_Cleanup.md",
	"02_Projects/Acme/EMM_MCP_Server.md",
	"02_Projects/Acme/Zebra_Devices_EMM.md",
	"02_Projects/Acme/Zebra_Devices_EMM_History.md",
	"02_Projects/Acme/Site_Health_Check.md",
	"02_Projects/Beta/Beta_Overview.md",
	"02_Projects/Beta/Beta_Overview_History.md",
	"02_Projects/Gamma/Gamma_Bot.md",
	"02_Projects/Gamma/Gamma_Bot_History.md",
}

func TestMatchNotes(t *testing.T) {
	cases := []struct {
		name string
		want string // best match; "" = no match at all
	}{
		{"ordertracker", "02_Projects/Acme/Order_Tracker.md"},
		{"gamma_bot", "02_Projects/Gamma/Gamma_Bot.md"},
		{"stockmanager", "02_Projects/Acme/Stock_Manager.md"},
		{"APIGateway", "02_Projects/Gateway/APIGateway_System.md"},
		{"log_viewer", "02_Projects/Acme/Audit_Log_Viewer.md"},
		{"site_healthcheck", "02_Projects/Acme/Site_Health_Check.md"},
		{"cert_check", ""},
		{"DeviceMonitor", "02_Projects/Acme/DeviceMonitor.md"},
		{"emm_mcp", "02_Projects/Acme/EMM_MCP_Server.md"},
		{"zebra-emm", "02_Projects/Acme/Zebra_Devices_EMM.md"}, // token subset, reordered words
		{"tracker_order", "02_Projects/Acme/Order_Tracker.md"},
		{"remote_duplicates_remove", "02_Projects/Acme/Remote_Duplicates_Cleanup.md"}, // CamelCase vs run-together
		{"DEV_duplicates", ""},
		{"/Users/x/work/ordertracker", "02_Projects/Acme/Order_Tracker.md"},
		{"git", ""},
		{"", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Match(c.name, realNotes)
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("Match(%q) = %v, want none", c.name, got)
				}
				return
			}
			if len(got) == 0 || got[0] != c.want {
				t.Fatalf("Match(%q) = %v, want first %q", c.name, got, c.want)
			}
			for _, g := range got {
				if strings.HasSuffix(g, "_History.md") {
					t.Fatalf("Match(%q) returned history note %q", c.name, g)
				}
			}
		})
	}
}

func TestMatchRanking(t *testing.T) {
	notes := []string{
		"02_Projects/Acme/Acme_Overview.md",
		"02_Projects/Acme/Acme_App_Internal_EMM.md",
		"02_Projects/Acme/Acme.md",
		"02_Projects/Acme/Acme_App.md",
	}
	got := Match("acme_app", notes)
	// Exact first, then containment by length ratio (work 6/9 beats Acme_App_Internal_EMM 9/20);
	// Acme_Overview shares only the token "work" (Jaccard 1/3) and is not a candidate.
	want := []string{
		"02_Projects/Acme/Acme_App.md",
		"02_Projects/Acme/Acme.md",
		"02_Projects/Acme/Acme_App_Internal_EMM.md",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Match ranking = %v, want %v", got, want)
	}
}

func TestTokens(t *testing.T) {
	cases := map[string][]string{
		"APIGateway":        {"api", "gateway"},
		"DeviceMonitor":     {"device", "monitor"},
		"audit_log-viewer":  {"audit", "log", "viewer"},
		"Zebra Devices EMM": {"zebra", "devices", "emm"},
		"macOS_FooQ":        {"mac", "os", "foo", "q"},
		"x509CertCheck":     {"x509", "cert", "check"},
	}
	for in, want := range cases {
		if got := tokens(in); !slices.Equal(got, want) {
			t.Errorf("tokens(%q) = %v, want %v", in, got, want)
		}
	}
	if got := normalize("Site_Health-Check v2"); got != "sitehealthcheckv2" {
		t.Errorf("normalize = %q", got)
	}
}

// newVault builds a temp vault and lock dir; nothing touches the real vault.
func newVault(t *testing.T, files map[string]string) Vault {
	t.Helper()
	root := filepath.Join(t.TempDir(), "vault")
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	v := Vault{Root: root, LockDir: filepath.Join(t.TempDir(), "locks")}
	v.now = func() time.Time { return time.Date(2026, 12, 18, 9, 5, 0, 0, time.Local) }
	return v
}

func readFile(t *testing.T, v Vault, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(v.Root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOpenExpandsPaths(t *testing.T) {
	t.Setenv("HOME", "/h")
	v := Open("~/v", "~/.cache/notes/locks")
	if v.Root != "/h/v" || v.LockDir != "/h/.cache/notes/locks" {
		t.Fatalf("Open = %+v", v)
	}
}

func TestProjectNotes(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/Acme/Order_Tracker.md":         "x",
		"02_Projects/Acme/Order_Tracker_History.md": "x",
		"02_Projects/Acme/Order_Tracker 2.md":       "conflict copy",
		"02_Projects/Acme/notes.txt":                "x",
		"02_Projects/Acme/.hidden.md":               "x",
		"02_Projects/.obsidian/x.md":                "x",
		"02_Projects/Gamma/Gamma_Bot.md":            "x",
		"02_Projects/Top.md":                        "x",
		"06_Knowledge/Other.md":                     "x",
	})
	got, err := v.ProjectNotes()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"02_Projects/Acme/Order_Tracker.md",
		"02_Projects/Gamma/Gamma_Bot.md",
		"02_Projects/Top.md",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ProjectNotes = %v, want %v", got, want)
	}
}

const statusNote = "---\ntitle: Order Tracker\ntype: project\nupdated: '2026-12-01'\ntags: [acme]\n---\n\n# Order Tracker\n\n" +
	"```md\n## Status\nfenced, not a heading\n```\n\n" +
	"## Status\n\nIn production since 2026-11.\n\n### Detail\nsub heading stays in the section\n\n## Next\n\nnot status\n"

func TestStatusSection(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/A.md": statusNote,
		"02_Projects/B.md": "# B\n\nno frontmatter, no status\n",
		"02_Projects/C.md": "---\nupdated: 2026-12-02 # edited\n---\n## status ##\nlower-case heading\n",
	})
	cases := []struct {
		rel, text, updated string
	}{
		{"02_Projects/A.md", "In production since 2026-11.\n\n### Detail\nsub heading stays in the section", "2026-12-01"},
		{"02_Projects/B.md", "", ""},
		{"02_Projects/C.md", "lower-case heading", "2026-12-02"},
	}
	for _, c := range cases {
		text, updated, err := v.Status(c.rel)
		if err != nil {
			t.Fatalf("%s: %v", c.rel, err)
		}
		if text != c.text || updated != c.updated {
			t.Errorf("%s: Status = %q, %q; want %q, %q", c.rel, text, updated, c.text, c.updated)
		}
	}
	if _, _, err := v.Status("02_Projects/Missing.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing note err = %v", err)
	}
	if _, _, err := v.Status("../outside.md"); !errors.Is(err, ErrOutsideVault) {
		t.Errorf("outside err = %v", err)
	}
}

func TestSection(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/A.md": "---\nupdated: 2026-12-01\n---\n# A\n\n## Status\n\nok\n\n## Roadmap\n\n- one\n### Later\n- two\n\n## Other\nx\n",
	})
	cases := []struct{ name, want string }{
		{"Roadmap", "- one\n### Later\n- two"},
		{"roadmap", "- one\n### Later\n- two"},
		{"Goals", ""},
	}
	for _, c := range cases {
		got, err := v.Section("02_Projects/A.md", c.name)
		if err != nil || got != c.want {
			t.Errorf("Section(%q) = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	if _, err := v.Section("../outside.md", "Status"); !errors.Is(err, ErrOutsideVault) {
		t.Errorf("outside err = %v", err)
	}
}

func TestAppendSectionCreatesSection(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/A.md": "---\ntitle: A\ncreated: 2026-01-01\nupdated: 2026-01-02\nsource: claude-code\n---\n\n# A\n\nbody text  \n\n",
	})
	if err := v.AppendSection("02_Projects/A.md", "Decisions", "- 2026-12-18 D-1 Pick DB: sqlite (baton)"); err != nil {
		t.Fatal(err)
	}
	want := "---\ntitle: A\ncreated: 2026-01-01\nupdated: 2026-12-18\nsource: claude-code\n---\n\n# A\n\nbody text\n\n## Decisions\n\n- 2026-12-18 D-1 Pick DB: sqlite (baton)\n"
	if got := readFile(t, v, "02_Projects/A.md"); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
}

func TestAppendSectionExisting(t *testing.T) {
	before := "---\ntitle: A\ntags:\n  - x\n---\n# A\n\n## Decisions\n\n- old one\n\n\n## Status\n\nok\n"
	v := newVault(t, map[string]string{"02_Projects/A.md": before})
	if err := v.AppendSection("02_Projects/A.md", "## decisions", "  - new one  \n"); err != nil {
		t.Fatal(err)
	}
	// Same body result as the brain's append_section; frontmatter gets `updated` appended, nothing reordered.
	want := "---\ntitle: A\ntags:\n  - x\nupdated: 2026-12-18\n---\n# A\n\n## Decisions\n\n- old one\n- new one\n\n## Status\n\nok\n"
	if got := readFile(t, v, "02_Projects/A.md"); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
}

func TestAppendSectionEmptyExistingSection(t *testing.T) {
	v := newVault(t, map[string]string{"02_Projects/A.md": "# A\n## Decisions\n## Status\nok\n"})
	if err := v.AppendSection("02_Projects/A", "Decisions", "- first"); err != nil { // .md is added like the brain does
		t.Fatal(err)
	}
	want := "# A\n## Decisions\n\n- first\n\n## Status\nok\n" // no frontmatter stays without one
	if got := readFile(t, v, "02_Projects/A.md"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestAppendSectionErrors(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/A.md":   "x\n",
		"02_Projects/Bad.md": "---\nthis is not yaml\n---\nbody\n",
	})
	cases := []struct {
		rel, section, text string
		want               error
	}{
		{"02_Projects/Missing.md", "Decisions", "x", fs.ErrNotExist},
		{"02_Projects/A.md", "", "x", ErrInvalid},
		{"02_Projects/A.md", "Decisions", "  \n", ErrInvalid},
		{"02_Projects/Bad.md", "Decisions", "x", ErrBadFrontmatter},
		{"_brain/state/x.md", "S", "x", ErrReadOnly},
	}
	for _, c := range cases {
		if err := v.AppendSection(c.rel, c.section, c.text); !errors.Is(err, c.want) {
			t.Errorf("AppendSection(%q, %q) err = %v, want %v", c.rel, c.section, err, c.want)
		}
	}
	if got := readFile(t, v, "02_Projects/Bad.md"); got != "---\nthis is not yaml\n---\nbody\n" {
		t.Errorf("bad-frontmatter note changed: %q", got)
	}
}

func TestRefuseArchiveAnyCase(t *testing.T) {
	v := newVault(t, map[string]string{"09_Archive/x.md": "orig\n"})
	for _, rel := range []string{"09_archive/x.md", "09_Archive/x.md", "09_ARCHIVE/Topics/y.md", "./09_Archive/x.md", "09_archive/Sub/Deep/z"} {
		if err := v.AppendSection(rel, "S", "line"); !errors.Is(err, ErrArchive) {
			t.Errorf("AppendSection(%q) err = %v, want ErrArchive", rel, err)
		}
		if err := v.Create(rel, "T", nil, "body"); !errors.Is(err, ErrArchive) {
			t.Errorf("Create(%q) err = %v, want ErrArchive", rel, err)
		}
	}
	if got := readFile(t, v, "09_Archive/x.md"); got != "orig\n" {
		t.Fatalf("archive note changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(v.Root, "09_ARCHIVE", "Topics")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("archive dir created: %v", err)
	}
}

func TestRefuseArchiveViaSymlink(t *testing.T) {
	v := newVault(t, map[string]string{"09_Archive/x.md": "orig\n"})
	if err := os.Symlink(filepath.Join(v.Root, "09_Archive"), filepath.Join(v.Root, "02_Projects")); err != nil {
		t.Fatal(err)
	}
	if err := v.AppendSection("02_Projects/x.md", "S", "line"); !errors.Is(err, ErrArchive) {
		t.Fatalf("err = %v, want ErrArchive", err)
	}
}

// TestFile: the note's file under the vault root as configured, cleaned the way the vault cleans
// a path; anything the vault refuses is refused here too.
func TestFile(t *testing.T) {
	v := newVault(t, map[string]string{"02_Projects/A/A.md": "# A\n"})
	outside := filepath.Join(filepath.Dir(v.Root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(v.Root, "link")); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(v.Root, "02_Projects", "A", "A.md")
	for _, c := range []struct {
		rel, want string
		bad       bool
	}{
		{rel: "02_Projects/A/A.md", want: want},
		{rel: " 02_Projects/./A//A.md ", want: want},
		{rel: "../x.md", bad: true},
		{rel: "a/../b.md", bad: true},
		{rel: outside + "/x.md", bad: true},
		{rel: "link/x.md", bad: true},
		{rel: " ", bad: true},
		{rel: ".", bad: true},
	} {
		got, err := v.File(c.rel)
		if c.bad {
			if !errors.Is(err, ErrOutsideVault) && !errors.Is(err, ErrInvalid) {
				t.Errorf("File(%q) = %q, %v; want ErrOutsideVault or ErrInvalid", c.rel, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("File(%q) = %q, %v; want %q", c.rel, got, err, c.want)
		}
	}
}

func TestRefuseOutsideVault(t *testing.T) {
	v := newVault(t, nil)
	outside := filepath.Join(filepath.Dir(v.Root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(v.Root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../x.md", "02_Projects/../../x.md", "a/../b.md", outside + "/x.md", "link/x.md", "a\x00b.md", " ", ""} {
		err := v.Create(rel, "T", nil, "body")
		if !errors.Is(err, ErrOutsideVault) && !errors.Is(err, ErrInvalid) {
			t.Errorf("Create(%q) err = %v, want ErrOutsideVault or ErrInvalid", rel, err)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside the vault: %v", entries)
	}
}

func TestRefuseConflictCopy(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/Note.md":         "---\nupdated: 2026-01-01\n---\norig\n",
		"02_Projects/Note 2.md":       "icloud copy\n",
		"02_Projects/Other.md":        "x\n",
		"02_Projects/Other 2b.md":     "not a conflict copy\n",
		"08_Log/2026/2026-12-18.md":   "log\n",
		"08_Log/2026/2026-12-18 3.md": "log copy\n",
	})
	if err := v.AppendSection("02_Projects/Note.md", "Decisions", "- x"); !errors.Is(err, ErrConflictCopy) {
		t.Fatalf("err = %v, want ErrConflictCopy", err)
	} else if !strings.Contains(err.Error(), "Note 2.md") {
		t.Errorf("error does not name the copy: %v", err)
	}
	if got := readFile(t, v, "02_Projects/Note.md"); got != "---\nupdated: 2026-01-01\n---\norig\n" {
		t.Fatalf("note changed: %q", got)
	}
	if err := v.Log("x"); !errors.Is(err, ErrConflictCopy) {
		t.Fatalf("Log err = %v, want ErrConflictCopy", err)
	}
	if err := v.AppendSection("02_Projects/Other.md", "S", "- y"); err != nil {
		t.Fatalf("non-conflict sibling refused: %v", err)
	}
	if err := v.Create("02_Projects/Note", "Note", nil, "x"); !errors.Is(err, ErrExists) {
		t.Fatalf("Create existing err = %v", err)
	}
	if err := v.Create("02_Projects/New/Fresh.md", "Fresh", nil, "x"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.Root, "02_Projects/Gone 4.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Create("02_Projects/Gone.md", "Gone", nil, "x"); !errors.Is(err, ErrConflictCopy) {
		t.Fatalf("Create with conflict copy err = %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(v.Root, "02_Projects")); slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return strings.HasSuffix(e.Name(), ".tmp") }) {
		t.Fatal("temp file left behind")
	}
}

func TestLogLineFormat(t *testing.T) {
	v := newVault(t, nil)
	if err := v.Log("Ran   retro;\nproposed 2 changes", "[[02_Projects/Baton/Baton.md]]", " 06_Knowledge/Agent_Coding_Lessons ", "[[]]"); err != nil {
		t.Fatal(err)
	}
	want := "---\ntitle: Log 2026-12-18\ntype: log\ncreated: 2026-12-18\n---\n\n# Log 2026-12-18\n\n" +
		"- 09:05 · baton · Ran retro; proposed 2 changes · [[02_Projects/Baton/Baton]] [[06_Knowledge/Agent_Coding_Lessons]]\n"
	if got := readFile(t, v, "08_Log/2026/2026-12-18.md"); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if err := v.Log("second"); err != nil {
		t.Fatal(err)
	}
	want += "- 09:05 · baton · second\n"
	if got := readFile(t, v, "08_Log/2026/2026-12-18.md"); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if err := v.Log(" \n "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty summary err = %v", err)
	}
}

func TestLogAppendsToExistingFile(t *testing.T) {
	v := newVault(t, map[string]string{"08_Log/2026/2026-12-18.md": "---\ntitle: Log 2026-12-18\n---\n\n- 08:00 · claude-code · x\n\n\n"})
	if err := v.Log("y"); err != nil {
		t.Fatal(err)
	}
	want := "---\ntitle: Log 2026-12-18\n---\n\n- 08:00 · claude-code · x\n- 09:05 · baton · y\n"
	if got := readFile(t, v, "08_Log/2026/2026-12-18.md"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCreate(t *testing.T) {
	v := newVault(t, nil)
	if err := v.Create("06_Knowledge/Agent_Coding_Lessons", "Agent coding: lessons", []string{"baton", "ai agents"}, "\n- first lesson\n\n"); err != nil {
		t.Fatal(err)
	}
	want := "---\ntitle: 'Agent coding: lessons'\ntype: knowledge\ntags: [baton, ai agents]\ncreated: 2026-12-18\nupdated: 2026-12-18\nsource: baton\n---\n\n# Agent coding: lessons\n\n- first lesson\n"
	if got := readFile(t, v, "06_Knowledge/Agent_Coding_Lessons.md"); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if err := v.Create("06_Knowledge/X.md", "2026", nil, "b"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, v, "06_Knowledge/X.md"); !strings.HasPrefix(got, "---\ntitle: '2026'\ntype: knowledge\ntags: []\n") {
		t.Fatalf("numeric title not quoted: %q", got)
	}
	if err := v.Create("06_Knowledge/Y.md", " ", nil, "b"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty title err = %v", err)
	}
}

func TestYAMLScalar(t *testing.T) {
	cases := map[string]string{
		"Inventory app":     "Inventory app",
		"The owner's notes": "The owner's notes",
		"a: b":              "'a: b'",
		"it's: x":           "'it''s: x'",
		"true":              "'true'",
		"2026-12-18":        "'2026-12-18'",
		"1.5":               "'1.5'",
		"#tag":              "'#tag'",
		"Příliš pěkný":      "Příliš pěkný",
	}
	for in, want := range cases {
		if got := yamlScalar(in, false); got != want {
			t.Errorf("yamlScalar(%q) = %q, want %q", in, got, want)
		}
	}
	if got := yamlScalar("a,b", true); got != "'a,b'" {
		t.Errorf("flow scalar = %q", got)
	}
}

func TestLockNameMatchesBrain(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(real, "alias")); err != nil {
		t.Fatal(err)
	}
	// Python: sha1(str(Path(p).resolve()).casefold()); a missing file resolves through its existing parent.
	sum := sha1.Sum([]byte(strings.ToLower(filepath.Join(real, "Note.md"))))
	want := hex.EncodeToString(sum[:]) + ".lock"
	for _, p := range []string{filepath.Join(real, "Note.md"), filepath.Join(real, "NOTE.md"), filepath.Join(real, "alias", "Note.md")} {
		if got := lockName(realPath(p)); got != want {
			t.Errorf("lockName(%q) = %s, want %s", p, got, want)
		}
	}
	if got := casefold("Straße ÖL"); got != "strasse öl" {
		t.Errorf("casefold = %q", got)
	}
}

func TestConcurrentAppendsAllLand(t *testing.T) {
	v := newVault(t, map[string]string{"02_Projects/A.md": "---\nupdated: 2026-01-01\n---\n# A\n"})
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			errs <- v.AppendSection("02_Projects/A.md", "Decisions", fmt.Sprintf("- line %02d", i))
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := readFile(t, v, "02_Projects/A.md")
	for i := range n {
		if !strings.Contains(got, fmt.Sprintf("- line %02d\n", i)) {
			t.Fatalf("line %d lost:\n%s", i, got)
		}
	}
	if strings.Count(got, "## Decisions") != 1 || strings.Count(got, "updated:") != 1 {
		t.Fatalf("section or key duplicated:\n%s", got)
	}
	if entries, _ := os.ReadDir(v.LockDir); len(entries) != 1 {
		t.Fatalf("lock files = %d, want 1", len(entries))
	}
}

func TestWritePreservesMode(t *testing.T) {
	v := newVault(t, map[string]string{"02_Projects/A.md": "# A\n"})
	p := filepath.Join(v.Root, "02_Projects/A.md")
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := v.AppendSection("02_Projects/A.md", "S", "x"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, %v", st.Mode(), err)
	}
}

func TestCRLFNotePreserved(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/D.md": "---\r\ntitle: D\r\nupdated: 2026-01-01\r\n---\r\n## Decisions\r\n- crlf\r\n## Status\r\nok\r\n",
	})
	if err := v.AppendSection("02_Projects/D.md", "Decisions", "- new"); err != nil {
		t.Fatal(err)
	}
	want := "---\r\ntitle: D\r\nupdated: 2026-12-18\r\n---\r\n## Decisions\r\n\r\n- crlf\r\n- new\r\n\r\n## Status\r\nok\r\n"
	if got := readFile(t, v, "02_Projects/D.md"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	text, updated, err := v.Status("02_Projects/D.md")
	if err != nil || text != "ok" || updated != "2026-12-18" {
		t.Fatalf("Status = %q, %q, %v", text, updated, err)
	}
}

// TestRefuseSyncthingConflictCopy: a Syncthing conflict file next to a note
// blocks writes to that note like an iCloud "Name 2.md" copy does.
func TestRefuseSyncthingConflictCopy(t *testing.T) {
	const orig = "---\nupdated: 2026-01-01\n---\norig\n"
	v := newVault(t, map[string]string{
		"02_Projects/Note.md": orig,
		"02_Projects/Note.sync-conflict-20261218-101500-ABCDEFG.md": "syncthing copy\n",
		"02_Projects/Other.md":                                   "x\n",
		"02_Projects/Other.sync-conflict-notes.md":               "not a conflict file\n",
		"02_Projects/Otherwise.sync-conflict-20261218-101500.md": "a different note's conflict\n",
	})
	err := v.AppendSection("02_Projects/Note.md", "Decisions", "- x")
	if !errors.Is(err, ErrConflictCopy) {
		t.Fatalf("err = %v, want ErrConflictCopy", err)
	}
	if !strings.Contains(err.Error(), "Note.sync-conflict-20261218-101500-ABCDEFG.md") {
		t.Errorf("error does not name the copy: %v", err)
	}
	if got := readFile(t, v, "02_Projects/Note.md"); got != orig {
		t.Fatalf("note changed: %q", got)
	}
	if err := v.AppendSection("02_Projects/Other.md", "S", "- y"); err != nil {
		t.Fatalf("note without a conflict file refused: %v", err)
	}
	if err := os.WriteFile(filepath.Join(v.Root, "02_Projects/Gone.sync-conflict-20261218-101500-XYZ.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Create("02_Projects/Gone.md", "Gone", nil, "x"); !errors.Is(err, ErrConflictCopy) {
		t.Fatalf("Create with a Syncthing conflict file err = %v", err)
	}
}

func TestExcerpt(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.md", "---\nupdated: 2026-01-01\n---\n# A\n## Status\r\nAll good.\r\n## Next\nlater\n")
	write("b.md", "---\nk: v\n---\nPlain body.\n")
	write("c.md", "## Status\n\n## Next\nbody wins when Status is empty\n")
	write("d.md", "αβγδε ζηθικ\n")
	v := Open(root, filepath.Join(root, ".locks"))
	cases := []struct {
		name, rel string
		max       int
		want      string
		status    bool
		wantErr   error
	}{
		{"status section", "a.md", 100, "All good.", true, nil},
		{"body without status, frontmatter dropped", "b.md", 100, "Plain body.", false, nil},
		{"empty status falls back to the body", "c.md", 1000, "## Status\n\n## Next\nbody wins when Status is empty", false, nil},
		{"cut at runes with an ellipsis", "d.md", 4, "αβγδ…", false, nil},
		{"no cut when it fits", "d.md", 11, "αβγδε ζηθικ", false, nil},
		{"unlimited", "d.md", 0, "αβγδε ζηθικ", false, nil},
		{"outside the vault", "../a.md", 10, "", false, ErrOutsideVault},
		{"missing", "zz.md", 10, "", false, fs.ErrNotExist},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, status, err := v.Excerpt(tc.rel, tc.max)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want || status != tc.status {
				t.Fatalf("Excerpt = (%q, %v), want (%q, %v)", got, status, tc.want, tc.status)
			}
		})
	}
}

// Only the first MiB of a note is read: a Status section beyond it is not found, and a huge note is
// not an error.
func TestExcerptReadsABoundedPrefix(t *testing.T) {
	root := t.TempDir()
	big := "# Big\n" + strings.Repeat("filler line of text\n", 60_000) + "## Status\nlate status\n"
	if len(big) < 2*excerptReadLimit/2 {
		t.Fatalf("fixture too small: %d", len(big))
	}
	if err := os.WriteFile(filepath.Join(root, "big.md"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	text, fromStatus, err := Open(root, filepath.Join(root, ".locks")).Excerpt("big.md", 40)
	if err != nil || fromStatus || !strings.HasPrefix(text, "# Big\nfiller line of text") || !strings.HasSuffix(text, "…") {
		t.Fatalf("Excerpt = (%q, %v, %v)", text, fromStatus, err)
	}
}

// Section reads at most 1 MiB of the note, like Excerpt.
func TestSectionReadsAtMostAMiB(t *testing.T) {
	v := Open(t.TempDir(), t.TempDir())
	if err := os.MkdirAll(filepath.Join(v.Root, "02_Projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := "# Big\n\n" + strings.Repeat("x", 1<<20) + "\n\n## Roadmap\n\nfar away\n"
	if err := os.WriteFile(filepath.Join(v.Root, "02_Projects", "Big.md"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Section("02_Projects/Big.md", "Roadmap"); err != nil || got != "" {
		t.Fatalf("section past 1 MiB = %q, %v", got, err)
	}
}

// A write into a vault whose root does not exist is refused and creates nothing: a wrong or unmounted
// vault_path must not grow an empty second vault. Folders below an existing root are still made.
func TestWritesRefuseAMissingVaultRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "NoSuchVault")
	v := Open(root, filepath.Join(base, "locks"))
	refused := func(err error) bool { return errors.Is(err, ErrNoVault) || errors.Is(err, fs.ErrNotExist) }
	if err := v.Create("02_Projects/X.md", "X", nil, "body"); !refused(err) {
		t.Fatalf("Create: %v", err)
	}
	if err := v.Log("did a thing"); !refused(err) {
		t.Fatalf("Log: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the vault root was created: %v", err)
	}
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.Create("02_Projects/New/X.md", "X", nil, "body"); err != nil {
		t.Fatalf("below an existing root: %v", err)
	}
}
