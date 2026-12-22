package runlog

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

const mask = "***"

// minSecret is the shortest known value that is masked (a shorter one would mask plain words).
const minSecret = 6

// The engines already keep the run's own credentials out of agent.log; these shapes catch what an
// agent printed itself (an env dump, a config file, a header).
var (
	secretShapes = regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|` +
		`xox[abeprs]-[A-Za-z0-9-]{10,}|(?:AKIA|ASIA)[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|ya29\.[0-9A-Za-z_-]{20,}|` +
		`AGE-SECRET-KEY-1[0-9A-Z]{20,}|tskey-[A-Za-z0-9-]{16,}|[0-9]{8,}:[A-Za-z0-9_-]{30,}|` +
		`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`)
	keyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	// keyBody is a line of nothing but base64: a key printed over several log lines.
	keyBody   = regexp.MustCompile(`(?m)^[A-Za-z0-9+/=]{60,}\r?$`)
	bearer    = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{16,}`)
	authValue = regexp.MustCompile(`(?i)(authorization\\?["']?\s*[:=]\s*\\?["']?(?:basic|bearer|token)\s+)[^\s"'\\]+`)
	urlLogin  = regexp.MustCompile(`(://)[^\s/@"']*:[^\s/@"']+@`)
	assigned  = regexp.MustCompile(`(?i)((?:token|secret|passwd|password|api[_-]?key|access[_-]?key|private[_-]?key|credentials?)[A-Z0-9_]*\\?["']?\s*[:=]\s*\\?["']?)[^\s"'\\,;]{8,}`)
)

// Redact masks the known secret values in s and everything shaped like a credential. Call it before
// cutting a text: half a token no longer looks like one; and after clean, which joins what control characters split.
func Redact(s string, known []string) string {
	for _, k := range known {
		if k = strings.TrimSpace(k); len(k) >= minSecret {
			for _, form := range spellings(k) {
				s = strings.ReplaceAll(s, form, mask)
			}
		}
	}
	s = keyBlock.ReplaceAllString(s, mask)
	s = keyBody.ReplaceAllString(s, mask)
	s = secretShapes.ReplaceAllString(s, mask)
	s = authValue.ReplaceAllString(s, "${1}"+mask)
	s = bearer.ReplaceAllString(s, "${1}"+mask)
	s = urlLogin.ReplaceAllString(s, "${1}"+mask+"@")
	return assigned.ReplaceAllString(s, "${1}"+mask)
}

// spellings are k as it is, cleaned, and as it stands inside JSON and inside JSON quoted in JSON,
// with and without the \u003c kind of escapes; the longest first, so that no rest of one stays.
func spellings(k string) []string {
	forms := []string{k, clean(k)}
	for from := 0; from < 6; from++ {
		if from >= len(forms) {
			break
		}
		for _, html := range []bool{true, false} {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(html)
			if enc.Encode(forms[from]) == nil {
				quoted := strings.TrimSuffix(b.String(), "\n")
				forms = append(forms, quoted[1:len(quoted)-1])
			}
		}
	}
	forms = slices.DeleteFunc(forms, func(f string) bool { return len(f) < minSecret })
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	return slices.Compact(forms)
}
