package satellite

import (
	"strings"
	"testing"
)

func TestRepoName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"side-projects/tvTweaks", "side-projects-tvTweaks"},
		{"conductor", "conductor"},
		{"a/b c", "a-b-c"},
		{".hidden/x", "hidden-x"},
		{"x.git", "x"},
		{"a//b", "a-b"},
		{"a - b", "a-b"},
		{"-lead/x", "lead-x"},
		{"name.with.dots_and-dash", "name.with.dots_and-dash"},
		{"pěkný/kůň", "p-kn-k-"},
		{strings.Repeat("a", 150), strings.Repeat("a", 100)},
		{"x.git.git", "x"},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			got := RepoName(c.in)
			if got != c.want {
				t.Fatalf("RepoName(%q) = %q, want %q", c.in, got, c.want)
			}
			if again := RepoName(c.in); again != got {
				t.Errorf("not deterministic: %q then %q", got, again)
			}
		})
	}
}

// Every name the mover sends must pass the server's check.
func TestRepoNameAcceptedByServer(t *testing.T) {
	for _, in := range []string{
		"side-projects/tvTweaks", "conductor", "a/b c", ".hidden/x", "x.git", "/", "a/.git",
		"pěkný/kůň", strings.Repeat("ab/", 60), "___/x", "a b\tc", "-", "1.git",
	} {
		got := RepoName(in)
		if got == "" {
			continue // nothing usable; EnsureHome's server check refuses the empty name
		}
		if !repoNameRe.MatchString(got) || strings.HasSuffix(got, ".git") {
			t.Errorf("RepoName(%q) = %q is refused by the server", in, got)
		}
	}
}
