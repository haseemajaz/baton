package agenttools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/brain"
	"baton/internal/restrict"
)

// Brain limits.
const (
	// MaxRead is the most of a note one brain_read returns.
	MaxRead = 20000
	// maxResults is the most notes one search returns.
	maxResults = 10
	// maxNoteBytes: a larger file is not a note an agent reads.
	maxNoteBytes = 1 << 20
	// indexTTL: the vault is scanned again after this long.
	indexTTL = 2 * time.Minute
)

type note struct {
	path, title, lower string
	work               bool // mentions a restricted term (path or text)
}

type noteIndex struct {
	at    time.Time
	notes []note
}

type searchArgs struct {
	Query string `json:"query" jsonschema:"words to look for"`
	Limit int    `json:"limit,omitempty" jsonschema:"at most this many notes (default and maximum 10)"`
}

type readArgs struct {
	Path   string `json:"path" jsonschema:"vault-relative path of the note, e.g. 02_Projects/X/X.md"`
	Offset int    `json:"offset,omitempty" jsonschema:"byte offset to continue a long note (next_offset of the previous read)"`
}

// ReadableFolders are the vault folders the tools serve: projects, methods and know-how. Everything
// else (the owner's context and people, trading, the inbox, the archive of raw conversations, the brain's
// own files) is out of their reach, and so are the unreviewed digests in 06_Knowledge/Digests. On the
// VM the runner unit is the boundary for the agent's own file access (a read-only tmpfs over the vault
// with these folders bound back, the digests masked); this list and the work-note filter are what the
// tools serve, not a boundary.
var ReadableFolders = []string{"02_Projects", "04_Methodology", "06_Knowledge"}

// AgentReadable reports whether a vault-relative note path lies in the folders agents may read (the
// dispatcher names a brain note's vault file in a prompt only then).
func AgentReadable(rel string) bool {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	_, ok := readableDir(clean)
	return ok && strings.Contains(clean, "/")
}

// readableDir reports whether rel (cleaned, slash-separated) lies in a readable folder or is one, and
// why not when it does not.
func readableDir(rel string) (string, bool) {
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if strings.HasPrefix(p, ".") {
			return "hidden or outside the vault", false
		}
	}
	top := ""
	for _, t := range ReadableFolders {
		if strings.EqualFold(parts[0], t) {
			top = t
		}
	}
	switch {
	case top == "":
		return "outside the readable folders", false
	case top == "06_Knowledge" && len(parts) > 1 && strings.EqualFold(parts[1], "Digests"):
		return "digest", false
	}
	return "", true
}

// readable reports whether the note at rel (relative to root) may be served, and why not.
func readable(root, rel string) (string, bool) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if why, ok := readableDir(rel); !ok {
		return why, false
	}
	if !strings.Contains(rel, "/") {
		return "outside the readable folders", false
	}
	if brain.IsConflictCopy(filepath.Join(root, filepath.FromSlash(rel))) {
		return "conflict copy", false
	}
	return "", true
}

// visible reports whether the grant's project may see a note: a note that mentions a restricted term
// (the work profile's name among them) is for work projects only. This is hygiene for what the tools
// return, not an access boundary.
func (s *Server) visible(g *grant, n note) bool { return !n.work || s.Policy.IsWork(g.Profile) }

func (s *Server) notes() []note {
	s.idxMu.Lock()
	defer s.idxMu.Unlock()
	if s.idx != nil && s.now().Sub(s.idx.at) < indexTTL {
		return s.idx.notes
	}
	s.idx = &noteIndex{at: s.now(), notes: scan(s.Vault.Root, s.Policy)}
	return s.idx.notes
}

// scan reads the notes of the readable folders. It never follows a symlink: a link may point into
// the archive or out of the vault.
func scan(root string, pol restrict.Policy) []note {
	if root == "" {
		return nil
	}
	var out []note
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil || rel == "." {
			return nil
		}
		if d.IsDir() {
			if _, ok := readableDir(filepath.ToSlash(rel)); !ok {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() || !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		if _, ok := readable(root, rel); !ok {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > maxNoteBytes {
			return nil
		}
		b, rerr2 := os.ReadFile(p)
		if rerr2 != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		lower := strings.ToLower(string(b))
		out = append(out, note{path: rel, title: noteTitle(string(b), rel), lower: lower,
			work: pol.Mentions(lower) || pol.Mentions(rel)})
		return nil
	})
	return out
}

// noteTitle is the frontmatter title, else the first heading, else the file name.
func noteTitle(text, rel string) string {
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if t, ok := strings.CutPrefix(l, "title:"); ok && strings.TrimSpace(t) != "" {
			return strings.Trim(strings.TrimSpace(t), `"'`)
		}
		if t, ok := strings.CutPrefix(l, "# "); ok {
			return strings.TrimSpace(t)
		}
	}
	return strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
}

// maxQuery and maxQueryWords bound a search: every word is looked for in every note, in Baton's own process.
const (
	maxQuery      = 300 // characters
	maxQueryWords = 20
)

