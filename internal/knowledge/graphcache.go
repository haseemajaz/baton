package knowledge

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/brain"
)

// GraphRecheck is how often the vault is scanned for changes at most.
const GraphRecheck = 60 * time.Second

// ErrNoNote is returned for a path that is not a note of the graph.
var ErrNoNote = errors.New("knowledge: not a note in the graph")

// GraphCache builds the link graph of the vault at Root and keeps it until a note changes. A scan
// of file names, sizes and modification times runs at most every Recheck; only notes whose size or
// mtime changed are read again. Safe for concurrent use. The vault is only read.
//
// The graph without 09_Archive and the one with it are separate scopes, each with its own lock and
// its own parse cache: a slow build of one (the archive is thousands of files) never holds up the
// other, and neither evicts the other's parsed notes.
type GraphCache struct {
	Root string
	// Recheck is the scan interval (0 = GraphRecheck). Now is the clock (nil = time.Now).
	Recheck time.Duration
	Now     func() time.Time
	// NotDownloaded reports files whose content is not on this machine; they are left out and never
	// opened (nil = Dataless: iCloud Drive's evicted files on macOS).
	NotDownloaded func(fs.FileInfo) bool

	scopes [2]scope // [0] without 09_Archive, [1] with it
}

type parsedNote struct {
	mtime time.Time
	size  int64
	links []string
}

type scope struct {
	mu      sync.Mutex
	checked time.Time
	sig     uint64
	graph   *Graph
	parsed  map[string]parsedNote // vault-relative path -> links of the version seen
}

// NewGraphCache returns a cache for the vault at root.
func NewGraphCache(root string) *GraphCache { return &GraphCache{Root: root} }

func (c *GraphCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *GraphCache) skip() func(fs.FileInfo) bool {
	if c.NotDownloaded != nil {
		return c.NotDownloaded
	}
	return Dataless
}

func (c *GraphCache) scope(archive bool) *scope {
	if archive {
		return &c.scopes[1]
	}
	return &c.scopes[0]
}

// Graph returns the whole graph (not capped), with 09_Archive when archive is true. The result is
// shared: callers must not change it.
func (c *GraphCache) Graph(archive bool) (*Graph, error) {
	sc := c.scope(archive)
	sc.mu.Lock()
	defer sc.mu.Unlock()
	every := c.Recheck
	if every <= 0 {
		every = GraphRecheck
	}
	now := c.now()
	if sc.graph != nil && now.Sub(sc.checked) < every {
		return sc.graph, nil
	}
	files, notDownloaded, err := walkNotes(c.Root, archive, c.skip())
	if err != nil {
		return nil, fmt.Errorf("knowledge map: scan vault: %w", err)
	}
	sig := signature(files, notDownloaded)
	sc.checked = now
	if sc.graph != nil && sc.sig == sig {
		return sc.graph, nil
	}
	if sc.parsed == nil {
		sc.parsed = map[string]parsedNote{}
	}
	g := build(files, notDownloaded, func(f noteFile) []string { return c.linksOf(sc, f) }, now)
	sc.sig, sc.graph = sig, g
	// Far more cached parses than notes means notes were deleted: start over rather than grow.
	if len(sc.parsed) > 2*len(files)+64 {
		clear(sc.parsed)
	}
	return g, nil
}

// linksOf returns a note's link targets, reading it only when it changed since the last read.
// The caller holds sc.mu.
func (c *GraphCache) linksOf(sc *scope, f noteFile) []string {
	if p, ok := sc.parsed[f.rel]; ok && p.mtime.Equal(f.mtime) && p.size == f.size {
		return p.links
	}
	p := parsedNote{mtime: f.mtime, size: f.size}
	if body, err := readHead(filepath.Join(c.Root, filepath.FromSlash(f.rel))); err == nil {
		p.links = ParseLinks(strings.ReplaceAll(body, "\r\n", "\n"))
	}
	sc.parsed[f.rel] = p
	return p.links
}

func signature(files []noteFile, notDownloaded int) uint64 {
	h := fnv.New64a()
	for _, f := range files {
		_, _ = h.Write([]byte(f.rel + "\x00" + strconv.FormatInt(f.mtime.UnixNano(), 10) + "\x00" + strconv.FormatInt(f.size, 10) + "\n"))
	}
	_, _ = h.Write([]byte("nd" + strconv.Itoa(notDownloaded)))
	return h.Sum64()
}

// Excerpt returns the title and the first ExcerptRunes of the "## Status" section of the note at
// rel (of its body when it has no Status) and whether it came from Status. rel must be a note of
// the graph (with 09_Archive when archive is true), so nothing else in the vault can be read
// through it, and a note that has since been evicted from this machine is not opened; otherwise
// ErrNoNote. The file is read outside any lock.
func (c *GraphCache) Excerpt(vault brain.Vault, rel string, archive bool) (title, text string, fromStatus bool, err error) {
	g, err := c.Graph(archive)
	if err != nil {
		return "", "", false, err
	}
	i := g.Index(rel)
	if i < 0 {
		return "", "", false, ErrNoNote
	}
	if fi, serr := os.Lstat(filepath.Join(c.Root, filepath.FromSlash(rel))); serr != nil || !fi.Mode().IsRegular() || c.skip()(fi) {
		return "", "", false, ErrNoNote
	}
	text, fromStatus, err = vault.Excerpt(rel, ExcerptRunes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", false, ErrNoNote
		}
		return "", "", false, err
	}
	return g.Nodes[i].Title, text, fromStatus, nil
}
