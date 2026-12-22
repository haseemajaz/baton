package settings

import (
	"path/filepath"
	"testing"

	"baton/internal/state"
)

func TestSettingsRoundTrip(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if got := Get(db, "dispatch_paused", "def"); got != "def" {
		t.Fatalf("missing key = %q", got)
	}
	if Bool(db, "dispatch_paused", false) || !Bool(db, "notify", true) {
		t.Fatal("missing bool must return default")
	}
	if err := Set(db, "dispatch_paused", "true"); err != nil {
		t.Fatal(err)
	}
	if err := Set(db, "notify", "0"); err != nil {
		t.Fatal(err)
	}
	if err := Set(db, "codex_tail:/a b/c.jsonl", "123"); err != nil {
		t.Fatal(err)
	}
	if err := Set(db, "codex_tail:/a b/c.jsonl", "456"); err != nil { // overwrite
		t.Fatal(err)
	}
	tests := []struct {
		key, want string
	}{
		{"dispatch_paused", "true"},
		{"notify", "0"},
		{"codex_tail:/a b/c.jsonl", "456"},
	}
	for _, tc := range tests {
		if got := Get(db, tc.key, ""); got != tc.want {
			t.Errorf("Get(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
	if !Bool(db, "dispatch_paused", false) || Bool(db, "notify", true) {
		t.Fatal("bool parse")
	}
	if err := Set(db, "x", "garbage"); err != nil {
		t.Fatal(err)
	}
	if !Bool(db, "x", true) {
		t.Fatal("unparsable bool must return default")
	}
}

func TestDispatchPauseNote(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := PauseDispatchWithNote(db, "check budgets"); err != nil {
		t.Fatal(err)
	}
	if !Bool(db, KeyDispatchPaused, false) || Get(db, KeyDispatchPauseNote, "") != "check budgets" {
		t.Fatal("pause with note not stored")
	}
	if err := SetDispatchPaused(db, true); err != nil || Get(db, KeyDispatchPauseNote, "") == "" {
		t.Fatalf("pausing again by hand must keep the note: %v", err)
	}
	if err := SetDispatchPaused(db, false); err != nil {
		t.Fatal(err)
	}
	if Bool(db, KeyDispatchPaused, true) || Get(db, KeyDispatchPauseNote, "") != "" {
		t.Fatal("a resume must clear the pause and its note")
	}
	if err := Delete(db, "no-such-key"); err != nil {
		t.Fatal(err)
	}
}
