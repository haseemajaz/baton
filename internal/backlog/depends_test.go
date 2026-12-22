package backlog

import (
	"bytes"
	"slices"
	"testing"
)

func TestDependencies(t *testing.T) {
	tests := []struct {
		name string
		it   Item
		want []string
	}{
		{"none", Item{ID: "T-2", Title: "Plain", Body: []string{"No deps here."}}, nil},
		{"after one", Item{ID: "T-2", Body: []string{"After T-1."}}, []string{"T-1"}},
		{"after lower case", Item{ID: "T-2", Body: []string{"after t-1, then more text"}}, []string{"T-1"}},
		{"after and", Item{ID: "T-9", Body: []string{"After T-1 and T-3 land."}}, []string{"T-1", "T-3"}},
		{"after comma list", Item{ID: "T-9", Body: []string{"After T-4, T-5 and T-6."}}, []string{"T-4", "T-5", "T-6"}},
		{"after oxford", Item{ID: "T-9", Body: []string{"After T-4, T-5, and T-6."}}, []string{"T-4", "T-5", "T-6"}},
		{"depends", Item{ID: "T-9", Body: []string{"Depends: T-1, T-2"}}, []string{"T-1", "T-2"}},
		{"depends on, any case", Item{ID: "T-9", Body: []string{"DEPENDS ON: t-7"}}, []string{"T-7"}},
		{"depends no space", Item{ID: "T-9", Body: []string{"Depends:T-7;T-8"}}, []string{"T-7", "T-8"}},
		{"title", Item{ID: "T-9", Title: "Wire it up after T-3"}, []string{"T-3"}},
		{"decisions ignored", Item{ID: "T-9", Body: []string{"After D-3 and T-1.", "Depends: D-4"}}, []string{"T-1"}},
		{"self ignored", Item{ID: "T-2", Body: []string{"After T-2 and T-1"}}, []string{"T-1"}},
		{"deduplicated, in order", Item{ID: "T-9", Body: []string{"After T-3.", "Depends: T-1, T-3"}}, []string{"T-3", "T-1"}},
		{"not a word boundary", Item{ID: "T-9", Body: []string{"Thereafter T-1 happened; Xdepends: T-2"}}, nil},
		{"mention without keyword", Item{ID: "T-9", Body: []string{"Related to T-1."}}, nil},
		{"a note is not scanned", Item{ID: "T-9", Notes: []Note{{Key: KeyBlocked, Text: "after T-1"}}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.it.Dependencies(); !slices.Equal(got, tc.want) {
				t.Fatalf("Dependencies = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWaiting(t *testing.T) {
	src := []byte(`# Backlog

## Ready

- [ ] T-2 Second @agent
  After T-1 and T-9.
- [ ] T-3 Third @agent
  Depends: T-4

## In progress

- [ ] T-1 First

## Done

- [x] T-4 Four
`)
	d := mustParse(t, src)
	for id, want := range map[string][]string{
		"T-2": {"T-1"}, // T-9 is not in the file (archived): counts as done
		"T-3": nil,     // T-4 is Done
		"T-1": nil,
	} {
		if got := d.Waiting(d.Find(id)); !slices.Equal(got, want) {
			t.Errorf("Waiting(%s) = %q, want %q", id, got, want)
		}
	}
	if !bytes.Equal(d.Bytes(), src) {
		t.Fatalf("reading dependencies changed the file:\n%s", d.Bytes())
	}
	if err := d.Move("T-1", Done); err != nil {
		t.Fatal(err)
	}
	if got := d.Waiting(d.Find("T-2")); got != nil {
		t.Fatalf("after T-1 is Done: %q", got)
	}
}

func TestInCycle(t *testing.T) {
	d := mustParse(t, []byte(`# Backlog

## Ready

- [ ] T-1 One
  After T-2.
- [ ] T-2 Two
  After T-1.
- [ ] T-3 Three
  After T-1.
- [ ] T-4 Four
  After T-5.
- [ ] T-5 Five
  After T-6.
- [ ] T-6 Six
  After T-4.

## Done

- [x] T-7 Seven
  After T-8.
- [ ] T-8 Eight
  After T-7.
`))
	for id, want := range map[string]bool{
		"T-1": true, "T-2": true, "T-3": false, // T-3 waits for a cycle but is not in it
		"T-4": true, "T-5": true, "T-6": true,
	} {
		if got := d.InCycle(d.Find(id)); got != want {
			t.Errorf("InCycle(%s) = %v, want %v", id, got, want)
		}
	}
	if d.InCycle(d.Find("T-8")) {
		t.Error("a path through a Done task is not a cycle")
	}
}
