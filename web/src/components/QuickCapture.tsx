import { useEffect, useRef, useState, type FormEvent } from "react";
import { api, type KnowledgeProject, type Priority } from "../api";
import { invalidate } from "../lib";

const LAST_KEY = "baton.capture.project";

/** recent: id of the most recently active project, the default when nothing was chosen before. */
export function QuickCapture({ open, onClose, projects, recent }: { open: boolean; onClose: () => void; projects: KnowledgeProject[]; recent?: string }) {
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

  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) {
      setStatus(null);
      d.showModal();
      input.current?.focus();
    }
    if (!open && d.open) d.close();
  }, [open]);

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
    <dialog ref={ref} className="confirm capture" aria-labelledby="capture-h" onClose={onClose} data-testid="capture">
      <form onSubmit={submit}>
        <h2 id="capture-h">New task</h2>
        <div className="capture__field">
          <label htmlFor="capture-title">What should be done?</label>
          <input
            id="capture-title"
            ref={input}
            className="field"
            placeholder="Describe a task, press Enter"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            autoComplete="off"
            maxLength={200}
          />
        </div>
        <div className="capture__row">
          <div className="capture__field">
            <label htmlFor="capture-project">Project</label>
            <select id="capture-project" className="field" value={project} onChange={(e) => setProject(e.target.value)}>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
          </div>
          <div className="capture__field">
            <label htmlFor="capture-priority">Priority</label>
            <select id="capture-priority" className="field" value={priority} onChange={(e) => setPriority(e.target.value as Priority | "")}>
              <option value="">None</option>
              <option value="p1">p1, first</option>
              <option value="p2">p2</option>
              <option value="p3">p3, later</option>
            </select>
          </div>
        </div>
        <p className="capture__note" role="status" aria-live="polite" data-bad={status ? !status.ok : undefined}>
          {status?.text ?? (projects.length === 0 ? "No project to add it to yet: choose projects in Settings first." : "It goes to Ready in Tasks.")}
        </p>
        <div className="capture__actions">
          <button className="btn btn--ghost" type="button" onClick={onClose}>
            {status?.ok ? "Done" : "Cancel"}
          </button>
          <button className="btn btn--primary" type="submit" disabled={busy || !title.trim() || !project}>
            Add task
          </button>
        </div>
      </form>
    </dialog>
  );
}
