package knowledge

import (
	"cmp"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"baton/internal/brain"
)

// The knowledge map: the vault's notes as a graph, edges from [[wikilinks]]. Everything here is
// read-only; note bodies are read to find links and are never returned.

const (
	archiveTop = "09_Archive"
	// stateTop is the brain's own state directory ("_brain/state"): machine files, not knowledge.
	stateTop = "_brain"
	// maxNoteBytes bounds how much of one note is scanned for links.
	maxNoteBytes = 1 << 20
	// ExcerptRunes is the length of the Status excerpt shown for a clicked node.
	ExcerptRunes = 600
)

// GraphNode is one note.
type GraphNode struct {
	// Path is vault-relative with slashes and the ".md" suffix.
	Path string
	// Title is the file name without ".md" (what Obsidian shows and links by).
	Title string
	// Folder is the top-level folder ("" for a note in the vault root).
	Folder  string
	Updated time.Time
	// Out and In count distinct notes this one links to and that link to it.
	Out, In int
}

// Graph is the link graph of the vault. Edges are [from, to] indexes into Nodes; self-links and
// repeated links between the same two notes count once.
type Graph struct {
	Nodes []GraphNode
	Edges [][2]int
	// Total is the number of notes before capping; Capped says Nodes is a subset.
	Total  int
	Capped bool
	Built  time.Time
	// NotDownloaded counts notes left out because their content is not on this machine (iCloud
	// "dataless" files): reading one would download it, which can take minutes.
	NotDownloaded int
}

// Index returns the position of the note at path in Nodes, or -1.
func (g *Graph) Index(path string) int {
	for i, n := range g.Nodes {
		if n.Path == path {
			return i
		}
	}
	return -1
}

