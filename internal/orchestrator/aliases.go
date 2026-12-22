package orchestrator

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"baton/internal/restrict"
)

// Aliases are other names a project goes by in the owner's words: the title of its brain note and the
// first heading of its README ("Garden House" for cabin-notes). They let a message name a project
// the way he thinks of it, in the catalogue and for /add.
const (
	maxAliases   = 4
	maxAliasLen  = 40
	minAliasLen  = 3
	readmeWindow = 8 << 10
)

// genericTitles are headings every note and README has: no project is called that. Czech ones too.
var genericTitles = setOf("status", "readme", "notes", "note", "todo", "api", "docs", "documentation", "overview", "history",
	"decisions", "plan", "backlog", "index", "stav", "poznamky", "prehled", "dokumentace", "historie", "rozhodnuti", "plan prace")

var (
	readmeH1RE    = regexp.MustCompile(`^# +(.+?)\s*#*\s*$`)
	mdImageRE     = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	mdLinkRE      = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	htmlTagRE     = regexp.MustCompile(`<[^>]*>`)
	titleSplitter = regexp.MustCompile(` [—–|-] |: `)
)

type readmeEntry struct {
	mtime int64
	size  int64
	title string
}

// aliasesFor collects the aliases of one tracked project. The note's title comes from the vault
// index (so a note that mentions a restricted term is never used), the README's heading from the repo; both
// are cleaned, shortened to a name, deduplicated against each other and the project's name and id.
func (s *Service) aliasesFor(name, id, repoPath, brainNote string) []string {
	var cands []string
	if brainNote != "" {
		for _, m := range s.notes() {
			if m.Path == brainNote && m.AliasTitle != "" {
				cands = append(cands, m.AliasTitle)
				break
			}
		}
	}
	if t := s.readmeTitle(repoPath); t != "" {
		cands = append(cands, t)
	}
	return cleanAliases(s.Cfg.Policy(), cands, name, id)
}

// cleanAliases turns raw titles into aliases: markdown removed, the part before a " - " or ": "
// kept as well, long ones, restricted ones and duplicates dropped.
func cleanAliases(pol restrict.Policy, titles []string, name, id string) []string {
	seen := map[string]bool{fold(name): true, fold(id): true}
	var out []string
	add := func(a string) {
		a = strings.Trim(a, " \t.,;:-—–*_`\"'")
		n := utf8.RuneCountInString(a)
		if n < minAliasLen || n > maxAliasLen || pol.Mentions(a) || strings.Contains(a, "://") || len(out) >= maxAliases || genericTitles[fold(a)] {
			return
		}
		if k := fold(a); !seen[k] {
			seen[k] = true
			out = append(out, a)
		}
	}
	for _, t := range titles {
		t = plainTitle(t)
		if t == "" || pol.Mentions(t) {
			continue
		}
		add(t)
		if loc := titleSplitter.FindStringIndex(t); loc != nil {
			add(t[:loc[0]])
		}
	}
	return out
}

// plainTitle strips Markdown and HTML from a heading and puts it on one line.
func plainTitle(t string) string {
	t = mdImageRE.ReplaceAllString(t, "")
	t = mdLinkRE.ReplaceAllString(t, "$1")
	t = htmlTagRE.ReplaceAllString(t, "")
	return oneLine(strings.NewReplacer("`", "", "**", "", "__", "").Replace(t))
}

// readmeTitle is the first "# " heading of the repo's README.md (outside code fences and front
// matter), "" when there is none. The file is opened with O_NOFOLLOW|O_NONBLOCK and read only when
// the open file is a regular one (so a symlink, a FIFO or a device is never read, with no check and
// open racing each other), and only its first 8 KB; the answer is cached until the file's size or
// mtime changes.
func (s *Service) readmeTitle(repoPath string) string {
	if repoPath == "" {
		return ""
	}
	p := filepath.Join(repoPath, "README.md")
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	s.readmeMu.Lock()
	defer s.readmeMu.Unlock()
	if c, ok := s.readme[p]; ok && c.mtime == fi.ModTime().UnixNano() && c.size == fi.Size() {
		return c.title
	}
	title := firstH1(f)
	if s.readme == nil || len(s.readme) > 500 {
		s.readme = map[string]readmeEntry{}
	}
	s.readme[p] = readmeEntry{mtime: fi.ModTime().UnixNano(), size: fi.Size(), title: title}
	return title
}

func firstH1(f io.Reader) string {
	buf, err := io.ReadAll(io.LimitReader(f, readmeWindow))
	if err != nil {
		return ""
	}
	text := strings.ReplaceAll(strings.ToValidUTF8(string(buf), ""), "\r\n", "\n")
	_, body := splitFrontmatter(text)
	fenced := false
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") || strings.HasPrefix(strings.TrimSpace(l), "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		if m := readmeH1RE.FindStringSubmatch(l); m != nil {
			return plainTitle(m[1])
		}
	}
	return ""
}
