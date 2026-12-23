import { useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  STATUS_LABEL,
  STATUSES,
  type AgentSession,
  type BacklogItem,
  type ItemStatus,
  type ProjectDetail,
  type ProjectSummary,
  type Run,
} from "../api";
import { AgentAvatar, retryNote, STATE_LABEL, toolLabel } from "../components/AgentCard";
import { CommandState } from "../components/CommandState";
import { HomeActions } from "../components/HomeActions";
import { HomeBadge } from "../components/HomeBadge";
import { WhereBadge } from "../components/Links";
import { Icon } from "../components/Icon";
import { canReview, itemBranch, itemKey, ItemActions, ItemDetail, waitingText } from "../components/ItemDetail";
import { MonoTile } from "../components/MonoTile";
import { ReviewPanel, type ReviewTarget } from "../components/ReviewPanel";
import { ReviewQueue } from "../components/ReviewQueue";
import { SyncState } from "../components/SyncState";
import { href, invalidate, since, startAt, usd, useNow, useQuery } from "../lib";
import { withStepUp } from "../stepup";

const DOT: Record<ItemStatus, string> = {
  needs_decision: "var(--accent)",
  ready: "#4fc3e0",
  in_progress: "var(--green)",
  in_review: "var(--amber)",
  blocked: "var(--red)",
  done: "var(--idle)",
};

const NOTE_KEYS = ["Blocked", "Feedback", "Decision", "Evidence"];

/** Why a #held item waits: who filed it. Only Run starts it. */
function heldText(it: BacklogItem): string {
  if (it.tags.includes("agent-proposed")) return "Proposed by an agent, press Run";
  if (it.tags.includes("routine")) return "From a plan routine, press Run";
  if (it.tags.includes("gate")) return "Found by the gate, press Run";
  return "Filed from Telegram, press Run";
}

/** Agent badge, branch and run state on In progress / In review cards. */
function AgentLine({
  it,
  session,
  run,
  now,
  onReview,
}: {
  it: BacklogItem;
  session: AgentSession | undefined;
  run: Run | undefined;
  now: number;
  onReview: () => void;
}) {
  const branch = itemBranch(it, run);
  const reviewReady = canReview(it, run);
  if (!session && !run && !branch && !reviewReady) return null;
  return (
    <>
      {(session || run) && (
        <div className="bcard__agent">
          {session ? (
            <>
              <AgentAvatar tool={session.tool} state={session.state} size={20} />
              <span className="spill" data-state={session.state} title={`${toolLabel(session.tool)} session ${session.session}`}>
                {STATE_LABEL[session.state]}
              </span>
            </>
          ) : (
            run && <AgentAvatar tool={run.tool} state="working" size={20} label={`${toolLabel(run.tool)} run`} />
          )}
          {run && run.state === "running" && (
            <span className="muted num" title={`Run ${run.id}: cost against its cap`}>
              {since(run.started, now)} · {run.tool === "codex" ? "–" : usd(run.usd)}/{usd(run.cap_usd, 0)}
            </span>
          )}
          {run && <WhereBadge where={run.where} testId="run-where" />}
        </div>
      )}
      {run?.retry_of && (
        <div className="bcard__retry muted" data-testid="run-retry-note" title={`Run ${run.retry_of} failed; this run tries again`}>
          {retryNote(run)}
        </div>
      )}
      {branch && (
        <div className="bcard__branch" title={branch}>
          <Icon name="branch" size={13} />
          <span className="mono">{branch}</span>
        </div>
      )}
      {reviewReady && (
        <button className="btn btn--sm" onClick={onReview} aria-haspopup="dialog">
          <Icon name="gate" size={15} /> Review ready
        </button>
      )}
    </>
  );
}

