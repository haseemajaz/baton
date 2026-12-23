import { useState, type ReactNode } from "react";
import { api, type AutopilotProject, type AutopilotResult, type AutopilotReviewLine, type AutopilotView } from "../api";
import { ConfirmButton } from "../components/ConfirmButton";
import { timeAgo, useQuery } from "../lib";
import { withStepUp } from "../stepup";
import { OUTCOME_LABEL, outcomeStatus } from "./autopilotText";
import "./autopilot.css";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

type Guard = <T>(fn: () => Promise<T>) => Promise<T>;

function Recent({ lines, base, guard, reload }: { lines: AutopilotReviewLine[]; base: string; guard: Guard; reload: () => void }) {
  const [now] = useState(() => Date.now());
  if (lines.length === 0) return <p className="muted ap-note">No run has been judged yet.</p>;
  return (
    <ul className="ap-recent" aria-label="Recent runs" data-testid="autopilot-recent-list">
      {lines.map((r) => (
        <li key={r.review_id} data-testid="autopilot-recent" data-outcome={r.outcome}>
          <div className="ap-row">
            <span className="mono">{r.item_id}</span>
            <span className="pill" data-status={r.reverted_at ? "unset" : outcomeStatus(r.outcome)}>
              {r.reverted_at ? "Merge reverted" : OUTCOME_LABEL[r.outcome]}
            </span>
            <span className="muted">{r.at ? timeAgo(r.at, now) : ""}</span>
            {r.merge_commit && <span className="mono muted">{r.merge_commit}</span>}
            {r.reverted_by && <span className="muted">reverted by {r.reverted_by}</span>}
            {r.revertable && (
              <span className="ap-row--end">
                <ConfirmButton
                  label="Revert"
                  title={`Revert ${r.item_id}?`}
                  sentence={`Baton makes a revert commit of this merge on ${base || "its branch"} and pushes it to Forgejo (never forced); the task goes back to Ready. Nothing is undeployed.`}
                  confirmLabel="Revert the merge"
                  onConfirm={async () => {
                    await guard(() => api.autopilotRevert(r.review_id));
                    reload();
                  }}
                />
              </span>
            )}
          </div>
          {(r.detail || r.findings.length > 0) && (
            <details>
              <summary className="muted">Why</summary>
              {r.detail && <p className="ap-note">{r.detail}</p>}
              {r.findings.length > 0 && (
                <ul className="ap-note" aria-label="Reviewer findings">
                  {r.findings.map((f, i) => (
                    <li key={i}>{f}</li>
                  ))}
                </ul>
              )}
            </details>
          )}
        </li>
      ))}
    </ul>
  );
}

