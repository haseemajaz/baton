import { useEffect, useId, useMemo, useState, type ReactNode } from "react";
import { api, obsidianUrl, STATUS_LABEL, STATUSES, type Placement, type ProjectRow, type Workspace } from "../api";
import { AdoptRepo, PendingMoves } from "../components/AdoptRepo";
import { BulkPlacement } from "../components/BulkPlacement";
import { HomeBadge } from "../components/HomeBadge";
import { Icon } from "../components/Icon";
import { MonoTile } from "../components/MonoTile";
import { NotInBaton } from "../components/NotInBaton";
import { PlacementCell, PlacementPanel, usePlacementCell } from "../components/PlacementCell";
import { StatusPill } from "../components/StatusPill";
import { href, timeAgo, usd, useNow, useQuery } from "../lib";
import { isSelectable, PLACEMENT_FILTERS } from "../placement";

type Sort = "activity" | "name";

const REFRESH_MS = 60_000;

const WORKSPACES: { id: Workspace; label: string; root: string }[] = [
  { id: "private", label: "Private", root: "~/code/private" },
  { id: "work", label: "Work", root: "~/code/work" },
];

const DOT: Record<(typeof STATUSES)[number], string> = {
  needs_decision: "var(--accent)",
  ready: "#4fc3e0",
  in_progress: "var(--green)",
  in_review: "var(--amber)",
  blocked: "var(--red)",
  done: "var(--idle)",
};

/** "work-3 (totals only)": a Work project with uploads off is only a pseudonym here. */
export function displayName(p: ProjectRow): string {
  return p.totals_only ? `${p.name} (totals only)` : p.name;
}

function leaf(p: ProjectRow): string {
  return p.folder && p.name.startsWith(`${p.folder}/`) ? p.name.slice(p.folder.length + 1) : p.name;
}

const newest = (rows: ProjectRow[]): string => rows.reduce((m, r) => ((r.last_activity ?? "") > m ? (r.last_activity ?? "") : m), "");

function sortRows(rows: ProjectRow[], by: Sort): ProjectRow[] {
  const byName = (a: ProjectRow, b: ProjectRow) => a.name.localeCompare(b.name, undefined, { sensitivity: "base", numeric: true });
  return [...rows].sort(by === "name" ? byName : (a, b) => (b.last_activity ?? "").localeCompare(a.last_activity ?? "") || byName(a, b));
}

interface Group {
  folder: string;
  rows: ProjectRow[];
}

/** Folders of one workspace, projects without a folder last (as their own list). */
function groupFolders(rows: ProjectRow[], by: Sort): { folders: Group[]; loose: ProjectRow[] } {
  const map = new Map<string, ProjectRow[]>();
  for (const r of rows) if (r.folder) map.set(r.folder, [...(map.get(r.folder) ?? []), r]);
  const folders = [...map.entries()].map(([folder, list]) => ({ folder, rows: sortRows(list, by) }));
  folders.sort(
    by === "name"
      ? (a, b) => a.folder.localeCompare(b.folder, undefined, { sensitivity: "base" })
      : (a, b) => newest(b.rows).localeCompare(newest(a.rows)) || a.folder.localeCompare(b.folder),
  );
  return { folders, loose: sortRows(rows.filter((r) => !r.folder), by) };
}

function Counts({ p }: { p: ProjectRow }) {
  const present = STATUSES.filter((s) => (p.counts[s] ?? 0) > 0);
  if (present.length === 0) return <span className="muted">no items</span>;
  return (
    <ul className="pcounts" aria-label="Items by status">
      {present.map((s) => (
        <li key={s} data-status={s} title={`${p.counts[s]} ${STATUS_LABEL[s].toLowerCase()}`}>
          <i style={{ background: DOT[s] }} aria-hidden="true" />
          <span className="num">{p.counts[s]}</span>
          <span className="sr-only"> {STATUS_LABEL[s].toLowerCase()}</span>
        </li>
      ))}
    </ul>
  );
}

function Cost({ p }: { p: ProjectRow }) {
  if (p.cost_week_usd !== null) {
    return (
      <span className="num" title="Cost of the last 7 days (API-equivalent)">
        {usd(p.cost_week_usd)}
        <span className="muted"> /7d</span>
      </span>
    );
  }
  if (p.cost_day) {
    return (
      <span className="num" title={`Cost on ${p.cost_day.day} (API-equivalent); a Mac project reports one day`}>
        {usd(p.cost_day.usd)}
        <span className="muted"> {p.cost_day.day.slice(5)}</span>
      </span>
    );
  }
  return <span className="muted">–</span>;
}

