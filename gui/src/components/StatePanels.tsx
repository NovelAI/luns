import * as P from "../api/protocol";
import type { ContextInfo, Error as CoreError, Progress } from "../api/types";
import { humanDuration, num, useNow } from "../lib/format";
import { client } from "../lib/rpc";

export function ProgressPanel({ label, progress }: { label: string; progress: Progress }) {
  const { loaded, total } = progress;
  const pct = total > 0 ? Math.min(100, (loaded / total) * 100) : 0;
  return (
    <div className="state-panel" data-testid="loading">
      <div className="progress-label">
        Listing {label}: {num(loaded)}
        {total > 0 ? ` / ~${num(total)}` : ""}
      </div>
      <div className="progress">
        {total > 0 ? <div className="progress-fill" style={{ width: `${pct}%` }} /> : <div className="progress-indet" />}
      </div>
    </div>
  );
}

function RetryAt({ at }: { at?: string }) {
  const now = useNow();
  if (!at) return null;
  const t = Date.parse(at);
  const left = t - now;
  return (
    <div className="retry-at">
      {left > 0 ? `Next automatic retry in ${humanDuration(left)} (at ${new Date(t).toLocaleTimeString()})` : "Retrying now"}
    </div>
  );
}

export function FailedPanel({ title, error, ctx }: { title: string; error?: CoreError; ctx?: ContextInfo }) {
  return (
    <div className="state-panel state-failed" data-testid="failed">
      <div className="failed-title">{title}</div>
      {error && (
        <>
          <div className="failed-kind">{error.kind || "Error"}</div>
          <pre className="failed-msg">{error.message}</pre>
          {error.detail && (
            <>
              <div className="failed-sub">Details (exec plugin output):</div>
              <pre className="failed-detail">{error.detail}</pre>
            </>
          )}
        </>
      )}
      <RetryAt at={ctx?.retryAt} />
      {ctx && (
        <button className="btn-primary" onClick={() => void client.call(P.MRetryNow, { context: ctx.name }).catch(() => {})}>
          Retry now
        </button>
      )}
    </div>
  );
}

export function AuthPanel({ ctx }: { ctx: ContextInfo }) {
  return (
    <div className="state-panel state-auth" data-testid="auth-waiting">
      <div className="failed-title">Authenticating to {ctx.name}</div>
      <div className="auth-msg">{ctx.authMessage || "Waiting for the exec credential plugin"}</div>
      <button onClick={() => void client.call(P.MCancelAuth, { context: ctx.name }).catch(() => {})}>Cancel</button>
    </div>
  );
}

export function StaleBanner({ since }: { since?: string }) {
  const now = useNow();
  const age = since ? humanDuration(now - Date.parse(since)) : "?";
  return (
    <div className="banner banner-stale" data-testid="stale">
      Reconnecting: data is {age} old
    </div>
  );
}
