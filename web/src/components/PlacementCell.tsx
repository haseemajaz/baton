import { useId, useState } from "react";
import type { ProjectRow } from "../api";
import { NO_MOVE_WORK, isMacOffline, placementLabel } from "../placement";
import { MoveButton, MovePreview, UploadSwitch, useMoveFlow } from "./HomeActions";

/**
 * Where one project lives, in plain words, and the controls that change it: the move to the server
 * (private project on the Mac) or the copy switch (Work). They are the Board's HomeActions flows.
 * `panel` is the full-width area below the row (preview, result, warnings, errors).
 */
export function usePlacementCell(p: ProjectRow) {
  const [msg, setMsg] = useState<string | null>(null);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [error, setError] = useState<string | null>(null);
  const flow = useMoveFlow(p.id, {
    device: p.where,
    onDone: (r) => {
      setMsg(r.message);
      setWarnings(r.warnings);
    },
    onError: setError,
  });
  return { msg, warnings, error, flow, setMsg, setError };
}
export type PlacementState = ReturnType<typeof usePlacementCell>;

export function PlacementCell({ p, st }: { p: ProjectRow; st: PlacementState }) {
  const a = p.home_actions;
  const work = p.profile === "work";
  const [open, setOpen] = useState(false);
  const tipId = useId();
  const menuId = useId();
  const offline = isMacOffline(p);
  const hint = p.where ? (a?.can_move || a?.can_set_upload ? `Changes go through ${p.where}.` : `Placement is changed in Baton on ${p.where}.`) : undefined;
  // a Mac project seen from the server: its controls queue a command the Mac applies, so an offline Mac has none
  const canMove = Boolean(a?.can_move) && !offline;
  const canCopy = Boolean(a?.can_set_upload) && !offline;
  const hasControls = canMove || canCopy;

  return (
    <div className="prow__place" data-testid="placement" data-placement={p.placement}>
      <span className="prow__placetext" title={hint}>
        {placementLabel(p)}
      </span>
      {hasControls && (
        <button
          type="button"
          className="btn btn--ghost btn--sm prow__menu"
          aria-expanded={open}
          aria-controls={menuId}
          onClick={() => setOpen((o) => !o)}
        >
          Change…
          <span className="sr-only"> placement of {p.name}</span>
        </button>
      )}
      <div className="prow__ctl" id={menuId} data-open={open}>
        {canMove && !st.flow.preview && <MoveButton flow={st.flow} />}
        {canCopy && (
          <UploadSwitch
            id={p.id}
            name={p.name}
            upload={a!.upload}
            device={p.where}
            onLabel="Copy details"
            offLabel="Stop copying"
            onTitle={`Copy ${p.name}'s details to the server?`}
            onDone={st.setMsg}
            onError={st.setError}
          />
        )}
      </div>
      {offline && (a?.can_move || a?.can_set_upload) && (
        <span className="muted prow__hint" data-testid="placement-offline">
          {p.where} is offline: placement can be changed when it is back.
        </span>
      )}
      {!canMove && !canCopy && !offline && !work && a?.move_note && p.placement === "mac" && (
        <span className="muted prow__hint" data-testid="placement-note">
          Can't move: {a.move_note}
        </span>
      )}
      {/* outside the folded controls: on a phone the reason shows even where there is nothing to fold (server role) */}
      {work && (
        <span className="prow__whywrap">
          <button type="button" className="prow__why" aria-describedby={tipId} data-testid="no-move-why">
            No move
          </button>
          <span role="tooltip" id={tipId} className="prow__tip">
            {NO_MOVE_WORK}
          </span>
        </span>
      )}
    </div>
  );
}

/** The full-width area under a row. */
export function PlacementPanel({ p, st }: { p: ProjectRow; st: PlacementState }) {
  if (!st.flow.preview && !st.msg && st.warnings.length === 0 && !st.error) return null;
  return (
    <div className="prow__panel" data-testid="placement-panel">
      {st.flow.preview && <MovePreview flow={st.flow} name={p.name} />}
      {st.msg && (
        <span className="ok-note" role="status">
          {st.msg}
        </span>
      )}
      {st.warnings.length > 0 && (
        <ul className="error-note" role="alert" data-testid="home-warnings">
          {st.warnings.map((w) => (
            <li key={w}>{w}</li>
          ))}
        </ul>
      )}
      {st.error && (
        <span className="error-note" role="alert">
          {st.error}
        </span>
      )}
    </div>
  );
}
