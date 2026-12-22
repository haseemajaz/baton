import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import { api, obsidianUrl, type BrainGraph, type GraphNode } from "../api";
import { GraphCanvas, type CanvasNode, type GraphHandle } from "../components/GraphCanvas";
import { Icon } from "../components/Icon";
import { href, timeAgo, useNow, useQuery } from "../lib";
import "./knowledgemap.css";

/** How often the open map asks again; the server rescans the vault at most this often. */
const REFRESH_MS = 60_000;
/** Rows drawn at once in the list view. */
const LIST_PAGE = 200;

// Folder colours: the vault's numbered folders have fixed colours, anything else gets a stable hue.
const FOLDER_COLORS: Record<string, string> = {
  "": "#d9d5e8",
  "01_Context": "#f2a65a",
  "02_Projects": "#9b83ff",
  "03_Areas": "#c77dff",
  "04_Methodology": "#3ddc84",
  "05_Trading": "#ffd166",
  "06_Knowledge": "#4fc3e0",
  "07_Inbox": "#ff8fab",
  "08_Log": "#8d99ae",
  "09_Archive": "#7a7290",
};

export function folderColor(folder: string): string {
  const fixed = FOLDER_COLORS[folder];
  if (fixed) return fixed;
  let h = 0;
  for (const c of folder) h = (h * 31 + c.charCodeAt(0)) % 360;
  return `hsl(${h} 65% 66%)`;
}

const folderName = (f: string) => (f === "" ? "(vault root)" : f);

/** Lower is better; -1 when the note does not match. Title beats path, an exact title beats a prefix. */
export function matchRank(n: GraphNode, term: string): number {
  const t = term.trim().toLowerCase();
  if (t === "") return -1;
  const title = n.title.toLowerCase();
  if (title === t) return 0;
  if (title.startsWith(t)) return 1;
  if (title.includes(t)) return 2;
  if (n.project_name?.toLowerCase().includes(t)) return 3;
  if (n.path.toLowerCase().includes(t)) return 4;
  return -1;
}

/** The knowledge map (#/map): the vault's notes as a graph of their [[wikilinks]]. */
export function KnowledgeMap() {
  const [archive, setArchive] = useState(false);
  const [graph, setGraph] = useState<BrainGraph | null>(null);
  const [error, setError] = useState<string | null>(null);

  // Load, and look again every minute; the graph is only replaced when the server rebuilt it, so
  // the layout does not restart for nothing.
  useEffect(() => {
    let alive = true;
    const load = () =>
      api
        .brainGraph(archive)
        .then((g) => {
          if (!alive) return;
          setGraph((old) => (old && old.built === g.built && old.archive === g.archive ? old : g));
          setError(null);
        })
        .catch((e: unknown) => {
          if (alive) setError(e instanceof Error ? e.message : String(e));
        });
    void load();
    const t = window.setInterval(() => void load(), REFRESH_MS);
    return () => {
      alive = false;
      window.clearInterval(t);
    };
  }, [archive]);

  return (
    <div className="view view--flush">
      <div className="view-head">
        <div>
          <h1>Knowledge map</h1>
          <p>
            {graph
              ? `${graph.total_nodes} notes and ${graph.edges.length} links between them. Bigger dots with a ring are projects.`
              : "The brain's notes and how they link."}
          </p>
        </div>
      </div>
      {error && !graph && (
        <p className="error-note" role="alert">
          Could not load the map: {error}
        </p>
      )}
      {!graph && !error && <div className="skeleton" style={{ height: 320, borderRadius: 18 }} />}
      {graph && <MapBody graph={graph} archive={archive} onArchive={setArchive} />}
    </div>
  );
}