// Cap keeps at most limit nodes: those for which pin is true first, then by the number of links
// (in and out), then newest, then by path. Edges between dropped nodes disappear and the link
// counts are recomputed over what is kept. The receiver is not changed. limit <= 0 keeps all.
func (g *Graph) Cap(limit int, pin func(path string) bool) *Graph {
	if limit <= 0 || len(g.Nodes) <= limit {
		return g
	}
	order := make([]int, len(g.Nodes))
	for i := range order {
		order[i] = i
	}
	pinned := func(i int) bool { return pin != nil && pin(g.Nodes[i].Path) }
	slices.SortFunc(order, func(a, b int) int {
		na, nb := g.Nodes[a], g.Nodes[b]
		if pa, pb := pinned(a), pinned(b); pa != pb {
			if pa {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(nb.In+nb.Out, na.In+na.Out); c != 0 {
			return c
		}
		if c := nb.Updated.Compare(na.Updated); c != 0 {
			return c
		}
		return cmp.Compare(na.Path, nb.Path)
	})
	order = order[:limit]
	slices.Sort(order) // keep the original (path) order
	remap := make(map[int]int, limit)
	out := &Graph{Total: g.Total, Capped: true, Built: g.Built, NotDownloaded: g.NotDownloaded, Nodes: make([]GraphNode, 0, limit)}
	for _, old := range order {
		remap[old] = len(out.Nodes)
		n := g.Nodes[old]
		n.In, n.Out = 0, 0
		out.Nodes = append(out.Nodes, n)
	}
	for _, e := range g.Edges {
		a, okA := remap[e[0]]
		b, okB := remap[e[1]]
		if okA && okB {
			out.Edges = append(out.Edges, [2]int{a, b})
			out.Nodes[a].Out++
			out.Nodes[b].In++
		}
	}
	return out
}

// noteFile is a note found by the walk.
type noteFile struct {
	rel   string // vault-relative, slashes, with ".md"
	mtime time.Time
	size  int64
}

// walkNotes lists the vault's notes sorted by path: *.md files, not in hidden or state folders, not
// conflict copies, not symlinks (files or folders: nothing outside the vault is followed);
// 09_Archive only when archive is true. Unreadable entries are skipped. A file for which skip
// returns true (not downloaded) is left out and counted in notDownloaded; it is never opened.
func walkNotes(root string, archive bool, skip func(fs.FileInfo) bool) (out []noteFile, notDownloaded int, err error) {
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if top, nested := rel, strings.Contains(rel, "/"); !nested &&
				(top == stateTop || (!archive && strings.EqualFold(top, archiveTop))) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(name, ".md") || brain.IsConflictCopy(p) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if skip != nil && skip(fi) {
			notDownloaded++
			return nil
		}
		out = append(out, noteFile{rel: rel, mtime: fi.ModTime(), size: fi.Size()})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(out, func(a, b noteFile) int { return cmp.Compare(a.rel, b.rel) })
	return out, notDownloaded, nil
}

// wikilinkRE matches [[target]], [[target|alias]], [[target#heading]] and embeds ![[target]].
var wikilinkRE = regexp.MustCompile(`\[\[([^\[\]\n]+?)\]\]`)

var inlineCodeRE = regexp.MustCompile("`[^`\n]*`")

// ParseLinks returns the distinct link targets written in a note body, in order of appearance,
// as typed minus alias, heading and block parts ("a|b" -> "a", "a#h" -> "a"). Links inside fenced
// code blocks and inline code are ignored, as Obsidian does; a link to a heading of the same note
// ("[[#h]]") has no target and is dropped.
func ParseLinks(body string) []string {
	var out []string
	seen := map[string]bool{}
	fence := ""
	for line := range strings.SplitSeq(body, "\n") {
		t := strings.TrimLeft(line, " ")
		if len(line)-len(t) <= 3 && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")) {
			mark := t[:3]
			switch fence {
			case "":
				fence = mark
			case mark:
				fence = ""
			}
			continue
		}
		if fence != "" || !strings.Contains(line, "[[") {
			continue
		}
		line = inlineCodeRE.ReplaceAllString(line, "")
		for _, m := range wikilinkRE.FindAllStringSubmatch(line, -1) {
			target := m[1]
			if i := strings.IndexByte(target, '|'); i >= 0 {
				target = strings.TrimSuffix(target[:i], `\`)
			}
			if i := strings.IndexByte(target, '#'); i >= 0 {
				target = target[:i]
			}
			if target = strings.TrimSpace(target); target != "" && !seen[target] {
				seen[target] = true
				out = append(out, target)
			}
		}
	}
	return out
}

// resolver maps link targets to notes the way Obsidian does: case-insensitive, the ".md" suffix
// optional, and a target matches any note whose path ends with it on a folder boundary ("Baton"
// or "Baton/Baton" for 02_Projects/Baton/Baton.md).
type resolver struct {
	paths    []string            // note paths as given ("02_Projects/Baton/Baton.md")
	suffixes map[string][]string // lower-case path suffix without ".md" -> note paths
}

func newResolver(paths []string) *resolver {
	r := &resolver{paths: paths, suffixes: make(map[string][]string, len(paths)*2)}
	for _, p := range paths {
		key := strings.ToLower(strings.TrimSuffix(p, ".md"))
		for {
			r.suffixes[key] = append(r.suffixes[key], p)
			_, rest, ok := strings.Cut(key, "/")
			if !ok {
				break
			}
			key = rest
		}
	}
	return r
}

// Resolve returns the note a link written in the note from points at, or "" when none matches.
// A target starting with "./" or "../" is relative to from's folder; one starting with "/" is
// from the vault root. Otherwise a target with several matches goes to the note nearest to from
// (longest shared folder prefix), then the shortest path, then the first in path order.
func (r *resolver) Resolve(from, target string) string {
	t := strings.TrimSpace(strings.ReplaceAll(target, `\`, "/"))
	rooted := strings.HasPrefix(t, "/")
	switch {
	case strings.HasPrefix(t, "./") || strings.HasPrefix(t, "../"):
		t = path.Join(path.Dir(from), t)
		rooted = true
		if t == ".." || strings.HasPrefix(t, "../") {
			return ""
		}
	case rooted:
		t = path.Clean(t)
	}
	t = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(t, "/"), ".md"))
	if t == "" || t == "." {
		return ""
	}
	cands := r.suffixes[t]
	if rooted { // only the full path counts
		cands = slices.DeleteFunc(slices.Clone(cands), func(p string) bool {
			return strings.ToLower(strings.TrimSuffix(p, ".md")) != t
		})
	}
	switch len(cands) {
	case 0:
		return ""
	case 1:
		return cands[0]
	}
	// An exact full-path match beats a suffix match.
	for _, c := range cands {
		if strings.ToLower(strings.TrimSuffix(c, ".md")) == t {
			return c
		}
	}
	dir := path.Dir(from)
	return slices.MinFunc(cands, func(a, b string) int {
		if c := cmp.Compare(sharedDirs(dir, path.Dir(b)), sharedDirs(dir, path.Dir(a))); c != 0 {
			return c
		}
		if c := cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
}

// sharedDirs counts the leading folders a and b have in common.
func sharedDirs(a, b string) int {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(as) && n < len(bs) && as[n] == bs[n] {
		n++
	}
	return n
}

// readHead reads up to maxNoteBytes of a file.
func readHead(abs string) (string, error) {
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxNoteBytes))
	return string(b), err
}

// build makes the graph from the walked notes; links(rel) gives a note's raw link targets.
func build(files []noteFile, notDownloaded int, links func(noteFile) []string, now time.Time) *Graph {
	paths := make([]string, len(files))
	idx := make(map[string]int, len(files))
	for i, f := range files {
		paths[i] = f.rel
		idx[f.rel] = i
	}
	res := newResolver(paths)
	g := &Graph{Nodes: make([]GraphNode, len(files)), Total: len(files), Built: now, NotDownloaded: notDownloaded}
	seen := map[[2]int]bool{}
	for i, f := range files {
		top, _, nested := strings.Cut(f.rel, "/")
		if !nested {
			top = ""
		}
		g.Nodes[i] = GraphNode{Path: f.rel, Title: strings.TrimSuffix(path.Base(f.rel), ".md"), Folder: top, Updated: f.mtime.UTC()}
	}
	for i, f := range files {
		for _, target := range links(f) {
			to, ok := idx[res.Resolve(f.rel, target)]
			if !ok || to == i || seen[[2]int{i, to}] {
				continue
			}
			seen[[2]int{i, to}] = true
			g.Edges = append(g.Edges, [2]int{i, to})
			g.Nodes[i].Out++
			g.Nodes[to].In++
		}
	}
	return g
}