// queryWords are the distinct words of a query.
func queryWords(q string) []string {
	var out []string
	for _, w := range strings.Fields(strings.ToLower(q)) {
		if w = strings.Trim(w, `.,;:!?"'()[]`); utf8.RuneCountInString(w) >= 2 && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

func (s *Server) brainSearch(ctx context.Context, g *grant, in searchArgs) (string, error) {
	if utf8.RuneCountInString(in.Query) > maxQuery {
		s.refused(g, ToolBrainSearch, "query is too long", "")
		return "", fmt.Errorf("query is too long: at most %d characters", maxQuery)
	}
	words := queryWords(in.Query)
	if len(words) == 0 {
		s.refused(g, ToolBrainSearch, "query has no words", "")
		return "", errors.New("query has no words")
	}
	if len(words) > maxQueryWords {
		s.refused(g, ToolBrainSearch, "query has too many words", "")
		return "", fmt.Errorf("query has too many words: at most %d", maxQueryWords)
	}
	limit := in.Limit
	if limit <= 0 || limit > maxResults {
		limit = maxResults
	}
	type hit struct {
		n     note
		score int
	}
	var hits []hit
	for _, n := range s.notes() {
		if err := ctx.Err(); err != nil { // the client is gone
			return "", err
		}
		if !s.visible(g, n) {
			continue
		}
		sc := 0
		for _, w := range words {
			if strings.Contains(strings.ToLower(n.title), w) {
				sc += 5
			}
			if strings.Contains(strings.ToLower(n.path), w) {
				sc += 3
			}
			sc += min(strings.Count(n.lower, w), 10)
		}
		if sc > 0 {
			hits = append(hits, hit{n, sc})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].n.path < hits[j].n.path
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	s.auditRead(g, ToolBrainSearch, fmt.Sprintf("(%d results)", len(hits)))
	if len(hits) == 0 {
		return "No notes match.", nil
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s | %s\n  %s\n", h.n.path, h.n.title, matchLine(h.n.lower, words))
	}
	return b.String(), nil
}

// matchLine is the first line holding a query word, clipped.
func matchLine(lower string, words []string) string {
	for _, l := range strings.Split(lower, "\n") {
		for _, w := range words {
			if strings.Contains(l, w) {
				return clip(strings.TrimSpace(l), 160)
			}
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// errNoNote is the one answer for a note that does not exist and one the run may not see.
var errNoNote = errors.New("no such note")

func (s *Server) brainRead(g *grant, in readArgs) (string, error) {
	rel := strings.TrimSpace(in.Path)
	text, why, err := s.readNote(g, rel)
	switch {
	case why != "":
		s.refused(g, ToolBrainRead, why, rel)
		return "", errNoNote
	case err != nil:
		s.refused(g, ToolBrainRead, err.Error(), rel)
		return "", err
	}
	off := in.Offset
	if off < 0 || off > len(text) {
		s.refused(g, ToolBrainRead, "offset outside the note", rel)
		return "", fmt.Errorf("offset %d is outside the note (%d bytes)", in.Offset, len(text))
	}
	for off > 0 && off < len(text) && !utf8.RuneStart(text[off]) {
		off--
	}
	end := min(off+MaxRead, len(text))
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	s.auditRead(g, ToolBrainRead, clip(printable(filepath.ToSlash(filepath.Clean(rel))), 120))
	out := text[off:end]
	if end < len(text) {
		out += fmt.Sprintf("\n\n[truncated: call brain_read again with offset %d; next_offset=%d of %d bytes]", end, end, len(text))
	}
	return out, nil
}

// readNote returns a note's text, or why the run may not have it. Every such reason is answered with
// the same "no such note"; only the audit event names it.
func (s *Server) readNote(g *grant, rel string) (text, why string, err error) {
	if s.Vault.Root == "" {
		return "", "", errors.New("no vault on this server")
	}
	if rel == "" || filepath.IsAbs(rel) || !strings.EqualFold(filepath.Ext(rel), ".md") {
		return "", "not a note path", nil
	}
	root, err := filepath.EvalSymlinks(s.Vault.Root)
	if err != nil {
		return "", "", errors.New("vault unreadable")
	}
	if why, ok := readable(root, rel); !ok {
		return "", why, nil
	}
	file, err := s.Vault.File(rel) // refuses absolute paths, .. and anything outside the vault
	if err != nil {
		return "", "outside the vault", nil
	}
	// The real file (symlinks resolved) must be a readable note of the same vault too.
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", "missing", nil
	}
	realRel, err := filepath.Rel(root, real)
	if err != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
		return "", "link out of the vault", nil
	}
	if why, ok := readable(root, realRel); !ok {
		return "", "link to a note that is " + why, nil
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxNoteBytes {
		return "", "not a note file", nil
	}
	b, err := os.ReadFile(real)
	if err != nil {
		return "", "unreadable", nil
	}
	lower := strings.ToLower(string(b))
	if !s.visible(g, note{work: s.Policy.Mentions(lower) || s.Policy.Mentions(realRel)}) {
		return "", "work note", nil
	}
	return string(b), "", nil
}
