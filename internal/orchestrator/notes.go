package orchestrator

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/restrict"
)

// Excerpts are how many vault notes go into a prompt and how much of each.
const (
	MaxExcerpts     = 6
	ExcerptChars    = 800
	maxIndexedNotes = 5000
	maxNoteRead     = 64 << 10
	// maxNoteScan is the largest note that is scanned for restricted terms; a larger one is skipped entirely.
	maxNoteScan  = 2 << 20
	indexTTL     = 60 * time.Second
	minNoteScore = 3
)

// skippedDirs are not searched: the archive holds raw conversations, the log
// is noise, _brain is the brain's own state and Digests are unreviewed.
var skippedDirs = map[string]bool{"09_Archive": true, "08_Log": true, "_brain": true, "Digests": true}

var (
	conflictRE = regexp.MustCompile(` [0-9]+\.md$|\.sync-conflict-`)
	headingRE  = regexp.MustCompile(`(?m)^#{1,4} +(.+)$`)
)

// noteMeta is what the keyword score needs from one note, and the start of its
// text for the prompt. It is built from the server's own copy of the vault.
type noteMeta struct {
	Path  string // vault-relative, slash separated
	Title string
	// AliasTitle is the note's own title for use as an alias: the front matter's title or its first
	// level-1 heading, "" when there is neither (a "## Status" is no title).
	AliasTitle string
	titleW     map[string]bool
	pathW      map[string]bool
	headW      map[string]bool
	statW      map[string]bool
	Head       string
}

type noteIndex struct {
	at    time.Time
	notes []noteMeta
}

// notes returns the cached index of the vault, rebuilt at most every minute.
// The mutex guards only the cache; the scan itself runs unlocked-by-others
// and never touches a lock the dispatcher uses.
func (s *Service) notes() []noteMeta {
	if s.Vault.Root == "" {
		return nil
	}
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	if s.idx != nil && s.now().Sub(s.idx.at) < indexTTL {
		return s.idx.notes
	}
	s.idx = &noteIndex{at: s.now(), notes: scanVault(s.Vault.Root, s.Cfg.Policy())}
	return s.idx.notes
}

// scanVault indexes the notes under root. It never follows a symlink, skips
// the archive, hidden and conflict-copy files, and every note that mentions
// a restricted term (the work profile name among them): a note of a pseudonymised
// project would carry its real name, which the server cannot tell apart from the others.
func scanVault(root string, pol restrict.Policy) []noteMeta {
	var out []noteMeta
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || skippedDirs[name]) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".md") || strings.HasPrefix(name, ".") || conflictRE.MatchString(name) {
			return nil
		}
		if len(out) >= maxIndexedNotes {
			return fs.SkipAll
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if m, ok := readNote(pol, p, filepath.ToSlash(rel)); ok {
			out = append(out, m)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func readNote(pol restrict.Policy, abs, rel string) (noteMeta, bool) {
	f, err := os.Open(abs)
	if err != nil {
		return noteMeta{}, false
	}
	defer func() { _ = f.Close() }()
	if pol.Mentions(rel) {
		return noteMeta{}, false
	}
	// The whole note is scanned for restricted terms (a bounded, buffer-by-buffer read, so a mention after the
	// excerpt window still counts) and a note larger than maxNoteScan is skipped entirely: what cannot
	// be checked is not offered.
	head := make([]byte, maxNoteRead)
	hn, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return noteMeta{}, false
	}
	head = head[:hn]
	scan := pol.NewScanner()
	scan.Write(head)
	total := int64(hn)
	buf := make([]byte, 32<<10)
	for hn == maxNoteRead && len(pol.Terms()) > 0 { // nothing to look for: no need to read the rest
		k, rerr := f.Read(buf)
		scan.Write(buf[:k])
		if total += int64(k); total > maxNoteScan {
			return noteMeta{}, false
		}
		if rerr != nil {
			break
		}
	}
	if scan.Found() {
		return noteMeta{}, false
	}
	text := strings.ReplaceAll(strings.ToValidUTF8(string(head), ""), "\r\n", "\n")
	front, body := splitFrontmatter(text)
	title := ""
	for _, l := range strings.Split(front, "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "title" {
			title = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	aliasTitle := title
	if aliasTitle == "" {
		aliasTitle = firstH1(strings.NewReader(body)) // outside code fences
	}
	var heads []string
	for _, m := range headingRE.FindAllStringSubmatch(body, 40) {
		heads = append(heads, m[1])
		if title == "" {
			title = m[1]
		}
	}
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(rel), ".md")
	}
	return noteMeta{
		Path: rel, Title: oneLine(title), AliasTitle: oneLine(aliasTitle), titleW: set(words(title)), pathW: set(words(strings.ReplaceAll(rel, "/", " "))),
		headW: set(words(strings.Join(heads, " "))), statW: set(words(statusSection(body))),
		Head: clip(strings.TrimSpace(oneLine(body)), ExcerptChars),
	}, true
}

// splitFrontmatter separates a leading "---" block from the body.
func splitFrontmatter(text string) (front, body string) {
	if !strings.HasPrefix(text, "---\n") {
		return "", text
	}
	rest := text[4:]
	if i := strings.Index(rest, "\n---\n"); i >= 0 {
		return rest[:i], rest[i+5:]
	}
	return "", text
}

var (
	statusHeadRE = regexp.MustCompile(`(?m)^## +Status *$`)
	nextHeadRE   = regexp.MustCompile(`(?m)^## `)
)

// statusSection is the text of the note's "## Status" section, up to 600 chars.
func statusSection(body string) string {
	loc := statusHeadRE.FindStringIndex(body)
	if loc == nil {
		return ""
	}
	rest := body[loc[1]:]
	if n := nextHeadRE.FindStringIndex(rest); n != nil {
		rest = rest[:n[0]]
	}
	return clip(strings.TrimSpace(rest), 600)
}

func set(ws []string) map[string]bool {
	m := make(map[string]bool, len(ws))
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// Excerpt is one note offered to the model.
type Excerpt struct {
	Path, Title, Text string
}

// pickNotes ranks notes by a plain keyword score of the message against their
// titles, paths, headings and Status sections (no embeddings) and returns the
// best n whose score reaches the minimum.
func pickNotes(notes []noteMeta, msg string, n int) []Excerpt {
	ws := words(msg)
	if len(ws) == 0 {
		return nil
	}
	type scored struct {
		m     noteMeta
		score int
	}
	var all []scored
	for _, m := range notes {
		sc := 0
		for _, w := range ws {
			if m.titleW[w] {
				sc += 4
			}
			if m.pathW[w] {
				sc += 2
			}
			if m.headW[w] {
				sc += 2
			}
			if m.statW[w] {
				sc++
			}
		}
		if sc >= minNoteScore {
			all = append(all, scored{m, sc})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })
	var out []Excerpt
	for _, c := range all {
		if len(out) == n {
			break
		}
		out = append(out, Excerpt{Path: c.m.Path, Title: c.m.Title, Text: c.m.Head})
	}
	return out
}