function ProjectCard({ p, view, guard, reload }: { p: AutopilotProject; view: AutopilotView; guard: Guard; reload: () => void }) {
  const [globs, setGlobs] = useState(p.deny_globs.join("\n"));
  const [lines, setLines] = useState(String(p.max_diff_lines));
  const [files, setFiles] = useState(String(p.max_files));
  const [cap, setCap] = useState(String(p.daily_cap));
  const [flag, setFlag] = useState<"default" | "yes" | "no">(p.production_set === null ? "default" : p.production_set ? "yes" : "no");
  const [ack, setAck] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const base = p.base_branch || "(unknown branch)";
  const deployCI = p.deploy_ci ?? [];
  // a pipeline that runs on push makes the line a production line whatever the flag says
  const effProd = flag === "yes" || deployCI.length > 0 ? true : flag === "no" ? false : p.base_branch !== "main" && p.base_branch !== "dev";

  const save = async () => {
    await guard(() =>
      api.setAutoMerge(p.id, {
        auto_merge: true,
        deny_globs: globs.split("\n").map((s) => s.trim()).filter(Boolean),
        max_diff_lines: Number(lines) || 0,
        max_files: Number(files) || 0,
        daily_cap: Number(cap) || 0,
        production: flag === "default" ? null : flag === "yes",
        confirm_production: effProd ? p.base_branch : "",
      }),
    );
    setAck(false);
    reload();
  };
  const off = async () => {
    setError(null);
    try {
      await api.setAutoMerge(p.id, { auto_merge: false });
      reload();
    } catch (e) {
      setError(errText(e));
    }
  };

  return (
    <li className="card ap-card" data-testid="autopilot-project" data-project={p.name}>
      <div className="ap-row">
        <h2>{p.name}</h2>
        <span className="pill" data-status={p.agents_held ? "unset" : "ok"} data-testid="autopilot-agents">
          {p.agents_held ? "Agents held" : "Agents allowed"}
        </span>
        <span className="pill" data-status={p.auto_merge ? "ok" : "unset"} data-testid="autopilot-merge-state">
          {p.auto_merge ? "Auto-merge on" : "Auto-merge off"}
        </span>
        <span className="muted mono" data-testid="autopilot-base">
          base: {base}
        </span>
        {p.production && (
          <span className="pill" data-status="failing" data-testid="autopilot-production">
            Production line
          </span>
        )}
        <span className="muted ap-row--end" data-testid="autopilot-today">
          merged today {p.merged_today} / {p.daily_cap}
        </span>
      </div>
      {deployCI.length > 0 && (
        <p className="ap-note" data-testid="autopilot-deploy-ci">
          A push to {base} runs a pipeline here ({deployCI.join(", ")}), so a merge Baton pushes may deploy. That is why it is a production line.
        </p>
      )}
      <p className="muted ap-note" data-testid="autopilot-ci-heuristic">
        Pipelines are found by looking at the repository's files, which is a guess: Baton cannot see a webhook that deploys on every push. If one exists, mark the line as production yourself.
      </p>
      {p.auto_merge && p.production_confirmed && (
        <p className="ap-note" data-testid="autopilot-production-ack">
          Your exception: Baton may merge into {p.base_branch} of {p.name}, the production line, without asking
          {p.production_ack_by ? `, confirmed by ${p.production_ack_by}` : ""}.
        </p>
      )}
      <details>
        <summary>Rules and limits</summary>
        <div className="ap-card">
          <p className="ap-note muted">
            These paths always stay in review, in every project, and cannot be removed here:
          </p>
          <p className="ap-locked card" data-testid="autopilot-defaults">
            {view.defaults.deny_globs.join("  ")}
          </p>
          <p className="ap-note muted">Any change that deletes or renames a test file also stays in review.</p>
          <label className="ap-field">
            <span>More paths that stay in review (one pattern per line)</span>
            <textarea className="field" aria-label="Extra deny globs" value={globs} onChange={(e) => setGlobs(e.target.value)} />
          </label>
          <div className="ap-limits">
            <label className="ap-field">
              <span>Largest change (lines)</span>
              <input className="field" inputMode="numeric" aria-label="Largest change in lines" value={lines} onChange={(e) => setLines(e.target.value)} />
            </label>
            <label className="ap-field">
              <span>Most files</span>
              <input className="field" inputMode="numeric" aria-label="Most files" value={files} onChange={(e) => setFiles(e.target.value)} />
            </label>
            <label className="ap-field">
              <span>Merges per day</span>
              <input className="field" inputMode="numeric" aria-label="Merges per day" value={cap} onChange={(e) => setCap(e.target.value)} />
            </label>
            <label className="ap-field">
              <span>Production line</span>
              <select className="field" aria-label="Production line" value={flag} onChange={(e) => setFlag(e.target.value as typeof flag)}>
                <option value="default">By branch (everything but main and dev)</option>
                <option value="yes">Yes, a production line</option>
                <option value="no">No</option>
              </select>
            </label>
          </div>
        </div>
      </details>
      <div className="ap-row">
        <ConfirmButton
          label={p.auto_merge ? "Save changes" : "Turn on auto-merge"}
          title={p.auto_merge ? `Save the auto-merge rules of ${p.name}?` : `Turn on auto-merge for ${p.name}?`}
          danger={false}
          small={false}
          disabled={p.agents_held || view.stopped}
          confirmDisabled={effProd && !ack}
          sentence={
            <>
              After a run passes its gate and a separate review agent approves it, Baton merges it into <b>{base}</b> of {p.name} and pushes to Forgejo (never forced). Baton itself does not deploy, but a push can start a pipeline of the project, which may deploy.
              Rule or secret files, lockfiles, migrations, deleted tests, big diffs and tasks tagged #security or #prod always stay for you. This needs a passkey check.
            </>
          }
          confirmLabel={p.auto_merge ? "Save" : "Turn on auto-merge"}
          onConfirm={save}
        >
          {effProd && (
            <label className="ap-prod" data-testid="autopilot-production-confirm">
              <input type="checkbox" checked={ack} onChange={(e) => setAck(e.target.checked)} />
              <span>
                Baton may merge into {base} of {p.name}, the production line, without asking you
              </span>
            </label>
          )}
        </ConfirmButton>
        {p.auto_merge && (
          <button type="button" className="btn" onClick={() => void off()}>
            Turn off auto-merge
          </button>
        )}
        {p.agents_held && <span className="muted">Turn autopilot on for this project first.</span>}
      </div>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
      <Recent lines={p.recent} base={p.base_branch} guard={guard} reload={reload} />
    </li>
  );
}

