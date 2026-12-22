package brain

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const projectsDir = "02_Projects"

// excerptReadLimit bounds how much of a note Excerpt reads (a huge note must not cost memory or time).
const excerptReadLimit = 1 << 20

// ProjectNotes lists the notes under 02_Projects/ as vault-relative slash paths, sorted. It skips
// *_History.md, hidden files and dirs, and iCloud conflict copies ("<name> 2.md" next to "<name>.md").
func (v Vault) ProjectNotes() ([]string, error) {
	base := filepath.Join(v.Root, projectsDir)
	var out []string
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") && p != base {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(name, ".md") || isHistory(name) || isConflictCopy(p) {
			return nil
		}
		rel, err := filepath.Rel(v.Root, p)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func isHistory(name string) bool {
	return len(name) >= len("_History.md") && strings.EqualFold(name[len(name)-len("_History.md"):], "_History.md")
}

var conflictSuffixRE = regexp.MustCompile(` [0-9]+\.md$`)

// syncthingConflictRE matches Syncthing conflict files: "<name>.sync-conflict-<date>-<time>[-<id>].md".
var syncthingConflictRE = regexp.MustCompile(`\.sync-conflict-[0-9]{8}-[0-9]{6}(-[A-Za-z0-9]+)?\.md$`)

// isConflictCopy reports whether p is a Syncthing conflict file ("<name>.sync-conflict-...md",
// whether or not the original exists) or "<name> <digits>.md" with "<name>.md" present (the
// brain's maintenance.conflict_files rule).
func isConflictCopy(p string) bool {
	if syncthingConflictRE.MatchString(p) {
		return true
	}
	if !conflictSuffixRE.MatchString(p) {
		return false
	}
	_, err := os.Stat(conflictSuffixRE.ReplaceAllString(p, ".md"))
	return err == nil
}

// IsConflictCopy reports whether the absolute path p is an iCloud or Syncthing conflict copy
// (see isConflictCopy). Read-only; exported for the knowledge map, which leaves them out.
func IsConflictCopy(p string) bool { return isConflictCopy(p) }

// Match ranks project notes for a repo name (or path; its base name is used), best first.
// Names are compared normalised (lowercase, non-alphanumerics dropped, so `_`, `-`, spaces and
// CamelCase boundaries are equivalent). Tiers:
//  1. equal normalised names;
//  2. one normalised name contains the other, the shorter having at least 4 characters, ranked by
//     length ratio (closer lengths first);
//  3. word-token similarity (tokens split at `_`/`-`/space and CamelCase): Jaccard >= 0.5 with
//     shared tokens of at least 4 characters in total, which catches reordered or extra words.
//
// Ties sort by path. *_History.md notes are never returned.
func Match(name string, notes []string) []string {
	base := filepath.Base(strings.TrimSpace(name))
	n := normalize(base)
	if n == "" {
		return nil
	}
	nt := tokens(base)
	type cand struct {
		path  string
		score float64
	}
	var cands []cand
	for _, note := range notes {
		nb := path.Base(filepath.ToSlash(note))
		if isHistory(nb) || !strings.HasSuffix(nb, ".md") {
			continue
		}
		stem := strings.TrimSuffix(nb, ".md")
		if s := matchScore(n, nt, normalize(stem), tokens(stem)); s > 0 {
			cands = append(cands, cand{note, s})
		}
	}
	slices.SortFunc(cands, func(a, b cand) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.path
	}
	return out
}

func matchScore(a string, at []string, b string, bt []string) float64 {
	if a == b {
		return 3
	}
	short, long := a, b
	if len(short) > len(long) {
		short, long = long, short
	}
	if len([]rune(short)) >= 4 && strings.Contains(long, short) {
		return 2 + float64(len(short))/float64(len(long))
	}
	at, bt = mergeTokens(at, bt), mergeTokens(bt, at)
	shared, sharedLen := 0, 0
	set := map[string]bool{}
	for _, t := range at {
		set[t] = true
	}
	union := len(set)
	seen := map[string]bool{}
	for _, t := range bt {
		if seen[t] {
			continue
		}
		seen[t] = true
		if set[t] {
			shared++
			sharedLen += len([]rune(t))
		} else {
			union++
		}
	}
	if union == 0 || sharedLen < 4 {
		return 0
	}
	if j := float64(shared) / float64(union); j >= 0.5 {
		return 1 + j
	}
	return 0
}

