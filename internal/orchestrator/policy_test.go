package orchestrator

import (
	"strings"
	"testing"

	"baton/internal/restrict"
)

// policyCases are the setups every restriction below is checked against: the owner's ("yonder"),
// another work profile ("acme") and a configuration that names none (the built-in default).
var policyCases = []struct {
	name       string
	work       string // work_profile_name ("" = unset)
	terms      []string
	pol        restrict.Policy
	workName   string // the profile of the work project
	restricted string // a word that must stay out ("" = nothing is restricted)
}{
	{"owner's yonder", "yonder", []string{"yonder"}, testPol, "yonder", "yonder"},
	{"acme", "acme", []string{"acme"}, acmePol, "acme", "acme"},
	{"no work profile named", "", nil, noPol, "work", ""},
}

// Telegram never offers a work project, whatever the work profile is called; the browser sees it. With no
// work profile named nothing but the built-in "work" profile is hidden and nothing breaks.
func TestWorkProjectsStayOffTelegramForAnyProfile(t *testing.T) {
	for _, tc := range policyCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.s.Cfg.WorkProfileName, e.s.Cfg.RestrictedTerms = tc.work, tc.terms
			g := e.project("garage")
			w := e.project("Secretshop")
			if _, err := e.db.Exec(`UPDATE projects SET profile = ? WHERE id = ?`, tc.workName, w.ID); err != nil {
				t.Fatal(err)
			}
			cat, err := e.s.Catalogue()
			if err != nil {
				t.Fatal(err)
			}
			var tg []string
			for _, o := range cat.TelegramProjects(e.s.Cfg.Policy()) {
				tg = append(tg, o.Name)
			}
			if got := strings.Join(tg, ","); got != "garage" {
				t.Errorf("Telegram offers %q, want only garage", got)
			}
			if _, ok := cat.Get(w.ID); !ok {
				t.Error("the browser's catalogue lost the work project")
			}
			if _, ok := cat.Get(g.ID); !ok {
				t.Error("the browser's catalogue lost the private project")
			}
		})
	}
}

// A vault note that mentions a restricted term is never excerpted for the chat; with nothing restricted
// every note is.
func TestVaultNotesFollowTheRestrictedTerms(t *testing.T) {
	for _, tc := range policyCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			writeVaultNote(t, e.vault, "06_Knowledge/Plain.md", "# Plain\n\nnothing special\n")
			word := tc.restricted
			if word == "" {
				word = "Acme"
			}
			writeVaultNote(t, e.vault, "06_Knowledge/Employer.md", "# Employer\n\nThe "+word+" fleet.\n")
			var got []string
			for _, n := range scanVault(e.vault, tc.pol) {
				got = append(got, n.Path)
			}
			want := "06_Knowledge/Employer.md,06_Knowledge/Plain.md"
			if tc.restricted != "" {
				want = "06_Knowledge/Plain.md"
			}
			if strings.Join(got, ",") != want {
				t.Fatalf("indexed %v, want %s", got, want)
			}
		})
	}
}

// The chat never names a new project like a pseudonym or like the work profile; the same words are
// ordinary names when no work profile is configured (except the built-in "work-<n>" pseudonym).
func TestReservedProjectNamesFollowThePolicy(t *testing.T) {
	cat := testCat()
	for _, tc := range policyCases {
		for name, want := range map[string]bool{
			tc.workName + "-7": true, // the pseudonym of the work profile
			"garage-door":      false,
		} {
			out := `{"reply":"x","project_id":null,"new_project":{"name":"` + name + `","summary":"s"},"tasks":[{"title":"Do it","size":"s","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
			_, err := ParseOutput(out, cat, nil, tc.pol)
			if got := err != nil && strings.Contains(err.Error(), "reserved"); got != want {
				t.Errorf("%s: name %q refused = %v, want %v (%v)", tc.name, name, got, want, err)
			}
		}
	}
	// "yonder-1" is only reserved where yonder is the work profile.
	out := `{"reply":"x","project_id":null,"new_project":{"name":"yonder-1","summary":"s"},"tasks":[{"title":"Do it","size":"s","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
	if _, err := ParseOutput(out, cat, nil, acmePol); err != nil {
		t.Errorf("acme: yonder-1 refused: %v", err)
	}
	if _, err := ParseOutput(out, cat, nil, testPol); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("owner's setup: yonder-1 = %v, want reserved", err)
	}
}
