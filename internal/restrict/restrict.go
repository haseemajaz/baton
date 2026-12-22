// Package restrict is the one place that knows what must stay out of anything that leaves Baton for a
// third party (Telegram, the chat model, the daily digest, the agents' brain tools): projects of the
// work profile and any text that mentions a restricted term.
//
// A Policy is built from the configuration (config.Config.Policy): the work profile name
// (work_profile_name) and restricted_terms. When the work profile name is set explicitly it is itself a
// restricted term. A zero Policy knows no work profile name and fails closed: every project that
// carries a profile is treated as restricted.
package restrict

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// Policy decides what is restricted. It is a small immutable value; copy it freely.
type Policy struct {
	work     string
	explicit bool
	terms    []string // lower case, sorted, unique
	folded   []string // terms folded (see fold), unique: what text is matched against
}

// New returns the Policy for the work profile name work. explicit says the name was set in the
// configuration (not the built-in default); only then is it a restricted term of its own, so a default
// name such as "work" never hides ordinary text. terms are extra restricted terms (case-insensitive).
func New(work string, explicit bool, terms []string) Policy {
	work = strings.ToLower(strings.TrimSpace(work))
	var all []string
	for _, t := range terms {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			all = append(all, t)
		}
	}
	if explicit && work != "" {
		all = append(all, work)
	}
	slices.Sort(all)
	all = slices.Compact(all)
	folded := make([]string, 0, len(all))
	for _, t := range all {
		if f := fold(t); f != "" {
			folded = append(folded, f)
		}
	}
	slices.Sort(folded)
	return Policy{work: work, explicit: explicit && work != "", terms: all, folded: slices.Compact(folded)}
}

// fold is the form text and terms are compared in: lower case, combining marks dropped, precomposed Latin
// letters reduced to their base letter ("Café" and "cafe" + U+0301 both become "cafe"). Folding the other
// way round (an ASCII term matching its accented spelling) only hides more, which is the safe side.
func fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 0x300 && r <= 0x36f:
		case r >= 0xc0 && r < 0x250:
			if f, ok := foldLatin[r]; ok {
				b.WriteString(f)
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Work is the work profile name in lower case ("" = none known).
func (p Policy) Work() string { return p.work }

// Terms lists the restricted terms, lower case.
func (p Policy) Terms() []string { return slices.Clone(p.terms) }

// IsWork reports whether a project with this profile is a work project, which stays out of Telegram,
// the autopilot, routine messages and the agents' tools. A project without a profile is not one.
// Fail closed: without a known work profile name every profile counts, and when the name is only the
// built-in default (work_profile_name is not set) every profile but the "private" one Baton gives its
// default root counts too, so a configuration that forgot to name its work profile never exposes it.
func (p Policy) IsWork(profile string) bool {
	if profile == "" {
		return false
	}
	if p.work == "" || strings.EqualFold(profile, p.work) {
		return true
	}
	return !p.explicit && !strings.EqualFold(profile, PrivateProfile)
}

// PrivateProfile is the profile of ordinary (non-work) projects; it is never a work profile.
const PrivateProfile = "private"

// Mentions reports whether s contains a restricted term, in any case.
func (p Policy) Mentions(s string) bool {
	if len(p.folded) == 0 || s == "" {
		return false
	}
	s = fold(s)
	for _, t := range p.folded {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// Hidden reports whether a project (profile, name) must stay out of what leaves Baton: it is a work
// project, or its name mentions a restricted term.
func (p Policy) Hidden(profile, name string) bool { return p.IsWork(profile) || p.Mentions(name) }

// PseudonymPrefix is "<work>-", the start of the name a work project with uploads off goes by on the
// server ("" without a work profile name).
func (p Policy) PseudonymPrefix() string {
	if p.work == "" {
		return ""
	}
	return p.work + "-"
}

// IsPseudonym reports whether s is a pseudonym: "<work>-<digits>", in any case.
func (p Policy) IsPseudonym(s string) bool {
	if p.work == "" {
		return false
	}
	n, ok := strings.CutPrefix(strings.ToLower(s), p.work+"-")
	if !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Reserved reports a name the chat never gives a new project: a pseudonym, or one that starts with
// the work profile name (when configured) or a restricted term, so a real project is never mistaken
// for a work project or a pseudonym. A name that only contains a term somewhere is allowed.
func (p Policy) Reserved(name string) bool {
	if p.IsPseudonym(name) {
		return true
	}
	lower := fold(name)
	if p.explicit && strings.HasPrefix(lower, fold(p.work)) {
		return true
	}
	for _, t := range p.folded {
		if strings.HasPrefix(lower, t) {
			return true
		}
	}
	return false
}

// Scanner finds a restricted term in text fed in pieces, across the pieces' boundaries, including a
// character cut in two by a boundary (the incomplete tail bytes wait for the next piece).
type Scanner struct {
	p     Policy
	keep  int
	tail  string
	pend  []byte // an incomplete UTF-8 sequence at the end of the last piece
	found bool
}

// NewScanner returns a scanner for p.
func (p Policy) NewScanner() *Scanner {
	longest := 0
	for _, t := range p.folded {
		longest = max(longest, len(t))
	}
	return &Scanner{p: p, keep: longest - 1}
}

// Write feeds the next piece of text.
func (s *Scanner) Write(b []byte) {
	if s.found || len(b) == 0 || len(s.p.folded) == 0 {
		return
	}
	data := append(s.pend, b...)
	cut := len(data)
	// hold back an incomplete character at the end
	for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
		if utf8.RuneStart(data[len(data)-i]) {
			if !utf8.FullRune(data[len(data)-i:]) {
				cut = len(data) - i
			}
			break
		}
	}
	s.pend = slices.Clone(data[cut:])
	chunk := s.tail + fold(string(data[:cut]))
	for _, t := range s.p.folded {
		if strings.Contains(chunk, t) {
			s.found = true
			return
		}
	}
	if len(chunk) > s.keep {
		s.tail = chunk[len(chunk)-s.keep:]
	} else {
		s.tail = chunk
	}
}

// Found reports whether a restricted term has been seen.
func (s *Scanner) Found() bool { return s.found }
