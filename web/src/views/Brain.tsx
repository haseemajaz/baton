import { useEffect, useRef, useState } from "react";
import { api, obsidianUrl, type BrainUsage, type ProjectCoverage, type VaultHealth } from "../api";
import { BrainFeed, feedKey } from "../components/BrainFeed";
import { Icon } from "../components/Icon";
import { MonoTile } from "../components/MonoTile";
import { invalidate, pct, timeAgo, useNow, useQuery } from "../lib";

/** Link a project to a brain note: suggested paths or a typed one (stage-1 Knowledge controls). */
function Unlinked({ p }: { p: ProjectCoverage }) {
  const [custom, setCustom] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const link = async (note: string) => {
    if (!note.trim()) return;
    setBusy(true);
    setError(null);
    try {
      await api.linkBrain(p.project_id, note.trim());
      invalidate(true);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="row" style={{ alignItems: "start" }}>
      <div className="row__name">
        <MonoTile name={p.name} />
        <span>{p.name}</span>
      </div>
      <div className="row__body">
        {p.suggestions.length > 0 ? (
          <div style={{ display: "flex", flexDirection: "column", gap: 6 }}>
            <span className="muted" style={{ fontSize: 12 }}>
              Suggested notes
            </span>
            {p.suggestions.map((s) => (
              <div key={s} style={{ display: "flex", alignItems: "center", gap: 10 }}>
                <span className="mono" style={{ flex: 1, minWidth: 0, overflowWrap: "anywhere" }}>
                  {s}
                </span>
                <button className="btn btn--sm" disabled={busy} onClick={() => void link(s)}>
                  <Icon name="link" size={16} /> Link
                </button>
              </div>
            ))}
          </div>
        ) : (
          <span className="muted">No match found in the vault.</span>
        )}
        <form
          className="answer"
          onSubmit={(e) => {
            e.preventDefault();
            void link(custom);
          }}
        >
          <label className="sr-only" htmlFor={`note-${p.project_id}`}>
            Note path for {p.name}
          </label>
          <input
            id={`note-${p.project_id}`}
            className="field"
            placeholder="02_Projects/Name/Name.md"
            value={custom}
            onChange={(e) => setCustom(e.target.value)}
          />
          <button className="btn btn--sm" type="submit" disabled={busy || !custom.trim()}>
            Link path
          </button>
        </form>
        {error && (
          <p className="error-note" role="alert" style={{ marginTop: 8 }}>
            {error}
          </p>
        )}
      </div>
      <span className="badge">{p.profile}</span>
    </div>
  );
}

function Usage({ u, vault }: { u: BrainUsage; vault: string }) {
  const share = (n: number) => (u.sessions > 0 ? n / u.sessions : null);
  const max = Math.max(1, ...u.top_notes.map((n) => n.reads));
  return (
    <section className="card" aria-labelledby="usage-h">
      <div className="card__head">
        <h2 id="usage-h">Usage health</h2>
        <p>{u.sessions} sessions, 7 days</p>
      </div>
      <div className="tiles">
        <div className="tile" data-tone={(share(u.with_context) ?? 1) < 0.7 ? "warn" : undefined}>
          <b>{pct(share(u.with_context))}</b>
          <span>start with brain_context</span>
        </div>
        <div className="tile">
          <b>{pct(share(u.with_write))}</b>
          <span>wrote to the brain</span>
        </div>
        <div className="tile" data-tone={u.code_sessions_no_write > 0 ? "warn" : undefined}>
          <b>{u.code_sessions_no_write}</b>
          <span>changed code, wrote nothing</span>
        </div>
      </div>
      <h3 className="dpanel__sub" style={{ marginTop: 0 }}>
        Top notes read
      </h3>
      {u.top_notes.length === 0 ? (
        <p className="empty">No reads yet.</p>
      ) : (
        <div className="kv">
          {u.top_notes.map((n) => (
            <div className="kv__row" key={n.note}>
              <a className="mono" href={obsidianUrl(vault, n.note)} style={{ fontSize: 12, overflowWrap: "anywhere", textDecoration: "none" }}>
                {n.note}
                <span className="sr-only"> (opens Obsidian)</span>
              </a>
              <span className="num">{n.reads}</span>
              <div className="kv__bar" aria-hidden="true">
                <i style={{ width: `${(n.reads / max) * 100}%`, background: "var(--accent)" }} />
              </div>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

function Vault({ h }: { h: VaultHealth }) {
  const folders = Object.entries(h.folders).sort((a, b) => a[0].localeCompare(b[0]));
  const max = Math.max(1, ...folders.filter(([f]) => f !== "09_Archive").map(([, n]) => n));
  return (
    <section className="card" aria-labelledby="vault-h">
      <div className="card__head">
        <h2 id="vault-h">Vault health</h2>
        <p>{h.notes.toLocaleString("en-US")} notes</p>
      </div>
      <div className="tiles">
        <div className="tile">
          <b>{h.today_log}</b>
          <span>log lines today</span>
        </div>
        <div className="tile" data-tone={h.inbox > 10 ? "warn" : undefined}>
          <b>{h.inbox}</b>
          <span>in the inbox</span>
        </div>
        <div className="tile" data-tone={h.conflicts.length > 0 ? "bad" : undefined}>
          <b>{h.conflicts.length}</b>
          <span>conflict copies</span>
        </div>
      </div>
      <div className="kv">
        {folders.map(([f, n]) => (
          <div className="kv__row" key={f} style={{ padding: "6px 0" }}>
            <span className="mono" style={{ fontSize: 12 }}>
              {f}
            </span>
            <span className="num">{n.toLocaleString("en-US")}</span>
            {f !== "09_Archive" && (
              <div className="kv__bar" aria-hidden="true">
                <i style={{ width: `${(n / max) * 100}%`, background: "#6f5ad8" }} />
              </div>
            )}
          </div>
        ))}
      </div>
    </section>
  );
}

function Coverage({ rows, now, vault }: { rows: ProjectCoverage[]; now: number; vault: string }) {
  return (
    <section className="card" aria-labelledby="cov-h">
      <div className="card__head">
        <h2 id="cov-h">Coverage</h2>
        <p>Linked note per tracked project, brain use in the last 7 days</p>
      </div>
      <div style={{ overflowX: "auto" }}>
        <table className="table">
          <thead>
            <tr>
              <th scope="col">Project</th>
              <th scope="col">Note</th>
              <th scope="col">Updated</th>
              <th scope="col" className="r">
                Reads
              </th>
              <th scope="col" className="r">
                Writes
              </th>
              <th scope="col">Last commit</th>
              <th scope="col">State</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((c) => (
              <tr key={c.project_id}>
                <td className="nowrap">
                  <span style={{ display: "inline-flex", alignItems: "center", gap: 8 }}>
                    <MonoTile name={c.name} size={22} />
                    {c.name}
                  </span>
                </td>
                <td>
                  <a className="note-link" href={obsidianUrl(vault, c.note)} title={`Open ${c.note} in Obsidian`}>
                    {c.note}
                    <span className="sr-only"> (opens Obsidian)</span>
                  </a>
                </td>
                <td className="nowrap muted">{timeAgo(c.note_updated, now)}</td>
                <td className="r">{c.reads_7d}</td>
                <td className="r" style={{ color: c.writes_7d === 0 ? "var(--muted)" : undefined }}>
                  {c.writes_7d}
                </td>
                <td className="nowrap muted">{timeAgo(c.last_commit, now)}</td>
                <td className="nowrap">
                  {c.stale ? (
                    <span className="badge badge--amber flag" title="The project changed a lot since the note was updated">
                      <Icon name="warn" size={12} /> Stale
                    </span>
                  ) : c.reads_7d + c.writes_7d === 0 ? (
                    <span className="badge">Unused</span>
                  ) : (
                    <span className="badge" style={{ color: "var(--green)" }}>
                      Current
                    </span>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

export function Brain() {
  const q = useQuery(() => api.brain(), []);
  const systemQ = useQuery(() => api.system(), []);
  const vault = systemQ.data?.vault_name ?? "";
  const now = useNow(30_000);
  const d = q.data;
  const seen = useRef<Set<string> | null>(null);
  const [fresh, setFresh] = useState<Set<string>>(new Set());

  useEffect(() => {
    if (!d) return;
    const keys = d.feed.map(feedKey);
    if (seen.current) {
      const prev = seen.current;
      setFresh(new Set(keys.filter((k) => !prev.has(k))));
    }
    seen.current = new Set(keys);
  }, [d]);

  const linked = (d?.coverage ?? []).filter((c) => c.note);
  const unlinked = (d?.coverage ?? []).filter((c) => !c.note);

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Brain</h1>
          <p>The shared Obsidian vault as your agents use it: what they read and write, which notes go stale.</p>
        </div>
        <a className="btn btn--sm" href={vault ? `obsidian://open?vault=${encodeURIComponent(vault)}` : "obsidian://open"}>
          <Icon name="external" size={15} /> Open vault
        </a>
      </div>

      {q.error && !d && (
        <p className="error-note" role="alert">
          Could not load the brain: {q.error}
        </p>
      )}

      {d && d.health.conflicts.length > 0 && (
        <div className="warn-note" style={{ marginBottom: 14 }} data-testid="conflict-warning">
          <Icon name="warn" size={18} />
          <div>
            <b>
              {d.health.conflicts.length} iCloud conflict {d.health.conflicts.length === 1 ? "copy blocks" : "copies block"} brain
              writes.
            </b>{" "}
            Merge or delete {d.health.conflicts.length === 1 ? "it" : "them"} in Obsidian:{" "}
            {d.health.conflicts.map((c, i) => (
              <span key={c}>
                {i > 0 && ", "}
                <a className="mono" href={obsidianUrl(vault, c)} style={{ color: "#ffd79a" }}>
                  {c}
                </a>
              </span>
            ))}
          </div>
        </div>
      )}

      {!d && !q.error && (
        <div className="brain-grid" aria-hidden="true">
          <div className="skeleton" style={{ height: 420 }} />
          <div className="skeleton" style={{ height: 420 }} />
        </div>
      )}

      {d && (
        <>
          <div className="brain-grid">
            <section className="card" aria-labelledby="feed-h">
              <div className="card__head">
                <h2 id="feed-h">Live feed</h2>
                <p>Reads, writes and searches by session</p>
              </div>
              <BrainFeed events={d.feed} fresh={fresh} />
            </section>
            <div style={{ display: "grid", gap: 14 }}>
              <Usage u={d.usage} vault={vault} />
              <Vault h={d.health} />
            </div>
          </div>
          <div style={{ marginTop: 14 }}>
            <Coverage rows={linked} now={now} vault={vault} />
          </div>
          <section className="card" aria-labelledby="unlinked-h" style={{ marginTop: 14 }}>
            <div className="card__head">
              <h2 id="unlinked-h">Needs a note</h2>
              <p>{unlinked.length} unlinked</p>
            </div>
            {unlinked.length === 0 ? (
              <p className="empty">Every tracked project has a note.</p>
            ) : (
              <div className="rows">
                {unlinked.map((p) => (
                  <Unlinked key={p.project_id} p={p} />
                ))}
              </div>
            )}
          </section>
        </>
      )}
    </div>
  );
}
