// Mock of the Ask API (server role) for UI work and Playwright. Deterministic: the "model" is a few
// rules on the message text, so tests can steer it.
//   "<project>: ..."      fixes the project
//   "new project <name>"  proposes a new project
//   "... and ..."         two tasks, the second after the first
//   "run" / "start"       start: true
//   "!fail"               the model's answer is invalid (no proposal)
//   "!rules"              the model is down: rules fallback
//   "!lost"               the connection breaks; the answer is stored 2 s later
//   "!offline"            the message never reaches the server
//   "!slow"               the answer takes 1.5 s
//   "is ... built" / "why ..."  proposes a read-only investigation (T-67); its answer comes 1 s later

import type { AskChoice, AskMessage, AskProjectOption, AskProposal, AskResult, AskState, AskTask, AskThread, BacklogItem } from "./api";

export interface AskHooks {
  /** writable projects as the picker lists them */
  projects: () => AskProjectOption[];
  /** file a task like POST /api/items; null for a satellite project (queued instead) */
  add: (projectId: string, title: string, size: string) => BacklogItem | null;
  err: (status: number, message: string) => Error;
}

interface Stored extends AskMessage {
  state: AskState;
}

let thread = "t1";
let nextId = 1;
let messages: Stored[] = [];
let spent = 0.04;
/** past conversations by thread id */
const archive = new Map<string, Stored[]>();
/** investigation runs of the mock still running */
const running = new Set<string>();
let nextRun = 1;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const slug = (s: string) =>
  s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");

function tasksFrom(text: string): AskTask[] {
  const parts = text.split(/\s+and\s+/i).filter((p) => p.trim());
  const cut = (s: string) => {
    const t = s.trim().replace(/^[a-z]/, (c) => c.toUpperCase());
    return t.length > 80 ? `${t.slice(0, 79)}…` : t;
  };
  return parts.slice(0, 3).map((p, i) => ({
    title: cut(p),
    size: "m" as const,
    body: "Done when it works and is tested.\nNo secrets in the repo.",
    after_previous: i > 0,
  }));
}

export function askRoute(method: string, p: string[], b: Record<string, unknown>, h: AskHooks): unknown | Promise<unknown> {
  const [, a, x, y] = p;
  if (a !== "ask") return undefined;
  if (method === "GET" && !x) {
    const t: AskThread = {
      thread,
      messages: messages.map((m) => ({ ...m })),
      projects: h.projects(),
      can_create: true,
      can_run: true,
      can_investigate: true,
      investigate_usd: 1,
      investigations_running: [...running],
      spent_usd: spent,
      daily_usd: 5,
      per_message_usd: 0.2,
      model: "sonnet",
      models: ["haiku", "sonnet", "opus"],
    };
    return t;
  }
  if (method === "GET" && x === "threads") {
    const q = String(b.q ?? "").toLowerCase();
    archive.set(thread, messages);
    const threads = [...archive]
      .filter(([, ms]) => ms.length > 0 && ms.some((m) => m.text.toLowerCase().includes(q)))
      .map(([id, ms]) => ({ id, title: ms[0]!.text, messages: ms.length, updated: ms.at(-1)!.created, current: id === thread }))
      .reverse();
    return { threads };
  }
  if (method === "POST" && x === "threads" && p[4] === "open") {
    const ms = archive.get(y ?? "");
    if (!ms) throw h.err(404, "orchestrator: no such conversation");
    archive.set(thread, messages);
    thread = y!;
    messages = ms;
    return { thread };
  }
  if (method === "POST" && x === "clear") {
    archive.set(thread, messages);
    thread = `t${Date.now()}`;
    messages = [];
    return { thread };
  }
  if (method === "POST" && x === "messages" && !y) return send(String(b.text ?? ""), typeof b.project === "string" ? b.project : "", h);
  if (method === "POST" && x === "messages" && y && p[4] === "apply") return apply(Number(y), b as unknown as AskChoice, h);
  throw h.err(404, "unknown API route");
}

