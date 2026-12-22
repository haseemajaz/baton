// Mock of the run history and the run log (T-84): example names only.
import type { BacklogItem, HistoryRun, Run, RunHistoryResponse, RunLogLine, RunLogResponse } from "./api";

class MockError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message);
  }
}

const ago = (hours: number) => new Date(Date.now() - hours * 3_600_000).toISOString();

const past = (o: Pick<HistoryRun, "id" | "project_id" | "project" | "item_id" | "branch" | "state" | "summary"> & Partial<HistoryRun>, hours: number): HistoryRun => ({
  device: "",
  tool: "claude",
  model: "claude-sonnet-5-5",
  size: "s",
  gates: o.state === "failed" ? "failed" : "passed",
  reason: "",
  started: ago(hours),
  ended: ago(hours - 0.4),
  usd: 1.2,
  ...o,
});

const PAST: HistoryRun[] = [
  past({ id: "r-0099", project_id: "billing-service", project: "billing-service", item_id: "T-14", branch: "baton/T-14-rack-label-templates", state: "failed", summary: "I could not find where label sizes are configured.", reason: "no commit on branch" }, 5),
  past({ id: "r-0091", project_id: "mobile-app", project: "mobile-app", item_id: "T-3", branch: "baton/T-3-offline-cache", state: "merged", summary: "Added an offline cache for the order list. 100% of the tests pass." }, 52),
  past({ id: "r-0085", project_id: "baton", project: "baton", item_id: "T-90", branch: "baton/T-90-a-very-long-branch-name-that-must-wrap-on-a-phone-instead-of-widening-the-page", state: "merged", summary: "Rate limits now wait for the reset time instead of failing the run." }, 400),
];

const MAC_RUN = past({ id: "r-0031", device: "Mac", project_id: "", project: "order-tracker", item_id: "T-2", branch: "", state: "review", summary: "Added a CSV export of open orders." }, 1);

export function runHistoryRoute(q: URLSearchParams, running: Run[], backlog: BacklogItem[], server: boolean): RunHistoryResponse {
  const live: HistoryRun[] = running.map((r) => ({ ...r, device: "", gates: "" }));
  const words = (q.get("q") ?? "").toLowerCase().split(/\s+/).filter(Boolean);
  const runs = [...live, ...(server ? [MAC_RUN] : []), ...PAST]
    .map((r) => {
      const it = backlog.find((i) => i.project_id === r.project_id && i.id === r.item_id);
      return it ? { ...r, title: it.title, board_project: it.project_id } : r;
    })
    .filter((r) => {
      const hay = [r.item_id, r.title ?? "", r.project, r.branch, r.summary].join("\n").toLowerCase();
      return words.every((w) => hay.includes(w));
    })
    .sort((a, b) => b.started.localeCompare(a.started));
  return { since: q.get("since") ?? "30d", runs: runs.slice(0, Number(q.get("limit") ?? 200)), totals: [] };
}

const FIRST: RunLogLine[] = [
  { kind: "text", text: "I will read the installer first." },
  { kind: "tool", text: "Read: internal/launchd/install.go" },
  { kind: "tool", text: "Bash: go test ./internal/launchd/... -run TestInstall -count=1 -v -coverprofile=/tmp/example/a/very/long/path/without/any/spaces/that/has/to/wrap/cover.out" },
  { kind: "error", text: "exit 1: --- FAIL: TestInstallTwice" },
  { kind: "text", text: "<b>The second install</b> must replace the agent. The token was FORGEJO_TOKEN=***" },
];

export function runLogRoute(id: string, q: URLSearchParams, running: Run[], server: boolean): RunLogResponse {
  if (server && id === MAC_RUN.id) throw new MockError(409, "this run's log is on Mac: open Baton there to read it");
  const live = running.find((r) => r.id === id);
  const old = PAST.find((r) => r.id === id);
  if (!live && !old) throw new MockError(404, "no such run");
  const base = { run_id: id, item_id: (live ?? old)!.item_id, state: (live ?? old)!.state, more: false, missing: false };
  // The offset counts lines here. A running run writes one more line per read.
  const from = q.get("offset");
  if (old) {
    const lines: RunLogLine[] = [...Array.from({ length: 60 }, (_, i): RunLogLine => ({ kind: "tool", text: `Bash: step ${i + 1}` })), { kind: "done", text: old.summary }];
    return { ...base, running: false, earlier: from === null, next: lines.length, size: lines.length, lines: lines.slice(Number(from ?? 0)) };
  }
  const isRunning = live!.state === "running";
  if (from === null) return { ...base, running: isRunning, earlier: false, next: FIRST.length, size: FIRST.length, lines: FIRST };
  const at = Number(from);
  return { ...base, running: isRunning, earlier: false, next: at + 1, size: at + 1, lines: [{ kind: "tool", text: `Edit: internal/launchd/file${at + 1}.go` }] };
}
