import { useState } from "react";
import { api, type NeedsYou as NeedsYouData } from "../api";
import { href, invalidate, since, usd, useNow, type Query } from "../lib";
import { AgentAvatar, toolLabel } from "./AgentCard";
import { DecisionCard } from "./DecisionCard";
import { Icon } from "./Icon";
import { MonoTile } from "./MonoTile";
import { ReviewPanel, type ReviewTarget } from "./ReviewPanel";

const SHORT = 4;

/** The rest of a long list, one press away. */
function ShowAll({ n, what, all, onToggle }: { n: number; what: string; all: boolean; onToggle: () => void }) {
  if (n <= SHORT) return null;
  return (
    <button type="button" className="btn btn--ghost btn--sm needs__all" aria-expanded={all} onClick={onToggle}>
      {all ? "Show fewer" : `Show all ${n} ${what}`}
    </button>
  );
}

export function NeedsYou({ q }: { q: Query<NeedsYouData> }) {
  const [open, setOpen] = useState<string | null>(null);
  const [gone, setGone] = useState<Set<string>>(new Set());
  const [busyProposal, setBusyProposal] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [review, setReview] = useState<ReviewTarget | null>(null);
  const [full, setFull] = useState<Set<string>>(new Set());
  const now = useNow(15_000);
  const cut = <T,>(key: string, list: T[]) => (full.has(key) ? list : list.slice(0, SHORT));
  const more = (key: string, n: number, what: string) => (
    <ShowAll
      n={n}
      what={what}
      all={full.has(key)}
      onToggle={() =>
        setFull((s) => {
          const next = new Set(s);
          if (!next.delete(key)) next.add(key);
          return next;
        })
      }
    />
  );

  const data = q.data;
  const decisions = (data?.decisions ?? []).filter((d) => !gone.has(`${d.project_id}/${d.id}`));
  const proposals = (data?.proposals ?? []).filter((p) => !gone.has(`p/${p.id}`));
  // stage-2 fields; absent on a stage-1 server
  const waiting = data?.waiting ?? [];
  const reviews = (data?.reviews ?? []).filter((r) => !gone.has(`r/${r.project_id}/${r.item_id}`));
  const newCount = data?.new_projects.length ?? 0;
  const total = waiting.length + reviews.length + decisions.length + proposals.length + newCount;

  const hide = (k: string) => setGone((s) => new Set(s).add(k));

  const proposal = async (id: string, accept: boolean) => {
    setBusyProposal(id);
    setError(null);
    try {
      if (accept) await api.acceptProposal(id);
      else await api.dismissProposal(id);
      hide(`p/${id}`);
      invalidate(true);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusyProposal(null);
    }
  };

  return (
    <section className="panel" aria-labelledby="needs-h">
      <div className="panel__head">
        <h2 id="needs-h">Needs you</h2>
        {data && <span className="count" aria-label={`${total} open`}>{total}</span>}
      </div>
      <div>
      {!data && !q.error && (
        <div className="needs__list" aria-hidden="true">
          <div className="skeleton" style={{ height: 56 }} />
          <div className="skeleton" style={{ height: 56 }} />
        </div>
      )}
      {q.error && !data && <p className="error-note">Could not load: {q.error}</p>}

      {data && (
        <>
          {waiting.length > 0 && (
            <>
              <h3 className="needs__sub" style={{ marginTop: 0 }}>
                Waiting for you
              </h3>
              <div className="needs__list" role="list" aria-label="Waiting for you">
                {cut("waiting", waiting).map((w) => (
                  <div role="listitem" key={`${w.tool}/${w.session}`}>
                    <a className="wrow" data-state={w.state} href={href("agents")}>
                      <AgentAvatar tool={w.tool} state={w.state} size={26} />
                      <span style={{ minWidth: 0 }}>
                        <span className="wrow__title">
                          {w.project || "Unknown project"} ·{" "}
                          <span className="wrow__state" data-state={w.state}>
                            {w.state === "approval" ? "needs approval" : "waiting"}
                          </span>
                        </span>
                        <span className="wrow__meta">
                          {toolLabel(w.tool)} · {w.last_action || "no tool call yet"} · {since(w.state_since, now)}
                        </span>
                      </span>
                      <Icon name="chevron" size={16} />
                    </a>
                  </div>
                ))}
              </div>
              {more("waiting", waiting.length, "sessions")}
            </>
          )}

          {reviews.length > 0 && (
            <>
              <h3 className="needs__sub" style={waiting.length === 0 ? { marginTop: 0 } : undefined}>
                Review ready
              </h3>
              <div className="needs__list" role="list" aria-label="Review ready">
                {cut("reviews", reviews).map((r) => (
                  <div role="listitem" key={`${r.project_id}/${r.item_id}`}>
                    <div className="dcard">
                      <button
                        className="dcard__toggle"
                        aria-haspopup="dialog"
                        onClick={() => setReview({ project_id: r.project_id, project: r.project, item_id: r.item_id, title: r.title })}
                      >
                        <MonoTile name={r.project} />
                        <span>
                          <span className="dcard__title">{r.title}</span>
                          <span className="dcard__meta">
                            {r.project} · <span className="mono">{r.item_id}</span> · {usd(r.usd)}
                            {r.where ? ` · ${r.where}` : ""}
                          </span>
                        </span>
                        <Icon name="chevron" size={16} className="dcard__chev" />
                      </button>
                    </div>
                  </div>
                ))}
              </div>
              {more("reviews", reviews.length, "reviews")}
            </>
          )}

          {(waiting.length > 0 || reviews.length > 0) && <h3 className="needs__sub">Decisions</h3>}
          {decisions.length === 0 ? (
            <p className="empty">No open decisions. Agents add them here when they need your call.</p>
          ) : (
            <div className="needs__list" role="list" aria-label="Open decisions">
              {cut("decisions", decisions).map((d) => {
                const k = `${d.project_id}/${d.id}`;
                return (
                  <div role="listitem" key={k}>
                    <DecisionCard
                      d={d}
                      open={open === k}
                      onToggle={() => setOpen(open === k ? null : k)}
                      onAnswer={async (answer) => {
                        // A failed apply throws (the card shows the error and stays open).
                        const res = await api.decide(d.project_id, d.id, answer, d.diff_sha256);
                        if (res.warning) return res.warning;
                        if (res.queued) {
                          // A Mac decision: it stays open here until the Mac applies the answer.
                          setOpen(null);
                          invalidate(true);
                          return undefined;
                        }
                        hide(k);
                        setOpen(null);
                        invalidate(true);
                        return undefined;
                      }}
                      onClose={() => {
                        hide(k);
                        setOpen(null);
                        invalidate(true);
                      }}
                    />
                  </div>
                );
              })}
            </div>
          )}
          {more("decisions", decisions.length, "decisions")}

          {proposals.length > 0 && (
            <>
              <h3 className="needs__sub">Audit proposals</h3>
              <div className="needs__list" role="list" aria-label="Audit proposals">
                {cut("proposals", proposals).map((p) => (
                  <div className="audit" role="listitem" key={p.id}>
                    <div className="audit__title">{p.title}</div>
                    <p className="audit__detail">
                      {p.project} · {p.check}
                      {p.severity === "high" ? " · high" : ""}
                      <br />
                      {p.detail}
                    </p>
                    <div className="audit__actions">
                      <button
                        className="btn btn--sm"
                        disabled={busyProposal === p.id}
                        onClick={() => void proposal(p.id, true)}
                      >
                        <Icon name="plus" size={16} /> Add to backlog
                      </button>
                      <button
                        className="btn btn--ghost btn--sm"
                        disabled={busyProposal === p.id}
                        onClick={() => void proposal(p.id, false)}
                      >
                        Dismiss
                      </button>
                    </div>
                  </div>
                ))}
              </div>
              {more("proposals", proposals.length, "proposals")}
            </>
          )}

          {newCount > 0 && (
            <a className="newproj-link" href={href("settings")} style={{ marginTop: 10 }}>
              <span>
                {newCount} new {newCount === 1 ? "project" : "projects"} to track or ignore
              </span>
              <Icon name="chevron" size={16} />
            </a>
          )}
          {error && (
            <p className="error-note" role="alert" style={{ marginTop: 8 }}>
              {error}
            </p>
          )}
        </>
      )}
      </div>
      {review && (
        <ReviewPanel
          target={review}
          onClose={() => setReview(null)}
          onDone={() => {
            hide(`r/${review.project_id}/${review.item_id}`);
            setReview(null);
            invalidate(true);
          }}
        />
      )}
    </section>
  );
}