// mergeTokens joins adjacent tokens of ts whose concatenation is a token of other, so CamelCase
// and run-together spellings agree ("TeamViewer" -> team, viewer vs "teamviewer").
func mergeTokens(ts, other []string) []string {
	set := map[string]bool{}
	for _, t := range other {
		set[t] = true
	}
	out := make([]string, 0, len(ts))
	for i := 0; i < len(ts); i++ {
		if i+1 < len(ts) && !set[ts[i]] && set[ts[i]+ts[i+1]] {
			out = append(out, ts[i]+ts[i+1])
			i++
			continue
		}
		out = append(out, ts[i])
	}
	return out
}

// normalize lowercases s and drops everything that is not a letter or digit.
func normalize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// tokens splits s into lowercase words at non-alphanumerics and CamelCase boundaries
// ("APIGateway" -> api, gateway; "x509CertCheck" -> x509, cert, check). Digits stay with their word.
func tokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

// Sections, ported from the brain's notes.find_section: ATX headings, headings inside fenced code
// blocks ignored, a level-2 section runs to the next heading of level <= 2.

var (
	headingRE = regexp.MustCompile(`(?m)^(#{1,6})[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	fenceRE   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
)

func fenceSpans(body string) [][2]int {
	var spans [][2]int
	pos, start, opener := 0, 0, ""
	for _, line := range strings.SplitAfter(body, "\n") {
		if line == "" {
			continue
		}
		m := fenceRE.FindStringSubmatch(line)
		switch {
		case opener == "" && m != nil:
			opener, start = m[1], pos
		case opener != "" && m != nil && m[1][0] == opener[0] && len(m[1]) >= len(opener) &&
			strings.TrimLeft(strings.TrimSpace(line), opener[:1]) == "":
			spans = append(spans, [2]int{start, pos + len(line)})
			opener = ""
		}
		pos += len(line)
	}
	if opener != "" {
		spans = append(spans, [2]int{start, len(body)})
	}
	return spans
}

func sectionName(s string) string {
	return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "#"))
}

// findSection returns the byte range of the content under "## section" (after the heading line's
// text, up to the next heading of level <= 2), or ok=false.
func findSection(body, section string) (start, stop int, ok bool) {
	fences := fenceSpans(body)
	type head struct{ start, end, level int }
	var heads []head
	var texts []string
	for _, m := range headingRE.FindAllStringSubmatchIndex(body, -1) {
		inFence := slices.ContainsFunc(fences, func(f [2]int) bool { return f[0] <= m[0] && m[0] < f[1] })
		if !inFence {
			heads = append(heads, head{m[0], m[1], m[3] - m[2]})
			texts = append(texts, strings.TrimSpace(body[m[4]:m[5]]))
		}
	}
	want := strings.ToLower(sectionName(section))
	for i, h := range heads {
		if h.level != 2 || strings.ToLower(texts[i]) != want {
			continue
		}
		stop = len(body)
		for _, nx := range heads[i+1:] {
			if nx.level <= 2 {
				stop = nx.start
				break
			}
		}
		return h.end, stop, true
	}
	return 0, 0, false
}

// Status returns the trimmed body of the note's "## Status" section ("" when missing) and its
// frontmatter `updated` value ("" when absent). Read-only; no lock is taken.
func (v Vault) Status(rel string) (text, updated string, err error) {
	abs, _, err := v.resolve(rel)
	if err != nil {
		return "", "", err
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "", "", err
	}
	s, _ := toLF(b)
	body := s
	if fa, fz, bs, ok := frontmatter(s); ok {
		updated = fmValue(s[fa:fz], "updated")
		body = s[bs:]
	}
	if start, stop, ok := findSection(body, "Status"); ok {
		text = strings.TrimSpace(body[start:stop])
	}
	return text, updated, nil
}

// Section returns the trimmed body of the note's "## name" section (case-insensitive), "" when the
// note has none. Read-only; no lock is taken.
func (v Vault) Section(rel, name string) (string, error) {
	abs, _, err := v.resolve(rel)
	if err != nil {
		return "", err
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, excerptReadLimit)) // like Excerpt: a huge note is read only so far
	if err != nil {
		return "", err
	}
	s, _ := toLF(b)
	body := s
	if _, _, bs, ok := frontmatter(s); ok {
		body = s[bs:]
	}
	if start, stop, ok := findSection(body, name); ok {
		return strings.TrimSpace(body[start:stop]), nil
	}
	return "", nil
}

// Excerpt returns at most max runes of the note's "## Status" section, or of its body (frontmatter
// removed) when it has none, with fromStatus telling which. Cut text ends with "…". Only the first
// 1 MiB of the note is read. Read-only, no lock; the path is resolved like every other vault path (no escape from the vault, no "..").
func (v Vault) Excerpt(rel string, max int) (text string, fromStatus bool, err error) {
	abs, _, err := v.resolve(rel)
	if err != nil {
		return "", false, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, excerptReadLimit))
	if err != nil {
		return "", false, err
	}
	s, _ := toLF(b)
	body := s
	if _, _, bs, ok := frontmatter(s); ok {
		body = s[bs:]
	}
	text = strings.TrimSpace(body)
	if start, stop, ok := findSection(body, "Status"); ok {
		if st := strings.TrimSpace(body[start:stop]); st != "" {
			text, fromStatus = st, true
		}
	}
	if r := []rune(text); max > 0 && len(r) > max {
		text = strings.TrimRight(string(r[:max]), " \t\n") + "…"
	}
	return text, fromStatus, nil
}

// AppendSection appends text as new line(s) at the end of the note's "## section" (adding the
// section at the end of the note when missing), with the same body result as the brain's
// append_section. If the note has frontmatter, `updated` is set to today (no other key changes);
// a note without frontmatter keeps none. The note must exist: new notes are made with Create.
func (v Vault) AppendSection(rel, section, text string) error {
	rel, err := notePath(rel)
	if err != nil {
		return err
	}
	abs, err := v.writable(rel)
	if err != nil {
		return err
	}
	name := sectionName(section)
	text = strings.TrimSpace(text)
	if name == "" || text == "" {
		return fmt.Errorf("%w: section and text are required", ErrInvalid)
	}
	return v.locked(abs, func() error {
		b, err := os.ReadFile(abs)
		if err != nil {
			return fmt.Errorf("brain: note %s: %w", rel, err)
		}
		s, crlf := toLF(b)
		head, body := "", s
		if fa, fz, bs, ok := frontmatter(s); ok {
			inner := s[fa:fz]
			if err := checkFrontmatter(inner); err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			head = s[:fa] + setUpdated(inner, v.today()) + s[fz:bs]
			body = s[bs:]
		}
		if start, stop, ok := findSection(body, name); ok {
			old := strings.Trim(body[start:stop], "\n")
			next := text
			if strings.TrimSpace(old) != "" {
				next = old + "\n" + text
			}
			rest := body[stop:]
			body = body[:start] + "\n\n" + next + "\n"
			if rest != "" {
				body += "\n" + rest
			}
		} else {
			body = strings.TrimRightFunc(body, unicode.IsSpace) + "\n\n## " + name + "\n\n" + text + "\n"
		}
		return writeAtomic(abs, fromLF(head+body, crlf))
	})
}

// Create writes a new note (refusing an existing one) in the brain's create format: frontmatter
// title, type: knowledge, tags, created, updated, source: baton, then "# title" and body.
func (v Vault) Create(rel, title string, tags []string, body string) error {
	rel, err := notePath(rel)
	if err != nil {
		return err
	}
	abs, err := v.writable(rel)
	if err != nil {
		return err
	}
	title = oneLine(title)
	if title == "" {
		return fmt.Errorf("%w: title is required", ErrInvalid)
	}
	qt := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = oneLine(t); t != "" {
			qt = append(qt, yamlScalar(t, true))
		}
	}
	d := v.today()
	doc := "---\ntitle: " + yamlScalar(title, false) + "\ntype: knowledge\ntags: [" + strings.Join(qt, ", ") +
		"]\ncreated: " + d + "\nupdated: " + d + "\nsource: " + client + "\n---\n\n# " + title + "\n\n" +
		strings.TrimSpace(body) + "\n"
	return v.locked(abs, func() error {
		if _, err := os.Lstat(abs); err == nil {
			return fmt.Errorf("%w: %s", ErrExists, rel)
		}
		return writeAtomic(abs, []byte(doc))
	})
}

// Log appends "- HH:MM · baton · <summary>[ · [[link]] ...]" to 08_Log/YYYY/YYYY-MM-DD.md, creating
// the day file with the brain's log frontmatter when missing (same format as brain_log).
func (v Vault) Log(summary string, links ...string) error {
	summary = oneLine(summary)
	if summary == "" {
		return fmt.Errorf("%w: summary is required", ErrInvalid)
	}
	now := v.clock()
	d := now.Format(time.DateOnly)
	var targets []string
	for _, l := range links {
		if t := strings.Trim(strings.TrimSpace(l), "[]"); t != "" {
			targets = append(targets, "[["+strings.TrimSuffix(t, ".md")+"]]")
		}
	}
	line := "- " + now.Format("15:04") + " · " + client + " · " + summary
	if len(targets) > 0 {
		line += " · " + strings.Join(targets, " ")
	}
	rel := "08_Log/" + d[:4] + "/" + d + ".md"
	abs, err := v.writable(rel)
	if err != nil {
		return err
	}
	return v.locked(abs, func() error {
		var text string
		b, err := os.ReadFile(abs)
		switch {
		case err == nil:
			s, crlf := toLF(b)
			text = string(fromLF(strings.TrimRight(s, "\n")+"\n"+line+"\n", crlf))
		case errors.Is(err, fs.ErrNotExist):
			text = "---\ntitle: Log " + d + "\ntype: log\ncreated: " + d + "\n---\n\n# Log " + d + "\n\n" + line + "\n"
		default:
			return err
		}
		return writeAtomic(abs, []byte(text))
	})
}

// toLF returns the note with CRLF line ends converted to LF (the brain reads with universal
// newlines) and whether the note used CRLF, so a write can restore the note's own line ends.
func toLF(b []byte) (string, bool) {
	s := string(b)
	if !strings.Contains(s, "\r\n") {
		return s, false
	}
	return strings.ReplaceAll(s, "\r\n", "\n"), true
}

func fromLF(s string, crlf bool) []byte {
	if crlf {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	return []byte(s)
}

const (
	inboxDir = "07_Inbox"
	logDir   = "08_Log"
)

// Health is a read-only snapshot of the vault for the Brain view.
//
// Folders counts .md files (recursively) per top-level folder, 09_Archive included. Notes counts
// every .md file outside 09_Archive (root files included). TodayLog counts "- " lines in today's
// 08_Log/YYYY/YYYY-MM-DD.md. Inbox counts .md files in 07_Inbox. Conflicts lists iCloud conflict
// copies ("<name> <digits>.md" next to "<name>.md") and Syncthing conflict files
// ("<name>.sync-conflict-*.md") outside 09_Archive as vault-relative slash paths, sorted; iCloud
// copies block writes to their note. Hidden files and folders are skipped.
type Health struct {
	Folders   map[string]int `json:"folders"`
	TodayLog  int            `json:"today_log"`
	Inbox     int            `json:"inbox"`
	Conflicts []string       `json:"conflicts"`
	Notes     int            `json:"notes"`
}

// Health walks the vault (read-only, no lock, symlinks not followed).
func (v Vault) Health() (Health, error) {
	h := Health{Folders: map[string]int{}, Conflicts: []string{}}
	err := filepath.WalkDir(v.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == v.Root {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(v.Root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		top, _, nested := strings.Cut(rel, "/")
		if d.IsDir() {
			if !nested {
				h.Folders[top] += 0
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(name, ".md") {
			return nil
		}
		if !nested {
			h.Notes++
			return nil
		}
		h.Folders[top]++
		if strings.EqualFold(top, archiveDir) {
			return nil
		}
		h.Notes++
		if top == inboxDir {
			h.Inbox++
		}
		if isConflictCopy(p) {
			h.Conflicts = append(h.Conflicts, rel)
		}
		return nil
	})
	if err != nil {
		return h, fmt.Errorf("brain health: %w", err)
	}
	slices.Sort(h.Conflicts)
	d := v.today()
	b, err := os.ReadFile(filepath.Join(v.Root, logDir, d[:4], d+".md"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return h, fmt.Errorf("brain health: today's log: %w", err)
	}
	s, _ := toLF(b)
	for line := range strings.SplitSeq(s, "\n") {
		if strings.HasPrefix(line, "- ") {
			h.TodayLog++
		}
	}
	return h, nil
}