function Card({
  it,
  session,
  run,
  now,
  onReview,
  onOpen,
}: {
  it: BacklogItem;
  session?: AgentSession;
  run?: Run;
  now: number;
  onReview: (t: ReviewTarget) => void;
  onOpen: () => void;
}) {
  const note = it.notes.find((n) => NOTE_KEYS.includes(n.key));
  const start = startAt(it);
  return (
    <article className="bcard" aria-label={`${it.id} ${it.title}${it.where ? ` on ${it.where}` : ""}`} data-where={it.where ? "device" : undefined}>
      <div className="bcard__top">
        <MonoTile name={it.project} size={20} />
        <span style={{ flex: 1, minWidth: 0, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" }}>
          {it.project}
        </span>
        <WhereBadge where={it.where} />
        <span className="mono" style={{ flex: "none", whiteSpace: "nowrap" }}>
          {it.id}
        </span>
      </div>
      <button
        type="button"
        className="bcard__open"
        data-item-key={itemKey(it)}
        aria-haspopup="dialog"
        title="Open the item"
        onClick={onOpen}
      >
        {it.title}
      </button>
      {note && (
        <div className="bcard__note">
          {note.key}: {note.text}
        </div>
      )}
      {(it.status === "in_progress" || it.status === "in_review") && (
        <AgentLine
          it={it}
          session={session}
          run={run}
          now={now}
          onReview={() => onReview({ project_id: it.project_id, project: it.project, item_id: it.id, title: it.title })}
        />
      )}
      {(it.status === "ready" || it.status === "blocked") && waitingText(it) && (
        <div className="bcard__waiting" data-testid="card-waiting" title="It names a task that is not Done yet; baton does not run it until then">
          {waitingText(it)}
        </div>
      )}
      {it.status === "ready" && it.tags.includes("held") && (
        <div className="bcard__waiting" data-testid="card-held" title="Held: Baton does not start it on its own; press Run">
          {heldText(it)}
        </div>
      )}
      <div className="bcard__tokens">
        {it.priority && <span className={`badge${it.priority === "p1" ? " badge--amber" : ""}`}>{it.priority}</span>}
        {it.owner && <span className="badge">@{it.owner}</span>}
        {it.size && <span className="badge">size {it.size}</span>}
        {start && it.status !== "done" && (
          <span className="badge" data-testid="card-start" title="The dispatcher does not start it earlier">
            {start.readable ? `starts ${start.text}` : "start time unreadable: held"}
          </span>
        )}
        {it.tags
          .filter((t) => t !== "decision")
          .map((t) => (
            <span className="badge" key={t}>
              #{t}
            </span>
          ))}
      </div>
      <ItemActions it={it} />
    </article>
  );
}

/**
 * Server role: whether the dispatcher may start a server-homed project's @agent items on its own.
 * A moved project starts held; only this browser session can allow its agents.
 */
function AgentsHold({ id, held, onChange }: { id: string; held: boolean; onChange: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const toggle = async () => {
    setBusy(true);
    setError(null);
    try {
      await withStepUp(() => api.setDispatchHold(id, !held)); // allowing needs a fresh passkey check
      onChange();
      invalidate();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="holdline" data-held={held} data-testid="agents-hold">
      <span>
        {held
          ? "Agents held: no @agent item runs here on its own until you allow it."
          : "Agents allowed: Ready @agent items run on this server."}
      </span>
      <button className={held ? "btn btn--primary btn--sm" : "btn btn--sm"} disabled={busy} onClick={() => void toggle()} aria-pressed={!held}>
        {held ? "Allow agents" : "Hold agents"}
      </button>
      {error && (
        <span className="error-note" role="alert">
          {error}
        </span>
      )}
    </div>
  );
}

/** Project detail strip above the board when one project is selected: home, sync, agents and upload state. */
function ProjectStrip({ id }: { id: string }) {
  const q = useQuery(() => api.project(id), [id]);
  const now = useNow(30_000);
  const d = q.data;
  if (!d) return null;
  const home = d.home ?? d.project.home;
  const sync = d.sync ?? null;
  return (
    <section className="pstrip" aria-label={`${d.project.name} details`} data-testid="project-detail">
      <MonoTile name={d.project.name} size={34} />
      <div className="pstrip__main">
        <div className="pstrip__title">
          <h2>{d.project.name}</h2>
          <HomeBadge home={home} always />
          <span className="muted" style={{ fontSize: 12.5 }}>
            {d.project.stack.join(" · ")} · {d.project.profile}
          </span>
        </div>
        {home === "server" && d.repo && (
          <div className="muted" style={{ fontSize: 12.5 }} data-testid="project-repo">
            Forgejo repo: <span className="mono">{d.repo}</span>
            {d.base_branch && (
              <>
                {" "}
                · base branch: <span className="mono" data-testid="project-base-branch">{d.base_branch}</span>
              </>
            )}
          </div>
        )}
        {sync && <SyncState sync={sync} now={now} />}
        {d.dispatch_hold !== undefined && <AgentsHold id={id} held={d.dispatch_hold} onChange={q.reload} />}
        {home === "mac" && d.project.work === true && d.upload !== undefined && (
          <div className="muted" style={{ fontSize: 12.5 }} data-testid="upload-note">
            {d.upload ? "Content is uploaded to the server." : "Only totals reach the server, no content."}
          </div>
        )}
        {d.home_actions && <HomeActions id={id} name={d.project.name} a={d.home_actions} onChanged={q.reload} />}
        {d.where && <MacState d={d} />}
      </div>
    </section>
  );
}

/**
 * Server role, a satellite's project: whether the device is online (actions wait while it is not),
 * the totals of a work project with uploads off, and the newest commands with their state.
 */
function MacState({ d }: { d: ProjectDetail }) {
  const device = d.where ?? "Mac";
  const p = d.project as ProjectDetail["project"] & Partial<ProjectSummary>;
  const [msg, setMsg] = useState<string | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const dispatch = async (action: "pause" | "resume") => {
    setErr(null);
    try {
      const res = await api.deviceDispatch(d.device ?? "", action);
      setMsg(res.message ?? "queued");
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  };
  return (
    <div className="macstate" data-testid="mac-state">
      <div className="holdline" data-held={!d.online}>
        <span data-testid="mac-online">
          {d.online ? `${device} is online: actions are applied there within seconds.` : `${device} is offline: actions wait until it is back.`}
        </span>
        {d.device && (
          <>
            <button className="btn btn--sm" onClick={() => void dispatch("pause")}>
              <Icon name="pause" size={14} /> Pause {device} dispatcher
            </button>
            <button className="btn btn--sm" onClick={() => void dispatch("resume")}>
              <Icon name="play" size={14} /> Resume
            </button>
          </>
        )}
        {msg && <span className="muted">{msg}</span>}
        {err && <span className="error-note">{err}</span>}
      </div>
      {p.totals_only && (
        <div className="muted" style={{ fontSize: 12.5 }} data-testid="totals-only">
          Uploads are off: only totals reach the server.
          {p.totals &&
            ` ${Object.entries(p.totals.counts)
              .map(([k, n]) => `${n} ${STATUS_LABEL[k as ItemStatus]?.toLowerCase() ?? k}`)
              .join(", ")} · ${usd(p.totals.usd)} on ${p.totals.day} (API-equivalent).`}
        </div>
      )}
      {(d.commands ?? []).length > 0 && (
        <ul className="maccmds" aria-label={`Commands for ${device}`}>
          {(d.commands ?? []).slice(0, 5).map((c) => (
            <li key={c.id}>
              {c.item && <span className="mono muted">{c.item}</span>} <CommandState c={c} device={device} />
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

export function Board({ params }: { params: URLSearchParams }) {
  const project = params.get("project") ?? "";
  const [tag, setTag] = useState("");
  const [owner, setOwner] = useState("");
  const [search, setSearch] = useState("");
  const systemQ = useQuery(() => api.system(), []);
  const ownerHandle = systemQ.data?.owner_handle || "owner";
  const q = useQuery(() => api.backlog(project ? { project } : {}), [project]);
  const all = q.data?.items;
  // every project, with or without items, for the picker
  const projectsQ = useQuery(() => api.projectList(), []);
  const pickerGroups = useMemo(() => {
    const rows = [...(projectsQ.data?.projects ?? [])].sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" }));
    return [
      { label: "Private", rows: rows.filter((p) => p.workspace === "private") },
      { label: "Work", rows: rows.filter((p) => p.workspace === "work") },
    ].filter((g) => g.rows.length > 0);
  }, [projectsQ.data]);
  const agentsQ = useQuery(() => api.agents(), []);
  const dispatchQ = useQuery(() => api.dispatch(), []);
  const now = useNow(15_000);
  const [review, setReview] = useState<ReviewTarget | null>(null);
  // the open item, with the project filter it was opened under
  // (a link may name one: ?project=<id>&item=<id>, as the run history does)
  const linked = params.get("item");
  const [open, setOpen] = useState<{ key: string; project: string } | null>(project && linked ? { key: `${project}/${linked}`, project } : null);

  const sessionFor = useMemo(() => {
    const m = new Map<string, AgentSession>();
    // newest live session per item; the list is sorted by urgency, keep the first
    for (const s of agentsQ.data?.sessions ?? []) {
      const k = `${s.project_id}/${s.item_id}`;
      if (s.item_id && s.state !== "ended" && !m.has(k)) m.set(k, s);
    }
    return m;
  }, [agentsQ.data]);
  const runFor = useMemo(
    () => new Map<string, Run>((dispatchQ.data?.running ?? []).map((r) => [`${r.project_id}/${r.item_id}`, r])),
    [dispatchQ.data],
  );

  // After a merge/send back/discard the card is re-created by the refetch: its key waits here until
  // the board has re-rendered, then focus goes to the new card title (only if focus was lost).
  const refocus = useRef<string | null>(null);
  useEffect(() => {
    const k = refocus.current;
    if (!k || (document.activeElement && document.activeElement !== document.body)) return;
    const el = [...document.querySelectorAll<HTMLElement>("[data-item-key]")].find((b) => b.dataset.itemKey === k);
    if (el) {
      el.focus();
      refocus.current = null;
    }
  }, [all]);

  const openItem = open ? all?.find((i) => itemKey(i) === open.key) : undefined;
  // Forget the open item once it is gone from the list or the project filter changed, so it
  // does not pop open again when it comes back (adjusting state while rendering, not in an effect).
  if (open && (open.project !== project || (all && !openItem))) setOpen(null);

  const tags = useMemo(
    () => [...new Set((all ?? []).flatMap((i) => i.tags))].filter((t) => t !== "decision").sort(),
    [all],
  );
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  const matches = (i: BacklogItem) => {
    if (words.length === 0) return true;
    const hay = [i.id, i.title, i.project, ...i.body, ...i.notes.map((n) => n.text), ...(i.comments ?? []).map((c) => c.text)].join(" ").toLowerCase();
    return words.every((w) => hay.includes(w));
  };
  const items = (all ?? []).filter(
    (i) => matches(i) && (!tag || i.tags.includes(tag)) && (!owner || (owner === "none" ? i.owner === null : owner === "person" ? i.owner !== null && i.owner !== "agent" : i.owner === owner)),
  );

  const setProject = (v: string) => {
    window.location.hash = href("board", v ? { project: v } : undefined);
  };

  return (
    <div className="view view--flush" style={{ paddingBottom: 14 }}>
      <div className="view-head">
        <div>
          <h1>Board</h1>
          <p>Every BACKLOG.md across tracked projects. Columns are backlog sections.</p>
        </div>
      </div>
      <ReviewQueue />
      <div className="board-filters filters" role="group" aria-label="Filters">
        <label className="board-search">
          Search
          <input type="search" className="field" value={search} placeholder="Title, id or text" onChange={(e) => setSearch(e.target.value)} data-testid="board-search" />
        </label>
        <label>
          Project
          <select className="field" value={project} onChange={(e) => setProject(e.target.value)}>
            <option value="">All projects</option>
            {pickerGroups.map((g) => (
              <optgroup key={g.label} label={g.label}>
                {g.rows.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.totals_only ? `${p.name} (totals only)` : p.name}
                    {p.where ? ` (${p.where})` : ""}
                  </option>
                ))}
              </optgroup>
            ))}
          </select>
        </label>
        <label>
          Tag
          <select className="field" value={tag} onChange={(e) => setTag(e.target.value)}>
            <option value="">Any</option>
            {tags.map((t) => (
              <option key={t} value={t}>
                #{t}
              </option>
            ))}
          </select>
        </label>
        <label>
          Owner
          <select className="field" value={owner} onChange={(e) => setOwner(e.target.value)}>
            <option value="">Anyone</option>
            <option value="agent">@agent</option>
            <option value="person">@{ownerHandle}</option>
            <option value="none">Unassigned</option>
          </select>
        </label>
      </div>
      {project && <ProjectStrip id={project} />}
      {q.error && !all && (
        <p className="error-note" role="alert">
          Could not load the backlog: {q.error}
        </p>
      )}
      <div className="board" aria-busy={q.loading && !all}>
        {STATUSES.map((s) => {
          const col = items.filter((i) => i.status === s);
          return (
            <section className="column" key={s} aria-labelledby={`col-${s}`}>
              <div className="column__head">
                <h2 id={`col-${s}`} style={{ fontSize: 13, display: "flex", alignItems: "center" }}>
                  <i style={{ background: DOT[s] }} aria-hidden="true" />
                  {STATUS_LABEL[s]}
                </h2>
                <span className="count">{all ? col.length : "–"}</span>
              </div>
              <div className="column__items">
                {!all && <div className="skeleton" style={{ height: 92 }} />}
                {all && col.length === 0 && <p className="empty">Empty</p>}
                {col.map((it) => {
                  const k = `${it.project_id}/${it.id}`;
                  return <Card key={k} it={it} session={sessionFor.get(k)} run={runFor.get(k)} now={now} onReview={setReview} onOpen={() => setOpen({ key: k, project })} />;
                })}
              </div>
            </section>
          );
        })}
      </div>
      {openItem && (
        <ItemDetail
          it={openItem}
          run={runFor.get(itemKey(openItem))}
          onClose={() => setOpen(null)}
          onReview={(t) => {
            setOpen(null);
            setReview(t);
          }}
        />
      )}
      {review && (
        <ReviewPanel
          target={review}
          onClose={() => setReview(null)}
          onDone={() => {
            const k = itemKey({ project_id: review.project_id, id: review.item_id });
            refocus.current = k;
            window.setTimeout(() => {
              if (refocus.current === k) refocus.current = null;
            }, 5000);
            setReview(null);
            invalidate(true);
          }}
        />
      )}
    </div>
  );
}