async function send(raw: string, project: string, h: AskHooks): Promise<unknown> {
  const text = raw.trim();
  if (!text || text.length > 4000) throw h.err(400, "a message is 1 to 4000 characters");
  if (text.includes("!slow")) await sleep(1500);
  if (text.includes("!offline")) throw new TypeError("Failed to fetch");
  const opts = h.projects();
  const user: Stored = { id: nextId++, thread, role: "user", text: text.replace(/\p{Cf}/gu, ""), state: "", created: new Date().toISOString() };
  messages.push(user);

  let body = text;
  let fixed = opts.find((o) => o.id === project);
  if (project && !fixed) throw h.err(400, "unknown or unwritable project");
  const m = /^\s*([^\s:][^:\n]{0,60}?)\s*:\s*(\S[\s\S]*)$/.exec(text);
  if (!fixed && m) {
    const hit = opts.find((o) => o.name.toLowerCase() === m[1]!.trim().toLowerCase());
    if (hit) {
      fixed = hit;
      body = m[2]!.trim();
    }
  }
  const asst: Stored = { id: nextId++, thread, role: "assistant", text: "", state: "", created: new Date().toISOString() };
  if (/^work-\d+:/i.test(text)) {
    asst.text = `${text.split(":")[0]} has uploads off: Baton cannot file into it from here. Add the task on the Mac.`;
  } else if (text.includes("!fail")) {
    asst.text = "I could not understand that, try rephrasing.";
    asst.cost_usd = 0.01;
    spent += 0.01;
  } else {
    const rules = text.includes("!rules");
    const nm = /new project\s+(?:called\s+)?([a-z0-9][a-z0-9 -]{1,40})/i.exec(body);
    const proposal: AskProposal = { reply: "", tasks: [], start: /\b(run|start)\b/i.test(body), confidence: 0.82, source: rules ? "rules" : "model" };
    if (rules) {
      proposal.note = "the model could not be reached";
      proposal.confidence = 0.5;
    }
    const question = /^(is\b.*\bbuilt\b|why\b)/i.test(body);
    if (question && !rules) {
      const guess = fixed ?? opts.find((o) => body.toLowerCase().includes(o.name.toLowerCase())) ?? opts[0];
      if (guess) {
        proposal.investigate = { project_id: guess.id, question: body, project: guess.name, mac: !!guess.mac };
        proposal.reply = `I cannot tell from the data I have. An agent can read ${guess.name}'s code and answer.`;
      }
    }
    if (proposal.investigate) {
      // nothing else to propose
    } else if (nm && !fixed) {
      const name = slug(nm[1]!).slice(0, 40);
      proposal.new_project = { name, summary: `New project from your message: ${body.slice(0, 120)}`, brain_folder: "06_Knowledge" };
      proposal.sources = ["06_Knowledge/Tech notes.md"];
      proposal.tasks = [{ title: "Set up the repo and a first working slice", size: "m", body: "Skeleton, tests, README." }];
      proposal.start = false;
      proposal.reply = `This looks like a new project, ${name}. I can create it with a first task.`;
    } else {
      const guess =
        fixed ??
        opts.find((o) => body.toLowerCase().includes(o.name.toLowerCase())) ??
        opts.find((o) => /cart|shop/i.test(body) && o.mac) ??
        opts[0];
      if (!guess) {
        asst.text = "There is no project to file into yet.";
        asst.created = new Date().toISOString();
        messages.push(asst);
        return { user, assistant: asst };
      }
      proposal.project_id = guess.id;
      proposal.project = guess.name;
      proposal.fixed = !!fixed;
      proposal.mac = !!guess.mac;
      proposal.where = guess.where;
      proposal.tasks = tasksFrom(rules ? (body.split("\n")[0] ?? body) : body);
      if (rules) proposal.tasks = proposal.tasks.slice(0, 1).map((t) => ({ ...t, after_previous: false }));
      const alt = opts.find((o) => o.id !== guess.id);
      if (!fixed && alt) proposal.alternatives = [alt.id];
      proposal.reply = rules
        ? `Filing this as typed under ${guess.name} (the model is not used: the model could not be reached).`
        : `This belongs to ${guess.name}. I propose ${proposal.tasks.length} task${proposal.tasks.length === 1 ? "" : "s"}.`;
    }
    asst.text = proposal.reply;
    asst.proposal = proposal;
    // "!applying" mimics a card the server left claimed (it stopped mid-way)
    asst.state = text.includes("!applying") ? "applying" : "proposed";
    asst.source = proposal.source;
    asst.cost_usd = rules ? 0 : 0.03;
    spent += asst.cost_usd;
  }
  if (text.includes("!lost")) {
    setTimeout(() => messages.push(asst), 2000);
    throw new TypeError("Failed to fetch");
  }
  messages.push(asst);
  return { user, assistant: asst };
}

