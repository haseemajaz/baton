import { Component, type ErrorInfo, type ReactNode } from "react";

/**
 * Catches a render error in one routed view so the rest of the page stays usable and the
 * reason is visible (T-24: a null list in an API answer used to leave a blank page).
 * App keys it by route, so moving to another view clears the error.
 */
export class ErrorBoundary extends Component<
  { children: ReactNode },
  { error: Error | null }
> {
  override state: { error: Error | null } = { error: null };

  static getDerivedStateFromError(error: unknown): { error: Error } {
    return { error: error instanceof Error ? error : new Error(String(error)) };
  }

  override componentDidCatch(error: Error, info: ErrorInfo): void {
    console.error("view failed to render", error, info.componentStack);
  }

  override render(): ReactNode {
    const { error } = this.state;
    if (!error) return this.props.children;
    return (
      <div className="error-note" role="alert" data-testid="view-error">
        <p>This view failed to load: {error.message}</p>
        <button
          type="button"
          className="btn btn--sm"
          onClick={() => window.location.reload()}
        >
          Reload
        </button>
      </div>
    );
  }
}
