import { useEffect, useId, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { api, ApiError, type AskChoice, type AskMessage, type AskProjectOption, type AskThread } from "../api";
import { ConfirmButton } from "../components/ConfirmButton";
import { Icon } from "../components/Icon";
import { href, invalidate, timeAgo, usd, useNow, useQuery } from "../lib";

/*
 * Ask: the one chat. Everything the model wrote is rendered as plain text (React text nodes,
 * white-space: pre-wrap); nothing here uses innerHTML.
 */

const NAME_RE = /^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$/;
const MAX_MESSAGE = 4000;

const errText = (e: unknown): string => (e instanceof Error ? e.message : String(e));

function Sources({ paths }: { paths: string[] }) {
  if (paths.length === 0) return null;
  return (
    <p className="ask-sources muted">
      Based on: {paths.map((p, i) => (
        <span key={p}>
          {i > 0 && ", "}
          <code>{p}</code>
        </span>
      ))}
    </p>
  );
}

/** What happened after the card was used: the items, the repo, the warnings. */
function Outcome({ m }: { m: AskMessage }) {
  const r = m.result;
  if (!r) return null;
  return (
    <div className="ask-outcome" data-testid="ask-outcome" data-state={m.state}>
      <p>{r.message}</p>
      {r.created && (
        <ul className="ask-outcome__list" aria-label="Created project">
          <li>
            Repository <code>{r.created.repo}</code> on Forgejo, working copy <code>{r.created.path}</code>
          </li>
          {r.created.note && (
            <li>
              Brain note <code>{r.created.note}</code>
            </li>
          )}
          {r.created.note_skipped && <li>No brain note written: {r.created.note_skipped}</li>}
        </ul>
      )}
      {r.items && r.items.length > 0 && (
        <ul className="ask-outcome__list" aria-label="Filed tasks">
          {r.items.map((it, i) => (
            <li key={`${it.project_id}-${it.id ?? i}`}>
              <a href={href("board", { project: it.project_id })}>
                {it.id ? `${it.id} ` : ""}
                {it.title}
              </a>
              <span className="muted"> in {it.project}</span>
              {it.command && <span className="muted"> (queued)</span>}
            </li>
          ))}
        </ul>
      )}
      {r.warnings && r.warnings.length > 0 && (
        <ul className="ask-outcome__warn" aria-label="Warnings">
          {r.warnings.map((w) => (
            <li key={w}>{w}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

function Proposal({ m, thread, onDone }: { m: AskMessage; thread: AskThread; onDone: () => void }) {
  const p = m.proposal;
  const nameId = useId();
  const projectId = useId();
  const [titles, setTitles] = useState<string[]>(() => p?.tasks.map((t) => t.title) ?? []);
  const [project, setProject] = useState(p?.project_id ?? "");
  const [name, setName] = useState(p?.new_project?.name ?? "");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  if (!p) return null;
  const proposed = m.state === "proposed";
  if (m.state === "applying") {
    return (
      <div className="ask-card__actions" data-testid="ask-applying">
        <p className="ask-hint" role="status">
          This card is being filed, or was interrupted: check the Board before filing it again by hand.
        </p>
        <ConfirmButton
          label="Dismiss"
          title="Dismiss this card"
          danger={false}
          small={false}
          confirmLabel="Dismiss"
          sentence="Dismiss this card; tasks already filed stay on the Board."
          onConfirm={async () => {
            await api.askApply(m.id, { action: "dismiss" });
            invalidate(true);
            onDone();
          }}
        />
      </div>
    );
  }
  if (!proposed) return <Outcome m={m} />;
  if (p.investigate) return <InvestigateCard m={m} thread={thread} onDone={onDone} />;

  const target: AskProjectOption | undefined = thread.projects.find((o) => o.id === project);
  const onMac = target ? !!target.mac : !!p.mac;
  const cleanTitles = titles.map((t) => t.trim());
  const titlesOk = cleanTitles.every((t) => t.length > 0 && t.length <= 120);
  const nameOk = NAME_RE.test(name) && !name.includes("--");
  const n = p.tasks.length;
  const act = async (choice: AskChoice) => {
    setBusy(true);
    setError(null);
    try {
      await api.askApply(m.id, choice);
      invalidate(true);
      onDone();
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const base = { titles: cleanTitles };
  const plural = n === 1 ? "task" : "tasks";

  return (
    <section className="ask-card" data-testid="proposal-card" data-kind={p.new_project ? "new-project" : "tasks"} aria-label="Proposal">
      {p.note && <p className="ask-card__note muted">{p.source === "rules" ? "Rules, not the model: " : ""}{p.note}</p>}
      {p.new_project ? (
        <div className="ask-card__where">
          <span className="badge badge--accent">New project</span>
          <label htmlFor={nameId}>Name</label>
          <input
            id={nameId}
            className="field"
            value={name}
            maxLength={40}
            spellCheck={false}
            autoCapitalize="none"
            aria-invalid={!nameOk}
            aria-describedby={`${nameId}-hint`}
            onChange={(e) => setName(e.target.value.toLowerCase())}
            data-testid="new-project-name"
          />
          <p id={`${nameId}-hint`} className={`ask-hint${nameOk ? "" : " ask-hint--bad"}`}>
            2 to 40 characters: a-z, 0-9 and single hyphens. Repository baton/{name || "…"}.
          </p>
          <p className="ask-card__summary">{p.new_project.summary}</p>
        </div>
      ) : (
        <div className="ask-card__where">
          <label htmlFor={projectId}>Project</label>
          <select id={projectId} className="field" value={project} onChange={(e) => setProject(e.target.value)} data-testid="proposal-project">
            {thread.projects.map((o) => (
              <option key={o.id} value={o.id}>
                {o.name}
                {o.where ? ` (${o.where})` : ""}
              </option>
            ))}
          </select>
          {p.fixed && <span className="muted"> you chose this project</span>}
        </div>
      )}

      <ol className="ask-tasks" aria-label="Proposed tasks">
        {p.tasks.map((t, i) => (
          <li key={i} className="ask-task">
            <label className="sr-only" htmlFor={`${nameId}-t${i}`}>
              Task {i + 1} title
            </label>
            <input
              id={`${nameId}-t${i}`}
              className="field"
              value={titles[i] ?? ""}
              maxLength={120}
              onChange={(e) => setTitles((all) => all.map((x, j) => (j === i ? e.target.value : x)))}
              data-testid="task-title"
            />
            <span className="badge">size {t.size}</span>
            {t.after_previous && <span className="badge">after the previous task</span>}
            {t.body && <p className="ask-task__body">{t.body}</p>}
          </li>
        ))}
      </ol>
      <Sources paths={p.sources ?? []} />
      {onMac && !p.new_project && (
        <p className="ask-hint">
          This project lives on {target?.where ?? p.where ?? "the Mac"}: the {plural} are queued for it and cannot start from here.
        </p>
      )}
      {error && (
        <p className="error-note" role="alert" data-testid="ask-apply-error">
          {error}
        </p>
      )}
      <div className="ask-card__actions">
        {p.new_project ? (
          <ConfirmButton
            label="Create project"
            title="Create a new project"
            danger={false}
            small={false}
            disabled={busy || !nameOk || !titlesOk}
            confirmLabel="Create"
            sentence={
              <>
                Creates the private repository baton/{name} on Forgejo and a working copy on the server, commits the first files, and files {n} {plural};
                agents stay held there until you allow them.
              </>
            }
            onConfirm={async () => {
              await api.askApply(m.id, { action: "create", name, ...base });
              invalidate(true);
              onDone();
            }}
          />
        ) : (
          <>
            <button
              type="button"
              className="btn btn--primary"
              disabled={busy || !titlesOk || !target}
              onClick={() => void act({ action: "file", project_id: project, ...base })}
              data-testid="ask-file"
            >
              File {n === 1 ? "task" : `${n} tasks`}
            </button>
            {thread.can_run && !onMac && (
              <ConfirmButton
                label="File and run"
                title="File and run"
                danger={false}
                small={false}
                disabled={busy || !titlesOk || !target}
                confirmLabel="File and run"
                sentence={
                  <>
                    Files {n} {plural} in {target?.name ?? "the project"} and starts the first one now: an agent works on a branch on the server and
                    spends money until it is done.
                  </>
                }
                onConfirm={async () => {
                  await api.askApply(m.id, { action: "file_run", project_id: project, ...base });
                  invalidate(true);
                  onDone();
                }}
              />
            )}
          </>
        )}
        <button type="button" className="btn btn--ghost" disabled={busy} onClick={() => void act({ action: "dismiss" })} data-testid="ask-dismiss">
          Dismiss
        </button>
      </div>
    </section>
  );
}

/** A proposed read-only investigation run (T-67): the owner's click on Investigate starts it. */
function InvestigateCard({ m, thread, onDone }: { m: AskMessage; thread: AskThread; onDone: () => void }) {
  const inv = m.proposal!.investigate!;
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const name = inv.project ?? thread.projects.find((o) => o.id === inv.project_id)?.name ?? inv.project_id;
  const dismiss = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.askApply(m.id, { action: "dismiss" });
      onDone();
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="ask-card" data-testid="proposal-card" data-kind="investigate" aria-label="Proposed investigation">
      <div className="ask-card__where">
        <span className="badge badge--accent">Investigation</span>
        <span>
          in <b>{name}</b>
        </span>
      </div>
      <p className="ask-task__body" data-testid="investigate-question">
        {inv.question}
      </p>
      {inv.mac && <p className="ask-hint">This project lives on a Mac: an investigation runs only for server projects.</p>}
      {error && (
        <p className="error-note" role="alert" data-testid="ask-apply-error">
          {error}
        </p>
      )}
      <div className="ask-card__actions">
        {thread.can_investigate && !inv.mac && (
          <ConfirmButton
            label="Investigate"
            title="Start a read-only investigation"
            danger={false}
            small={false}
            disabled={busy}
            confirmLabel="Investigate"
            sentence={
              <>
                Starts a read-only agent in a copy of {name} that answers this question here; it changes nothing and spends up to{" "}
                {usd(thread.investigate_usd ?? 1)}.
              </>
            }
            onConfirm={async () => {
              await api.askApply(m.id, { action: "investigate" });
              invalidate(true);
              onDone();
            }}
          />
        )}
        <button type="button" className="btn btn--ghost" disabled={busy} onClick={() => void dismiss()} data-testid="ask-dismiss">
          Dismiss
        </button>
      </div>
    </section>
  );
}

/** The connection broke or the proxy answered for the server: the server may still be working. */
const connectionLost = (e: unknown): boolean => e instanceof TypeError || (e instanceof ApiError && [502, 504, 520, 522, 524].includes(e.status));

const ANSWER_POLL_MS = 3_000;
/** an answer is at most two model calls, each up to 25 s in the queue and 60 s of work */
const ANSWER_WAIT_MS = 180_000;

/** The server drops control and invisible format characters before it stores a message. */
const visible = (s: string): string => s.replace(/[\p{Cc}\p{Cf}\s]/gu, "");

/**
 * What became of `text`, sent after message `last`, once the connection was lost: answered, stored
 * but not answered in time, or not stored as far as can be told.
 */
async function outcome(last: number, text: string): Promise<"answered" | "stored" | "unknown"> {
  const until = Date.now() + ANSWER_WAIT_MS;
  let misses = 0;
  let stored = false;
  do {
    await new Promise((r) => setTimeout(r, ANSWER_POLL_MS));
    const t = await api.ask().catch(() => undefined);
    if (!t) {
      if (++misses >= 5) break; // unreachable for 15 s and more
      continue;
    }
    misses = 0;
    const at = t.messages.findIndex((m) => m.id > last && m.role === "user" && visible(m.text) === visible(text));
    if (at < 0) return "unknown";
    stored = true;
    if (t.messages.slice(at + 1).some((m) => m.role === "assistant")) return "answered";
  } while (Date.now() < until);
  return stored ? "stored" : "unknown";
}

/** How long a start reported as "starting" (no run id yet) is waited for. */
const PENDING_START_MS = 10 * 60_000;

/**
 * How many investigations are still under way: a started card whose run is still running, or one
 * whose start is pending (no run id yet) and recent, with no answer after it. A run that ended
 * (answered, interrupted, or cut off by a restart) is not waited for.
 */
const awaiting = (t: AskThread, now: number): number => {
  const running = new Set(t.investigations_running ?? []);
  return t.messages.filter((m, i) => {
    if (!m.proposal?.investigate || m.state !== "started") return false;
    const run = m.result?.run_id;
    if (run) return running.has(run);
    return now - Date.parse(m.created) < PENDING_START_MS && !t.messages.slice(i + 1).some((x) => x.source === "investigation");
  }).length;
};

function Bubble({ m, thread, now, onDone }: { m: AskMessage; thread: AskThread; now: number; onDone: () => void }) {
  const mine = m.role === "user";
  return (
    <article className={`ask-msg ask-msg--${m.role}`} data-testid="ask-message" data-role={m.role} data-state={m.state || undefined}>
      <header className="ask-msg__head">
        <b>{mine ? "You" : "Baton"}</b>
        <time dateTime={m.created} className="muted">
          {timeAgo(m.created, now)}
        </time>
        {!mine && m.source === "rules" && <span className="badge badge--amber">rules</span>}
        {!mine && m.source === "investigation" && <span className="badge badge--accent">investigation</span>}
        {!mine && m.state === "dismissed" && <span className="badge">dismissed</span>}
      </header>
      {m.text && <p className="ask-msg__text">{m.text}</p>}
      {!mine && m.proposal && <Proposal m={m} thread={thread} onDone={onDone} />}
      {!mine && !m.proposal && m.result && <Outcome m={m} />}
    </article>
  );
}

/** Past conversations with a text search; opening one makes it the current conversation. */
function History({ now, onOpen }: { now: number; onOpen: (id: string) => Promise<void> }) {
  const [search, setSearch] = useState("");
  const [term, setTerm] = useState("");
  const [error, setError] = useState<string | null>(null);
  const q = useQuery(() => api.askThreads(term), [term]);
  const id = useId();
  useEffect(() => {
    const t = setTimeout(() => setTerm(search.trim()), 250);
    return () => clearTimeout(t);
  }, [search]);
  const threads = q.data?.threads;
  const failed = error ?? q.error;
  return (
    <section className="ask-history" aria-label="Past conversations" data-testid="ask-threads">
      <label htmlFor={id} className="sr-only">
        Search conversations
      </label>
      <input id={id} type="search" className="field" value={search} maxLength={100} placeholder="Search in all messages" onChange={(e) => setSearch(e.target.value)} />
      {failed && (
        <p className="error-note" role="alert">
          {failed}
        </p>
      )}
      {threads?.length === 0 && <p className="empty">{term ? "No conversation contains that." : "No conversations yet."}</p>}
      <ul>
        {threads?.map((t) => (
          <li key={t.id}>
            <button type="button" aria-current={t.current || undefined} onClick={() => onOpen(t.id).catch((e: unknown) => setError(errText(e)))}>
              <span className="ask-history__title">{t.title}</span>
              <span className="muted">
                {t.current ? "current · " : ""}
                {t.messages} {t.messages === 1 ? "message" : "messages"} · {timeAgo(t.updated, now)}
              </span>
            </button>
          </li>
        ))}
      </ul>
    </section>
  );
}

export function Ask() {
  const q = useQuery(() => api.ask(), []);
  const now = useNow(30_000);
  const [text, setText] = useState("");
  const [project, setProject] = useState("");
  const [model, setModel] = useState("");
  const [history, setHistory] = useState(false);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState<string | null>(null);
  const log = useRef<HTMLDivElement>(null);
  const field = useRef<HTMLTextAreaElement>(null);
  const inputId = useId();
  const pickId = useId();
  const modelId = useId();
  const thread = q.data;
  const count = thread?.messages.length ?? 0;
  const models = thread?.models ?? [];

  const waitingFor = thread ? awaiting(thread, now) : 0;
  // the newest message is still being answered (the connection was lost, or it was sent elsewhere)
  const newest = thread?.messages.at(-1);
  const unanswered = newest?.role === "user" && now - Date.parse(newest.created) < PENDING_START_MS;
  const waiting = waitingFor > 0 || unanswered;
  const reload = q.reload;
  useEffect(() => {
    // an investigation answers in a few minutes: look for it while one is running
    if (!waiting) return;
    const t = setInterval(reload, 10_000);
    return () => clearInterval(t);
  }, [waiting, reload]);

  useEffect(() => {
    // newest message into view after a send or a reply
    const el = log.current;
    if (!el) return;
    if (el.scrollHeight > el.clientHeight && getComputedStyle(el).overflowY === "auto") el.scrollTop = el.scrollHeight;
    else el.lastElementChild?.scrollIntoView({ block: "nearest" }); // a phone scrolls the page
  }, [count, pending]);

  const newConversation = async () => {
    await api.askClear();
    setHistory(false);
    q.reload();
  };

  const send = async (e?: FormEvent) => {
    e?.preventDefault();
    let t = text.trim();
    if (!t || sending) return;
    let useModel = model;
    const cmd = /^\/(new|model)\b\s*([\s\S]*)$/i.exec(t);
    if (cmd?.[1]?.toLowerCase() === "new") {
      setError(null);
      try {
        await newConversation();
      } catch (err) {
        setError(errText(err));
        return;
      }
      t = cmd[2]!.trim();
      setText(t);
      if (!t) return;
    } else if (cmd) {
      const m = /^(\S*)\s*([\s\S]*)$/.exec(cmd[2]!)!;
      const name = m[1]!.toLowerCase();
      if (!models.includes(name)) {
        setError(`Unknown model. Write /model and one of ${models.join(", ")}.`);
        return;
      }
      t = m[2]!.trim();
      if (!t) {
        // without a message it sets the picker for the next ones
        setModel(name);
        setText("");
        setError(null);
        return;
      }
      useModel = name;
    }
    const last = thread?.messages.at(-1)?.id ?? 0;
    setSending(true);
    setError(null);
    setPending(t);
    try {
      try {
        await api.askSend(t, project || undefined, useModel || undefined);
      } catch (err) {
        // A slow answer can outlive the connection (the proxy in front gives up after 100 s) while the
        // server goes on: the message is stored, so wait for its answer instead of asking to resend.
        if (!connectionLost(err)) throw err;
        const got = await outcome(last, t);
        if (got === "unknown") throw new Error("Baton could not be reached. Your message is still here: try again.", { cause: err });
        if (got === "stored") setError("Baton has your message but has not answered yet. The answer appears here when it is ready; no need to send it again.");
      }
      setText("");
    } catch (err) {
      setError(errText(err));
    } finally {
      q.reload(); // also after a failure: the thread may hold more than this page knows
      setSending(false);
      setPending(null);
    }
  };
  // The field is disabled while a message is on its way, which drops the focus. Not given back on a
  // phone: the keyboard would come up over the answer.
  const wasSending = useRef(false);
  useEffect(() => {
    if (wasSending.current && !sending && !window.matchMedia("(max-width: 860px)").matches) field.current?.focus({ preventScroll: true });
    wasSending.current = sending;
  }, [sending]);
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void send();
    }
  };

  return (
    <div className="view ask" data-testid="ask-view">
      <div className="view-head">
        <div>
          <h1>Ask</h1>
          <p>One chat for everything: say what you want, Baton picks the project or proposes a new one, and you decide what is filed.</p>
        </div>
        {thread && (
          <div className="ask-head__actions">
            <button type="button" className="btn" aria-pressed={history} onClick={() => setHistory((v) => !v)} disabled={sending} data-testid="ask-history">
              {history ? "Back to chat" : "History"}
            </button>
            <button
              type="button"
              className="btn"
              disabled={count === 0 || sending}
              onClick={() => {
                setError(null);
                newConversation().catch((err: unknown) => setError(errText(err)));
              }}
            >
              New conversation
            </button>
          </div>
        )}
      </div>

      {q.data === null && (
        <p className="empty" role="status" data-testid="ask-unavailable">
          Ask runs on the Baton server. Open the server's address in your browser to use it.
        </p>
      )}
      {q.error && !thread && q.data !== null && (
        <p className="error-note" role="alert">
          Could not load the conversation: {q.error}
        </p>
      )}
      {!thread && q.data === undefined && !q.error && <div className="skeleton" style={{ height: 160, borderRadius: 18 }} />}

      {thread && history && (
        <History
          now={now}
          onOpen={async (id) => {
            await api.askOpen(id);
            setHistory(false);
            q.reload();
          }}
        />
      )}
      {thread && !history && (
        <>
          <div className="ask-log" ref={log} role="log" aria-live="polite" aria-label="Conversation" data-testid="ask-log">
            {count === 0 && !pending && (
              <p className="empty" data-testid="ask-empty">
                Nothing yet. Try: "add a retry to the webhook sender in order-tracker", or "I want a small tool that watches my garage door".
                Start with <code>projectname:</code> to choose the project yourself.
              </p>
            )}
            {thread.messages.map((m) => (
              <Bubble key={m.id} m={m} thread={thread} now={now} onDone={q.reload} />
            ))}
            {waiting && !pending && (
              <p className="ask-thinking muted" role="status" data-testid="ask-investigating">
                {waitingFor === 1 ? "An investigation is running; its answer appears here." : `${waitingFor} investigations are running; their answers appear here.`}
              </p>
            )}
            {pending && (
              <>
                <article className="ask-msg ask-msg--user" data-testid="ask-message" data-role="user">
                  <header className="ask-msg__head">
                    <b>You</b>
                  </header>
                  <p className="ask-msg__text">{pending}</p>
                </article>
                <p className="ask-thinking muted" role="status" data-testid="ask-thinking">
                  Baton is thinking…
                </p>
              </>
            )}
          </div>

          <form className="ask-form" onSubmit={(e) => void send(e)} aria-label="Send a message">
            <div className="ask-form__row">
              <label htmlFor={pickId} className="ask-form__label">
                Project
              </label>
              <select id={pickId} className="field" value={project} onChange={(e) => setProject(e.target.value)} data-testid="ask-project">
                <option value="">Baton picks the project</option>
                {thread.projects.map((o) => (
                  <option key={o.id} value={o.id}>
                    {o.name}
                    {o.where ? ` (${o.where})` : ""}
                  </option>
                ))}
              </select>
              {models.length > 0 && (
                <>
                  <label htmlFor={modelId} className="ask-form__label">
                    Model
                  </label>
                  <select id={modelId} className="field" value={model} onChange={(e) => setModel(e.target.value)} data-testid="ask-model">
                    <option value="">Default model ({thread.model})</option>
                    {models
                      .filter((m) => m !== thread.model)
                      .map((m) => (
                        <option key={m} value={m}>
                          {m}
                        </option>
                      ))}
                  </select>
                </>
              )}
            </div>
            <label htmlFor={inputId} className="sr-only">
              Message
            </label>
            <div className="ask-form__row ask-form__row--send">
              <textarea
                id={inputId}
                ref={field}
                className="field ask-form__input"
                rows={2}
                value={text}
                maxLength={MAX_MESSAGE}
                placeholder="What do you want done? Enter sends, Shift+Enter adds a line."
                onChange={(e) => setText(e.target.value)}
                onKeyDown={onKey}
                disabled={sending}
                data-testid="ask-input"
              />
              <button type="submit" className="btn btn--primary" disabled={sending || !text.trim()} data-testid="ask-send">
                <Icon name="arrowUp" size={18} />
                Send
              </button>
            </div>
            {error && (
              <p className="error-note" role="alert" data-testid="ask-error">
                {error}
              </p>
            )}
            <p className="ask-spend muted" data-testid="ask-spend">
              Today {usd(thread.spent_usd)} of {usd(thread.daily_usd)} · up to {usd(thread.per_message_usd)} a model call (a message may take two) · model {thread.model}. Past the daily
              limit Baton files your message as typed, without the model.
            </p>
          </form>
        </>
      )}
    </div>
  );
}