function MapBody({ graph, archive, onArchive }: { graph: BrainGraph; archive: boolean; onArchive: (v: boolean) => void }) {
  const [hidden, setHidden] = useState<ReadonlySet<string>>(new Set());
  const [unlinked, setUnlinked] = useState(true);
  const [term, setTerm] = useState("");
  const [matchIdx, setMatchIdx] = useState(0);
  const [selectedPath, setSelectedPath] = useState<string | null>(null);
  const [list, setList] = useState(false);
  const [listMax, setListMax] = useState(LIST_PAGE);
  const handle = useRef<GraphHandle>(null);
  const panelHead = useRef<HTMLHeadingElement>(null);

  // The notes the filters leave, re-indexed (edges follow).
  const visible = useMemo(() => {
    const keep = graph.nodes.map((n) => !hidden.has(n.folder) && (unlinked || n.links_in + n.links_out > 0 || n.project_id !== null));
    const remap = new Map<number, number>();
    const nodes: GraphNode[] = [];
    graph.nodes.forEach((n, i) => {
      if (keep[i]) {
        remap.set(i, nodes.length);
        nodes.push(n);
      }
    });
    const edges: [number, number][] = [];
    for (const [a, b] of graph.edges) {
      const na = remap.get(a);
      const nb = remap.get(b);
      if (na !== undefined && nb !== undefined) edges.push([na, nb]);
    }
    return { nodes, edges };
  }, [graph, hidden, unlinked]);

  const canvasNodes = useMemo<CanvasNode[]>(
    () =>
      visible.nodes.map((n) => ({
        path: n.path,
        label: n.project_name ?? n.title,
        folder: n.folder,
        degree: n.links_in + n.links_out,
        project: n.project_id !== null,
      })),
    [visible.nodes],
  );

  const indexOf = useMemo(() => new Map(visible.nodes.map((n, i) => [n.path, i])), [visible.nodes]);
  const selected = selectedPath === null ? -1 : (indexOf.get(selectedPath) ?? -1);

  // Search: every visible note that matches, best first.
  const found = useMemo(() => {
    const ranked: { i: number; rank: number }[] = [];
    visible.nodes.forEach((n, i) => {
      const rank = matchRank(n, term);
      if (rank >= 0) ranked.push({ i, rank });
    });
    ranked.sort((a, b) => a.rank - b.rank || visible.nodes[b.i]!.links_in + visible.nodes[b.i]!.links_out - (visible.nodes[a.i]!.links_in + visible.nodes[a.i]!.links_out) || a.i - b.i);
    return ranked.map((r) => r.i);
  }, [visible.nodes, term]);
  const matches = useMemo<ReadonlySet<number>>(() => new Set(found), [found]);
  const current = found.length === 0 ? -1 : found[matchIdx % found.length]!;

  // A new search term centres its best match.
  useEffect(() => {
    if (found.length > 0) handle.current?.focusNode(found[0]!);
  }, [found]);

  const select = useCallback(
    (i: number, centre = false) => {
      const n = visible.nodes[i];
      setSelectedPath(n ? n.path : null);
      if (n && centre) handle.current?.focusNode(i);
    },
    [visible.nodes],
  );

  // Escape closes the panel; opening it moves focus there for keyboard and screen reader users.
  useEffect(() => {
    if (selectedPath === null) return;
    const onKey = (e: KeyboardEvent) => {
      // in a field Escape is the field's (it clears a search); it must not also close the panel
      const t = e.target;
      const inField = t instanceof HTMLElement && (t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName));
      if (e.key === "Escape" && !inField) setSelectedPath(null);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [selectedPath]);
  useEffect(() => {
    if (selectedPath !== null && (list || document.activeElement === document.body || document.activeElement?.tagName === "CANVAS")) {
      panelHead.current?.focus({ preventScroll: true });
    }
    // only a new selection moves focus
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedPath]);

  const toggleFolder = (f: string) =>
    setHidden((h) => {
      const n = new Set(h);
      if (!n.delete(f)) n.add(f);
      return n;
    });

  const node = selected >= 0 ? visible.nodes[selected]! : null;
  const label = `Map of ${visible.nodes.length} notes and ${visible.edges.length} links. Drag to move, scroll or pinch to zoom, plus and minus keys zoom, arrow keys pan. The list view is the keyboard alternative.`;

  return (
    <>
      <div className="kmap-bar" role="group" aria-label="Map controls">
        <label className="kmap-search">
          Search notes
          <input
            className="field"
            type="search"
            value={term}
            placeholder="Note or project name"
            data-testid="map-search"
            onChange={(e) => {
              setTerm(e.target.value);
              setMatchIdx(0);
            }}
            onKeyDown={(e) => {
              if (e.key !== "Enter" || found.length === 0) return;
              e.preventDefault();
              // Enter opens the match the ring is on; pressing it again steps to the next one
              const next = visible.nodes[current]?.path === selectedPath ? (matchIdx + 1) % found.length : matchIdx % found.length;
              setMatchIdx(next);
              select(found[next]!, true);
              // on a phone the keyboard goes away so the sheet and the tab bar are where they belong
              if (window.matchMedia("(pointer: coarse)").matches) e.currentTarget.blur();
            }}
          />
        </label>
        <span className="kmap-status" role="status" data-testid="map-search-status">
          {term.trim() === ""
            ? ""
            : found.length === 0
              ? "No visible note matches."
              : `${found.length} ${found.length === 1 ? "match" : "matches"}. Enter opens ${visible.nodes[current]?.title ?? ""}.`}
        </span>
        <div className="kmap-bar__actions">
          <label className="kmap-check">
            <input type="checkbox" checked={archive} onChange={(e) => onArchive(e.target.checked)} /> Archive conversations
          </label>
          <label className="kmap-check">
            <input type="checkbox" checked={unlinked} onChange={(e) => setUnlinked(e.target.checked)} /> Unlinked notes
          </label>
          <button className="btn btn--sm" aria-pressed={list} onClick={() => setList((v) => !v)} data-testid="map-list-toggle">
            {list ? "Show map" : "List view"}
          </button>
        </div>
      </div>

      <ul className="kmap-folders" aria-label="Folders">
        {graph.folders.map((f) => {
          const off = hidden.has(f.name);
          return (
            <li key={f.name}>
              <button
                className="kmap-folder"
                aria-pressed={!off}
                data-testid="map-folder"
                data-folder={f.name}
                onClick={() => toggleFolder(f.name)}
                title={off ? `Show ${folderName(f.name)}` : `Hide ${folderName(f.name)}`}
              >
                <i style={{ background: folderColor(f.name) }} aria-hidden="true" />
                {folderName(f.name)}
                <span className="num"> {f.notes}</span>
              </button>
            </li>
          );
        })}
      </ul>

      {graph.not_downloaded > 0 && (
        <p className="kmap-note" role="status" data-testid="map-not-downloaded">
          {graph.not_downloaded} {graph.not_downloaded === 1 ? "note is" : "notes are"} not downloaded from iCloud on this computer and{" "}
          {graph.not_downloaded === 1 ? "is" : "are"} left out of the map.
        </p>
      )}
      {graph.capped && (
        <p className="kmap-note" role="status" data-testid="map-capped">
          Showing {graph.nodes.length} of {graph.total_nodes} notes: the projects and the most linked notes. Hide a folder or search to
          narrow it down.
        </p>
      )}

      <div className="kmap" data-panel={node ? "open" : "closed"}>
        <div className="kmap__stage">
          {list ? (
            <NodeList
              nodes={visible.nodes}
              matches={matches}
              selected={selected}
              max={listMax}
              onMore={() => setListMax((m) => m + LIST_PAGE)}
              onSelect={(i) => select(i, false)}
            />
          ) : visible.nodes.length === 0 ? (
            <p className="empty" role="status">
              No notes to show. Turn a folder back on.
            </p>
          ) : (
            <>
              <GraphCanvas
                ref={handle}
                nodes={canvasNodes}
                edges={visible.edges}
                colorOf={folderColor}
                selected={selected}
                matches={matches}
                current={current}
                onSelect={(i) => select(i)}
                label={label}
              />
              <div className="kmap__zoom" role="group" aria-label="Zoom">
                <button className="btn btn--sm" aria-label="Zoom in" onClick={() => handle.current?.zoomBy(1.4)}>
                  <Icon name="plus" size={16} />
                </button>
                <button className="btn btn--sm" aria-label="Zoom out" onClick={() => handle.current?.zoomBy(1 / 1.4)}>
                  <span aria-hidden="true">−</span>
                </button>
                <button className="btn btn--sm" onClick={() => handle.current?.fit()}>
                  Fit
                </button>
              </div>
            </>
          )}
        </div>
        {node && (
          <NotePanel
            key={node.path}
            node={node}
            archive={archive}
            nodes={visible.nodes}
            edges={visible.edges}
            selected={selected}
            headRef={panelHead}
            onClose={() => setSelectedPath(null)}
            onPick={(i) => select(i, !list)}
          />
        )}
      </div>
    </>
  );
}

function NodeList({
  nodes,
  matches,
  selected,
  max,
  onMore,
  onSelect,
}: {
  nodes: GraphNode[];
  matches: ReadonlySet<number>;
  selected: number;
  max: number;
  onMore: () => void;
  onSelect: (i: number) => void;
}) {
  // Matches first when searching, then the most linked.
  const order = useMemo(() => {
    const idx = nodes.map((_, i) => i);
    const deg = (i: number) => nodes[i]!.links_in + nodes[i]!.links_out;
    idx.sort((a, b) => Number(matches.has(b)) - Number(matches.has(a)) || deg(b) - deg(a) || nodes[a]!.path.localeCompare(nodes[b]!.path));
    return idx;
  }, [nodes, matches]);
  return (
    <div className="kmap__list" data-testid="map-list">
      <ul aria-label="Notes">
        {order.slice(0, max).map((i) => {
          const n = nodes[i]!;
          return (
            <li key={n.path}>
              <button className="kmap-row" aria-current={i === selected ? "true" : undefined} onClick={() => onSelect(i)} data-testid="map-list-item">
                <i style={{ background: folderColor(n.folder) }} aria-hidden="true" />
                <span className="kmap-row__title">{n.project_name ? `${n.title} (project ${n.project_name})` : n.title}</span>
                <span className="kmap-row__meta">
                  {folderName(n.folder)}, {n.links_out} out, {n.links_in} in
                </span>
              </button>
            </li>
          );
        })}
      </ul>
      {order.length > max && (
        <button className="btn btn--sm" onClick={onMore}>
          Show more ({order.length - max} left)
        </button>
      )}
    </div>
  );
}

function NotePanel({
  node,
  archive,
  nodes,
  edges,
  selected,
  headRef,
  onClose,
  onPick,
}: {
  node: GraphNode;
  archive: boolean;
  nodes: GraphNode[];
  edges: [number, number][];
  selected: number;
  headRef: RefObject<HTMLHeadingElement | null>;
  onClose: () => void;
  onPick: (i: number) => void;
}) {
  const now = useNow();
  const vault = useQuery(() => api.system(), []).data?.vault_name ?? "";
  const note = useQuery(() => api.brainNote(node.path, archive), [node.path, archive]);
  const outs = useMemo(() => edges.filter((e) => e[0] === selected).map((e) => e[1]), [edges, selected]);
  const ins = useMemo(() => edges.filter((e) => e[1] === selected).map((e) => e[0]), [edges, selected]);
  const byTitle = (a: number, b: number) => nodes[a]!.title.localeCompare(nodes[b]!.title);
  const excerpt = note.data && note.data.path === node.path ? note.data : null;

  return (
    <aside className="kmap__panel" aria-label="Note details" data-testid="map-panel">
      <div className="kmap__panel-head">
        <h2 ref={headRef} tabIndex={-1} data-testid="map-panel-title">
          {node.title}
        </h2>
        <button className="btn btn--ghost btn--sm" onClick={onClose} aria-label="Close note details">
          <Icon name="x" size={18} />
        </button>
      </div>
      <p className="kmap__meta">
        <span className="chip">
          <i style={{ background: folderColor(node.folder) }} aria-hidden="true" /> {folderName(node.folder)}
        </span>
        <span title={node.updated}>updated {timeAgo(node.updated, now)}</span>
      </p>
      {node.project_id && (
        <p className="kmap__project">
          Project note of <b>{node.project_name}</b>
          {" · "}
          <a href={href("board", { project: node.project_id })} data-testid="map-board-link">
            Open its Board
          </a>
        </p>
      )}
      <p className="mono kmap__path">{node.path}</p>
      <h3>{excerpt?.from_status === false ? "Start of the note" : "Status"}</h3>
      {note.error && !excerpt && <p className="muted">Could not read the note: {note.error}</p>}
      {!excerpt && !note.error && <div className="skeleton" style={{ height: 64, borderRadius: 10 }} />}
      {excerpt && (
        <p className="kmap__excerpt" data-testid="map-excerpt">
          {excerpt.excerpt || "The note is empty."}
        </p>
      )}
      <LinkList title="Links to" items={outs} nodes={nodes} sort={byTitle} onPick={onPick} />
      <LinkList title="Linked from" items={ins} nodes={nodes} sort={byTitle} onPick={onPick} />
      <p className="kmap__actions">
        <a className="btn btn--sm" href={obsidianUrl(vault, node.path)} data-testid="map-obsidian">
          <Icon name="external" size={16} /> Open in Obsidian
        </a>
      </p>
    </aside>
  );
}

function LinkList({
  title,
  items,
  nodes,
  sort,
  onPick,
}: {
  title: string;
  items: number[];
  nodes: GraphNode[];
  sort: (a: number, b: number) => number;
  onPick: (i: number) => void;
}) {
  const sorted = [...items].sort(sort);
  return (
    <section className="kmap__links" aria-label={title}>
      <h3>
        {title} <span className="num">{sorted.length}</span>
      </h3>
      {sorted.length === 0 ? (
        <p className="muted">None shown.</p>
      ) : (
        <ul>
          {sorted.map((i) => (
            <li key={nodes[i]!.path}>
              <button className="kmap-link" onClick={() => onPick(i)} data-testid="map-link-item">
                {nodes[i]!.title}
              </button>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
