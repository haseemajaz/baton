package gitsync

import (
	"slices"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// md builds a BACKLOG.md from section -> item lines.
func md(sections map[string][]string) string {
	var b strings.Builder
	b.WriteString("# Backlog\n")
	for _, s := range backlog.AllStatuses {
		b.WriteString("\n## " + s.Title() + "\n")
		if lines := sections[s.Title()]; len(lines) > 0 {
			b.WriteString("\n" + strings.Join(lines, "\n") + "\n")
		}
	}
	return b.String()
}

func TestMergeBacklogTable(t *testing.T) {
	t1 := "- [ ] T-1 First p2"
	t2 := "- [ ] T-2 Second"
	base := md(map[string][]string{"Ready": {t1, t2}})
	cases := []struct {
		name          string
		ours, theirs  string
		want          map[string]string // ID -> want first line ("" = absent)
		wantStatus    map[string]backlog.Status
		wantConflicts []string
		wantBody      map[string]string // ID -> substring of a body line
	}{
		{
			name: "no change", ours: base, theirs: base,
			want: map[string]string{"T-1": t1, "T-2": t2},
		},
		{
			name: "ours changed wins", ours: md(map[string][]string{"Ready": {"- [ ] T-1 First edited p2", t2}}), theirs: base,
			want: map[string]string{"T-1": "- [ ] T-1 First edited p2", "T-2": t2},
		},
		{
			name: "theirs changed wins, including a move", ours: base,
			theirs:     md(map[string][]string{"Ready": {t1}, "Done": {"- [x] T-2 Second  Evidence: by hand"}}),
			want:       map[string]string{"T-1": t1, "T-2": "- [x] T-2 Second  Evidence: by hand"},
			wantStatus: map[string]backlog.Status{"T-2": backlog.Done},
		},
		{
			name:          "both changed keeps ours and records theirs",
			ours:          md(map[string][]string{"Ready": {t2}, "Done": {"- [x] T-1 First p2"}}),
			theirs:        md(map[string][]string{"Ready": {"- [ ] T-1 First renamed p1", t2}}),
			want:          map[string]string{"T-1": "- [x] T-1 First p2", "T-2": t2},
			wantStatus:    map[string]backlog.Status{"T-1": backlog.Done},
			wantConflicts: []string{"T-1"},
			wantBody:      map[string]string{"T-1": "Conflict: - [ ] T-1 First renamed p1 (Ready)"},
		},
		{
			name: "both changed the same way", ours: md(map[string][]string{"Ready": {"- [ ] T-1 Same p2", t2}}),
			theirs: md(map[string][]string{"Ready": {"- [ ] T-1 Same p2", t2}}),
			want:   map[string]string{"T-1": "- [ ] T-1 Same p2", "T-2": t2},
		},
		{
			name: "added on both sides are kept", ours: md(map[string][]string{"Ready": {t1, t2, "- [ ] T-3 Server added"}}),
			theirs:     md(map[string][]string{"Ready": {t1, t2}, "Blocked": {"- [ ] T-4 Mac added  Blocked: waits"}}),
			want:       map[string]string{"T-1": t1, "T-2": t2, "T-3": "- [ ] T-3 Server added", "T-4": "- [ ] T-4 Mac added  Blocked: waits"},
			wantStatus: map[string]backlog.Status{"T-4": backlog.Blocked},
		},
		{
			name: "deleted by theirs, unchanged ours", ours: base, theirs: md(map[string][]string{"Ready": {t1}}),
			want: map[string]string{"T-1": t1, "T-2": ""},
		},
		{
			name: "deleted by ours, unchanged theirs", ours: md(map[string][]string{"Ready": {t2}}), theirs: base,
			want: map[string]string{"T-1": "", "T-2": t2},
		},
		{
			name:          "same ID added on both sides differently renumbers theirs",
			ours:          md(map[string][]string{"Ready": {t1, t2, "- [ ] T-3 Server version"}}),
			theirs:        md(map[string][]string{"Ready": {t1, t2, "- [ ] T-3 Mac version", "- [ ] T-4 Mac other"}}),
			want:          map[string]string{"T-3": "- [ ] T-3 Server version", "T-4": "- [ ] T-4 Mac other", "T-5": "- [ ] T-5 Mac version"},
			wantConflicts: []string{"T-5"},
			wantBody:      map[string]string{"T-5": "Conflict: renumbered from T-3"},
		},
		{
			name: "deleted by theirs but changed by ours is kept",
			ours: md(map[string][]string{"Ready": {t1, "- [ ] T-2 Second edited"}}), theirs: md(map[string][]string{"Ready": {t1}}),
			want:          map[string]string{"T-2": "- [ ] T-2 Second edited"},
			wantConflicts: []string{"T-2"},
		},
		{
			name: "deleted by ours but changed by theirs is kept",
			ours: md(map[string][]string{"Ready": {t1}}), theirs: md(map[string][]string{"Ready": {t1, "- [ ] T-2 Second edited"}}),
			want:          map[string]string{"T-2": "- [ ] T-2 Second edited"},
			wantConflicts: []string{"T-2"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, conflicts, err := MergeBacklog([]byte(base), []byte(tc.ours), []byte(tc.theirs))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(conflicts, tc.wantConflicts) {
				t.Fatalf("conflicts = %v, want %v\n%s", conflicts, tc.wantConflicts, out)
			}
			doc, problems := backlog.Parse(out)
			if len(problems) > 0 {
				t.Fatalf("merged backlog has problems %v:\n%s", problems, out)
			}
			for id, line := range tc.want {
				got := itemLine(out, id)
				if got != line {
					t.Fatalf("%s line = %q, want %q\n%s", id, got, line, out)
				}
			}
			for id, st := range tc.wantStatus {
				if it := doc.Find(id); it == nil || it.Status != st {
					t.Fatalf("%s status = %+v, want %v\n%s", id, it, st, out)
				}
			}
			for id, sub := range tc.wantBody {
				if it := doc.Find(id); it == nil || !slices.ContainsFunc(it.Body, func(l string) bool { return strings.Contains(l, sub) }) {
					t.Fatalf("%s body lacks %q\n%s", id, sub, out)
				}
			}
			if tc.name == "no change" && string(out) != tc.ours {
				t.Fatalf("unchanged merge rewrote bytes:\n%s", out)
			}
		})
	}
}

func TestMergeBacklogKeepsUnknownText(t *testing.T) {
	base := "# Backlog\n\nFree text the owner wrote.\n\n## Ready\n\n- [ ] T-1 One\n  Context: keep me\n- [ ] T-2 Two\n\n## Done\n"
	theirs := strings.Replace(base, "T-2 Two", "T-2 Two edited", 1)
	ours := strings.Replace(base, "- [ ] T-1 One\n  Context: keep me\n", "", 1)
	out, conflicts, err := MergeBacklog([]byte(base), []byte(ours), []byte(theirs))
	if err != nil || len(conflicts) > 0 {
		t.Fatal(err, conflicts)
	}
	want := "# Backlog\n\nFree text the owner wrote.\n\n## Ready\n\n- [ ] T-2 Two edited\n\n## Done\n"
	if string(out) != want {
		t.Fatalf("out =\n%q\nwant\n%q", out, want)
	}
}

func TestMergeBacklogRefusesDuplicateIDs(t *testing.T) {
	dup := "# Backlog\n\n## Ready\n\n- [ ] T-1 One\n- [ ] T-1 Again\n"
	if _, _, err := MergeBacklog(nil, []byte(dup), []byte(dup)); err == nil {
		t.Fatal("duplicate IDs merged")
	}
}

func TestSummarize(t *testing.T) {
	old := md(map[string][]string{"Ready": {"- [ ] T-1 One", "- [ ] T-2 Two", "- [ ] T-5 Gone"}})
	cur := md(map[string][]string{"Ready": {"- [ ] T-2 Two edited", "- [ ] T-3 New"}, "Done": {"- [x] T-1 One"}})
	if got := summarize([]byte(old), []byte(cur)); got != "T-1 -> Done, T-2 edited, T-3 added, T-5 removed" {
		t.Fatalf("summary = %q", got)
	}
	if got := summarize([]byte(old), []byte(old)); got != "update" {
		t.Fatalf("summary = %q", got)
	}
}

func TestDroppedText(t *testing.T) {
	base := "# Backlog\n\nIntro.\n\n## Ready\n\n- [ ] T-1 One\n\n## Done\n"
	cases := []struct {
		name, ours, theirs string
		want               bool
	}{
		{"nothing changed outside items", base, strings.Replace(base, "T-1 One", "T-1 Uno", 1), false},
		{"theirs changed the intro", base, strings.Replace(base, "Intro.", "Intro from the Mac.", 1), true},
		{"both changed the intro the same way", strings.Replace(base, "Intro.", "New.", 1), strings.Replace(base, "Intro.", "New.", 1), false},
		{"only ours changed the intro", strings.Replace(base, "Intro.", "Server intro.", 1), base, false},
	}
	for _, tc := range cases {
		if got := droppedText([]byte(base), []byte(tc.ours), []byte(tc.theirs)); got != tc.want {
			t.Errorf("%s: droppedText = %v, want %v", tc.name, got, tc.want)
		}
	}
}