interface Selection {
  ids: ReadonlySet<string>;
  toggle: (id: string) => void;
}

/**
 * T-56: may this project's unattended runs use WebFetch and WebSearch (default off)? Allowing needs a
 * session signed in with a passkey, so the server's refusal is shown as it is; turning it off does not.
 */
function AgentWebToggle({ p }: { p: ProjectRow }) {
  // what the server last answered to a click; until then (and after a refetch) the row's own value
  const [answered, setOn] = useState<boolean | null>(null);
  const on = answered ?? p.agent_web ?? false;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const flip = async () => {
    setBusy(true);
    setError(null);
    try {
      const r = await api.setAgentWeb(p.id, !on);
      setOn(r.agent_web);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <button
        type="button"
        className="badge"
        data-testid="agent-web"
        data-on={on}
        aria-pressed={on}
        disabled={busy}
        onClick={() => void flip()}
        title={
          on
            ? "Unattended runs may use WebFetch and WebSearch and reach any public website through the proxy. Click to withhold them."
            : "Unattended runs have no WebFetch or WebSearch. Click to allow them (needs a passkey session)."
        }
      >
        {on ? "Web tools on" : "Web tools off"}
      </button>
      {error && (
        <span className="error-note" role="alert" data-testid="agent-web-error">
          {error}
        </span>
      )}
    </>
  );
}

function Row({ p, now, sel, vault }: { p: ProjectRow; now: number; sel: Selection; vault: string }) {
  const name = displayName(p);
  const device = p.where && p.where !== "Mac" ? p.where : null;
  const st = usePlacementCell(p);
  return (
    <li className="prow" data-testid="project-row" data-totals-only={p.totals_only ? "true" : undefined} data-project={p.id}>
      <div className="prow__check">
        {isSelectable(p) && (
          <input
            type="checkbox"
            checked={sel.ids.has(p.id)}
            onChange={() => sel.toggle(p.id)}
            aria-label={`Select ${p.name}`}
            data-testid="project-select"
          />
        )}
      </div>
      <div className="prow__name">
        <MonoTile name={p.name} size={26} />
        <div className="prow__title">
          {p.totals_only ? (
            <span className="prow__link" data-testid="project-row-name" title="Uploads are off: only totals reach the server, so there are no items to open">
              {name}
            </span>
          ) : (
            <a className="prow__link" data-testid="project-row-name" href={href("board", { project: p.id })} title={`${p.name}: open on the Board`}>
              {leaf(p)}
              <span className="sr-only">, open on the Board</span>
            </a>
          )}
          {p.decisions > 0 && (
            <span className="badge badge--accent" title={`${p.decisions} open ${p.decisions === 1 ? "decision" : "decisions"}`}>
              {p.decisions} {p.decisions === 1 ? "decision" : "decisions"}
            </span>
          )}
        </div>
      </div>
      <div className="prow__home">
        <StatusPill status={p.status} />
        <HomeBadge home={p.home} always />
        {device && <span className="muted">{device}</span>}
        {p.where && p.online === false && <span style={{ color: "var(--amber)" }}>offline</span>}
        {p.dispatch_hold !== undefined && (
          <span className="badge" data-testid="agents-state" data-held={p.dispatch_hold} title={p.dispatch_hold ? "No agent starts here on its own until you allow it" : "The dispatcher may start Ready @agent items here"}>
            {p.dispatch_hold ? "Agents held" : "Agents allowed"}
          </span>
        )}
        {p.agent_web !== undefined && <AgentWebToggle p={p} />}
        {p.breaker && (
          <span className="badge badge--accent" data-testid="breaker-skip" title={p.breaker}>
            Skipped: {p.breaker.replace(/^circuit breaker: /, "")}
          </span>
        )}
      </div>
      <PlacementCell p={p} st={st} />
      <div className="prow__counts">
        <Counts p={p} />
      </div>
      <div className="prow__cost">
        <Cost p={p} />
      </div>
      <div className="prow__last muted">
        <time dateTime={p.last_activity ?? undefined}>{timeAgo(p.last_activity, now)}</time>
      </div>
      <div className="prow__note">
        {p.brain_note && (
          <a className="note-link" href={obsidianUrl(vault, p.brain_note)} title={`Open ${p.brain_note} in Obsidian`}>
            <Icon name="knowledge" size={14} /> Note
            <span className="sr-only"> for {p.name}</span>
          </a>
        )}
      </div>
      <PlacementPanel p={p} st={st} />
    </li>
  );
}

function Collapse({
  id,
  level,
  label,
  count,
  open,
  locked,
  onToggle,
  sub,
  children,
}: {
  id: string;
  level: 2 | 3;
  label: string;
  count: number;
  open: boolean;
  /** a search or filter keeps every group open: its toggle does nothing */
  locked: boolean;
  onToggle: () => void;
  sub?: string;
  children: ReactNode;
}) {
  const H = level === 2 ? "h2" : "h3";
  return (
    <section className={`pgroup pgroup--${level}`} data-testid={level === 2 ? "workspace-group" : "folder-group"} data-group={label}>
      <H className="pgroup__head">
        <button
          type="button"
          className="pgroup__toggle"
          aria-expanded={open}
          aria-controls={id}
          disabled={locked}
          title={locked ? "Clear the search or filter to collapse groups" : undefined}
          onClick={onToggle}
        >
          <Icon name="chevron" size={16} className={open ? "pgroup__chev pgroup__chev--open" : "pgroup__chev"} />
          <span className="pgroup__label">{label}</span>
          <span className="count" aria-label={`${count} ${count === 1 ? "project" : "projects"}`}>
            {count}
          </span>
          {sub && <span className="muted pgroup__sub">{sub}</span>}
        </button>
      </H>
      <div id={id} hidden={!open}>
        {children}
      </div>
    </section>
  );
}

export function Projects() {
  const q = useQuery(() => api.projectList(), []);
  const now = useNow(30_000);
  // Live events refetch through the refresh bus; costs and satellite state also change without one.
  const { reload } = q;
  useEffect(() => {
    const t = window.setInterval(reload, REFRESH_MS);
    return () => window.clearInterval(t);
  }, [reload]);
  const base = useId();
  // Adopting a Forgejo repo is a server-role action; /api/system carries `server` there only.
  const sys = useQuery(() => api.system(), []);
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState<Sort>("activity");
  const [placement, setPlacement] = useState<Placement | "all">("all");
  const [selectedIds, setSelectedIds] = useState<ReadonlySet<string>>(new Set());
  // groups the user collapsed; a search opens everything so no match hides in a closed group
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const term = search.trim().toLowerCase();
  const filtering = term !== "" || placement !== "all";

  const isOpen = (key: string) => filtering || !closed.has(key);
  const all = q.data?.projects;
  const shown = useMemo(
    () =>
      (all ?? []).filter(
        (p) =>
          (placement === "all" || p.placement === placement) &&
          (!term || displayName(p).toLowerCase().includes(term) || (p.where ?? "").toLowerCase().includes(term)),
      ),
    [all, term, placement],
  );
  // Untracked and ignored projects have no placement, so a placement filter leaves them out.
  const others = useMemo(
    () => (placement === "all" ? (q.data?.not_in_baton ?? []).filter((p) => !term || p.name.toLowerCase().includes(term)) : []),
    [q.data, term, placement],
  );
  const macUnknown = q.data?.mac_unknown === true && placement === "all" && !term;
  // A row is in view when the filters show it and its workspace and folder groups are open.
  // Only rows in view count: a selected row a filter or a collapsed group hides is not part of a bulk
  // action, and "Select all shown" does not select it.
  const inView = (p: ProjectRow) => isOpen(p.workspace) && (!p.folder || isOpen(`${p.workspace}/${p.folder}`));
  const visible = shown.filter(inView);
  const selected = visible.filter((p) => selectedIds.has(p.id) && isSelectable(p));
  const changeable = visible.filter((p) => isSelectable(p));
  const sel: Selection = {
    ids: selectedIds,
    toggle: (id) =>
      setSelectedIds((c) => {
        const n = new Set(c);
        if (!n.delete(id)) n.add(id);
        return n;
      }),
  };
  const noServer = all !== undefined && all.length > 0 && all.every((p) => p.home === undefined);
  const allSelected = changeable.length > 0 && changeable.every((p) => selectedIds.has(p.id));
  const toggle = (key: string) =>
    setClosed((c) => {
      const n = new Set(c);
      if (!n.delete(key)) n.add(key);
      return n;
    });

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Projects</h1>
          <p>
            {all
              ? `${all.length} projects: every workspace, folder and device, active or quiet.`
              : "Every workspace, folder and device, active or quiet."}
          </p>
        </div>
        {sys.data?.server && <AdoptRepo />}
      </div>
      {sys.data?.server && <PendingMoves />}
      <div className="filters projects-filters" role="group" aria-label="Find projects">
        <label>
          Search
          <input
            className="field"
            type="search"
            value={search}
            placeholder="Name, folder or device"
            onChange={(e) => setSearch(e.target.value)}
            data-testid="project-search"
          />
        </label>
        {!noServer && (
          <label>
            Placement
            <select className="field" value={placement} onChange={(e) => setPlacement(e.target.value as Placement | "all")} data-testid="project-placement">
              {PLACEMENT_FILTERS.map((f) => (
                <option key={f.value} value={f.value}>
                  {f.label}
                </option>
              ))}
            </select>
          </label>
        )}
        <label>
          Sort by
          <select className="field" value={sort} onChange={(e) => setSort(e.target.value as Sort)} data-testid="project-sort">
            <option value="activity">Last activity</option>
            <option value="name">Name</option>
          </select>
        </label>
      </div>
      {changeable.length > 0 && (
        <p className="bulk__select">
          <button
            type="button"
            className="btn btn--ghost btn--sm"
            onClick={() =>
              setSelectedIds((c) => {
                const n = new Set(c);
                for (const p of changeable) if (allSelected) n.delete(p.id);
                else n.add(p.id);
                return n;
              })
            }
            data-testid="select-all"
          >
            {allSelected ? "Deselect all shown" : `Select all shown (${changeable.length})`}
          </button>
          <span className="muted"> to change where several projects live, or to allow or hold their agents, in one step</span>
        </p>
      )}
      {q.error && !all && (
        <p className="error-note" role="alert">
          Could not load the projects: {q.error}
        </p>
      )}
      {!all && !q.error && <div className="skeleton" style={{ height: 160, borderRadius: 18 }} />}
      {all && shown.length === 0 && others.length === 0 && (
        <p className="empty" role="status">
          {term
            ? `No project matches "${search.trim()}".`
            : placement !== "all"
              ? `No project is ${PLACEMENT_FILTERS.find((f) => f.value === placement)?.label.toLowerCase() ?? "in this placement"}.`
              : "No projects yet. Track projects in Settings."}
        </p>
      )}
      {all &&
        WORKSPACES.map((ws) => {
          const rows = shown.filter((p) => p.workspace === ws.id);
          if (rows.length === 0) return null;
          const { folders, loose } = groupFolders(rows, sort);
          const wsKey = ws.id;
          return (
            <Collapse
              key={ws.id}
              id={`${base}-${ws.id}`}
              level={2}
              label={ws.label}
              count={rows.length}
              sub={ws.root}
              open={isOpen(wsKey)}
              locked={filtering}
              onToggle={() => toggle(wsKey)}
            >
              {folders.map((g, i) => {
                const key = `${ws.id}/${g.folder}`;
                return (
                  <Collapse
                    key={key}
                    id={`${base}-${ws.id}-f${i}`}
                    level={3}
                    label={g.folder}
                    count={g.rows.length}
                    open={isOpen(key)}
                    locked={filtering}
                    onToggle={() => toggle(key)}
                  >
                    <ul className="plist" aria-label={`${g.folder} projects`}>
                      {g.rows.map((p) => (
                        <Row key={p.id} p={p} now={now} sel={sel} vault={sys.data?.vault_name ?? ""} />
                      ))}
                    </ul>
                  </Collapse>
                );
              })}
              {loose.length > 0 && (
                <ul className="plist" aria-label={`${ws.label} projects outside a folder`}>
                  {loose.map((p) => (
                    <Row key={p.id} p={p} now={now} sel={sel} vault={sys.data?.vault_name ?? ""} />
                  ))}
                </ul>
              )}
            </Collapse>
          );
        })}
      {all && (others.length > 0 || macUnknown) && <NotInBaton list={others} searching={term !== ""} macUnknown={macUnknown} />}
      <BulkPlacement
        selected={selected}
        onClear={() => setSelectedIds(new Set())}
        onDone={(ok) =>
          setSelectedIds((c) => {
            const n = new Set(c);
            for (const id of ok) n.delete(id);
            return n;
          })
        }
      />
    </div>
  );
}