async function apply(id: number, c: AskChoice, h: AskHooks): Promise<unknown> {
  const m = messages.find((k) => k.id === id);
  if (!m) throw h.err(404, "orchestrator: no such message");
  if (!m.proposal || !(m.state === "proposed" || (m.state === "applying" && c.action === "dismiss")))
    throw h.err(409, "orchestrator: this proposal was already acted on or has no proposal");
  const prop = m.proposal;
  if (c.action === "dismiss") {
    m.state = "dismissed";
    m.result = { message: "Dismissed." };
    return { message: m };
  }
  if (c.action === "investigate") {
    const inv = prop.investigate;
    if (!inv) throw h.err(400, "orchestrator: invalid request: this card has no investigation");
    const run = `run-mock-q${nextRun++}`;
    m.state = "started";
    m.result = { message: `Investigating in ${inv.project ?? inv.project_id} (run ${run}); the answer appears here.`, run_id: run };
    running.add(run);
    const t = thread;
    // "!cut" mimics a restart: the run ends with no answer in the thread
    const cut = inv.question.includes("!cut");
    setTimeout(() => {
      running.delete(run);
      if (cut) return;
      messages.push({ id: nextId++, thread: t, role: "assistant", state: "", source: "investigation", created: new Date().toISOString(),
        text: `Investigation in ${inv.project ?? inv.project_id} (run ${run}, $0.31):\nNot built yet: nothing in the code handles it.` });
    }, 1000);
    return { message: m };
  }
  if (c.titles && c.titles.length !== prop.tasks.length) throw h.err(400, "orchestrator: invalid request: titles and tasks differ");
  const tasks = prop.tasks.map((t, i) => ({ ...t, title: c.titles?.[i]?.trim() || t.title }));
  const result: AskResult = { message: "", items: [] };
  if (c.action === "create") {
    if (!prop.new_project) throw h.err(400, "orchestrator: invalid request: this proposal files tasks; use File");
    const name = (c.name ?? prop.new_project.name).trim();
    if (!/^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$/.test(name)) throw h.err(400, "orchestrator: invalid request: a project name is 2 to 40 characters of a-z, 0-9 and -");
    if (h.projects().some((o) => o.name === name) || name === "taken") throw h.err(400, `orchestrator: invalid request: a project named ${name} already exists`);
    result.message = `Created project ${name} (repo baton/${name}) with ${tasks.length} task(s).`;
    result.created = { project_id: `new-${name}`, name, repo: `baton/${name}`, path: `/srv/baton/repos/${name}`, note: "02_Projects/New/New.md" };
    result.items = tasks.map((t) => ({ project_id: `new-${name}`, project: name, title: t.title }));
    result.warnings = [
      `baton/${name}: branch main is not protected. Do this by hand in Forgejo: Settings > Branches.`,
      "Agents are held on this project: allow them on its Projects page when you want tasks to run on their own.",
    ];
    m.state = "filed";
    m.result = result;
    return { message: m };
  }
  if (prop.new_project) throw h.err(400, "orchestrator: invalid request: this proposal creates a project; use Create");
  const pid = c.project_id || prop.project_id;
  const opt = h.projects().find((o) => o.id === pid);
  if (!opt) throw h.err(400, "orchestrator: invalid request: unknown or unwritable project");
  if (opt.mac) {
    result.message = `Queued ${tasks.length} task(s) for ${opt.name} (${opt.where ?? "Mac"}).`;
    result.items = tasks.map((t, i) => ({ project_id: opt.id, project: opt.name, title: t.title, command: `c-${i + 1}` }));
    if (c.action === "file_run") result.warnings = ["Not started: run it from the Board once the Mac has added the task."];
    m.state = "filed";
  } else {
    for (const t of tasks) {
      const it = h.add(opt.id, t.title, t.size);
      if (it) result.items!.push({ project_id: opt.id, project: opt.name, id: it.id, title: it.title });
    }
    result.message = `Filed ${tasks.length} task(s) in ${opt.name}.`;
    m.state = "filed";
    if (c.action === "file_run") {
      result.run_id = "run-mock-1";
      result.message = `Filed ${tasks.length} task(s) in ${opt.name} and started ${result.items![0]?.id}.`;
      m.state = "started";
    }
  }
  m.result = result;
  return { message: m };
}
