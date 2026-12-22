package restrict

import (
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	tests := []struct {
		name     string
		p        Policy
		profile  string
		text     string
		isWork   bool
		mentions bool
		reserved bool
	}{
		{"owner's setup: profile yonder, term yonder", New("yonder", true, []string{"yonder"}), "yonder", "Yonder wipe tool", true, true, true},
		{"owner's setup, private project", New("yonder", true, []string{"yonder"}), "private", "garden planner", false, false, false},
		{"another profile name is hidden the same way", New("acme", true, nil), "acme", "ACME billing", true, true, true},
		{"profile match ignores case", New("acme", true, nil), "Acme", "x", true, false, false},
		{"explicit name is an implicit term", New("acme", true, nil), "private", "see acme-api", false, true, false},
		{"extra terms", New("acme", true, []string{"Globex", " "}), "private", "the GLOBEX tenant", false, true, false},
		{"unset name: a forgotten work profile is still hidden", New("work", false, nil), "yonder", "x", true, false, false},
		{"unset name: the private profile is not work", New("work", false, nil), "private", "x", false, false, false},
		{"unset name: the default work profile is hidden", New("work", false, nil), "Work", "x", true, false, false},
		{"a term as a prefix is reserved", New("acme", true, []string{"Globex"}), "private", "globex-tools", false, true, true},
		{"a term inside a name is not reserved", New("yonder", true, []string{"yonder"}), "private", "macyonder", false, true, false},
		{"default name hides its profile but no text", New("work", false, nil), "work", "get to work", true, false, false},
		{"no work profile at all: nothing hidden, nothing reserved", New("", false, nil), "", "anything yonder or work", false, false, false},
		{"pseudonym is reserved", New("acme", true, nil), "private", "acme-7", false, true, true},
		{"default pseudonym is reserved without hiding words", New("work", false, nil), "private", "work-7", false, false, true},
		{"default name: workflow is not reserved", New("work", false, nil), "private", "workflow", false, false, false},
		{"explicit name as a prefix is reserved", New("acme", true, nil), "private", "acmetool", false, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.IsWork(tc.profile); got != tc.isWork {
				t.Errorf("IsWork(%q) = %v, want %v", tc.profile, got, tc.isWork)
			}
			if got := tc.p.Mentions(tc.text); got != tc.mentions {
				t.Errorf("Mentions(%q) = %v, want %v", tc.text, got, tc.mentions)
			}
			if got := tc.p.Reserved(tc.text); got != tc.reserved {
				t.Errorf("Reserved(%q) = %v, want %v", tc.text, got, tc.reserved)
			}
		})
	}
}

// A zero Policy knows no work profile name: it fails closed, so a project that carries any profile is
// restricted rather than exposed.
func TestZeroPolicyFailsClosed(t *testing.T) {
	var p Policy
	if !p.IsWork("yonder") || !p.IsWork("private") {
		t.Fatal("a profile is restricted when no work profile is known")
	}
	if p.IsWork("") {
		t.Fatal("a project without a profile is not a work project")
	}
	if p.Mentions("yonder") {
		t.Fatal("no terms, nothing mentioned")
	}
}

func TestPseudonym(t *testing.T) {
	p := New("acme", true, nil)
	for s, want := range map[string]bool{"acme-1": true, "ACME-42": true, "acme-": false, "acme-x": false, "acme-1x": false, "other-1": false, "acme": false} {
		if got := p.IsPseudonym(s); got != want {
			t.Errorf("IsPseudonym(%q) = %v, want %v", s, got, want)
		}
	}
	if got := p.PseudonymPrefix(); got != "acme-" {
		t.Errorf("prefix = %q", got)
	}
	if got := New("", false, nil); got.IsPseudonym("work-1") || got.IsPseudonym("-1") {
		t.Error("no work name: no pseudonyms")
	}
}

func TestScannerAcrossChunks(t *testing.T) {
	p := New("acme", true, []string{"globex"})
	for _, tc := range []struct {
		name   string
		chunks []string
		want   bool
	}{
		{"whole", []string{"a globex b"}, true},
		{"split term", []string{"a glo", "bex b"}, true},
		{"split in three", []string{"xxac", "m", "e"}, true},
		{"upper case", []string{"GLOBEX"}, true},
		{"absent", []string{"nothing", "here"}, false},
		{"empty chunks", []string{"", "", "glo", "", "bex"}, true},
		{"long text", []string{strings.Repeat("a", 5000), "gl", "obex"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := p.NewScanner()
			for _, c := range tc.chunks {
				s.Write([]byte(c))
			}
			if s.Found() != tc.want {
				t.Fatalf("found = %v, want %v", s.Found(), tc.want)
			}
		})
	}
	if s := New("", false, nil).NewScanner(); func() bool { s.Write([]byte("yonder")); return s.Found() }() {
		t.Fatal("no terms, nothing found")
	}
}

func TestTermsAreCleaned(t *testing.T) {
	p := New("acme", true, []string{" Globex ", "", "ACME", "globex"})
	if got := strings.Join(p.Terms(), ","); got != "acme,globex" {
		t.Fatalf("terms = %q", got)
	}
}

// A term with a non-ASCII letter is found in any spelling (precomposed, decomposed, unaccented) and when
// a piece boundary cuts the character in two, at every byte position.
func TestScannerNonASCIITermAtEveryCut(t *testing.T) {
	p := New("", false, []string{"café-work"})
	texts := map[string]string{
		"precomposed": "notes about CAFÉ-WORK today",
		"decomposed":  "notes about cafe\u0301-work today",
		"unaccented":  "notes about cafe-work today",
	}
	for name, text := range texts {
		if !p.Mentions(text) {
			t.Errorf("%s: Mentions missed %q", name, text)
		}
		b := []byte(text)
		for cut := 0; cut <= len(b); cut++ {
			s := p.NewScanner()
			s.Write(b[:cut])
			s.Write(b[cut:])
			if !s.Found() {
				t.Errorf("%s: missed across a cut at byte %d", name, cut)
			}
		}
		// three pieces, every pair of cuts
		for i := 0; i <= len(b); i++ {
			for j := i; j <= len(b); j++ {
				s := p.NewScanner()
				s.Write(b[:i])
				s.Write(b[i:j])
				s.Write(b[j:])
				if !s.Found() {
					t.Fatalf("%s: missed with cuts at %d and %d", name, i, j)
				}
			}
		}
	}
	// No false positive on a different word, cut anywhere.
	other := []byte("a plain cafe and some work, nothing else")
	for cut := 0; cut <= len(other); cut++ {
		s := p.NewScanner()
		s.Write(other[:cut])
		s.Write(other[cut:])
		if s.Found() {
			t.Fatalf("false positive with a cut at %d", cut)
		}
	}
	if !p.Reserved("Café-Work-tools") || p.Reserved("my-cafe-work") {
		t.Error("Reserved follows the folded term as a prefix only")
	}
}
