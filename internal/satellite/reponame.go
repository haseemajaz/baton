package satellite

import "strings"

const maxRepoName = 100

// RepoName maps a project name (nested projects contain "/") to the plain
// Forgejo repo name the server accepts (repoNameRe, no ".git" suffix): every
// character outside [A-Za-z0-9._-] becomes "-", runs of "-" collapse, leading
// characters that cannot start a name are dropped, a ".git" suffix is
// stripped and the result is capped at 100 characters. It is deterministic,
// so a retried move reaches the same repo. The result may be empty when
// nothing usable is left; the server then refuses it.
func RepoName(projectName string) string {
	var b strings.Builder
	for _, r := range projectName {
		switch {
		case isAlnum(r), r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := b.String()
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.TrimLeftFunc(s, func(r rune) bool { return !isAlnum(r) })
	for strings.HasSuffix(s, ".git") {
		s = strings.TrimSuffix(s, ".git")
	}
	if len(s) > maxRepoName {
		s = s[:maxRepoName]
		for strings.HasSuffix(s, ".git") { // the cut can expose a new suffix
			s = strings.TrimSuffix(s, ".git")
		}
	}
	return s
}

func isAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}
