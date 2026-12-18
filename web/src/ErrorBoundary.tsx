import { Component, type ErrorInfo, type ReactNode } from "react";
import { writeClipboard } from "./clipboard";

interface ErrorBoundaryProps {
  children: ReactNode;
  scope?: string;
  resetKey?: string | null;
}

interface ErrorBoundaryState {
  error: Error | null;
  copied: boolean;
}

export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null, copied: false };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { error, copied: false };
  }

  componentDidCatch(error: Error, info: ErrorInfo): void {
    console.error(`[workbench:${this.props.scope ?? "app"}] render error`, error, info.componentStack);
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps): void {
    if (this.state.error !== null && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null, copied: false });
    }
  }

  private handleCopy = (): void => {
    const err = this.state.error;
    if (!err) return;
    const text = [
      `scope: ${this.props.scope ?? "app"}`,
      `message: ${err.message}`,
      err.stack ? `\n${err.stack}` : "",
    ].join("\n");
    void writeClipboard(text).then(() => {
      this.setState({ copied: true });
      window.setTimeout(() => {
        this.setState((cur) => (cur.copied ? { ...cur, copied: false } : cur));
      }, 1500);
    });
  };

  render(): ReactNode {
    const { error, copied } = this.state;
    if (error === null) {
      return this.props.children;
    }
    return (
      <div className="error-boundary" role="alert" data-error-boundary={this.props.scope ?? "app"}>
        <div className="error-boundary-card">
          <div className="error-boundary-title">
            Something went wrong in {this.props.scope ?? "Workbench"}
          </div>
          <div className="error-boundary-msg mono">{error.message || String(error)}</div>
          <div className="btn-row">
            <button
              type="button"
              className="btn btn-primary"
              data-error-boundary-retry
              onClick={() => this.setState({ error: null, copied: false })}
            >
              Try again
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => window.location.reload()}
            >
              Reload page
            </button>
            <button
              type="button"
              className="btn btn-ghost"
              onClick={this.handleCopy}
            >
              {copied ? "Copied details" : "Copy details"}
            </button>
          </div>
        </div>
      </div>
    );
  }
}
