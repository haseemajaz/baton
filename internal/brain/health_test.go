package brain

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestVaultHealth(t *testing.T) {
	v := newVault(t, map[string]string{
		"README.md":                          "root note",
		"01_Context/the owner.md":            "x",
		"02_Projects/Baton/Baton.md":         "x",
		"02_Projects/Baton/Baton_History.md": "x",
		"02_Projects/Baton/Baton 2.md":       "conflict copy",
		"02_Projects/Other/Meeting 2.md":     "no original: a real note",
		"02_Projects/.hidden/Secret.md":      "skipped",
		"07_Inbox/a.md":                      "x",
		"07_Inbox/b.md":                      "x",
		"07_Inbox/.DS_Store":                 "skipped",
		"07_Inbox/img.png":                   "not a note",
		"08_Log/2026/2026-12-18.md":          "---\ntitle: Log\n---\n\n# Log 2026-12-18\n\n- 09:00 · claude · one\n- 09:01 · baton · two\nnot a log line\n- 09:02 · codex · three\n",
		"08_Log/2026/2026-12-17.md":          "- 10:00 · claude · yesterday\n",
		"09_Archive/Chats/Untitled.md":       "x",
		"09_Archive/Chats/Untitled 2.md":     "archive names are not conflicts",
		"09_Archive/Chats/c.md":              "x",
		".obsidian/workspace.md":             "skipped",
		"_brain/state/x.json":                "not md",
	})
	if err := os.MkdirAll(filepath.Join(v.Root, "05_Trading"), 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := v.Health()
	if err != nil {
		t.Fatal(err)
	}
	wantFolders := map[string]int{"01_Context": 1, "02_Projects": 4, "05_Trading": 0, "07_Inbox": 2, "08_Log": 2, "09_Archive": 3, "_brain": 0}
	if !reflect.DeepEqual(h.Folders, wantFolders) {
		t.Errorf("folders = %v, want %v", h.Folders, wantFolders)
	}
	tests := []struct {
		name      string
		got, want int
	}{
		{"notes (root + folders, archive excluded)", h.Notes, 1 + 1 + 4 + 2 + 2},
		{"today log", h.TodayLog, 3},
		{"inbox", h.Inbox, 2},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
	if want := []string{"02_Projects/Baton/Baton 2.md"}; !reflect.DeepEqual(h.Conflicts, want) {
		t.Errorf("conflicts = %v, want %v", h.Conflicts, want)
	}
}

func TestVaultHealthEmptyVault(t *testing.T) {
	v := newVault(t, nil)
	h, err := v.Health()
	if err != nil {
		t.Fatal(err)
	}
	if h.Notes != 0 || h.TodayLog != 0 || h.Inbox != 0 || h.Conflicts == nil || h.Folders == nil {
		t.Errorf("empty vault health = %+v (conflicts and folders must be non-nil)", h)
	}
}

func TestVaultHealthMissingRoot(t *testing.T) {
	v := Vault{Root: filepath.Join(t.TempDir(), "nope")}
	if _, err := v.Health(); err == nil {
		t.Error("missing vault root must fail")
	}
}

// TestVaultHealthReal reads the real vault (read-only) when BATON_REAL_VAULT points at it.
func TestVaultHealthReal(t *testing.T) {
	root := os.Getenv("BATON_REAL_VAULT")
	if root == "" {
		t.Skip("BATON_REAL_VAULT not set")
	}
	h, err := Open(root, filepath.Join(t.TempDir(), "locks")).Health()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("notes=%d today_log=%d inbox=%d conflicts=%v folders=%v", h.Notes, h.TodayLog, h.Inbox, h.Conflicts, h.Folders)
}

func TestHealthCountsSyncthingConflicts(t *testing.T) {
	v := newVault(t, map[string]string{
		"02_Projects/Baton/Baton.md":                                       "x",
		"02_Projects/Baton/Baton.sync-conflict-20261218-101500-ABCDEFG.md": "syncthing conflict",
		"02_Projects/Other/Lost.sync-conflict-20261218-101500-ABCDEFG.md":  "original is gone, still a conflict",
		"08_Log/2026/2026-12-18.sync-conflict-20261218-101500-ABCDEFG.md":  "log conflict",
		"09_Archive/Chats/c.sync-conflict-20261218-101500-ABCDEFG.md":      "archive names are not conflicts",
		"02_Projects/Baton/sync-conflict-notes.md":                         "a normal note with a similar name",
	})
	h, err := v.Health()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"02_Projects/Baton/Baton.sync-conflict-20261218-101500-ABCDEFG.md",
		"02_Projects/Other/Lost.sync-conflict-20261218-101500-ABCDEFG.md",
		"08_Log/2026/2026-12-18.sync-conflict-20261218-101500-ABCDEFG.md",
	}
	if !reflect.DeepEqual(h.Conflicts, want) {
		t.Errorf("conflicts = %v, want %v", h.Conflicts, want)
	}
}
