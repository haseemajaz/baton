package orchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanVaultSkipsWhatItMust(t *testing.T) {
	e := newEnv(t)
	w := func(rel, body string) { writeVaultNote(t, e.vault, rel, body) }
	w("06_Knowledge/Zahrada.md", "---\ntitle: Zalivka zahrady\ntags: [dum]\n---\n# Zalivka zahrady\n\n## Status\n\nZahrada se zalevi rano.\n")
	w("02_Projects/Baton/Baton.md", "# Baton\n\n## Status\n\nServer role live.\n")
	w("09_Archive/Conversations/old.md", "# Zalivka zahrady archive\n")
	w("08_Log/2026/2026-12-19.md", "# log\n")
	w("06_Knowledge/Digests/leads.md", "# Zalivka zahrady digest\n")
	w("02_Projects/Yonder/AssetSync/AssetSync.md", "# AssetSync\n")
	w("06_Knowledge/Other.md", "---\ntitle: Other\ntags: [Yonder, mdm]\n---\n# Other\n")
	w("06_Knowledge/Zahrada 2.md", "# Zalivka zahrady copy\n")
	w("06_Knowledge/Zahrada.sync-conflict-20261219-101010-ABC.md", "# Zalivka zahrady copy\n")
	w(".obsidian/workspace.md", "# hidden\n")
	w("06_Knowledge/.hidden.md", "# hidden\n")
	w("06_Knowledge/notes.txt", "not markdown")
	secret := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(secret, []byte("# Zalivka zahrady outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(e.vault, "06_Knowledge/link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(e.vault, "06_Knowledge/linkdir")); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range scanVault(e.vault, testPol) {
		got = append(got, n.Path)
	}
	if want := "02_Projects/Baton/Baton.md,06_Knowledge/Zahrada.md"; strings.Join(got, ",") != want {
		t.Fatalf("indexed %v, want %s", got, want)
	}
}

func TestPickNotesScoresByKeywordsAndFoldsDiacritics(t *testing.T) {
	e := newEnv(t)
	writeVaultNote(t, e.vault, "06_Knowledge/Zahrada.md", "---\ntitle: Zálivka zahrady\n---\n# Zálivka zahrady\n\n## Status\n\nZahrada se zalévá ráno.\n")
	writeVaultNote(t, e.vault, "06_Knowledge/Garage.md", "# Garage door relay\n\nGPIO notes.\n")
	writeVaultNote(t, e.vault, "06_Knowledge/Unrelated.md", "# Taxes\n\nnothing here\n")
	notes := scanVault(e.vault, testPol)
	if got := pickNotes(notes, "Připomeň mi zálivku zahrady, zahrada se mění", 6); len(got) != 1 || got[0].Path != "06_Knowledge/Zahrada.md" {
		t.Fatalf("czech query = %+v", got)
	}
	if got := pickNotes(notes, "garage door relay for the phone", 6); len(got) != 1 || got[0].Path != "06_Knowledge/Garage.md" || !strings.Contains(got[0].Text, "GPIO") {
		t.Fatalf("english query = %+v", got)
	}
	if got := pickNotes(notes, "the and for", 6); got != nil {
		t.Fatalf("stop words matched: %+v", got)
	}
	// The excerpt is capped.
	writeVaultNote(t, e.vault, "06_Knowledge/Long.md", "# Long relay note\n\n"+strings.Repeat("word ", 500))
	got := pickNotes(scanVault(e.vault, testPol), "long relay note", 6)
	if len(got) == 0 || len([]rune(got[0].Text)) > ExcerptChars {
		t.Fatalf("excerpt = %d runes", len([]rune(got[0].Text)))
	}
}

func TestProposalCarriesTheNotesItWasGroundedIn(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	writeVaultNote(t, e.vault, "06_Knowledge/Health checks.md", "# Health checks\n\nProbe endpoints.\n")
	e.answer(out(p.ID, "Add health check"), 0)
	x := e.ask("opsctl: add a health checks endpoint", "")
	if got := x.Assistant.Proposal.Sources; len(got) != 1 || got[0] != "06_Knowledge/Health checks.md" {
		t.Fatalf("sources = %v", got)
	}
	if !strings.Contains(e.agent.last(), "Probe endpoints.") {
		t.Fatal("the note excerpt is not in the prompt")
	}
}

func TestScanVaultSkipsNotesThatNameYonderOnlyInTheBody(t *testing.T) {
	e := newEnv(t)
	body := strings.Repeat("filler line\n", 20) + "The Zebra rollout for YONDER runs in March.\n"
	writeVaultNote(t, e.vault, "03_MindMaps/Mind.md", "# Mind map\n\n"+body)
	writeVaultNote(t, e.vault, "06_Knowledge/Heading.md", "# Plan\n\n## Yonder devices\n\ntext\n")
	writeVaultNote(t, e.vault, "06_Knowledge/Clean.md", "# Clean note\n\nGPIO relay.\n")
	var got []string
	for _, n := range scanVault(e.vault, testPol) {
		got = append(got, n.Path)
	}
	if strings.Join(got, ",") != "06_Knowledge/Clean.md" {
		t.Fatalf("indexed %v, want only the clean note", got)
	}
}

// The Yonder check covers the whole note, not only the first 64 KB that feed the excerpt: a mention
// later in the file, one split across read buffers, and a note too large to check all rule it out.
func TestScanVaultChecksTheWholeNoteForYonder(t *testing.T) {
	e := newEnv(t)
	pad := func(n int) string { return strings.Repeat("filler words here\n", n/18+1)[:n] }
	w := func(rel, body string) { writeVaultNote(t, e.vault, rel, body) }
	w("06_Knowledge/Clean.md", "# Clean\n\n"+pad(100<<10)+"\nnothing special\n")
	w("06_Knowledge/Late.md", "# Late\n\n"+pad(70<<10)+"\nThe YoNdEr fleet.\n")
	// "yonder" straddling the 64 KB read boundary
	head := "# Edge\n\n"
	w("06_Knowledge/Edge.md", head+pad(maxNoteRead-len(head)-3)+"YONDER tail\n")
	// and one straddling a later buffer boundary
	w("06_Knowledge/Edge2.md", "# Edge2\n\n"+pad(maxNoteRead+(32<<10)-12-3)+"yoNDER tail\n")
	w("06_Knowledge/Huge.md", "# Huge\n\n"+pad(maxNoteScan+10))
	var got []string
	for _, n := range scanVault(e.vault, testPol) {
		got = append(got, n.Path)
	}
	if strings.Join(got, ",") != "06_Knowledge/Clean.md" {
		t.Fatalf("indexed %v, want only Clean.md", got)
	}
}
