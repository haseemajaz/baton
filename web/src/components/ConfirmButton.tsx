import { useEffect, useId, useRef, useState, type ReactNode } from "react";

/**
 * A button for a destructive or far-reaching action. Clicking it opens a modal that says in one
 * plain sentence what will happen; only "confirm" runs the action. Errors stay in the dialog.
 */
export function ConfirmButton({
  label,
  title,
  sentence,
  confirmLabel,
  onConfirm,
  danger = true,
  small = true,
  disabled = false,
  confirmDisabled = false,
  ariaLabel,
  children,
}: {
  label: string;
  title: string;
  /** what happens, in plain words, e.g. "The Mac's token stops working at once." */
  sentence: ReactNode;
  confirmLabel: string;
  onConfirm: () => Promise<unknown>;
  danger?: boolean;
  small?: boolean;
  disabled?: boolean;
  /** the confirm button of the open dialog waits, e.g. while the dialog's own checks run */
  confirmDisabled?: boolean;
  ariaLabel?: string;
  /** extra content in the dialog (a preview) */
  children?: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) d.showModal();
    if (!open && d.open) d.close();
  }, [open]);

  const run = async () => {
    setBusy(true);
    setError(null);
    try {
      await onConfirm();
      setOpen(false);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <button
        type="button"
        className={`btn${small ? " btn--sm" : ""}${danger ? " btn--danger-outline" : ""}`}
        disabled={disabled}
        aria-label={ariaLabel ?? label}
        onClick={() => {
          setError(null);
          setOpen(true);
        }}
      >
        {label}
      </button>
      <dialog ref={ref} className="confirm" aria-labelledby={titleId} onClose={() => setOpen(false)} data-testid="confirm-dialog">
        {open && (
          <form
            method="dialog"
            onSubmit={(e) => {
              e.preventDefault();
              void run();
            }}
          >
            <h2 id={titleId}>{title}</h2>
            <p className="confirm__sentence">{sentence}</p>
            {children}
            {error && (
              <p className="error-note" role="alert">
                {error}
              </p>
            )}
            <div className="confirm__actions">
              <button type="button" className="btn btn--ghost btn--sm" onClick={() => setOpen(false)} disabled={busy}>
                Cancel
              </button>
              <button type="submit" className={`btn btn--sm ${danger ? "btn--danger" : "btn--primary"}`} disabled={busy || confirmDisabled} autoFocus>
                {busy ? "Working…" : confirmLabel}
              </button>
            </div>
          </form>
        )}
      </dialog>
    </>
  );
}
