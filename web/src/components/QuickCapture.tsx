import { useEffect, useRef, useState, type FormEvent } from "react";
import { api, type KnowledgeProject, type Priority } from "../api";
import { invalidate } from "../lib";
import { Icon } from "./Icon";

const LAST_KEY = "baton.capture.project";

/** recent: id of the most recently active project, the default when nothing was chosen before. */
export function QuickCapture({ projects, recent }: { projects: KnowledgeProject[]; recent?: string }) {
  const [title, setTitle] = useState("");
  const [chosen, setProject] = useState<string>(() => localStorage.getItem(LAST_KEY) ?? "");
  const [priority, setPriority] = useState<Priority | "">("");
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState<{ ok: boolean; text: string } | null>(null);
  const input = useRef<HTMLInputElement>(null);

  // No valid remembered choice: the most recently active project, not the alphabetically first.
  const project =
    !projects.length || projects.some((p) => p.id === chosen)
      ? chosen
      : projects.some((p) => p.id === recent)
        ? (recent ?? "")
        : (projects[0]?.id ?? "");

  // "/" focuses the capture bar from anywhere outside a field.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement | null;
      if (e.key === "/" && t && !["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName)) {
        e.preventDefault();
        input.current?.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const t = title.trim();
    if (!t || !project || busy) return;
    setBusy(true);
    setStatus(null);
    try {
      const res = await api.addItem({
        project,
        title: t,
        kind: "task",
        priority: priority || null,
        tags: [],
        owner: null,
        size: null,
      });
      localStorage.setItem(LAST_KEY, project);
      setTitle("");
      setStatus({ ok: true, text: `Added ${res.item.id} to ${res.item.project}, Ready` });
      invalidate(true);
    } catch (err) {
      setStatus({ ok: false, text: err instanceof Error ? err.message : String(err) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="capture" aria-label="Quick capture">
      <form onSubmit={submit}>
        <label className="capture__label" htmlFor="capture-input">
          Add to backlog
        </label>
        <input
          id="capture-input"
          ref={input}
          className="capture__input"
          placeholder="Describe a task, press Enter"
          value={title}
          onChange={(e) => setTitle(e.target.value)}
          autoComplete="off"
          maxLength={200}
        />
        <label className="sr-only" htmlFor="capture-project">
          Project
        </label>
        <select id="capture-project" value={project} onChange={(e) => setProject(e.target.value)}>
          {projects.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </select>
        <label className="sr-only" htmlFor="capture-priority">
          Priority
        </label>
        <select
          id="capture-priority"
          value={priority}
          onChange={(e) => setPriority(e.target.value as Priority | "")}
        >
          <option value="">No priority</option>
          <option value="p1">p1</option>
          <option value="p2">p2</option>
          <option value="p3">p3</option>
        </select>
        <button className="capture__send" type="submit" disabled={busy || !title.trim() || !project} aria-label="Add">
          <Icon name="arrowUp" size={20} />
        </button>
      </form>
      <div className="capture__foot">
        <span role="status" aria-live="polite" style={status && !status.ok ? { color: "#ffd0d6" } : undefined}>
          {status?.text ?? ""}
        </span>
        <span>Lands in Ready. Nothing ships without you.</span>
      </div>
    </section>
  );
}