function MasterSwitch({ view, guard, reload }: { view: AutopilotView; guard: Guard; reload: () => void }) {
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [plan, setPlan] = useState(true);
  const [results, setResults] = useState<AutopilotResult[] | null>(null);
  const ids = [...picked];
  const toggle = (id: string) =>
    setPicked((s) => {
      const n = new Set(s);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const names = view.projects.filter((p) => picked.has(p.id)).map((p) => p.name);
  const plural = (n: number) => `${n} project${n === 1 ? "" : "s"}`;

  return (
    <section className="card ap-card" aria-label="Master switch" data-testid="autopilot-master">
      <h2>Master switch</h2>
      <p className="ap-note muted">
        Pick the projects Baton may work on without you. Agents are allowed there, tasks you file from Telegram start on their own (never #security or #prod), and Telegram's /run works. Auto-merge stays off until you switch it on per project below.
      </p>
      <ul className="ap-pick" aria-label="Projects">
        {view.projects.map((p) => (
          <li key={p.id}>
            <label>
              <input type="checkbox" aria-label={`Select ${p.name}`} checked={picked.has(p.id)} onChange={() => toggle(p.id)} />
              <span>{p.name}</span>
              <span className="muted">{p.covered ? "covered" : p.agents_held ? "agents held" : "agents allowed"}</span>
            </label>
          </li>
        ))}
      </ul>
      {view.routines && (
        <label className="ap-row">
          <input type="checkbox" checked={plan} onChange={(e) => setPlan(e.target.checked)} />
          <span>Also create a daily plan routine that keeps three tasks Ready</span>
        </label>
      )}
      <div className="ap-row">
        <ConfirmButton
          label={ids.length ? `Turn autopilot on for ${plural(ids.length)}` : "Turn autopilot on"}
          title={`Let Baton work without you in ${plural(ids.length)}?`}
          danger={false}
          small={false}
          disabled={ids.length === 0 || view.stopped}
          sentence={
            <>
              Agents may start tasks on their own in {names.join(", ")}, and tasks you file from Telegram start without waiting for you. This needs a passkey check; Telegram gets a message.
            </>
          }
          confirmLabel="Turn autopilot on"
          onConfirm={async () => {
            const r = await guard(() => api.autopilotOn(ids, plan && view.routines));
            setResults(r.results);
            setPicked(new Set());
            reload();
          }}
        />
        <ConfirmButton
          label={ids.length ? `Turn off for ${plural(ids.length)}` : "Turn off for selected"}
          title={`Hold agents in ${plural(ids.length)}?`}
          disabled={ids.length === 0}
          sentence="Agents are held in the selected projects and auto-merge goes off; nothing starts there until you allow it again. Running agents finish."
          confirmLabel="Hold agents"
          onConfirm={async () => {
            const r = await api.autopilotOff(ids, false);
            setResults(r.results);
            setPicked(new Set());
            reload();
          }}
        />
        <ConfirmButton
          label="Turn everything off"
          title="Turn the autopilot off everywhere?"
          sentence="Agents are held in every project, auto-merge and project creation from Telegram go off, and tasks from Telegram wait for you again. Running agents finish; use Stop all to cancel them."
          confirmLabel="Turn everything off"
          onConfirm={async () => {
            const r = await api.autopilotOff([], true);
            setResults(r.results);
            reload();
          }}
        />
      </div>
      {results && (
        <ul className="ap-results" aria-label="Results" data-testid="autopilot-results">
          {results.map((r) => (
            <li key={r.id} data-status={r.ok ? "ok" : "failing"}>
              {r.name}: {r.ok ? `done${r.routine === "created" ? ", plan routine created" : r.routine === "exists" ? ", plan routine already there" : ""}` : r.error}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function TelegramCreate({ view, guard, reload }: { view: AutopilotView; guard: Guard; reload: () => void }) {
  const [cap, setCap] = useState(String(view.telegram_create_cap));
  const [error, setError] = useState<string | null>(null);
  return (
    <section className="card ap-card" aria-label="Telegram may create projects" data-testid="autopilot-telegram-create">
      <div className="ap-row">
        <h2>Telegram may create projects</h2>
        <span className="pill" data-status={view.telegram_create ? "ok" : "unset"} data-testid="autopilot-telegram-create-state">
          {view.telegram_create ? "On" : "Off"}
        </span>
        <span className="muted ap-row--end">
          created from Telegram today {view.telegram_created_today} / {view.telegram_create_cap}
        </span>
      </div>
      <p className="ap-note muted">
        When on, the new-project card in Telegram has a Create button. It makes the repository and registers the project like the browser does, never overwrites anything, and never for a Work project. Its agents start only while the autopilot is on; auto-merge is never turned on from here.
      </p>
      <div className="ap-row">
        <label className="ap-field">
          <span>Projects per day (1 to {view.defaults.telegram_create_cap_max})</span>
          <input className="field" inputMode="numeric" aria-label="Projects created from Telegram per day" value={cap} onChange={(e) => setCap(e.target.value)} />
        </label>
        {view.telegram_create ? (
          <button
            type="button"
            className="btn"
            onClick={() => {
              setError(null);
              api.setTelegramCreate(false).then(reload, (e: unknown) => setError(errText(e)));
            }}
          >
            Turn off
          </button>
        ) : (
          <ConfirmButton
            label="Turn on"
            title="Let Telegram create projects?"
            danger={false}
            small={false}
            sentence={`A message from your Telegram chat can then create up to ${Number(cap) || view.telegram_create_cap} new projects a day on the server. This needs a passkey check; Telegram gets a message.`}
            confirmLabel="Turn on"
            onConfirm={async () => {
              await guard(() => api.setTelegramCreate(true, Number(cap) || undefined));
              reload();
            }}
          />
        )}
      </div>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}

/** "AI review for every project" (T-73, default on): reviews only where auto-merge is off. */
function ReviewAll({ view, guard, reload }: { view: AutopilotView; guard: Guard; reload: () => void }) {
  const [error, setError] = useState<string | null>(null);
  const on = view.review_all !== false;
  return (
    <section className="card ap-card" aria-label="AI review for every project" data-testid="autopilot-review-all">
      <div className="ap-row">
        <h2>AI review for every project</h2>
        <span className="pill" data-status={on ? "ok" : "unset"} data-testid="autopilot-review-all-state">
          {on ? "On" : "Off"}
        </span>
      </div>
      <p className="ap-note muted">
        The same tool-less AI review also judges the runs of server projects without auto-merge. There it only reviews: an approved run waits in the review queue in Tasks, where you merge it at exactly the approved commit. Projects whose agents are held and Work projects are never reviewed.
      </p>
      <div className="ap-row">
        {on ? (
          <button
            type="button"
            className="btn"
            onClick={() => {
              setError(null);
              api.setReviewAll(false).then(reload, (e: unknown) => setError(errText(e)));
            }}
          >
            Turn off
          </button>
        ) : (
          <ConfirmButton
            label="Turn on"
            title="Review every project's runs?"
            danger={false}
            small={false}
            sentence="Every run that reaches In review on the server then gets a tool-less AI review, paid from the budget; nothing is merged without auto-merge or your click. This needs a passkey check; Telegram gets a message."
            confirmLabel="Turn on"
            onConfirm={async () => {
              await guard(() => api.setReviewAll(true));
              reload();
            }}
          />
        )}
      </div>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}

export function Autopilot() {
  const q = useQuery(() => api.autopilot(), []);
  const [asking, setAsking] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const guard: Guard = (fn) => withStepUp(fn, setAsking);
  const view = q.data ?? null;
  const { reload } = q;
  const covered = view?.projects.filter((p) => p.covered).length ?? 0;
  const merging = view?.projects.filter((p) => p.auto_merge).length ?? 0;
  const state = !view ? "" : view.stopped ? "stopped" : view.paused ? "paused" : covered > 0 ? "on" : "off";

  let status: ReactNode = null;
  if (view) {
    status = (
      <section className="card ap-card" aria-label="Status" data-testid="autopilot-status" data-state={state}>
        <div className="ap-row">
          <h2>
            {state === "stopped" && "Stopped"}
            {state === "paused" && "Paused"}
            {state === "on" && "On"}
            {state === "off" && "Off"}
          </h2>
          <span className="muted">
            {covered} project{covered === 1 ? "" : "s"} covered, auto-merge on in {merging}
          </span>
          <span className="ap-row--end ap-row">
            {view.stopped && (
              <ConfirmButton
                label="Resume autopilot"
                title="Resume the autopilot?"
                danger={false}
                small={false}
                sentence="Baton may start work and auto-merge again wherever the switches below are on, and the dispatcher continues. This needs a passkey check."
                confirmLabel="Resume"
                onConfirm={async () => {
                  await guard(() => api.autopilotResume());
                  reload();
                }}
              />
            )}
            <ConfirmButton
              label="Stop all"
              title="Stop everything now?"
              disabled={view.stopped}
              sentence="Every running agent is cancelled, nothing new starts or merges, and Telegram's /run stops, until you resume with your passkey. Work already done stays on its branch."
              confirmLabel="Stop all"
              onConfirm={async () => {
                await api.autopilotStop();
                reload();
              }}
            />
          </span>
        </div>
        {view.stopped && (
          <p className="ap-banner" role="status" data-testid="autopilot-stopped-note">
            Stopped: auto-merge, Telegram /run, routines and new starts are off. Resuming needs your passkey.
          </p>
        )}
        {view.paused && !view.stopped && (
          <p className="ap-note" data-testid="autopilot-paused-note">
            The dispatcher is paused{view.paused_by_telegram ? " from Telegram (send /resume there to undo it)" : " (resume it from the dispatcher controls)"}: nothing new starts, routines and auto-merge wait.
          </p>
        )}
        {!view.dispatch_enabled && <p className="ap-note">The dispatcher is disabled in the configuration.</p>}
        {asking && (
          <p className="ap-note" role="status" data-testid="autopilot-stepup">
            Confirm with your passkey: a passkey check from the last five minutes is needed for this change.
          </p>
        )}
      </section>
    );
  }

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Autopilot</h1>
          <p>Let Baton work without you: agents start tasks on their own, a separate review agent checks finished runs, and approved ones are merged. Telegram reports every result.</p>
        </div>
      </div>
      {q.error && !view && (
        <p className="error-note" role="alert">
          Could not load the autopilot: {q.error}
        </p>
      )}
      {!view && !q.error && <div className="skeleton" style={{ height: 120 }} aria-hidden="true" />}
      {q.data === null && <p className="empty">The autopilot runs on the server; this Baton is not one.</p>}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
      {view && (
        <div className="ap-grid">
          {status}
          <MasterSwitch view={view} guard={guard} reload={reload} />
          {view.projects.length === 0 ? (
            <p className="empty">No server project can be covered yet.</p>
          ) : (
            <ul className="ap-grid" style={{ listStyle: "none", margin: 0, padding: 0 }} aria-label="Projects">
              {view.projects.map((p) => (
                <ProjectCard key={p.id + String(p.auto_merge) + p.max_diff_lines} p={p} view={view} guard={guard} reload={() => { setError(null); reload(); }} />
              ))}
            </ul>
          )}
          <ReviewAll key={String(view.review_all)} view={view} guard={guard} reload={reload} />
          <TelegramCreate key={String(view.telegram_create) + view.telegram_create_cap} view={view} guard={guard} reload={reload} />
        </div>
      )}
    </div>
  );
}
