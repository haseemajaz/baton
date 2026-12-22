// Mock of the knowledge map: GET /api/brain/graph and GET /api/brain/note over a small fixed vault.
// Deterministic (no randomness) so the layout and the tests are stable.

import type { BrainGraph, BrainNote, GraphNode } from "./api";

interface Note {
  path: string;
  /** titles of the notes this one links to */
  links: string[];
  project?: string;
  status?: string;
  ageDays: number;
}

const DAY = 86_400_000;

const NOTES: Note[] = [
  { path: "Home.md", links: ["Owner", "Baton", "knowledge-base", "Website"], ageDays: 2 },
  { path: "01_Context/Owner.md", links: ["Working style", "Machines", "Baton", "Website", "pipeline-bot"], ageDays: 3 },
  { path: "01_Context/Working style.md", links: ["Owner", "Code review", "Go standards"], ageDays: 20 },
  { path: "01_Context/Machines.md", links: ["Owner", "Proxmox LXC", "Baton VM"], ageDays: 12 },
  { path: "01_Context/People/Jana Novakova.md", links: ["Website"], ageDays: 40 },
  { path: "01_Context/People/Petr Svoboda.md", links: ["AssetSync", "BillingService"], ageDays: 35 },
  {
    path: "02_Projects/Baton/Baton.md",
    links: ["Baton_History", "Go standards", "Code review", "Baton VM", "Knowledge map", "knowledge-base", "Cloudflare Access"],
    project: "baton",
    status: "Stage 3 running on the VM. Knowledge map and the Ask orchestrator are next. Merges are the owner's click only.",
    ageDays: 0,
  },
  { path: "02_Projects/Baton/Baton_History.md", links: ["Baton"], ageDays: 0 },
  { path: "02_Projects/Baton/Knowledge map.md", links: ["Baton", "knowledge-base", "Obsidian"], ageDays: 1 },
  { path: "02_Projects/Baton/Baton VM.md", links: ["Baton", "Proxmox LXC", "Cloudflare Access", "Backups"], ageDays: 4 },
  {
    path: "02_Projects/knowledge-base/knowledge-base.md",
    links: ["Obsidian", "Digests", "Weekly gardener", "Baton", "Syncthing"],
    project: "knowledge-base",
    status: "Weekly gardener stable; digest extraction moved to the local model.",
    ageDays: 1,
  },
  { path: "02_Projects/knowledge-base/Weekly gardener.md", links: ["knowledge-base", "Digests"], ageDays: 8 },
  { path: "02_Projects/knowledge-base/Syncthing.md", links: ["knowledge-base", "Backups"], ageDays: 30 },
  {
    path: "02_Projects/AssetSync/AssetSync.md",
    links: ["MDM", "Petr Svoboda", "Go standards", "PowerShell"],
    project: "acme-api",
    status: "Preview and confirm flow shipped; waiting for the MDM API quota.",
    ageDays: 1,
  },
  {
    path: "02_Projects/BillingService/BillingService.md",
    links: ["SQL Server backups", "Petr Svoboda", "Go standards"],
    project: "billing-service",
    status: "Port patching UI in review.",
    ageDays: 2,
  },
  {
    path: "02_Projects/Website/Website.md",
    links: ["Jana Novakova", "Firmware baseline", "Go standards", "Customer rollout"],
    project: "website",
    status: "Work on dev; main is for customers. Customer rollout is scheduled by the owner.",
    ageDays: 1,
  },
  { path: "02_Projects/Website/Firmware baseline.md", links: ["Website"], ageDays: 25 },
  { path: "02_Projects/Website/Customer rollout.md", links: ["Website", "Backups"], ageDays: 6 },
  { path: "04_Methodology/Code review.md", links: ["Go standards", "Working style"], ageDays: 15 },
  { path: "04_Methodology/Backlog workflow.md", links: ["Baton", "Code review"], ageDays: 9 },
  { path: "04_Methodology/Incident notes.md", links: ["Backups"], ageDays: 50 },
  {
    path: "05_Trading/pipeline-bot.md",
    links: ["Risk rules", "infra", "Owner"],
    project: "pipeline-bot",
    status: "Paper trading only, live locked. Breakout strategy backtest 2024-2026 running.",
    ageDays: 44,
  },
  {
    path: "05_Trading/infra.md",
    links: ["pipeline-bot", "Risk rules"],
    project: "infra",
    status: "Paused: options data feed too expensive for the strategy size.",
    ageDays: 19,
  },
  { path: "05_Trading/Risk rules.md", links: ["pipeline-bot"], ageDays: 60 },
  { path: "06_Knowledge/Go standards.md", links: ["Go testing", "Code review"], ageDays: 5 },
  { path: "06_Knowledge/Go testing.md", links: ["Go standards"], ageDays: 7 },
  { path: "06_Knowledge/Obsidian.md", links: ["Digests", "Syncthing"], ageDays: 18 },
  { path: "06_Knowledge/Digests.md", links: ["Obsidian", "Weekly gardener"], ageDays: 3 },
  { path: "06_Knowledge/Digests/Go testing.md", links: ["Go testing"], ageDays: 3 },
  { path: "06_Knowledge/Digests/MDM quirks.md", links: ["MDM"], ageDays: 3 },
  { path: "06_Knowledge/MDM.md", links: ["AssetSync", "PowerShell"], ageDays: 22 },
  { path: "06_Knowledge/PowerShell.md", links: ["MDM"], ageDays: 31 },
  { path: "06_Knowledge/SQL Server backups.md", links: ["Backups", "BillingService"], ageDays: 28 },
  { path: "06_Knowledge/Backups.md", links: ["SQL Server backups", "Proxmox LXC"], ageDays: 10 },
  { path: "06_Knowledge/Proxmox LXC.md", links: ["Backups", "Machines"], ageDays: 16 },
  { path: "06_Knowledge/Cloudflare Access.md", links: ["Baton VM"], ageDays: 5 },
  { path: "07_Inbox/Idea - voice capture.md", links: [], ageDays: 1 },
  { path: "07_Inbox/Idea - garden planner.md", links: [], ageDays: 4 },
  { path: "07_Inbox/Read later.md", links: [], ageDays: 6 },
  { path: "08_Log/2026-12-18.md", links: ["Baton", "knowledge-base"], ageDays: 1 },
  { path: "08_Log/2026-12-19.md", links: ["Baton", "Knowledge map"], ageDays: 0 },
  { path: "09_Archive/Chats/Baton design chat.md", links: ["Baton", "Owner"], ageDays: 30 },
  { path: "09_Archive/Chats/Brain gardener chat.md", links: ["Weekly gardener"], ageDays: 45 },
  { path: "09_Archive/Chats/MDM export chat.md", links: ["MDM", "AssetSync"], ageDays: 70 },
  { path: "09_Archive/Chats/Trading idea chat.md", links: ["pipeline-bot"], ageDays: 90 },
];

