package web

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"baton/internal/knowledge"
)

// maxGraphNodes caps the nodes of GET /api/brain/graph; the response says when it applied.
const maxGraphNodes = 1500

type graphNodeJSON struct {
	Path        string  `json:"path"`
	Title       string  `json:"title"`
	Folder      string  `json:"folder"` // top-level folder, "" for a note in the vault root
	LinksOut    int     `json:"links_out"`
	LinksIn     int     `json:"links_in"`
	ProjectID   *string `json:"project_id"`
	ProjectName *string `json:"project_name"`
	Updated     string  `json:"updated"`
}

type graphFolderJSON struct {
	Name  string `json:"name"`
	Notes int    `json:"notes"`
}

// graphCache is the vault's link graph, built on first use and kept until a note changes.
func (s *Server) graphCache() *knowledge.GraphCache {
	s.graphOnce.Do(func() { s.graph = knowledge.NewGraphCache(s.Vault.Root) })
	return s.graph
}

func queryFlag(r *http.Request, name string) bool {
	switch strings.ToLower(r.URL.Query().Get(name)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// brainGraph is GET /api/brain/graph[?archive=1]: the notes of the vault and the [[wikilinks]]
// between them, for the knowledge map. 09_Archive is left out unless archive=1. Edges are
// [from, to] indexes into nodes. Note bodies are never part of it (see brainNote). The graph is
// capped at maxGraphNodes (project notes first, then the most linked); capped says so. Notes whose
// content is not on this machine (iCloud evicted them) are left out and counted in not_downloaded.
func (s *Server) brainGraph(w http.ResponseWriter, r *http.Request) {
	archive := queryFlag(r, "archive")
	g, err := s.graphCache().Graph(archive)
	if err != nil {
		if s.vaultAbsentButOptional() {
			writeErr(w, http.StatusServiceUnavailable, errors.New("no brain vault on this computer: set vault_path in ~/.config/baton/config.toml to an Obsidian vault folder, then restart baton serve"))
			return
		}
		s.warn("brain graph", err)
		writeErr(w, http.StatusServiceUnavailable, errors.New("the vault could not be read"))
		return
	}
	tracked, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	type proj struct{ id, name string }
	byNote := map[string]proj{}
	for _, p := range tracked {
		if p.BrainNote != "" {
			byNote[strings.ToLower(p.BrainNote)] = proj{p.ID, p.Name}
		}
	}
	g = g.Cap(maxGraphNodes, func(path string) bool { _, ok := byNote[strings.ToLower(path)]; return ok })

	nodes := make([]graphNodeJSON, len(g.Nodes))
	counts := map[string]int{}
	for i, n := range g.Nodes {
		nodes[i] = graphNodeJSON{Path: n.Path, Title: n.Title, Folder: n.Folder, LinksOut: n.Out, LinksIn: n.In, Updated: rfcOr(n.Updated)}
		if p, ok := byNote[strings.ToLower(n.Path)]; ok {
			nodes[i].ProjectID, nodes[i].ProjectName = strPtr(p.id), strPtr(p.name)
		}
		counts[n.Folder]++
	}
	folders := make([]graphFolderJSON, 0, len(counts))
	for name, n := range counts {
		folders = append(folders, graphFolderJSON{Name: name, Notes: n})
	}
	slices.SortFunc(folders, func(a, b graphFolderJSON) int { return strings.Compare(a.Name, b.Name) })
	edges := g.Edges
	if edges == nil {
		edges = [][2]int{}
	}
	writeJSON(w, map[string]any{
		"nodes": nodes, "edges": edges, "folders": folders,
		"total_nodes": g.Total, "capped": g.Capped, "limit": maxGraphNodes, "not_downloaded": g.NotDownloaded,
		"archive": archive, "built": rfcOr(g.Built),
	})
}

// brainNote is GET /api/brain/note?path=<vault path>[&archive=1]: the short Status excerpt of one
// note of the graph, for the clicked node. Any path that is not a note of the graph is a 404.
func (s *Server) brainNote(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	title, text, fromStatus, err := s.graphCache().Excerpt(s.Vault, rel, queryFlag(r, "archive"))
	switch {
	case errors.Is(err, knowledge.ErrNoNote):
		writeErr(w, http.StatusNotFound, errors.New("no such note"))
		return
	case err != nil:
		s.warn("brain note", err)
		writeErr(w, http.StatusServiceUnavailable, errors.New("the note could not be read"))
		return
	}
	writeJSON(w, map[string]any{"path": rel, "title": title, "excerpt": text, "from_status": fromStatus})
}