const titleOf = (path: string) => path.replace(/^.*\//, "").replace(/\.md$/, "");
const topOf = (path: string) => (path.includes("/") ? path.slice(0, path.indexOf("/")) : "");

function graph(archive: boolean): BrainGraph {
  const notes = NOTES.filter((n) => archive || topOf(n.path) !== "09_Archive");
  const index = new Map(notes.map((n, i) => [titleOf(n.path), i]));
  const edges: [number, number][] = [];
  notes.forEach((n, from) => {
    for (const t of n.links) {
      const to = index.get(t);
      if (to !== undefined && to !== from) edges.push([from, to]);
    }
  });
  const nodes: GraphNode[] = notes.map((n, i) => ({
    path: n.path,
    title: titleOf(n.path),
    folder: topOf(n.path),
    links_out: edges.filter((e) => e[0] === i).length,
    links_in: edges.filter((e) => e[1] === i).length,
    project_id: n.project ?? null,
    project_name: n.project ?? null,
    updated: new Date(Date.now() - n.ageDays * DAY).toISOString(),
  }));
  const counts = new Map<string, number>();
  for (const n of nodes) counts.set(n.folder, (counts.get(n.folder) ?? 0) + 1);
  return {
    nodes,
    edges,
    folders: [...counts].map(([name, n]) => ({ name, notes: n })).sort((a, b) => a.name.localeCompare(b.name)),
    total_nodes: nodes.length,
    capped: false,
    limit: 1500,
    // test hook: ?graph=evicted makes three notes "not downloaded"
    not_downloaded: new URLSearchParams(window.location.search).get("graph") === "evicted" ? 3 : 0,
    archive,
    built: new Date().toISOString(),
  };
}

/** Answers GET /api/brain/graph and /api/brain/note (p = ["api", "brain", "graph" | "note"]); undefined for any other route. */
export function graphRoute(method: string, p: string[], q: URLSearchParams, fail: (status: number, msg: string) => Error): unknown {
  if (method !== "GET" || p[0] !== "api" || p[1] !== "brain") return undefined;
  const archive = q.get("archive") === "1";
  // test hook: ?graph=503 makes the server unable to read the vault
  if (p[2] === "graph" && new URLSearchParams(window.location.search).get("graph") === "503") throw fail(503, "the vault could not be read");
  if (p[2] === "graph") return graph(archive);
  if (p[2] === "note") {
    const path = q.get("path") ?? "";
    const n = NOTES.find((x) => x.path === path && (archive || topOf(x.path) !== "09_Archive"));
    if (!n) throw fail(404, "no such note");
    const note: BrainNote = {
      path: n.path,
      title: titleOf(n.path),
      excerpt: n.status ?? `Notes about ${titleOf(n.path)}. First lines of the note body, as the server cuts them.`,
      from_status: n.status !== undefined,
    };
    return note;
  }
  return undefined;
}
